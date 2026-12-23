package main

// Git plumbing: worktree registration without a checkout, state and push checks.

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitFor(ctx, 2*time.Minute, dir, args...)
}

func gitFor(ctx context.Context, timeout time.Duration, dir string, args ...string) (string, error) {
	r, err := run(ctx, cmdOpts{timeout: timeout}, append([]string{"git", "-C", dir}, args...)...)
	return strings.TrimSpace(r.out), err
}

// gitMaybe is for questions whose "no" is a failed command: "" then.
func gitMaybe(ctx context.Context, dir string, args ...string) string {
	out, err := git(ctx, dir, args...)
	if err != nil {
		return ""
	}
	return out
}

// adminDir is the worktree's private git dir (<repo>/.git/worktrees/<id>), from its .git
// file. "" when wt has none.
func adminDir(wt string) string {
	b, err := os.ReadFile(filepath.Join(wt, ".git"))
	if err != nil {
		return ""
	}
	d, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
	if !ok {
		return ""
	}
	if !filepath.IsAbs(d) {
		d = filepath.Join(wt, d)
	}
	return d
}

// adminTarget is the worktree a private git dir says it belongs to. "" when it says none.
func adminTarget(adm string) string {
	b, err := os.ReadFile(filepath.Join(adm, "gitdir"))
	if err != nil {
		return ""
	}
	return filepath.Dir(strings.TrimSpace(string(b)))
}

// adminPointsAt reports whether a private git dir and wt belong to each other.
func adminPointsAt(adm, wt string) bool {
	t := adminTarget(adm)
	return t != "" && realPath(t) == realPath(wt)
}

var notNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func validAdminID(name string) string {
	if s := strings.Trim(notNameChars.ReplaceAllString(name, "-"), ".-"); s != "" {
		return s
	}
	return "wt"
}

// registerWorktree makes an existing directory tree a git worktree (detached at head).
//
// It writes what `git worktree add` would: <common>/worktrees/<id>/{gitdir,commondir,HEAD,
// index} and <wt>/.git. The index comes from a copy whose stat data already matches wt's
// files, so the first status in the new worktree hashes nothing.
func registerWorktree(common, wt, id, head, index string) (string, error) {
	top := filepath.Join(common, "worktrees")
	if err := os.MkdirAll(top, 0o755); err != nil {
		return "", err
	}
	// Like git, number the id when it is taken: a worktree of that name may still be in the
	// trash.
	adm := filepath.Join(top, id)
	err := os.Mkdir(adm, 0o755)
	for n := 1; os.IsExist(err); n++ {
		adm = filepath.Join(top, id+strconv.Itoa(n))
		err = os.Mkdir(adm, 0o755)
	}
	if err != nil {
		return "", err
	}
	for name, text := range map[string]string{
		"gitdir": filepath.Join(wt, ".git"), "commondir": "../..", "HEAD": head,
	} {
		if err := os.WriteFile(filepath.Join(adm, name), []byte(text+"\n"), 0o644); err != nil {
			return "", err
		}
	}
	if err := cloneFile(index, filepath.Join(adm, "index")); err != nil {
		return "", err
	}
	return adm, writeFileAtomic(filepath.Join(wt, ".git"), []byte("gitdir: "+adm+"\n"))
}

// unregisterWorktree forgets a worktree (its private git dir) and leaves its files. False
// when wt's .git file and the registration don't point at each other: nothing is touched.
func unregisterWorktree(common, wt string) (bool, error) {
	adm := adminDir(wt)
	if adm == "" || realPath(filepath.Dir(adm)) != realPath(filepath.Join(common, "worktrees")) ||
		!adminPointsAt(adm, wt) {
		return false, nil
	}
	if err := os.RemoveAll(adm); err != nil {
		return false, err
	}
	return true, os.Remove(filepath.Join(wt, ".git"))
}

func headSHA(ctx context.Context, wt string) (string, error) {
	return git(ctx, wt, "rev-parse", "HEAD")
}

// currentBranch is "" on a detached HEAD.
func currentBranch(ctx context.Context, wt string) string {
	// Its HEAD file says so, without a process per worktree. Refs kept in a reftable leave
	// ".invalid" there: ask git then.
	if b, err := os.ReadFile(filepath.Join(adminDir(wt), "HEAD")); err == nil && adminDir(wt) != "" {
		name, onBranch := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: refs/heads/")
		if !onBranch {
			return ""
		}
		if name != ".invalid" {
			return name
		}
	}
	return gitMaybe(ctx, wt, "symbolic-ref", "-q", "--short", "HEAD")
}

// statusLines lists uncommitted and untracked (not ignored) paths, as porcelain lines.
//
// It fails when git says anything on stderr: on a dead mount ("Device not configured") git
// still exits 0 and lists every unreadable file as changed.
func statusLines(ctx context.Context, wt string) ([]string, error) {
	// --no-optional-locks: looking must not write. A plain status refreshes and rewrites the
	// index, which would make the worktree look just touched.
	// core.preloadIndex: git's threads cost 2.5 times the CPU here and are no faster.
	args := []string{"git", "--no-optional-locks", "-c", "core.preloadIndex=false", "-C", wt, "status", "--porcelain=v1",
		"--untracked-files=all", "--ignore-submodules=none"}
	r, err := run(ctx, cmdOpts{timeout: 10 * time.Minute}, args...)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.err) != "" {
		return nil, exitError(strings.Join(args, " "), r)
	}
	return r.lines(), nil
}

func inProgress(wt string) []string {
	adm := adminDir(wt)
	if adm == "" {
		return nil
	}
	var out []string
	for _, n := range []string{"MERGE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD",
		"REVERT_HEAD", "BISECT_LOG"} {
		if exists(filepath.Join(adm, n)) {
			out = append(out, n)
		}
	}
	return out
}

func isLocked(wt string) bool {
	adm := adminDir(wt)
	return adm != "" && exists(filepath.Join(adm, "locked"))
}

// onRemote reports whether a branch of remote contains sha.
func onRemote(ctx context.Context, wt, sha, remote string) bool {
	out := gitMaybe(ctx, wt, "for-each-ref", "--contains", sha, "--format=%(refname)", "refs/remotes/"+remote)
	for _, l := range strings.Split(out, "\n") {
		if l != "" && !strings.HasSuffix(l, "/HEAD") {
			return true
		}
	}
	return false
}

func refSHA(ctx context.Context, repo, ref string) string {
	return gitMaybe(ctx, repo, "rev-parse", "-q", "--verify", ref)
}

func changedBetween(ctx context.Context, wt, a, b string, paths []string) bool {
	if a == b {
		return false
	}
	out, err := git(ctx, wt, append([]string{"diff", "--name-only", a, b, "--"}, paths...)...)
	return err != nil || out != "" // an unknown commit: rerun rather than guess
}

func branchCheckedOutAt(ctx context.Context, repo, branch string) (string, error) {
	out, err := git(ctx, repo, "worktree", "list", "--porcelain")
	wt := ""
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok {
			wt = p
		} else if l == "branch refs/heads/"+branch {
			return wt, err
		}
	}
	return "", err
}
