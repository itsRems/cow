"""Running commands, logging, locks, process lookups, notifications."""
from __future__ import annotations

import fcntl
import json
import os
import re
import signal
import subprocess
import sys
import time
from contextlib import contextmanager
from typing import Dict, Iterator, List, Optional

from . import config

VERBOSE = bool(os.environ.get("COW_VERBOSE"))


def env() -> Dict[str, str]:
    e = dict(os.environ)
    e["PATH"] = config.BASE_PATH + ":" + e.get("PATH", "")
    # Never let a step prompt: no terminal behind a LaunchAgent.
    e.setdefault("CI", "1")
    e["GIT_TERMINAL_PROMPT"] = "0"
    return e


def run(args: List[str], cwd: Optional[str] = None, check: bool = True,
        timeout: Optional[float] = None, input: Optional[str] = None,
        extra_env: Optional[Dict[str, str]] = None) -> subprocess.CompletedProcess:
    e = env()
    if extra_env:
        e.update(extra_env)
    if VERBOSE:
        print(f"+ {' '.join(args)}" + (f"  (in {cwd})" if cwd else ""), file=sys.stderr)
    p = subprocess.run(args, cwd=cwd, env=e, text=True, capture_output=True,
                       timeout=timeout, input=input)
    if check and p.returncode != 0:
        raise CmdError(args, p)
    return p


class CmdError(RuntimeError):
    def __init__(self, args: List[str], p: subprocess.CompletedProcess):
        self.proc = p
        tail = (p.stderr or p.stdout or "").strip().splitlines()[-5:]
        super().__init__(f"{' '.join(args)} exited {p.returncode}: " + " | ".join(tail))


def sh_step(cmd: str, cwd: str, log_path: str, timeout: float = 1800) -> float:
    """Run a shell step under mise (the checkout's pinned node/pnpm), output to a log file."""
    t = time.time()
    os.makedirs(os.path.dirname(log_path), exist_ok=True)
    with open(log_path, "a") as log:
        log.write(f"\n$ {cmd}   (in {cwd}, {time.strftime('%F %T')})\n")
        log.flush()
        # Its own process group, so a timeout or an interrupted tick stops pnpm and the
        # rest of what the step started, not only mise.
        p = subprocess.Popen(["mise", "exec", "--", "/bin/zsh", "-c", cmd], cwd=cwd, env=env(),
                             stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
        try:
            code = p.wait(timeout=timeout)
        except BaseException:
            stop_group(p)
            raise
    if code != 0:
        raise RuntimeError(f"step `{cmd}` failed (exit {code}); log: {log_path}")
    return time.time() - t


def stop_group(p: subprocess.Popen, grace_s: float = 10) -> None:
    """SIGTERM a step's whole process group, then SIGKILL what is left after grace_s."""
    for sig in (signal.SIGTERM, signal.SIGKILL):
        try:
            os.killpg(p.pid, sig)
        except (ProcessLookupError, PermissionError):
            return
        try:
            p.wait(timeout=grace_s)
            return
        except subprocess.TimeoutExpired:
            continue


def log(event: str, **fields) -> None:
    rec = {"at": int(time.time()), "event": event, **fields}
    line = json.dumps(rec)
    try:
        os.makedirs(os.path.dirname(config.LOG_FILE), exist_ok=True)
        with open(config.LOG_FILE, "a") as f:
            f.write(f"{time.strftime('%F %T')} {line}\n")
    except OSError:
        pass  # a full disk must not turn logging into the failure


def say(msg: str) -> None:
    print(f"cow: {msg}", file=sys.stderr)


@contextmanager
def flock(path: str, shared: bool = False, blocking: bool = True) -> Iterator[bool]:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    fd = os.open(path, os.O_RDWR | os.O_CREAT, 0o644)
    try:
        mode = fcntl.LOCK_SH if shared else fcntl.LOCK_EX
        try:
            fcntl.flock(fd, mode | (0 if blocking else fcntl.LOCK_NB))
            got = True
        except BlockingIOError:
            got = False
        yield got
    finally:
        os.close(fd)


def process_cwds() -> Dict[int, str]:
    """pid -> cwd of every process this user can see."""
    p = subprocess.run(["lsof", "-nP", "-w", "-d", "cwd", "-Fpn"], capture_output=True, text=True)
    out: Dict[int, str] = {}
    pid = None
    for line in p.stdout.splitlines():
        if line.startswith("p"):
            pid = int(line[1:])
        elif line.startswith("n") and pid is not None:
            out[pid] = line[1:]
    return out


def procs_inside(path: str, cwds: Optional[Dict[int, str]] = None) -> List[int]:
    real = os.path.realpath(path).rstrip("/")
    cwds = process_cwds() if cwds is None else cwds
    me = {os.getpid(), os.getppid()}
    return [pid for pid, cwd in cwds.items()
            if pid not in me and (cwd == real or cwd.startswith(real + "/"))]


def proc_name(pid: int) -> str:
    p = subprocess.run(["ps", "-o", "comm=", "-p", str(pid)], capture_output=True, text=True)
    return os.path.basename(p.stdout.strip()) or "?"


def notify(title: str, msg: str) -> None:
    """A banner with no sound: never pass `sound name`."""
    def q(s: str) -> str:
        return s.replace("\\", "\\\\").replace('"', '\\"')
    subprocess.run(["osascript", "-e", f'display notification "{q(msg)}" with title "{q(title)}"'],
                   capture_output=True)


def detach(args: List[str]) -> None:
    """Start a background process that outlives this one, output to the log."""
    os.makedirs(os.path.dirname(config.LOG_FILE), exist_ok=True)
    with open(config.LOG_FILE, "a") as out:
        subprocess.Popen(args, stdin=subprocess.DEVNULL, stdout=out, stderr=out,
                         start_new_session=True, env=env())


def set_background() -> None:
    """Let everything else go first: lowest CPU priority for this process and what it starts.

    Not macOS's own background class (PRIO_DARWIN_BG): its disk throttling made a 20 s clone
    take over 4 min, and a `cow new` may be waiting for that clone.
    """
    try:
        os.nice(20)
    except OSError:
        pass


def uptime_s() -> float:
    """Seconds since boot. Infinite when it can't be read, so nothing waits on it."""
    p = subprocess.run(["/usr/sbin/sysctl", "-n", "kern.boottime"], capture_output=True, text=True)
    m = re.search(r"sec = (\d+)", p.stdout)
    return time.time() - int(m.group(1)) if m else float("inf")


def cow_argv() -> List[str]:
    return [sys.executable, os.path.join(os.path.dirname(os.path.dirname(__file__)), "bin", "cow")]


def read_json(path: str, default):
    try:
        with open(path) as f:
            return json.load(f)
    except (OSError, ValueError):
        return default


def write_json(path: str, data) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    tmp = f"{path}.tmp{os.getpid()}"
    with open(tmp, "w") as f:
        json.dump(data, f, indent=2)
        f.write("\n")
    os.replace(tmp, path)
