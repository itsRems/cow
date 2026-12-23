"""APFS primitives: clonefile(2), bounded tree clones, tree sync, private size, guarded delete."""
from __future__ import annotations

import ctypes
import errno
import os
import pickle
import shutil
import stat
import struct
import time
from typing import Callable, Dict, List, NamedTuple, Optional, Tuple

_libc = ctypes.CDLL("libc.dylib", use_errno=True)

CLONE_NOFOLLOW = 0x0001
FSOPT_NOFOLLOW = 0x0001
FSOPT_ATTR_CMN_EXTENDED = 0x0020
ATTR_CMNEXT_PRIVATESIZE = 0x0008


class _AttrList(ctypes.Structure):
    _fields_ = [
        ("bitmapcount", ctypes.c_ushort),
        ("reserved", ctypes.c_uint16),
        ("commonattr", ctypes.c_uint32),
        ("volattr", ctypes.c_uint32),
        ("dirattr", ctypes.c_uint32),
        ("fileattr", ctypes.c_uint32),
        ("forkattr", ctypes.c_uint32),
    ]


def clonefile(src: str, dst: str) -> None:
    """Copy-on-write clone of a file or a whole directory tree in one call.

    The destination must not exist. Both paths must be on the same APFS volume.
    """
    if _libc.clonefile(os.fsencode(src), os.fsencode(dst), CLONE_NOFOLLOW) != 0:
        e = ctypes.get_errno()
        raise OSError(e, f"clonefile {src} -> {dst}: {os.strerror(e)}")


# clonefile(2) on a directory is one system call, and until it returns APFS holds up every
# other program that creates or saves a file on the volume. Measured on a 273k-entry tree:
# one call blocked an unrelated 4 KB save for 10.7 s. So no call clones more than this many
# entries; bigger directories are made with mkdir and filled piece by piece.
CLONE_MAX_ENTRIES = 256

# name -> (kind, size, mtime_ns, mode, link target), kind one of "d", "f", "l"
Entry = Tuple[str, int, int, int, str]


class Manifest(NamedTuple):
    """What a finished tree holds, so cloning it or comparing with it never walks it again."""
    dirs: Dict[str, Dict[str, Entry]]  # relative directory ("" is the top) -> its entries
    counts: Dict[str, int]             # relative directory -> entries in its whole subtree
    modes: Dict[str, int]              # relative directory -> permission bits


def _entry(e: os.DirEntry) -> Entry:
    st = e.stat(follow_symlinks=False)
    if stat.S_ISLNK(st.st_mode):
        return ("l", 0, 0, 0, os.readlink(e.path))
    if stat.S_ISDIR(st.st_mode):
        return ("d", 0, 0, stat.S_IMODE(st.st_mode), "")
    return ("f", st.st_size, st.st_mtime_ns, stat.S_IMODE(st.st_mode), "")


def scan(top: str, skip: Tuple[str, ...] = ()) -> Manifest:
    """Read a tree's manifest. `skip` names entries of the top directory to leave out."""
    dirs: Dict[str, Dict[str, Entry]] = {}
    modes = {"": stat.S_IMODE(os.lstat(top).st_mode)}
    order: List[str] = []
    stack = [""]
    while stack:
        rel = stack.pop()
        order.append(rel)
        here = dirs[rel] = {}
        with os.scandir(os.path.join(top, rel) if rel else top) as it:
            for e in it:
                if not rel and e.name in skip:
                    continue
                ent = here[e.name] = _entry(e)
                if ent[0] == "d":
                    sub = f"{rel}/{e.name}" if rel else e.name
                    modes[sub] = ent[3]
                    stack.append(sub)
    counts: Dict[str, int] = {}
    for rel in reversed(order):  # children before their parents
        counts[rel] = sum(1 + (counts[f"{rel}/{n}" if rel else n] if ent[0] == "d" else 0)
                          for n, ent in dirs[rel].items())
    return Manifest(dirs, counts, modes)


def load_manifest(path: str) -> Optional[Manifest]:
    try:
        with open(path, "rb") as f:
            return Manifest(*pickle.load(f))
    except (OSError, EOFError, ValueError, TypeError, pickle.UnpicklingError):
        return None


def save_manifest(path: str, m: Manifest) -> None:
    tmp = f"{path}.tmp{os.getpid()}"
    with open(tmp, "wb") as f:
        pickle.dump(tuple(m), f, protocol=4)
    os.replace(tmp, path)


def _no_pause(_: float) -> None:
    pass


def clone_tree(src: str, dst: str, m: Manifest, rel: str = "",
               pause: Callable[[float], None] = _no_pause) -> None:
    """Clone src/rel to dst/rel in calls of at most CLONE_MAX_ENTRIES entries.

    dst/rel must not exist. `pause` runs after every call with the seconds it took, so
    background work can leave gaps for everyone else.
    """
    made: List[str] = []

    def timed_clone(r: str) -> None:
        t = time.monotonic()
        clonefile(os.path.join(src, r), os.path.join(dst, r))
        pause(time.monotonic() - t)

    stack = [rel]
    while stack:
        r = stack.pop()
        if r and m.counts[r] < CLONE_MAX_ENTRIES:
            timed_clone(r)
            continue
        os.mkdir(os.path.join(dst, r) if r else dst)
        made.append(r)
        for name, ent in m.dirs[r].items():
            sub = f"{r}/{name}" if r else name
            if ent[0] == "d":
                stack.append(sub)
            else:
                timed_clone(sub)
    for r in reversed(made):  # modes last: a read-only directory can't be filled
        os.chmod(os.path.join(dst, r) if r else dst, m.modes[r])


class TooDifferent(RuntimeError):
    """sync_tree gave up: replacing this many entries costs more than a fresh clone."""


def sync_tree(src: str, dst: str, m: Manifest, pristine_at: float,
              max_changes: Optional[int] = None,
              pause: Callable[[float], None] = _no_pause) -> int:
    """Turn dst, a used clone, back into an exact copy of src (whose manifest is m).

    Everything that differs is replaced with a fresh clone and everything src doesn't have
    is deleted. A file counts as untouched only when its size, mtime and mode match AND its
    ctime is not after pristine_at (when dst was last known to be cow's own copy): any write,
    even one that puts the old mtime back, moves the ctime, and nothing can set that back.
    Returns the number of entries replaced or deleted.
    """
    limit_ns = int(pristine_at * 1e9)
    changes = 0

    def changed() -> None:
        nonlocal changes
        changes += 1
        if max_changes is not None and changes > max_changes:
            raise TooDifferent(f"more than {max_changes} entries differ")

    stack = [""]
    while stack:
        rel = stack.pop()
        d = os.path.join(dst, rel) if rel else dst
        want = m.dirs[rel]
        if stat.S_IMODE(os.lstat(d).st_mode) != m.modes[rel] or not os.access(d, os.W_OK):
            os.chmod(d, m.modes[rel] | 0o700)  # writable while it is being worked on
        have = set()
        with os.scandir(d) as it:
            entries = list(it)
        for e in entries:
            have.add(e.name)
            w = want.get(e.name)
            st = e.stat(follow_symlinks=False)
            if w is not None:
                if w[0] == "d" and stat.S_ISDIR(st.st_mode):
                    stack.append(f"{rel}/{e.name}" if rel else e.name)
                    continue
                if w[0] == "l" and stat.S_ISLNK(st.st_mode) and os.readlink(e.path) == w[4]:
                    continue
                if w[0] == "f" and stat.S_ISREG(st.st_mode) and st.st_ctime_ns <= limit_ns and \
                        (st.st_size, st.st_mtime_ns, stat.S_IMODE(st.st_mode)) == w[1:4]:
                    continue
            if w is None:
                changed()
            else:
                have.discard(e.name)  # put back, and counted, below
            if stat.S_ISDIR(st.st_mode):
                guarded_rmtree(e.path, dst)
            else:
                os.unlink(e.path)
        for name, w in want.items():
            if name in have:
                continue
            changed()
            sub = f"{rel}/{name}" if rel else name
            if w[0] == "d":
                clone_tree(src, dst, m, sub, pause)
            else:
                clonefile(os.path.join(src, sub), os.path.join(dst, sub))
        if stat.S_IMODE(os.lstat(d).st_mode) != m.modes[rel]:
            os.chmod(d, m.modes[rel])
    return changes


_attrs = _AttrList(5, 0, 0, 0, 0, 0, ATTR_CMNEXT_PRIVATESIZE)
_buf = ctypes.create_string_buffer(32)


def private_size(path: str) -> int:
    """Bytes of this file that no other file shares (APFS clones share blocks)."""
    r = _libc.getattrlist(os.fsencode(path), ctypes.byref(_attrs), _buf, 32,
                          FSOPT_ATTR_CMN_EXTENDED | FSOPT_NOFOLLOW)
    if r != 0:
        return 0
    return struct.unpack_from("<q", _buf.raw, 4)[0]


def tree_private_bytes(top: str) -> int:
    """Sum of private bytes of every regular file under top: what deleting it frees."""
    total = 0
    stack = [top]
    while stack:
        d = stack.pop()
        try:
            it = os.scandir(d)
        except OSError:
            continue
        with it:
            for e in it:
                try:
                    if e.is_dir(follow_symlinks=False):
                        stack.append(e.path)
                    elif e.is_file(follow_symlinks=False):
                        total += private_size(e.path)
                except OSError:
                    pass
    return total


def free_bytes(path: str) -> int:
    st = os.statvfs(path)
    return st.f_bavail * st.f_frsize


def gb(n: float) -> str:
    return f"{n / 2**30:.1f} GB"


def inside(path: str, root: str) -> bool:
    """True when path is strictly below root (after resolving symlinks)."""
    p = os.path.realpath(path)
    r = os.path.realpath(root)
    return p != r and p.startswith(r.rstrip("/") + "/")


def guarded_rmtree(path: str, root: str) -> None:
    """Delete a tree, but only one strictly inside root. Never follows symlinks out."""
    if os.path.islink(path):
        raise RuntimeError(f"refusing to delete symlink {path}")
    if not inside(path, root):
        raise RuntimeError(f"refusing to delete {path}: not inside {root}")
    if os.path.ismount(path):
        raise RuntimeError(f"refusing to delete {path}: it is a mount point")

    def onerror(fn, p, exc):
        # Read-only dirs (some node_modules ship 0555) block unlinking their children.
        if isinstance(exc[1], PermissionError):
            try:
                os.chmod(os.path.dirname(p), 0o755)
                fn(p)
                return
            except OSError:
                pass
        if isinstance(exc[1], FileNotFoundError):
            return
        raise exc[1]

    shutil.rmtree(path, onerror=onerror)


def rename_noreplace(src: str, dst: str) -> bool:
    """Atomic rename that fails instead of replacing. False if src vanished or dst exists."""
    RENAME_EXCL = 0x00000004
    r = _libc.renamex_np(os.fsencode(src), os.fsencode(dst), RENAME_EXCL)
    if r == 0:
        return True
    e = ctypes.get_errno()
    if e in (errno.ENOENT, errno.EEXIST):
        return False
    raise OSError(e, f"rename {src} -> {dst}: {os.strerror(e)}")
