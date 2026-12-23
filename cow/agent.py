"""Background jobs: the tick (prune, refresh, spares, trash) and the disk watchdog."""
from __future__ import annotations

import os
import plistlib
import signal
import subprocess
import time
from typing import Dict, List, Tuple

from . import config, golden, gitx, prs, sysfs, wt
from .config import Repo
from .util import (CmdError, flock, log, notify, process_cwds, read_json, run, say,
                   uptime_s, write_json)

RUST_PROCS = {"cargo", "rustc", "rustdoc", "clippy-driver", "cargo-clippy"}
NOTIFY_EVERY_S = 600
REFRESH_MIN_GAP_S = 1800  # a golden this young is kept even when the base moved on


# ---------- tick ----------

class TickTimeout(BaseException):
    """Raised by the tick's alarm. A BaseException, so no step's `except Exception` keeps it
    from unwinding, while the cleanups that catch BaseException (a half-built golden) run."""


def tick(repo: Repo) -> None:
    repo.ensure_dirs()
    if uptime_s() < repo.boot_quiet_min * 60:
        log("tick-waits", reason="just booted")
        return
    with flock(os.path.join(repo.state, "tick.lock"), blocking=False) as got:
        if not got:
            return
        phase = ["fetch"]
        t0 = time.time()

        def expire(signum, frame):
            raise TickTimeout(phase[0])

        old = signal.signal(signal.SIGALRM, expire)
        signal.alarm(max(1, int(repo.tick_max_min * 60)))
        try:
            _tick_steps(repo, phase)
        except TickTimeout:
            log("tick-timeout", phase=phase[0], s=round(time.time() - t0))
        finally:
            signal.alarm(0)
            signal.signal(signal.SIGALRM, old)


def _tick_steps(repo: Repo, phase: List[str]) -> None:
    try:
        gitx.git(repo.repo, "fetch", "--prune", "--no-tags", "-q", repo.remote, timeout=300)
    except CmdError as e:
        log("tick-fetch-failed", error=str(e))
    phase[0] = "prune"
    prune(repo)
    phase[0] = "refresh"
    if refresh_due(repo):
        try:
            golden.refresh(repo)
        except (SystemExit, Exception) as e:  # a failed refresh must not stop the rest
            log("refresh-failed", error=str(e))
    phase[0] = "spares"
    golden.fill_spares(repo)
    phase[0] = "trash"
    golden.sweep_leftovers(repo)
    golden.drain_trash(repo)
    if repo.sizes_budget_s > 0:
        phase[0] = "sizes"
        wt.measure_sizes(repo, budget_s=repo.sizes_budget_s)


def refresh_due(repo: Repo) -> bool:
    gold = golden.current(repo)
    if not gold:
        return True
    age = time.time() - gold["created_at"]
    if age > repo.refresh_every_h * 3600:
        return True
    if age < REFRESH_MIN_GAP_S:
        return False
    # Sooner once the base changed what a warm step reads: until then every new worktree
    # reruns that step (pnpm install and generate took ~80 s a worktree on 12-18).
    base = gitx.git(repo.repo, "rev-parse", "-q", "--verify",
                    f"refs/remotes/{repo.remote}/{repo.base}", check=False)
    return bool(base) and any(gitx.changed_between(repo.repo, gold["commit"], base,
                                                   step.get("watch", []))
                              for step in repo.warm)


def prune(repo: Repo, dry_run: bool = False) -> List[Tuple[str, str]]:
    """Remove worktrees whose PR merged or closed (past the grace) and that hold nothing."""
    names = wt.cow_names(repo)
    branches = {n: gitx.current_branch(repo.wt_path(n)) for n in names}
    try:
        info = prs.lookup(repo, [b for b in branches.values() if b])
        prs.save(repo, info)
    except (CmdError, KeyError, ValueError) as e:
        log("prune-gh-failed", error=str(e))
        return []
    cwds = process_cwds()
    grace = repo.prune_grace_min * 60
    out = []
    # The same worktrees are kept tick after tick: log one only when its reasons change.
    kept_path = os.path.join(repo.state, "kept.json")
    before, kept = read_json(kept_path, {}), {}
    for n in names:
        b = branches[n]
        pr = info.get(b or "")
        if not pr or pr["state"] not in ("MERGED", "CLOSED"):
            continue
        if time.time() - prs.ended_at(pr) < grace:
            continue
        if dry_run:
            bl = wt.blockers(repo, repo.wt_path(n), pr=pr, cwds=cwds)
            out.append((n, "would remove" if not bl else "keep: " + "; ".join(bl)))
            continue
        bl = wt.remove(repo, n, pr=pr, cwds=cwds, why=f"PR #{pr['number']} {pr['state'].lower()}")
        if bl:
            kept[n] = bl
            if before.get(n) != bl:
                log("prune-kept", name=n, pr=pr["number"], blockers=bl)
            out.append((n, "keep: " + "; ".join(bl)))
            continue
        out.append((n, f"removed (PR #{pr['number']} {pr['state'].lower()})"))
        # A merged branch whose tip is the PR's head lives on in the PR: drop the local ref.
        if pr["state"] == "MERGED" and b and \
                gitx.git(repo.repo, "rev-parse", "-q", "--verify", f"refs/heads/{b}", check=False) \
                == pr["headRefOid"] and not gitx.branch_checked_out_at(repo.repo, b):
            gitx.git(repo.repo, "branch", "-D", b, check=False)
    if not dry_run:
        write_json(kept_path, kept)
    return out


# ---------- watchdog ----------

def _rust_builds_under(repo: Repo) -> List[int]:
    """cargo processes working in a worktree (cwd or args under root), plus their children."""
    p = subprocess.run(["ps", "-axo", "pid=,ppid=,comm=,args="], capture_output=True, text=True)
    procs: Dict[int, Tuple[int, str, str]] = {}
    for line in p.stdout.splitlines():
        parts = line.split(None, 3)
        if len(parts) < 3:
            continue
        pid, ppid, comm = int(parts[0]), int(parts[1]), os.path.basename(parts[2])
        procs[pid] = (ppid, comm, parts[3] if len(parts) > 3 else "")
    cwds = process_cwds()
    root = repo.root.rstrip("/") + "/"
    roots = [pid for pid, (_, comm, args) in procs.items()
             if comm in RUST_PROCS and (cwds.get(pid, "").startswith(root) or root in args)]
    children: Dict[int, List[int]] = {}
    for pid, (ppid, _, _) in procs.items():
        children.setdefault(ppid, []).append(pid)
    out, stack = [], list(roots)
    while stack:
        pid = stack.pop()
        if pid in out:
            continue
        out.append(pid)
        stack.extend(children.get(pid, []))
    return out


def watchdog(repo: Repo) -> None:
    repo.ensure_dirs()
    free = sysfs.free_bytes(repo.root)
    state_path = os.path.join(repo.state, "watchdog.json")
    st = read_json(state_path, {})
    if free < repo.watchdog_gb * 2**30:
        pids = _rust_builds_under(repo)
        for pid in reversed(pids):  # children first, then cargo
            try:
                os.kill(pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
        if pids:
            log("watchdog-stopped", free_gb=round(free / 2**30, 1), pids=pids)
        if pids or time.time() - st.get("notified_at", 0) > NOTIFY_EVERY_S:
            msg = f"{sysfs.gb(free)} free."
            if pids:
                msg += f" Stopped {len(pids)} cargo/rustc process(es) in {repo.name} worktrees."
            msg += " cow list shows what each worktree holds."
            notify("Disk almost full", msg)
            st["notified_at"] = time.time()
            log("watchdog-low", free_gb=round(free / 2**30, 1))
    # Once an hour: keep the shared cargo build dir under its cap, while nothing builds.
    if time.time() - st.get("cargo_checked_at", 0) > 3600:
        st["cargo_checked_at"] = time.time()
        size = _du_bytes(repo.cargo_build_dir)
        if size > repo.cargo_cap_gb * 2**30 and not _any_rust_running():
            if golden.trash(repo, repo.cargo_build_dir, "cargo-build"):
                os.makedirs(repo.cargo_build_dir, exist_ok=True)
                log("cargo-cache-reset", bytes=size)
                golden.drain_in_background(repo)
    write_json(state_path, st)


def _du_bytes(path: str) -> int:
    if not os.path.isdir(path):
        return 0
    p = subprocess.run(["du", "-sk", path], capture_output=True, text=True)
    try:
        return int(p.stdout.split()[0]) * 1024
    except (IndexError, ValueError):
        return 0


def _any_rust_running() -> bool:
    p = subprocess.run(["ps", "-axo", "comm="], capture_output=True, text=True)
    return any(os.path.basename(l.strip()) in RUST_PROCS for l in p.stdout.splitlines())


# ---------- launchd ----------

AGENTS = {
    "dev.cow.watchdog": (["watchdog"], 60),
    "dev.cow.tick": (["tick"], 900),
}


def _plist_path(label: str) -> str:
    return os.path.join(config.HOME, "Library/LaunchAgents", f"{label}.plist")


def agents_install(repo: Repo, argv: List[str]) -> None:
    uid = os.getuid()
    for label, (args, every) in AGENTS.items():
        plist = {
            "Label": label,
            "ProgramArguments": argv + ["--repo", repo.name] + args,
            "StartInterval": every,
            "RunAtLoad": True,
            "StandardOutPath": config.LOG_FILE,
            "StandardErrorPath": config.LOG_FILE,
            "EnvironmentVariables": {"PATH": config.BASE_PATH, "HOME": config.HOME},
            "ProcessType": "Background",
            "LowPriorityIO": label == "dev.cow.tick",
            "Nice": 10 if label == "dev.cow.tick" else 0,
        }
        path = _plist_path(label)
        with open(path, "wb") as f:
            plistlib.dump(plist, f)
        subprocess.run(["launchctl", "bootout", f"gui/{uid}/{label}"], capture_output=True)
        p = subprocess.run(["launchctl", "bootstrap", f"gui/{uid}", path], capture_output=True,
                           text=True)
        say(f"{label}: {'loaded' if p.returncode == 0 else 'FAILED ' + p.stderr.strip()}")


def agents_uninstall() -> None:
    uid = os.getuid()
    for label in AGENTS:
        subprocess.run(["launchctl", "bootout", f"gui/{uid}/{label}"], capture_output=True)
        try:
            os.unlink(_plist_path(label))
        except FileNotFoundError:
            pass
        say(f"{label}: removed")


def agents_status() -> Dict[str, str]:
    uid = os.getuid()
    out = {}
    for label in AGENTS:
        p = subprocess.run(["launchctl", "print", f"gui/{uid}/{label}"], capture_output=True,
                           text=True)
        out[label] = "loaded" if p.returncode == 0 else "not loaded"
    return out
