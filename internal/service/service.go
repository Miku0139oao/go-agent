// Package service installs and inspects the go-agent gateway as a per-user
// login service: a systemd --user unit on Linux, a LaunchAgent on macOS, and
// a Scheduled Task on Windows. It shells out to the platform service manager
// (systemctl, launchctl, schtasks) instead of linking platform SDKs, keeping
// the binary pure Go and CGO-free.
package service

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/config"
)

const (
	// Name identifies the service definition on every platform.
	Name = "go-agent-gateway"
	// Label is the launchd job label.
	Label = "com.go-agent.gateway"
	// SystemdUnit is the systemd --user unit filename.
	SystemdUnit = "go-agent.service"
	// WindowsTaskName is the Scheduled Task name.
	WindowsTaskName = "go-agent-gateway"
)

// CommandRunner runs one external command and returns its combined output.
// Managers call it for systemctl/launchctl/schtasks; tests substitute a fake.
type CommandRunner func(ctx context.Context, name string, args ...string) (string, error)

// Options configures a Manager. Empty fields fall back to the current
// process's executable, home directory and working directory. The directory
// overrides exist mainly for tests.
type Options struct {
	GOOS            string
	Executable      string
	Home            string
	WorkDir         string
	SystemdUnitDir  string
	LaunchAgentsDir string
	// StateDir holds the generated Windows task definition and launcher.
	StateDir string
	Run      CommandRunner
}

// Status describes the installed service.
type Status struct {
	Platform  string
	Installed bool
	Running   bool
	Path      string
	Detail    string
}

// Manager installs, removes and inspects the gateway service for one platform.
type Manager struct {
	goos         string
	exe          string
	home         string
	workDir      string
	systemdDir   string
	launchAgents string
	stateDir     string
	run          CommandRunner
}

// New builds a Manager. It never fails: missing values are filled from the
// environment, and Install/Status report platform problems.
func New(opts Options) *Manager {
	m := &Manager{
		goos:         opts.GOOS,
		exe:          opts.Executable,
		home:         opts.Home,
		workDir:      opts.WorkDir,
		systemdDir:   opts.SystemdUnitDir,
		launchAgents: opts.LaunchAgentsDir,
		stateDir:     opts.StateDir,
		run:          opts.Run,
	}
	if m.goos == "" {
		m.goos = runtime.GOOS
	}
	if m.exe == "" {
		if exe, err := os.Executable(); err == nil {
			m.exe = exe
		}
	}
	if m.home == "" {
		m.home = config.ResolveHomeDir()
	}
	if m.workDir == "" {
		if wd, err := os.Getwd(); err == nil {
			m.workDir = wd
		}
	}
	userHome, _ := os.UserHomeDir()
	if m.systemdDir == "" {
		m.systemdDir = defaultSystemdDir(userHome)
	}
	if m.launchAgents == "" {
		m.launchAgents = filepath.Join(userHome, "Library", "LaunchAgents")
	}
	if m.stateDir == "" {
		m.stateDir = filepath.Join(m.home, "service")
	}
	if m.run == nil {
		m.run = runCommand
	}
	return m
}

// Platform reports the target operating system.
func (m *Manager) Platform() string { return m.goos }

// Install writes the platform definition, registers it, and starts the
// gateway. It returns a short human-readable report.
func (m *Manager) Install(ctx context.Context) (string, error) {
	switch m.goos {
	case "linux":
		return m.installSystemd(ctx)
	case "darwin":
		return m.installLaunchd(ctx)
	case "windows":
		return m.installWindows(ctx)
	default:
		return "", fmt.Errorf("service: unsupported platform %q (supported: linux, darwin, windows)", m.goos)
	}
}

// Uninstall stops the gateway and removes the platform definition. It is
// idempotent: uninstalling when nothing is installed succeeds.
func (m *Manager) Uninstall(ctx context.Context) (string, error) {
	switch m.goos {
	case "linux":
		return m.uninstallSystemd(ctx)
	case "darwin":
		return m.uninstallLaunchd(ctx)
	case "windows":
		return m.uninstallWindows(ctx)
	default:
		return "", fmt.Errorf("service: unsupported platform %q (supported: linux, darwin, windows)", m.goos)
	}
}

// Status reports whether the service definition exists and the process runs.
func (m *Manager) Status(ctx context.Context) (Status, error) {
	switch m.goos {
	case "linux":
		return m.statusSystemd(ctx)
	case "darwin":
		return m.statusLaunchd(ctx)
	case "windows":
		return m.statusWindows(ctx)
	default:
		return Status{}, fmt.Errorf("service: unsupported platform %q (supported: linux, darwin, windows)", m.goos)
	}
}

// runCommand is the default CommandRunner.
func runCommand(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	line := strings.TrimSpace(name + " " + strings.Join(args, " "))
	if err != nil {
		if text != "" {
			return text, fmt.Errorf("%s: %w: %s", line, err, text)
		}
		return text, fmt.Errorf("%s: %w", line, err)
	}
	return text, nil
}

func defaultSystemdDir(userHome string) string {
	if dir := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); dir != "" {
		return filepath.Join(dir, "systemd", "user")
	}
	return filepath.Join(userHome, ".config", "systemd", "user")
}

// xmlEscape escapes text for an XML text node.
func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// valueOr returns "unknown" for an empty value.
func valueOr(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
