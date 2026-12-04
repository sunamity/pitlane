package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"
)

// Auto-start of `pitlane agent`: a LaunchAgent on macOS, a systemd unit on Linux (a system unit
// when run as root, else a user unit).

const launchdLabel = "dev.pitlane.agent"

var plistTmpl = template.Must(template.New("plist").Funcs(template.FuncMap{"xml": xmlEscape}).Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{xml .Label}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{xml .Binary}}</string>
		<string>agent</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ProcessType</key>
	<string>Background</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>{{xml .Path}}</string>
	</dict>
	<key>StandardOutPath</key>
	<string>{{xml .Log}}</string>
	<key>StandardErrorPath</key>
	<string>{{xml .Log}}</string>
</dict>
</plist>
`))

var unitTmpl = template.Must(template.New("unit").Funcs(template.FuncMap{"q": systemdQuote}).Parse(`[Unit]
Description=Pitlane machine agent
Wants=network-online.target
After=network-online.target docker.service

[Service]
Type=simple
ExecStart={{q .Binary}} agent
Environment={{q (print "HOME=" .Home)}}
{{- if .User}}
User={{.User}}
{{- end}}
Restart=always
RestartSec=5

[Install]
WantedBy={{.WantedBy}}
`))

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xmlEscapeTo(&b, s)
	return b.String()
}

func xmlEscapeTo(b *bytes.Buffer, s string) error {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	_, err := b.WriteString(r.Replace(s))
	return err
}

// systemdQuote quotes one word for ExecStart/Environment (and escapes % specifiers).
func systemdQuote(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(s)
	return `"` + s + `"`
}

type serviceSpec struct {
	Label, Binary, Log, Home, User, WantedBy, Path string
}

// launchdPath is the agent's PATH under launchd, which otherwise gives a LaunchAgent only
// /usr/bin:/bin:/usr/sbin:/sbin: Homebrew's (Apple silicon, then Intel) and the system's
// directories, where the docker CLI and its credential helpers are, then pitlane's own.
const launchdPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

// LaunchdPlist renders the LaunchAgent for binary.
func LaunchdPlist(binary, home string) string {
	path := launchdPath
	if dir := filepath.Dir(binary); !slices.Contains(strings.Split(path, ":"), dir) {
		path += ":" + dir
	}
	var b bytes.Buffer
	_ = plistTmpl.Execute(&b, serviceSpec{Label: launchdLabel, Binary: binary, Path: path,
		Log: filepath.Join(home, "Library", "Logs", "pitlane-agent.log")})
	return b.String()
}

// SystemdUnit renders the agent unit; system units are installed by root and run with root's HOME.
func SystemdUnit(binary, home string, system bool) string {
	s := serviceSpec{Binary: binary, Home: home, WantedBy: "default.target"}
	if system {
		s.WantedBy = "multi-user.target"
	}
	var b bytes.Buffer
	_ = unitTmpl.Execute(&b, s)
	return b.String()
}

// service describes where the auto-start file of this host lives and how to (un)load it.
type service struct {
	path     string
	content  string
	install  [][]string
	remove   [][]string
	describe string
}

func (a *App) agentService(binary string) (service, error) {
	home := a.Env.Home
	switch a.GOOS {
	case "darwin":
		p := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
		dom := "gui/" + strconv.Itoa(a.UID)
		return service{
			path: p, content: LaunchdPlist(binary, home),
			install:  [][]string{{"launchctl", "bootout", dom + "/" + launchdLabel}, {"launchctl", "bootstrap", dom, p}},
			remove:   [][]string{{"launchctl", "bootout", dom + "/" + launchdLabel}},
			describe: "LaunchAgent " + p + " (log: ~/Library/Logs/pitlane-agent.log)",
		}, nil
	case "linux":
		if a.UID == 0 {
			p := filepath.Join(a.SystemUnitDir, "pitlane-agent.service")
			return service{
				path: p, content: SystemdUnit(binary, home, true),
				install:  [][]string{{"systemctl", "daemon-reload"}, {"systemctl", "enable", "--now", "pitlane-agent.service"}, {"systemctl", "restart", "pitlane-agent.service"}},
				remove:   [][]string{{"systemctl", "disable", "--now", "pitlane-agent.service"}, {"systemctl", "daemon-reload"}},
				describe: "systemd unit " + p + " (logs: journalctl -u pitlane-agent)",
			}, nil
		}
		p := filepath.Join(home, ".config", "systemd", "user", "pitlane-agent.service")
		return service{
			path: p, content: SystemdUnit(binary, home, false),
			install:  [][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", "--now", "pitlane-agent.service"}, {"systemctl", "--user", "restart", "pitlane-agent.service"}},
			remove:   [][]string{{"systemctl", "--user", "disable", "--now", "pitlane-agent.service"}, {"systemctl", "--user", "daemon-reload"}},
			describe: "systemd user unit " + p + " (logs: journalctl --user -u pitlane-agent; to run without a login session: loginctl enable-linger $USER)",
		}, nil
	}
	return service{}, fmt.Errorf("auto-start is not supported on %s: run `pitlane agent` yourself", a.GOOS)
}

func (a *App) installService(ctx context.Context, binary string) (service, error) {
	s, err := a.agentService(binary)
	if err != nil {
		return s, err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return s, err
	}
	if err := os.WriteFile(s.path, []byte(s.content), 0o644); err != nil {
		return s, err
	}
	for i, cmd := range s.install {
		out, err := a.System(ctx, cmd[0], cmd[1:]...)
		if err != nil && !(a.GOOS == "darwin" && i == 0) { // bootout fails when nothing is loaded
			return s, fmt.Errorf("%s: %v: %s", strings.Join(cmd, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return s, nil
}

// removeService stops and deletes the auto-start file if there is one. It reports whether it found one.
func (a *App) removeService(ctx context.Context) (bool, error) {
	s, err := a.agentService("")
	if err != nil {
		return false, nil
	}
	if _, err := os.Stat(s.path); err != nil {
		return false, nil
	}
	for _, cmd := range s.remove[:1] {
		_, _ = a.System(ctx, cmd[0], cmd[1:]...) // may already be stopped
	}
	if err := os.Remove(s.path); err != nil {
		return true, err
	}
	for _, cmd := range s.remove[1:] {
		_, _ = a.System(ctx, cmd[0], cmd[1:]...)
	}
	return true, nil
}
