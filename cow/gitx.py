"""Git plumbing: worktree registration without a checkout, state and push checks."""
from __future__ import annotations

import os
import re
import shutil
from typing import Dict, List, Optional

from . import sysfs
from .util import CmdError, run


def git(repo_or_wt: str, *args: str, check: bool = True, timeout: Optional[float] = 120,
        extra_env: Optional[Dict[str, str]] = None) -> str:
    return run(["git", "-C", repo_or_wt, *args], check=check, timeout=timeout,
               extra_env=extra_env).stdout.strip()


def admin_dir(wt: str) -> Optional[str]:
    """The worktree's private git dir (<repo>/.git/worktrees/<id>), from its .git file."""
    try:
        with open(os.path.join(wt, ".git")) as f:
            line = f.read().strip()
    except OSError:
        return None
    if not line.startswith("gitdir: "):
        return None
    d = line[len("gitdir: "):]
    return d if os.path.isabs(d) else os.path.normpath(os.path.join(wt, d))


def valid_admin_id(name: str) -> str:
    s = re.sub(r"[^A-Za-z0-9._-]", "-", name).strip(".-") or "wt"
    return s


def register_worktree(common: str, wt: str, admin_id: str, head: str, index_src: str) -> str:
    """Make an existing directory tree a git worktree of `common` (detached at head).

    Writes what `git worktree add` would: <common>/worktrees/<id>/{gitdir,commondir,HEAD,index}
    and <wt>/.git. The index comes from a copy whose stat data already matches wt's files,
    so the first status in the new worktree hashes nothing.
    """
    adm = os.path.join(common, "worktrees", admin_id)
    if os.path.exists(adm):
        raise RuntimeError(f"git already has a worktree registration named {admin_id} ({adm})")
    os.makedirs(adm)
    with open(os.path.join(adm, "gitdir"), "w") as f:
        f.write(os.path.join(wt, ".git") + "\n")
    with open(os.path.join(adm, "commondir"), "w") as f:
        f.write("../..\n")
    with open(os.path.join(adm, "HEAD"), "w") as f:
        f.write(head + "\n")
    sysfs.clonefile(index_src, os.path.join(adm, "index"))
    gitfile = os.path.join(wt, ".git")
    tmp = gitfile + ".cow-tmp"
    with open(tmp, "w") as f:
        f.write(f"gitdir: {adm}\n")
    os.replace(tmp, gitfile)
    return adm


def unregister_worktree(common: str, wt: str) -> bool:
    """Forget a worktree (its private git dir) and leave its files. False when wt's .git
    file and the registration don't point at each other: then nothing is touched."""
    adm = admin_dir(wt)
    if not adm or os.path.realpath(os.path.dirname(adm)) != \
            os.path.realpath(os.path.join(common, "worktrees")):
        return False
    try:
        with open(os.path.join(adm, "gitdir")) as f:
            back = f.read().strip()
    except OSError:
        return False
    if os.path.realpath(back) != os.path.realpath(os.path.join(wt, ".git")):
        return False
    shutil.rmtree(adm)
    os.unlink(os.path.join(wt, ".git"))
    return True


def head_sha(wt: str) -> str:
    return git(wt, "rev-parse", "HEAD")


def current_branch(wt: str) -> Optional[str]:
    b = git(wt, "symbolic-ref", "-q", "--short", "HEAD", check=False)
    return b or None


def status_lines(wt: str) -> List[str]:
    """Uncommitted and untracked (not ignored) paths, as porcelain lines.

    Raises when git says anything on stderr: on a dead mount ("Device not configured")
    git still exits 0 and lists every unreadable file as changed.
    """
    # --no-optional-locks: looking must not write. A plain status refreshes and rewrites
    # the index, which would make the worktree look just touched.
    args = ["git", "--no-optional-locks", "-C", wt, "status", "--porcelain=v1",
            "--untracked-files=all", "--ignore-submodules=none"]
    p = run(args, check=False, timeout=600)
    if p.returncode != 0 or p.stderr.strip():
        raise CmdError(args, p)
    return [l for l in p.stdout.splitlines() if l.strip()]


IN_PROGRESS = ("MERGE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD", "REVERT_HEAD",
               "BISECT_LOG")


def in_progress(wt: str) -> List[str]:
    adm = admin_dir(wt)
    if not adm:
        return []
    return [n for n in IN_PROGRESS if os.path.exists(os.path.join(adm, n))]


def is_locked(wt: str) -> bool:
    adm = admin_dir(wt)
    return bool(adm) and os.path.exists(os.path.join(adm, "locked"))


def remote_refs_containing(wt: str, sha: str, remote: str) -> List[str]:
    out = git(wt, "for-each-ref", "--contains", sha, "--format=%(refname)", f"refs/remotes/{remote}",
              check=False)
    return [l for l in out.splitlines() if l and not l.endswith("/HEAD")]


def commit_exists(repo: str, sha: str) -> bool:
    return run(["git", "-C", repo, "cat-file", "-e", f"{sha}^{{commit}}"], check=False).returncode == 0


def is_ancestor(repo: str, a: str, b: str) -> bool:
    return run(["git", "-C", repo, "merge-base", "--is-ancestor", a, b], check=False).returncode == 0


def ref_exists(repo: str, ref: str) -> bool:
    return run(["git", "-C", repo, "show-ref", "--verify", "-q", ref], check=False).returncode == 0


def changed_between(wt: str, a: str, b: str, paths: List[str]) -> bool:
    if a == b:
        return False
    try:
        out = git(wt, "diff", "--name-only", a, b, "--", *paths)
    except CmdError:
        return True  # an unknown commit: rerun rather than guess
    return bool(out.strip())


def branch_checked_out_at(repo: str, branch: str) -> Optional[str]:
    out = git(repo, "worktree", "list", "--porcelain")
    wt = None
    for line in out.splitlines():
        if line.startswith("worktree "):
            wt = line[len("worktree "):]
        elif line == f"branch refs/heads/{branch}":
            return wt
    return None
