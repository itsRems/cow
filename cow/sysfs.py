"""APFS primitives: clonefile(2), per-file private size, free space, guarded delete."""
from __future__ import annotations

import ctypes
import errno
import os
import shutil
import struct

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
