package main

// Background jobs: the tick (prune, refresh, spares, trash) and the disk watchdog.

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"
)

var rustProcs = []string{"cargo", "rustc", "rustdoc", "clippy-driver", "cargo-clippy"}

const notifyEvery = 10 * time.Minute

// ---------- tick ----------

type phase struct {
	name string
	run  func(r *Repo) error
}

// A var so a test can put its own phases in.
var tickPhases = []phase{
	{"fetch", func(r *Repo) error {
		_, err := gitFor(r.ctx, 5*time.Minute, r.Repo, "fetch", "--prune", "--no-tags", "-q", r.Remote)
		return err
	}},
	{"prune", func(r *Repo) error { _, err := r.prune(false); return err }},
	{"refresh", (*Repo).refreshIfDue},
	{"spares", func(r *Repo) error { _, err := r.fillSpares(); return err }},
	{"trash", func(r *Repo) error { return errors.Join(r.sweepLeftovers(), r.dropUnshared(), r.drainTrash()) }},
	{"sizes", func(r *Repo) error {
		if r.SizesBudgetS <= 0 {
			return nil
		}
		_, err := r.measureSizes(r.worktrees(), time.Duration(r.SizesBudgetS*float64(time.Second)))
		return err
	}},
}

// tick does the regular upkeep. A phase that fails doesn't stop the next ones; running past
// tick_max_min ends the tick where it is.
func (r *Repo) tick() error {
	if err := r.ensureDirs(); err != nil {
		return err
	}
	if uptime() < minutes(r.BootQuietMin) {
		logEvent("tick-waits", "reason", "just booted")
		return nil
	}
	unlock, ok, err := tryLock(r.state("tick.lock"))
	if !ok || err != nil {
		return err
	}
	defer unlock()
	t0 := time.Now()
	ctx, cancel := context.WithTimeout(r.ctx, minutes(r.TickMaxMin))
	defer cancel()
	for _, p := range tickPhases {
		err := p.run(r.with(ctx))
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			logEvent("tick-timeout", "phase", p.name, "s", int(time.Since(t0).Seconds()))
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			logEvent("tick-"+p.name+"-failed", "error", err)
		}
	}
	return nil
}

func (r *Repo) refreshIfDue() error {
	// Attempts are spaced too: one that fails must not run again after every `cow new`.
	tried := r.state("refresh-tried")
	if st, err := os.Stat(tried); err == nil && time.Since(st.ModTime()) < minutes(r.RefreshGapMin) {
		return nil
	}
	if !r.refreshDue() {
		return nil
	}
	if err := writeFileAtomic(tried, nil); err != nil {
		return err
	}
	_, err := r.refresh(false)
	return err
}

func (r *Repo) refreshDue() bool {
	g := r.currentGolden()
	if g == nil {
		return true
	}
	age := time.Since(time.Unix(g.CreatedAt, 0))
	if age > hours(r.RefreshEveryH) {
		return true
	}
	if age < minutes(r.RefreshGapMin) {
		return false
	}
	// Sooner once the base changed what a warm step reads: until then every new worktree
	// reruns that step.
	base := refSHA(r.ctx, r.Repo, r.baseRef())
	return base != "" && slices.ContainsFunc(r.Warm, func(s step) bool {
		return changedBetween(r.ctx, r.Repo, g.Commit, base, s.Watch)
	})
}

type pruned struct{ name, what string }

// prune removes worktrees whose PR merged or closed (past the grace) and that hold nothing.
func (r *Repo) prune(dryRun bool) ([]pruned, error) {
	names := r.worktrees()
	branches := map[string]string{}
	var asked []string
	for _, n := range names {
		if b := currentBranch(r.ctx, r.wtPath(n)); b != "" {
			branches[n] = b
			asked = append(asked, b)
		}
	}
	prs, err := lookupPRs(r, asked)
	if err != nil {
		return nil, err
	}
	if err := writeJSON(r.state("prs.json"), prCache{time.Now().Unix(), prs}); err != nil {
		return nil, err
	}
	cwds, err := processCwds(r.ctx)
	if err != nil {
		return nil, err
	}
	// The same worktrees are kept tick after tick: log one only when its reasons change.
	before, kept := map[string][]string{}, map[string][]string{}
	readJSON(r.state("kept.json"), &before)
	var out []pruned
	for _, n := range names {
		b := branches[n]
		pr, ok := prs[b]
		if ago, ended := pr.endedFor(); !ok || !ended || ago < minutes(r.PruneGraceMin) {
			continue
		}
		var bl []string
		if dryRun {
			bl = r.blockers(r.wtPath(n), &pr, cwds, false)
		} else if bl, err = r.remove(n, "PR "+pr.String(), &pr, cwds); err != nil {
			if r.ctx.Err() != nil {
				return out, err
			}
			bl = []string{err.Error()}
		}
		switch {
		case len(bl) > 0:
			out = append(out, pruned{n, "keep: " + strings.Join(bl, "; ")})
			kept[n] = bl
			if !dryRun && !slices.Equal(before[n], bl) {
				logEvent("prune-kept", "name", n, "pr", pr.Number, "blockers", bl)
			}
			continue
		case dryRun:
			out = append(out, pruned{n, "would remove"})
			continue
		}
		out = append(out, pruned{n, "removed (PR " + pr.String() + ")"})
		// A merged branch whose tip is the PR's head lives on in the PR: drop the local ref.
		if pr.State == "MERGED" && refSHA(r.ctx, r.Repo, "refs/heads/"+b) == pr.HeadRefOid {
			if at, err := branchCheckedOutAt(r.ctx, r.Repo, b); err == nil && at == "" {
				git(r.ctx, r.Repo, "branch", "-D", b)
			}
		}
	}
	if dryRun {
		return out, nil
	}
	return out, writeJSON(r.state("kept.json"), kept)
}

// ---------- watchdog ----------

type proc struct {
	ppid int
	name string
	args string
}

func processes(ctx context.Context) map[int]proc {
	res, _ := run(ctx, cmdOpts{mayFail: true, timeout: time.Minute}, "ps", "-axo", "pid=,ppid=,comm=")
	args, _ := run(ctx, cmdOpts{mayFail: true, timeout: time.Minute}, "ps", "-axo", "pid=,args=")
	argsOf := map[int]string{}
	for _, l := range args.lines() {
		pid, rest, _ := strings.Cut(strings.TrimSpace(l), " ")
		if n, err := strconv.Atoi(pid); err == nil {
			argsOf[n] = rest
		}
	}
	out := map[int]proc{}
	for _, l := range res.lines() {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			out[pid] = proc{ppid, filepath.Base(strings.Join(f[2:], " ")), argsOf[pid]}
		}
	}
	return out
}

// rustBuilds finds cargo processes working in a worktree (cwd or args under root), plus
// their children, parents first.
func (r *Repo) rustBuilds() []int {
	procs := processes(r.ctx)
	cwds, _ := processCwds(r.ctx)
	root := r.Root + "/"
	children := map[int][]int{}
	var queue, out []int
	for pid, p := range procs {
		children[p.ppid] = append(children[p.ppid], pid)
		if slices.Contains(rustProcs, p.name) &&
			(strings.HasPrefix(cwds[pid], root) || strings.Contains(p.args, root)) {
			queue = append(queue, pid)
		}
	}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if !slices.Contains(out, pid) {
			out = append(out, pid)
			queue = append(queue, children[pid]...)
		}
	}
	return out
}

type watchdogState struct {
	NotifiedAt     float64 `json:"notified_at"`
	CargoCheckedAt float64 `json:"cargo_checked_at"`
}

func (r *Repo) watchdog() error {
	if err := r.ensureDirs(); err != nil {
		return err
	}
	var st watchdogState
	readJSON(r.state("watchdog.json"), &st)
	if free := freeBytes(r.Root); free < gbToBytes(r.WatchdogGB) {
		pids := r.rustBuilds()
		for _, pid := range slices.Backward(pids) { // children first, then cargo
			syscall.Kill(pid, syscall.SIGTERM)
		}
		if len(pids) > 0 {
			logEvent("watchdog-stopped", "free", gb(free), "pids", pids)
		}
		if len(pids) > 0 || time.Since(fromEpoch(st.NotifiedAt)) > notifyEvery {
			msg := gb(free) + " free."
			if len(pids) > 0 {
				msg += fmt.Sprintf(" Stopped %d cargo/rustc process(es) in %s worktrees.", len(pids), r.Name)
			}
			notify(r.ctx, "Disk almost full", msg+" cow list shows what each worktree holds.")
			st.NotifiedAt = epoch(time.Now())
			logEvent("watchdog-low", "free", gb(free))
		}
	}
	// Once an hour: keep the cargo build dirs under their cap, while nothing builds.
	if time.Since(fromEpoch(st.CargoCheckedAt)) > time.Hour {
		st.CargoCheckedAt = epoch(time.Now())
		if size := r.cargoBytes(); size > gbToBytes(r.CargoCapGB) && !rustRunning(r.ctx) {
			if err := r.trash(r.cargoDir(), "cargo-build"); err != nil {
				return err
			}
			if err := os.MkdirAll(r.cargoDir(), 0o755); err != nil {
				return err
			}
			logEvent("cargo-cache-reset", "bytes", size)
			r.drainInBackground()
		}
	}
	return writeJSON(r.state("watchdog.json"), st)
}

func (r *Repo) cargoBytes() int64 {
	res, _ := run(r.ctx, cmdOpts{mayFail: true}, "du", "-sk", r.cargoDir())
	kb, _, _ := strings.Cut(res.out, "\t")
	n, _ := strconv.ParseInt(strings.TrimSpace(kb), 10, 64)
	return n * 1024
}

func rustRunning(ctx context.Context) bool {
	for _, p := range processes(ctx) {
		if slices.Contains(rustProcs, p.name) {
			return true
		}
	}
	return false
}

// ---------- launchd ----------

type agentJob struct {
	Label, Command string
	Every, Nice    int
	LowIO          bool
}

var agentJobs = []agentJob{
	{Label: "dev.cow.watchdog", Command: "watchdog", Every: 60},
	{Label: "dev.cow.tick", Command: "tick", Every: 900, Nice: 10, LowIO: true},
}

var plist = template.Must(template.New("plist").Funcs(template.FuncMap{
	"xml": func(s string) (string, error) {
		var b bytes.Buffer
		err := xml.EscapeText(&b, []byte(s))
		return b.String(), err
	},
}).Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>{{xml .Label}}</string>
	<key>ProgramArguments</key>
	<array>
{{- range .Args}}
		<string>{{xml .}}</string>
{{- end}}
	</array>
	<key>StartInterval</key><integer>{{.Every}}</integer>
	<key>RunAtLoad</key><true/>
	<key>StandardOutPath</key><string>{{xml .Log}}</string>
	<key>StandardErrorPath</key><string>{{xml .Log}}</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key><string>{{xml .Path}}</string>
		<key>HOME</key><string>{{xml .Home}}</string>
	</dict>
	<key>ProcessType</key><string>Background</string>
	<key>LowPriorityIO</key>{{if .LowIO}}<true/>{{else}}<false/>{{end}}
	<key>Nice</key><integer>{{.Nice}}</integer>
</dict>
</plist>
`))

func plistText(j agentJob, exe, repo string) ([]byte, error) {
	var b bytes.Buffer
	err := plist.Execute(&b, struct {
		agentJob
		Args            []string
		Log, Path, Home string
	}{j, []string{exe, "--repo", repo, j.Command}, logFile, basePath, home})
	return b.Bytes(), err
}

func plistPath(label string) string {
	return filepath.Join(home, "Library/LaunchAgents", label+".plist")
}

func guiDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func (r *Repo) agentsInstall() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	for _, j := range agentJobs {
		text, err := plistText(j, exe, r.Name)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(plistPath(j.Label), text); err != nil {
			return err
		}
		run(r.ctx, cmdOpts{mayFail: true}, "launchctl", "bootout", guiDomain()+"/"+j.Label)
		if _, err := run(r.ctx, cmdOpts{}, "launchctl", "bootstrap", guiDomain(), plistPath(j.Label)); err != nil {
			return err
		}
		say("%s: loaded", j.Label)
	}
	return nil
}

func agentsUninstall(ctx context.Context) error {
	for _, j := range agentJobs {
		run(ctx, cmdOpts{mayFail: true}, "launchctl", "bootout", guiDomain()+"/"+j.Label)
		if err := os.Remove(plistPath(j.Label)); err != nil && !os.IsNotExist(err) {
			return err
		}
		say("%s: removed", j.Label)
	}
	return nil
}

func agentsStatus(ctx context.Context) []string {
	var out []string
	for _, j := range agentJobs {
		state := "not loaded"
		if _, err := run(ctx, cmdOpts{}, "launchctl", "print", guiDomain()+"/"+j.Label); err == nil {
			state = "loaded"
		}
		out = append(out, j.Label+": "+state)
	}
	return out
}
