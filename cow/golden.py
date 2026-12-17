"""The golden worktree (warmed checkout of the base), its spares, and the trash."""
from __future__ import annotations

import os
import secrets
import time
from typing import Dict, List, Optional, Tuple

from . import config, gitx, sysfs
from .config import Repo
from .util import CmdError, detach, cow_argv, flock, log, read_json, run, say, sh_step, write_json


# ---------- golden ----------

def current(repo: Repo) -> Optional[Dict]:
    link = os.path.join(repo.golden_dir, "current")
    if not os.path.islink(link):
        return None
    gen_dir = os.path.join(repo.golden_dir, os.readlink(link))
    meta = read_json(os.path.join(gen_dir, "meta.json"), None)
    if not meta or not os.path.isdir(os.path.join(gen_dir, repo.subdir)):
        return None
    meta["dir"] = gen_dir
    meta["path"] = os.path.join(gen_dir, repo.subdir)
    return meta


def _gens(repo: Repo) -> List[int]:
    try:
        return sorted(int(n) for n in os.listdir(repo.golden_dir) if n.isdigit())
    except OSError:
        return []


def fetch_base(repo: Repo) -> str:
    gitx.git(repo.repo, "fetch", "--no-tags", "-q", "--no-write-fetch-head", repo.remote,
             f"+refs/heads/{repo.base}:refs/remotes/{repo.remote}/{repo.base}", timeout=120)
    return gitx.git(repo.repo, "rev-parse", f"refs/remotes/{repo.remote}/{repo.base}")


def refresh(repo: Repo, force: bool = False) -> Optional[Dict]:
    repo.ensure_dirs()
    with flock(os.path.join(repo.state, "refresh.lock"), blocking=False) as got:
        if not got:
            say("a golden refresh is already running")
            return None
        target = fetch_base(repo)
        repo = config.load(repo.name)  # the pack is read from the base just fetched
        cur = current(repo)
        if cur and cur["commit"] == target and not force:
            say(f"golden {cur['gen']} is already at {target[:9]}")
            return cur
        free = sysfs.free_bytes(repo.root)
        if free < repo.refresh_min_gb * 2**30:
            raise SystemExit(f"cow: {sysfs.gb(free)} free; a golden refresh needs "
                             f"{repo.refresh_min_gb:g} GB. Free space first (cow migrate).")
        gen = (_gens(repo) or [0])[-1] + 1
        gen_dir = os.path.join(repo.golden_dir, str(gen))
        path = os.path.join(gen_dir, repo.subdir)
        os.makedirs(gen_dir)
        logf = os.path.join(repo.state, "logs", f"golden-{gen}.log")
        t0 = time.time()
        say(f"building golden {gen} at {target[:9]} (log: {logf})")
        try:
            # Hooks off: the golden must stay exactly the commit. A post-checkout hook that
            # edits a tracked file and hides it with skip-worktree would make every later
            # checkout of a branch that changes that file abort.
            gitx.git(repo.repo, "-c", "core.hooksPath=/dev/null", "worktree", "add", "--detach",
                     "--lock", "--reason", "cow golden", path, target, timeout=600)
            steps = {}
            for step in repo.warm:
                say(f"  warm {step['name']}")
                steps[step["name"]] = round(sh_step(step["run"], path, logf), 1)
            meta = {"gen": gen, "commit": target, "created_at": int(time.time()),
                    "admin": gitx.admin_dir(path), "steps": steps,
                    "total_s": round(time.time() - t0, 1)}
            write_json(os.path.join(gen_dir, "meta.json"), meta)
        except BaseException:
            say(f"golden {gen} failed; removing it")
            _retire_golden(repo, gen_dir)
            raise
        link = os.path.join(repo.golden_dir, "current")
        tmp = f"{link}.tmp{os.getpid()}"
        os.symlink(str(gen), tmp)
        os.replace(tmp, link)
        log("golden", gen=gen, commit=target, total_s=meta["total_s"], steps=steps)
        say(f"golden {gen} ready in {meta['total_s']} s")
        # Older generations: their spares go, then the goldens themselves.
        discard_spares(repo, keep_gen=gen)
        with flock(os.path.join(repo.state, "golden.lock")):  # no inline clone reads them now
            for g in _gens(repo):
                if g != gen:
                    _retire_golden(repo, os.path.join(repo.golden_dir, str(g)))
        meta["dir"], meta["path"] = gen_dir, path
        return meta


def _retire_golden(repo: Repo, gen_dir: str) -> None:
    path = os.path.join(gen_dir, repo.subdir)
    if os.path.exists(os.path.join(path, ".git")):
        gitx.git(repo.repo, "worktree", "unlock", path, check=False)
        if move_worktree_to_trash(repo, path, f"golden-{os.path.basename(gen_dir)}"):
            sysfs.guarded_rmtree(gen_dir, repo.golden_dir)
            return
    trash(repo, gen_dir, f"golden-{os.path.basename(gen_dir)}")


# ---------- spares ----------

def _spare_entries(repo: Repo) -> List[Tuple[int, str]]:
    out = []
    try:
        names = os.listdir(repo.spares_dir)
    except OSError:
        return out
    for n in names:
        if n.startswith("."):
            continue
        try:
            out.append((int(n.split("-", 1)[0]), os.path.join(repo.spares_dir, n)))
        except ValueError:
            continue
    return sorted(out, reverse=True)


def spares_ready(repo: Repo, gen: Optional[int] = None) -> int:
    return sum(1 for g, _ in _spare_entries(repo) if gen is None or g == gen)


def make_spare(repo: Repo, gold: Dict, dest: Optional[str] = None) -> str:
    """Clone the golden into a spare: <dir>/{<subdir>, index, meta.json}.

    The index is the golden's, refreshed against the clone's files, so the worktree that
    claims it starts with a clean, current index. Returns the spare's directory.
    """
    tmp = os.path.join(repo.spares_dir, f".making-{gold['gen']}-{secrets.token_hex(4)}")
    os.makedirs(tmp)
    try:
        with flock(os.path.join(repo.state, "golden.lock"), shared=True):
            t = time.time()
            sysfs.clonefile(gold["path"], os.path.join(tmp, repo.subdir))
            sysfs.clonefile(os.path.join(gold["admin"], "index"), os.path.join(tmp, "index"))
            clone_s = time.time() - t
        # The clone's .git file points at the golden's registration: drop it, so no git
        # command run inside a spare can touch the golden. Claiming writes a new one.
        os.unlink(os.path.join(tmp, repo.subdir, ".git"))
        gitargs = ["git", f"--git-dir={repo.common_git_dir}",
                   f"--work-tree={os.path.join(tmp, repo.subdir)}"]
        ienv = {"GIT_INDEX_FILE": os.path.join(tmp, "index")}
        # Anything that marked golden files skip-worktree (a script run over every worktree
        # of the repo) is undone here, so a spare is always exactly the commit.
        flagged = [l[2:] for l in run(gitargs + ["ls-files", "-v"], extra_env=ienv,
                                      timeout=600).stdout.splitlines() if l.startswith("S ")]
        if flagged:
            run(gitargs + ["update-index", "--no-skip-worktree", "--", *flagged], extra_env=ienv)
            run(gitargs + ["checkout-index", "-f", "--", *flagged], extra_env=ienv)
            log("spare-normalized", paths=flagged)
        run(gitargs + ["update-index", "-q", "--refresh"], check=False, timeout=600, extra_env=ienv)
        write_json(os.path.join(tmp, "meta.json"),
                   {"gen": gold["gen"], "commit": gold["commit"], "created_at": int(time.time()),
                    "clone_s": round(clone_s, 1)})
        final = dest or os.path.join(repo.spares_dir, f"{gold['gen']}-{secrets.token_hex(4)}")
        if not sysfs.rename_noreplace(tmp, final):
            raise RuntimeError(f"{final} already exists")
        return final
    except BaseException:
        if os.path.exists(tmp):
            sysfs.guarded_rmtree(tmp, repo.spares_dir)
        raise


def fill_spares(repo: Repo) -> int:
    gold = current(repo)
    if not gold:
        return 0
    made = 0
    with flock(os.path.join(repo.state, "spares.lock"), blocking=False) as got:
        if not got:
            return 0
        while spares_ready(repo, gold["gen"]) < repo.spares:
            if sysfs.free_bytes(repo.root) < repo.spare_min_gb * 2**30:
                log("spares-skipped", reason="low disk")
                break
            make_spare(repo, gold)
            made += 1
    if made:
        log("spares", made=made, gen=gold["gen"])
    return made


def claim_spare(repo: Repo, dest: str) -> Optional[Dict]:
    """Atomically move the newest spare to dest. None when no spare is left."""
    for gen, d in _spare_entries(repo):
        meta = read_json(os.path.join(d, "meta.json"), None)
        if not meta:
            continue
        if sysfs.rename_noreplace(d, dest):
            return meta
        if os.path.exists(dest):
            raise FileExistsError(dest)
    return None


def discard_spares(repo: Repo, keep_gen: Optional[int]) -> None:
    for gen, d in _spare_entries(repo):
        if gen != keep_gen:
            trash(repo, d, f"spare-{os.path.basename(d)}")


# ---------- trash ----------

def trash(repo: Repo, path: str, label: str) -> Optional[str]:
    """Move a tree (inside root, not a registered worktree) to the trash: one rename."""
    if not sysfs.inside(path, repo.root):
        raise RuntimeError(f"refusing to trash {path}: not inside {repo.root}")
    os.makedirs(repo.trash_dir, exist_ok=True)
    dest = os.path.join(repo.trash_dir, f"{int(time.time())}-{label}-{secrets.token_hex(3)}")
    if sysfs.rename_noreplace(path, dest):
        return dest
    return None


def move_worktree_to_trash(repo: Repo, wt: str, label: str) -> Optional[str]:
    """`git worktree move` into the trash (a rename that keeps git's registration right)."""
    os.makedirs(repo.trash_dir, exist_ok=True)
    holder = os.path.join(repo.trash_dir, f"{int(time.time())}-{label}-{secrets.token_hex(3)}")
    os.makedirs(holder)
    dest = os.path.join(holder, repo.subdir)
    try:
        gitx.git(repo.repo, "worktree", "move", wt, dest, timeout=120)
        return dest
    except CmdError as e:
        log("trash-move-failed", path=wt, error=str(e))
        os.rmdir(holder)
        return None


def drain_trash(repo: Repo) -> int:
    """Delete everything in the trash. Registered worktrees go through `git worktree remove`."""
    n = 0
    with flock(os.path.join(repo.state, "drain.lock"), blocking=False) as got:
        if not got:
            return 0
        for entry in sorted(os.listdir(repo.trash_dir)) if os.path.isdir(repo.trash_dir) else []:
            holder = os.path.join(repo.trash_dir, entry)
            wt = os.path.join(holder, repo.subdir)
            adm = gitx.admin_dir(wt)
            if adm and os.path.isdir(adm) and not _admin_points_at(adm, wt) \
                    and not os.path.exists(_admin_target(adm)):
                # Moved without git (a fallback rename): point the registration here first.
                gitx.git(repo.repo, "worktree", "repair", wt, check=False)
            if adm and os.path.isdir(adm) and _admin_points_at(adm, wt):
                gitx.git(repo.repo, "worktree", "unlock", wt, check=False)
                gitx.git(repo.repo, "worktree", "remove", "--force", wt, check=False, timeout=1800)
            if os.path.lexists(holder):
                sysfs.guarded_rmtree(holder, repo.trash_dir)
            n += 1
    if n:
        log("trash-drained", entries=n)
    return n


def _admin_target(adm: str) -> str:
    try:
        with open(os.path.join(adm, "gitdir")) as f:
            return os.path.dirname(f.read().strip())
    except OSError:
        return ""


def _admin_points_at(adm: str, wt: str) -> bool:
    t = _admin_target(adm)
    return bool(t) and os.path.realpath(t) == os.path.realpath(wt)


def drain_in_background(repo: Repo) -> None:
    if os.environ.get("COW_NO_BACKGROUND"):
        return
    detach(cow_argv() + ["--repo", repo.name, "_drain"])


def fill_in_background(repo: Repo) -> None:
    if os.environ.get("COW_NO_BACKGROUND"):
        return
    detach(cow_argv() + ["--repo", repo.name, "_fill-spares"])
