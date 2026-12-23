package main

// Worktrees: new, rm, list, and the one safety check every removal goes through.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A --base that is a commit, not a branch.
var shaLike = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

const markerFile = ".cow.json"

var goodName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// marker is what cow records beside a worktree it made.
type marker struct {
	Name         string           `json:"name"`
	Branch       *string          `json:"branch"`
	PR           *int             `json:"pr"`
	CreatedAt    int64            `json:"created_at"`
	GoldenGen    int              `json:"golden_gen"`
	GoldenCommit string           `json:"golden_commit"`
	PristineAt   float64          `json:"pristine_at"`
	Reran        []string         `json:"reran"`
	Skipped      []string         `json:"skipped"`
	TimingsMS    map[string]int64 `json:"timings_ms"`
	TotalMS      int64            `json:"total_ms"`
}

func (r *Repo) isCow(name string) bool {
	st, err := os.Stat(filepath.Join(r.wtDir(name), markerFile))
	return err == nil && st.Mode().IsRegular()
}

func (r *Repo) worktrees() []string {
	return slices.DeleteFunc(visible(r.Root), func(n string) bool { return !r.isCow(n) })
}

func (r *Repo) marker(name string) (m marker) {
	readJSON(filepath.Join(r.wtDir(name), markerFile), &m)
	return m
}

func nameFor(branch string) string {
	return strings.Trim(notNameChars.ReplaceAllString(branch, "-"), "-.")
}

// ---------- safety ----------

// blockers says why this worktree must not be deleted. Empty means nothing would be lost.
//
// Lost would be: uncommitted or untracked files, a HEAD no remote ref (or the PR's head)
// contains, an operation in progress, a lock, or a process working inside it. Anything that
// can't be checked blocks too. cwds may be nil: it is looked up then.
//
// With firstOnly it stops at the first reason found. The checks run cheapest first, so the
// tick, which asks about the same worktrees every time, seldom gets to reading every file.
func (r *Repo) blockers(wt string, pr *pullRequest, cwds map[int]string, firstOnly bool) []string {
	if !isDir(wt) {
		return []string{wt + " is not there"}
	}
	var out []string
	for _, check := range []func() string{
		func() string {
			if ops := inProgress(wt); len(ops) > 0 {
				return "in progress: " + strings.Join(ops, ", ")
			}
			return ""
		},
		func() string {
			if isLocked(wt) {
				return "locked (git worktree lock)"
			}
			return ""
		},
		func() string {
			sha, err := headSHA(r.ctx, wt)
			if err != nil {
				return fmt.Sprintf("git can't read it: %v", err)
			}
			// The PR's head counts: it stays on GitHub after its branch is deleted.
			if !onRemote(r.ctx, wt, sha, r.Remote) && (pr == nil || pr.HeadRefOid != sha) {
				return fmt.Sprintf("HEAD %s is on no %s branch: unpushed commits", sha[:9], r.Remote)
			}
			return ""
		},
		func() string { return r.usedBy(wt, cwds) },
		func() string {
			lines, err := statusLines(r.ctx, wt)
			if err != nil {
				return fmt.Sprintf("git can't read it: %v", err)
			}
			if len(lines) > 0 {
				return fmt.Sprintf("%d uncommitted or untracked file(s), e.g. %s", len(lines), lines[0][3:])
			}
			return ""
		},
	} {
		if why := check(); why != "" {
			out = append(out, why)
			if firstOnly {
				break
			}
		}
	}
	return out
}

// usedBy names the processes working in a worktree or beside it, under <root>/<name>.
func (r *Repo) usedBy(wt string, cwds map[int]string) string {
	if cwds == nil {
		var err error
		if cwds, err = processCwds(r.ctx); err != nil {
			return fmt.Sprintf("can't tell whether it is in use: %v", err)
		}
	}
	pids := procsInside(filepath.Dir(wt), cwds)
	if len(pids) == 0 {
		return ""
	}
	sort.Ints(pids)
	var who []string
	for _, p := range pids[:min(5, len(pids))] {
		who = append(who, fmt.Sprintf("%s (%d)", procName(r.ctx, p), p))
	}
	return "in use by " + strings.Join(who, ", ")
}

// ---------- new ----------

type newOpts struct {
	name, base, detach string
	noFetch            bool
}

// newWorktree makes a worktree for spec (a branch, or pr:<n>) and returns its path.
func (r *Repo) newWorktree(spec string, o newOpts) (string, error) {
	t0 := time.Now()
	if err := r.ensureDirs(); err != nil {
		return "", err
	}
	m := marker{Name: o.name, Reran: []string{}, Skipped: []string{}, TimingsMS: map[string]int64{}}
	timed := func(what string, t time.Time) { m.TimingsMS[what] = time.Since(t).Milliseconds() }

	branch := spec
	if n, ok := strings.CutPrefix(spec, "pr:"); ok {
		num, err := strconv.Atoi(n)
		if err != nil {
			return "", refuse("bad PR number %q", n)
		}
		if branch, err = r.prBranch(num); err != nil {
			return "", err
		}
		m.PR = &num
		m.Name = orDefault(m.Name, "pr-"+n)
	}
	if o.detach != "" {
		branch = ""
	} else {
		m.Branch = &branch
	}
	m.Name = orDefault(m.Name, nameFor(spec))
	if !goodName.MatchString(m.Name) {
		return "", refuse("bad worktree name %q", m.Name)
	}
	d := r.wtDir(m.Name)
	if exists(d) {
		return "", refuse("%s exists; pick another --name", d)
	}
	if free := freeBytes(r.Root); free < gbToBytes(r.FloorGB) {
		return "", refuse("%s free, below the %g GB floor; refusing. Free space first: "+
			"`cow list --size` shows what each worktree holds.", gb(free), r.FloorGB)
	}
	g := r.currentGolden()
	if g == nil {
		return "", refuse("no golden yet; run `cow refresh`")
	}
	if branch != "" {
		if at, err := branchCheckedOutAt(r.ctx, r.Repo, branch); err != nil {
			return "", err
		} else if at != "" {
			return "", refuse("branch %s is already checked out at %s", branch, at)
		}
	}
	unlock, ok, err := tryLock(r.state("wt-" + m.Name + ".lock"))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", refuse("%s is busy (another cow command holds it)", m.Name)
	}
	defer unlock()
	local := branch != "" && refSHA(r.ctx, r.Repo, "refs/heads/"+branch) != ""

	// Fetch while the tree is put in place.
	base := strings.TrimPrefix(orDefault(o.base, r.Base), r.Remote+"/")
	commit := shaLike.MatchString(base)
	if commit && !o.noFetch && refSHA(r.ctx, r.Repo, base+"^{commit}") == "" {
		if _, err := gitFor(r.ctx, time.Minute, r.Repo, "fetch", "--no-tags", "-q", "--no-write-fetch-head",
			r.Remote, base); err != nil {
			return "", refuse("no commit %s here or on %s", base, r.Remote)
		}
	}
	fetches := map[string]error{}
	if !o.noFetch {
		if !commit {
			fetches[base] = nil
		}
		if branch != "" && !local {
			fetches[branch] = nil
		}
	}
	fetched := r.fetchAll(fetches)

	t := time.Now()
	s, ready, err := r.spareOrClone(g, d)
	if err != nil {
		return "", err
	}
	if ready {
		timed("claim spare", t)
	} else {
		timed("clone golden", t)
	}
	m.GoldenGen, m.GoldenCommit, m.PristineAt = s.Gen, s.Commit, s.PristineAt
	wt := r.wtPath(m.Name)

	err = func() error {
		t := time.Now()
		if _, err := registerWorktree(r.gitDir(), wt, validAdminID(m.Name), s.Commit,
			filepath.Join(d, "index")); err != nil {
			return err
		}
		if err := dropSpareFiles(d); err != nil {
			return err
		}
		timed("register", t)

		t = time.Now()
		fetched.Wait()
		timed("fetch wait", t)

		t = time.Now()
		defer timed("checkout", t)
		args := []string{"checkout", "-q"}
		switch {
		case o.detach != "":
			args = append(args, "--detach", o.detach)
		case local:
			args = append(args, branch)
		case refSHA(r.ctx, r.Repo, r.remoteRef(branch)) != "":
			args = append(args, "-b", branch, "--track", r.Remote+"/"+branch)
		default:
			start := r.Remote + "/" + base
			if commit {
				start = base
			}
			if fetches[base] != nil {
				say("fetch of %s failed; starting from the last fetched %s", base, start)
			}
			args = append(args, "-b", branch, "--no-track", start)
		}
		_, err := git(r.ctx, wt, args...)
		return err
	}()
	if err != nil {
		say("setting up the worktree failed; moving it to the trash")
		r.cleanup().discardFresh(m.Name)
		return "", err
	}

	// Written now and again at the end: from here on it is a worktree someone can use, and
	// `cow rm` has to know it even when a step below is interrupted.
	m.CreatedAt = time.Now().Unix()
	if err := writeJSON(filepath.Join(d, markerFile), m); err != nil {
		return "", err
	}

	dropped, err := r.dropGoldenExtras(wt, g.path)
	if err != nil {
		return "", err
	}
	if len(dropped) > 0 {
		logEvent("golden-extras-dropped", "name", m.Name, "count", len(dropped),
			"paths", dropped[:min(20, len(dropped))])
	}
	head, err := headSHA(r.ctx, wt)
	if err != nil {
		return "", err
	}
	logPath := r.state("logs", "wt-"+m.Name+".log")
	for _, st := range r.Setup {
		t := time.Now()
		if _, err := shStep(r.ctx, st.Run, wt, logPath, 2*time.Minute); err != nil {
			say("setup %s failed: %v", st.Name, err)
		}
		timed(st.Name, t)
	}
	due, skipped := r.staleSteps(wt, s.Commit, head)
	for _, n := range skipped {
		say("skipping %s: none of its inputs are on this branch", n)
		m.Skipped = append(m.Skipped, n)
	}
	for _, st := range due {
		say("rerunning %s: its inputs differ from the golden's", st.Name)
		t := time.Now()
		if _, err := shStep(r.ctx, st.Run, wt, logPath, 30*time.Minute); err != nil {
			say("%s failed (the worktree is usable; rerun it by hand): %v", st.Name, err)
		} else {
			m.Reran = append(m.Reran, st.Name)
		}
		timed(st.Name, t)
	}
	if err := r.writeCargoConfig(m.Name); err != nil {
		return "", err
	}
	total := time.Since(t0)
	m.CreatedAt, m.TotalMS = time.Now().Unix(), total.Milliseconds()
	if err := writeJSON(filepath.Join(d, markerFile), m); err != nil {
		return "", err
	}
	logEvent("new", "name", m.Name, "branch", m.Branch, "ms", m.TotalMS, "spare", ready,
		"reran", m.Reran, "skipped", m.Skipped)
	note := ""
	if len(m.Reran) > 0 {
		note = " (reran " + strings.Join(m.Reran, ", ") + ")"
	}
	say("%s ready in %.1f s%s", m.Name, total.Seconds(), note)
	r.fillInBackground()
	return wt, r.ctx.Err()
}

func (r *Repo) prBranch(num int) (string, error) {
	res, err := run(r.ctx, cmdOpts{timeout: time.Minute}, "gh", "pr", "view", strconv.Itoa(num),
		"-R", r.Github, "--json", "headRefName,isCrossRepository")
	if err != nil {
		return "", err
	}
	var info struct {
		HeadRefName       string
		IsCrossRepository bool
	}
	if err := json.Unmarshal([]byte(res.out), &info); err != nil {
		return "", err
	}
	if info.IsCrossRepository {
		return "", refuse("PR #%d comes from a fork; check it out by hand", num)
	}
	return info.HeadRefName, nil
}

// fetchAll fetches the branches named in errs in parallel and records each one's error
// there. Read errs only after Wait.
func (r *Repo) fetchAll(errs map[string]error) *sync.WaitGroup {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var branches []string
	for b := range errs {
		branches = append(branches, b)
	}
	for _, b := range branches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := gitFor(r.ctx, time.Minute, r.Repo, "fetch", "--no-tags", "-q", "--no-write-fetch-head",
				r.Remote, "+refs/heads/"+b+":"+r.remoteRef(b))
			mu.Lock()
			errs[b] = err
			mu.Unlock()
		}()
	}
	return &wg
}

// dropGoldenExtras deletes what the golden put in a fresh worktree that its branch doesn't
// ignore.
//
// The golden's ignored files (installs, generated code, downloads) come with every clone. A
// branch older than one of the base's ignore rules, or than a whole directory, sees them as
// new files, and a `git add -A` would commit them. Checked file by file (an untracked
// directory can hold both). Only for a worktree just checked out: nothing in it is anyone's
// work yet.
func (r *Repo) dropGoldenExtras(wt, goldPath string) ([]string, error) {
	res, err := run(r.ctx, cmdOpts{timeout: 10 * time.Minute}, "git", "--no-optional-locks", "-C", wt,
		"ls-files", "--others", "--exclude-standard", "-z")
	if err != nil || res.out == "" {
		return nil, err
	}
	res, err = run(r.ctx, cmdOpts{timeout: 10 * time.Minute, mayFail: true, input: res.out},
		"git", "-C", goldPath, "check-ignore", "--stdin", "-z", "--no-index")
	if err != nil {
		return nil, err
	}
	var dropped, dirs []string
	for _, rel := range strings.Split(res.out, "\x00") {
		target := filepath.Join(wt, rel)
		if rel == "" || !exists(filepath.Join(goldPath, rel)) || !inside(filepath.Dir(target), r.Root) {
			continue
		}
		if err := os.Remove(target); err != nil {
			return dropped, err
		}
		dropped = append(dropped, rel)
		for d := filepath.Dir(rel); d != "."; d = filepath.Dir(d) {
			dirs = append(dirs, d)
		}
	}
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)
	slices.Reverse(dirs) // a directory sorts before what is in it: deepest first now
	for _, d := range dirs {
		os.Remove(filepath.Join(wt, d)) // fails when not empty: other files live there
	}
	return dropped, nil
}

// writeCargoConfig writes <worktree>/../.cargo/config.toml, which cargo reads: each
// workspace builds in its own dir under <root>/.cow/cargo, out of the worktree.
//
// Not one dir for all: cargo hashes a workspace member by its path relative to the
// workspace root, so two worktrees' copies of a crate share artifact names and
// fingerprints, and one worktree links against the other's code (wrong binaries, false
// passes). `{workspace-path-hash}` gives each workspace its own dir. target/ keeps only
// final binaries, so scripts that read target/ keep working.
func (r *Repo) writeCargoConfig(name string) error {
	dir := filepath.Join(r.wtDir(name), ".cargo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// <name>/ so `cow rm` takes the worktree's build output with it; the hash keeps two
	// workspaces of one worktree (or a renamed path) apart.
	build := filepath.Join(r.cargoDir(), name) + "/{workspace-path-hash}"
	return os.WriteFile(filepath.Join(dir, "config.toml"), []byte(
		"# Written by cow: cargo intermediates live under the worktree root's .cow/cargo,\n"+
			"# one dir per workspace (sharing one across worktrees mixes their crates).\n"+
			"[build]\nbuild-dir = "+jsonText(build)+"\n"), 0o644)
}

// removeShell removes <root>/<name> after its worktree moved out: only what cow wrote there.
func (r *Repo) removeShell(name string) {
	d := r.wtDir(name)
	for _, p := range []string{markerFile, ".cargo/config.toml", ".cargo", ""} {
		os.Remove(filepath.Join(d, p))
	}
	if exists(d) {
		logEvent("rm-left-files", "dir", d) // someone put files beside the worktree: keep them
	}
}

// discardFresh undoes a new worktree that never became usable: it holds nothing of anyone's.
func (r *Repo) discardFresh(name string) {
	wt := r.wtPath(name)
	if adminDir(wt) != "" && r.worktreeToTrash(wt, name) {
		r.removeShell(name)
	} else if err := r.trash(r.wtDir(name), name); err != nil {
		logEvent("discard-failed", "name", name, "error", err)
	}
	r.fillInBackground() // it used up a spare
}

// ---------- rm ----------

// remove removes a cow worktree when nothing would be lost. It returns the blockers: none
// means it is gone. With cwds given (the tick's sweep), only the first one.
func (r *Repo) remove(name, why string, pr *pullRequest, cwds map[int]string) ([]string, error) {
	if !r.isCow(name) {
		return []string{name + " is not a cow worktree"}, nil
	}
	unlock, ok, err := tryLock(r.state("wt-" + name + ".lock"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return []string{name + " is busy (another cow command holds it)"}, nil
	}
	defer unlock()
	wt := r.wtPath(name)
	if bl := r.blockers(wt, pr, cwds, cwds != nil); len(bl) > 0 {
		return bl, nil
	}
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	branch := currentBranch(r.ctx, wt)
	sha, err := headSHA(r.ctx, wt)
	if err != nil {
		return nil, err
	}
	// Worktrees from before pristine_at was recorded: cow finished with the files, and
	// wrote created_at, after it had cloned them.
	m := r.marker(name)
	since := m.PristineAt
	if since == 0 {
		since = float64(m.CreatedAt)
	}
	kept, err := r.recycleWorktree(wt, name, since)
	if err != nil {
		return nil, err
	}
	if !kept {
		// Let go of the branch now, so it can be deleted while the files drain.
		git(r.ctx, wt, "checkout", "-q", "--detach")
		if !r.worktreeToTrash(wt, name) {
			return []string{"git worktree move failed; see the log"}, nil
		}
	}
	r.removeShell(name)
	if cargo := filepath.Join(r.cargoDir(), name); isDir(cargo) {
		if err := r.trash(cargo, "cargo-"+name); err != nil {
			return nil, err
		}
	}
	logEvent("rm", "name", name, "branch", branch, "head", sha, "why", why)
	r.fillInBackground()
	return nil, nil
}

// ---------- list ----------

type size struct {
	Bytes int64 `json:"bytes"`
	At    int64 `json:"at"`
}

func (r *Repo) sizes() map[string]size {
	out := map[string]size{}
	readJSON(r.state("sizes.json"), &out)
	return out
}

// measureSizes measures each worktree's unique bytes, the least recently measured first,
// stopping once budget has passed (always at least one; negative: no limit). Measuring
// reads every file's metadata.
func (r *Repo) measureSizes(names []string, budget time.Duration) (map[string]size, error) {
	cache := r.sizes()
	names = slices.Clone(names)
	sort.SliceStable(names, func(i, j int) bool { return cache[names[i]].At < cache[names[j]].At })
	t0 := time.Now()
	for i, n := range names {
		if i > 0 && budget >= 0 && time.Since(t0) > budget {
			break
		}
		b := privateBytes(r.ctx, r.wtDir(n))
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		cache[n] = size{b, time.Now().Unix()}
	}
	for n := range cache {
		if !r.isCow(n) {
			delete(cache, n)
		}
	}
	return cache, writeJSON(r.state("sizes.json"), cache)
}

type row struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	CreatedAt   int64  `json:"created_at"`
	Branch      string `json:"branch,omitempty"`
	Head        string `json:"head,omitempty"`
	Changes     int    `json:"changes"`
	Pushed      bool   `json:"pushed"`
	PR          string `json:"pr,omitempty"`
	Error       string `json:"error,omitempty"`
	UniqueBytes *int64 `json:"unique_bytes"`
}

// rows describes every worktree, a few at a time: each takes several git commands.
func (r *Repo) rows() []row {
	var prs prCache
	readJSON(r.state("prs.json"), &prs)
	sizes := r.sizes()
	names := r.worktrees()
	out := make([]row, len(names))
	each(names, 4, func(i int, n string) {
		wt := r.wtPath(n)
		w := row{Name: n, Path: wt, CreatedAt: r.marker(n).CreatedAt, Branch: currentBranch(r.ctx, wt)}
		sha, err := headSHA(r.ctx, wt)
		var lines []string
		if err == nil {
			lines, err = statusLines(r.ctx, wt)
		}
		if err != nil {
			w.Error = err.Error()
		} else {
			w.Head, w.Changes = sha[:9], len(lines)
			w.Pushed = onRemote(r.ctx, wt, sha, r.Remote)
		}
		if pr, ok := prs.Branches[w.Branch]; ok {
			w.PR = pr.String()
			w.Pushed = w.Pushed || err == nil && pr.HeadRefOid == sha
		}
		if s, ok := sizes[n]; ok {
			w.UniqueBytes = &s.Bytes
		}
		out[i] = w
	})
	return out
}

// each runs f for every name, at most n at once.
func each(names []string, n int, f func(i int, name string)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, n)
	for i, name := range names {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			f(i, name)
		}()
	}
	wg.Wait()
}
