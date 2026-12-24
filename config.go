package main

// Config, in three layers (later wins):
//
//  1. defaults() below.
//  2. The repo's pack: a JSON file in the repo (default `.cow/config.json`), read from
//     `<remote>/<base>` so a merged change reaches every machine; else from the checkout.
//     It holds what any checkout of that repo needs: warm steps, setup steps, the base.
//  3. The machine's file, ~/.cow/<name>.json: where the repo and worktrees live, plus
//     overrides. `warm_add` / `setup_add` append steps without restating the pack's.

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	home    = os.Getenv("HOME")
	cowHome = envOr("COW_HOME", filepath.Join(home, ".cow"))
	logFile = envOr("COW_LOG", defaultLog)
)

// Background jobs start with a bare PATH; steps need mise, node, pnpm, gh, direnv, git.
var basePath = strings.Join([]string{
	filepath.Join(home, ".local/share/mise/shims"),
	"/opt/homebrew/bin",
	filepath.Join(home, ".cargo/bin"),
	filepath.Join(home, ".local/bin"),
	"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin",
}, ":")

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// step is a shell command run in a worktree.
type step struct {
	Name string `json:"name"`
	Run  string `json:"run"`
	// A new worktree reruns a warm step only when one of these paths differs between the
	// golden's commit and the worktree's HEAD.
	Watch []string `json:"watch"`
}

// Repo is one repo's merged config. ctx ends when cow is interrupted or a tick has run too
// long; everything slow watches it.
type Repo struct {
	ctx  context.Context
	Name string `json:"-"`

	// Only the machine's file sets these.
	Repo   string `json:"repo"`
	Root   string `json:"root"`
	Subdir string `json:"subdir"`
	Github string `json:"github"`
	Pack   string `json:"pack"`

	Remote            string  `json:"remote"`
	Base              string  `json:"base"`
	Spares            int     `json:"spares"`
	FloorGB           float64 `json:"floor_gb"`
	WatchdogGB        float64 `json:"watchdog_gb"`
	CargoCapGB        float64 `json:"cargo_cap_gb"`
	PruneGraceMin     float64 `json:"prune_grace_min"`
	RefreshEveryH     float64 `json:"refresh_every_h"`
	RefreshGapMin     float64 `json:"refresh_gap_min"`
	TickMaxMin        float64 `json:"tick_max_min"`
	SizesBudgetS      float64 `json:"sizes_budget_s"`
	RefreshFullEveryH float64 `json:"refresh_full_every_h"`
	RecycleKeep       int     `json:"recycle_keep"`
	BootQuietMin      float64 `json:"boot_quiet_min"`
	RefreshMinGB      float64 `json:"refresh_min_gb"`
	SpareMinGB        float64 `json:"spare_min_gb"`

	Warm  []step `json:"warm"`  // builds the golden
	Setup []step `json:"setup"` // runs in every new worktree (cheap things keyed by path)

	// Ignored directories of the golden that worktrees link to instead of copying: big, and
	// never written to.
	Share []string `json:"share"`

	// Linux, on a disk that can't share blocks between files (ext4): copy everything in full.
	FullCopies bool `json:"full_copies"`
}

var machineOnly = []string{"repo", "root", "subdir", "github", "pack", "full_copies"}

func defaults() Repo {
	return Repo{
		Remote: "origin", Base: "main", Pack: ".cow/config.json",
		Spares: 2, FloorGB: 30, WatchdogGB: 20, CargoCapGB: 60, PruneGraceMin: 60, RefreshEveryH: 4,
		// A golden this young is kept even when the base changed what a warm step reads.
		RefreshGapMin: 10,
		// A tick that runs longer than this stops where it is (a half-built golden is
		// removed) and leaves the rest to the next one.
		TickMaxMin: 45,
		// Seconds of size measuring per tick, least recently measured worktrees first. Off by
		// default: measuring reads every file's metadata, and only `cow list` shows the result.
		SizesBudgetS: 0,
		// The golden is carried forward (checkout, then only the warm steps whose inputs
		// changed). It is rebuilt from nothing this often, so nothing stale piles up in it.
		RefreshFullEveryH: 168,
		// Removed worktrees kept to be turned into the next spares, beyond the spares.
		RecycleKeep: 2,
		// No tick this soon after a boot, while everything else is starting too.
		BootQuietMin: 15,
		// A golden costs little when installs clone a store, but its steps write some files;
		// spares cost only metadata. Neither is made on a nearly full disk.
		RefreshMinGB: 6, SpareMinGB: 8,
	}
}

// Everything cow creates or deletes lives under root: worktrees at <root>/<name>, its own
// machinery under <root>/.cow.
func (r *Repo) cowDir() string     { return filepath.Join(r.Root, ".cow") }
func (r *Repo) goldenDir() string  { return filepath.Join(r.cowDir(), "golden") }
func (r *Repo) sparesDir() string  { return filepath.Join(r.cowDir(), "spares") }
func (r *Repo) trashDir() string   { return filepath.Join(r.cowDir(), "trash") }
func (r *Repo) recycleDir() string { return filepath.Join(r.cowDir(), "recycle") }
func (r *Repo) cargoDir() string   { return filepath.Join(r.cowDir(), "cargo") }
func (r *Repo) state(p ...string) string {
	return filepath.Join(append([]string{cowHome, r.Name}, p...)...)
}
func (r *Repo) gitDir() string            { return filepath.Join(r.Repo, ".git") }
func (r *Repo) wtDir(name string) string  { return filepath.Join(r.Root, name) }
func (r *Repo) wtPath(name string) string { return filepath.Join(r.Root, name, r.Subdir) }
func (r *Repo) baseRef() string           { return r.remoteRef(r.Base) }
func (r *Repo) remoteRef(b string) string { return "refs/remotes/" + r.Remote + "/" + b }

// with is the same repo under another context.
func (r *Repo) with(ctx context.Context) *Repo {
	c := *r
	c.ctx = ctx
	return &c
}

// cleanup is the same repo for undoing half-done work, which an interrupt must not stop.
func (r *Repo) cleanup() *Repo { return r.with(context.WithoutCancel(r.ctx)) }

func (r *Repo) ensureDirs() error {
	for _, d := range []string{r.goldenDir(), r.sparesDir(), r.recycleDir(), r.sharedDir(), r.trashDir(), r.cargoDir(), r.state()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	// Keep Spotlight out of the golden, spares and caches.
	marker := filepath.Join(r.cowDir(), ".metadata_never_index")
	if exists(marker) {
		return nil
	}
	return os.WriteFile(marker, nil, 0o644)
}

func configPath(name string) string { return filepath.Join(cowHome, name+".json") }

func configNames() []string {
	var out []string
	for _, n := range visible(cowHome) {
		if strings.HasSuffix(n, ".json") {
			out = append(out, strings.TrimSuffix(n, ".json"))
		}
	}
	return out
}

func expand(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		path = home + path[1:]
	}
	return realPath(path)
}

var githubURL = regexp.MustCompile(`github\.com[:/]([^/]+)/([^/]+?)(?:\.git)?$`)

func githubOf(ctx context.Context, repo, remote string) string {
	url, err := git(ctx, repo, "remote", "get-url", remote)
	if err != nil {
		return ""
	}
	m := githubURL.FindStringSubmatch(url)
	if m == nil {
		return ""
	}
	return m[1] + "/" + m[2]
}

// overlay applies a JSON object's keys on top of r.
func (r *Repo) overlay(data []byte, skip []string) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	for _, k := range skip {
		delete(keys, k)
	}
	// Decoding into a slice that holds steps would keep their old fields.
	if _, ok := keys["warm"]; ok {
		r.Warm = nil
	}
	if _, ok := keys["setup"]; ok {
		r.Setup = nil
	}
	b, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, r)
}

func readPack(ctx context.Context, r *Repo) ([]byte, error) {
	res, err := run(ctx, cmdOpts{mayFail: true}, "git", "-C", r.Repo, "show", r.baseRef()+":"+r.Pack)
	if err != nil {
		return nil, err
	}
	if res.code == 0 {
		return []byte(res.out), nil
	}
	b, err := os.ReadFile(filepath.Join(r.Repo, r.Pack))
	if errors.Is(err, fs.ErrNotExist) {
		return []byte("{}"), nil
	}
	return b, err
}

func loadRepo(ctx context.Context, name string) (*Repo, error) {
	p := configPath(name)
	mine, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, refuse("no %s; run `cow init <path to the repo's main checkout>`", p)
	} else if err != nil {
		return nil, err
	}
	bad := func(where string, err error) error { return refuse("%s: %v", where, err) }
	first := defaults() // where the pack is depends on the machine's file
	if err := first.overlay(mine, nil); err != nil {
		return nil, bad(p, err)
	}
	if first.Repo == "" {
		return nil, refuse("%s names no repo", p)
	}
	first.Repo = expand(first.Repo)
	pack, err := readPack(ctx, &first)
	if err != nil {
		return nil, err
	}
	r := defaults()
	if err := r.overlay(pack, machineOnly); err != nil {
		return nil, bad(first.Pack, err)
	}
	if err := r.overlay(mine, nil); err != nil {
		return nil, bad(p, err)
	}
	var add struct {
		Warm  []step `json:"warm_add"`
		Setup []step `json:"setup_add"`
	}
	if err := json.Unmarshal(mine, &add); err != nil {
		return nil, bad(p, err)
	}
	r.Warm = append(slices.Clip(r.Warm), add.Warm...)
	r.Setup = append(slices.Clip(r.Setup), add.Setup...)
	r.ctx, r.Name, r.Repo = ctx, name, first.Repo
	r.Root = expand(orDefault(r.Root, r.Repo+".cow"))
	r.Subdir = orDefault(r.Subdir, filepath.Base(r.Repo))
	if r.Github == "" {
		r.Github = githubOf(ctx, r.Repo, r.Remote)
	}
	return &r, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func initRepo(ctx context.Context, path, name, root, pack string) (string, error) {
	repo := expand(path)
	if _, err := git(ctx, repo, "rev-parse", "--git-dir"); err != nil {
		return "", refuse("%s is not a git checkout", repo)
	}
	if name == "" {
		name = filepath.Base(repo)
	}
	p := configPath(name)
	if exists(p) {
		return "", refuse("%s exists", p)
	}
	data := struct {
		Repo string `json:"repo"`
		Root string `json:"root,omitempty"`
		Pack string `json:"pack,omitempty"`
		Base string `json:"base,omitempty"`
		Warm []step `json:"warm,omitempty"`
	}{Repo: repo, Pack: pack}
	d := defaults()
	base := d.Base
	if ref, err := git(ctx, repo, "symbolic-ref", "-q", "refs/remotes/"+d.Remote+"/HEAD"); err == nil {
		if b := strings.TrimPrefix(ref, "refs/remotes/"+d.Remote+"/"); b != d.Base {
			data.Base, base = b, b
		}
	}
	// A repo with a pack says itself how to warm a checkout.
	tip := "refs/remotes/" + d.Remote + "/" + base
	has := func(path string) bool {
		_, err := git(ctx, repo, "cat-file", "-e", tip+":"+path)
		return err == nil
	}
	if packAt := orDefault(pack, d.Pack); !has(packAt) && !exists(filepath.Join(repo, packAt)) {
		data.Warm = guessWarm(has)
	}
	if root != "" {
		data.Root = expand(root)
	}
	return p, writeJSON(p, data)
}

// guessWarm picks the install step for the lockfile at the top of a repo.
func guessWarm(has func(path string) bool) []step {
	for _, g := range []struct{ lock, run string }{
		{"pnpm-lock.yaml", "pnpm install --frozen-lockfile --prefer-offline"},
		{"bun.lock", "bun install --frozen-lockfile"},
		{"yarn.lock", "yarn install --immutable || yarn install --frozen-lockfile"},
		{"package-lock.json", "npm ci --prefer-offline --no-audit --no-fund"},
		{"uv.lock", "uv sync --frozen"},
	} {
		if has(g.lock) {
			return []step{{Name: "install", Run: g.run, Watch: []string{g.lock}}}
		}
	}
	return nil
}

// jobPath is the PATH for background jobs. mise finds a repo's tools by itself; without it
// they are wherever this shell found them.
func jobPath() string {
	if _, err := exec.LookPath("mise"); err == nil {
		return basePath
	}
	return os.Getenv("PATH")
}

// resolveName picks the config: --repo, else COW_REPO, else the one whose repo or root
// holds the cwd, else the only one there is.
func resolveName(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if n := os.Getenv("COW_REPO"); n != "" {
		return n, nil
	}
	names := configNames()
	if wd, err := os.Getwd(); err == nil {
		cwd := realPath(wd)
		for _, n := range names {
			var mine Repo
			if readJSON(configPath(n), &mine) != nil || mine.Repo == "" {
				continue
			}
			repo := expand(mine.Repo)
			for _, d := range []string{repo, expand(orDefault(mine.Root, repo+".cow"))} {
				if cwd == d || strings.HasPrefix(cwd, d+"/") {
					return n, nil
				}
			}
		}
	}
	if len(names) == 1 {
		return names[0], nil
	}
	have := strings.Join(names, ", ")
	if have == "" {
		have = "none; run `cow init <path>`"
	}
	return "", refuse("which repo? pass --repo NAME (configured: %s)", have)
}
