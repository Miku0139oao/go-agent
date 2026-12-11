package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// launchdPlistPath is the LaunchAgent definition inside ~/Library/LaunchAgents.
func (m *Manager) launchdPlistPath() string {
	return filepath.Join(m.launchAgents, m.launchdLabel()+".plist")
}

// launchdArgsXML renders the ProgramArguments entries after the executable.
func (m *Manager) launchdArgsXML() string {
	var b strings.Builder
	for _, arg := range m.commandArgs() {
		b.WriteString("\t\t<string>" + xmlEscape(arg) + "</string>\n")
	}
	return b.String()
}

// launchdPlist renders the LaunchAgent. KeepAlive.SuccessfulExit=false
// restarts the gateway after a crash or a non-zero exit but leaves a clean
// shutdown alone.
func (m *Manager) launchdPlist() string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + xmlEscape(m.launchdLabel()) + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + xmlEscape(m.exe) + `</string>
` + m.launchdArgsXML() + `	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>GO_AGENT_HOME</key>
		<string>` + xmlEscape(m.home) + `</string>
	</dict>
	<key>WorkingDirectory</key>
	<string>` + xmlEscape(m.workDir) + `</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
</dict>
</plist>
`
}

func (m *Manager) installLaunchd(ctx context.Context) (string, error) {
	if err := os.MkdirAll(m.launchAgents, 0o755); err != nil {
		return "", fmt.Errorf("service: create %s: %w", m.launchAgents, err)
	}
	plistPath := m.launchdPlistPath()
	if err := os.WriteFile(plistPath, []byte(m.launchdPlist()), 0o644); err != nil {
		return "", fmt.Errorf("service: write %s: %w", plistPath, err)
	}
	// Unload a previous copy so `load` replaces it; failing when nothing is
	// loaded yet is expected.
	_, _ = m.run(ctx, "launchctl", "unload", "-w", plistPath)
	if _, err := m.run(ctx, "launchctl", "load", "-w", plistPath); err != nil {
		return "", fmt.Errorf("service: launchctl load %s: %w", plistPath, err)
	}
	return fmt.Sprintf("installed and loaded %s\n  plist: %s\n  logs: log stream --predicate 'process == \"go-agent\"'\n",
		m.launchdLabel(), plistPath), nil
}

func (m *Manager) uninstallLaunchd(ctx context.Context) (string, error) {
	plistPath := m.launchdPlistPath()
	_, _ = m.run(ctx, "launchctl", "unload", "-w", plistPath)
	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("service: remove %s: %w", plistPath, err)
	}
	return fmt.Sprintf("removed %s\n", plistPath), nil
}

func (m *Manager) statusLaunchd(ctx context.Context) (Status, error) {
	st := Status{Platform: "darwin", Path: m.launchdPlistPath()}
	if _, err := os.Stat(st.Path); err == nil {
		st.Installed = true
	}
	out, err := m.run(ctx, "launchctl", "list", m.launchdLabel())
	if err != nil {
		st.Detail = "launchd: job not loaded"
		return st, nil
	}
	st.Installed = true
	pid := launchdPID(out)
	st.Running = pid > 0
	if pid > 0 {
		st.Detail = fmt.Sprintf("launchd: loaded, pid %d", pid)
	} else {
		st.Detail = "launchd: loaded, not running"
	}
	return st, nil
}

// launchdPID extracts the PID from `launchctl list <label>` output, or 0 when
// the job is loaded but not running.
func launchdPID(out string) int {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, `"PID" = `) {
			continue
		}
		value := strings.TrimSuffix(strings.TrimPrefix(line, `"PID" = `), ";")
		if pid, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
			return pid
		}
	}
	return 0
}
