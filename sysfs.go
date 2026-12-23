package main

// APFS primitives: clonefile(2), directory listings in bulk, bounded tree clones, tree
// sync, and deletes that refuse to leave the root.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// clonefile(2) on a directory is one system call, and until it returns APFS holds up every
// other program that creates or renames a file on the volume. Measured on a 273k-entry
// tree: one call held up an unrelated 4 KB save for 10.7 s, and apps froze with it. So no
// call clones more than this many entries; bigger directories are made with mkdir and
// filled piece by piece.
var cloneMaxEntries = 256

const scanWorkers = 4

// cloneFile makes a copy-on-write clone of a file, symlink or directory tree in one call.
// dst must not exist, on the same APFS volume. A var so a test can watch the calls.
var cloneFile = func(src, dst string) error {
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
		return fmt.Errorf("clonefile %s -> %s: %w", src, dst, err)
	}
	return nil
}

// ---------- listing ----------

type kind byte

const (
	kindFile  kind = 'f'
	kindDir   kind = 'd'
	kindLink  kind = 'l'
	kindOther kind = 'o' // sockets, fifos, devices: never in a golden, always an extra
)

// entry is what a directory listing says about one of its entries.
type entry struct {
	Name    string
	Kind    kind
	Mode    uint32 // permission bits; 0 for links
	Size    int64  // files only
	Mtime   int64  // files only, ns
	Link    string // links only: the target
	ctime   int64  // ns; not part of a manifest
	private int64  // bytes no other file shares, when asked for
}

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

func join(rel, name string) string {
	if rel == "" {
		return name
	}
	return rel + "/" + name
}

// walk calls visit for "" and every directory visit returns, on a few goroutines at once.
// It stops at the first error.
func walk(workers int, visit func(rel string) ([]string, error)) error {
	var (
		mu     sync.Mutex
		cond   = sync.NewCond(&mu)
		stack  = []string{""}
		active int
		failed error
		wg     sync.WaitGroup
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mu.Lock()
			defer mu.Unlock()
			for {
				for len(stack) == 0 && active > 0 && failed == nil {
					cond.Wait()
				}
				if len(stack) == 0 || failed != nil {
					cond.Broadcast()
					return
				}
				rel := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				active++
				mu.Unlock()
				subs, err := visit(rel)
				mu.Lock()
				active--
				if err != nil && failed == nil {
					failed = err
				}
				stack = append(stack, subs...)
				cond.Broadcast()
			}
		}()
	}
	wg.Wait()
	return failed
}

// ---------- manifests ----------

// dirInfo is one directory of a finished tree.
type dirInfo struct {
	Path    string // relative; "" is the top
	Mode    uint32
	Count   int // entries in its whole subtree
	Entries []entry
}

// manifest is what a finished tree holds, so cloning it or comparing with it never walks
// it again.
type manifest map[string]*dirInfo

// scan reads a tree's manifest; skip names entries of the top directory to leave out.
func scan(top string, skip ...string) (manifest, error) {
	m := manifest{}
	var mu sync.Mutex
	st, err := os.Lstat(top)
	if err != nil {
		return nil, err
	}
	modes := map[string]uint32{"": uint32(st.Mode().Perm())}
	err = walk(scanWorkers, func(rel string) ([]string, error) {
		ents, err := listDir(filepath.Join(top, rel), false)
		if err != nil {
			return nil, err
		}
		if rel == "" {
			kept := ents[:0]
			for _, e := range ents {
				if !slices.Contains(skip, e.Name) {
					kept = append(kept, e)
				}
			}
			ents = kept
		}
		for i := range ents {
			ents[i].ctime = 0 // only a copy's own ctime means anything
		}
		var subs []string
		mu.Lock()
		defer mu.Unlock()
		m[rel] = &dirInfo{Path: rel, Entries: ents}
		for _, e := range ents {
			if e.Kind == kindDir {
				sub := join(rel, e.Name)
				modes[sub] = e.Mode
				subs = append(subs, sub)
			}
		}
		return subs, nil
	})
	if err != nil {
		return nil, err
	}
	for rel, d := range m {
		d.Mode = modes[rel]
	}
	m.count("")
	return m, nil
}

func (m manifest) count(rel string) int {
	d := m[rel]
	d.Count = len(d.Entries)
	for _, e := range d.Entries {
		if e.Kind == kindDir {
			d.Count += m.count(join(rel, e.Name))
		}
	}
	return d.Count
}

func loadManifest(path string) (manifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var dirs []*dirInfo
	if err := gob.NewDecoder(bytes.NewReader(b)).Decode(&dirs); err != nil {
		return nil, err
	}
	m := make(manifest, len(dirs))
	for _, d := range dirs {
		m[d.Path] = d
	}
	if m[""] == nil {
		return nil, fmt.Errorf("%s holds no top directory", path)
	}
	return m, nil
}

func (m manifest) save(path string) error {
	dirs := make([]*dirInfo, 0, len(m))
	for _, d := range m {
		dirs = append(dirs, d)
	}
	var b bytes.Buffer
	if err := gob.NewEncoder(&b).Encode(dirs); err != nil {
		return err
	}
	return writeFileAtomic(path, b.Bytes())
}

// ---------- cloning and syncing ----------

// pauser runs after every clone call with the time it took, so background work can leave
// gaps for everyone else. Nil means someone is waiting: no gaps.
type pauser func(took time.Duration)

// cloneTree clones src/rel to dst/rel in calls of at most cloneMaxEntries entries. dst/rel
// must not exist.
func cloneTree(ctx context.Context, src, dst string, m manifest, rel string, pause pauser) error {
	var made, calls []string
	stack := []string{rel}
	for len(stack) > 0 {
		r := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		d := m[r]
		if r != "" && d.Count < cloneMaxEntries {
			calls = append(calls, r)
			continue
		}
		if err := os.Mkdir(filepath.Join(dst, r), 0o755); err != nil {
			return err
		}
		made = append(made, r)
		for _, e := range d.Entries {
			if sub := join(r, e.Name); e.Kind == kindDir {
				stack = append(stack, sub)
			} else {
				calls = append(calls, sub)
			}
		}
	}
	// Two at once take about three quarters of the time and hold up other programs no
	// longer. Four gain nothing more.
	workers := 1
	if pause == nil {
		workers = 2
	}
	var next atomic.Int64
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for errs[w] == nil {
				i := int(next.Add(1)) - 1
				if i >= len(calls) {
					return
				}
				if errs[w] = ctx.Err(); errs[w] != nil {
					return
				}
				t := time.Now()
				errs[w] = cloneFile(filepath.Join(src, calls[i]), filepath.Join(dst, calls[i]))
				if pause != nil {
					pause(time.Since(t))
				}
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, r := range slices.Backward(made) { // modes last: a read-only directory can't be filled
		if err := unix.Chmod(filepath.Join(dst, r), m[r].Mode); err != nil {
			return err
		}
	}
	return nil
}

var errTooDifferent = errors.New("too different: a fresh clone costs less")

// dirDiff is what has to change in one directory to match the manifest.
type dirDiff struct {
	rel         string
	remove, put []entry // put: from the manifest
}

// syncTree turns dst, a used clone, back into an exact copy of src (whose manifest is m).
//
// Everything that differs is replaced with a fresh clone and everything src doesn't have
// is deleted. A file counts as untouched only when its size, mtime and mode match AND its
// ctime is not after pristineAt (when dst was last known to be cow's own copy): any write,
// even one that puts the old mtime back, moves the ctime, and nothing can set that back.
//
// Comparing only reads; with more than maxChanges differences (0: no limit) it returns
// errTooDifferent before it has changed anything. Returns how many entries it replaced or
// deleted.
func syncTree(ctx context.Context, src, dst string, m manifest, pristineAt time.Time, maxChanges int, pause pauser) (int, error) {
	limit := pristineAt.UnixNano()
	var (
		mu      sync.Mutex
		diffs   []dirDiff
		chmods  []string
		changes int
	)
	if st, err := os.Lstat(dst); err != nil {
		return 0, err
	} else if !st.IsDir() {
		return 0, fmt.Errorf("%s is not a directory", dst)
	} else if uint32(st.Mode().Perm()) != m[""].Mode {
		chmods = append(chmods, "")
	}
	err := walk(scanWorkers, func(rel string) ([]string, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		have, err := listDir(filepath.Join(dst, rel), false)
		if err != nil {
			return nil, err
		}
		want := m[rel].Entries
		diff := dirDiff{rel: rel}
		var subs, modes []string
		i, j := 0, 0
		for i < len(have) || j < len(want) { // both sorted by name
			switch {
			case j == len(want) || i < len(have) && have[i].Name < want[j].Name:
				diff.remove = append(diff.remove, have[i])
				i++
			case i == len(have) || want[j].Name < have[i].Name:
				diff.put = append(diff.put, want[j])
				j++
			default:
				h, w := have[i], want[j]
				i, j = i+1, j+1
				// A directory its owner can't list is replaced: there is no telling what is in it.
				if h.Kind == kindDir && w.Kind == kindDir && h.Mode&0o500 == 0o500 {
					sub := join(rel, h.Name)
					subs = append(subs, sub)
					if h.Mode != w.Mode {
						modes = append(modes, sub)
					}
					continue
				}
				if h.Kind == w.Kind && (h.Kind == kindLink && h.Link == w.Link ||
					h.Kind == kindFile && h.ctime <= limit && h.Size == w.Size &&
						h.Mtime == w.Mtime && h.Mode == w.Mode) {
					continue
				}
				diff.remove = append(diff.remove, h)
				diff.put = append(diff.put, w)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		chmods = append(chmods, modes...)
		if n := changesIn(diff); n > 0 {
			diffs = append(diffs, diff)
			changes += n
			if maxChanges > 0 && changes > maxChanges {
				return nil, errTooDifferent
			}
		}
		return subs, nil
	})
	if err != nil {
		return 0, err
	}
	for _, rel := range chmods {
		if err := unix.Chmod(filepath.Join(dst, rel), m[rel].Mode); err != nil {
			return 0, err
		}
	}
	for _, d := range diffs {
		if err := applyDiff(ctx, src, dst, m, d, pause); err != nil {
			return 0, err
		}
	}
	return changes, nil
}

func changesIn(d dirDiff) int {
	n := len(d.put)
	names := map[string]bool{}
	for _, e := range d.put {
		names[e.Name] = true
	}
	for _, e := range d.remove {
		if !names[e.Name] {
			n++
		}
	}
	return n
}

func applyDiff(ctx context.Context, src, dst string, m manifest, d dirDiff, pause pauser) (err error) {
	dir, mode := filepath.Join(dst, d.rel), m[d.rel].Mode
	if mode&0o700 != 0o700 { // read-only in the golden: open it up while working in it
		if err := unix.Chmod(dir, mode|0o700); err != nil {
			return err
		}
		defer func() {
			if e := unix.Chmod(dir, mode); err == nil {
				err = e
			}
		}()
	}
	for _, e := range d.remove {
		p := filepath.Join(dir, e.Name)
		if e.Kind == kindDir {
			err = removeTree(ctx, p, dst)
		} else {
			err = os.Remove(p)
		}
		if err != nil {
			return err
		}
	}
	for _, e := range d.put {
		sub := join(d.rel, e.Name)
		if e.Kind == kindDir {
			err = cloneTree(ctx, src, dst, m, sub, pause)
		} else {
			err = cloneFile(filepath.Join(src, sub), filepath.Join(dst, sub))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// ---------- sizes, space, deletes ----------

// privateBytes sums what deleting a tree would free: bytes its files share with no other.
func privateBytes(ctx context.Context, top string) int64 {
	var mu sync.Mutex
	var total int64
	walk(scanWorkers, func(rel string) ([]string, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ents, err := listDir(filepath.Join(top, rel), true)
		if err != nil {
			return nil, nil // gone or unreadable: count the rest
		}
		var subs []string
		var sum int64
		for _, e := range ents {
			if e.Kind == kindDir {
				subs = append(subs, join(rel, e.Name))
			} else if e.Kind == kindFile {
				sum += e.private
			}
		}
		mu.Lock()
		total += sum
		mu.Unlock()
		return subs, nil
	})
	return total
}

func freeBytes(path string) int64 {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

func gb(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

func gbToBytes(g float64) int64 { return int64(g * (1 << 30)) }

// realPath resolves symlinks in as much of path as exists.
func realPath(path string) string {
	path, _ = filepath.Abs(path)
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	dir := filepath.Dir(path)
	if dir == path {
		return path
	}
	return filepath.Join(realPath(dir), filepath.Base(path))
}

// inside reports whether path is strictly below root, after resolving symlinks.
func inside(path, root string) bool {
	p, r := realPath(path), strings.TrimRight(realPath(root), "/")
	return p != r && strings.HasPrefix(p, r+"/")
}

func isMount(path string) bool {
	var a, b unix.Stat_t
	if unix.Lstat(path, &a) != nil || unix.Lstat(filepath.Dir(path), &b) != nil {
		return false
	}
	return a.Mode&unix.S_IFMT == unix.S_IFDIR && a.Dev != b.Dev
}

// removeTree deletes a tree, but only one strictly inside root. It never follows symlinks
// and never crosses into another volume.
func removeTree(ctx context.Context, path, root string) error {
	st, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if st.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("refusing to delete symlink %s", path)
	}
	if !inside(path, root) {
		return fmt.Errorf("refusing to delete %s: not inside %s", path, root)
	}
	if !st.IsDir() {
		return os.Remove(path)
	}
	return removeDir(ctx, path)
}

func removeDir(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if isMount(path) {
		return fmt.Errorf("refusing to delete %s: it is a mount point", path)
	}
	st, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if st.Mode().Perm()&0o700 != 0o700 { // some node_modules ship read-only directories
		if err := os.Chmod(path, 0o755); err != nil {
			return err
		}
	}
	ents, err := listDir(path, false)
	if err != nil {
		return err
	}
	for _, e := range ents {
		p := filepath.Join(path, e.Name)
		if e.Kind == kindDir {
			err = removeDir(ctx, p)
		} else {
			err = unix.Unlink(p)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("delete %s: %w", p, err)
		}
	}
	if err := unix.Rmdir(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("delete %s: %w", path, err)
	}
	return nil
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
