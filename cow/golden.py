"""The golden worktree (warmed checkout of the base), its spares, recycling, and the trash."""
from __future__ import annotations

import os
import secrets
import time
from typing import Callable, Dict, List, Optional, Tuple

from . import config, gitx, sysfs
from .config import Repo
from .util import (CmdError, cow_argv, detach, flock, log, read_json, run, say, sh_step,
                   write_json)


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


def manifest(repo: Repo, gold: Dict) -> sysfs.Manifest:
    """The golden's file list. Read once per generation: every clone and sync starts here."""
    p = os.path.join(gold["dir"], "manifest.pickle")
    m = sysfs.load_manifest(p)
    if m is None:
        m = sysfs.scan(gold["path"], skip=(".git",))
        sysfs.save_manifest(p, m)
    return m


def stale_steps(repo: Repo, wt: str, old: str, new: str) -> Tuple[List[Dict], List[str]]:
    """The warm steps whose inputs differ between two commits, and the names of those that
    can't run at `new` because none of their inputs exist there (a branch older than the
    step: running it would only fail)."""
    due, skipped = [], []
    for step in repo.warm:
        watch = step.get("watch", [])
        if not gitx.changed_between(wt, old, new, watch):
            continue
        if watch and not any(os.path.lexists(os.path.join(wt, w)) for w in watch):
            skipped.append(step["name"])
        else:
            due.append(step)
    return due, skipped


def refresh(repo: Repo, force: bool = False) -> Optional[Dict]:
    """Bring the golden to the base's tip: carried forward from the current one, or built
    from nothing when forced, when there is none, or when the last full build is old."""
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
        full_at = cur.get("full_at", cur["created_at"]) if cur else 0
        meta = None
        if cur and not force and time.time() - full_at < repo.refresh_full_every_h * 3600:
            try:
                meta = _build(repo, target, cur)
            except (CmdError, RuntimeError, OSError) as e:
                log("golden-forward-failed", error=str(e))
                say(f"carrying the golden forward failed ({e}); building it from nothing")
        if meta is None:
            meta = _build(repo, target, None)
        gen = meta["gen"]
        link = os.path.join(repo.golden_dir, "current")
        tmp = f"{link}.tmp{os.getpid()}"
        os.symlink(str(gen), tmp)
        os.replace(tmp, link)
        log("golden", gen=gen, commit=target, total_s=meta["total_s"], steps=meta["steps"],
            how=meta["how"])
        say(f"golden {gen} ready in {meta['total_s']} s ({meta['how']})")
        # The last generation's golden and spares are nearly the new one: they become its spares.
        discard_spares(repo, keep_gen=gen)
        with flock(os.path.join(repo.state, "golden.lock")):  # no clone reads them now
            for g in _gens(repo):
                if g != gen:
                    _retire_golden(repo, os.path.join(repo.golden_dir, str(g)))
        return meta


def _build(repo: Repo, target: str, cur: Optional[Dict]) -> Dict:
    """Make the next generation at target, from a clone of `cur`, or from nothing."""
    gen = (_gens(repo) or [0])[-1] + 1
    gen_dir = os.path.join(repo.golden_dir, str(gen))
    path = os.path.join(gen_dir, repo.subdir)
    logf = os.path.join(repo.state, "logs", f"golden-{gen}.log")
    # Hooks off: the golden must stay exactly the commit. A post-checkout hook that edits a
    # tracked file and hides it with skip-worktree would make every later checkout of a
    # branch that changes that file abort.
    nohooks = ("-c", "core.hooksPath=/dev/null")
    t0 = time.time()
    say(f"building golden {gen} at {target[:9]}{'' if cur else ' from nothing'} (log: {logf})")
    try:
        if cur:
            meta = claim_spare(repo, gen_dir, gen=cur["gen"])
            if not meta:
                make_spare(repo, cur, dest=gen_dir, pause=gentle(repo))
                meta = read_json(os.path.join(gen_dir, "meta.json"), {})
            adm = gitx.register_worktree(repo.common_git_dir, path, f"cow-golden-{gen}",
                                         meta["commit"], os.path.join(gen_dir, "index"))
            with open(os.path.join(adm, "locked"), "w") as f:
                f.write("cow golden\n")
            for n in ("index", "meta.json"):
                os.unlink(os.path.join(gen_dir, n))
            gitx.git(path, *nohooks, "checkout", "-q", "--detach", target, timeout=600)
            left = gitx.status_lines(path)
            if left:  # e.g. the base stopped ignoring something the last golden generated
                raise RuntimeError(f"{len(left)} file(s) don't match {target[:9]}, "
                                   f"e.g. {left[0][3:]}")
            due, _ = stale_steps(repo, path, meta["commit"], target)
        else:
            os.makedirs(gen_dir)
            gitx.git(repo.repo, *nohooks, "worktree", "add", "--detach", "--lock", "--reason",
                     "cow golden", path, target, timeout=600)
            due = repo.warm
        steps = {}
        for step in due:
            say(f"  warm {step['name']}")
            steps[step["name"]] = round(sh_step(step["run"], path, logf), 1)
        now = time.time()
        meta = {"gen": gen, "commit": target, "created_at": int(now), "pristine_at": now,
                "full_at": cur.get("full_at", cur["created_at"]) if cur else int(now),
                "how": "carried forward" if cur else "from nothing",
                "admin": gitx.admin_dir(path), "steps": steps, "total_s": round(now - t0, 1)}
        write_json(os.path.join(gen_dir, "meta.json"), meta)
        meta["dir"], meta["path"] = gen_dir, path
        manifest(repo, meta)
        return meta
    except BaseException:
        say(f"golden {gen} failed; removing it")
        if os.path.exists(gen_dir):
            _retire_golden(repo, gen_dir, reuse=False)
        raise


def _retire_golden(repo: Repo, gen_dir: str, reuse: bool = True) -> None:
    path = os.path.join(gen_dir, repo.subdir)
    name = f"golden-{os.path.basename(gen_dir)}"
    meta = read_json(os.path.join(gen_dir, "meta.json"), {})
    if reuse and recycle_worktree(repo, path, name, meta.get("pristine_at")):
        sysfs.guarded_rmtree(gen_dir, repo.golden_dir)
        return
    if os.path.exists(os.path.join(path, ".git")):
        gitx.git(repo.repo, "worktree", "unlock", path, check=False)
        if move_worktree_to_trash(repo, path, name):
            sysfs.guarded_rmtree(gen_dir, repo.golden_dir)
            return
    trash(repo, gen_dir, name)


# ---------- recycling ----------
#
# Deleting a worktree and cloning the next one touches every file twice. A removed tree is
# already almost a spare, so it is kept, and sync_tree replaces only what differs.

def _recyclable(repo: Repo) -> List[str]:
    try:
        return sorted(os.path.join(repo.recycle_dir, n) for n in os.listdir(repo.recycle_dir)
                      if not n.startswith("."))
    except OSError:
        return []


def recycle_worktree(repo: Repo, wt: str, label: str, pristine_at: Optional[float]) -> bool:
    """Unregister a worktree nobody needs and keep its files for a spare. False: not kept
    (enough are waiting, the disk is low, or its age is unknown), and nothing was changed."""
    if not pristine_at or not sysfs.inside(wt, repo.root) or \
            len(_recyclable(repo)) >= repo.spares + repo.recycle_keep or \
            sysfs.free_bytes(repo.root) < repo.floor_gb * 2**30:
        return False
    if not gitx.unregister_worktree(repo.common_git_dir, wt):
        return False
    _keep_tree(repo, wt, label, pristine_at)
    return True


def _keep_tree(repo: Repo, tree: str, label: str, pristine_at: float) -> None:
    """Into the recycle dir under a name starting with a dot until it is complete."""
    name = f"{int(time.time())}-{label}-{secrets.token_hex(3)}"
    tmp = os.path.join(repo.recycle_dir, f".{name}")
    os.makedirs(tmp)
    write_json(os.path.join(tmp, "meta.json"), {"pristine_at": pristine_at, "from": label})
    os.rename(tree, os.path.join(tmp, repo.subdir))
    os.rename(tmp, os.path.join(repo.recycle_dir, name))


def _trim_recyclable(repo: Repo) -> None:
    low = sysfs.free_bytes(repo.root) < repo.floor_gb * 2**30
    for d in _recyclable(repo)[:None if low else -repo.recycle_keep or None]:
        trash(repo, d, f"recycle-{os.path.basename(d)}")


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


def gentle(repo: Repo) -> Callable[[float], None]:
    """A pause for background clones: rest half as long as the calls took. Not while a
    `cow new` is waiting for this spare."""
    want = os.path.join(repo.state, "want-spare")
    owed = 0.0

    def pause(took: float) -> None:
        nonlocal owed
        owed += took / 2
        if owed < 0.02:  # thousands of tiny sleeps would each overshoot by 1-2 ms
            return
        rest, owed = owed, 0.0
        try:
            wanted = time.time() - os.stat(want).st_mtime < 5
        except OSError:
            wanted = False
        if not wanted:
            time.sleep(min(rest, 0.1))
    return pause


def _fill_tree(repo: Repo, gold: Dict, m: sysfs.Manifest, dest: str, reuse: bool,
               pause: Callable[[float], None]) -> Dict:
    """Put a copy of the golden at dest: a recycled tree brought back in line, or a clone."""
    for d in _recyclable(repo) if reuse else []:
        meta = read_json(os.path.join(d, "meta.json"), {})
        if meta.get("pristine_at") and \
                sysfs.rename_noreplace(os.path.join(d, repo.subdir), dest):
            sysfs.guarded_rmtree(d, repo.recycle_dir)
            try:
                n = sysfs.sync_tree(gold["path"], dest, m, meta["pristine_at"],
                                    max_changes=m.counts[""] // 5 + 100, pause=pause)
                return {"how": "recycled", "replaced": n}
            except (sysfs.TooDifferent, OSError, RuntimeError) as e:
                log("recycle-gave-up", tree=os.path.basename(d), error=str(e))
                trash(repo, dest, "recycle-gave-up")
    sysfs.clone_tree(gold["path"], dest, m, pause=pause)
    return {"how": "cloned"}


def make_spare(repo: Repo, gold: Dict, dest: Optional[str] = None, reuse: bool = False,
               pause: Callable[[float], None] = lambda _: None) -> str:
    """Make a spare of the golden: <dir>/{<subdir>, index, meta.json}.

    The index is the golden's, refreshed against the copy's files, so the worktree that
    claims it starts with a clean, current index. Returns the spare's directory. It holds
    no .git file, so no git command run inside a spare can touch the golden.
    """
    tmp = os.path.join(repo.spares_dir, f".making-{gold['gen']}-{secrets.token_hex(4)}")
    os.makedirs(tmp)
    tree = os.path.join(tmp, repo.subdir)
    try:
        t = time.time()
        with flock(os.path.join(repo.state, "golden.lock"), shared=True):
            made = _fill_tree(repo, gold, manifest(repo, gold), tree, reuse, pause)
            sysfs.clonefile(os.path.join(gold["admin"], "index"), os.path.join(tmp, "index"))
        clone_s = time.time() - t
        gitargs = ["git", f"--git-dir={repo.common_git_dir}", f"--work-tree={tree}"]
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
        if made["how"] == "recycled" and run(gitargs + ["diff-files", "--quiet"], check=False,
                                             timeout=600, extra_env=ienv).returncode != 0:
            # sync_tree should make this impossible; git's own hashes get the last word.
            log("recycle-mismatch", gen=gold["gen"])
            trash(repo, tmp, "recycle-mismatch")
            return make_spare(repo, gold, dest=dest, reuse=False, pause=pause)
        now = time.time()
        write_json(os.path.join(tmp, "meta.json"),
                   {"gen": gold["gen"], "commit": gold["commit"], "created_at": int(now),
                    "pristine_at": now, "clone_s": round(clone_s, 1), **made})
        final = dest or os.path.join(repo.spares_dir, f"{gold['gen']}-{secrets.token_hex(4)}")
        if not sysfs.rename_noreplace(tmp, final):
            raise RuntimeError(f"{final} already exists")
        log("spare", gen=gold["gen"], s=round(now - t, 1), **made)
        return final
    except BaseException:
        if os.path.exists(tmp):
            sysfs.guarded_rmtree(tmp, repo.spares_dir)
        raise


def fill_spares(repo: Repo) -> int:
    made = 0
    while True:
        # Let go between spares, so a waiting `cow new` can take the one just made.
        with flock(os.path.join(repo.state, "spares.lock"), blocking=False) as got:
            gold = current(repo)
            if not got or not gold:
                break
            if spares_ready(repo, gold["gen"]) >= repo.spares:
                _trim_recyclable(repo)
                break
            if sysfs.free_bytes(repo.root) < repo.spare_min_gb * 2**30:
                log("spares-skipped", reason="low disk")
                _trim_recyclable(repo)
                break
            make_spare(repo, gold, reuse=True, pause=gentle(repo))
            made += 1
    if made:
        log("spares", made=made, gen=gold["gen"])
    return made


def claim_spare(repo: Repo, dest: str, gen: Optional[int] = None) -> Optional[Dict]:
    """Atomically move the newest spare (of gen) to dest. None when no spare is left."""
    for g, d in _spare_entries(repo):
        if gen is not None and g != gen:
            continue
        meta = read_json(os.path.join(d, "meta.json"), None)
        if not meta:
            continue
        if sysfs.rename_noreplace(d, dest):
            return meta
        if os.path.exists(dest):
            raise FileExistsError(dest)
    return None


def spare_or_clone(repo: Repo, gold: Dict, dest: str) -> Tuple[Dict, bool]:
    """A spare at dest, and whether it was ready. With none left, one is made here, one at
    a time across all cow commands: several clones at once each take several times longer."""
    meta = claim_spare(repo, dest)
    if meta:
        return meta, True
    say("no spare ready: making one now (~15 s)")
    want = os.path.join(repo.state, "want-spare")
    while True:
        with flock(os.path.join(repo.state, "spares.lock"), blocking=False) as got:
            meta = claim_spare(repo, dest)
            if meta:
                return meta, False
            if got:
                make_spare(repo, gold, dest=dest, reuse=True)
                return read_json(os.path.join(dest, "meta.json"), {}), False
        with open(want, "w"):  # tells a background fill to hurry
            pass
        time.sleep(0.2)


def discard_spares(repo: Repo, keep_gen: Optional[int]) -> None:
    for gen, d in _spare_entries(repo):
        if gen == keep_gen:
            continue
        name = f"spare-{os.path.basename(d)}"
        since = read_json(os.path.join(d, "meta.json"), {}).get("pristine_at")
        # Out of reach of claim_spare first: one rename, then it is ours to take apart.
        mine = os.path.join(repo.spares_dir, f".retiring-{secrets.token_hex(4)}")
        if not sysfs.rename_noreplace(d, mine):
            continue
        if since and len(_recyclable(repo)) < repo.spares + repo.recycle_keep:
            _keep_tree(repo, os.path.join(mine, repo.subdir), name, since)
            sysfs.guarded_rmtree(mine, repo.spares_dir)
        else:
            trash(repo, mine, name)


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


def sweep_leftovers(repo: Repo) -> None:
    """Trees a killed cow (or a crash of the Mac) left half made: to the trash after a day."""
    for top in (repo.spares_dir, repo.recycle_dir):
        for n in os.listdir(top):
            p = os.path.join(top, n)
            try:
                old = n.startswith(".") and time.time() - os.lstat(p).st_mtime > 86400
            except FileNotFoundError:
                continue  # just finished and renamed
            if old:
                trash(repo, p, f"leftover-{n.lstrip('.')}")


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
