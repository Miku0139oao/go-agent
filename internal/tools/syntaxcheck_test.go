package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

func writeFileArgsJSON(t *testing.T, path, content string) json.RawMessage {
	t.Helper()
	args, err := json.Marshal(map[string]string{"path": path, "content": content})
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func patchArgsJSON(t *testing.T, path, oldString, newString string, replaceAll bool) json.RawMessage {
	t.Helper()
	args, err := json.Marshal(map[string]any{
		"path": path, "old_string": oldString, "new_string": newString, "replace_all": replaceAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func TestWriteFileSyntaxWarning(t *testing.T) {
	work := t.TempDir()
	tool := NewWriteFileTool(work)

	out, err := tool.Execute(context.Background(), writeFileArgsJSON(t, "broken.go", "package main\nfunc main( {\n"))
	if err != nil {
		t.Fatalf("write_file: %v", err)
	}
	for _, want := range []string{"Go syntax check failed", "syntax only, no type check", "The file was written; nothing was reverted"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	// The warning never reverts: the invalid bytes are on disk.
	if got := mustRead(t, filepath.Join(work, "broken.go")); !strings.Contains(got, "func main( {") {
		t.Fatalf("file content = %q, want the invalid bytes preserved", got)
	}

	out, err = tool.Execute(context.Background(), writeFileArgsJSON(t, "fine.go", "package main\n\nfunc main() {}\n"))
	if err != nil || strings.Contains(out, "syntax check failed") {
		t.Fatalf("valid Go file produced a warning: %q, %v", out, err)
	}
	// Non-.go files are never parsed, even when they contain Go-shaped text.
	out, err = tool.Execute(context.Background(), writeFileArgsJSON(t, "notes.txt", "package main\nfunc main( {\n"))
	if err != nil || strings.Contains(out, "syntax check failed") {
		t.Fatalf(".txt write produced a warning: %q, %v", out, err)
	}
}

func TestPatchSyntaxWarning(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "code.go")
	mustWrite(t, path, "package main\n\nfunc main() {}\n")
	tool := NewPatchFileTool(work)

	out, err := tool.Execute(context.Background(), patchArgsJSON(t, "code.go", "func main() {}", "func main( {", false))
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if !strings.Contains(out, "syntax check failed") {
		t.Fatalf("patch output missing the syntax warning: %q", out)
	}
	if got := mustRead(t, path); !strings.Contains(got, "func main( {") {
		t.Fatalf("file content = %q, want the broken patch applied", got)
	}
}

func TestSyntaxCheckDisabled(t *testing.T) {
	work := t.TempDir()
	write := NewWriteFileTool(work)
	write.SetSyntaxCheck(false)
	if out, err := write.Execute(context.Background(), writeFileArgsJSON(t, "broken.go", "package\n")); err != nil || strings.Contains(out, "syntax check failed") {
		t.Fatalf("disabled write_file still warned: %q, %v", out, err)
	}
	patch := NewPatchFileTool(work)
	patch.SetSyntaxCheck(false)
	if out, err := patch.Execute(context.Background(), patchArgsJSON(t, "broken.go", "package", "package p\nfunc(", false)); err != nil || strings.Contains(out, "syntax check failed") {
		t.Fatalf("disabled patch still warned: %q, %v", out, err)
	}
}

func TestSyntaxCheckRollbackHint(t *testing.T) {
	work := t.TempDir()
	tool := NewWriteFileTool(work)
	out, err := tool.Execute(context.Background(), writeFileArgsJSON(t, "bad.go", "package\n"))
	if err != nil {
		t.Fatalf("write_file: %v", err)
	}
	if !strings.Contains(out, "No pre-edit checkpoint is available") {
		t.Fatalf("warning without a hook must not claim a checkpoint: %q", out)
	}

	ctx := WithCheckpointHook(context.Background(), func(string) error { return nil })
	out, err = tool.Execute(ctx, writeFileArgsJSON(t, "hooked.go", "package\n"))
	if err != nil {
		t.Fatalf("write_file with hook: %v", err)
	}
	// The hook cannot prove a snapshot was captured (the recorder may skip a
	// file over its cap), so the hint is conditional.
	if !strings.Contains(out, "may be available") || strings.Contains(out, "No pre-edit checkpoint") {
		t.Fatalf("warning with a hook = %q, want the conditional rollback hint", out)
	}
}

func TestSyntaxCheckSizeCapAndErrorCap(t *testing.T) {
	work := t.TempDir()
	tool := NewWriteFileTool(work)
	huge := strings.Repeat("a", syntaxCheckMaxBytes+1)
	if out, err := tool.Execute(context.Background(), writeFileArgsJSON(t, "huge.go", huge)); err != nil || strings.Contains(out, "syntax check failed") {
		t.Fatalf("oversized .go file was parsed: %v", err)
	}

	src := "package p\n" + strings.Repeat("var = 1\n", 6)
	out, err := tool.Execute(context.Background(), writeFileArgsJSON(t, "many.go", src))
	if err != nil {
		t.Fatalf("write_file: %v", err)
	}
	if !strings.Contains(out, "syntax check failed") {
		t.Fatalf("multi-error file produced no warning: %q", out)
	}
	if got := strings.Count(out, "many.go:"); got == 0 || got > syntaxCheckMaxErrors {
		t.Fatalf("reported %d errors, want 1..%d:\n%s", got, syntaxCheckMaxErrors, out)
	}

	// The per-message clip keeps a single runaway parser message bounded.
	clipped := clipSyntaxMessage(strings.Repeat("x", syntaxCheckErrorClip+100))
	if len(clipped) > syntaxCheckErrorClip+len("…") {
		t.Fatalf("clipSyntaxMessage returned %d bytes", len(clipped))
	}
}

func TestSyntaxCheckRedacts(t *testing.T) {
	const secret = "sk_test_supersecret_123"
	redact.RegisterSecret(secret)
	work := t.TempDir()
	tool := NewWriteFileTool(work)
	// A file whose first token is not "package" makes the parser echo the
	// offending token in its message.
	out, err := tool.Execute(context.Background(), writeFileArgsJSON(t, "leak.go", secret+"\n"))
	if err != nil {
		t.Fatalf("write_file: %v", err)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("parser message leaked the registered secret: %q", out)
	}
	if !strings.Contains(out, redact.Placeholder) {
		t.Fatalf("warning does not show the redaction placeholder: %q", out)
	}
}

func TestFileToolClonesKeepSyntaxCheck(t *testing.T) {
	work := t.TempDir()
	other := t.TempDir()

	write := NewWriteFileTool(work)
	write.SetSyntaxCheck(false)
	for _, cloned := range []Tool{write.WithWorkDir(other), write.WithConfinedWorkDir(other)} {
		got, ok := cloned.(*WriteFileTool)
		if !ok || !got.syntaxCheckDisabled {
			t.Fatalf("write_file clone dropped the disabled syntax check: %+v", cloned)
		}
	}

	patch := NewPatchFileTool(work)
	patch.SetSyntaxCheck(false)
	for _, cloned := range []Tool{patch.WithWorkDir(other), patch.WithConfinedWorkDir(other)} {
		got, ok := cloned.(*PatchFileTool)
		if !ok || !got.syntaxCheckDisabled {
			t.Fatalf("patch clone dropped the disabled syntax check: %+v", cloned)
		}
	}
}

// TestSyntaxCheckGoFileFromRealTempDir guards against accidental dependence on
// the host toolchain: the check parses in-process even with no go binary in
// PATH (the test environment never invokes one).
func TestSyntaxCheckIsInProcess(t *testing.T) {
	t.Setenv("PATH", "")
	if got := goSyntaxWarning(context.Background(), "x.go", "package\n"); !strings.Contains(got, "syntax check failed") {
		t.Fatalf("in-process check produced no warning with an empty PATH: %q", got)
	}
}
