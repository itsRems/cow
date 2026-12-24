package main

// The golden worktree (warmed checkout of the base), its spares, recycling, and the trash.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// ---------- golden ----------

type golden struct {
	Gen        int                `json:"gen"`
	Commit     string             `json:"commit"`
	CreatedAt  int64              `json:"created_at"`
	PristineAt float64            `json:"pristine_at"`
	FullAt     int64              `json:"full_at"` // when it was last built from nothing
	How        string             `json:"how"`
	Admin      string             `json:"admin"`
	Steps      map[string]float64 `json:"steps"`
	TotalS     float64            `json:"total_s"`

	dir, path string
}

// currentGolden is nil when there is none yet.
func (r *Repo) currentGolden() *golden {
	gen, err := os.Readlink(filepath.Join(r.goldenDir(), "current"))
	if err != nil {
		return nil
	}
	g := &golden{dir: filepath.Join(r.goldenDir(), gen)}
	g.path = filepath.Join(g.dir, r.Subdir)
	if readJSON(filepath.Join(g.dir, "meta.json"), g) != nil || !isDir(g.path) {
		return nil
	}
	if g.FullAt == 0 {
		g.FullAt = g.CreatedAt
	}
	return g
}

func (r *Repo) generations() []int {
	var out []int
	for _, n := range visible(r.goldenDir()) {
		if g, err := strconv.Atoi(n); err == nil {
			out = append(out, g)
		}
	}
	sort.Ints(out)
	return out
}

func (r *Repo) fetchBase() (string, error) {
	_, err := git(r.ctx, r.Repo, "fetch", "--no-tags", "-q", "--no-write-fetch-head", r.Remote,
		"+refs/heads/"+r.Base+":"+r.baseRef())
	if err != nil {
		return "", err
	}
	return git(r.ctx, r.Repo, "rev-parse", r.baseRef())
}

// manifestOf is the golden's file list, read once per generation: every clone and sync
// starts from it.
func manifestOf(g *golden) (manifest, error) {
	p := filepath.Join(g.dir, "manifest.gob")
	if m, err := loadManifest(p); err == nil {
		return m, nil
	}
	m, err := scan(g.path, ".git")
	if err != nil {
		return nil, err
	}
	return m, m.save(p)
}

// staleSteps returns the warm steps whose inputs differ between two commits, and the names
// of those that can't run in wt because none of their inputs exist there (a branch older
// than the step: running it would only fail).
func (r *Repo) staleSteps(wt, from, to string) (due []step, skipped []string) {
	for _, s := range r.Warm {
		if !changedBetween(r.ctx, wt, from, to, s.Watch) {
			continue
		}
		present := len(s.Watch) == 0
		for _, w := range s.Watch {
			present = present || exists(filepath.Join(wt, w))
		}
		if present {
			due = append(due, s)
		} else {
			skipped = append(skipped, s.Name)
		}
	}
	return due, skipped
}

// buildGolden is a var so a test can make it fail.
var buildGolden = (*Repo).build

// refresh brings the golden to the base's tip: carried forward from the current one, or
// built from nothing when forced, when there is none, or when the last full build is old.
// It returns nil when another refresh is running.
func (r *Repo) refresh(force bool) (*golden, error) {
	if err := r.ensureDirs(); err != nil {
		return nil, err
	}
	unlock, ok, err := tryLock(r.state("refresh.lock"))
	if err != nil {
		return nil, err
	}
	if !ok {
		say("a golden refresh is already running")
		return nil, nil
	}
	defer unlock()
	target, err := r.fetchBase()
	if err != nil {
		return nil, err
	}
	// The pack is read from the base just fetched.
	if r, err = loadRepo(r.ctx, r.Name); err != nil {
		return nil, err
	}
	cur := r.currentGolden()
	if cur != nil && cur.Commit == target && !force {
		say("golden %d is already at %s", cur.Gen, target[:9])
		return cur, nil
	}
	if free := freeBytes(r.Root); free < gbToBytes(r.RefreshMinGB) {
		return nil, refuse("%s free; a golden refresh needs %g GB. Free space first (cow list --size).",
			gb(free), r.RefreshMinGB)
	}
	if err := r.checkCloning(); err != nil {
		return nil, err
	}
	var g *golden
	if cur != nil && !force && time.Since(time.Unix(cur.FullAt, 0)) < hours(r.RefreshFullEveryH) {
		if g, err = buildGolden(r, target, cur); err != nil {
			if r.ctx.Err() != nil {
				return nil, err
			}
			logEvent("golden-forward-failed", "error", err)
			say("carrying the golden forward failed (%v); building it from nothing", err)
			g = nil
		}
	}
	if g == nil {
		if g, err = buildGolden(r, target, nil); err != nil {
			return nil, err
		}
	}
	link := filepath.Join(r.goldenDir(), "current")
	tmp := link + ".tmp" + randHex(4)
	if err := os.Symlink(strconv.Itoa(g.Gen), tmp); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, link); err != nil {
		return nil, err
	}
	logEvent("golden", "gen", g.Gen, "commit", target, "total_s", g.TotalS, "steps", g.Steps, "how", g.How)
	say("golden %d ready in %g s (%s)", g.Gen, g.TotalS, g.How)
	// The last generation's golden and spares are nearly the new one: they become its spares.
	if err := r.discardSpares(g.Gen); err != nil {
		return nil, err
	}
	unlockGolden, err := waitLock(r.ctx, r.state("golden.lock"), unix.LOCK_EX) // no clone reads them now
	if err != nil {
		return nil, err
	}
	defer unlockGolden()
	for _, old := range r.generations() {
		if old != g.Gen {
			if err := r.retireGolden(filepath.Join(r.goldenDir(), strconv.Itoa(old)), true); err != nil {
				return nil, err
			}
		}
	}
	return g, nil
}

// build makes the next generation at target, from a clone of cur, or from nothing.
func (r *Repo) build(target string, cur *golden) (g *golden, err error) {
	gen := 1
	if gens := r.generations(); len(gens) > 0 {
		gen = gens[len(gens)-1] + 1
	}
	g = &golden{Gen: gen, Commit: target, How: "from nothing", Steps: map[string]float64{},
		dir: filepath.Join(r.goldenDir(), strconv.Itoa(gen))}
	g.path = filepath.Join(g.dir, r.Subdir)
	logPath := r.state("logs", fmt.Sprintf("golden-%d.log", gen))
	dir := g.dir // a failing return clears g
	defer func() {
		if err == nil {
			return
		}
		say("golden %d failed; removing it", gen)
		if exists(dir) {
			if e := r.cleanup().retireGolden(dir, false); e != nil {
				logEvent("golden-cleanup-failed", "gen", gen, "error", e)
			}
		}
	}()
	t0 := time.Now()
	due := r.Warm
	if cur == nil {
		say("building golden %d at %s from nothing (log: %s)", gen, target[:9], logPath)
		if err := os.Mkdir(g.dir, 0o755); err != nil {
			return nil, err
		}
		if _, err := r.gitNoHooks(r.Repo, "worktree", "add", "--detach", "--lock", "--reason",
			"cow golden", g.path, target); err != nil {
			return nil, err
		}
	} else {
		say("building golden %d at %s (log: %s)", gen, target[:9], logPath)
		g.How, g.FullAt = "carried forward", cur.FullAt
		if due, err = r.carryForward(g, cur); err != nil {
			return nil, err
		}
	}
	for _, s := range due {
		say("  warm %s", s.Name)
		took, err := shStep(r.ctx, s.Run, g.path, logPath, 30*time.Minute)
		if err != nil {
			return nil, err
		}
		g.Steps[s.Name] = round1(took)
	}
	if err := r.shareAll(g); err != nil {
		return nil, err
	}
	now := settled()
	g.CreatedAt, g.PristineAt, g.TotalS = now.Unix(), epoch(now), round1(now.Sub(t0))
	if g.FullAt == 0 {
		g.FullAt = g.CreatedAt
	}
	g.Admin = adminDir(g.path)
	if _, err := manifestOf(g); err != nil {
		return nil, err
	}
	return g, writeJSON(filepath.Join(g.dir, "meta.json"), g)
}

// gitNoHooks runs git with hooks off: the golden must stay exactly the commit. A
// post-checkout hook that edits a tracked file and hides it with skip-worktree would make
// every later checkout of a branch that changes that file abort.
func (r *Repo) gitNoHooks(dir string, args ...string) (string, error) {
	return gitFor(r.ctx, 10*time.Minute, dir, append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
}

// carryForward puts a copy of cur at g, checks out g's commit, and returns the warm steps
// that have to run again.
func (r *Repo) carryForward(g, cur *golden) ([]step, error) {
	// Not one of the ready spares: a `cow new` may want them while the steps run.
	from, err := r.makeSpare(cur, g.dir, true, r.gentle())
	if err != nil {
		return nil, err
	}
	adm, err := registerWorktree(r.gitDir(), g.path, fmt.Sprintf("cow-golden-%d", g.Gen), from.Commit,
		filepath.Join(g.dir, "index"))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(adm, "locked"), []byte("cow golden\n"), 0o644); err != nil {
		return nil, err
	}
	if err := dropSpareFiles(g.dir); err != nil {
		return nil, err
	}
	if _, err := r.gitNoHooks(g.path, "checkout", "-q", "--detach", g.Commit); err != nil {
		return nil, err
	}
	left, err := statusLines(r.ctx, g.path)
	if err != nil {
		return nil, err
	}
	if len(left) > 0 { // e.g. the base stopped ignoring something the last golden generated
		return nil, fmt.Errorf("%d file(s) don't match %s, e.g. %s", len(left), g.Commit[:9], left[0][3:])
	}
	due, _ := r.staleSteps(g.path, from.Commit, g.Commit)
	return due, r.ctx.Err() // an interrupted diff counts as changed
}

func (r *Repo) retireGolden(dir string, reuse bool) error {
	path := filepath.Join(dir, r.Subdir)
	name := "golden-" + filepath.Base(dir)
	if reuse {
		var g golden
		readJSON(filepath.Join(dir, "meta.json"), &g)
		if kept, err := r.recycleWorktree(path, name, g.PristineAt); err != nil {
			return err
		} else if kept {
			return removeTree(r.ctx, dir, r.goldenDir())
		}
	}
	if exists(filepath.Join(path, ".git")) {
		git(r.ctx, r.Repo, "worktree", "unlock", path)
		if r.worktreeToTrash(path, name) {
			return removeTree(r.ctx, dir, r.goldenDir())
		}
	}
	return r.trash(dir, name)
}

// ---------- recycling ----------
//
// Deleting a worktree and cloning the next one touches every file twice. A removed tree is
// already almost a spare, so it is kept, and syncTree replaces only what differs.

type recycledMeta struct {
	PristineAt float64 `json:"pristine_at"`
	From       string  `json:"from"`
}

// recyclable lists the kept trees, oldest first.
func (r *Repo) recyclable() []string {
	names := visible(r.recycleDir())
	for i, n := range names {
		names[i] = filepath.Join(r.recycleDir(), n)
	}
	return names
}

func (r *Repo) canKeepMore() bool { return len(r.recyclable()) < r.Spares+r.RecycleKeep }

func (r *Repo) belowFloor() bool { return freeBytes(r.Root) < gbToBytes(r.FloorGB) }

// recycleWorktree unregisters a worktree nobody needs and keeps its files for a spare.
// False: not kept (enough are waiting, the disk is low, or its age is unknown), and nothing
// was changed.
func (r *Repo) recycleWorktree(wt, label string, pristineAt float64) (bool, error) {
	if pristineAt == 0 || !inside(wt, r.Root) || !r.canKeepMore() || r.belowFloor() {
		return false, nil
	}
	if ok, err := unregisterWorktree(r.gitDir(), wt); !ok || err != nil {
		return false, err
	}
	return true, r.keepTree(wt, label, pristineAt)
}

// keepTree moves a tree into the recycle dir, under a name starting with a dot until it is
// complete.
func (r *Repo) keepTree(tree, label string, pristineAt float64) error {
	name := fmt.Sprintf("%d-%s-%s", time.Now().Unix(), label, randHex(3))
	tmp := filepath.Join(r.recycleDir(), "."+name)
	if err := writeJSON(filepath.Join(tmp, "meta.json"), recycledMeta{pristineAt, label}); err != nil {
		return err
	}
	if err := os.Rename(tree, filepath.Join(tmp, r.Subdir)); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(r.recycleDir(), name))
}

func (r *Repo) trimRecyclable() error {
	kept := r.recyclable()
	n := len(kept) - r.RecycleKeep
	if r.belowFloor() {
		n = len(kept)
	}
	for i := 0; i < n; i++ {
		if err := r.trash(kept[i], "recycle-"+filepath.Base(kept[i])); err != nil {
			return err
		}
	}
	return nil
}

// ---------- spares ----------

// spare is a copy of the golden that no one uses yet: <dir>/{<subdir>, index, meta.json}.
type spare struct {
	Gen        int     `json:"gen"`
	Commit     string  `json:"commit"`
	CreatedAt  int64   `json:"created_at"`
	PristineAt float64 `json:"pristine_at"` // its files were last known to be cow's own copy
	CloneS     float64 `json:"clone_s"`
	How        string  `json:"how"`
	Replaced   int     `json:"replaced,omitempty"`
}

type spareDir struct {
	gen int
	dir string
}

// spareDirs lists the spares, newest generation first.
func (r *Repo) spareDirs() []spareDir {
	var out []spareDir
	for _, n := range visible(r.sparesDir()) {
		gen, _, _ := strings.Cut(n, "-")
		if g, err := strconv.Atoi(gen); err == nil {
			out = append(out, spareDir{g, filepath.Join(r.sparesDir(), n)})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].gen > out[j].gen })
	return out
}

func (r *Repo) sparesReady(gen int) int {
	n := 0
	for _, s := range r.spareDirs() {
		if s.gen == gen {
			n++
		}
	}
	return n
}

// gentle is a pause for background clones: rest half as long as the calls took. Not while
// a `cow new` is waiting for this spare.
func (r *Repo) gentle() pauser {
	want := r.state("want-spare")
	var owed time.Duration
	return func(took time.Duration) {
		owed += took / 2
		if owed < 20*time.Millisecond { // thousands of tiny sleeps would each overshoot by 1-2 ms
			return
		}
		rest := min(owed, 100*time.Millisecond)
		owed = 0
		if st, err := os.Stat(want); err != nil || time.Since(st.ModTime()) >= 5*time.Second {
			time.Sleep(rest)
		}
	}
}

// fillTree puts a copy of the golden at dest: a recycled tree brought back in line, or a
// clone.
func (r *Repo) fillTree(g *golden, m manifest, dest string, reuse bool, s *spare, pause pauser) error {
	var kept []string
	if reuse {
		kept = r.recyclable()
	}
	for _, d := range kept {
		var meta recycledMeta
		if readJSON(filepath.Join(d, "meta.json"), &meta) != nil || meta.PristineAt == 0 {
			continue
		}
		if ok, err := renameNew(filepath.Join(d, r.Subdir), dest); err != nil {
			return err
		} else if !ok {
			continue
		}
		if err := removeTree(r.ctx, d, r.recycleDir()); err != nil {
			return err
		}
		n, err := syncTree(r.ctx, g.path, dest, m, fromEpoch(meta.PristineAt), m[""].Count/5+100, pause)
		if err == nil {
			s.How, s.Replaced = "recycled", n
			return nil
		}
		if r.ctx.Err() != nil {
			return err
		}
		logEvent("recycle-gave-up", "tree", filepath.Base(d), "error", err)
		if err := r.trash(dest, "recycle-gave-up"); err != nil {
			return err
		}
	}
	s.How = "cloned"
	return cloneTree(r.ctx, g.path, dest, m, "", pause)
}

// makeSpare makes a spare of the golden at dest ("": in the spares dir).
//
// The index is the golden's, refreshed against the copy's files, so the worktree that
// claims it starts with a clean, current index. A spare holds no .git file, so no git
// command run inside one can touch the golden.
func (r *Repo) makeSpare(g *golden, dest string, reuse bool, pause pauser) (s *spare, err error) {
	tmp := filepath.Join(r.sparesDir(), fmt.Sprintf(".making-%d-%s", g.Gen, randHex(4)))
	if err := os.Mkdir(tmp, 0o755); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil && exists(tmp) {
			removeTree(r.cleanup().ctx, tmp, r.sparesDir())
		}
	}()
	t := time.Now()
	s = &spare{Gen: g.Gen, Commit: g.Commit}
	tree, index := filepath.Join(tmp, r.Subdir), filepath.Join(tmp, "index")
	if err := r.copyGolden(g, tree, index, reuse, s, pause); err != nil {
		return nil, err
	}
	s.CloneS = round1(time.Since(t))

	gitIn := func(mayFail bool, args ...string) (cmdResult, error) {
		o := cmdOpts{timeout: 10 * time.Minute, mayFail: mayFail, env: []string{"GIT_INDEX_FILE=" + index}}
		return run(r.ctx, o, append([]string{"git", "--git-dir=" + r.gitDir(), "--work-tree=" + tree}, args...)...)
	}
	// Anything that marked golden files skip-worktree (a script run over every worktree of
	// the repo) is undone here, so a spare is always exactly the commit.
	ls, err := gitIn(false, "ls-files", "-v")
	if err != nil {
		return nil, err
	}
	var flagged []string
	for _, l := range strings.Split(ls.out, "\n") {
		if p, ok := strings.CutPrefix(l, "S "); ok {
			flagged = append(flagged, p)
		}
	}
	if len(flagged) > 0 {
		if _, err := gitIn(false, append([]string{"update-index", "--no-skip-worktree", "--"}, flagged...)...); err != nil {
			return nil, err
		}
		if _, err := gitIn(false, append([]string{"checkout-index", "-f", "--"}, flagged...)...); err != nil {
			return nil, err
		}
		logEvent("spare-normalized", "paths", flagged)
	}
	if _, err := gitIn(true, "update-index", "-q", "--refresh"); err != nil {
		return nil, err
	}
	if s.How == "recycled" {
		// syncTree should make a difference impossible; git's own hashes get the last word.
		diff, err := gitIn(true, "diff-files", "--quiet")
		if err != nil {
			return nil, err
		}
		if diff.code != 0 {
			logEvent("recycle-mismatch", "gen", g.Gen)
			if err := r.trash(tmp, "recycle-mismatch"); err != nil {
				return nil, err
			}
			return r.makeSpare(g, dest, false, pause)
		}
	}
	now := settled()
	s.CreatedAt, s.PristineAt = now.Unix(), epoch(now)
	if err := writeJSON(filepath.Join(tmp, "meta.json"), s); err != nil {
		return nil, err
	}
	if dest == "" {
		dest = filepath.Join(r.sparesDir(), fmt.Sprintf("%d-%s", g.Gen, randHex(4)))
	}
	if ok, err := renameNew(tmp, dest); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("%s already exists", dest)
	}
	logEvent("spare", "gen", g.Gen, "s", round1(now.Sub(t)), "files_s", s.CloneS, "how", s.How,
		"replaced", s.Replaced)
	return s, nil
}

// copyGolden copies the golden's files and index while holding off its removal.
func (r *Repo) copyGolden(g *golden, tree, index string, reuse bool, s *spare, pause pauser) error {
	unlock, err := waitLock(r.ctx, r.state("golden.lock"), unix.LOCK_SH)
	if err != nil {
		return err
	}
	defer unlock()
	m, err := manifestOf(g)
	if err != nil {
		return err
	}
	if err := r.fillTree(g, m, tree, reuse, s, pause); err != nil {
		return err
	}
	return cloneFile(filepath.Join(g.Admin, "index"), index)
}

// dropSpareFiles removes what a claimed spare holds beside its tree.
func dropSpareFiles(dir string) error {
	for _, n := range []string{"index", "meta.json"} {
		if err := os.Remove(filepath.Join(dir, n)); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) fillSpares() (made int, err error) {
	gen := 0
	for {
		// Let go between spares, so a waiting `cow new` can take the one just made.
		more, err := r.fillOne(&gen)
		if err != nil {
			return made, err
		}
		if !more {
			break
		}
		made++
	}
	if made > 0 {
		logEvent("spares", "made", made, "gen", gen)
	}
	return made, nil
}

func (r *Repo) fillOne(gen *int) (bool, error) {
	unlock, ok, err := tryLock(r.state("spares.lock"))
	if !ok || err != nil {
		return false, err
	}
	defer unlock()
	g := r.currentGolden()
	if g == nil {
		return false, nil
	}
	*gen = g.Gen
	if r.sparesReady(g.Gen) >= r.Spares {
		return false, r.trimRecyclable()
	}
	if freeBytes(r.Root) < gbToBytes(r.SpareMinGB) {
		logEvent("spares-skipped", "reason", "low disk")
		return false, r.trimRecyclable()
	}
	_, err = r.makeSpare(g, "", true, r.gentle())
	return err == nil, err
}

// claimSpare atomically moves the newest spare to dest. Nil when there is none.
func (r *Repo) claimSpare(dest string) (*spare, error) {
	for _, d := range r.spareDirs() {
		var s spare
		if readJSON(filepath.Join(d.dir, "meta.json"), &s) != nil {
			continue
		}
		if ok, err := renameNew(d.dir, dest); err != nil {
			return nil, err
		} else if ok {
			return &s, nil
		}
		if exists(dest) {
			return nil, refuse("%s already exists", dest)
		}
	}
	return nil, nil
}

// spareOrClone puts a spare at dest and reports whether one was ready. With none left, one
// is made here, one at a time across all cow commands: several clones at once each take
// several times longer.
func (r *Repo) spareOrClone(g *golden, dest string) (s *spare, ready bool, err error) {
	if s, err = r.claimSpare(dest); s != nil || err != nil {
		return s, true, err
	}
	say("no spare ready: making one now (~15 s)")
	for {
		unlock, ok, err := tryLock(r.state("spares.lock"))
		if err != nil {
			return nil, false, err
		}
		s, err := r.claimSpare(dest)
		if ok {
			if s == nil && err == nil {
				s, err = r.makeSpare(g, dest, true, nil)
			}
			unlock()
		}
		if s != nil || err != nil {
			return s, false, err
		}
		// Tells a background fill to hurry.
		if err := os.WriteFile(r.state("want-spare"), nil, 0o644); err != nil {
			return nil, false, err
		}
		select {
		case <-r.ctx.Done():
			return nil, false, r.ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// discardSpares retires every spare that isn't of generation keep.
func (r *Repo) discardSpares(keep int) error {
	for _, d := range r.spareDirs() {
		if d.gen == keep {
			continue
		}
		name := "spare-" + filepath.Base(d.dir)
		var s spare
		readJSON(filepath.Join(d.dir, "meta.json"), &s)
		// Out of reach of claimSpare first: one rename, then it is ours to take apart.
		mine := filepath.Join(r.sparesDir(), ".retiring-"+randHex(4))
		if ok, err := renameNew(d.dir, mine); err != nil {
			return err
		} else if !ok {
			continue
		}
		if s.PristineAt == 0 || !r.canKeepMore() {
			if err := r.trash(mine, name); err != nil {
				return err
			}
			continue
		}
		if err := r.keepTree(filepath.Join(mine, r.Subdir), name, s.PristineAt); err != nil {
			return err
		}
		if err := removeTree(r.ctx, mine, r.sparesDir()); err != nil {
			return err
		}
	}
	return nil
}

// ---------- trash ----------

func (r *Repo) trashName(label string) string {
	return filepath.Join(r.trashDir(), fmt.Sprintf("%d-%s-%s", time.Now().Unix(), label, randHex(3)))
}

// trash moves a tree (inside root, not a registered worktree) to the trash: one rename.
func (r *Repo) trash(path, label string) error {
	if !inside(path, r.Root) {
		return fmt.Errorf("refusing to trash %s: not inside %s", path, r.Root)
	}
	if err := os.MkdirAll(r.trashDir(), 0o755); err != nil {
		return err
	}
	_, err := renameNew(path, r.trashName(label))
	return err
}

// worktreeToTrash is `git worktree move` into the trash: a rename that keeps git's
// registration right. False when git wouldn't.
func (r *Repo) worktreeToTrash(wt, label string) bool {
	holder := r.trashName(label)
	err := os.MkdirAll(holder, 0o755)
	if err == nil {
		_, err = git(r.ctx, r.Repo, "worktree", "move", wt, filepath.Join(holder, r.Subdir))
	}
	if err != nil {
		logEvent("trash-move-failed", "path", wt, "error", err)
		os.Remove(holder)
	}
	return err == nil
}

// sweepLeftovers trashes trees a killed cow (or a crash of the Mac) left half made, after a
// day.
func (r *Repo) sweepLeftovers() error {
	for _, top := range []string{r.sparesDir(), r.recycleDir(), r.sharedDir()} {
		ents, err := os.ReadDir(top)
		if err != nil {
			return err
		}
		for _, e := range ents {
			st, err := e.Info()
			if errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(e.Name(), ".") {
				continue // just finished and renamed, or complete
			} else if err != nil {
				return err
			}
			if time.Since(st.ModTime()) > 24*time.Hour {
				if err := r.trash(filepath.Join(top, e.Name()), "leftover-"+e.Name()[1:]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// drainTrash deletes everything in the trash. Registered worktrees go through `git worktree
// remove`.
func (r *Repo) drainTrash() error {
	unlock, ok, err := tryLock(r.state("drain.lock"))
	if !ok || err != nil {
		return err
	}
	defer unlock()
	ents, _ := os.ReadDir(r.trashDir())
	for _, e := range ents {
		holder := filepath.Join(r.trashDir(), e.Name())
		wt := filepath.Join(holder, r.Subdir)
		if adm := adminDir(wt); adm != "" && isDir(adm) {
			if !adminPointsAt(adm, wt) && !exists(adminTarget(adm)) {
				// Moved without git (a fallback rename): point the registration here first.
				git(r.ctx, r.Repo, "worktree", "repair", wt)
			}
			if adminPointsAt(adm, wt) {
				git(r.ctx, r.Repo, "worktree", "unlock", wt)
				gitFor(r.ctx, 30*time.Minute, r.Repo, "worktree", "remove", "--force", wt)
			}
		}
		if err := removeTree(r.ctx, holder, r.trashDir()); err != nil {
			return err
		}
	}
	if len(ents) > 0 {
		logEvent("trash-drained", "entries", len(ents))
	}
	return nil
}

func (r *Repo) drainInBackground() { detach("--repo", r.Name, "_drain") }

// upkeep is what every new and rm leaves for the background: spares first, for whoever is
// next, then a golden the base has moved past, so that only one worktree reruns its steps.
func (r *Repo) upkeep() error {
	_, err := r.fillSpares()
	if err == nil {
		if err = r.refreshIfDue(); err == nil {
			_, err = r.fillSpares()
		}
	}
	return errors.Join(err, r.drainTrash())
}

func (r *Repo) fillInBackground() { detach("--repo", r.Name, "_fill-spares") }
