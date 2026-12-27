# cow

Git worktrees that are ready in a few seconds, with `node_modules` and generated files
already in place, without paying for them again in disk. macOS and Linux.

This is what I use, shared as is.

Each new worktree is a copy-on-write clone of a **golden** checkout of your base branch
that was installed and built once. Files you never touch share blocks
with the golden; deleting a worktree gives back exactly what it changed.

It started as a replacement for [clove](https://github.com/pierre-borckmans/clove)'s
per-clone disk images, which only ever grow (deleting files inside one frees nothing),
die with "Device not configured" when the disk fills, and carried a full Rust `target/`
into every clone. cow keeps clove's path layout.

## Install

Or hand it to your coding agent: `Set up cow for me: follow https://github.com/itsRems/cow/blob/main/SETUP.md`

Needs `git`, Go 1.23 to build, and `gh` for PR-based pruning. With
[mise](https://mise.jdx.dev) installed, warm steps run under it, so pinned tools apply.

| Disk | |
|---|---|
| macOS, APFS | yes |
| Linux, btrfs or XFS | yes |
| Linux, ext4 and others | only with full copies (below) |

```sh
git clone https://github.com/itsRems/cow && cow/install.sh   # builds ~/.local/bin/cow
cow init ~/Dev/myrepo            # writes ~/.cow/myrepo.json; worktrees go to ~/Dev/myrepo.cow
                                 # it guesses the install step from your lockfile: check it there
cow refresh                      # builds the golden
cow agents install               # optional: pruning, refresh and the disk watchdog
```

### On a disk that can't share blocks

ext4 has no copy-on-write, so there every worktree, spare and golden takes its full size.
cow refuses to start until you say that is fine, with `"full_copies": true` in
`~/.cow/<name>.json`. Creating a worktree stays quick, because spares are still made ahead of
time. `"spares": 1, "recycle_keep": 0` keeps the number of idle copies down.

## Use

```sh
cow new feat/thing               # prints ~/Dev/myrepo.cow/feat-thing/myrepo
cow new pr:123                   # a PR's branch, as pr-123
cow new fix/thing --base 1a2b3c4 # from a branch or a commit other than the base's tip
cow list --size                  # branch, PR, changes, pushed, unique bytes per worktree
cow rm feat-thing                # refused while anything would be lost
cow status                       # golden, spares, free disk, cargo cache, agents
```

## How it works

- **Golden:** a locked git worktree of `<remote>/<base>` under `<root>/.cow/golden/<gen>/`,
  added with hooks off and warmed by the `warm` steps. Refreshed when the base changed a
  step's `watch` paths (checked after every `cow new` and `cow rm` and by the tick, at most
  every `refresh_gap_min`, 10) and every 4 h when the base moved at all (`cow refresh` by
  hand). A refresh carries the last golden forward: it checks out the new
  base and runs only the steps whose inputs changed. Once a week (`refresh_full_every_h`),
  with `--force`, or when that fails, it is built from nothing. Never contains build output
  you don't want in every worktree.
- **Small clones:** on macOS, `clonefile(2)` on a directory is one system call, and until it returns
  APFS holds up every other program that creates or renames a file on the volume. One call
  over a 273k-entry tree held up an unrelated save for 10.7 s, and apps froze with it. cow
  never clones more than 256 entries in a call; the longest wait measured on the same tree
  is then 16 ms. Background clones also rest between calls.
  Linux has no such call: cow clones file by file (`FICLONE`), 100,000 files in about a
  second, and the longest wait measured was 7 ms.
- **Recycling:** a removed worktree is nearly a spare already, so instead of deleting it and
  cloning another, cow unregisters it and puts back only what differs from the golden: any
  file whose size, mtime or mode differs or whose ctime is later than cow's own copy, and
  any file the golden doesn't have (`.env*` included) is deleted. Comparing 273k entries
  takes 0.6 s: `getattrlistbulk(2)` lists a directory with every entry's size and times in
  one call. Git then checks every tracked file before the tree is used. Retired
  goldens and spares go the same way. Up to `spares` + `recycle_keep` wait at a time, none
  when the disk is below `floor_gb`; the rest are deleted.
- **Spares:** a fresh copy of ~270k files takes 12 s (25 s in the background) and a recycled
  one about 5 s, git's own check included, so cow keeps copies made ahead of time. `cow new`
  renames one into place, writes git's worktree registration, fetches, and checks out the
  branch: about 2 s on a repo with 17k tracked files, most of it the fetch (`--no-fetch`
  skips it). A `warm` step reruns only when its `watch` paths differ between the golden's
  commit and the branch.
- **Shared directories:** `share` in the config names ignored directories of the golden that
  are big and never written to, such as a downloaded SDK. cow keeps one read-only copy of
  each version under `<root>/.cow/shared/<hash>/` and puts a link in every worktree. A new
  version gets its own copy, so older branches keep theirs; one that nothing links to goes
  after a day. Don't list anything a build writes into, or that a tool resolves to its real
  path (`node_modules`).
- **Rust:** each worktree's parent gets `.cargo/config.toml` setting `build.build-dir` to
  `<root>/.cow/cargo/<name>/{workspace-path-hash}`: intermediates live outside the worktree
  and go with `cow rm`; `target/` keeps only final binaries, so scripts that
  read `target/` keep working. Build dirs are never shared between worktrees: cargo hashes
  a workspace's own crates by their path relative to the workspace root, so two copies of
  a workspace in one build dir write the same artifacts and link against each other's
  code. The golden holds no Rust output. The cargo dir is reset past `cargo_cap_gb`
  while nothing builds.
- **Disk floor:** `cow new` refuses below `floor_gb` free (30). The watchdog job checks
  every minute; below `watchdog_gb` (20) it stops cargo/rustc working under the root and
  shows a notification, with no sound.

## Safety

cow never deletes a worktree that holds uncommitted or untracked files, a HEAD that no
remote branch (or its PR's head) contains, an operation in progress (merge, rebase, …),
a `git worktree lock`, or a process working in it. There is no `--force`.

Every delete is a rename into `<root>/.cow/trash` or `<root>/.cow/recycle` followed by a
delete that refuses any path outside `<root>`, symlinks and mount points. Branches stay, except a merged PR's
branch whose tip is the PR's head.

The tick (every 15 min; `cow agents install` sets it up with launchd or systemd) removes worktrees whose PR merged or closed more than an
hour ago and that pass those checks. It also refreshes the golden, refills spares and
empties the trash, at the lowest CPU priority, and not in the first 15 min after a boot
(`boot_quiet_min`). Set `sizes_budget_s` to also measure a slice of worktree sizes each tick
(it reads every file's metadata; `cow list --size` measures on demand). A tick stops itself after `tick_max_min` (45) and logs `tick-timeout`; the next one carries on.

## Config

Three layers, later wins:

1. Defaults in `config.go`.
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
  ],
  "share": ["vendor/big-sdk"]
}
```

Steps run in the worktree with zsh on macOS and bash on Linux. Other keys:
`base`, `remote`, `spares`, `floor_gb`, `watchdog_gb`, `cargo_cap_gb`, `prune_grace_min`,
`refresh_every_h`, `refresh_gap_min`, `refresh_full_every_h`, `recycle_keep`, `boot_quiet_min`, `tick_max_min`,
`sizes_budget_s`.

## Coming from clove

The Python version of cow could adopt clove's clones (`cow migrate`). It is at the tag
`python`.

## Tests

```sh
./test.sh        # needs $TMPDIR on a disk that shares blocks
COW_TEST_FULL_COPIES=1 ./test.sh        # on one that doesn't
```

Log: `~/Library/Logs/cow.log` on macOS, `~/.local/state/cow/cow.log` on Linux.
