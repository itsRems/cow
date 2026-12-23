package main

// Running commands, logging, locks, process lookups, notifications.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// setupEnv gives this process, and everything it starts, a PATH that works behind a
// LaunchAgent, and makes sure no step ever prompts.
func setupEnv() {
	if p := os.Getenv("PATH"); !strings.HasPrefix(p, basePath) {
		os.Setenv("PATH", basePath+":"+p)
	}
	if _, ok := os.LookupEnv("CI"); !ok {
		os.Setenv("CI", "1")
	}
	os.Setenv("GIT_TERMINAL_PROMPT", "0")
}

// refusal is an answer for the person at the keyboard, not a fault: it isn't logged.
type refusal string

func (r refusal) Error() string { return string(r) }

func refuse(format string, a ...any) error { return refusal(fmt.Sprintf(format, a...)) }

type cmdOpts struct {
	dir     string
	input   string
	env     []string
	timeout time.Duration
	mayFail bool // a non-zero exit is an answer, not an error
}

type cmdResult struct {
	out, err string
	code     int
}

func (r cmdResult) lines() []string {
	var out []string
	for _, l := range strings.Split(r.out, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func run(ctx context.Context, o cmdOpts, args ...string) (cmdResult, error) {
	what := strings.Join(args, " ")
	if os.Getenv("COW_VERBOSE") != "" {
		fmt.Fprintln(os.Stderr, "+", what)
	}
	if o.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	// SIGTERM first: git removes its lock files on it, and can't on SIGKILL.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	cmd.Dir = o.dir
	if o.env != nil {
		cmd.Env = append(os.Environ(), o.env...)
	}
	if o.input != "" {
		cmd.Stdin = strings.NewReader(o.input)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	r := cmdResult{out: stdout.String(), err: stderr.String(), code: cmd.ProcessState.ExitCode()}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return r, fmt.Errorf("%s: %w", what, ctx.Err())
	case err != nil && !errors.As(err, &exit):
		return r, fmt.Errorf("%s: %w", what, err)
	case err != nil && !o.mayFail:
		return r, exitError(what, r)
	}
	return r, nil
}

func exitError(what string, r cmdResult) error {
	text := strings.TrimSpace(r.err)
	if text == "" {
		text = strings.TrimSpace(r.out)
	}
	tail := strings.Split(text, "\n")
	if len(tail) > 5 {
		tail = tail[len(tail)-5:]
	}
	return fmt.Errorf("%s exited %d: %s", what, r.code, strings.Join(tail, " | "))
}

var errStepTimeout = errors.New("timed out")

// shStep runs a shell step under mise (the checkout's pinned tools), output to a log file.
func shStep(ctx context.Context, command, dir, logPath string, timeout time.Duration) (time.Duration, error) {
	t := time.Now()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fmt.Fprintf(f, "\n$ %s   (in %s, %s)\n", command, dir, t.Format(time.DateTime))
	cmd := exec.Command("mise", "exec", "--", "/bin/zsh", "-c", command)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, f, f
	// Its own process group, so a timeout or an interrupted tick stops the package manager
	// and the rest of what the step started, not only mise.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err = <-done:
	case <-ctx.Done():
		stopGroup(cmd.Process.Pid, done)
		return 0, ctx.Err()
	case <-timer.C:
		stopGroup(cmd.Process.Pid, done)
		return 0, fmt.Errorf("step `%s` %w after %s; log: %s", command, errStepTimeout, timeout, logPath)
	}
	if err != nil {
		return 0, fmt.Errorf("step `%s` failed (%v); log: %s", command, err, logPath)
	}
	return time.Since(t), nil
}

// stopGroup stops a step's whole process group, politely and then not.
func stopGroup(pgid int, done <-chan error) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if syscall.Kill(-pgid, sig) != nil {
			return
		}
		select {
		case <-done:
			return
		case <-time.After(10 * time.Second):
		}
	}
}

// ---------- log ----------

// logEvent appends `<time> {"at": ..., "event": ..., <key>: <value>, ...}` to the log.
func logEvent(event string, kv ...any) {
	now := time.Now()
	parts := []string{fmt.Sprintf(`"at": %d`, now.Unix()), `"event": ` + jsonText(event)}
	for i := 0; i+1 < len(kv); i += 2 {
		v := kv[i+1]
		if e, ok := v.(error); ok {
			v = e.Error()
		}
		parts = append(parts, jsonText(kv[i])+": "+jsonText(v))
	}
	os.MkdirAll(filepath.Dir(logFile), 0o755)
	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return // a full disk must not turn logging into the failure
	}
	defer f.Close()
	fmt.Fprintf(f, "%s {%s}\n", now.Format(time.DateTime), strings.Join(parts, ", "))
}

func jsonText(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return strconv.Quote(err.Error())
	}
	return strings.TrimSpace(b.String())
}

func say(format string, a ...any) { fmt.Fprintf(os.Stderr, "cow: "+format+"\n", a...) }

// ---------- files ----------

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp" + randHex(4)
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func writeJSON(path string, v any) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	return writeFileAtomic(path, b.Bytes())
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// visible lists a directory's names, sorted, without the ones that start with a dot.
func visible(dir string) []string {
	ents, _ := os.ReadDir(dir)
	var out []string
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

func epoch(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func fromEpoch(s float64) time.Time { return time.Unix(0, int64(s*1e9)) }

func hours(h float64) time.Duration { return time.Duration(h * float64(time.Hour)) }

func minutes(m float64) time.Duration { return time.Duration(m * float64(time.Minute)) }

func round1(d time.Duration) float64 { return math.Round(d.Seconds()*10) / 10 }

// ---------- locks ----------

func openLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
}

// tryLock takes an exclusive flock, or reports that someone else holds it.
func tryLock(path string) (unlock func(), ok bool, err error) {
	f, err := openLock(path)
	if err != nil {
		return nil, false, err
	}
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			err = nil
		}
		return nil, false, err
	}
	return func() { f.Close() }, true, nil
}

// waitLock waits for a flock. It polls, so that an interrupt or a tick's limit ends the wait.
func waitLock(ctx context.Context, path string, how int) (unlock func(), err error) {
	f, err := openLock(path)
	if err != nil {
		return nil, err
	}
	for {
		err := unix.Flock(int(f.Fd()), how|unix.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// ---------- processes ----------

// processCwds maps pid to cwd for every process this user can see.
func processCwds(ctx context.Context) (map[int]string, error) {
	r, err := run(ctx, cmdOpts{mayFail: true, timeout: time.Minute}, "lsof", "-nP", "-w", "-d", "cwd", "-Fpn")
	if err != nil {
		return nil, err
	}
	out := map[int]string{}
	pid := 0
	for _, l := range strings.Split(r.out, "\n") {
		if strings.HasPrefix(l, "p") {
			pid, _ = strconv.Atoi(l[1:])
		} else if strings.HasPrefix(l, "n") && pid != 0 {
			out[pid] = l[1:]
		}
	}
	if len(out) == 0 { // at least this process has one: an empty answer is a failed lookup
		return nil, fmt.Errorf("lsof listed no processes: %s", strings.TrimSpace(r.err))
	}
	return out, nil
}

func procsInside(path string, cwds map[int]string) []int {
	real := realPath(path)
	var out []int
	for pid, cwd := range cwds {
		if pid != os.Getpid() && pid != os.Getppid() && (cwd == real || strings.HasPrefix(cwd, real+"/")) {
			out = append(out, pid)
		}
	}
	return out
}

func procName(ctx context.Context, pid int) string {
	r, _ := run(ctx, cmdOpts{mayFail: true}, "ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	if s := strings.TrimSpace(r.out); s != "" {
		return filepath.Base(s)
	}
	return "?"
}

// notify shows a banner with no sound: never pass `sound name`.
func notify(ctx context.Context, title, msg string) {
	q := func(s string) string {
		return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`)
	}
	run(ctx, cmdOpts{mayFail: true}, "osascript", "-e",
		fmt.Sprintf(`display notification "%s" with title "%s"`, q(msg), q(title)))
}

// detach starts another cow command that outlives this one, output to the log.
func detach(args ...string) {
	if os.Getenv("COW_NO_BACKGROUND") != "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		logEvent("detach-failed", "error", err)
		return
	}
	os.MkdirAll(filepath.Dir(logFile), 0o755)
	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		defer f.Close()
	}
	cmd := exec.Command(exe, args...)
	if f != nil {
		cmd.Stdout, cmd.Stderr = f, f
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Dir = "/" // never keep a worktree busy
	if err := cmd.Start(); err != nil {
		logEvent("detach-failed", "error", err)
		return
	}
	cmd.Process.Release()
}

// setBackground lets everything else go first: lowest CPU priority for this process and
// what it starts.
//
// Not macOS's own background class (PRIO_DARWIN_BG): its disk throttling made a 20 s clone
// take over 4 min, and a `cow new` may be waiting for that clone.
func setBackground() { unix.Setpriority(unix.PRIO_PROCESS, 0, 20) }

// uptime is the time since boot. Huge when it can't be read, so nothing waits on it.
func uptime() time.Duration {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return math.MaxInt64
	}
	return time.Since(time.Unix(tv.Unix()))
}
