package main

// End to end against a scratch repo with a local bare origin, on the volume of $TMPDIR
// (which has to share blocks between files, or COW_TEST_FULL_COPIES=1).

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var (
	tmp  string
	repo *Repo // tests run in order and share it
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func sh(dir string, args ...string) string {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		panic(fmt.Sprintf("%v in %s: %v\n%s", args, dir, err, out))
	}
	return strings.TrimSpace(string(out))
}

func write(path, text string) {
	check(os.MkdirAll(filepath.Dir(path), 0o755))
	check(os.WriteFile(path, []byte(text), 0o644))
}

func read(path string) string { return string(must(os.ReadFile(path))) }

func commit(dir, rel, text string) {
	write(filepath.Join(dir, rel), text)
	sh(dir, "git", "add", "-A")
	sh(dir, "git", "commit", "-qm", "c")
}

func commitToMain(rel, text string) {
	commit(repo.Repo, rel, text)
	sh(repo.Repo, "git", "push", "-q", "origin", "main")
}

func identity(dir string) {
	sh(dir, "git", "config", "commit.gpgsign", "false")
	sh(dir, "git", "config", "user.email", "t@example.invalid")
	sh(dir, "git", "config", "user.name", "t")
}

func TestMain(m *testing.M) {
	setupEnv()
	tmp = realPath(must(os.MkdirTemp("", "cow-test-")))
	cowHome, logFile = filepath.Join(tmp, "cowhome"), filepath.Join(tmp, "cow.log")
	os.Setenv("COW_NO_BACKGROUND", "1") // tests drive spares and the trash themselves
	setup()
	code := m.Run()
	if os.Getenv("COW_KEEP") == "" {
		exec.Command("chmod", "-R", "u+w", tmp).Run() // some are read-only on purpose
		os.RemoveAll(tmp)
	}
	os.Exit(code)
}

func setup() {
	origin, src, main := filepath.Join(tmp, "origin.git"), filepath.Join(tmp, "src"), filepath.Join(tmp, "main")
	sh(tmp, "git", "init", "-q", "--bare", "-b", "main", origin)
	sh(tmp, "git", "init", "-q", "-b", "main", src)
	identity(src)
	write(src+"/.gitignore", "node_modules/\ngenerated/\n.env*\n*.gen\n")
	for i := range 200 {
		write(fmt.Sprintf("%s/pkg/%d/f%d.txt", src, i%10, i), fmt.Sprintf("file %d\n", i))
	}
	write(src+"/lock.txt", "v1\n")
	commit(src, "tools/build.sh", "mkdir -p node_modules && echo built > node_modules/.tool\n")
	sh(src, "git", "remote", "add", "origin", origin)
	sh(src, "git", "push", "-q", "origin", "main")
	sh(src, "git", "checkout", "-qb", "remote-b")
	commit(src, "pkg/rb.txt", "remote branch\n")
	sh(src, "git", "push", "-q", "origin", "remote-b")
	sh(tmp, "git", "clone", "-q", origin, main)
	identity(main)
	check(writeJSON(configPath("t"), map[string]any{
		"_comment": "ignored", "repo": main, "root": filepath.Join(tmp, "main.cow"), "github": "example/none",
		"spares": 1, "floor_gb": 1, "watchdog_gb": 1, "refresh_min_gb": 0.5, "spare_min_gb": 0.5,
		"boot_quiet_min": 0, "full_copies": os.Getenv("COW_TEST_FULL_COPIES") != "",
		"warm": []step{
			{"deps", "mkdir -p node_modules/a && cat lock.txt > node_modules/a/v && " +
				"for i in $(seq 1 300); do echo $i > node_modules/a/$i; done", []string{"lock.txt"}},
			{"gen", "mkdir -p generated && echo gen > generated/out && echo x > pkg/9/out.gen", []string{"pkg/0"}},
			{"tool", "sh tools/build.sh && { [ -d node_modules/sdk ] || { mkdir -p node_modules/sdk/include && " +
				"echo v1 > node_modules/sdk/include/x.h; }; }", []string{"tools/build.sh"}},
		},
		"share": []string{"node_modules/sdk"},
	}))
	repo = must(loadRepo(context.Background(), "t"))
	allowFullCopies = repo.FullCopies
	must(repo.refresh(false))
	must(repo.fillSpares())
}

func newWT(t *testing.T, branch string) string {
	t.Helper()
	p, err := repo.newWorktree(branch, newOpts{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func wantClean(t *testing.T, wt string) {
	t.Helper()
	if lines, err := statusLines(repo.ctx, wt); err != nil || len(lines) > 0 {
		t.Fatalf("%s is not clean: %v %v", wt, lines, err)
	}
}

func rm(t *testing.T, name string) []string {
	t.Helper()
	bl, err := repo.remove(name, "test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return bl
}

func wantBlocker(t *testing.T, bl []string, text string) {
	t.Helper()
	if !strings.Contains(strings.Join(bl, "\n"), text) {
		t.Fatalf("blockers %q don't mention %q", bl, text)
	}
}

func equal(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestGoldenAndSpare(t *testing.T) {
	g := repo.currentGolden()
	equal(t, g.Gen, 1)
	equal(t, read(g.path+"/node_modules/a/v"), "v1\n")
	equal(t, repo.sparesReady(1), 1)
	// Spares are not git worktrees: no git command inside can reach the golden.
	equal(t, exists(filepath.Join(repo.spareDirs()[0].dir, "main", ".git")), false)
}

func TestNewFromBaseIsCleanAndWarm(t *testing.T) {
	p := newWT(t, "feat/x")
	equal(t, p, filepath.Join(repo.Root, "feat-x", "main"))
	equal(t, currentBranch(repo.ctx, p), "feat/x")
	equal(t, currentBranch(repo.ctx, repo.Repo), "main") // a plain checkout, no worktree
	equal(t, currentBranch(repo.ctx, repo.currentGolden().path), "")
	wantClean(t, p)
	equal(t, exists(p+"/node_modules/a/v") && exists(p+"/generated/out"), true)
	cargo := read(repo.wtDir("feat-x") + "/.cargo/config.toml")
	if !strings.Contains(cargo, repo.cargoDir()+"/feat-x/{workspace-path-hash}") {
		t.Fatal(cargo)
	}
	m := repo.marker("feat-x")
	if _, ok := m.TimingsMS["claim spare"]; !ok || len(m.Reran) > 0 || m.TotalMS > 3000 {
		t.Fatalf("%+v", m)
	}
	sh(p, "git", "diff-files", "--quiet") // the index came refreshed: nothing is stat-dirty
}

func TestNewAfterAFailedOne(t *testing.T) {
	if _, err := repo.newWorktree("on-rb", newOpts{base: "no-such-branch"}); err == nil {
		t.Fatal("made a worktree from nothing")
	}
	equal(t, exists(repo.wtDir("on-rb")), false)
	// The failed one is still in the trash, and registered.
	p := must(repo.newWorktree("on-rb", newOpts{base: "origin/remote-b"}))
	q := must(repo.newWorktree("on-commit", newOpts{base: sh(p, "git", "rev-parse", "HEAD")}))
	equal(t, exists(q+"/pkg/rb.txt"), true)
	equal(t, currentBranch(repo.ctx, q), "on-commit")
	if _, err := repo.newWorktree("on-nothing", newOpts{base: strings.Repeat("ab", 20)}); err == nil {
		t.Fatal("made a worktree from an unknown commit")
	}
	equal(t, exists(p+"/pkg/rb.txt"), true)
	wantClean(t, p)
}

func TestNewTracksRemoteBranchAndClonesInline(t *testing.T) {
	check(repo.discardSpares(0)) // force the no-spare path
	p := newWT(t, "remote-b")
	equal(t, currentBranch(repo.ctx, p), "remote-b")
	equal(t, exists(p+"/pkg/rb.txt"), true)
	equal(t, sh(p, "git", "rev-parse", "--abbrev-ref", "@{u}"), "origin/remote-b")
	if _, ok := repo.marker("remote-b").TimingsMS["clone golden"]; !ok {
		t.Fatal("used a spare")
	}
}

func TestRerunWhenWatchedInputsChange(t *testing.T) {
	commitToMain("lock.txt", "v2\n")
	p := newWT(t, "after-lock")
	equal(t, read(p+"/node_modules/a/v"), "v2\n")
	equal(t, repo.marker("after-lock").Reran, []string{"deps"})
}

func TestRmRefusesAnythingThatWouldBeLost(t *testing.T) {
	p := newWT(t, "keepme")
	write(p+"/new.txt", "x")
	wantBlocker(t, rm(t, "keepme"), "uncommitted")
	sh(p, "git", "add", "-A")
	sh(p, "git", "commit", "-qm", "local only")
	wantBlocker(t, rm(t, "keepme"), "unpushed")
	equal(t, isDir(p), true)
	sh(p, "git", "push", "-q", "origin", "keepme")
	sh(p, "git", "worktree", "lock", p)
	wantBlocker(t, rm(t, "keepme"), "locked")
	sh(p, "git", "worktree", "unlock", p)
	write(adminDir(p)+"/MERGE_HEAD", "x")
	wantBlocker(t, rm(t, "keepme"), "in progress")
	check(os.Remove(adminDir(p) + "/MERGE_HEAD"))
	cargo := repo.cargoDir() + "/keepme"
	write(cargo+"/ab/x", "")
	equal(t, len(rm(t, "keepme")), 0)
	equal(t, exists(cargo), false) // its build output goes too
	equal(t, exists(repo.wtDir("keepme")), false)
	check(repo.drainTrash())
	equal(t, len(must(os.ReadDir(repo.trashDir()))), 0)
	equal(t, strings.Contains(sh(repo.Repo, "git", "worktree", "list"), "keepme"), false)
	equal(t, refSHA(repo.ctx, repo.Repo, "refs/heads/keepme") != "", true) // the branch stays
}

func TestRmRefusesInUseAndForeign(t *testing.T) {
	p := newWT(t, "busy")
	sleep := exec.Command("sleep", "30")
	sleep.Dir = p
	check(sleep.Start())
	wantBlocker(t, rm(t, "busy"), "in use by sleep")
	sleep.Process.Kill()
	sleep.Wait()
	check(os.Mkdir(repo.wtDir("foreign"), 0o755))
	wantBlocker(t, rm(t, "foreign"), "not a cow worktree")
	equal(t, isDir(repo.wtDir("foreign")), true)
	check(os.Symlink(tmp, repo.wtDir("link")))
	for _, path := range []string{tmp, repo.Root, repo.wtDir("link"), repo.wtDir("link") + "/main"} {
		if removeTree(repo.ctx, path, repo.Root) == nil {
			t.Fatalf("deleted %s", path)
		}
	}
	check(os.Remove(repo.wtDir("link")))
}

func TestPruneMergedAndClosed(t *testing.T) {
	a := newWT(t, "merged-clean")
	commit(a, "m.txt", "m")
	sh(a, "git", "push", "-q", "origin", "merged-clean")
	sha := must(headSHA(repo.ctx, a))
	sh(repo.Repo, "git", "push", "-q", "origin", "--delete", "merged-clean") // GitHub deletes it
	sh(repo.Repo, "git", "fetch", "-q", "--prune", "origin")
	b := newWT(t, "closed-dirty")
	write(b+"/wip.txt", "wip")
	c := newWT(t, "open-pr")
	newWT(t, "just-merged")
	long, now := time.Unix(1.6e9, 0), time.Now()
	real := lookupPRs
	defer func() { lookupPRs = real }()
	lookupPRs = func(*Repo, []string) (map[string]pullRequest, error) {
		return map[string]pullRequest{
			"merged-clean": {Number: 1, State: "MERGED", HeadRefOid: sha, MergedAt: &long, ClosedAt: &long},
			"closed-dirty": {Number: 2, State: "CLOSED", ClosedAt: &long},
			"open-pr":      {Number: 3, State: "OPEN"},
			"just-merged":  {Number: 4, State: "MERGED", MergedAt: &now},
		}, nil
	}
	for _, dry := range []bool{true, false} {
		got := map[string]string{}
		for _, p := range must(repo.prune(dry)) {
			got[p.name], _, _ = strings.Cut(p.what, " ")
		}
		equal(t, got, map[string]string{"merged-clean": map[bool]string{true: "would", false: "removed"}[dry],
			"closed-dirty": "keep:"})
		equal(t, exists(a), dry)
	}
	equal(t, isDir(b) && isDir(c), true)
	equal(t, refSHA(repo.ctx, repo.Repo, "refs/heads/merged-clean"), "")
}

func TestRefreshMovesToANewGeneration(t *testing.T) {
	commitToMain("pkg/0/new.txt", "changed gen input\n")
	g := must(repo.refresh(false))
	equal(t, g.Gen, 2)
	equal(t, exists(repo.goldenDir()+"/1"), false)
	check(repo.drainTrash())
	equal(t, strings.Contains(sh(repo.Repo, "git", "worktree", "list"), repo.goldenDir()+"/1"), false)
	must(repo.fillSpares())
	p := newWT(t, "on-gen-2")
	equal(t, repo.marker("on-gen-2").GoldenGen, 2)
	equal(t, len(repo.marker("on-gen-2").Reran), 0)
	equal(t, exists(p+"/pkg/0/new.txt"), true)
}

func TestSizesAndFloor(t *testing.T) {
	p := newWT(t, "sized")
	size := func() int64 { return must(repo.measureSizes([]string{"sized"}, -1))["sized"].Bytes }
	before := size()
	big := make([]byte, 4<<20)
	rand.Read(big)
	write(p+"/big.bin", string(big))
	if after := size(); after-before < 4<<20 || before > 1<<20 && !allowFullCopies { // cloned files are shared
		t.Fatal(before, after)
	}
	full := *repo
	full.FloorGB = 1e6
	if _, err := full.newWorktree("too-full", newOpts{}); err == nil || !strings.Contains(err.Error(), "floor") {
		t.Fatal(err)
	}
}

func TestSparesUndoSkipWorktreeEditsInTheGolden(t *testing.T) {
	// Like a script run over every worktree of the repo: edit + hide a golden file.
	sh(repo.Repo, "git", "checkout", "-qb", "perm-change", "origin/main")
	commit(repo.Repo, "lock.txt", "branch-version\n")
	sh(repo.Repo, "git", "push", "-q", "origin", "perm-change")
	sh(repo.Repo, "git", "checkout", "-q", "main")
	g := repo.currentGolden()
	write(g.path+"/lock.txt", "locally edited\n")
	sh(g.path, "git", "update-index", "--skip-worktree", "lock.txt")
	must(repo.fillSpares())
	p := newWT(t, "perm-change")
	equal(t, read(p+"/lock.txt"), "branch-version\n")
	wantClean(t, p)
	equal(t, sh(p, "git", "ls-files", "-v", "lock.txt"), "H lock.txt")
	equal(t, read(g.path+"/lock.txt"), "locally edited\n")
}

func TestPackFromBaseAndMachineAdditions(t *testing.T) {
	commitToMain(".cow/config.json", `{"setup": [{"name": "from-pack", "run": "touch from-pack"}],
		"spares": 3, "repo": "/ignored/in/a/pack"}`)
	check(writeJSON(configPath("layered"), map[string]any{"repo": repo.Repo, "root": repo.Root,
		"github": "example/none", "warm": repo.Warm, "spares": 1,
		"setup_add": []step{{Name: "mine", Run: "touch from-machine"}}}))
	r := must(loadRepo(repo.ctx, "layered"))
	equal(t, []string{r.Setup[0].Name, r.Setup[1].Name}, []string{"from-pack", "mine"})
	equal(t, r.Spares, 1)       // the machine file wins
	equal(t, r.Repo, repo.Repo) // a pack never moves the repo
	equal(t, r.RecycleKeep, 2)  // a default
	equal(t, r.Warm, repo.Warm) // from the machine file
	p := must(r.newWorktree("layered-x", newOpts{}))
	equal(t, exists(p+"/from-pack") && exists(p+"/from-machine"), true)
}

func TestOldBranchWithoutAnIgnoreRuleGetsNoGoldenFiles(t *testing.T) {
	// A branch from before "generated/" was ignored: the golden's generated/ must not show
	// up there as new files (git add -A would commit them).
	sh(repo.Repo, "git", "checkout", "-qb", "old-ignore", "origin/main")
	// And a directory the old branch doesn't have at all, which main tracks and whose
	// generated part main ignores (like a new app with its own target/).
	sh(repo.Repo, "git", "rm", "-rq", "pkg/9")
	commit(repo.Repo, ".gitignore", "node_modules/\n.env*\n")
	sh(repo.Repo, "git", "push", "-q", "origin", "old-ignore")
	sh(repo.Repo, "git", "checkout", "-q", "main")
	must(repo.fillSpares())
	p := newWT(t, "old-ignore")
	equal(t, exists(p+"/generated") || exists(p+"/pkg/9"), false)
	equal(t, isDir(p+"/node_modules"), true) // still ignored there
	wantClean(t, p)
}

func TestStepWhoseInputsAreNotOnTheBranchIsSkipped(t *testing.T) {
	sh(repo.Repo, "git", "checkout", "-qb", "no-tool", "origin/main")
	sh(repo.Repo, "git", "rm", "-rq", "tools")
	sh(repo.Repo, "git", "commit", "-qm", "before the tool step")
	sh(repo.Repo, "git", "push", "-q", "origin", "no-tool")
	sh(repo.Repo, "git", "checkout", "-q", "main")
	must(repo.fillSpares())
	p := newWT(t, "no-tool")
	equal(t, repo.marker("no-tool").Skipped, []string{"tool"})
	equal(t, slices.Contains(repo.marker("no-tool").Reran, "tool"), false)
	wantClean(t, p)
}

func TestSizesWithABudgetMeasureTheStalestFirst(t *testing.T) {
	newWT(t, "size-a")
	newWT(t, "size-b")
	cache := must(repo.measureSizes(repo.worktrees(), -1))
	cache["size-a"], cache["size-b"] = size{At: 100}, size{At: 50}
	check(writeJSON(repo.state("sizes.json"), cache))
	// A spent budget still measures one worktree: the least recently measured.
	after := must(repo.measureSizes(repo.worktrees(), 0))
	equal(t, after["size-b"].At > 50, true)
	equal(t, after["size-a"].At, int64(100))
}

func lastLog() string {
	lines := strings.Split(strings.TrimSpace(read(logFile)), "\n")
	return lines[len(lines)-1]
}

func TestTick(t *testing.T) {
	real := tickPhases
	defer func() { tickPhases = real }()
	var ran []string
	ok := func(r *Repo) error { ran = append(ran, "ok"); return nil }
	bad := func(r *Repo) error { ran = append(ran, "bad"); return errors.New("no") }
	tickPhases = []phase{{"one", bad}, {"two", ok}}

	booted := *repo
	booted.BootQuietMin = 1e6
	check(booted.tick())
	equal(t, len(ran), 0) // not right after a boot
	check(repo.tick())
	equal(t, ran, []string{"bad", "ok"}) // a failed phase doesn't stop the next

	tickPhases = []phase{{"stuck", func(r *Repo) error {
		_, err := run(r.ctx, cmdOpts{}, "sleep", "30")
		return err
	}}, {"two", ok}}
	short := *repo
	short.TickMaxMin = 1.0 / 60 // one second
	t0 := time.Now()
	check(short.tick())
	equal(t, time.Since(t0) < 5*time.Second, true)
	equal(t, len(ran), 2)
	if l := lastLog(); !strings.Contains(l, `"event": "tick-timeout", "phase": "stuck"`) {
		t.Fatal(l)
	}
	unlock, free, err := tryLock(repo.state("tick.lock"))
	check(err)
	equal(t, free, true)
	unlock()
}

func TestAStepThatTimesOutStopsWhatItStarted(t *testing.T) {
	pidfile := tmp + "/bg.pid"
	_, err := shStep(repo.ctx, "sleep 300 & echo $! > "+pidfile+"; wait", tmp, tmp+"/step.log", 2*time.Second)
	equal(t, errors.Is(err, errStepTimeout), true)
	var pid int
	fmt.Sscan(read(pidfile), &pid)
	for range 50 {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("the step's background sleep outlived its timeout")
}

func TestRefreshIsDueOnceTheBaseChangesAWarmInput(t *testing.T) {
	r := *repo
	r.RefreshGapMin = 0
	must(repo.refresh(false))
	equal(t, r.refreshDue(), false)
	commitToMain("README.md", "not an input\n")
	must(repo.fetchBase())
	equal(t, r.refreshDue(), false)
	commitToMain("lock.txt", "v3\n")
	must(repo.fetchBase())
	equal(t, r.refreshDue(), true)
	r.RefreshGapMin = 60
	equal(t, r.refreshDue(), false) // too young to replace yet
	r.RefreshGapMin = 0
	check(r.upkeep())
	equal(t, repo.currentGolden().Commit, sh(repo.Repo, "git", "rev-parse", "origin/main"))
	equal(t, repo.sparesReady(repo.currentGolden().Gen), 1)
	// Attempts are spaced, so that a failing one can't run after every new.
	commitToMain("lock.txt", "v3b\n")
	must(repo.fetchBase())
	r.RefreshGapMin = 1e-9
	equal(t, r.refreshDue(), true)
	r.RefreshGapMin = 60
	r.RefreshEveryH = 0
	equal(t, r.refreshDue(), true)
	gen := repo.currentGolden().Gen
	check(r.refreshIfDue())
	equal(t, repo.currentGolden().Gen, gen)
}

// tree makes a small tree with a big directory, links and a read-only directory.
func tree(name string) string {
	top := filepath.Join(tmp, name)
	for i := range 12 {
		for j := range 40 {
			write(fmt.Sprintf("%s/big/d%d/f%d", top, i, j), fmt.Sprintf("%d/%d", i, j))
		}
	}
	write(top+"/ro/sub/x", "x")
	check(os.Symlink("../big/d0/f0", top+"/ro/link"))
	check(os.Chmod(top+"/ro/sub/x", 0o444))
	check(os.Chmod(top+"/ro/sub", 0o555))
	check(os.Chmod(top+"/ro", 0o555))
	return top
}

func TestShared(t *testing.T) {
	ids := visible(repo.sharedDir())
	equal(t, len(ids), 1)
	holder := repo.sharedDir() + "/" + ids[0]
	p := newWT(t, "sharer")
	wantClean(t, p)
	equal(t, must(os.Readlink(p+"/node_modules/sdk")), holder+"/tree")
	equal(t, read(p+"/node_modules/sdk/include/x.h"), "v1\n")
	// Nothing reached through a worktree can change or delete it.
	for _, cmd := range []string{"echo x > sdk/include/x.h", "touch sdk/new", "rm -rf sdk/"} {
		if exec.Command("sh", "-c", "cd "+p+"/node_modules && "+cmd).Run() == nil {
			t.Errorf("%s worked", cmd)
		}
	}
	equal(t, read(holder+"/tree/include/x.h"), "v1\n")

	// The same contents again, as after a build from nothing: the same shared copy.
	g := repo.currentGolden()
	check(os.Remove(g.path + "/node_modules/sdk"))
	write(g.path+"/node_modules/sdk/include/x.h", "v1\n")
	check(repo.share(g.path, "node_modules/sdk"))
	equal(t, visible(repo.sharedDir()), ids)
	equal(t, must(os.Readlink(g.path+"/node_modules/sdk")), holder+"/tree")

	// What can't be shared stays as it was.
	before := must(scan(g.path + "/pkg"))
	for _, rel := range []string{"pkg/1", "../x", "/etc"} { // tracked; outside
		if repo.share(g.path, rel) == nil {
			t.Errorf("shared %s", rel)
		}
	}
	equal(t, must(scan(g.path+"/pkg")), before)
	check(repo.share(g.path, "node_modules/nope"))

	// A version nothing links to goes after a day, not before; the used one stays.
	old := repo.sharedDir() + "/0ld"
	write(old+"/tree/x", "")
	check(os.Chmod(old+"/tree", 0o555))
	check(writeJSON(old+"/meta.json", sharedMeta{"node_modules/sdk"}))
	check(repo.dropUnshared())
	equal(t, exists(old+"/unused") && !exists(holder+"/unused"), true)
	day := time.Now().Add(-25 * time.Hour)
	check(os.Chtimes(old+"/unused", day, day))
	check(repo.dropUnshared())
	check(repo.drainTrash())
	equal(t, visible(repo.sharedDir()), ids)
}

func TestNoCloneCallIsBig(t *testing.T) {
	src, dst := tree("bounded"), tmp+"/bounded-copy"
	m := must(scan(src))
	check(m.save(tmp + "/bounded.gob"))
	equal(t, must(loadManifest(tmp+"/bounded.gob")), m)
	var calls []int
	real, limit := cloneFile, cloneMaxEntries
	defer func() { cloneFile, cloneMaxEntries = real, limit }()
	cloneMaxEntries = 64
	var mu sync.Mutex
	cloneFile = func(a, b string) error {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		filepath.WalkDir(a, func(string, fs.DirEntry, error) error { n++; return nil })
		calls = append(calls, n)
		return real(a, b)
	}
	check(cloneTree(repo.ctx, src, dst, m, "", nil))
	equal(t, must(scan(dst)), m)
	if len(calls) < 11 || slices.Max(calls) > 64 {
		t.Fatal(calls)
	}
}

func TestSyncRestoresEveryKindOfChange(t *testing.T) {
	src, dst := tree("sync"), tmp+"/sync-copy"
	m := must(scan(src))
	check(cloneTree(repo.ctx, src, dst, m, "", nil))
	time.Sleep(50 * time.Millisecond)
	since := time.Now()
	time.Sleep(50 * time.Millisecond)
	sync := func(max int) (int, error) { return syncTree(repo.ctx, src, dst, m, since, max, nil) }
	equal(t, must(sync(0)), 0)
	// Same size, mtime put back: only the ctime tells.
	p := dst + "/big/d1/f1"
	st := must(os.Stat(p))
	write(p, "9/9")
	check(os.Chtimes(p, st.ModTime(), st.ModTime()))
	check(os.Remove(dst + "/big/d2/f2"))
	check(os.RemoveAll(dst + "/big/d3"))
	check(os.Remove(dst + "/big/d4/f4"))
	check(os.MkdirAll(dst+"/big/d4/f4/now-a-dir", 0o755))
	check(os.Chmod(dst+"/big/d5/f5", 0o755))
	write(dst+"/extra/deep/.env", "SECRET")
	check(os.Chmod(dst+"/ro", 0o755))
	check(os.Remove(dst + "/ro/link"))
	check(os.Symlink("elsewhere", dst+"/ro/link"))
	check(syscall.Mkfifo(dst+"/big/pipe", 0o644))
	check(os.Mkdir(dst+"/big/closed", 0o000)) // can't be listed until cow opens it up
	equal(t, must(sync(0)), 9)
	equal(t, must(scan(dst)), m)
	equal(t, read(p), "1/1")
	sh(tmp, "diff", "-r", src, dst)
	check(os.RemoveAll(dst + "/big"))
	check(os.Mkdir(dst+"/big", 0o755))
	if _, err := sync(3); err != errTooDifferent {
		t.Fatal(err)
	}
	equal(t, len(must(os.ReadDir(dst+"/big"))), 0) // and it changed nothing
}

func inode(path string) uint64 { return must(os.Stat(path)).Sys().(*syscall.Stat_t).Ino }

func TestARemovedWorktreeBecomesTheNextSpare(t *testing.T) {
	must(repo.refresh(false))
	must(repo.fillSpares())
	for _, d := range repo.recyclable() {
		check(repo.trash(d, "test"))
	}
	check(repo.drainTrash())
	p := newWT(t, "used")
	sh(p, "git", "push", "-q", "origin", "used")
	write(p+"/node_modules/a/7", "tampered\n")
	write(p+"/.env.local", "SECRET\n")
	ino := inode(p + "/node_modules/a/8")
	equal(t, len(rm(t, "used")), 0)
	equal(t, exists(repo.wtDir("used")), false)
	equal(t, strings.Contains(sh(repo.Repo, "git", "worktree", "list"), "/used/"), false)
	equal(t, refSHA(repo.ctx, repo.Repo, "refs/heads/used") != "", true)
	equal(t, len(must(os.ReadDir(repo.trashDir()))), 0)
	equal(t, must(repo.fillSpares()), 1)
	q := newWT(t, "reborn")
	equal(t, inode(q+"/node_modules/a/8"), ino) // the same files
	equal(t, read(q+"/node_modules/a/7"), "7\n")
	equal(t, exists(q+"/.env.local"), false)
	wantClean(t, q)
	equal(t, currentBranch(repo.ctx, q), "reborn")
}

func TestRefreshCarriesTheGoldenForward(t *testing.T) {
	must(repo.refresh(false))
	must(repo.fillSpares())
	check(repo.drainTrash())
	before := repo.currentGolden()
	commitToMain("lock.txt", "v4\n")
	g := must(repo.refresh(false))
	equal(t, g.How, "carried forward")
	_, ran := g.Steps["deps"]
	equal(t, ran && len(g.Steps) == 1, true)
	equal(t, g.FullAt, before.FullAt)
	equal(t, read(g.path+"/node_modules/a/v"), "v4\n")
	wantClean(t, g.path)
	equal(t, isLocked(g.path), true)
	equal(t, len(must(os.ReadDir(repo.trashDir()))), 0) // the old golden is kept for reuse
	equal(t, repo.generations(), []int{g.Gen})
	must(repo.fillSpares())
	p := newWT(t, "after-forward")
	equal(t, len(repo.marker("after-forward").Reran), 0)
	equal(t, read(p+"/node_modules/a/v"), "v4\n")
	// When that fails, the golden is built from nothing instead.
	commitToMain("lock.txt", "v5\n")
	real := buildGolden
	defer func() { buildGolden = real }()
	buildGolden = func(r *Repo, target string, cur *golden) (*golden, error) {
		if cur != nil {
			return nil, errors.New("no")
		}
		return real(r, target, cur)
	}
	g = must(repo.refresh(false))
	equal(t, g.How, "from nothing")
	equal(t, len(g.Steps), 3)
}

func TestInterruptedBuildLeavesNothing(t *testing.T) {
	gens := repo.generations()
	ctx, cancel := context.WithCancel(repo.ctx)
	r := repo.with(ctx)
	r.Warm = []step{{Name: "slow", Run: "sleep 30"}}
	time.AfterFunc(time.Second, cancel)
	if _, err := r.build(must(repo.fetchBase()), nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	equal(t, repo.generations(), gens)
	check(repo.drainTrash())
	equal(t, strings.Count(sh(repo.Repo, "git", "worktree", "list"), repo.goldenDir()), 1)
}

func TestConcurrentNewsWithoutASpare(t *testing.T) {
	check(repo.discardSpares(0))
	var wg sync.WaitGroup
	paths, errs := make([]string, 3), make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			paths[i], errs[i] = repo.newWorktree(fmt.Sprintf("par-%d", i), newOpts{})
		}()
	}
	wg.Wait()
	check(errors.Join(errs...))
	for _, p := range paths {
		wantClean(t, p)
		equal(t, exists(p+"/node_modules/a/v"), true)
	}
}

func TestRows(t *testing.T) {
	p := newWT(t, "listed")
	write(p+"/new.txt", "x")
	i := slices.IndexFunc(repo.rows(), func(w row) bool { return w.Name == "listed" })
	w := repo.rows()[i]
	equal(t, []any{w.Branch, w.Changes, w.Pushed, w.Error}, []any{"listed", 1, true, ""})
}

func TestParse(t *testing.T) {
	c := must(parse([]string{"--repo", "r", "add", "feat/x", "--name=n", "--base", "b", "--no-fetch"}))
	equal(t, c, cmdline{"new", []string{"feat/x"}, map[string]string{"repo": "r", "name": "n", "base": "b", "no-fetch": ""}})
	for _, bad := range []string{"nope", "new", "new a b", "new a --size", "new a --name", "rm", "list -x"} {
		if _, err := parse(strings.Fields(bad)); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	equal(t, must(parse([]string{"new", "--help"})).cmd, "")
}

func TestInitReadsTheRepo(t *testing.T) {
	src, clone := tmp+"/init-src", tmp+"/init-clone"
	sh(tmp, "git", "init", "-q", "-b", "trunk", src)
	identity(src)
	commit(src, "package-lock.json", "{}\n")
	sh(tmp, "git", "clone", "-q", src, clone)
	p := must(initRepo(repo.ctx, clone, "guessed", "", ""))
	r := must(loadRepo(repo.ctx, "guessed"))
	equal(t, r.Base, "trunk")
	equal(t, len(r.Warm), 1)
	equal(t, r.Warm[0].Watch, []string{"package-lock.json"})
	check(afterInit(repo.ctx, p))
	// A pack in the repo has the say.
	commit(src, ".cow/config.json", `{"warm": [{"name": "own", "run": "true"}]}`)
	sh(clone, "git", "pull", "-q")
	must(initRepo(repo.ctx, clone, "packed", "", ""))
	r = must(loadRepo(repo.ctx, "packed"))
	equal(t, r.Warm[0].Name, "own")
}
