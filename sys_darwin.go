package main

// What macOS does its own way: APFS clones, bulk listings, process lookups, notifications.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

var defaultLog = filepath.Join(home, "Library/Logs/cow.log")

func stepShell() string { return "/bin/zsh" }

// platformClone clones a file, symlink or whole directory in one clonefile(2) call.
func platformClone(src, dst string) error {
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
		return fmt.Errorf("clonefile %s -> %s: %w", src, dst, err)
	}
	return nil
}

// settled is the time now, for files cow has just finished with: any later write gets a
// later ctime.
func settled() time.Time { return time.Now() }

const (
	attrCmnReturned   = 0x80000000
	attrCmnError      = 0x20000000
	attrCmnName       = 0x00000001
	attrCmnObjtype    = 0x00000008
	attrCmnModtime    = 0x00000400
	attrCmnChgtime    = 0x00000800
	attrCmnAccessmask = 0x00020000
	attrFileDatalen   = 0x00000200
	attrExtPrivate    = 0x00000008
	optCmnExtended    = 0x00000020
	sysGetattrBulk    = 461
)

type attrList struct {
	bitmapcount, reserved                            uint16
	commonattr, volattr, dirattr, fileattr, forkattr uint32
}

var bulkBufs = sync.Pool{New: func() any { b := make([]byte, 256<<10); return &b }}

// listDir reads a directory with getattrlistbulk(2): names, types, sizes and times of many
// entries in one call, where readdir would need an lstat for each. Sorted by name.
func listDir(path string, private bool) ([]entry, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	defer unix.Close(fd)
	want := attrList{bitmapcount: 5,
		commonattr: attrCmnReturned | attrCmnError | attrCmnName | attrCmnObjtype |
			attrCmnModtime | attrCmnChgtime | attrCmnAccessmask,
		fileattr: attrFileDatalen}
	var opts uintptr
	if private {
		want.forkattr, opts = attrExtPrivate, optCmnExtended
	}
	bp := bulkBufs.Get().(*[]byte)
	defer bulkBufs.Put(bp)
	buf := *bp
	var out []entry
	for {
		n, _, e := unix.Syscall6(sysGetattrBulk, uintptr(fd), uintptr(unsafe.Pointer(&want)),
			uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), opts, 0)
		if e == unix.EINTR {
			continue
		}
		if e != 0 {
			return nil, &fs.PathError{Op: "getattrlistbulk", Path: path, Err: e}
		}
		if n == 0 {
			break
		}
		at := 0
		for i := 0; i < int(n); i++ {
			size := int(binary.LittleEndian.Uint32(buf[at:]))
			ent, err := parseEntry(buf[at : at+size])
			if err != nil {
				return nil, &fs.PathError{Op: "getattrlistbulk", Path: path, Err: err}
			}
			if ent.Kind == kindLink {
				if ent.Link, err = os.Readlink(filepath.Join(path, ent.Name)); err != nil {
					return nil, err
				}
			}
			out = append(out, ent)
			at += size
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// parseEntry decodes one record: its length, which attributes follow, then those, in the
// order of their bits and packed to 4 bytes.
func parseEntry(b []byte) (entry, error) {
	le := binary.LittleEndian
	common, file, fork := le.Uint32(b[4:]), le.Uint32(b[16:]), le.Uint32(b[20:])
	at := 24
	var e entry
	if common&attrCmnError != 0 {
		if code := le.Uint32(b[at:]); code != 0 {
			return e, unix.Errno(code)
		}
		at += 4
	}
	const need = attrCmnName | attrCmnObjtype | attrCmnModtime | attrCmnChgtime | attrCmnAccessmask
	if common&need != need {
		return e, fmt.Errorf("the volume returned only attributes %#x", common)
	}
	off, n := int(int32(le.Uint32(b[at:]))), int(le.Uint32(b[at+4:]))
	e.Name = string(bytes.TrimRight(b[at+off:at+off+n], "\x00"))
	at += 8
	switch le.Uint32(b[at:]) {
	case 1:
		e.Kind = kindFile
	case 2:
		e.Kind = kindDir
	case 5:
		e.Kind = kindLink
	default:
		e.Kind = kindOther
	}
	at += 4
	ns := func(o int) int64 { return int64(le.Uint64(b[o:]))*1e9 + int64(le.Uint64(b[o+8:])) }
	mtime := ns(at)
	e.ctime = ns(at + 16)
	at += 32
	mode := le.Uint32(b[at:]) & 0o7777
	at += 4
	if e.Kind != kindLink {
		e.Mode = mode
	}
	if file&attrFileDatalen != 0 {
		if e.Kind == kindFile {
			e.Size, e.Mtime = int64(le.Uint64(b[at:])), mtime
		}
		at += 8
	} else if e.Kind == kindFile {
		return e, errors.New("the volume returned no file size")
	}
	if fork&attrExtPrivate != 0 {
		e.private = int64(le.Uint64(b[at:]))
	}
	return e, nil
}

// renameNew renames atomically and never replaces. False when src vanished or dst exists.
func renameNew(src, dst string) (bool, error) {
	err := unix.RenamexNp(src, dst, unix.RENAME_EXCL)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EEXIST) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("rename %s -> %s: %w", src, dst, err)
	}
	return true, nil
}

// ---------- processes ----------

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
