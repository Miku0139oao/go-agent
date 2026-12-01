package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func requireGoToolchain(t *testing.T) {
	t.Helper()
	if !HasGoToolchain() {
		t.Skip("go toolchain not available on PATH")
	}
}

func executeRunGo(t *testing.T, tool *RunGoTool, args map[string]any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return tool.Execute(context.Background(), raw)
}

func TestRunGoRunsCompleteProgram(t *testing.T) {
	requireGoToolchain(t)
	tool := NewRunGoTool(t.TempDir(), nil)

	code := `package main

import (
	"encoding/json"
	"fmt"
)

type point struct{ X, Y int }

func main() {
	p := point{X: 2, Y: 3}
	out, err := json.Marshal(map[string]int{"sum": p.X + p.Y})
	if err != nil {
		panic(err)
	}
	fmt.Println(string(out))
}
`
	out, err := executeRunGo(t, tool, map[string]any{"code": code})
	if err != nil {
		t.Fatalf("run_go: %v\n%s", err, out)
	}
	for _, want := range []string{`{"sum":5}`, "status: exited with code 0"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestRunGoWrapsBareFragment(t *testing.T) {
	requireGoToolchain(t)
	tool := NewRunGoTool(t.TempDir(), nil)

	out, err := executeRunGo(t, tool, map[string]any{"code": `println("fragment-ok")`})
	if err != nil {
		t.Fatalf("run_go fragment: %v\n%s", err, out)
	}
	if !strings.Contains(out, "fragment-ok") {
		t.Fatalf("fragment output missing marker:\n%s", out)
	}
}

func TestRunGoPrependsPackageForMainFunc(t *testing.T) {
	requireGoToolchain(t)
	tool := NewRunGoTool(t.TempDir(), nil)

	out, err := executeRunGo(t, tool, map[string]any{"code": "func main() { println(\"main-ok\") }"})
	if err != nil {
		t.Fatalf("run_go func main: %v\n%s", err, out)
	}
	if !strings.Contains(out, "main-ok") {
		t.Fatalf("output missing marker:\n%s", out)
	}
}

func TestRunGoReportsCompileErrors(t *testing.T) {
	requireGoToolchain(t)
	tool := NewRunGoTool(t.TempDir(), nil)

	out, err := executeRunGo(t, tool, map[string]any{
		"code": "package main\n\nfunc main() {\n\tx :=\n}\n",
	})
	if err != nil {
		t.Fatalf("compile failure should be reported in output, not as a tool error: %v", err)
	}
	if !strings.Contains(out, "status: exited with code 1") {
		t.Fatalf("expected exit code 1:\n%s", out)
	}
	if !strings.Contains(out, "syntax error") && !strings.Contains(out, "main.go") {
		t.Fatalf("compiler diagnostics missing:\n%s", out)
	}
}

func TestRunGoReportsNonZeroExit(t *testing.T) {
	requireGoToolchain(t)
	tool := NewRunGoTool(t.TempDir(), nil)

	out, err := executeRunGo(t, tool, map[string]any{
		"code": "package main\n\nimport \"os\"\n\nfunc main() { os.Exit(3) }\n",
	})
	if err != nil {
		t.Fatalf("non-zero exit should not be a tool error: %v", err)
	}
	// `go run` does not reliably propagate the program's status (on Windows it
	// maps non-zero to 1), so accept either the raw code or go's message.
	if !strings.Contains(out, "exit status 3") && !strings.Contains(out, "status: exited with code 3") {
		t.Fatalf("expected program exit status 3 to be visible:\n%s", out)
	}
	if strings.Contains(out, "status: exited with code 0") {
		t.Fatalf("non-zero exit reported as success:\n%s", out)
	}
}

func TestRunGoTimeoutKillsAndCleansUp(t *testing.T) {
	requireGoToolchain(t)
	tool := NewRunGoTool(t.TempDir(), nil)

	before := countRunGoTempDirs(t)
	out, err := executeRunGo(t, tool, map[string]any{
		"code":            "package main\n\nfunc main() {\n\tfor {\n\t}\n}\n",
		"timeout_seconds": 1,
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v\n%s", err, out)
	}
	if !strings.Contains(out, "status: timed out") {
		t.Fatalf("expected timed-out status:\n%s", out)
	}
	if after := countRunGoTempDirs(t); after > before {
		t.Fatalf("temporary script dirs leaked: before=%d after=%d", before, after)
	}
}

func TestRunGoRedactsSecrets(t *testing.T) {
	requireGoToolchain(t)
	tool := NewRunGoTool(t.TempDir(), nil)

	out, err := executeRunGo(t, tool, map[string]any{
		"code": "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"API_KEY=abcdef1234567890\") }\n",
	})
	if err != nil {
		t.Fatalf("run_go: %v\n%s", err, out)
	}
	if strings.Contains(out, "abcdef1234567890") {
		t.Fatalf("secret leaked into output:\n%s", out)
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected redaction marker:\n%s", out)
	}
}

func TestRunGoDeniesDangerousCodeInDenyDangerousMode(t *testing.T) {
	tool := NewRunGoTool(t.TempDir(), NewCommandGuard(ApprovalDenyDangerous, nil))
	code := "package main\n\nimport \"os\"\n\nfunc main() { _ = os.RemoveAll(\"definitely-missing-path-xyz\") }\n"

	out, err := executeRunGo(t, tool, map[string]any{"code": code})
	if err == nil || !strings.Contains(err.Error(), "dangerous") {
		t.Fatalf("expected dangerous refusal, got %v (out=%q)", err, out)
	}
	if out != "" {
		t.Fatalf("refused script should not produce output: %q", out)
	}
}

func TestRunGoAskModePromptsOnlyForDangerousCode(t *testing.T) {
	requireGoToolchain(t)
	var prompts int
	handler := ApprovalFunc(func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		prompts++
		return DecisionAllowOnce, nil
	})
	tool := NewRunGoTool(t.TempDir(), NewCommandGuard(ApprovalAsk, handler))

	if _, err := executeRunGo(t, tool, map[string]any{"code": `println("safe")`}); err != nil {
		t.Fatalf("safe script: %v", err)
	}
	if prompts != 0 {
		t.Fatalf("safe script prompted %d time(s)", prompts)
	}

	code := "package main\n\nimport \"os\"\n\nfunc main() { _ = os.RemoveAll(\"definitely-missing-path-xyz\") }\n"
	if _, err := executeRunGo(t, tool, map[string]any{"code": code}); err != nil {
		t.Fatalf("dangerous script with allow decision: %v", err)
	}
	if prompts != 1 {
		t.Fatalf("dangerous script prompted %d time(s), want 1", prompts)
	}
}

func TestClassifyGoCode(t *testing.T) {
	cases := []struct {
		name       string
		code       string
		dangerous  bool
		reasonWord string
	}{
		{"pure computation", "package main\nfunc main() { println(1 + 2) }", false, ""},
		{"json transform", "package main\nimport \"encoding/json\"\nvar _ = json.Marshal", false, ""},
		{"exec import", "package main\nimport \"os/exec\"", true, "exec"},
		{"exec call", "exec.Command(\"ls\")", true, "exec"},
		{"remove all", "os.RemoveAll(\"/tmp/x\")", true, "RemoveAll"},
		{"remove", "os.Remove(\"x\")", true, "Remove"},
		{"syscall", "syscall.Kill(1, 9)", true, "syscall"},
		{"aliased os remove", "package main\nimport o \"os\"\nfunc main() { _ = o.RemoveAll(\"/tmp/x\") }", true, "RemoveAll"},
		{"dot imported os remove", "package main\nimport . \"os\"\nfunc main() { _ = RemoveAll(\"/tmp/x\") }", true, "dot import"},
		{"dot imported benign pkg", "package main\nimport . \"strings\"\nfunc main() { _ = ToUpper(\"x\") }", true, "dot import"},
		{"raw string import", "package main\nimport `os/exec`\nfunc main() { _ = exec.Command(\"ls\") }", true, "exec"},
		{"linkname directive", "package main\n//go:linkname foo runtime.foo\nfunc main() {}", true, "directive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dangerous, reason := ClassifyGoCode(tc.code)
			if dangerous != tc.dangerous {
				t.Fatalf("dangerous = %v, want %v (reason %q)", dangerous, tc.dangerous, reason)
			}
			if tc.reasonWord != "" && !strings.Contains(reason, tc.reasonWord) {
				t.Fatalf("reason %q missing %q", reason, tc.reasonWord)
			}
		})
	}
}

// recordingBackend captures the request and returns a scripted result.
type recordingBackend struct {
	req    ExecRequest
	result ExecResult
	err    error
}

func (b *recordingBackend) Name() string { return "recording" }

func (b *recordingBackend) Execute(_ context.Context, req ExecRequest) (ExecResult, error) {
	b.req = req
	return b.result, b.err
}

func TestRunGoBackendDelegation(t *testing.T) {
	dir := t.TempDir()
	tool := NewRunGoTool(dir, NewCommandGuard(ApprovalYOLO, nil))
	backend := &recordingBackend{result: ExecResult{
		Output:   "backend out API_KEY=abcdef1234567890\n",
		ExitCode: 0,
		Duration: 2 * time.Millisecond,
	}}
	tool.SetBackend(backend)

	out, err := executeRunGo(t, tool, map[string]any{
		"code":            `println("x")`,
		"working_dir":     "sub",
		"timeout_seconds": 5,
	})
	if err != nil {
		t.Fatalf("run_go backend: %v\n%s", err, out)
	}
	if !strings.HasPrefix(backend.req.Command, "go run ") {
		t.Fatalf("backend command = %q", backend.req.Command)
	}
	if backend.req.WorkingDir != filepath.Join(dir, "sub") {
		t.Fatalf("backend working dir = %q", backend.req.WorkingDir)
	}
	if backend.req.Timeout != 5*time.Second {
		t.Fatalf("backend timeout = %s", backend.req.Timeout)
	}
	if strings.Contains(out, "abcdef1234567890") || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("backend output not redacted:\n%s", out)
	}
	if !strings.Contains(out, "backend out") {
		t.Fatalf("backend output missing:\n%s", out)
	}
}

func countRunGoTempDirs(t *testing.T) int {
	t.Helper()
	base := runGoScratchBase()
	if base == "" {
		base = os.TempDir()
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(strings.TrimPrefix(e.Name(), "."), runGoTempPrefix) {
			n++
		}
	}
	return n
}

func TestRunGoShellArgQuotingAndWorkspaceEscape(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	tool := NewRunGoTool(dir, NewCommandGuard(ApprovalYOLO, nil))
	backend := &recordingBackend{result: ExecResult{ExitCode: 0, Duration: time.Millisecond}}
	tool.SetBackend(backend)

	// Workspace escape must be rejected when a sandbox backend is active.
	if _, err := executeRunGo(t, tool, map[string]any{
		"code":        `println("x")`,
		"working_dir": "..",
	}); err == nil {
		t.Fatal("expected working_dir escape to fail under sandbox backend")
	}

	// Shell metacharacters must be strictly single-quoted and staged under /workspace.
	if _, err := executeRunGo(t, tool, map[string]any{
		"code":        `println("x")`,
		"working_dir": "sub",
		"args":        []string{"$(id)", "a'b", "line1\nline2", `trailing\`},
	}); err != nil {
		t.Fatalf("executeRunGo: %v", err)
	}
	cmd := backend.req.Command
	for _, want := range []string{
		"GOTMPDIR='/workspace/",
		"go run '/workspace/",
		"'$(id)'",
		`'a'\''b'`,
		"'line1\nline2'",
		`'trailing\'`,
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("backend command missing %q:\n%s", want, cmd)
		}
	}
}

func TestRunGoApprovalKeyDoesNotCollideOnPackageMain(t *testing.T) {
	var prompts int
	handler := ApprovalFunc(func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		prompts++
		return DecisionAllowSession, nil
	})
	dir := t.TempDir()
	tool := NewRunGoTool(dir, NewCommandGuard(ApprovalAsk, handler))
	backend := &recordingBackend{result: ExecResult{ExitCode: 0}}
	tool.SetBackend(backend)

	scriptA := "package main\nimport \"os\"\nfunc main() { _ = os.Remove(\"a\") }\n"
	scriptB := "package main\nimport \"os\"\nfunc main() { _ = os.RemoveAll(\"/\") }\n"

	if _, err := executeRunGo(t, tool, map[string]any{"code": scriptA}); err != nil {
		t.Fatalf("scriptA: %v", err)
	}
	if _, err := executeRunGo(t, tool, map[string]any{"code": scriptA}); err != nil {
		t.Fatalf("scriptA repeat: %v", err)
	}
	if prompts != 1 {
		t.Fatalf("scriptA repeat prompted %d times, want 1", prompts)
	}
	if _, err := executeRunGo(t, tool, map[string]any{"code": scriptB}); err != nil {
		t.Fatalf("scriptB: %v", err)
	}
	if prompts != 2 {
		t.Fatalf("distinct scriptB sharing 'package main' line bypassed approval (prompts=%d, want 2)", prompts)
	}
}

func TestRunGoApprovalDetailShowsSource(t *testing.T) {
	var captured ApprovalRequest
	handler := ApprovalFunc(func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		captured = req
		return DecisionDeny, nil
	})
	tool := NewRunGoTool(t.TempDir(), NewCommandGuard(ApprovalAskAll, handler))

	code := "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hello world\") }\n"
	_, err := executeRunGo(t, tool, map[string]any{"code": code, "args": []string{"--verbose"}})
	if err == nil {
		t.Fatal("expected denial")
	}
	if captured.Command != "run_go: package main" {
		t.Fatalf("request command = %q, want the short summary", captured.Command)
	}
	if !strings.Contains(captured.Detail, `fmt.Println("hello world")`) {
		t.Fatalf("request detail is missing the source: %q", captured.Detail)
	}
	if !strings.Contains(captured.Detail, "--verbose") {
		t.Fatalf("request detail is missing the args: %q", captured.Detail)
	}
	if strings.Contains(err.Error(), "fmt.Println") {
		t.Fatalf("denial error leaked the full source: %v", err)
	}
	if !strings.Contains(err.Error(), "run_go: package main") {
		t.Fatalf("denial error lost the short command: %v", err)
	}
}
