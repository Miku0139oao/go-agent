package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// sleepCommand returns a command that blocks for longer than any test waits,
// so it can only finish by being stopped.
func sleepCommand() string {
	if runtime.GOOS == "windows" {
		return "Start-Sleep -Seconds 60"
	}
	return "sleep 60"
}

// pwdCommand returns a command that prints the current directory.
func pwdCommand() string {
	if runtime.GOOS == "windows" {
		return "(Get-Location).Path"
	}
	return "pwd"
}

func TestProcessManagerStartWaitLogs(t *testing.T) {
	ctx := context.Background()
	pm := NewProcessManager(t.TempDir(), NewCommandGuard(ApprovalYOLO, nil))
	defer pm.CloseAll()

	info, err := pm.Start(ctx, "echo proc-hello", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if info.ID != "proc-1" {
		t.Fatalf("ID = %q, want proc-1", info.ID)
	}
	if !info.Running {
		t.Fatal("new process is not marked running")
	}
	if info.PID <= 0 {
		t.Fatalf("PID = %d", info.PID)
	}
	if info.Command != "echo proc-hello" {
		t.Fatalf("Command = %q", info.Command)
	}
	if info.StartedAt.IsZero() {
		t.Fatal("StartedAt is zero")
	}
	if info.WorkingDir != pm.defaultWorkDir {
		t.Fatalf("WorkingDir = %q, want %q", info.WorkingDir, pm.defaultWorkDir)
	}

	logs, done, err := pm.Wait(ctx, info.ID, 15*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if done.Running {
		t.Fatal("process still marked running after Wait")
	}
	if done.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", done.ExitCode)
	}
	if done.FinishedAt.IsZero() {
		t.Fatal("FinishedAt is zero after exit")
	}
	if !strings.Contains(logs, "proc-hello") {
		t.Fatalf("logs do not contain command output: %q", logs)
	}

	// Waiting on a finished process returns immediately.
	if _, again, err := pm.Wait(ctx, info.ID, time.Second); err != nil {
		t.Fatalf("Wait on finished process: %v", err)
	} else if again.Running || again.ExitCode != 0 {
		t.Fatalf("finished state = %+v", again)
	}

	text, state, err := pm.Logs(info.ID, 0)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if !strings.Contains(text, "proc-hello") {
		t.Fatalf("Logs missing output: %q", text)
	}
	if state.Running {
		t.Fatal("Logs reports running after exit")
	}

	list := pm.List()
	if len(list) != 1 || list[0].ID != info.ID || list[0].Running {
		t.Fatalf("List = %+v", list)
	}
}

func TestProcessManagerReportsExitCode(t *testing.T) {
	ctx := context.Background()
	pm := NewProcessManager(t.TempDir(), nil)
	defer pm.CloseAll()

	info, err := pm.Start(ctx, "exit 7", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, done, err := pm.Wait(ctx, info.ID, 15*time.Second); err != nil {
		t.Fatalf("Wait: %v", err)
	} else if done.ExitCode != 7 {
		t.Fatalf("ExitCode = %d, want 7", done.ExitCode)
	}
}

func TestProcessManagerWorkingDir(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	nested := filepath.Join(base, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	pm := NewProcessManager(base, nil)
	defer pm.CloseAll()

	info, err := pm.Start(ctx, pwdCommand(), "nested")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if info.WorkingDir != nested {
		t.Fatalf("WorkingDir = %q, want %q", info.WorkingDir, nested)
	}
	logs, _, err := pm.Wait(ctx, info.ID, 15*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !strings.Contains(logs, "nested") {
		t.Fatalf("output does not show working directory: %q", logs)
	}
}

func TestProcessManagerListAndStop(t *testing.T) {
	ctx := context.Background()
	pm := NewProcessManager(t.TempDir(), nil)
	defer pm.CloseAll()

	info, err := pm.Start(ctx, sleepCommand(), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	list := pm.List()
	if len(list) != 1 || list[0].ID != info.ID || !list[0].Running {
		t.Fatalf("List = %+v", list)
	}

	start := time.Now()
	stopped, err := pm.Stop(info.ID)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("Stop took %s; process tree was likely not killed", elapsed)
	}
	if stopped.Running {
		t.Fatal("process still running after Stop")
	}
	if stopped.FinishedAt.IsZero() {
		t.Fatal("FinishedAt is zero after Stop")
	}
	if stopped.PID != info.PID {
		t.Fatalf("PID changed from %d to %d", info.PID, stopped.PID)
	}

	// Stopping an already finished process is a no-op.
	if again, err := pm.Stop(info.ID); err != nil {
		t.Fatalf("second Stop: %v", err)
	} else if again.Running {
		t.Fatal("second Stop reports running")
	}

	// Logs remain available after the process is gone.
	if _, _, err := pm.Logs(info.ID, 10); err != nil {
		t.Fatalf("Logs after Stop: %v", err)
	}
}

func TestProcessManagerWaitTimeout(t *testing.T) {
	ctx := context.Background()
	pm := NewProcessManager(t.TempDir(), nil)
	defer pm.CloseAll()

	info, err := pm.Start(ctx, sleepCommand(), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, current, err := pm.Wait(ctx, info.ID, 200*time.Millisecond)
	if !errors.Is(err, ErrProcessTimeout) {
		t.Fatalf("Wait error = %v, want ErrProcessTimeout", err)
	}
	if !current.Running {
		t.Fatal("timed-out process is not marked running")
	}
	if _, err := pm.Stop(info.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestProcessManagerWaitCancel(t *testing.T) {
	pm := NewProcessManager(t.TempDir(), nil)
	defer pm.CloseAll()

	info, err := pm.Start(context.Background(), sleepCommand(), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	_, current, err := pm.Wait(ctx, info.ID, 30*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait error = %v, want context.Canceled", err)
	}
	if !current.Running {
		t.Fatal("canceled wait changed process state")
	}
	if _, err := pm.Stop(info.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestProcessManagerMaxProcesses(t *testing.T) {
	ctx := context.Background()
	pm := NewProcessManager(t.TempDir(), nil)
	pm.MaxProcesses = 1
	defer pm.CloseAll()

	first, err := pm.Start(ctx, sleepCommand(), "")
	if err != nil {
		t.Fatalf("Start first: %v", err)
	}
	if _, err := pm.Start(ctx, "echo second", ""); err == nil {
		t.Fatal("expected the process limit to refuse a second process")
	} else if !strings.Contains(err.Error(), "limit") {
		t.Fatalf("error does not mention the limit: %v", err)
	}

	if _, err := pm.Stop(first.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	second, err := pm.Start(ctx, "echo after-stop", "")
	if err != nil {
		t.Fatalf("Start after stopping: %v", err)
	}
	if _, _, err := pm.Wait(ctx, second.ID, 15*time.Second); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

func TestProcessManagerCloseAll(t *testing.T) {
	ctx := context.Background()
	pm := NewProcessManager(t.TempDir(), nil)

	ids := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		info, err := pm.Start(ctx, sleepCommand(), "")
		if err != nil {
			t.Fatalf("Start %d: %v", i, err)
		}
		ids = append(ids, info.ID)
	}

	pm.CloseAll()
	for _, info := range pm.List() {
		if info.Running {
			t.Fatalf("process %s still running after CloseAll", info.ID)
		}
		if info.FinishedAt.IsZero() {
			t.Fatalf("process %s has no finish time after CloseAll", info.ID)
		}
	}
	for _, id := range ids {
		if _, _, err := pm.Logs(id, 10); err != nil {
			t.Fatalf("Logs(%s) after CloseAll: %v", id, err)
		}
	}

	// Idempotent: a second CloseAll must not panic or hang.
	pm.CloseAll()
}

func TestProcessManagerBoundedLogs(t *testing.T) {
	ctx := context.Background()
	pm := NewProcessManager(t.TempDir(), nil)
	pm.MaxLogBytes = 128
	defer pm.CloseAll()

	lines := make([]string, 50)
	for i := range lines {
		lines[i] = fmt.Sprintf("echo line-%02d", i)
	}
	info, err := pm.Start(ctx, strings.Join(lines, "; "), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	logs, _, err := pm.Wait(ctx, info.ID, 20*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if len(logs) > pm.MaxLogBytes {
		t.Fatalf("logs are %d bytes, limit %d", len(logs), pm.MaxLogBytes)
	}
	if !strings.Contains(logs, "line-49") {
		t.Fatalf("logs lost the newest output: %q", logs)
	}
	if strings.Contains(logs, "line-00") {
		t.Fatalf("logs kept output older than the limit: %q", logs)
	}

	tail, _, err := pm.Logs(info.ID, 3)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if got := len(strings.Split(tail, "\n")); got != 3 {
		t.Fatalf("TailLines(3) returned %d lines: %q", got, tail)
	}
	if !strings.Contains(tail, "line-49") {
		t.Fatalf("tail does not end with the newest line: %q", tail)
	}
}

func TestProcessManagerUnknownID(t *testing.T) {
	ctx := context.Background()
	pm := NewProcessManager(t.TempDir(), nil)
	if _, _, err := pm.Logs("proc-999", 10); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("Logs error = %v, want ErrProcessNotFound", err)
	}
	if _, err := pm.Stop("proc-999"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("Stop error = %v, want ErrProcessNotFound", err)
	}
	if _, _, err := pm.Wait(ctx, "proc-999", time.Second); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("Wait error = %v, want ErrProcessNotFound", err)
	}
}

func TestProcessManagerGuardBlocksDangerous(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// deny-dangerous refuses dangerous commands outright.
	deny := NewProcessManager(dir, NewCommandGuard(ApprovalDenyDangerous, nil))
	if _, err := deny.Start(ctx, "rm -rf /tmp/process-manage-should-not-run", ""); err == nil {
		t.Fatal("expected dangerous command to be refused")
	} else if !strings.Contains(err.Error(), "dangerous") {
		t.Fatalf("error does not explain danger: %v", err)
	}
	if got := deny.List(); len(got) != 0 {
		t.Fatalf("process started despite refusal: %+v", got)
	}
	deny.CloseAll()

	// ask mode runs safe commands but fails closed on dangerous ones without a
	// handler.
	ask := NewProcessManager(dir, NewCommandGuard(ApprovalAsk, nil))
	safe, err := ask.Start(ctx, "echo safe-command", "")
	if err != nil {
		t.Fatalf("safe command refused in ask mode: %v", err)
	}
	if _, _, err := ask.Wait(ctx, safe.ID, 15*time.Second); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if _, err := ask.Start(ctx, "sudo rm -rf /tmp/x", ""); err == nil {
		t.Fatal("expected dangerous command to be refused without a handler")
	}
	ask.CloseAll()

	// ask mode with a handler prompts for dangerous commands.
	handler := &recordingHandler{decision: DecisionDeny}
	prompted := NewProcessManager(dir, NewCommandGuard(ApprovalAsk, handler))
	defer prompted.CloseAll()
	if _, err := prompted.Start(ctx, "git reset --hard", ""); err == nil {
		t.Fatal("expected dangerous command to be denied")
	}
	if handler.calls() != 1 {
		t.Fatalf("handler calls = %d, want 1", handler.calls())
	}
}

func TestProcessManageTool(t *testing.T) {
	ctx := context.Background()
	pm := NewProcessManager(t.TempDir(), NewCommandGuard(ApprovalYOLO, nil))
	defer pm.CloseAll()
	tool := NewProcessManageTool(pm)

	if tool.Name() != "process_manage" {
		t.Fatalf("Name() = %q", tool.Name())
	}
	schema := tool.ParametersSchema()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema properties = %T", schema["properties"])
	}
	action, ok := props["action"].(map[string]any)
	if !ok {
		t.Fatalf("action schema = %T", props["action"])
	}
	if enum, _ := action["enum"].([]string); len(enum) != 5 {
		t.Fatalf("action enum = %v", action["enum"])
	}
	if req, _ := schema["required"].([]string); len(req) != 1 || req[0] != "action" {
		t.Fatalf("required = %v", schema["required"])
	}

	out, err := tool.Execute(ctx, mustJSON(t, map[string]any{
		"action":  "start",
		"command": "echo tool-hello",
	}))
	if err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	if !strings.Contains(out, "started proc-1") || !strings.Contains(out, "tool-hello") {
		t.Fatalf("unexpected start output:\n%s", out)
	}

	out, err = tool.Execute(ctx, mustJSON(t, map[string]any{
		"action":          "wait",
		"process_id":      "proc-1",
		"timeout_seconds": 15,
		"tail_lines":      5,
	}))
	if err != nil {
		t.Fatalf("wait: %v\n%s", err, out)
	}
	if !strings.Contains(out, "exited with code 0") || !strings.Contains(out, "tool-hello") {
		t.Fatalf("unexpected wait output:\n%s", out)
	}

	out, err = tool.Execute(ctx, mustJSON(t, map[string]any{
		"action":     "logs",
		"process_id": "proc-1",
	}))
	if err != nil {
		t.Fatalf("logs: %v\n%s", err, out)
	}
	if !strings.Contains(out, "exited(0)") || !strings.Contains(out, "tool-hello") {
		t.Fatalf("unexpected logs output:\n%s", out)
	}

	out, err = tool.Execute(ctx, mustJSON(t, map[string]any{"action": "list"}))
	if err != nil {
		t.Fatalf("list: %v\n%s", err, out)
	}
	if !strings.Contains(out, "proc-1") || !strings.Contains(out, "exited(0)") {
		t.Fatalf("unexpected list output:\n%s", out)
	}

	// A long-running process: wait times out without an error, then stop kills it.
	out, err = tool.Execute(ctx, mustJSON(t, map[string]any{
		"action":  "start",
		"command": sleepCommand(),
	}))
	if err != nil {
		t.Fatalf("start sleeper: %v\n%s", err, out)
	}
	if !strings.Contains(out, "started proc-2") {
		t.Fatalf("unexpected start output:\n%s", out)
	}

	out, err = tool.Execute(ctx, mustJSON(t, map[string]any{
		"action":          "wait",
		"process_id":      "proc-2",
		"timeout_seconds": 1,
	}))
	if err != nil {
		t.Fatalf("wait timeout should not be a tool error: %v\n%s", err, out)
	}
	if !strings.Contains(out, "still running") {
		t.Fatalf("unexpected wait-timeout output:\n%s", out)
	}

	out, err = tool.Execute(ctx, mustJSON(t, map[string]any{
		"action":     "stop",
		"process_id": "proc-2",
	}))
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	if !strings.Contains(out, "is stopped") {
		t.Fatalf("unexpected stop output:\n%s", out)
	}

	// Argument and lookup errors.
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"action": "logs", "process_id": "proc-404"})); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("logs unknown id error = %v", err)
	}
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"action": "bogus"})); err == nil {
		t.Fatal("expected unknown action error")
	}
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"action": "start"})); err == nil {
		t.Fatal("expected missing command error")
	}
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"action": "logs"})); err == nil {
		t.Fatal("expected missing process_id error")
	}
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{})); err == nil {
		t.Fatal("expected missing action error")
	}
}
