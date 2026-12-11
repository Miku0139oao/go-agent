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
	// DefaultName is the canonical service name. A custom --name derives the
	// platform identifiers from it (see the Manager helpers), while the
	// default keeps the historical identifiers below.
	DefaultName = "go-agent"
	// Name identifies the default service definition on Windows.
	Name = "go-agent-gateway"
	// Label is the default launchd job label.
	Label = "com.go-agent.gateway"
	// SystemdUnit is the default systemd --user unit filename.
	SystemdUnit = "go-agent.service"
	// WindowsTaskName is the default Scheduled Task name.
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
	// Name names the service definition; empty means DefaultName. The default
	// keeps the historical go-agent.service / com.go-agent.gateway /
	// go-agent-gateway identifiers; a custom name derives all three from it.
	Name string
	// Args is the command tail the service runs; empty means "gateway start".
	// `mcp serve`, for example, runs the guest MCP server as its own service.
	Args string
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
	name         string
	args         []string
	systemdDir   string
	launchAgents string
	stateDir     string
	run          CommandRunner
}

// New builds a Manager. It never fails: missing values are filled from the
// environment, and Install/Status report platform problems. A service name is
// sanitized to [a-z0-9.-] so it is safe to embed in unit/plist/task names.
func New(opts Options) *Manager {
	m := &Manager{
		goos:         opts.GOOS,
		exe:          opts.Executable,
		home:         opts.Home,
		workDir:      opts.WorkDir,
		name:         sanitizeServiceName(opts.Name),
		systemdDir:   opts.SystemdUnitDir,
		launchAgents: opts.LaunchAgentsDir,
		stateDir:     opts.StateDir,
		run:          opts.Run,
	}
	m.args = splitServiceArgs(opts.Args)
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

// splitServiceArgs parses Options.Args, defaulting to "gateway start". A
// malformed string (unterminated quote) falls back to whitespace splitting:
// New never fails, and the CLI validates with ParseArgs before calling it.
func splitServiceArgs(s string) []string {
	args, err := ParseArgs(s)
	if err != nil || len(args) == 0 {
		args = strings.Fields(s)
	}
	if len(args) == 0 {
		args = []string{"gateway", "start"}
	}
	return args
}

// ParseArgs splits a service argument string the way a shell would for the
// common cases: whitespace separates words, single quotes are literal, double
// quotes group (with \" and \\ escapes), and a backslash outside quotes
// escapes the next character. --args uses it so one argument may contain
// spaces (for example a prompt or path) without being split apart.
func ParseArgs(s string) ([]string, error) {
	var (
		args    []string
		current strings.Builder
		has     bool // true once any part of the token exists (even if empty)
		quote   rune // 0, '\'' or '"'
		escape  bool
	)
	flush := func() {
		if has {
			args = append(args, current.String())
			current.Reset()
			has = false
		}
	}
	for _, r := range s {
		switch quote {
		case '\'':
			if r == '\'' {
				quote = 0
			} else {
				current.WriteRune(r)
			}
			has = true
		case '"':
			switch {
			case escape:
				// Inside double quotes only \" and \\ are escapes; any other
				// backslash stays literal.
				if r != '"' && r != '\\' {
					current.WriteRune('\\')
				}
				current.WriteRune(r)
				escape = false
			case r == '"':
				quote = 0
			case r == '\\':
				escape = true
			default:
				current.WriteRune(r)
			}
			has = true
		default:
			switch {
			case escape:
				current.WriteRune(r)
				escape = false
				has = true
			case r == ' ' || r == '\t' || r == '\n' || r == '\r':
				flush()
			case r == '\'':
				quote = '\''
				has = true
			case r == '"':
				quote = '"'
				has = true
			case r == '\\':
				escape = true
				has = true
			default:
				current.WriteRune(r)
				has = true
			}
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated %c quote", quote)
	}
	if escape {
		return nil, fmt.Errorf("trailing backslash")
	}
	flush()
	return args, nil
}

// sanitizeServiceName reduces a user-supplied service name to the character
// set safe for unit, plist and Scheduled Task identifiers.
func sanitizeServiceName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return DefaultName
	}
	return out
}

// NormalizeServiceName applies the same sanitization New applies, so a CLI can
// decide whether a user-supplied name resolves to the default definition.
func NormalizeServiceName(name string) string { return sanitizeServiceName(name) }

// isDefaultName reports whether the historical default identifiers apply.
func (m *Manager) isDefaultName() bool { return m.name == "" || m.name == DefaultName }

// ServiceName reports the configured service name (default "go-agent").
func (m *Manager) ServiceName() string {
	if m.isDefaultName() {
		return DefaultName
	}
	return m.name
}

// systemdUnitName is the systemd --user unit filename for this service.
func (m *Manager) systemdUnitName() string {
	if m.isDefaultName() {
		return SystemdUnit
	}
	return m.name + ".service"
}

// launchdLabel is the launchd job label for this service.
func (m *Manager) launchdLabel() string {
	if m.isDefaultName() {
		return Label
	}
	return "com.go-agent." + m.name
}

// windowsTaskName is the Scheduled Task name for this service.
func (m *Manager) windowsTaskName() string {
	if m.isDefaultName() {
		return WindowsTaskName
	}
	return m.name
}

// commandArgs returns the command tail the service runs (default
// "gateway start").
func (m *Manager) commandArgs() []string { return m.args }

// description names the service in generated platform definitions.
func (m *Manager) description() string {
	if m.isDefaultName() {
		return "go-agent gateway (WhatsApp/Discord + cron)"
	}
	return "go-agent service (" + m.name + ")"
}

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
