"""Worktrees: new, rm, list, path, and the one safety check every removal goes through."""
from __future__ import annotations

import json
import os
import re
import threading
import time
from typing import Dict, List, Optional

from . import golden, gitx, sysfs
from .config import Repo
from .util import (CmdError, flock, log, procs_inside, proc_name, read_json, run, say, sh_step,
                   write_json)

MARKER = ".cow.json"
NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$")


def is_cow(repo: Repo, name: str) -> bool:
    return os.path.isfile(os.path.join(repo.wt_dir(name), MARKER))


def cow_names(repo: Repo) -> List[str]:
    try:
        names = os.listdir(repo.root)
    except OSError:
        return []
    return sorted(n for n in names if not n.startswith(".") and is_cow(repo, n))


def marker(repo: Repo, name: str) -> Dict:
    return read_json(os.path.join(repo.wt_dir(name), MARKER), {})


def name_for(branch: str) -> str:
    return re.sub(r"[^A-Za-z0-9._-]", "-", branch).strip("-.")


# ---------- safety ----------

def blockers(repo: Repo, wt: str, pr: Optional[Dict] = None,
             cwds: Optional[Dict[int, str]] = None) -> List[str]:
    """Why this worktree must not be deleted. Empty means nothing would be lost.

    Lost would be: uncommitted or untracked files, a HEAD no remote ref (or the PR's head)
    contains, an operation in progress, a lock, or a process working inside it.
    """
    out: List[str] = []
    if not os.path.isdir(wt):
        return [f"{wt} is not there (unmounted clove clone?)"]
    try:
        lines = gitx.status_lines(wt)
        sha = gitx.head_sha(wt)
    except CmdError as e:
        return [f"git can't read it: {e}"]
    if lines:
        out.append(f"{len(lines)} uncommitted or untracked file(s), e.g. {lines[0][3:]}")
    ops = gitx.in_progress(wt)
    if ops:
        out.append(f"in progress: {', '.join(ops)}")
    if gitx.is_locked(wt):
        out.append("locked (git worktree lock)")
    pushed = bool(gitx.remote_refs_containing(wt, sha, repo.remote))
    if not pushed and pr and pr.get("headRefOid") == sha:
        pushed = True  # the PR's head on GitHub, branch since deleted
    if not pushed:
        out.append(f"HEAD {sha[:9]} is on no {repo.remote} branch: unpushed commits")
    pids = procs_inside(os.path.dirname(wt), cwds)  # <root>/<name>: the worktree and beside it
    if pids:
        out.append("in use by " + ", ".join(f"{proc_name(p)} ({p})" for p in pids[:5]))
    return out


# ---------- new ----------

def new(repo: Repo, spec: str, name: Optional[str] = None, base: Optional[str] = None,
        detach_rev: Optional[str] = None, fetch: bool = True, enforce_floor: bool = True,
        min_free_gb: float = 2.0) -> str:
    t0 = time.time()
    repo.ensure_dirs()
    timings: Dict[str, float] = {}

    branch: Optional[str] = spec
    pr_num = None
    if spec.startswith("pr:"):
        pr_num = int(spec[3:])
        info = json.loads(run(["gh", "pr", "view", str(pr_num), "-R", repo.github, "--json",
                               "headRefName,isCrossRepository"], timeout=60).stdout)
        if info.get("isCrossRepository"):
            raise SystemExit(f"cow: PR #{pr_num} comes from a fork; check it out by hand")
        branch = info["headRefName"]
        name = name or f"pr-{pr_num}"
    if detach_rev:
        branch = None
    name = name or name_for(spec)
    if not NAME_RE.match(name):
        raise SystemExit(f"cow: bad worktree name {name!r}")
    d = repo.wt_dir(name)
    if os.path.lexists(d):
        kind = "a clove clone" if os.path.ismount(d) or not is_cow(repo, name) else "a cow worktree"
        raise SystemExit(f"cow: {d} exists ({kind}); pick another --name")

    free = sysfs.free_bytes(repo.root)
    floor = repo.floor_gb if enforce_floor else min_free_gb
    if free < floor * 2**30:
        raise SystemExit(f"cow: {sysfs.gb(free)} free, below the {floor:g} GB floor; refusing. "
                         "Free space first: `cow list` shows what each worktree holds, "
                         "`cow migrate --dry-run` what clove's clones hold.")

    gold = golden.current(repo)
    if not gold:
        raise SystemExit("cow: no golden yet; run `cow refresh`")

    if branch:
        other = gitx.branch_checked_out_at(repo.repo, branch)
        if other:
            raise SystemExit(f"cow: branch {branch} is already checked out at {other}")

    # Fetch while the tree is put in place.
    fetch_errors: Dict[str, str] = {}
    local = bool(branch) and gitx.ref_exists(repo.repo, f"refs/heads/{branch}")

    def fetch_ref(src: str, dst: str) -> None:
        try:
            gitx.git(repo.repo, "fetch", "--no-tags", "-q", "--no-write-fetch-head", repo.remote,
                     f"+{src}:{dst}", timeout=60)
        except CmdError as e:
            fetch_errors[src] = str(e)

    threads = []
    base_branch = base or repo.base
    if fetch:
        jobs = [(f"refs/heads/{base_branch}", f"refs/remotes/{repo.remote}/{base_branch}")]
        if branch and not local:
            jobs.append((f"refs/heads/{branch}", f"refs/remotes/{repo.remote}/{branch}"))
        for src, dst in jobs:
            th = threading.Thread(target=fetch_ref, args=(src, dst))
            th.start()
            threads.append(th)

    t = time.time()
    meta = golden.claim_spare(repo, d)
    if meta:
        timings["claim spare"] = time.time() - t
    else:
        say("no spare ready: cloning the golden now (~15 s)")
        golden.make_spare(repo, gold, dest=d)
        meta = read_json(os.path.join(d, "meta.json"), {})
        timings["clone golden"] = time.time() - t
    wt = repo.wt_path(name)

    try:
        t = time.time()
        gitx.register_worktree(repo.common_git_dir, wt, gitx.valid_admin_id(name), meta["commit"],
                               os.path.join(d, "index"))
        for f in ("index", "meta.json"):
            os.unlink(os.path.join(d, f))
        timings["register"] = time.time() - t

        t = time.time()
        for th in threads:
            th.join()
        timings["fetch wait"] = time.time() - t

        t = time.time()
        remote_ref = f"refs/remotes/{repo.remote}/{branch}" if branch else None
        if detach_rev:
            gitx.git(wt, "checkout", "-q", "--detach", detach_rev)
        elif local:
            gitx.git(wt, "checkout", "-q", branch)
        elif remote_ref and gitx.ref_exists(repo.repo, remote_ref):
            gitx.git(wt, "checkout", "-q", "-b", branch, "--track", f"{repo.remote}/{branch}")
        else:
            start = f"{repo.remote}/{base_branch}"
            if f"refs/heads/{base_branch}" in fetch_errors:
                say(f"fetch of {base_branch} failed; starting from the last fetched {start}")
            gitx.git(wt, "checkout", "-q", "-b", branch, "--no-track", start)
        timings["checkout"] = time.time() - t
    except BaseException:
        say("setting up the worktree failed; moving it to the trash")
        _discard_fresh(repo, name)
        raise

    dropped = drop_golden_extras(repo, wt, gold["path"])
    if dropped:
        timings["drop golden extras"] = 0
        log("golden-extras-dropped", name=name, paths=dropped[:20], count=len(dropped))
    head = gitx.head_sha(wt)
    logf = os.path.join(repo.state, "logs", f"wt-{name}.log")
    reran = []
    for step in repo.setup:
        t = time.time()
        try:
            sh_step(step["run"], wt, logf, timeout=120)
        except RuntimeError as e:
            say(f"setup {step['name']} failed: {e}")
        timings[step["name"]] = time.time() - t
    skipped = []
    for step in repo.warm:
        watch = step.get("watch", [])
        if not gitx.changed_between(wt, meta["commit"], head, watch):
            continue
        if watch and not any(os.path.lexists(os.path.join(wt, w)) for w in watch):
            # A branch older than the step itself: its inputs (often the script it runs)
            # don't exist here, so there is nothing to rebuild and running it would fail.
            say(f"skipping {step['name']}: none of its inputs are on this branch")
            skipped.append(step["name"])
            continue
        say(f"rerunning {step['name']}: its inputs differ from the golden's")
        t = time.time()
        try:
            sh_step(step["run"], wt, logf)
            reran.append(step["name"])
        except RuntimeError as e:
            say(f"{step['name']} failed (the worktree is usable; rerun it by hand): {e}")
        timings[step["name"]] = time.time() - t

    _write_cargo_config(repo, name)
    total = time.time() - t0
    write_json(os.path.join(d, MARKER), {
        "name": name, "branch": branch, "pr": pr_num, "created_at": int(time.time()),
        "golden_gen": meta.get("gen"), "golden_commit": meta.get("commit"), "reran": reran, "skipped": skipped,
        "timings_ms": {k: round(v * 1000) for k, v in timings.items()},
        "total_ms": round(total * 1000)})
    log("new", name=name, branch=branch, ms=round(total * 1000), spare="claim spare" in timings,
        reran=reran, skipped=skipped)
    say(f"{name} ready in {total:.1f} s" + (f" (reran {', '.join(reran)})" if reran else ""))
    golden.fill_in_background(repo)
    return wt


def drop_golden_extras(repo: Repo, wt: str, gold_path: str) -> List[str]:
    """Delete what the golden put in a fresh worktree that its branch doesn't ignore.

    The golden's ignored files (installs, generated code, downloads) come with every
    clone. A branch older than one of the base's ignore rules, or than a whole directory,
    sees them as new files, and a `git add -A` would commit them. Checked file by file
    (an untracked directory can hold both). Only for a worktree just checked out: nothing
    in it is anyone's work yet.
    """
    out = run(["git", "--no-optional-locks", "-C", wt, "ls-files", "--others",
               "--exclude-standard", "-z"], timeout=600).stdout
    files = [f for f in out.split("\0") if f]
    if not files:
        return []
    p = run(["git", "-C", gold_path, "check-ignore", "--stdin", "-z", "--no-index"],
            check=False, input="\0".join(files) + "\0", timeout=600)
    ignored = [f for f in p.stdout.split("\0") if f]
    dropped = []
    dirs = set()
    for rel in ignored:
        if not os.path.lexists(os.path.join(gold_path, rel)):
            continue  # not from the golden
        target = os.path.join(wt, rel)
        if not sysfs.inside(target, repo.root):
            continue
        os.unlink(target)
        dropped.append(rel)
        d = os.path.dirname(rel)
        while d:
            dirs.add(d)
            d = os.path.dirname(d)
    for d in sorted(dirs, key=lambda x: -x.count("/")):  # deepest first
        try:
            os.rmdir(os.path.join(wt, d))
        except OSError:
            pass  # not empty: tracked or other files live there
    return dropped


def _write_cargo_config(repo: Repo, name: str) -> None:
    """Cargo reads <worktree>/../.cargo/config.toml: each workspace builds in its own dir
    under <root>/.cow/cargo, out of the worktree.

    Not one dir for all: cargo hashes a workspace member by its path relative to the
    workspace root, so two worktrees' copies of a crate share artifact names and
    fingerprints, and one worktree links against the other's code (wrong binaries,
    false passes). `{workspace-path-hash}` gives each workspace its own dir. target/
    keeps only final binaries, so scripts that read target/ keep working.
    """
    cdir = os.path.join(repo.wt_dir(name), ".cargo")
    os.makedirs(cdir, exist_ok=True)
    # <name>/ so `cow rm` takes the worktree's build output with it; the hash keeps
    # two workspaces of one worktree (or a renamed path) apart.
    build_dir = os.path.join(repo.cargo_build_dir, name) + "/{workspace-path-hash}"
    with open(os.path.join(cdir, "config.toml"), "w") as f:
        f.write("# Written by cow: cargo intermediates live under the worktree root's .cow/cargo,\n"
                "# one dir per workspace (sharing one across worktrees mixes their crates).\n"
                f"[build]\nbuild-dir = {json.dumps(build_dir)}\n")


def rewrite_cargo_configs(repo: Repo) -> int:
    for n in cow_names(repo):
        _write_cargo_config(repo, n)
    return len(cow_names(repo))


def _remove_shell(repo: Repo, d: str) -> None:
    """<root>/<name> after its worktree moved out: delete only what cow wrote there."""
    for f in (MARKER, os.path.join(".cargo", "config.toml")):
        try:
            os.unlink(os.path.join(d, f))
        except FileNotFoundError:
            pass
    for sub in (".cargo", ""):
        try:
            os.rmdir(os.path.join(d, sub) if sub else d)
        except FileNotFoundError:
            continue
        except OSError:
            log("rm-left-files", dir=d)  # someone put files beside the worktree: keep them
            return


def _discard_fresh(repo: Repo, name: str) -> None:
    """Undo a new worktree that never became usable (it holds nothing of anyone's)."""
    d = repo.wt_dir(name)
    wt = repo.wt_path(name)
    if gitx.admin_dir(wt) and golden.move_worktree_to_trash(repo, wt, name):
        _remove_shell(repo, d)
    elif os.path.exists(d):
        golden.trash(repo, d, name)
    golden.drain_in_background(repo)


# ---------- rm ----------

def remove(repo: Repo, name: str, pr: Optional[Dict] = None,
           cwds: Optional[Dict[int, str]] = None, why: str = "rm") -> List[str]:
    """Remove a cow worktree when nothing would be lost. Returns the blockers (empty = gone)."""
    d = repo.wt_dir(name)
    if os.path.ismount(d):
        return [f"{name} is a clove clone: use `cow migrate` (or clove)"]
    if not is_cow(repo, name):
        return [f"{name} is not a cow worktree"]
    wt = repo.wt_path(name)
    with flock(os.path.join(repo.state, f"wt-{name}.lock"), blocking=False) as got:
        if not got:
            return [f"{name} is busy (another cow command holds it)"]
        bl = blockers(repo, wt, pr=pr, cwds=cwds)
        if bl:
            return bl
        branch = gitx.current_branch(wt)
        sha = gitx.head_sha(wt)
        # Let go of the branch now, so it can be deleted while the files drain.
        gitx.git(wt, "checkout", "-q", "--detach", check=False)
        moved = golden.move_worktree_to_trash(repo, wt, name)
        if not moved:
            return ["git worktree move failed; see the log"]
        _remove_shell(repo, d)
        cargo = os.path.join(repo.cargo_build_dir, name)
        if os.path.isdir(cargo):
            golden.trash(repo, cargo, f"cargo-{name}")
    log("rm", name=name, branch=branch, head=sha, why=why)
    golden.drain_in_background(repo)
    return []


# ---------- list ----------

def sizes_cache(repo: Repo) -> Dict:
    return read_json(os.path.join(repo.state, "sizes.json"), {})


def measure_sizes(repo: Repo, names: Optional[List[str]] = None,
                  budget_s: Optional[float] = None) -> Dict:
    """Measure each worktree's unique bytes; with budget_s, the least recently measured
    first, stopping once budget_s has passed (always at least one). Measuring walks every
    file: a full pass took 46 min for 154 worktrees on 12-18, longer under load."""
    cache = sizes_cache(repo)
    todo = list(names if names is not None else cow_names(repo))
    if budget_s is not None:
        todo.sort(key=lambda n: cache.get(n, {}).get("at", 0))
    t0 = time.time()
    for n in todo:
        if budget_s is not None and n != todo[0] and time.time() - t0 > budget_s:
            break
        cache[n] = {"bytes": sysfs.tree_private_bytes(repo.wt_dir(n)), "at": int(time.time())}
    for n in list(cache):
        if not is_cow(repo, n):
            del cache[n]
    write_json(os.path.join(repo.state, "sizes.json"), cache)
    return cache


def rows(repo: Repo, measure: bool = False) -> List[Dict]:
    prs = read_json(os.path.join(repo.state, "prs.json"), {}).get("branches", {})
    names = cow_names(repo)
    sizes = measure_sizes(repo, names) if measure else sizes_cache(repo)
    out = []
    for n in names:
        wt = repo.wt_path(n)
        m = marker(repo, n)
        r = {"name": n, "path": wt, "created_at": m.get("created_at")}
        try:
            r["branch"] = gitx.current_branch(wt)
            r["head"] = gitx.head_sha(wt)[:9]
            r["changes"] = len(gitx.status_lines(wt))
            r["pushed"] = bool(gitx.remote_refs_containing(wt, r["head"], repo.remote))
        except CmdError as e:
            r["error"] = str(e)
        pr = prs.get(r.get("branch") or "")
        if pr:
            r["pr"] = f"#{pr['number']} {pr['state'].lower()}"
            if not r.get("pushed") and pr.get("headRefOid", "")[:9] == r.get("head"):
                r["pushed"] = True
        s = sizes.get(n)
        r["unique_bytes"] = s["bytes"] if s else None
        out.append(r)
    return out
