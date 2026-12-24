package main

// The background jobs as LaunchAgents.

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"text/template"
)

var plist = template.Must(template.New("plist").Funcs(template.FuncMap{
	"xml": func(s string) (string, error) {
		var b bytes.Buffer
		err := xml.EscapeText(&b, []byte(s))
		return b.String(), err
	},
}).Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>{{xml .Label}}</string>
	<key>ProgramArguments</key>
	<array>
{{- range .Args}}
		<string>{{xml .}}</string>
{{- end}}
	</array>
	<key>StartInterval</key><integer>{{.Every}}</integer>
	<key>RunAtLoad</key><true/>
	<key>StandardOutPath</key><string>{{xml .Log}}</string>
	<key>StandardErrorPath</key><string>{{xml .Log}}</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key><string>{{xml .Path}}</string>
		<key>HOME</key><string>{{xml .Home}}</string>
	</dict>
	<key>ProcessType</key><string>Background</string>
	<key>LowPriorityIO</key>{{if .LowIO}}<true/>{{else}}<false/>{{end}}
	<key>Nice</key><integer>{{.Nice}}</integer>
</dict>
</plist>
`))

func plistText(j agentJob, exe, repo string) ([]byte, error) {
	var b bytes.Buffer
	err := plist.Execute(&b, struct {
		agentJob
		Args            []string
		Log, Path, Home string
	}{j, []string{exe, "--repo", repo, j.Command}, logFile, jobPath(), home})
	return b.Bytes(), err
}

func plistPath(label string) string {
	return filepath.Join(home, "Library/LaunchAgents", label+".plist")
}

func guiDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func (r *Repo) agentsInstall() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	for _, j := range agentJobs {
		text, err := plistText(j, exe, r.Name)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(plistPath(j.Label), text); err != nil {
			return err
		}
		run(r.ctx, cmdOpts{mayFail: true}, "launchctl", "bootout", guiDomain()+"/"+j.Label)
		if _, err := run(r.ctx, cmdOpts{}, "launchctl", "bootstrap", guiDomain(), plistPath(j.Label)); err != nil {
			return err
		}
		say("%s: loaded", j.Label)
	}
	return nil
}

func agentsUninstall(ctx context.Context) error {
	for _, j := range agentJobs {
		run(ctx, cmdOpts{mayFail: true}, "launchctl", "bootout", guiDomain()+"/"+j.Label)
		if err := os.Remove(plistPath(j.Label)); err != nil && !os.IsNotExist(err) {
			return err
		}
		say("%s: removed", j.Label)
	}
	return nil
}

func agentsStatus(ctx context.Context) []string {
	var out []string
	for _, j := range agentJobs {
		state := "not loaded"
		if _, err := run(ctx, cmdOpts{}, "launchctl", "print", guiDomain()+"/"+j.Label); err == nil {
			state = "loaded"
		}
		out = append(out, j.Label+": "+state)
	}
	return out
}
