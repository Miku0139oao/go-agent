package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPlanModeCommandAllowlist pins the read-only allowlist: investigation
// commands pass, anything that can write, delete or execute is refused,
// including inside a compound command or command substitution.
func TestPlanModeCommandAllowlist(t *testing.T) {
	allowed := []string{
		"ls -la",
		"pwd",
		"cat README.md",
		"cat README.md | head -20",
		"grep -rn foo .",
		"rg foo",
		"git status",
		"git diff HEAD --stat",
		"git log --oneline -5",
		"git show HEAD",
		"git blame main.go",
		"git branch -a",
		"git remote -v",
		"git tag -l",
		"/usr/bin/ls",
		"ls; pwd",
	}
	for _, cmd := range allowed {
		if !planModeCommandAllowed(cmd) {
			t.Errorf("plan mode refused read-only command %q", cmd)
		}
	}

	refused := []string{
		"",
		"rm -rf build",
		"rm -r build",
		"ls; rm -rf build",
		"cat notes.txt > out.txt",
		"echo $(rm -rf build)",
		"echo `id`",
		"git -C /tmp status",
		"git -c alias.x='!sh -c \"rm -rf /\"' x",
		"git branch new-branch",
		"git tag v1.0.0",
		"git remote add origin https://example.com/repo.git",
		"git diff --output=patch.diff",
		"go test ./...",
		"go build ./...",
		"touch new.txt",
		"mv a b",
		"find . -delete",
		"curl https://example.com",
		"make install",
	}
	for _, cmd := range refused {
		if planModeCommandAllowed(cmd) {
			t.Errorf("plan mode allowed mutating command %q", cmd)
		}
	}
}

// TestPlanModeGuardRefusesMutations pins the guard behavior: plan never
// prompts, refuses unknown commands, ignores session approvals taken in wider
// modes, and covers classified actions and instruction-file writes too.
func TestPlanModeGuardRefusesMutations(t *testing.T) {
	handler := ApprovalFunc(func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		t.Error("plan mode must never prompt the approval handler")
		return DecisionDeny, nil
	})
	guard := NewCommandGuard(ApprovalPlan, handler)
	ctx := context.Background()
	dir := t.TempDir()

	if err := guard.Check(ctx, "git status", dir); err != nil {
		t.Fatalf("plan mode refused git status: %v", err)
	}
	err := guard.Check(ctx, "rm -r build", dir)
	if err == nil {
		t.Fatal("plan mode allowed rm -r")
	}
	if !strings.Contains(err.Error(), "plan") || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("refusal does not explain plan mode: %v", err)
	}

	// An approval granted in a wider mode must not let a mutating command
	// through while the user has switched to plan.
	guard.AllowSession("rm -r build")
	if err := guard.Check(ctx, "rm -r build", ""); err == nil {
		t.Fatal("plan mode allowed a session-approved mutating command")
	}

	// Instruction-file writes (RequireApproval) are refused in plan mode.
	if err := guard.RequireApproval(ctx, "write_file: CLAUDE.md", "", dir, "instruction file"); err == nil {
		t.Fatal("plan mode allowed an instruction-file write")
	}

	// Classified actions (run_go and friends) are refused too.
	if err := guard.CheckClassified(ctx, "run_go: fmt.Println(1)", dir, false, "safe script"); err == nil {
		t.Fatal("plan mode allowed a classified action")
	}

	// Leaving plan mode restores the usual policy: yolo runs what plan refused.
	guard.SetMode(ApprovalYOLO)
	if err := guard.Check(ctx, "rm -r dist", dir); err != nil {
		t.Fatalf("yolo refused rm -r after leaving plan mode: %v", err)
	}
}

// TestPlanModeBelowCeiling pins plan mode's rank: it is the most restrictive
// mode, so a mode ceiling never clamps it and plan always beats deny-dangerous.
func TestPlanModeBelowCeiling(t *testing.T) {
	guard := NewCommandGuard(ApprovalYOLO, nil)
	guard.SetModeCeiling(ApprovalDenyDangerous)
	guard.SetMode(ApprovalPlan)
	if guard.Mode() != ApprovalPlan {
		t.Fatalf("mode = %v, want plan (a ceiling must not clamp the read-only mode)", guard.Mode())
	}
	if !guard.PlanMode() {
		t.Fatal("PlanMode() = false in plan mode")
	}
	guard.SetMode(ApprovalYOLO)
	if guard.Mode() != ApprovalDenyDangerous {
		t.Fatalf("mode = %v, want the deny-dangerous ceiling", guard.Mode())
	}
}

// TestPlanModeRefusesFileWrites pins the workspace side: write_file and patch
// are refused while planning and work again after switching modes.
func TestPlanModeRefusesFileWrites(t *testing.T) {
	dir := t.TempDir()
	guard := NewCommandGuard(ApprovalPlan, nil)
	ctx := context.Background()

	writer := NewWriteFileTool(dir)
	writer.SetGuard(guard)
	target := filepath.Join(dir, "out.txt")
	if _, err := writer.Execute(ctx, json.RawMessage(`{"path":"out.txt","content":"hello"}`)); err == nil {
		t.Fatal("write_file succeeded in plan mode")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("write_file created %s in plan mode", target)
	}
	if err := os.WriteFile(target, []byte("hello"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}

	patcher := NewPatchFileTool(dir)
	patcher.SetGuard(guard)
	if _, err := patcher.Execute(ctx, json.RawMessage(`{"path":"out.txt","old_string":"hello","new_string":"bye"}`)); err == nil {
		t.Fatal("patch succeeded in plan mode")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "hello" {
		t.Fatalf("patch changed the file in plan mode: %q err=%v", data, err)
	}

	guard.SetMode(ApprovalYOLO)
	if _, err := writer.Execute(ctx, json.RawMessage(`{"path":"out.txt","content":"hello"}`)); err != nil {
		t.Fatalf("write_file after leaving plan mode: %v", err)
	}
	if _, err := patcher.Execute(ctx, json.RawMessage(`{"path":"out.txt","old_string":"hello","new_string":"bye"}`)); err != nil {
		t.Fatalf("patch after leaving plan mode: %v", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "bye" {
		t.Fatalf("patch did not apply after leaving plan mode: %q err=%v", data, err)
	}
}
