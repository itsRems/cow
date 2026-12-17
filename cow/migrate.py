"""Adopt clove's clones one at a time: keep the work, delete the image, same path."""
from __future__ import annotations

import glob
import os
import subprocess
import time
from typing import Dict, List, Optional

from . import gitx, prs, sysfs, wt
from .config import HOME, Repo
from .util import CmdError, log, process_cwds, procs_inside, read_json, run, say, write_json

CLOVE_HOME = os.path.join(HOME, ".clove")


def _clove_repo_dirs(repo: Repo) -> List[str]:
    out = []
    for d in glob.glob(os.path.join(CLOVE_HOME, "repos", "*")):
        if os.path.realpath(read_json(os.path.join(d, "repo.json"), {}).get("root", "")) == repo.repo:
            out.append(d)
    return out


def clones(repo: Repo) -> List[Dict]:
    out = []
    for rd in _clove_repo_dirs(repo):
        own = {c["clone"]: c for c in read_json(os.path.join(rd, "prune.json"), {}).get("checks", [])}
        for cd in glob.glob(os.path.join(rd, "clones", "*")):
            meta = read_json(os.path.join(cd, "meta.json"), None)
            if not meta:
                continue
            img = os.path.join(cd, "image.asif")
            alloc = os.stat(img).st_blocks * 512 if os.path.exists(img) else 0
            chk = own.get(meta["name"], {})
            out.append({
                "name": meta["name"], "branch": meta.get("branch"), "path": meta["path"],
                "mount": meta["mount"], "alloc": alloc, "own": chk.get("own_bytes"),
                "clove_verdict": chk.get("verdict"), "clove_reason": chk.get("reason"),
                "pr": (chk.get("pr") or {}),
            })
    # Largest first, by APFS's count of the image's unshared bytes (clove's own figure
    # reads 0 for clones it keeps). Unmeasured ones fall back to clove's figure.
    sizes = read_json(_sizes_path(repo), {})
    for c in out:
        m = sizes.get(c["name"])
        c["unique"] = m["bytes"] if m else c["own"]
        c["measured"] = bool(m)
    out.sort(key=lambda c: -(c["unique"] or 0))
    return out


def _sizes_path(repo: Repo) -> str:
    return os.path.join(repo.state, "clove-sizes.json")


def measure(repo: Repo) -> None:
    """APFS private size of every clove image (~5 s each), cached for ordering."""
    sizes = read_json(_sizes_path(repo), {})
    for rd in _clove_repo_dirs(repo):
        for cd in sorted(glob.glob(os.path.join(rd, "clones", "*"))):
            img = os.path.join(cd, "image.asif")
            if os.path.exists(img):
                sizes[os.path.basename(cd)] = {"bytes": sysfs.private_size(img),
                                               "at": int(time.time())}
                write_json(_sizes_path(repo), sizes)
    names = {c["name"] for c in clones(repo)}
    write_json(_sizes_path(repo), {k: v for k, v in sizes.items() if k in names})


def _mounted_ok(c: Dict) -> bool:
    """Mounted and readable. A dead mount still answers stat from cache but fails reads
    with "Device not configured", so read real file contents."""
    try:
        if not os.path.ismount(c["mount"]):
            return False
        with open(os.path.join(c["path"], ".git")) as f:
            f.read()
        for name in sorted(os.listdir(c["path"])):
            fp = os.path.join(c["path"], name)
            if os.path.isfile(fp) and not os.path.islink(fp):
                with open(fp, "rb") as f:
                    f.read(4096)
                break
        return True
    except OSError:
        return False


def _mount(repo: Repo, c: Dict, timeout: float = 120) -> bool:
    if _mounted_ok(c):
        return True
    try:
        _clove(["-C", repo.repo, "path", c["name"]], timeout=timeout)
    except CloveStillRunning:
        return False
    return _mounted_ok(c)


def _users(c: Dict, cwds: Dict[int, str]) -> List[str]:
    """Processes in the clone: cwd inside, or its path in their arguments (rx-watch, agents)."""
    pids = set(procs_inside(c["mount"], cwds))
    p = subprocess.run(["ps", "-axo", "pid=,args="], capture_output=True, text=True)
    needle = c["mount"].rstrip("/") + "/"
    for line in p.stdout.splitlines():
        parts = line.strip().split(None, 1)
        if len(parts) == 2 and needle in parts[1] and int(parts[0]) != os.getpid():
            pids.add(int(parts[0]))
    names = []
    for pid in sorted(pids):
        q = subprocess.run(["ps", "-o", "comm=", "-p", str(pid)], capture_output=True, text=True)
        names.append(f"{os.path.basename(q.stdout.strip()) or '?'} ({pid})")
    return names


def inspect(repo: Repo, c: Dict, mount: bool, cwds: Dict[int, str],
            pr_info: Dict[str, Dict]) -> Dict:
    r = dict(c)
    r["users"] = _users(c, cwds)
    r["pr_live"] = pr_info.get(c.get("branch") or "") or {}
    ok = _mount(repo, c) if mount else _mounted_ok(c)
    if not ok:
        r["action"] = "unknown: not mounted (dry run reads only mounted clones; --mount to look)" \
            if not mount else "skip: won't mount"
        return r
    try:
        r["status"] = gitx.status_lines(c["path"])
        r["head"] = gitx.head_sha(c["path"])
        r["branch_now"] = gitx.current_branch(c["path"])
        r["ops"] = gitx.in_progress(c["path"])
    except CmdError as e:
        r["action"] = f"skip: git can't read it ({e})"
        return r
    r["idle_min"] = _idle_minutes(c["path"], r["status"])
    pr = pr_info.get(r["branch_now"] or "") or {}
    r["pr_live"] = pr
    r["pushed"] = bool(gitx.remote_refs_containing(c["path"], r["head"], repo.remote)) or \
        pr.get("headRefOid") == r["head"]
    if r["users"]:
        r["action"] = "skip: in use by " + ", ".join(r["users"][:3])
    elif r["ops"]:
        r["action"] = f"skip: {', '.join(r['ops'])} in progress"
    elif not r["status"] and r["pushed"] and pr.get("state") in ("MERGED", "CLOSED"):
        r["action"] = "delete"
    elif r["idle_min"] < ADOPT_IDLE_MIN:
        # An agent driving the clone by absolute path has no process in it: only its
        # writes show. Adopting mid-edit could lose what it writes after the export.
        r["action"] = f"skip: touched {r['idle_min']:.0f} min ago"
    else:
        r["action"] = "adopt"
    return r


ADOPT_IDLE_MIN = 30


def _activity(path: str, status: List[str]) -> float:
    """Newest write a person or agent made: HEAD, the reflog, and every changed or new file.

    Not the index: any `git status` (clove's watcher, an editor) rewrites it. Staging shows
    anyway, through the staged files' own times."""
    adm = gitx.admin_dir(path) or ""
    paths = [os.path.join(adm, n) for n in ("HEAD", os.path.join("logs", "HEAD"))]
    for line in status:
        rel = line[3:].split(" -> ")[-1].strip('"')
        paths.append(os.path.join(path, rel))
    newest = 0.0
    for p in paths:
        try:
            newest = max(newest, os.lstat(p).st_mtime)
        except OSError:
            pass
    return newest


def _idle_minutes(path: str, status: List[str]) -> float:
    return (time.time() - _activity(path, status)) / 60


def _export(repo: Repo, r: Dict) -> str:
    """Save everything a clone holds that git's refs don't: index, edits, new files, .env*."""
    d = os.path.join(repo.state, "adopt", f"{r['name']}-{int(time.time())}")
    os.makedirs(d)
    p = r["path"]
    with open(os.path.join(d, "staged.patch"), "w") as f:
        f.write(gitx.git(p, "diff", "--cached", "--binary", timeout=600) + "\n")
    with open(os.path.join(d, "unstaged.patch"), "w") as f:
        f.write(gitx.git(p, "diff", "--binary", timeout=600) + "\n")
    untracked = [x for x in gitx.git(p, "ls-files", "--others", "--exclude-standard", "-z",
                                     timeout=600).split("\0") if x]
    ignored = [x for x in gitx.git(p, "ls-files", "--others", "--ignored", "--exclude-standard",
                                   "--directory", "-z", timeout=600).split("\0") if x]
    precious = [x for x in ignored if not x.endswith("/") and
                (os.path.basename(x).startswith(".env") or x.startswith(".claude/"))]
    precious += [x for x in ignored if x == ".claude/"]
    for label, files in (("untracked", untracked), ("precious", precious)):
        if files:
            run(["tar", "-cf", os.path.join(d, f"{label}.tar"), "--null", "-T", "-"], cwd=p,
                input="\0".join(files) + "\0", timeout=1800)
    write_json(os.path.join(d, "meta.json"), {
        "name": r["name"], "branch": r["branch_now"], "head": r["head"], "status": r["status"],
        "untracked": len(untracked), "precious": precious, "exported_at": int(time.time())})
    return d


def _untracked_bytes(path: str) -> int:
    files = [x for x in gitx.git(path, "ls-files", "--others", "--exclude-standard", "-z",
                                 timeout=600).split("\0") if x]
    total = 0
    for f in files:
        try:
            total += os.lstat(os.path.join(path, f)).st_size
        except OSError:
            pass
    return total


class CloveStillRunning(RuntimeError):
    pass


def _clove(args: List[str], timeout: float) -> subprocess.CompletedProcess:
    """Run clove. Past the timeout it is left running, never killed: a removal stopped
    halfway (an image unmounted but not trashed) is worse than a slow one. clove calls
    contend with each other (its own watcher, other sessions) and can wait minutes in the
    kernel under disk-image I/O."""
    # cwd "/": our own cwd must never hold a clone's mount.
    p = subprocess.Popen(["clove", *args], stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                         text=True, cwd="/", start_new_session=True)
    try:
        out, err = p.communicate(timeout=timeout)
    except subprocess.TimeoutExpired:
        raise CloveStillRunning(f"`clove {' '.join(args)}` still running after {timeout:.0f} s "
                                f"(pid {p.pid}); left it running")
    return subprocess.CompletedProcess(p.args, p.returncode, out, err)


def _clove_rm(repo: Repo, args: List[str], r: Dict) -> subprocess.CompletedProcess:
    """clove rm, retried once when it failed and left the clone exactly in place: clove can
    trip over a clone its own watcher pruned a moment earlier ("no clone named <other>")
    and give up on the one it was asked for. A retry with --json gets past it."""
    p = _clove(args, timeout=1800)
    if p.returncode != 0:
        _wait_gone(r, timeout=10)
    still = os.path.ismount(r["mount"]) and os.path.exists(r["path"])
    if p.returncode != 0 and still:
        log("clove-rm-retry", name=r["name"], out=(p.stderr or p.stdout).strip()[-300:])
        time.sleep(10)
        p = _clove(args[:-1] + ["--json", args[-1]], timeout=1800)
    return p


def _wait_gone(r: Dict, timeout: float = 60) -> None:
    """clove rm can exit before the unmount has settled: give it a moment."""
    end = time.time() + timeout
    while time.time() < end and (os.path.ismount(r["mount"]) or os.path.exists(r["path"])):
        time.sleep(2)


def adopt(repo: Repo, r: Dict) -> str:
    """One clone: export, clove rm (to clove's trash), cow new at the same path, re-apply,
    verify, then empty that clone from clove's trash. Raises on anything unexpected."""
    name, path = r["name"], r["path"]
    clove_c = ["-C", repo.repo]
    need = _untracked_bytes(path) + 512 * 2**20
    if sysfs.free_bytes(repo.root) < need:
        raise RuntimeError(f"{name}: exporting needs {sysfs.gb(need)}, more than is free")
    before = _activity(path, r["status"])
    exp = _export(repo, r)
    # Nothing may change between the export and clove rm: the export is all that's kept.
    if gitx.status_lines(path) != r["status"] or gitx.head_sha(path) != r["head"] \
            or _activity(path, r["status"]) != before:
        raise RuntimeError(f"{name}: changed while it was being saved; left as it was")
    gitx.git(repo.repo, "update-ref", f"refs/cow/adopt/{name}", r["head"])
    say(f"{name}: work saved to {exp}; HEAD pinned at refs/cow/adopt/{name}")

    rm_args = clove_c + ["rm", "--keep-branch", "--no-teardown"]
    if r["status"]:
        rm_args.append("--force")  # its changes are in the export, and in clove's trash
    p = _clove_rm(repo, rm_args + [name], r)
    _wait_gone(r)
    # What matters is that clove let go of the clone, not who did it: its own watcher can
    # prune the same clone a moment earlier, and then our rm fails with "no clone named".
    if os.path.ismount(r["mount"]) or os.path.exists(path):
        raise RuntimeError(f"{name}: clove rm didn't finish (exit {p.returncode}): "
                           f"{(p.stderr or p.stdout).strip()[-300:]}")
    return finish_adopt(repo, name, exp)


def latest_export(repo: Repo, name: str) -> Optional[str]:
    found = sorted(glob.glob(os.path.join(repo.state, "adopt", f"{name}-[0-9]*")))
    return found[-1] if found else None


def finish_adopt(repo: Repo, name: str, exp: str) -> str:
    """Second half of an adopt, once clove has let go of the clone: cow worktree at the
    same path, saved work back in, verified, then the clone emptied from clove's trash.
    Also what `cow migrate --resume <name>` runs after a clove rm that outlived cow."""
    meta = read_json(os.path.join(exp, "meta.json"), None)
    if not meta:
        raise RuntimeError(f"{name}: no export at {exp}")
    d = repo.wt_dir(name)
    branch, head = meta["branch"], meta["head"]
    if wt.is_cow(repo, name):
        # A resume after the worktree was made but not verified: check it again.
        return _verify_and_release(repo, name, exp, meta, repo.wt_path(name))
    if os.path.ismount(d) or os.path.exists(os.path.join(d, repo.subdir)):
        raise RuntimeError(f"{name}: clove still holds {d}; wait for its clove rm")
    if os.path.isdir(d) and not os.listdir(d):
        os.rmdir(d)

    tip = gitx.git(repo.repo, "rev-parse", "-q", "--verify", f"refs/heads/{branch}",
                   check=False) if branch else ""
    if branch and not tip:
        # Pruned with its branch meanwhile (clove's watcher deletes merged branches):
        # bring the branch back where it was, so the commit keeps a name.
        gitx.git(repo.repo, "branch", branch, head)
        tip = head
    if branch and tip == head:
        new_path = wt.new(repo, branch, name=name, fetch=False, enforce_floor=False)
    else:
        new_path = wt.new(repo, f"adopt-{name}", name=name, detach_rev=head, fetch=False,
                          enforce_floor=False)

    for patch, extra in (("staged.patch", ["--index"]), ("unstaged.patch", [])):
        pf = os.path.join(exp, patch)
        if os.path.getsize(pf) > 1:
            run(["git", "-C", new_path, "apply", "--binary", *extra, pf], timeout=600)
    for t in ("untracked.tar", "precious.tar"):
        tf = os.path.join(exp, t)
        if os.path.exists(tf):
            run(["tar", "-xpf", tf], cwd=new_path, timeout=1800)

    return _verify_and_release(repo, name, exp, meta, new_path)


def _verify_and_release(repo: Repo, name: str, exp: str, meta: Dict, new_path: str) -> str:
    """The worktree must match the clone exactly before clove's copy is let go."""
    branch, head = meta["branch"], meta["head"]
    got = sorted(gitx.status_lines(new_path))
    want = sorted(meta["status"])
    if gitx.head_sha(new_path) != head or got != want:
        raise RuntimeError(f"{name}: the adopted worktree differs from the clone "
                           f"(HEAD or {len(set(got) ^ set(want))} status line(s)). "
                           f"The clone is still in clove's trash (`clove trash`); export: {exp}")
    p = _clove(["-C", repo.repo, "trash", "empty", name], timeout=1800)
    if p.returncode != 0:
        log("adopt-trash-empty-failed", name=name, out=(p.stderr or p.stdout)[-300:])
        say(f"{name}: adopted, but `clove trash empty {name}` failed; the image still holds space")
    gitx.git(repo.repo, "update-ref", "-d", f"refs/cow/adopt/{name}", check=False)
    log("adopted", name=name, branch=branch, head=head, changes=len(want), export=exp)
    return new_path


def delete(repo: Repo, r: Dict) -> None:
    p = _clove_rm(repo, ["-C", repo.repo, "rm", "--keep-branch", "--purge", r["name"]], r)
    _wait_gone(r)
    if os.path.ismount(r["mount"]) or os.path.exists(r["path"]):
        raise RuntimeError(f"{r['name']}: clove rm --purge failed (exit {p.returncode}): "
                           f"{(p.stderr or p.stdout).strip()[-300:]}")
    if p.returncode != 0:  # pruned by clove's watcher instead: into its trash, not purged
        _clove(["-C", repo.repo, "trash", "empty", r["name"]], timeout=1800)
    log("migrate-deleted", name=r["name"], branch=r.get("branch_now"), head=r.get("head"))


def run_migration(repo: Repo, dry_run: bool, mount: bool, only: Optional[List[str]],
                  limit: Optional[int], ended: bool = False) -> List[Dict]:
    cs = clones(repo)
    if only:
        cs = [c for c in cs if c["name"] in only]
    cwds = process_cwds()
    try:
        pr_info = prs.lookup(repo, [c["branch"] for c in cs if c.get("branch")])
    except (CmdError, KeyError, ValueError) as e:
        say(f"PR lookup failed ({e}); nothing will be deleted outright")
        pr_info = {}
    if ended:
        cs = [c for c in cs if (pr_info.get(c.get("branch") or "") or {}).get("state")
              in ("MERGED", "CLOSED")]
    if limit:
        cs = cs[:limit]
    results = []
    for c in cs:
        r = inspect(repo, c, mount=mount or not dry_run, cwds=cwds, pr_info=pr_info)
        results.append(r)
        _print_row(r)
        if dry_run or r["action"] not in ("adopt", "delete"):
            continue
        free0 = sysfs.free_bytes(repo.root)
        try:
            if r["action"] == "delete":
                delete(repo, r)
            else:
                adopt(repo, r)
        except Exception as e:  # stop at the first surprise: one clone at a time
            r["error"] = str(e)
            log("migrate-stopped", name=r["name"], error=str(e))
            say(f"stopped: {e}")
            break
        say(f"  freed {sysfs.gb(sysfs.free_bytes(repo.root) - free0)}; "
            f"{sysfs.gb(sysfs.free_bytes(repo.root))} free")
    return results


def _print_row(r: Dict) -> None:
    size = f"{r['unique'] / 2**30:6.1f} GB" if r.get("unique") is not None else "     ? GB"
    bits = [size + ("" if r.get("measured") else "*"), f"{r['name']:<44}"]
    pr = r.get("pr_live") or r.get("pr") or {}
    if pr.get("number"):
        bits.append(f"#{pr['number']} {str(pr.get('state', '')).lower():<6}")
    if "status" in r:
        bits.append(f"{len(r['status'])} changed" if r["status"] else "clean")
        bits.append("pushed" if r.get("pushed") else "UNPUSHED")
    bits.append("-> " + r["action"])
    print("  ".join(bits), flush=True)
