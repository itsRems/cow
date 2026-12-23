# cow

Git worktrees that are ready in a few seconds, with `node_modules` and generated files
already in place, without paying for them again in disk. macOS (APFS) only.

Each new worktree is a copy-on-write clone (`clonefile(2)`) of a **golden** checkout of
your base branch that was installed and built once. Files you never touch share blocks
with the golden; deleting a worktree gives back exactly what it changed.

It started as a replacement for [clove](https://github.com/pierre-borckmans/clove)'s
per-clone disk images, which only ever grow (deleting files inside one frees nothing),
die with "Device not configured" when the disk fills, and carried a full Rust `target/`
into every clone. cow keeps clove's path layout and can adopt its clones.

## Install

Needs macOS on APFS, `git`, Python 3 (the system `/usr/bin/python3` is enough), and `gh`
for PR-based pruning. No other dependencies.

```sh
git clone https://github.com/itsRems/cow ~/Dev/cow
ln -s ~/Dev/cow/bin/cow ~/.local/bin/cow
cow init ~/Dev/myrepo            # writes ~/.cow/myrepo.json; worktrees go to ~/Dev/myrepo.cow
cow refresh                      # builds the golden
cow agents install               # optional: pruning, refresh and the disk watchdog
```

## Use

```sh
cow new feat/thing               # prints ~/Dev/myrepo.cow/feat-thing/myrepo
cow new pr:123                   # a PR's branch, as pr-123
cow list --size                  # branch, PR, changes, pushed, unique bytes per worktree
cow rm feat-thing                # refused while anything would be lost
cow status                       # golden, spares, free disk, cargo cache, agents
```

## How it works

- **Golden:** a locked git worktree of `<remote>/<base>` under `<root>/.cow/golden/<gen>/`,
  added with hooks off and warmed by the `warm` steps. Refreshed when the base changed a
  step's `watch` paths (at most every 30 min) and every 4 h when the base moved at all
  (`cow refresh` by hand). A refresh carries the last golden forward: it checks out the new
  base and runs only the steps whose inputs changed. Once a week (`refresh_full_every_h`),
  with `--force`, or when that fails, it is built from nothing. Never contains build output
  you don't want in every worktree.
- **Small clones:** `clonefile(2)` on a directory is one system call, and until it returns
  APFS holds up every other program that creates or renames a file on the volume. One call
  over a 273k-entry tree held up an unrelated save for 10.7 s, and apps froze with it. cow
  never clones more than 256 entries in a call; the longest wait measured on the same tree
  is then 13 ms (23 ms for the background clones, which also rest between calls).
- **Recycling:** a removed worktree is nearly a spare already, so instead of deleting it and
  cloning another, cow unregisters it and puts back only what differs from the golden: any
  file whose size, mtime or mode differs or whose ctime is later than cow's own copy, and
  any file the golden doesn't have (`.env*` included) is deleted. 7 s instead of a clone and
  a 273k-file delete. Git then checks every tracked file before the tree is used. Retired
  goldens and spares go the same way. Up to `spares` + `recycle_keep` wait at a time, none
  when the disk is below `floor_gb`; the rest are deleted.
- **Spares:** making a copy of ~250k files and refreshing its git index takes
  ~25 s, so cow keeps copies made ahead of time. `cow new` renames one into place, writes
  git's worktree registration, fetches, and checks out the branch: 2.5 s on a repo with
  16k tracked files and 265k files in all, 1.7 s of it the fetch (`--no-fetch` skips it). A `warm` step reruns only when its `watch` paths differ
  between the golden's commit and the branch.
- **Rust:** each worktree's parent gets `.cargo/config.toml` setting `build.build-dir` to
  `<root>/.cow/cargo/<name>/{workspace-path-hash}`: intermediates live outside the worktree
  and go with `cow rm`; `target/` keeps only final binaries (APFS copies), so scripts that
  read `target/` keep working. Build dirs are never shared between worktrees: cargo hashes
  a workspace's own crates by their path relative to the workspace root, so two copies of
  a workspace in one build dir write the same artifacts and link against each other's
  code. The golden holds no Rust output. The cargo dir is reset past `cargo_cap_gb`
  while nothing builds.
- **Disk floor:** `cow new` refuses below `floor_gb` free (30). The watchdog agent checks
  every minute; below `watchdog_gb` (20) it stops cargo/rustc working under the root and
  shows a notification, with no sound.

## Safety

cow never deletes a worktree that holds uncommitted or untracked files, a HEAD that no
remote branch (or its PR's head) contains, an operation in progress (merge, rebase, …),
a `git worktree lock`, or a process working in it. There is no `--force`.

Every delete is a rename into `<root>/.cow/trash` or `<root>/.cow/recycle` followed by a
delete that refuses any path outside `<root>`, symlinks and mount points. Branches stay, except a merged PR's
branch whose tip is the PR's head.

The tick agent (every 15 min) removes worktrees whose PR merged or closed more than an
hour ago and that pass those checks. It also refreshes the golden, refills spares and
empties the trash, at the lowest CPU priority, and not in the first 15 min after a boot
(`boot_quiet_min`). Set `sizes_budget_s` to also measure a slice of worktree sizes each tick
(it reads every file's metadata; `cow list --size` measures on demand). A tick stops itself after `tick_max_min` (45) and logs `tick-timeout`; the next one carries on.

## Config

Three layers, later wins:

1. Defaults in `cow/config.py`.
2. The repo's **pack**, a JSON file committed in the repo (`.cow/config.json`, or the
   path in `pack`), read from `<remote>/<base>`: what any checkout needs.
3. This machine's `~/.cow/<name>.json`: `repo`, `root`, overrides, and `warm_add` /
   `setup_add` to append steps.

```json
{
  "warm": [
    {"name": "pnpm", "run": "pnpm install --frozen-lockfile --prefer-offline",
     "watch": ["pnpm-lock.yaml", "pnpm-workspace.yaml", "patches"]},
    {"name": "generate", "run": "pnpm run generate", "watch": ["prisma/schema"]}
  ],
  "setup": [
    {"name": "direnv-allow", "run": "if [ -f .envrc ]; then direnv allow . ; fi"}
  ]
}
```

Steps run with `mise exec` in the worktree, so pinned tools apply. Other keys:
`base`, `remote`, `spares`, `floor_gb`, `watchdog_gb`, `cargo_cap_gb`, `prune_grace_min`,
`refresh_every_h`, `refresh_full_every_h`, `recycle_keep`, `boot_quiet_min`, `tick_max_min`,
`sizes_budget_s`.

## Coming from clove

```sh
cow init ~/Dev/myrepo --root ~/Dev/myrepo.clove   # same paths as clove's clones
cow migrate --dry-run                # what it would do, largest clone first
cow migrate --dry-run --ended --mount   # mount merged/closed clones to check them
cow migrate --limit 1                # one clone at a time
```

A clone that is clean, pushed, and whose PR merged or closed is removed with
`clove rm --purge`. Any other clone is adopted: its staged and unstaged changes, untracked
files and `.env*` files are saved under `~/.cow/<name>/adopt/`, its HEAD is pinned at
`refs/cow/adopt/<name>`, `clove rm` moves it to clove's trash, a cow worktree takes the
same path and gets the changes back, and only when `git status` matches is the clone
emptied from clove's trash. Clones in use or that won't mount are skipped. It stops at the
first surprise.

## Tests

```sh
COW_TEST_DIR=<a directory on an APFS volume> /usr/bin/python3 -m unittest discover -s tests
```

Log: `~/Library/Logs/cow.log`.
