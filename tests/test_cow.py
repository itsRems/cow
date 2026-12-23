"""End to end against a scratch repo with a local bare origin. Run:
    COW_TEST_DIR=<dir on the APFS data volume> /usr/bin/python3 -m unittest discover -s tests -v
"""
import json
import os
import shutil
import subprocess
import tempfile
import time
import unittest

BASE = os.environ.get("COW_TEST_DIR") or tempfile.mkdtemp(prefix="cow-test-")
os.makedirs(BASE, exist_ok=True)
TMP = tempfile.mkdtemp(dir=BASE)
os.environ["COW_HOME"] = os.path.join(TMP, "cowhome")
os.environ["COW_LOG"] = os.path.join(TMP, "cow.log")
os.environ["COW_NO_BACKGROUND"] = "1"  # tests drive spares and the trash themselves

from cow import agent, config, gitx, golden, migrate, prs, sysfs, wt  # noqa: E402
from cow.util import process_cwds  # noqa: E402


def sh(cmd, cwd=None):
    return subprocess.run(cmd, cwd=cwd, shell=True, check=True, capture_output=True,
                          text=True).stdout.strip()


def git(cwd, *args):
    return subprocess.run(["git", "-C", cwd, *args], check=True, capture_output=True,
                          text=True).stdout.strip()


def setUpModule():
    global REPO
    origin = os.path.join(TMP, "origin.git")
    src = os.path.join(TMP, "src")
    main = os.path.join(TMP, "main")
    sh(f"git init -q --bare -b main {origin}")
    sh(f"git init -q -b main {src}")
    for d in (src,):
        git(d, "config", "commit.gpgsign", "false")
        git(d, "config", "user.email", "t@example.invalid")
        git(d, "config", "user.name", "t")
    with open(os.path.join(src, ".gitignore"), "w") as f:
        f.write("node_modules/\ngenerated/\n.env*\n*.gen\n")
    for i in range(200):
        os.makedirs(os.path.join(src, "pkg", str(i % 10)), exist_ok=True)
        with open(os.path.join(src, "pkg", str(i % 10), f"f{i}.txt"), "w") as f:
            f.write(f"file {i}\n")
    with open(os.path.join(src, "lock.txt"), "w") as f:
        f.write("v1\n")
    os.makedirs(os.path.join(src, "tools"))
    with open(os.path.join(src, "tools", "build.sh"), "w") as f:
        f.write("mkdir -p node_modules && echo built > node_modules/.tool\n")
    git(src, "add", "-A")
    git(src, "commit", "-qm", "init")
    git(src, "remote", "add", "origin", origin)
    git(src, "push", "-q", "origin", "main")
    git(src, "checkout", "-qb", "remote-b")
    with open(os.path.join(src, "pkg", "rb.txt"), "w") as f:
        f.write("remote branch\n")
    git(src, "add", "-A")
    git(src, "commit", "-qm", "rb")
    git(src, "push", "-q", "origin", "remote-b")
    sh(f"git clone -q {origin} {main}")
    git(main, "config", "commit.gpgsign", "false")
    git(main, "config", "user.email", "t@example.invalid")
    git(main, "config", "user.name", "t")
    cfg = {
        "repo": main, "root": os.path.join(TMP, "main.clove"), "subdir": "main",
        "github": "example/none", "spares": 1,
        "floor_gb": 1, "watchdog_gb": 1, "refresh_min_gb": 0.5, "spare_min_gb": 0.5,
        "boot_quiet_min": 0,
        "warm": [
            {"name": "deps", "run": "mkdir -p node_modules/a && cat lock.txt > node_modules/a/v && "
                                    "for i in $(seq 1 300); do echo $i > node_modules/a/$i; done",
             "watch": ["lock.txt"]},
            {"name": "gen", "run": "mkdir -p generated && echo gen > generated/out && "
                                   "echo x > pkg/9/out.gen", "watch": ["pkg/0"]},
            {"name": "tool", "run": "sh tools/build.sh", "watch": ["tools/build.sh"]},
        ],
        "setup": [],
    }
    os.makedirs(os.environ["COW_HOME"])
    with open(os.path.join(os.environ["COW_HOME"], "t.json"), "w") as f:
        json.dump(cfg, f)
    REPO = config.load("t")
    golden.refresh(REPO)
    golden.fill_spares(REPO)


def tearDownModule():
    if not os.environ.get("COW_KEEP"):
        subprocess.run(["chmod", "-R", "u+w", TMP], capture_output=True)  # some are read-only
        shutil.rmtree(TMP, ignore_errors=True)


def read(path):
    with open(path) as f:
        return f.read()


def commit(path, rel, text, msg="c"):
    with open(os.path.join(path, rel), "w") as f:
        f.write(text)
    git(path, "add", "-A")
    git(path, "commit", "-qm", msg)


class CowTest(unittest.TestCase):
    def test_01_golden_and_spare(self):
        g = golden.current(REPO)
        self.assertEqual(g["gen"], 1)
        self.assertTrue(os.path.isfile(os.path.join(g["path"], "node_modules/a/v")))
        self.assertEqual(golden.spares_ready(REPO, 1), 1)
        # Spares are not git worktrees: no git command inside can reach the golden.
        sp = golden._spare_entries(REPO)[0][1]
        self.assertFalse(os.path.exists(os.path.join(sp, "main", ".git")))

    def test_02_new_from_base_is_clean_and_warm(self):
        t = time.time()
        p = wt.new(REPO, "feat/x", fetch=True)
        took = time.time() - t
        self.assertEqual(p, os.path.join(REPO.root, "feat-x", "main"))
        self.assertEqual(gitx.current_branch(p), "feat/x")
        self.assertEqual(gitx.status_lines(p), [])
        self.assertTrue(os.path.isfile(os.path.join(p, "node_modules/a/v")))
        self.assertTrue(os.path.isfile(os.path.join(p, "generated/out")))
        cfg = read(os.path.join(REPO.root, "feat-x", ".cargo", "config.toml"))
        self.assertIn(os.path.join(REPO.cargo_build_dir, "feat-x") + "/{workspace-path-hash}", cfg)
        m = wt.marker(REPO, "feat-x")
        self.assertIn("claim spare", m["timings_ms"])
        self.assertEqual(m["reran"], [])
        self.assertLess(took, 3.0, m["timings_ms"])
        # The index came refreshed: nothing is stat-dirty.
        r = subprocess.run(["git", "-C", p, "diff-files", "--quiet"])
        self.assertEqual(r.returncode, 0)

    def test_03_new_tracks_remote_branch_and_inline_clone(self):
        golden.discard_spares(REPO, keep_gen=None)  # force the no-spare path
        p = wt.new(REPO, "remote-b")
        self.assertEqual(gitx.current_branch(p), "remote-b")
        self.assertTrue(os.path.isfile(os.path.join(p, "pkg/rb.txt")))
        self.assertEqual(git(p, "rev-parse", "--abbrev-ref", "@{u}"), "origin/remote-b")
        self.assertIn("clone golden", wt.marker(REPO, "remote-b")["timings_ms"])

    def test_04_rerun_when_watched_inputs_change(self):
        main = REPO.repo
        commit(main, "lock.txt", "v2\n")
        git(main, "push", "-q", "origin", "main")
        p = wt.new(REPO, "after-lock")
        self.assertEqual(read(os.path.join(p, "node_modules/a/v")), "v2\n")
        self.assertEqual(wt.marker(REPO, "after-lock")["reran"], ["deps"])

    def test_05_rm_refuses_anything_that_would_be_lost(self):
        p = wt.new(REPO, "keepme")
        with open(os.path.join(p, "new.txt"), "w") as f:
            f.write("x")
        bl = wt.remove(REPO, "keepme")
        self.assertTrue(any("uncommitted" in b for b in bl), bl)
        git(p, "add", "-A")
        git(p, "commit", "-qm", "local only")
        bl = wt.remove(REPO, "keepme")
        self.assertTrue(any("unpushed" in b for b in bl), bl)
        self.assertTrue(os.path.isdir(p))
        git(p, "push", "-q", "origin", "keepme")
        cargo = os.path.join(REPO.cargo_build_dir, "keepme", "ab")
        os.makedirs(cargo)
        self.assertEqual(wt.remove(REPO, "keepme"), [])
        self.assertFalse(os.path.exists(os.path.dirname(cargo)))  # its build output goes too
        self.assertFalse(os.path.exists(os.path.join(REPO.root, "keepme")))
        golden.drain_trash(REPO)
        self.assertEqual(os.listdir(REPO.trash_dir), [])
        self.assertNotIn("keepme", git(REPO.repo, "worktree", "list"))
        # The branch stays.
        self.assertTrue(gitx.ref_exists(REPO.repo, "refs/heads/keepme"))

    def test_06_rm_refuses_in_use_and_foreign(self):
        p = wt.new(REPO, "busy")
        proc = subprocess.Popen(["sleep", "30"], cwd=p)
        try:
            time.sleep(0.5)
            bl = wt.remove(REPO, "busy")
            self.assertTrue(any("in use" in b for b in bl), bl)
        finally:
            proc.kill()
            proc.wait()
        os.makedirs(os.path.join(REPO.root, "foreign"))
        self.assertTrue(wt.remove(REPO, "foreign"))
        self.assertTrue(os.path.isdir(os.path.join(REPO.root, "foreign")))
        with self.assertRaises(RuntimeError):
            sysfs.guarded_rmtree(TMP, REPO.root)
        with self.assertRaises(RuntimeError):
            sysfs.guarded_rmtree(REPO.root, REPO.root)

    def test_07_prune_merged_and_closed(self):
        a = wt.new(REPO, "merged-clean")
        commit(a, "m.txt", "m")
        git(a, "push", "-q", "origin", "merged-clean")
        sha = gitx.head_sha(a)
        git(REPO.repo, "push", "-q", "origin", "--delete", "merged-clean")  # GitHub deletes it
        git(REPO.repo, "fetch", "-q", "--prune", "origin")
        b = wt.new(REPO, "closed-dirty")
        with open(os.path.join(b, "wip.txt"), "w") as f:
            f.write("wip")
        c = wt.new(REPO, "open-pr")
        long_ago = "2020-01-01T00:00:00Z"
        fake = {
            "merged-clean": {"number": 1, "state": "MERGED", "headRefOid": sha, "mergedAt": long_ago},
            "closed-dirty": {"number": 2, "state": "CLOSED", "headRefOid": "0" * 40, "closedAt": long_ago},
            "open-pr": {"number": 3, "state": "OPEN", "headRefOid": "0" * 40},
        }
        orig = prs.lookup
        prs.lookup = lambda repo, branches: {k: v for k, v in fake.items() if k in branches}
        try:
            out = dict(agent.prune(REPO))
        finally:
            prs.lookup = orig
        self.assertTrue(out["merged-clean"].startswith("removed"), out)
        self.assertTrue(out["closed-dirty"].startswith("keep"), out)
        self.assertNotIn("open-pr", out)
        self.assertTrue(os.path.isdir(b) and os.path.isdir(c))
        self.assertFalse(gitx.ref_exists(REPO.repo, "refs/heads/merged-clean"))

    def test_08_export_and_reapply_round_trip(self):
        p = wt.new(REPO, "exp-src")
        commit(p, "base.txt", "one\n")
        git(p, "push", "-q", "origin", "exp-src")
        with open(os.path.join(p, "base.txt"), "a") as f:
            f.write("staged\n")
        git(p, "add", "base.txt")
        with open(os.path.join(p, "base.txt"), "a") as f:
            f.write("unstaged\n")
        os.remove(os.path.join(p, "lock.txt"))
        with open(os.path.join(p, "new.bin"), "wb") as f:
            f.write(bytes(range(256)))
        with open(os.path.join(p, ".env.local"), "w") as f:
            f.write("SECRET_REF=op://x\n")
        r = {"name": "exp-src", "path": p, "branch_now": "exp-src", "head": gitx.head_sha(p),
             "status": gitx.status_lines(p)}
        exp = migrate._export(REPO, r)
        q = wt.new(REPO, "exp-dst", detach_rev=r["head"])
        for patch, extra in (("staged.patch", ["--index"]), ("unstaged.patch", [])):
            pf = os.path.join(exp, patch)
            if os.path.getsize(pf) > 1:
                subprocess.run(["git", "-C", q, "apply", "--binary", *extra, pf], check=True)
        for t in ("untracked.tar", "precious.tar"):
            if os.path.exists(os.path.join(exp, t)):
                subprocess.run(["tar", "-xpf", os.path.join(exp, t)], cwd=q, check=True)
        self.assertEqual(sorted(gitx.status_lines(q)), sorted(r["status"]))
        self.assertEqual(read(os.path.join(q, "base.txt")), "one\nstaged\nunstaged\n")
        self.assertEqual(read(os.path.join(q, ".env.local")), "SECRET_REF=op://x\n")
        self.assertEqual(git(q, "diff", "--cached", "--name-only"), "base.txt")

    def test_11_sizes_and_floor(self):
        p = wt.new(REPO, "sized")
        before = wt.measure_sizes(REPO, ["sized"])["sized"]["bytes"]
        with open(os.path.join(p, "big.bin"), "wb") as f:
            f.write(os.urandom(4 * 2**20))
        after = wt.measure_sizes(REPO, ["sized"])["sized"]["bytes"]
        self.assertGreaterEqual(after - before, 4 * 2**20)
        self.assertLess(before, 2**20)  # cloned files are shared: near zero unique
        old = REPO.floor_gb
        REPO.floor_gb = 10**6
        try:
            with self.assertRaises(SystemExit) as cm:
                wt.new(REPO, "too-full")
            self.assertIn("floor", str(cm.exception))
        finally:
            REPO.floor_gb = old

    def test_10_refresh_moves_to_a_new_generation(self):
        main = REPO.repo
        commit(main, "pkg/0/new.txt", "changed gen input\n")
        git(main, "push", "-q", "origin", "main")
        g = golden.refresh(REPO)
        self.assertEqual(g["gen"], 2)
        self.assertFalse(os.path.exists(os.path.join(REPO.golden_dir, "1")))
        golden.drain_trash(REPO)
        names = git(main, "worktree", "list", "--porcelain")
        self.assertNotIn(os.path.join(REPO.golden_dir, "1"), names)
        golden.fill_spares(REPO)
        p = wt.new(REPO, "on-gen-2")
        self.assertEqual(wt.marker(REPO, "on-gen-2")["golden_gen"], 2)
        self.assertEqual(wt.marker(REPO, "on-gen-2")["reran"], [])
        self.assertTrue(os.path.isfile(os.path.join(p, "pkg/0/new.txt")))

    def test_12_spares_undo_skip_worktree_edits_in_the_golden(self):
        # Like a script run over every worktree of the repo: edit + hide a golden file.
        src = REPO.repo
        git(src, "checkout", "-qb", "perm-change", "origin/main")
        commit(src, "lock.txt", "branch-version\n")
        git(src, "push", "-q", "origin", "perm-change")
        git(src, "checkout", "-q", "main")
        g = golden.current(REPO)
        with open(os.path.join(g["path"], "lock.txt"), "w") as f:
            f.write("locally edited\n")
        git(g["path"], "update-index", "--skip-worktree", "lock.txt")
        golden.fill_spares(REPO)
        p = wt.new(REPO, "perm-change")
        self.assertEqual(read(os.path.join(p, "lock.txt")), "branch-version\n")
        self.assertEqual(gitx.status_lines(p), [])
        self.assertNotIn("S ", git(p, "ls-files", "-v", "lock.txt"))
        self.assertEqual(read(os.path.join(g["path"], "lock.txt")), "locally edited\n")

    def test_13_pack_from_base_and_machine_additions(self):
        main = REPO.repo
        os.makedirs(os.path.join(main, ".cow"), exist_ok=True)
        with open(os.path.join(main, ".cow", "config.json"), "w") as f:
            json.dump({"setup": [{"name": "from-pack", "run": "touch from-pack"}],
                       "spares": 3, "repo": "/ignored/in/a/pack"}, f)
        git(main, "add", "-A")
        git(main, "commit", "-qm", "pack")
        git(main, "push", "-q", "origin", "main")
        mine = {"repo": main, "root": REPO.root, "subdir": "main", "github": "example/none",
                "warm": REPO.warm, "spares": 1,
                "setup_add": [{"name": "mine", "run": "touch from-machine"}]}
        with open(config.config_path("layered"), "w") as f:
            json.dump(mine, f)
        r = config.load("layered")
        self.assertEqual([x["name"] for x in r.setup], ["from-pack", "mine"])
        self.assertEqual(r.spares, 1)       # the machine file wins
        self.assertEqual(r.repo, os.path.realpath(main))  # a pack never moves the repo
        p = wt.new(r, "layered-x")
        self.assertTrue(os.path.exists(os.path.join(p, "from-pack")))
        self.assertTrue(os.path.exists(os.path.join(p, "from-machine")))

    def test_14_activity_sees_commits_and_changed_files_not_status(self):
        p = wt.new(REPO, "activity")
        old = time.time() - 3600
        adm = gitx.admin_dir(p)
        for n in ("index", "HEAD", os.path.join("logs", "HEAD")):
            if os.path.exists(os.path.join(adm, n)):
                os.utime(os.path.join(adm, n), (old, old))
        self.assertGreater(migrate._idle_minutes(p, []), 50)
        gitx.status_lines(p)  # looking is not touching
        os.utime(os.path.join(adm, "index"), None)  # nor is someone else's status
        self.assertGreater(migrate._idle_minutes(p, []), 50)
        with open(os.path.join(p, "fresh.txt"), "w") as f:
            f.write("just now")
        st = gitx.status_lines(p)
        self.assertLess(migrate._idle_minutes(p, st), 1)

    def test_15_old_branch_without_an_ignore_rule_gets_no_golden_files(self):
        # A branch from before "generated/" was ignored: the golden's generated/ must
        # not show up there as new files (git add -A would commit them).
        main = REPO.repo
        git(main, "fetch", "-q", "origin")
        git(main, "checkout", "-qb", "old-ignore", "origin/main")
        with open(os.path.join(main, ".gitignore"), "w") as f:
            f.write("node_modules/\n.env*\n")
        # And a directory the old branch doesn't have at all, which main tracks and
        # whose generated part main ignores (like a new app with its own target/).
        subprocess.run(["git", "-C", main, "rm", "-rq", "pkg/9"], check=True)
        git(main, "add", "-A")
        git(main, "commit", "-qm", "older ignore rules")
        git(main, "push", "-q", "origin", "old-ignore")
        git(main, "checkout", "-q", "main")
        golden.fill_spares(REPO)
        p = wt.new(REPO, "old-ignore")
        self.assertFalse(os.path.exists(os.path.join(p, "generated")))
        self.assertFalse(os.path.exists(os.path.join(p, "pkg", "9")))
        self.assertTrue(os.path.isdir(os.path.join(p, "node_modules")))  # still ignored there
        self.assertEqual(gitx.status_lines(p), [])

    def test_16_step_whose_inputs_are_not_on_the_branch_is_skipped(self):
        # A branch from before a warm step existed: the step's script is missing there,
        # so cow skips it instead of running it and reporting a failure.
        main = REPO.repo
        git(main, "fetch", "-q", "origin")
        git(main, "checkout", "-qb", "no-tool", "origin/main")
        subprocess.run(["git", "-C", main, "rm", "-rq", "tools"], check=True)
        git(main, "commit", "-qm", "before the tool step")
        git(main, "push", "-q", "origin", "no-tool")
        git(main, "checkout", "-q", "main")
        golden.fill_spares(REPO)
        p = wt.new(REPO, "no-tool")
        with open(os.path.join(os.path.dirname(p), wt.MARKER)) as f:
            marker = json.load(f)
        self.assertEqual(marker["skipped"], ["tool"])
        self.assertNotIn("tool", marker["reran"])
        self.assertEqual(gitx.status_lines(p), [])

    def test_17_sizes_with_a_budget_measure_the_stalest_first(self):
        a, b = wt.new(REPO, "size-a"), wt.new(REPO, "size-b")
        self.assertTrue(a and b)
        cache = wt.measure_sizes(REPO)  # every worktree the earlier tests left
        for n in cache:
            cache[n]["at"] = int(time.time())
        cache["size-a"]["at"], cache["size-b"]["at"] = 100, 50
        with open(os.path.join(REPO.state, "sizes.json"), "w") as f:
            json.dump(cache, f)
        # A spent budget still measures one worktree: the least recently measured.
        after = wt.measure_sizes(REPO, budget_s=0)
        self.assertGreater(after["size-b"]["at"], 50)
        self.assertEqual(after["size-a"]["at"], 100)

    def test_18_tick_stops_at_its_limit_and_frees_its_lock(self):
        old_prune, old_max = agent.prune, REPO.tick_max_min
        agent.prune = lambda repo: time.sleep(30)
        REPO.tick_max_min = 1 / 60  # one second
        t = time.time()
        try:
            agent.tick(REPO)
        finally:
            agent.prune, REPO.tick_max_min = old_prune, old_max
        self.assertLess(time.time() - t, 15)
        with open(os.environ["COW_LOG"]) as f:
            last = json.loads(f.read().strip().splitlines()[-1].split(" ", 2)[2])
        self.assertEqual((last["event"], last["phase"]), ("tick-timeout", "prune"))
        from cow.util import flock
        with flock(os.path.join(REPO.state, "tick.lock"), blocking=False) as got:
            self.assertTrue(got)

    def test_19_a_step_that_times_out_stops_what_it_started(self):
        from cow.util import sh_step
        pidfile = os.path.join(TMP, "bg.pid")
        with self.assertRaises(subprocess.TimeoutExpired):
            sh_step(f"sleep 300 & echo $! > {pidfile}; wait", TMP,
                    os.path.join(TMP, "step.log"), timeout=2)
        with open(pidfile) as f:
            pid = int(f.read())
        for _ in range(50):
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                break
            time.sleep(0.1)
        else:
            os.kill(pid, 9)
            self.fail("the step's background sleep outlived its timeout")

    def test_20_refresh_is_due_once_the_base_changes_a_warm_input(self):
        main = REPO.repo
        old_gap = agent.REFRESH_MIN_GAP_S
        agent.REFRESH_MIN_GAP_S = 0
        try:
            golden.refresh(REPO)
            self.assertFalse(agent.refresh_due(REPO))
            commit(main, "README.md", "not an input\n")
            git(main, "push", "-q", "origin", "main")
            golden.fetch_base(REPO)
            self.assertFalse(agent.refresh_due(REPO))
            commit(main, "lock.txt", "v3\n")
            git(main, "push", "-q", "origin", "main")
            golden.fetch_base(REPO)
            self.assertTrue(agent.refresh_due(REPO))
            agent.REFRESH_MIN_GAP_S = 3600
            self.assertFalse(agent.refresh_due(REPO))  # too young to replace yet
        finally:
            agent.REFRESH_MIN_GAP_S = old_gap

    def _tree(self, name):
        """A small tree with a big directory, links and a read-only directory."""
        top = os.path.join(TMP, name)
        for i in range(12):
            os.makedirs(os.path.join(top, "big", f"d{i}"))
            for j in range(40):
                with open(os.path.join(top, "big", f"d{i}", f"f{j}"), "w") as f:
                    f.write(f"{i}/{j}")
        os.makedirs(os.path.join(top, "ro", "sub"))
        with open(os.path.join(top, "ro", "sub", "x"), "w") as f:
            f.write("x")
        os.symlink("../big/d0/f0", os.path.join(top, "ro", "link"))
        os.chmod(os.path.join(top, "ro", "sub", "x"), 0o444)
        os.chmod(os.path.join(top, "ro", "sub"), 0o555)
        os.chmod(os.path.join(top, "ro"), 0o555)
        return top

    def test_21_no_single_clone_call_covers_a_big_directory(self):
        src, dst = self._tree("bounded"), os.path.join(TMP, "bounded-copy")
        m = sysfs.scan(src)
        calls, real = [], sysfs.clonefile

        def spy(a, b):
            real(a, b)
            calls.append(sum(1 + len(f) + len(d) for _, d, f in os.walk(b)) or 1)

        old, sysfs.CLONE_MAX_ENTRIES, sysfs.clonefile = sysfs.CLONE_MAX_ENTRIES, 64, spy
        try:
            sysfs.clone_tree(src, dst, m)
        finally:
            sysfs.CLONE_MAX_ENTRIES, sysfs.clonefile = old, real
        self.assertEqual(sysfs.scan(dst), m)
        self.assertGreater(len(calls), 10)
        self.assertLessEqual(max(calls), 64)

    def test_22_sync_restores_every_kind_of_change(self):
        src, dst = self._tree("sync"), os.path.join(TMP, "sync-copy")
        m = sysfs.scan(src)
        sysfs.clone_tree(src, dst, m)
        time.sleep(0.05)
        since = time.time()
        time.sleep(0.05)
        self.assertEqual(sysfs.sync_tree(src, dst, m, since), 0)
        # Same size, mtime put back: only the ctime tells.
        p = os.path.join(dst, "big/d1/f1")
        st = os.stat(p)
        with open(p, "w") as f:
            f.write("9/9")
        os.utime(p, ns=(st.st_atime_ns, st.st_mtime_ns))
        os.unlink(os.path.join(dst, "big/d2/f2"))
        shutil.rmtree(os.path.join(dst, "big/d3"))
        os.unlink(os.path.join(dst, "big/d4/f4"))
        os.makedirs(os.path.join(dst, "big/d4/f4/now-a-dir"))
        os.chmod(os.path.join(dst, "big/d5/f5"), 0o755)
        os.makedirs(os.path.join(dst, "extra/deep"))
        with open(os.path.join(dst, "extra/deep/.env"), "w") as f:
            f.write("SECRET")
        os.chmod(os.path.join(dst, "ro"), 0o755)
        os.unlink(os.path.join(dst, "ro/link"))
        os.symlink("elsewhere", os.path.join(dst, "ro/link"))
        self.assertEqual(sysfs.sync_tree(src, dst, m, since), 7)
        self.assertEqual(sysfs.scan(dst), m)
        self.assertEqual(read(p), "1/1")
        self.assertEqual(subprocess.run(["diff", "-r", src, dst]).returncode, 0)
        shutil.rmtree(os.path.join(dst, "big"))
        os.makedirs(os.path.join(dst, "big"))
        with self.assertRaises(sysfs.TooDifferent):
            sysfs.sync_tree(src, dst, m, since, max_changes=3)

    def test_23_a_removed_worktree_becomes_the_next_spare(self):
        golden.refresh(REPO)
        golden.fill_spares(REPO)
        for d in golden._recyclable(REPO):
            golden.trash(REPO, d, "test")
        golden.drain_trash(REPO)
        p = wt.new(REPO, "used")
        git(p, "push", "-q", "origin", "used")
        with open(os.path.join(p, "node_modules/a/7"), "w") as f:
            f.write("tampered\n")
        with open(os.path.join(p, ".env.local"), "w") as f:
            f.write("SECRET\n")
        ino = os.stat(os.path.join(p, "node_modules/a/8")).st_ino
        self.assertEqual(wt.remove(REPO, "used"), [])
        self.assertFalse(os.path.exists(os.path.join(REPO.root, "used")))
        self.assertNotIn("used", git(REPO.repo, "worktree", "list"))
        self.assertTrue(gitx.ref_exists(REPO.repo, "refs/heads/used"))
        self.assertEqual(os.listdir(REPO.trash_dir), [])
        self.assertEqual(golden.fill_spares(REPO), 1)
        q = wt.new(REPO, "reborn")
        self.assertEqual(os.stat(os.path.join(q, "node_modules/a/8")).st_ino, ino)  # same files
        self.assertEqual(read(os.path.join(q, "node_modules/a/7")), "7\n")
        self.assertFalse(os.path.exists(os.path.join(q, ".env.local")))
        self.assertEqual(gitx.status_lines(q), [])
        self.assertEqual(gitx.current_branch(q), "reborn")

    def test_24_refresh_carries_the_golden_forward(self):
        main = REPO.repo
        golden.refresh(REPO)
        golden.fill_spares(REPO)
        golden.drain_trash(REPO)
        before = golden.current(REPO)
        commit(main, "lock.txt", "v4\n")
        git(main, "push", "-q", "origin", "main")
        g = golden.refresh(REPO)
        self.assertEqual((g["how"], list(g["steps"])), ("carried forward", ["deps"]))
        self.assertEqual(g["full_at"], before.get("full_at", before["created_at"]))
        self.assertEqual(read(os.path.join(g["path"], "node_modules/a/v")), "v4\n")
        self.assertEqual(gitx.status_lines(g["path"]), [])
        self.assertTrue(gitx.is_locked(g["path"]))
        self.assertEqual(os.listdir(REPO.trash_dir), [])  # the old golden is kept for reuse
        self.assertEqual(golden._gens(REPO), [g["gen"]])
        golden.fill_spares(REPO)
        p = wt.new(REPO, "after-forward")
        self.assertEqual(wt.marker(REPO, "after-forward")["reran"], [])
        self.assertEqual(read(os.path.join(p, "node_modules/a/v")), "v4\n")
        # When that fails, the golden is built from nothing instead.
        commit(main, "lock.txt", "v5\n")
        git(main, "push", "-q", "origin", "main")
        real = golden._build

        def flaky(repo, target, cur):
            if cur:
                raise RuntimeError("no")
            return real(repo, target, cur)
        golden._build = flaky
        try:
            g = golden.refresh(REPO)
        finally:
            golden._build = real
        self.assertEqual((g["how"], sorted(g["steps"])), ("from nothing", ["deps", "gen", "tool"]))

    def test_25_concurrent_news_without_a_spare(self):
        golden.discard_spares(REPO, keep_gen=None)
        from concurrent.futures import ThreadPoolExecutor
        with ThreadPoolExecutor(3) as ex:
            paths = list(ex.map(lambda n: wt.new(REPO, n), ["par-a", "par-b", "par-c"]))
        for p in paths:
            self.assertEqual(gitx.status_lines(p), [])
            self.assertTrue(os.path.isfile(os.path.join(p, "node_modules/a/v")))

    def test_26_no_tick_right_after_a_boot(self):
        ran, old = [], agent._tick_steps
        agent._tick_steps = lambda repo, phase: ran.append(1)
        REPO.boot_quiet_min = 10**9
        try:
            agent.tick(REPO)
            self.assertEqual(ran, [])
            REPO.boot_quiet_min = 0
            agent.tick(REPO)
            self.assertEqual(ran, [1])
        finally:
            agent._tick_steps, REPO.boot_quiet_min = old, 0


if __name__ == "__main__":
    unittest.main()
