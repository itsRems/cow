package main

// The background jobs as systemd user timers.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// unitTexts is a job's service and timer.
func unitTexts(j agentJob, exe, repo string) (service, timer string) {
	// systemd splits on spaces and expands % and $.
	q := func(s string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(s) + `"`
	}
	env := func(k, v string) string {
		return "Environment=" + `"` + k + "=" + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(v) + `"` + "\n"
	}
	service = "[Unit]\nDescription=cow " + j.Command + "\n\n[Service]\nType=oneshot\n" +
		"ExecStart=" + q(exe) + " --repo " + q(repo) + " " + j.Command + "\n" +
		env("PATH", jobPath()) + env("COW_HOME", cowHome) + env("COW_LOG", logFile) +
		fmt.Sprintf("Nice=%d\n", j.Nice)
	if j.LowIO {
		service += "IOSchedulingClass=idle\n"
	}
	timer = fmt.Sprintf("[Unit]\nDescription=cow %s\n\n[Timer]\nOnActiveSec=5\nOnUnitInactiveSec=%d\n\n"+
		"[Install]\nWantedBy=timers.target\n", j.Command, j.Every)
	return service, timer
}

func unitPath(name string) string {
	return filepath.Join(envOr("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "systemd/user", name)
}

func systemctl(ctx context.Context, args ...string) error {
	_, err := run(ctx, cmdOpts{}, append([]string{"systemctl", "--user"}, args...)...)
	return err
}

func (r *Repo) agentsInstall() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := systemctl(r.ctx, "show-environment"); err != nil {
		return refuse("no systemd for this user (%v).\nRun these from cron instead: `%s tick` every 15 min, `%s watchdog` every minute.", err, exe, exe)
	}
	for _, j := range agentJobs {
		service, timer := unitTexts(j, exe, r.Name)
		if err := writeFileAtomic(unitPath(j.Label+".service"), []byte(service)); err != nil {
			return err
		}
		if err := writeFileAtomic(unitPath(j.Label+".timer"), []byte(timer)); err != nil {
			return err
		}
	}
	if err := systemctl(r.ctx, "daemon-reload"); err != nil {
		return err
	}
	for _, j := range agentJobs {
		if err := systemctl(r.ctx, "enable", "-q", j.Label+".timer"); err != nil {
			return err
		}
		if err := systemctl(r.ctx, "restart", j.Label+".timer"); err != nil {
			return err
		}
		say("%s: loaded", j.Label)
	}
	return nil
}

func agentsUninstall(ctx context.Context) error {
	for _, j := range agentJobs {
		systemctl(ctx, "disable", "-q", "--now", j.Label+".timer")
		for _, n := range []string{".timer", ".service"} {
			if err := os.Remove(unitPath(j.Label + n)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		say("%s: removed", j.Label)
	}
	systemctl(ctx, "daemon-reload")
	return nil
}

func agentsStatus(ctx context.Context) []string {
	var out []string
	for _, j := range agentJobs {
		state := "not loaded"
		if systemctl(ctx, "is-active", "-q", j.Label+".timer") == nil {
			state = "loaded"
		}
		out = append(out, j.Label+": "+state)
	}
	return out
}
