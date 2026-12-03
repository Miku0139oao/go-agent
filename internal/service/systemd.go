package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// systemdUnitPath is the unit file inside the systemd --user configuration
// directory.
func (m *Manager) systemdUnitPath() string {
	return filepath.Join(m.systemdDir, SystemdUnit)
}

// systemdUnit renders the --user unit. Restart=on-failure gives crash
// recovery. TimeoutStopSec=60 leaves headroom over the gateway's single
// 45-second shutdown budget (router drain, scheduler, webhook, profile
// close, store close), so systemd never SIGKILLs a graceful shutdown.
func (m *Manager) systemdUnit() string {
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=go-agent gateway (WhatsApp/Discord + cron)\n")
	b.WriteString("After=network-online.target\n")
	b.WriteString("Wants=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	fmt.Fprintf(&b, "ExecStart=%s gateway start\n", systemdQuote(m.exe))
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", systemdQuote(m.workDir))
	fmt.Fprintf(&b, "Environment=%s\n", systemdQuote("GO_AGENT_HOME="+m.home))
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=5\n")
	b.WriteString("TimeoutStopSec=60\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return b.String()
}

// systemdQuote quotes a unit value when it contains whitespace or characters
// systemd treats specially.
func systemdQuote(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\"'\\") {
		return s
	}
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
	return `"` + escaped + `"`
}

func (m *Manager) installSystemd(ctx context.Context) (string, error) {
	if err := os.MkdirAll(m.systemdDir, 0o755); err != nil {
		return "", fmt.Errorf("service: create %s: %w", m.systemdDir, err)
	}
	unitPath := m.systemdUnitPath()
	if err := os.WriteFile(unitPath, []byte(m.systemdUnit()), 0o644); err != nil {
		return "", fmt.Errorf("service: write %s: %w", unitPath, err)
	}
	if _, err := m.run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
		return "", fmt.Errorf("service: reload systemd: %w", err)
	}
	if _, err := m.run(ctx, "systemctl", "--user", "enable", "--now", SystemdUnit); err != nil {
		return "", fmt.Errorf("service: enable %s: %w\n"+
			"  (a per-user systemd session is required; on headless machines run `loginctl enable-linger $USER` once)", SystemdUnit, err)
	}
	return fmt.Sprintf("installed and started %s\n  unit: %s\n  logs: journalctl --user -u %s -f\n",
		SystemdUnit, unitPath, SystemdUnit), nil
}

func (m *Manager) uninstallSystemd(ctx context.Context) (string, error) {
	unitPath := m.systemdUnitPath()
	var notes []string
	if _, err := os.Stat(unitPath); err == nil {
		if _, err := m.run(ctx, "systemctl", "--user", "disable", "--now", SystemdUnit); err != nil {
			notes = append(notes, fmt.Sprintf("systemctl disable failed: %v", err))
		}
	}
	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("service: remove %s: %w", unitPath, err)
	}
	_, _ = m.run(ctx, "systemctl", "--user", "daemon-reload")
	report := fmt.Sprintf("removed %s\n", unitPath)
	for _, note := range notes {
		report += "  warning: " + note + "\n"
	}
	return report, nil
}

func (m *Manager) statusSystemd(ctx context.Context) (Status, error) {
	st := Status{Platform: "linux", Path: m.systemdUnitPath()}
	if _, err := os.Stat(st.Path); err == nil {
		st.Installed = true
	}
	active, _ := m.run(ctx, "systemctl", "--user", "is-active", SystemdUnit)
	enabled, _ := m.run(ctx, "systemctl", "--user", "is-enabled", SystemdUnit)
	active = strings.TrimSpace(active)
	enabled = strings.TrimSpace(enabled)
	st.Running = active == "active"
	st.Detail = fmt.Sprintf("systemd: is-active=%s, is-enabled=%s",
		valueOr(active, "unknown"), valueOr(enabled, "unknown"))
	return st, nil
}
