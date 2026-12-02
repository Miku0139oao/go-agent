package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePromptFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCursorRulesOptInAndOrdering(t *testing.T) {
	dir := t.TempDir()
	writePromptFile(t, dir, "AGENTS.md", "project rules")
	writePromptFile(t, dir, ".cursorrules", "cursor rule A\ncursor rule B")

	off, err := BuildSystemPrompt(PromptInputs{WorkingDir: dir})
	if err != nil {
		t.Fatalf("BuildSystemPrompt off: %v", err)
	}
	if strings.Contains(off, "Cursor rules") || strings.Contains(off, "cursor rule A") {
		t.Fatalf(".cursorrules loaded while disabled:\n%s", off)
	}

	on, err := BuildSystemPrompt(PromptInputs{WorkingDir: dir, LoadCursorRules: true})
	if err != nil {
		t.Fatalf("BuildSystemPrompt on: %v", err)
	}
	if !strings.Contains(on, `# Cursor rules (.cursorrules)`) || !strings.Contains(on, "cursor rule A") {
		t.Fatalf("cursor rules section missing:\n%s", on)
	}
	projectIdx := strings.Index(on, "# Project instructions")
	cursorIdx := strings.Index(on, "# Cursor rules")
	if projectIdx < 0 || cursorIdx < 0 || cursorIdx < projectIdx {
		t.Fatalf("cursor rules not after project instructions (project=%d cursor=%d)", projectIdx, cursorIdx)
	}
}

func TestCursorRulesMissingFileLeavesPromptUnchanged(t *testing.T) {
	dir := t.TempDir()
	writePromptFile(t, dir, "AGENTS.md", "project rules")
	off, err := BuildSystemPrompt(PromptInputs{WorkingDir: dir})
	if err != nil {
		t.Fatalf("off: %v", err)
	}
	on, err := BuildSystemPrompt(PromptInputs{WorkingDir: dir, LoadCursorRules: true})
	if err != nil {
		t.Fatalf("on: %v", err)
	}
	if off != on {
		t.Fatalf("enabling cursor rules with no file changed the prompt:\n--- off ---\n%s\n--- on ---\n%s", off, on)
	}
}

func TestCursorRulesCapAndBOM(t *testing.T) {
	dir := t.TempDir()
	body := "" + string(rune(0xFEFF)) + "" + strings.Repeat("r", 20*1024)
	writePromptFile(t, dir, ".cursorrules", body)
	prompt, err := BuildSystemPrompt(PromptInputs{WorkingDir: dir, LoadCursorRules: true})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	if !strings.Contains(prompt, "(context file truncated at 16KB)") {
		t.Fatal("oversized .cursorrules was not truncated")
	}
	if strings.Contains(prompt, ""+string(rune(0xFEFF))+"") {
		t.Fatal("BOM was not stripped")
	}
	if strings.Contains(prompt, strings.Repeat("r", 17*1024)) {
		t.Fatal("cap exceeded")
	}
}

func TestCursorRulesWalkStopsAtGitRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writePromptFile(t, root, ".cursorrules", "root rule")
	deep := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	name, content := discoverNamedContextFile(deep, []string{".cursorrules"})
	if name != ".cursorrules" || content != "root rule" {
		t.Fatalf("walk from nested dir = (%q,%q)", name, content)
	}

	// Outside a git repository only the working directory itself is read.
	outside := t.TempDir()
	writePromptFile(t, outside, ".cursorrules", "parent rule")
	child := filepath.Join(outside, "child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	if name, content := discoverNamedContextFile(child, []string{".cursorrules"}); content != "" {
		t.Fatalf("non-git parent consulted: (%q,%q)", name, content)
	}
}
