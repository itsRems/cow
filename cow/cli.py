"""cow: copy-on-write git worktrees from a warmed golden directory."""
from __future__ import annotations

import argparse
import json
import os
import sys
import time

from . import agent, config, golden, migrate, sysfs, wt
from .util import cow_argv, log, say, set_background

HELP = """\
cow: git worktrees that come up in a few seconds with dependencies and generated files
already in place: copy-on-write clones (APFS clonefile) of a warmed golden directory.

  cow init <path> [--root DIR] [--pack FILE]            set up a repo (~/.cow/<name>.json)
  cow new <branch> [--name N] [--base B] [--no-fetch]   new worktree; prints its path
  cow new pr:<n>                                         a PR's branch, named pr-<n>
  cow rm <name>...       remove; refused while anything would be lost
  cow list [--size]      worktrees: branch, PR, changes, pushed, unique size
  cow path <name>        print a worktree's path
  cow status             golden, spares, free disk, cargo cache, agents
  cow refresh [--force]  rebuild the golden from the latest base
  cow prune [--dry-run]  remove worktrees whose PR merged or closed (the tick does this)
  cow migrate [--dry-run] [--mount] [--ended] [--only N...] [--limit K]   adopt clove's clones
  cow migrate --measure  cache each clove image's unique bytes (orders the migration)
  cow agents install|uninstall|status   the LaunchAgents (tick every 15 min, watchdog every 60 s)

Worktrees live at <root>/<name>/<subdir> (default <repo>.cow/<name>/<repo name>).
"""


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(prog="cow", description=HELP,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--repo", help="config name in ~/.cow (default: from the cwd, or the only one)")
    sub = ap.add_subparsers(dest="cmd")

    p = sub.add_parser("init")
    p.add_argument("path", help="the repo's main checkout")
    p.add_argument("--name")
    p.add_argument("--root", help="where worktrees go (default: <path>.cow)")
    p.add_argument("--pack", help="the repo's pack file, if not .cow/config.json")

    p = sub.add_parser("new", aliases=["add"])
    p.add_argument("branch")
    p.add_argument("--name")
    p.add_argument("--base")
    p.add_argument("--detach", metavar="REV")
    p.add_argument("--no-fetch", action="store_true")

    p = sub.add_parser("rm", aliases=["remove"])
    p.add_argument("names", nargs="+")

    p = sub.add_parser("list", aliases=["ls"])
    p.add_argument("--size", action="store_true", help="measure unique bytes now (slow)")
    p.add_argument("--json", action="store_true")

    p = sub.add_parser("path")
    p.add_argument("name")

    sub.add_parser("status")

    p = sub.add_parser("refresh")
    p.add_argument("--force", action="store_true")

    p = sub.add_parser("prune")
    p.add_argument("--dry-run", action="store_true")

    p = sub.add_parser("migrate")
    p.add_argument("--dry-run", action="store_true")
    p.add_argument("--mount", action="store_true", help="dry run: mount clones to look inside")
    p.add_argument("--only", nargs="+")
    p.add_argument("--limit", type=int)
    p.add_argument("--ended", action="store_true", help="only clones whose PR merged or closed")
    p.add_argument("--measure", action="store_true",
                   help="measure each image's unique bytes (~5 s each) and stop")
    p.add_argument("--resume", metavar="NAME",
                   help="finish an adopt whose clove rm completed after cow stopped")

    p = sub.add_parser("agents")
    p.add_argument("action", choices=["install", "uninstall", "status"])

    sub.add_parser("_rewrite-cargo-configs")
    sub.add_parser("tick")
    sub.add_parser("watchdog")
    sub.add_parser("_fill-spares")
    sub.add_parser("_drain")

    a = ap.parse_args(argv)
    if not a.cmd:
        print(HELP)
        return 0
    if a.cmd == "init":
        p = config.init(a.path, name=a.name, root=a.root, pack=a.pack)
        say(f"wrote {p}; next: cow refresh, then cow agents install")
        return 0
    repo = config.load(config.resolve_name(a.repo))

    if a.cmd in ("new", "add"):
        path = wt.new(repo, a.branch, name=a.name, base=a.base, detach_rev=a.detach,
                      fetch=not a.no_fetch)
        print(path)
        return 0

    if a.cmd in ("rm", "remove"):
        rc = 0
        for n in a.names:
            bl = wt.remove(repo, n)
            if bl:
                rc = 1
                say(f"kept {n}:")
                for b in bl:
                    print(f"  - {b}", file=sys.stderr)
            else:
                say(f"removed {n}")
        return rc

    if a.cmd in ("list", "ls"):
        rows = wt.rows(repo, measure=a.size)
        if a.json:
            print(json.dumps(rows, indent=2))
            return 0
        if not rows:
            say("no cow worktrees")
        total = 0
        for r in rows:
            ub = r.get("unique_bytes")
            total += ub or 0
            size = f"{ub / 2**30:5.1f} GB" if ub is not None else "    ? GB"
            if "error" in r:
                state = f"ERROR {r['error'][:60]}"
            else:
                state = (f"{r['changes']} changed" if r["changes"] else "clean") + \
                        ("" if r["pushed"] else ", UNPUSHED")
            print(f"{size}  {r['name']:<40} {(r.get('branch') or r.get('head') or ''):<44} "
                  f"{r.get('pr', ''):<14} {state}")
        free = sysfs.free_bytes(repo.root)
        print(f"{len(rows)} worktree(s), {sysfs.gb(total)} unique"
              f"{'' if a.size else ' (as last measured; --size to measure now)'}; "
              f"{sysfs.gb(free)} free")
        return 0

    if a.cmd == "path":
        d = repo.wt_dir(a.name)
        if os.path.ismount(d) or (os.path.isdir(d) and not wt.is_cow(repo, a.name)):
            os.execvp("clove", ["clove", "-C", repo.repo, "path", a.name])
        if not wt.is_cow(repo, a.name):
            say(f"no worktree named {a.name}")
            return 1
        print(repo.wt_path(a.name))
        return 0

    if a.cmd == "status":
        g = golden.current(repo)
        if g:
            age = (time.time() - g["created_at"]) / 3600
            print(f"golden    gen {g['gen']} at {g['commit'][:9]}, {age:.1f} h old, "
                  f"built in {g.get('total_s')} s")
        else:
            print("golden    none yet (cow refresh)")
        print(f"spares    {golden.spares_ready(repo, g['gen'] if g else None)} ready "
              f"(target {repo.spares})")
        print(f"free      {sysfs.gb(sysfs.free_bytes(repo.root))} "
              f"(new refuses below {repo.floor_gb:g} GB, watchdog acts below {repo.watchdog_gb:g} GB)")
        print(f"cargo     {sysfs.gb(agent._du_bytes(repo.cargo_build_dir))} in "
              f"{repo.cargo_build_dir} (reset above {repo.cargo_cap_gb:g} GB)")
        trash = os.listdir(repo.trash_dir) if os.path.isdir(repo.trash_dir) else []
        print(f"trash     {len(trash)} entr{'y' if len(trash) == 1 else 'ies'} pending deletion")
        print(f"worktrees {len(wt.cow_names(repo))}")
        for label, st in agent.agents_status().items():
            print(f"agent     {label}: {st}")
        return 0

    if a.cmd == "refresh":
        golden.refresh(repo, force=a.force)
        golden.fill_spares(repo)
        return 0

    if a.cmd == "prune":
        for n, what in agent.prune(repo, dry_run=a.dry_run):
            print(f"{n}: {what}")
        return 0

    if a.cmd == "migrate":
        if a.measure:
            migrate.measure(repo)
            return 0
        if a.resume:
            exp = migrate.latest_export(repo, a.resume)
            if not exp:
                say(f"no saved export for {a.resume}")
                return 1
            print(migrate.finish_adopt(repo, a.resume, exp))
            return 0
        results = migrate.run_migration(repo, dry_run=a.dry_run, mount=a.mount, only=a.only,
                                        limit=a.limit, ended=a.ended)
        acts = {}
        for r in results:
            k = r["action"].split(":")[0]
            acts[k] = acts.get(k, 0) + 1
        print(", ".join(f"{v} {k}" for k, v in sorted(acts.items())))
        return 1 if any("error" in r for r in results) else 0

    if a.cmd == "agents":
        if a.action == "install":
            agent.agents_install(repo, cow_argv())
        elif a.action == "uninstall":
            agent.agents_uninstall()
        else:
            for label, st in agent.agents_status().items():
                print(f"{label}: {st}")
        return 0

    if a.cmd in ("tick", "_fill-spares", "_drain"):
        set_background()  # nobody is waiting for these
    if a.cmd == "tick":
        agent.tick(repo)
        return 0
    if a.cmd == "watchdog":
        agent.watchdog(repo)
        return 0
    if a.cmd == "_fill-spares":
        golden.fill_spares(repo)
        golden.drain_trash(repo)
        return 0
    if a.cmd == "_rewrite-cargo-configs":
        say(f"rewrote {wt.rewrite_cargo_configs(repo)} worktree cargo config(s)")
        return 0
    if a.cmd == "_drain":
        golden.drain_trash(repo)
        return 0
    return 2


def entry() -> None:
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit(130)
    except Exception as e:  # one line for humans, the details in the log
        log("error", argv=sys.argv[1:], error=repr(e))
        say(f"error: {e}")
        sys.exit(1)
