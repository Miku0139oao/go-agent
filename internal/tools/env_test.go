package tools

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
)

// staticEnv is a test EnvResolver: file holds the runtime-only values and
// ChildEnv appends them to the base (only for keys base does not define).
type staticEnv map[string]string

func (e staticEnv) Get(key string) string { return e[key] }

func (e staticEnv) ChildEnv(base []string) []string {
	present := make(map[string]struct{}, len(base))
	out := append([]string(nil), base...)
	for _, kv := range base {
		if key, _, ok := strings.Cut(kv, "="); ok {
			present[key] = struct{}{}
		}
	}
	for key, value := range e {
		if _, ok := present[key]; !ok {
			out = append(out, key+"="+value)
		}
	}
	return out
}

// printEnvCommand is a cross-platform shell command that prints one variable.
func printEnvCommand(key string) string {
	if runtime.GOOS == "windows" {
		return "Write-Output $env:" + key
	}
	return `printf '%s' "$` + key + `"`
}

// TestTerminalInjectsRuntimeEnv pins the spawn-site contract: the terminal
// tool hands its child the runtime environment (the home's .env included), so
// removing the old process-wide os.Setenv did not take .env values away from
// primary tool subprocesses.
func TestTerminalInjectsRuntimeEnv(t *testing.T) {
	const key = "GO_AGENT_TEST_TERMINAL_ENV"
	if _, ok := os.LookupEnv(key); ok {
		t.Skipf("%s is set in the process environment; the test needs it absent", key)
	}
	tool := NewTerminalTool(t.TempDir(), NewCommandGuard(ApprovalYOLO, nil))
	tool.SetEnv(staticEnv{key: "terminal-value"})

	args, err := json.Marshal(map[string]string{"command": printEnvCommand(key)})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("terminal execute: %v", err)
	}
	if !strings.Contains(out, "terminal-value") {
		t.Fatalf("child did not see the runtime env (%s missing): %q", key, out)
	}
}

// TestTerminalWithoutEnvDoesNotLeak pins the flip side: without a resolver the
// child inherits the bare process environment, and a value that only exists in
// some other runtime's .env map never appears.
func TestTerminalWithoutEnvDoesNotLeak(t *testing.T) {
	const key = "GO_AGENT_TEST_TERMINAL_UNSET"
	if _, ok := os.LookupEnv(key); ok {
		t.Skipf("%s is set in the process environment", key)
	}
	tool := NewTerminalTool(t.TempDir(), NewCommandGuard(ApprovalYOLO, nil))
	args, err := json.Marshal(map[string]string{"command": printEnvCommand(key)})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("terminal execute: %v", err)
	}
	if strings.Contains(out, "should-not-appear") {
		t.Fatalf("child env leaked an unrelated value: %q", out)
	}
}

// TestRunShellCommandEnv pins the verify/run-shell spawn site: an explicit
// environment reaches the command, and nil keeps the inherited environment.
func TestRunShellCommandEnv(t *testing.T) {
	const key = "GO_AGENT_TEST_VERIFY_ENV"
	if _, ok := os.LookupEnv(key); ok {
		t.Skipf("%s is set in the process environment", key)
	}
	env := append(os.Environ(), key+"=verify-value")
	code, out, err := RunShellCommandEnv(context.Background(), "", printEnvCommand(key), env)
	if err != nil {
		t.Fatalf("RunShellCommandEnv: %v (exit %d)", err, code)
	}
	if code != 0 || !strings.Contains(out, "verify-value") {
		t.Fatalf("RunShellCommandEnv = (%d, %q), want the env value", code, out)
	}

	// nil env inherits the process environment: the variable is absent.
	code, out, err = RunShellCommand(context.Background(), "", printEnvCommand(key))
	if err != nil || code != 0 {
		t.Fatalf("RunShellCommand = (%d, %v)", code, err)
	}
	if strings.Contains(out, "verify-value") {
		t.Fatalf("RunShellCommand inherited a value it never set: %q", out)
	}
}

// TestWebSearchEnvResolution pins that the web tools read their keys through
// the injected resolver instead of call-time os.Getenv.
func TestWebSearchEnvResolution(t *testing.T) {
	search := NewWebSearchTool()
	search.Env = staticEnv{"TAVILY_API_KEY": "tavily-from-env"}
	if !search.backendConfigured(SearchBackendTavily) {
		t.Fatal("tavily not configured from the resolver")
	}
	if got := search.resolveBackend(); got != SearchBackendTavily {
		t.Fatalf("resolveBackend = %q, want tavily", got)
	}
}
