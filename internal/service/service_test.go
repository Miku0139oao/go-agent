package service

import (
	"context"
	"encoding/binary"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"
)

// fakeRunner records every command and optionally replies by command.
type fakeRunner struct {
	mu    sync.Mutex
	calls []string
	reply func(name string, args []string) (string, error)
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	reply := f.reply
	f.mu.Unlock()
	if reply != nil {
		return reply(name, args)
	}
	return "", nil
}

func (f *fakeRunner) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeRunner) hasCall(substr string) bool {
	for _, call := range f.snapshot() {
		if strings.Contains(call, substr) {
			return true
		}
	}
	return false
}

func testManager(t *testing.T, goos string, run CommandRunner) *Manager {
	t.Helper()
	dir := t.TempDir()
	return New(Options{
		GOOS:            goos,
		Executable:      filepath.Join(dir, "bin", "go-agent"),
		Home:            filepath.Join(dir, "home"),
		WorkDir:         filepath.Join(dir, "work"),
		SystemdUnitDir:  filepath.Join(dir, "systemd"),
		LaunchAgentsDir: filepath.Join(dir, "LaunchAgents"),
		StateDir:        filepath.Join(dir, "service"),
		Run:             run,
	})
}

func TestSystemdUnitQuotesPaths(t *testing.T) {
	m := testManager(t, "linux", (&fakeRunner{}).run)
	m.exe = "/opt/go agent/go-agent"
	m.home = "/home/Ada Lovelace/.go-agent"
	m.workDir = "/srv/my work"
	unit := m.systemdUnit()
	for _, want := range []string{
		`ExecStart="/opt/go agent/go-agent" gateway start`,
		`WorkingDirectory="/srv/my work"`,
		`Environment="GO_AGENT_HOME=/home/Ada Lovelace/.go-agent"`,
		"Restart=on-failure",
		"TimeoutStopSec=60",
		"WantedBy=default.target",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit)
		}
	}
}

func TestSystemdInstallStatusUninstall(t *testing.T) {
	run := &fakeRunner{}
	m := testManager(t, "linux", run.run)
	ctx := context.Background()

	report, err := m.Install(ctx)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !strings.Contains(report, SystemdUnit) {
		t.Fatalf("report = %q", report)
	}
	data, err := os.ReadFile(m.systemdUnitPath())
	if err != nil {
		t.Fatalf("unit not written: %v", err)
	}
	if !strings.Contains(string(data), "gateway start") {
		t.Fatalf("unit = %q", data)
	}
	if !run.hasCall("systemctl --user daemon-reload") || !run.hasCall("systemctl --user enable --now "+SystemdUnit) {
		t.Fatalf("calls = %q", run.snapshot())
	}

	run.reply = func(name string, args []string) (string, error) {
		if name == "systemctl" && len(args) >= 2 {
			switch args[1] {
			case "is-active":
				return "active\n", nil
			case "is-enabled":
				return "enabled\n", nil
			}
		}
		return "", nil
	}
	st, err := m.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Installed || !st.Running || st.Platform != "linux" ||
		!strings.Contains(st.Detail, "is-active=active") || !strings.Contains(st.Detail, "is-enabled=enabled") {
		t.Fatalf("status = %+v", st)
	}

	if _, err := m.Uninstall(ctx); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Stat(m.systemdUnitPath()); !os.IsNotExist(err) {
		t.Fatalf("unit still present: %v", err)
	}
	if !run.hasCall("systemctl --user disable --now " + SystemdUnit) {
		t.Fatalf("calls = %q", run.snapshot())
	}
	if _, err := m.Uninstall(ctx); err != nil {
		t.Fatalf("second Uninstall: %v", err)
	}
}

func TestLaunchdPlistAndCommands(t *testing.T) {
	run := &fakeRunner{}
	m := testManager(t, "darwin", run.run)
	m.exe = "/Applications/Go Agent.app/Contents/MacOS/go-agent"
	plist := m.launchdPlist()

	var doc struct{ XMLName xml.Name }
	if err := xml.Unmarshal([]byte(plist), &doc); err != nil {
		t.Fatalf("plist is not valid XML: %v", err)
	}
	if doc.XMLName.Local != "plist" {
		t.Fatalf("root element = %q", doc.XMLName.Local)
	}
	for _, want := range []string{
		"<string>" + Label + "</string>",
		"<string>/Applications/Go Agent.app/Contents/MacOS/go-agent</string>",
		"<key>KeepAlive</key>",
		"<key>SuccessfulExit</key>",
		"<false/>",
		"<key>GO_AGENT_HOME</key>",
		"<key>RunAtLoad</key>",
	} {
		if !strings.Contains(plist, want) {
			t.Fatalf("plist missing %q:\n%s", want, plist)
		}
	}

	if _, err := m.Install(context.Background()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, err := os.Stat(m.launchdPlistPath()); err != nil {
		t.Fatalf("plist not written: %v", err)
	}
	if !run.hasCall("launchctl load -w " + m.launchdPlistPath()) {
		t.Fatalf("calls = %q", run.snapshot())
	}

	run.reply = func(name string, args []string) (string, error) {
		if name == "launchctl" && len(args) == 2 && args[0] == "list" {
			return "{\n\t\"Label\" = \"" + Label + "\";\n\t\"PID\" = 4321;\n\t\"LastExitStatus\" = 0;\n};\n", nil
		}
		return "", nil
	}
	st, err := m.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Installed || !st.Running || st.Platform != "darwin" || !strings.Contains(st.Detail, "pid 4321") {
		t.Fatalf("status = %+v", st)
	}

	if _, err := m.Uninstall(context.Background()); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Stat(m.launchdPlistPath()); !os.IsNotExist(err) {
		t.Fatalf("plist still present: %v", err)
	}
}

func TestLaunchdPIDParsing(t *testing.T) {
	cases := []struct {
		out  string
		want int
	}{
		{"{\n\t\"Label\" = \"x\";\n\t\"PID\" = 4321;\n};", 4321},
		{"{\n\t\"Label\" = \"x\";\n\t\"PID\" = \"-\";\n};", 0},
		{"{\n\t\"Label\" = \"x\";\n};", 0},
		{"", 0},
	}
	for _, tc := range cases {
		if got := launchdPID(tc.out); got != tc.want {
			t.Fatalf("launchdPID(%q) = %d, want %d", tc.out, got, tc.want)
		}
	}
}

func TestWindowsDefinition(t *testing.T) {
	run := &fakeRunner{}
	m := testManager(t, "windows", run.run)
	m.home = `C:\Users\Ada\AppData\Local\go-agent`
	m.exe = `C:\Program Files\go-agent\go-agent.exe`
	m.workDir = `C:\work dir`

	cmdText := m.windowsCmd()
	for _, want := range []string{
		`set "GO_AGENT_HOME=C:\Users\Ada\AppData\Local\go-agent"`,
		`cd /d "C:\work dir"`,
		`"C:\Program Files\go-agent\go-agent.exe" gateway start`,
	} {
		if !strings.Contains(cmdText, want) {
			t.Fatalf("launcher missing %q:\n%s", want, cmdText)
		}
	}

	xmlText := strings.Replace(m.windowsTaskXML(m.windowsCmdPath()), `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
	var task struct {
		XMLName  xml.Name
		Triggers struct {
			Logon struct {
				Enabled bool `xml:"Enabled"`
			} `xml:"LogonTrigger"`
		} `xml:"Triggers"`
		Settings struct {
			ExecutionTimeLimit string `xml:"ExecutionTimeLimit"`
			RestartOnFailure   struct {
				Interval string `xml:"Interval"`
				Count    int    `xml:"Count"`
			} `xml:"RestartOnFailure"`
		} `xml:"Settings"`
		Actions struct {
			Exec struct {
				Command          string `xml:"Command"`
				Arguments        string `xml:"Arguments"`
				WorkingDirectory string `xml:"WorkingDirectory"`
			} `xml:"Exec"`
		} `xml:"Actions"`
	}
	if err := xml.Unmarshal([]byte(xmlText), &task); err != nil {
		t.Fatalf("task XML invalid: %v\n%s", err, xmlText)
	}
	if task.XMLName.Local != "Task" || !task.Triggers.Logon.Enabled {
		t.Fatalf("task triggers = %+v", task.Triggers)
	}
	if task.Settings.ExecutionTimeLimit != "PT0S" || task.Settings.RestartOnFailure.Count != 3 ||
		task.Settings.RestartOnFailure.Interval != "PT1M" {
		t.Fatalf("task settings = %+v", task.Settings)
	}
	if task.Actions.Exec.Command != `C:\Windows\System32\cmd.exe` ||
		task.Actions.Exec.WorkingDirectory != `C:\work dir` ||
		task.Actions.Exec.Arguments != `/d /s /c ""`+m.windowsCmdPath()+`""` {
		t.Fatalf("task action = %+v", task.Actions.Exec)
	}
}

func TestWindowsBatchEscapesPercent(t *testing.T) {
	m := testManager(t, "windows", (&fakeRunner{}).run)
	m.home = `C:\Users\%USERNAME%\go-agent`
	if got := m.windowsCmd(); !strings.Contains(got, `GO_AGENT_HOME=C:\Users\%%USERNAME%%\go-agent`) {
		t.Fatalf("launcher = %s", got)
	}
}

func TestWindowsInstallStatusUninstall(t *testing.T) {
	run := &fakeRunner{}
	m := testManager(t, "windows", run.run)
	ctx := context.Background()

	report, err := m.Install(ctx)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !strings.Contains(report, WindowsTaskName) {
		t.Fatalf("report = %q", report)
	}
	if !run.hasCall("schtasks /Create /XML " + m.windowsXMLPath() + " /TN " + WindowsTaskName + " /F") {
		t.Fatalf("calls = %q", run.snapshot())
	}
	if !run.hasCall("schtasks /Run /TN " + WindowsTaskName) {
		t.Fatalf("calls = %q", run.snapshot())
	}

	raw, err := os.ReadFile(m.windowsXMLPath())
	if err != nil {
		t.Fatalf("task XML not written: %v", err)
	}
	if len(raw) < 2 || raw[0] != 0xFF || raw[1] != 0xFE {
		t.Fatalf("task XML missing UTF-16 BOM: % x", raw[:min(4, len(raw))])
	}
	units := make([]uint16, 0, (len(raw)-2)/2)
	for i := 2; i+1 < len(raw); i += 2 {
		units = append(units, binary.LittleEndian.Uint16(raw[i:i+2]))
	}
	decoded := string(utf16.Decode(units))
	if !strings.HasPrefix(decoded, `<?xml version="1.0" encoding="UTF-16"?>`) || !strings.Contains(decoded, "<Task ") {
		t.Fatalf("decoded task XML = %q", decoded)
	}
	if !strings.Contains(decoded, "\r\n") {
		t.Fatal("task XML lacks CRLF line endings")
	}

	run.reply = func(name string, args []string) (string, error) {
		switch {
		case name == "schtasks" && len(args) >= 1 && args[0] == "/Query":
			return "", nil
		case name == "powershell.exe":
			return "Running\r\n", nil
		}
		return "", nil
	}
	st, err := m.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Installed || !st.Running || st.Platform != "windows" || !strings.Contains(st.Detail, "Running") {
		t.Fatalf("status = %+v", st)
	}

	if _, err := m.Uninstall(ctx); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if !run.hasCall("schtasks /Delete /TN " + WindowsTaskName + " /F") {
		t.Fatalf("calls = %q", run.snapshot())
	}
	for _, path := range []string{m.windowsXMLPath(), m.windowsCmdPath()} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s still present: %v", path, err)
		}
	}
}

func TestWindowsUninstallWhenNotRegistered(t *testing.T) {
	run := &fakeRunner{
		reply: func(string, []string) (string, error) {
			return "", os.ErrNotExist
		},
	}
	m := testManager(t, "windows", run.run)
	if _, err := m.Uninstall(context.Background()); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if run.hasCall("schtasks /Delete") {
		t.Fatalf("deleted an unregistered task: %q", run.snapshot())
	}
}

func TestSystemdStatusWithoutSystemd(t *testing.T) {
	run := &fakeRunner{
		reply: func(string, []string) (string, error) {
			return "", os.ErrNotExist
		},
	}
	m := testManager(t, "linux", run.run)
	st, err := m.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Installed || st.Running || !strings.Contains(st.Detail, "unknown") {
		t.Fatalf("status = %+v", st)
	}
}

func TestUnsupportedPlatform(t *testing.T) {
	m := testManager(t, "plan9", (&fakeRunner{}).run)
	if _, err := m.Install(context.Background()); err == nil {
		t.Fatal("Install on plan9 succeeded")
	}
	if _, err := m.Uninstall(context.Background()); err == nil {
		t.Fatal("Uninstall on plan9 succeeded")
	}
	if _, err := m.Status(context.Background()); err == nil {
		t.Fatal("Status on plan9 succeeded")
	}
}

func TestRunCommandReportsOutput(t *testing.T) {
	_, err := runCommand(context.Background(), "go-agent-definitely-missing-binary")
	if err == nil || !strings.Contains(err.Error(), "go-agent-definitely-missing-binary") {
		t.Fatalf("err = %v", err)
	}
}

func TestDefaultServiceIdentifiersUnchanged(t *testing.T) {
	m := testManager(t, "linux", (&fakeRunner{}).run)
	if got := m.ServiceName(); got != DefaultName {
		t.Fatalf("ServiceName = %q, want %q", got, DefaultName)
	}
	if got := m.systemdUnitName(); got != SystemdUnit {
		t.Fatalf("systemdUnitName = %q, want %q", got, SystemdUnit)
	}
	if got := m.launchdLabel(); got != Label {
		t.Fatalf("launchdLabel = %q, want %q", got, Label)
	}
	if got := m.windowsTaskName(); got != WindowsTaskName {
		t.Fatalf("windowsTaskName = %q, want %q", got, WindowsTaskName)
	}
	if got := strings.Join(m.commandArgs(), " "); got != "gateway start" {
		t.Fatalf("commandArgs = %q, want %q", got, "gateway start")
	}
}

func TestCustomServiceNameAndArgs(t *testing.T) {
	dir := t.TempDir()
	m := New(Options{
		GOOS:            "linux",
		Name:            "Go Agent MCP!",
		Args:            "mcp serve",
		Executable:      filepath.Join(dir, "bin", "go-agent"),
		Home:            filepath.Join(dir, "home"),
		WorkDir:         filepath.Join(dir, "work"),
		SystemdUnitDir:  filepath.Join(dir, "systemd"),
		LaunchAgentsDir: filepath.Join(dir, "LaunchAgents"),
		StateDir:        filepath.Join(dir, "service"),
		Run:             (&fakeRunner{}).run,
	})
	if got := m.ServiceName(); got != "go-agent-mcp" {
		t.Fatalf("ServiceName = %q, want go-agent-mcp", got)
	}
	if got := m.systemdUnitName(); got != "go-agent-mcp.service" {
		t.Fatalf("systemdUnitName = %q", got)
	}
	if got := m.launchdLabel(); got != "com.go-agent.go-agent-mcp" {
		t.Fatalf("launchdLabel = %q", got)
	}
	if got := m.windowsTaskName(); got != "go-agent-mcp" {
		t.Fatalf("windowsTaskName = %q", got)
	}
	if got := strings.Join(m.commandArgs(), " "); got != "mcp serve" {
		t.Fatalf("commandArgs = %q", got)
	}
	unit := m.systemdUnit()
	if !strings.Contains(unit, "mcp serve") || strings.Contains(unit, "gateway start") {
		t.Fatalf("unit does not run the configured args:\n%s", unit)
	}
	if want := filepath.Join(m.systemdDir, "go-agent-mcp.service"); m.systemdUnitPath() != want {
		t.Fatalf("systemdUnitPath = %q, want %q", m.systemdUnitPath(), want)
	}

	// A name that sanitizes to nothing falls back to the historical default.
	fallback := New(Options{GOOS: "linux", Name: "!!!", Args: "mcp serve"})
	if got := fallback.ServiceName(); got != DefaultName {
		t.Fatalf("fallback ServiceName = %q, want %q", got, DefaultName)
	}
	if got := fallback.systemdUnitName(); got != SystemdUnit {
		t.Fatalf("fallback systemd unit = %q, want %q", got, SystemdUnit)
	}
}

func TestParseArgs(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"   ", nil},
		{"mcp serve", []string{"mcp", "serve"}},
		{`mcp serve --prompt 'a b'`, []string{"mcp", "serve", "--prompt", "a b"}},
		{`x "quoted \"inner\" tail"`, []string{"x", `quoted "inner" tail`}},
		{`a\ b`, []string{"a b"}},
		{`'' ""`, []string{"", ""}},
		{`100% $HOME`, []string{"100%", "$HOME"}},
		{`say "back\\slash"`, []string{"say", `back\slash`}},
		{`say "back\slash"`, []string{"say", `back\slash`}},
		{`mixed 'one two'three`, []string{"mixed", "one twothree"}},
	}
	for _, tc := range cases {
		got, err := ParseArgs(tc.in)
		if err != nil {
			t.Fatalf("ParseArgs(%q): %v", tc.in, err)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("ParseArgs(%q) = %q, want %q", tc.in, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("ParseArgs(%q)[%d] = %q, want %q", tc.in, i, got[i], tc.want[i])
			}
		}
	}
	for _, bad := range []string{`'oops`, `"oops`, `trailing\`} {
		if _, err := ParseArgs(bad); err == nil {
			t.Fatalf("ParseArgs(%q) accepted a malformed string", bad)
		}
	}
}

func TestSystemdExecArg(t *testing.T) {
	cases := map[string]string{
		"gateway":    "gateway",
		"100%":       "100%%",
		"$HOME":      "$$HOME",
		"a b":        `"a b"`,
		`say "hi"`:   `"say \"hi\""`,
		`back\slash`: `"back\\slash"`,
		"":           `""`,
		"a;b":        `"a;b"`,
		"tab\there":  `"tab\there"`,
	}
	for in, want := range cases {
		if got := systemdExecArg(in); got != want {
			t.Fatalf("systemdExecArg(%q) = %q, want %q", in, got, want)
		}
	}

	// The default unit must stay byte-identical for the default args.
	m := testManager(t, "linux", (&fakeRunner{}).run)
	unit := m.systemdUnit()
	if !strings.Contains(unit, "ExecStart="+systemdExecArg(m.exe)+" gateway start\n") {
		t.Fatalf("default unit ExecStart changed:\n%s", unit)
	}
}

func TestWindowsArg(t *testing.T) {
	cases := map[string]string{
		"gateway": "gateway",
		"100%":    "100%%",
		"a b":     `"a b"`,
		`a"b`:     `"a\"b"`,
		"a&b":     `"a&b"`,
		`dir\`:    `dir\`,
		`x y\`:    `"x y\\"`,
		`x\ y`:    `"x\ y"`,
		"":        `""`,
	}
	for in, want := range cases {
		if got := windowsArg(in); got != want {
			t.Fatalf("windowsArg(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWindowsCmdQuotesEachArg(t *testing.T) {
	dir := t.TempDir()
	m := New(Options{
		GOOS:       "windows",
		Args:       `mcp serve --greeting "hello world" --pct 50%`,
		Executable: `C:\Program Files\go-agent\go-agent.exe`,
		Home:       filepath.Join(dir, "home"),
		WorkDir:    filepath.Join(dir, "work"),
		StateDir:   filepath.Join(dir, "service"),
		Run:        (&fakeRunner{}).run,
	})
	cmd := m.windowsCmd()
	wantLine := `"C:\Program Files\go-agent\go-agent.exe" mcp serve --greeting "hello world" --pct 50%%` + "\r\n"
	if !strings.Contains(cmd, wantLine) {
		t.Fatalf("windowsCmd does not quote the args:\n%s\nwant line: %s", cmd, wantLine)
	}
}

func TestWindowsLaunchRejectsUnsafeArgs(t *testing.T) {
	dir := t.TempDir()
	base := func(args string) *Manager {
		return New(Options{
			GOOS:       "windows",
			Args:       args,
			Executable: filepath.Join(dir, "go-agent.exe"),
			Home:       filepath.Join(dir, "home"),
			WorkDir:    filepath.Join(dir, "work"),
			StateDir:   filepath.Join(dir, "service"),
			Run:        (&fakeRunner{}).run,
		})
	}
	if err := base(`mcp serve`).windowsLaunchError(); err != nil {
		t.Fatalf("plain args refused: %v", err)
	}
	if err := base(`mcp serve --x 'say "hi"'`).windowsLaunchError(); err == nil {
		t.Fatal("an argument with a double quote was accepted")
	}
	if err := base("mcp serve --x 'line1\nline2'").windowsLaunchError(); err == nil {
		t.Fatal("an argument with a newline was accepted")
	}

	// The launcher disables delayed expansion so `!` stays literal.
	cmd := base(`mcp serve`).windowsCmd()
	if !strings.Contains(cmd, "setlocal DisableDelayedExpansion") {
		t.Fatalf("launcher does not disable delayed expansion:\n%s", cmd)
	}
}
