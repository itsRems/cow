"""Config, in three layers (later wins):

1. DEFAULTS below.
2. The repo's pack: a JSON file in the repo (default `.cow/config.json`), read from
   `<remote>/<base>` so a merged change reaches every machine; else from the checkout.
   It holds what any checkout of that repo needs: warm steps, setup steps, the base.
3. The machine's file, ~/.cow/<name>.json: where the repo and worktrees live, plus
   overrides. `warm_add` / `setup_add` append steps without restating the pack's.
"""
from __future__ import annotations

import glob
import json
import os
import re
import subprocess
from dataclasses import dataclass, field
from typing import Dict, List, Optional

HOME = os.path.expanduser("~")
COW_HOME = os.environ.get("COW_HOME", os.path.join(HOME, ".cow"))
LOG_FILE = os.environ.get("COW_LOG", os.path.join(HOME, "Library/Logs/cow.log"))

# LaunchAgents start with a bare PATH; steps need mise, node, pnpm, gh, direnv, git.
BASE_PATH = ":".join([
    os.path.join(HOME, ".local/share/mise/shims"),
    "/opt/homebrew/bin",
    os.path.join(HOME, ".cargo/bin"),
    os.path.join(HOME, ".local/bin"),
    "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin",
])

DEFAULTS: Dict = {
    "remote": "origin",
    "base": "main",
    "pack": ".cow/config.json",
    "spares": 2,
    "floor_gb": 30,
    "watchdog_gb": 20,
    "cargo_cap_gb": 60,
    "prune_grace_min": 60,
    "refresh_every_h": 4,
    # A tick that runs longer than this stops where it is (a half-built golden is removed)
    # and leaves the rest to the next one: on 12-18 one ran 3 h and held off refreshes.
    "tick_max_min": 45,
    # Seconds of size measuring per tick, least recently measured worktrees first. 0 = none.
    # Off by default: measuring reads every file's metadata, and only `cow list --size`
    # shows the result.
    "sizes_budget_s": 0,
    # The golden is carried forward (checkout, then only the warm steps whose inputs
    # changed). It is rebuilt from nothing this often, so nothing stale piles up in it.
    "refresh_full_every_h": 168,
    # Removed worktrees kept to be turned into the next spares, beyond the spares themselves.
    "recycle_keep": 2,
    # No tick this soon after a boot, while everything else is starting too.
    "boot_quiet_min": 15,
    # A golden costs little when installs clone a store, but its steps write some files;
    # spares cost only metadata. Neither is made on a nearly full disk.
    "refresh_min_gb": 6,
    "spare_min_gb": 8,
    # Build the golden. A new worktree reruns a step only when one of its watch paths
    # differs between the golden's commit and the worktree's HEAD.
    "warm": [],
    # Run in every new worktree after checkout (cheap things keyed by path).
    "setup": [],
}

MACHINE_ONLY = ("repo", "root", "subdir", "github", "pack")


@dataclass
class Repo:
    name: str
    repo: str
    root: str
    subdir: str
    remote: str
    base: str
    github: str
    pack: str
    spares: int
    floor_gb: float
    watchdog_gb: float
    cargo_cap_gb: float
    prune_grace_min: float
    refresh_every_h: float
    tick_max_min: float
    sizes_budget_s: float
    refresh_full_every_h: float
    recycle_keep: int
    boot_quiet_min: float
    refresh_min_gb: float
    spare_min_gb: float
    warm: List[Dict] = field(default_factory=list)
    setup: List[Dict] = field(default_factory=list)

    # Everything cow creates or deletes lives under root: worktrees at <root>/<name>,
    # its own machinery under <root>/.cow.
    @property
    def cow_dir(self) -> str:
        return os.path.join(self.root, ".cow")

    @property
    def golden_dir(self) -> str:
        return os.path.join(self.cow_dir, "golden")

    @property
    def spares_dir(self) -> str:
        return os.path.join(self.cow_dir, "spares")

    @property
    def trash_dir(self) -> str:
        return os.path.join(self.cow_dir, "trash")

    @property
    def recycle_dir(self) -> str:
        return os.path.join(self.cow_dir, "recycle")

    @property
    def cargo_build_dir(self) -> str:
        return os.path.join(self.cow_dir, "cargo")

    @property
    def state(self) -> str:
        return os.path.join(COW_HOME, self.name)

    @property
    def common_git_dir(self) -> str:
        return os.path.join(self.repo, ".git")

    def wt_dir(self, name: str) -> str:
        return os.path.join(self.root, name)

    def wt_path(self, name: str) -> str:
        return os.path.join(self.root, name, self.subdir)

    def ensure_dirs(self) -> None:
        for d in (self.cow_dir, self.golden_dir, self.spares_dir, self.recycle_dir, self.trash_dir,
                  self.cargo_build_dir, self.state):
            os.makedirs(d, exist_ok=True)
        # Keep Spotlight out of the golden, spares and caches.
        marker = os.path.join(self.cow_dir, ".metadata_never_index")
        if not os.path.exists(marker):
            open(marker, "w").close()


def config_path(name: str) -> str:
    return os.path.join(COW_HOME, f"{name}.json")


def names() -> List[str]:
    return sorted(os.path.basename(p)[:-5] for p in glob.glob(os.path.join(COW_HOME, "*.json")))


def _git(repo: str, *args: str) -> Optional[str]:
    p = subprocess.run(["git", "-C", repo, *args], capture_output=True, text=True)
    return p.stdout if p.returncode == 0 else None


def _github_of(repo: str, remote: str) -> str:
    url = (_git(repo, "remote", "get-url", remote) or "").strip()
    m = re.search(r"github\.com[:/]([^/]+)/([^/]+?)(?:\.git)?$", url)
    return f"{m.group(1)}/{m.group(2)}" if m else ""


def read_pack(repo: str, remote: str, base: str, pack: str) -> Dict:
    text = _git(repo, "show", f"refs/remotes/{remote}/{base}:{pack}")
    if text is None:
        try:
            with open(os.path.join(repo, pack)) as f:
                text = f.read()
        except OSError:
            return {}
    data = json.loads(text)
    return {k: v for k, v in data.items() if not k.startswith("_") and k not in MACHINE_ONLY}


def load(name: str) -> Repo:
    p = config_path(name)
    if not os.path.exists(p):
        raise SystemExit(f"cow: no {p}; run `cow init <path to the repo's main checkout>`")
    with open(p) as f:
        mine = {k: v for k, v in json.load(f).items() if not k.startswith("_")}
    if "repo" not in mine:
        raise SystemExit(f"cow: {p} names no repo")
    repo = os.path.realpath(os.path.expanduser(mine["repo"]))
    first = {**DEFAULTS, **mine}
    merged = dict(DEFAULTS)
    merged.update(read_pack(repo, first["remote"], first["base"], first["pack"]))
    merged.update({k: v for k, v in mine.items() if not k.endswith("_add")})
    merged["warm"] = list(merged["warm"]) + list(mine.get("warm_add", []))
    merged["setup"] = list(merged["setup"]) + list(mine.get("setup_add", []))
    merged["repo"] = repo
    merged["root"] = os.path.realpath(os.path.expanduser(mine.get("root") or f"{repo}.cow"))
    merged.setdefault("subdir", os.path.basename(repo))
    merged["github"] = mine.get("github") or _github_of(repo, merged["remote"])
    return Repo(name=name, **{k: merged[k] for k in Repo.__dataclass_fields__ if k != "name"})


def init(path: str, name: Optional[str] = None, root: Optional[str] = None,
         pack: Optional[str] = None) -> str:
    repo = os.path.realpath(os.path.expanduser(path))
    if _git(repo, "rev-parse", "--git-dir") is None:
        raise SystemExit(f"cow: {repo} is not a git checkout")
    name = name or os.path.basename(repo)
    p = config_path(name)
    if os.path.exists(p):
        raise SystemExit(f"cow: {p} exists")
    os.makedirs(COW_HOME, exist_ok=True)
    data = {"repo": repo}
    if root:
        data["root"] = os.path.realpath(os.path.expanduser(root))
    if pack:
        data["pack"] = pack
    with open(p, "w") as f:
        json.dump(data, f, indent=2)
        f.write("\n")
    return p


def resolve_name(explicit: Optional[str]) -> str:
    """--repo, else COW_REPO, else the config whose repo or root holds the cwd, else the
    only config there is."""
    if explicit:
        return explicit
    if os.environ.get("COW_REPO"):
        return os.environ["COW_REPO"]
    all_names = names()
    cwd = os.path.realpath(os.getcwd())
    for n in all_names:
        try:
            with open(config_path(n)) as f:
                mine = json.load(f)
        except (OSError, ValueError):
            continue
        repo = os.path.realpath(os.path.expanduser(mine.get("repo", "")))
        root = os.path.realpath(os.path.expanduser(mine.get("root") or f"{repo}.cow"))
        for d in (repo, root):
            if d and (cwd == d or cwd.startswith(d + "/")):
                return n
    if len(all_names) == 1:
        return all_names[0]
    raise SystemExit("cow: which repo? pass --repo NAME (configured: "
                     + (", ".join(all_names) or "none; run `cow init <path>`") + ")")
