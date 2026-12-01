package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeToolCall builds the raw args for a write_file/patch call.
func writeArgs(path, content string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"path": path, "content": content})
	return raw
}

// TestCredentialDenyList pins the read/write refusal for credential stores.
func TestCredentialDenyList(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows

	// Credential dirs and files under home.
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(sshDir, "id_rsa")
	if err := os.WriteFile(keyPath, []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	awsCreds := filepath.Join(home, ".aws", "credentials")
	if err := os.MkdirAll(filepath.Dir(awsCreds), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(awsCreds, []byte("[default]\naws_access_key_id = AKIA...\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agentEnv := filepath.Join(home, ".go-agent", ".env")
	if err := os.MkdirAll(filepath.Dir(agentEnv), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentEnv, []byte("API_KEY=secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	read := NewReadFileTool(home)
	for _, path := range []string{".ssh/id_rsa", awsCreds, ".go-agent/.env", ".ssh"} {
		if _, err := read.Execute(context.Background(), json.RawMessage(`{"path":`+jsonString(path)+`}`)); err == nil {
			t.Fatalf("read_file read credential path %q", path)
		} else if !strings.Contains(err.Error(), "credential") {
			t.Fatalf("read refusal for %q does not mention credentials: %v", path, err)
		}
	}

	write := NewWriteFileTool(home)
	for _, path := range []string{".ssh/authorized_keys", ".aws/credentials", ".go-agent/.env"} {
		if _, err := write.Execute(context.Background(), writeArgs(path, "x")); err == nil {
			t.Fatalf("write_file wrote credential path %q", path)
		}
	}
	patch := NewPatchFileTool(home)
	if _, err := patch.Execute(context.Background(), json.RawMessage(`{"path":".ssh/id_rsa","old_string":"PRIVATE","new_string":"PUBLIC"}`)); err == nil {
		t.Fatal("patch modified an SSH key")
	}

	// Ordinary project files are unaffected, including a README named like
	// nothing sensitive.
	plain := filepath.Join(home, "notes.txt")
	if err := os.WriteFile(plain, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := read.Execute(context.Background(), json.RawMessage(`{"path":"notes.txt"}`)); err != nil {
		t.Fatalf("ordinary read refused: %v", err)
	}
}

// TestCredentialDenyListProjectEnv pins that project .env files are denied
// anywhere on disk while the documented-shape substitutes stay readable.
func TestCredentialDenyListProjectEnv(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{".env", ".env.local", ".env.production", ".git-credentials"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("SECRET=1"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{".env.example", ".env.sample", ".env.template"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("SECRET=changeme"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tool := NewReadFileTool(dir)
	for _, name := range []string{".env", ".env.local", ".env.production", ".git-credentials"} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(`{"path":`+jsonString(name)+`}`)); err == nil {
			t.Fatalf("read_file read %s", name)
		}
	}
	for _, name := range []string{".env.example", ".env.sample", ".env.template"} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(`{"path":`+jsonString(name)+`}`)); err != nil {
			t.Fatalf("read_file refused the substitute %s: %v", name, err)
		}
	}
}

// TestInstructionFileGate pins the always-ask gate for AGENTS.md-style files:
// approval is required in every approval mode, yolo included, and the write
// fails closed with no handler.
func TestInstructionFileGate(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "AGENTS.md")
	if err := os.WriteFile(target, []byte("# rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// No handler: refused even for a plain ask-mode guard.
	plain := NewCommandGuard(ApprovalYOLO, nil)
	write := NewWriteFileTool(dir)
	write.SetGuard(plain)
	if _, err := write.Execute(ctx, writeArgs("AGENTS.md", "# new rules\n")); err == nil {
		t.Fatal("instruction write succeeded with no approval handler (must fail closed)")
	}

	// A recording handler sees the request even in yolo mode.
	var seen []ApprovalRequest
	h := ApprovalFunc(func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		seen = append(seen, req)
		return DecisionAllowOnce, nil
	})
	yolo := NewCommandGuard(ApprovalYOLO, h)
	write = NewWriteFileTool(dir)
	write.SetGuard(yolo)
	if _, err := write.Execute(ctx, writeArgs("AGENTS.md", "# new rules\n")); err != nil {
		t.Fatalf("approved instruction write failed: %v", err)
	}
	if len(seen) != 1 {
		t.Fatalf("approval requests = %d, want 1 even in yolo mode", len(seen))
	}
	if !strings.Contains(seen[0].Reason, "instruction") {
		t.Fatalf("approval reason does not explain the gate: %q", seen[0].Reason)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "# new rules\n" {
		t.Fatalf("file after approved write = %q, %v", data, err)
	}

	// Deny refuses.
	deny := NewCommandGuard(ApprovalYOLO, ApprovalFunc(func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return DecisionDeny, nil
	}))
	write = NewWriteFileTool(dir)
	write.SetGuard(deny)
	if _, err := write.Execute(ctx, writeArgs("AGENTS.md", "denied\n")); err == nil {
		t.Fatal("denied instruction write succeeded")
	}

	// patch is gated too.
	patch := NewPatchFileTool(dir)
	patch.SetGuard(yolo)
	if _, err := patch.Execute(ctx, json.RawMessage(`{"path":"AGENTS.md","old_string":"# new rules","new_string":"# changed"}`)); err != nil {
		t.Fatalf("approved instruction patch failed: %v", err)
	}

	// The gate can be disabled by the operator (security.protected_instruction_files: false).
	write = NewWriteFileTool(dir)
	write.SetGuard(plain)
	write.SetFileSafety(FileSafetyOptions{DisableInstructionGate: true})
	if _, err := write.Execute(ctx, writeArgs("AGENTS.md", "# free\n")); err != nil {
		t.Fatalf("disabled gate still refused: %v", err)
	}

	// Extra patterns widen the gate.
	write = NewWriteFileTool(dir)
	write.SetGuard(plain)
	write.SetFileSafety(FileSafetyOptions{InstructionPatterns: []string{"PLAN-*.md"}})
	if _, err := write.Execute(ctx, writeArgs("PLAN-2026.md", "x")); err == nil {
		t.Fatal("custom instruction pattern was not gated")
	}

	// Non-instruction files are not gated.
	write = NewWriteFileTool(dir)
	write.SetGuard(plain)
	if _, err := write.Execute(ctx, writeArgs("notes.md", "x")); err != nil {
		t.Fatalf("ordinary write gated: %v", err)
	}
}

// TestInstructionFileGateSymlink pins that a symlink pointing at an
// instruction file is still gated.
func TestInstructionFileGateSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "AGENTS.md")
	if err := os.WriteFile(target, []byte("rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "harmless.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	tool := NewWriteFileTool(dir)
	tool.SetGuard(NewCommandGuard(ApprovalYOLO, nil))
	if _, err := tool.Execute(context.Background(), writeArgs("harmless.txt", "x")); err == nil {
		t.Fatal("symlink to an instruction file bypassed the gate")
	}
}

func jsonString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}
