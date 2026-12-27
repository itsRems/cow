# Set up cow

Give this line to your coding agent:

```
Set up cow for me: follow https://github.com/itsRems/cow/blob/main/SETUP.md
```

---

## For the agent

You are setting up cow for the person you work with. With cow, each new git worktree
is ready in a few seconds, dependencies included, and only the files it changes take
extra disk. Follow these steps in order and check each one before moving on.

Ask the person only for:
- the repo to set up (the path of its main checkout),
- whether they want the background jobs (step 5).

### 1. Check the machine

- `git --version`, and `go version` (1.23 or newer, only to build cow).
- `gh auth status`: optional. cow uses it for `cow new pr:123` and to remove worktrees whose
  PR merged. If it isn't logged in, ask the person to run `gh auth login`, or go on without it.
- The disk that holds the repo must be able to share blocks between files: APFS on macOS,
  btrfs or XFS on Linux. On Linux, `df -T <repo>` shows it. On ext4 every worktree takes
  its full size: tell the person, and go on only if they accept that.
- `df -h <repo>`: `cow new` refuses below 30 GB free, unless you lower `floor_gb` in step 3.

### 2. Install cow

```sh
git clone https://github.com/itsRems/cow ~/.local/share/cow
~/.local/share/cow/install.sh
```

It builds `~/.local/bin/cow`. If it says that folder is not on PATH, add it in the person's
shell profile. Check with `cow --help`.

### 3. Set up the repo

```sh
cow init <path to the repo's main checkout>
```

This writes `~/.cow/<repo>.json` and leaves the checkout alone. Worktrees will go to
`<repo>.cow/`, next to it. Open the file and get `warm` right: these commands turn
a fresh checkout into one that's ready to work in. cow guesses the install step from a lockfile
at the top of the repo. Read the repo's README and CI to see what else a fresh checkout needs, such as
code generation:

```json
{
  "warm": [
    {"name": "install", "run": "pnpm install --frozen-lockfile", "watch": ["pnpm-lock.yaml"]},
    {"name": "generate", "run": "pnpm run generate", "watch": ["prisma/schema"]}
  ]
}
```

- `watch` lists the paths a step reads. The step runs again only when one of them changed.
- Leave out builds and anything slow that not every worktree needs.
- Never put a secret in this file. If worktrees need a `.env`, ask the person how they want that done;
  a `setup` step runs in every new worktree.
- If the repo already has a `.cow/config.json`, its steps are used and there is nothing to add.
- On ext4, and only if the person accepted it in step 1, add `"full_copies": true`.

### 4. Build the first copy and try it

```sh
cd <repo>                        # cow picks the repo from the folder you're in
cow refresh                      # as slow as a normal install, once
cow new cow-test                 # prints the new worktree's path
```

In that path, run something quick that needs the dependencies, such as one small test. Then:

```sh
cow rm cow-test
git -C <repo> branch -d cow-test
```

If `cow refresh` fails, a `warm` step failed: run it by hand in a fresh checkout, fix it in the
config and try again.

### 5. Background jobs (ask first)

```sh
cow agents install
```

Every 15 minutes this keeps the copy up to date and removes worktrees whose PR merged or closed,
never one that holds uncommitted or unpushed work. A second job checks free disk every minute, and
below 20 GB it stops `cargo` and `rustc` running in cow's worktrees. `cow agents uninstall`
removes both. The jobs look after one repo: installing them for a second one replaces the first.

### 6. Teach your agents

Append this to the person's global agent instructions (`~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`,
or both), with the repo's name filled in:

```md
## New worktrees come from cow

For <repo>, run `cow new <branch>` from its checkout instead of `git worktree add` (`cow new pr:<n>` for a PR). It prints
the worktree's path, with dependencies already installed: work there by that absolute path.
Reinstall only after changing the lockfile yourself. `cow rm <name>` removes one, and refuses
while it holds work that isn't pushed. `cow list` shows them all.
```

Tell the person what you set up, how long `cow new` took, what `cow status` printed, and the
lines you added to their agent instructions.
