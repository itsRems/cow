// cow: copy-on-write git worktrees from a warmed golden directory. See `cow --help`.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const help = `cow: git worktrees that come up in a few seconds with dependencies and generated files
already in place: copy-on-write clones of a warmed golden directory.

  cow init <path> [--name N] [--root DIR] [--pack FILE]   set up a repo (~/.cow/<name>.json)
  cow new <branch> [--name N] [--base B] [--detach REV] [--no-fetch]
                         new worktree; prints its path
  cow new pr:<n>         a PR's branch, named pr-<n>
  cow rm <name>...       remove; refused while anything would be lost
  cow list [--size] [--json]   worktrees: branch, PR, changes, pushed, unique size
  cow path <name>        print a worktree's path
  cow status             golden, spares, free disk, cargo cache, agents
  cow refresh [--force]  bring the golden to the latest base (--force: build it from nothing)
  cow prune [--dry-run]  remove worktrees whose PR merged or closed (the tick does this)
  cow agents install|uninstall|status   background jobs (tick every 15 min, watchdog every 60 s)

  --repo NAME            which config in ~/.cow (default: from the cwd, or the only one)

Worktrees live at <root>/<name>/<subdir> (default <repo>.cow/<name>/<repo name>).
`

// command says what a command line may hold.
type command struct {
	min, max int      // positional arguments; max -1: any number
	values   []string // flags that take a value
	bools    []string
}

var commands = map[string]command{
	"init":         {1, 1, []string{"name", "root", "pack"}, nil},
	"new":          {1, 1, []string{"name", "base", "detach"}, []string{"no-fetch"}},
	"rm":           {1, -1, nil, nil},
	"list":         {0, 0, nil, []string{"size", "json"}},
	"path":         {1, 1, nil, nil},
	"status":       {0, 0, nil, nil},
	"refresh":      {0, 0, nil, []string{"force"}},
	"prune":        {0, 0, nil, []string{"dry-run"}},
	"agents":       {1, 1, nil, nil},
	"tick":         {0, 0, nil, nil},
	"watchdog":     {0, 0, nil, nil},
	"_fill-spares": {0, 0, nil, nil},
	"_drain":       {0, 0, nil, nil},
}

var aliases = map[string]string{"add": "new", "remove": "rm", "ls": "list"}

type cmdline struct {
	cmd   string
	args  []string
	flags map[string]string
}

func (c cmdline) has(flag string) bool { _, ok := c.flags[flag]; return ok }

// parse reads flags anywhere on the line, as --flag value or --flag=value.
func parse(argv []string) (cmdline, error) {
	c := cmdline{flags: map[string]string{}}
	var spec command
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "-h" || a == "--help" {
			return cmdline{}, nil
		}
		name, isFlag := strings.CutPrefix(a, "--")
		if !isFlag {
			if strings.HasPrefix(a, "-") {
				return c, refuse("unknown option %s", a)
			}
			if c.cmd != "" {
				c.args = append(c.args, a)
				continue
			}
			c.cmd = a
			if full, ok := aliases[a]; ok {
				c.cmd = full
			}
			var ok bool
			if spec, ok = commands[c.cmd]; !ok {
				return c, refuse("no command %q; see cow --help", a)
			}
			continue
		}
		name, value, given := strings.Cut(name, "=")
		switch {
		case name == "repo" || slices.Contains(spec.values, name):
			if !given {
				if i++; i == len(argv) {
					return c, refuse("--%s needs a value", name)
				}
				value = argv[i]
			}
			c.flags[name] = value
		case slices.Contains(spec.bools, name) && !given:
			c.flags[name] = ""
		default:
			return c, refuse("unknown option %s; see cow --help", a)
		}
	}
	if c.cmd != "" && (len(c.args) < spec.min || spec.max >= 0 && len(c.args) > spec.max) {
		return c, refuse("wrong number of arguments for %s; see cow --help", c.cmd)
	}
	return c, nil
}

func main() {
	setupEnv()
	// Interrupted, cow undoes what it was half way through, then stops.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	c, err := parse(os.Args[1:])
	if err != nil {
		say("%v", err)
		os.Exit(2)
	}
	code, err := dispatch(ctx, c)
	interrupted := ctx.Err() != nil
	stop()
	var no refusal
	switch {
	case err == nil:
		os.Exit(code)
	case interrupted:
		say("stopped")
		os.Exit(130)
	case errors.As(err, &no):
		say("%v", err)
	default: // one line for humans, the details in the log
		logEvent("error", "argv", os.Args[1:], "error", err)
		say("error: %v", err)
	}
	os.Exit(1)
}

// afterInit says what a new config holds and what to do next.
func afterInit(ctx context.Context, p string) error {
	r, err := loadRepo(ctx, strings.TrimSuffix(filepath.Base(p), ".json"))
	if err != nil {
		return err
	}
	say("wrote %s (base %s, worktrees in %s)", p, r.Base, r.Root)
	for _, s := range r.Warm {
		say("  %s: %s", s.Name, s.Run)
	}
	if len(r.Warm) == 0 {
		say("no install step: worktrees will only hold the checkout. Add yours under \"warm\" in that file.")
	}
	say("next: cow refresh, then cow agents install")
	return nil
}

func dispatch(ctx context.Context, c cmdline) (int, error) {
	if c.cmd == "" {
		fmt.Print(help)
		return 0, nil
	}
	if c.cmd == "init" {
		p, err := initRepo(ctx, c.args[0], c.flags["name"], c.flags["root"], c.flags["pack"])
		if err == nil {
			err = afterInit(ctx, p)
		}
		return 0, err
	}
	switch c.cmd {
	case "tick", "_fill-spares", "_drain":
		setBackground() // nobody is waiting for these
	}
	name, err := resolveName(c.flags["repo"])
	if err != nil {
		return 1, err
	}
	r, err := loadRepo(ctx, name)
	if err != nil {
		return 1, err
	}
	allowFullCopies = r.FullCopies
	switch c.cmd {
	case "new":
		path, err := r.newWorktree(c.args[0], newOpts{name: c.flags["name"], base: c.flags["base"],
			detach: c.flags["detach"], noFetch: c.has("no-fetch")})
		if err == nil {
			fmt.Println(path)
		}
		return 0, err
	case "rm":
		return r.cmdRemove(c.args)
	case "list":
		return 0, r.cmdList(c.has("size"), c.has("json"))
	case "path":
		if !r.isCow(c.args[0]) {
			return 1, refuse("no worktree named %s", c.args[0])
		}
		fmt.Println(r.wtPath(c.args[0]))
		return 0, nil
	case "status":
		r.cmdStatus()
		return 0, nil
	case "refresh":
		if _, err := r.refresh(c.has("force")); err != nil {
			return 1, err
		}
		_, err := r.fillSpares()
		return 0, err
	case "prune":
		done, err := r.prune(c.has("dry-run"))
		for _, p := range done {
			fmt.Printf("%s: %s\n", p.name, p.what)
		}
		return 0, err
	case "agents":
		switch c.args[0] {
		case "install":
			return 0, r.agentsInstall()
		case "uninstall":
			return 0, agentsUninstall(ctx)
		case "status":
			fmt.Println(strings.Join(agentsStatus(ctx), "\n"))
			return 0, nil
		}
		return 2, refuse("cow agents install|uninstall|status")
	case "tick":
		return 0, r.tick()
	case "watchdog":
		return 0, r.watchdog()
	case "_fill-spares":
		return 0, r.upkeep()
	case "_drain":
		return 0, r.drainTrash()
	}
	return 2, refuse("no command %q", c.cmd)
}

func (r *Repo) cmdRemove(names []string) (int, error) {
	code := 0
	for _, n := range names {
		bl, err := r.remove(n, "rm", nil, nil)
		if err != nil {
			return 1, err
		}
		if len(bl) == 0 {
			say("removed %s", n)
			continue
		}
		code = 1
		say("kept %s:", n)
		for _, b := range bl {
			fmt.Fprintf(os.Stderr, "  - %s\n", b)
		}
	}
	return code, nil
}

func (r *Repo) cmdList(measure, asJSON bool) error {
	if measure {
		if _, err := r.measureSizes(r.worktrees(), -1); err != nil {
			return err
		}
	}
	rows := r.rows()
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if asJSON {
		fmt.Println(jsonText(rows))
		return nil
	}
	var total int64
	for _, w := range rows {
		size, state := "    ? GB", "clean"
		if w.UniqueBytes != nil {
			total += *w.UniqueBytes
			size = fmt.Sprintf("%5.1f GB", float64(*w.UniqueBytes)/(1<<30))
		}
		if w.Changes > 0 {
			state = fmt.Sprintf("%d changed", w.Changes)
		}
		if !w.Pushed {
			state += ", UNPUSHED"
		}
		if w.Error != "" {
			state = "ERROR " + w.Error[:min(60, len(w.Error))]
		}
		fmt.Printf("%s  %-40s %-44s %-14s %s\n", size, w.Name, orDefault(w.Branch, w.Head), w.PR, state)
	}
	note := " (as last measured; --size to measure now)"
	if measure {
		note = ""
	}
	fmt.Printf("%d worktree(s), %s unique%s; %s free\n", len(rows), gb(total), note, gb(freeBytes(r.Root)))
	return nil
}

func (r *Repo) cmdStatus() {
	g, gen := r.currentGolden(), 0
	if g != nil {
		gen = g.Gen
		fmt.Printf("golden    gen %d at %s, %.1f h old, %s in %g s\n", g.Gen, g.Commit[:9],
			time.Since(time.Unix(g.CreatedAt, 0)).Hours(), orDefault(g.How, "built"), g.TotalS)
	} else {
		fmt.Println("golden    none yet (cow refresh)")
	}
	fmt.Printf("spares    %d ready (target %d), %d removed trees kept for more\n", r.sparesReady(gen),
		r.Spares, len(r.recyclable()))
	fmt.Printf("free      %s (new refuses below %g GB, watchdog acts below %g GB)\n",
		gb(freeBytes(r.Root)), r.FloorGB, r.WatchdogGB)
	fmt.Printf("cargo     %s in %s (reset above %g GB)\n", gb(r.cargoBytes()), r.cargoDir(), r.CargoCapGB)
	fmt.Printf("shared    %d (of %d in the config)\n", len(visible(r.sharedDir())), len(r.Share))
	trash, _ := os.ReadDir(r.trashDir())
	fmt.Printf("trash     %d pending deletion\n", len(trash))
	fmt.Printf("worktrees %d\n", len(r.worktrees()))
	for _, s := range agentsStatus(r.ctx) {
		fmt.Printf("agent     %s\n", s)
	}
}
