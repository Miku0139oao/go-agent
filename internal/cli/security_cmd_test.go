package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecurityAllowCodeSignsFile(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(t.TempDir(), "script.go")
	src := "package main\n\nfunc main() {}\n"
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	out := mustRun(t, home, "", "security", "allow-code", file)
	if !strings.Contains(out, "signed") || !strings.Contains(out, "sha256:") {
		t.Fatalf("allow-code output = %q", out)
	}
	first := strings.TrimSpace(mustRun(t, home, "", "config", "get", "security.allow_go_code"))
	if !strings.HasPrefix(first, "sha256:") || len(first) != len("sha256:")+64 {
		t.Fatalf("config get security.allow_go_code = %q", first)
	}

	again := mustRun(t, home, "", "security", "allow-code", file)
	if !strings.Contains(again, "already signed") {
		t.Fatalf("re-signing = %q, want an already-signed notice", again)
	}

	if err := os.WriteFile(file, []byte(src+"// edit\n"), 0o644); err != nil {
		t.Fatalf("edit script: %v", err)
	}
	edited := mustRun(t, home, "", "security", "allow-code", file)
	if !strings.Contains(edited, "signed") || strings.Contains(edited, "already signed") {
		t.Fatalf("edited script signing = %q", edited)
	}
	got := strings.TrimSpace(mustRun(t, home, "", "config", "get", "security.allow_go_code"))
	if got == first || !strings.Contains(got, ",") {
		t.Fatalf("after the edit config get = %q, want both digests", got)
	}
}

func TestSecurityAllowCodeRejectsEmptyFile(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(t.TempDir(), "empty.go")
	if err := os.WriteFile(file, []byte("  \n\t\n"), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}
	_, stderr, err := runCLI(t, home, "", "security", "allow-code", file)
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty file result: err=%v stderr=%s", err, stderr)
	}
}
