package main

// What Linux does its own way: reflinks (btrfs, XFS), listings, /proc, notifications.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

var defaultLog = filepath.Join(envOr("XDG_STATE_HOME", filepath.Join(home, ".local/state")), "cow/cow.log")

// stepShell prefers bash: steps are written for a full shell, and sh is often dash.
func stepShell() string {
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "/bin/sh"
}

// platformClone copies a file, symlink or directory tree, sharing the files' blocks. Linux
// has no call for a whole tree. Modes and files' times are kept.
func platformClone(src, dst string) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch st.Mode().Type() {
	case 0:
		return reflink(src, dst)
	case fs.ModeSymlink:
		to, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(to, dst)
	case fs.ModeDir:
	default:
		return fmt.Errorf("clone %s: not a file, directory or symlink", src)
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	ents, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if err := platformClone(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return chmodLike(src, func(mode uint32) error { return unix.Chmod(dst, mode) })
}

func chmodLike(src string, set func(uint32) error) error {
	var st unix.Stat_t
	if err := unix.Lstat(src, &st); err != nil {
		return err
	}
	return set(st.Mode & 0o7777)
}

// noSharing remembers that the disk refused, so later files skip the attempt.
var noSharing atomic.Bool

func reflink(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(in.Fd()), &st); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if e := out.Close(); err == nil {
			err = e
		}
		if err != nil {
			os.Remove(dst)
		}
	}()
	shared := false
	if !noSharing.Load() {
		switch err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); {
		case err == nil:
			shared = true
		case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTTY), errors.Is(err, unix.ENOSYS),
			errors.Is(err, unix.EINVAL), errors.Is(err, unix.EXDEV):
			noSharing.Store(allowFullCopies)
		default:
			return fmt.Errorf("reflink %s -> %s: %w", src, dst, err)
		}
	}
	if !shared {
		if !allowFullCopies {
			return fmt.Errorf("reflink %s -> %s: %w", src, dst, errNoSharing)
		}
		if _, err := io.Copy(out, in); err != nil {
			return err
		}
	}
	if err := unix.Fchmod(int(out.Fd()), st.Mode&0o7777); err != nil {
		return err
	}
	return unix.UtimesNanoAt(unix.AT_FDCWD, dst, []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW)
}

// settled is the time now, for files cow has just finished with. Linux stamps files with
// the clock's last tick (up to 10 ms ago), so it waits until any later write is sure to get
// a later ctime.
func settled() time.Time {
	now := time.Now()
	time.Sleep(25 * time.Millisecond)
	return now
}

// listDir reads a directory's entries with their types, sizes and times. Sorted by name.
func listDir(path string, private bool) ([]entry, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	d := os.NewFile(uintptr(fd), path)
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	out := make([]entry, 0, len(names))
	for _, name := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return nil, &fs.PathError{Op: "stat", Path: filepath.Join(path, name), Err: err}
		}
		e := entry{Name: name, Kind: kindOther, Mode: st.Mode & 0o7777, ctime: st.Ctim.Nano()}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			e.Kind, e.Size, e.Mtime = kindFile, st.Size, st.Mtim.Nano()
			if private {
				e.private = privateOf(filepath.Join(path, name), st.Size, st.Blocks*512)
			}
		case unix.S_IFDIR:
			e.Kind = kindDir
		case unix.S_IFLNK:
			e.Kind, e.Mode = kindLink, 0
			if e.Link, err = os.Readlink(filepath.Join(path, name)); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// privateOf sums the extents of a file that no other file shares (FIEMAP), at most what it
// has allocated. When the disk can't say, that is all of it.
func privateOf(path string, size, allocated int64) int64 {
	const (
		fsIocFiemap  = 0xC020660B
		extentLast   = 0x1
		extentInline = 0x200 // kept in the metadata (btrfs, small files): its bytes, not a block
		extentShared = 0x2000
		maxExtents   = 64
	)
	type extent struct {
		logical, physical, length uint64
		_                         [2]uint64
		flags                     uint32
		_                         [3]uint32
	}
	type fiemap struct {
		start, length                 uint64
		flags, mapped, count, reserve uint32
		extents                       [maxExtents]extent
	}
	if allocated == 0 {
		return 0
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return allocated
	}
	defer unix.Close(fd)
	var sum int64
	for start := uint64(0); ; {
		m := fiemap{start: start, length: math.MaxUint64 - start, count: maxExtents}
		if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsIocFiemap, uintptr(unsafe.Pointer(&m))); e != 0 {
			return allocated
		}
		if m.mapped == 0 {
			return min(sum, allocated)
		}
		for _, x := range m.extents[:m.mapped] {
			if x.flags&extentInline != 0 {
				return min(size, allocated)
			}
			if x.flags&extentShared == 0 {
				sum += int64(x.length)
			}
			if x.flags&extentLast != 0 {
				return min(sum, allocated)
			}
			start = x.logical + x.length
		}
	}
}

// renameNew renames atomically and never replaces. False when src vanished or dst exists.
func renameNew(src, dst string) (bool, error) {
	err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EEXIST) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("rename %s -> %s: %w", src, dst, err)
	}
	return true, nil
}

// ---------- processes ----------

func pids() []int {
	names, _ := os.ReadDir("/proc")
	var out []int
	for _, n := range names {
		if pid, err := strconv.Atoi(n.Name()); err == nil {
			out = append(out, pid)
		}
	}
	return out
}

func processes(context.Context) map[int]proc {
	out := map[int]proc{}
	for _, pid := range pids() {
		dir := filepath.Join("/proc", strconv.Itoa(pid))
		stat, err := os.ReadFile(filepath.Join(dir, "stat"))
		if err != nil {
			continue
		}
		// pid (name) state ppid ...; the name may hold spaces and parentheses.
		open, end := bytes.IndexByte(stat, '('), bytes.LastIndexByte(stat, ')')
		if open < 0 || end < open {
			continue
		}
		f := strings.Fields(string(stat[end+1:]))
		if len(f) < 2 {
			continue
		}
		ppid, _ := strconv.Atoi(f[1])
		args, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		out[pid] = proc{ppid, string(stat[open+1 : end]), strings.ReplaceAll(string(args), "\x00", " ")}
	}
	return out
}

// processCwds maps pid to cwd for every process this user can see.
func processCwds(context.Context) (map[int]string, error) {
	out := map[int]string{}
	for _, pid := range pids() {
		if cwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd")); err == nil {
			out[pid] = cwd
		}
	}
	if out[os.Getpid()] == "" { // this process has one: an answer without it is a failed lookup
		return nil, errors.New("/proc doesn't show which directories processes are in")
	}
	return out, nil
}

func procName(_ context.Context, pid int) string {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	if err != nil {
		return "?"
	}
	return strings.TrimSpace(string(b))
}

// notify shows a banner where there is a desktop to show it.
func notify(ctx context.Context, title, msg string) {
	if _, err := exec.LookPath("notify-send"); err == nil {
		run(ctx, cmdOpts{mayFail: true}, "notify-send", "--app-name=cow", title, msg)
	}
}

// setBackground lets everything else go first: lowest CPU priority for this process and
// what it starts. Linux keeps it per thread, and new threads and processes inherit it.
func setBackground() {
	tasks, _ := os.ReadDir("/proc/self/task")
	for _, t := range tasks {
		if tid, err := strconv.Atoi(t.Name()); err == nil {
			unix.Setpriority(unix.PRIO_PROCESS, tid, 19)
		}
	}
}

// uptime is the time since boot. Huge when it can't be read, so nothing waits on it.
func uptime() time.Duration {
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err != nil {
		return math.MaxInt64
	}
	return time.Duration(si.Uptime) * time.Second
}
