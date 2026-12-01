package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestConfinedFileToolsRejectEscapes covers worktree-isolated subagents: their
// path tools must refuse absolute paths and ".." escapes so a child can never
// read or write outside its worktree.
func TestConfinedFileToolsRejectEscapes(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	read := NewReadFileTool(root).WithConfinedWorkDir(root)
	write := NewWriteFileTool(root).WithConfinedWorkDir(root)
	patch := NewPatchFileTool(root).WithConfinedWorkDir(root)
	search := NewSearchFilesTool(root).WithConfinedWorkDir(root)
	ctx := context.Background()

	// Absolute paths are refused outright.
	if _, err := read.Execute(ctx, mustJSON(t, map[string]any{"path": secret})); err == nil ||
		!strings.Contains(err.Error(), "absolute") {
		t.Fatalf("read_file absolute path err = %v", err)
	}
	if _, err := write.Execute(ctx, mustJSON(t, map[string]any{"path": secret, "content": "x"})); err == nil ||
		!strings.Contains(err.Error(), "absolute") {
		t.Fatalf("write_file absolute path err = %v", err)
	}
	if _, err := search.Execute(ctx, mustJSON(t, map[string]any{"path": outside})); err == nil ||
		!strings.Contains(err.Error(), "absolute") {
		t.Fatalf("search_files absolute path err = %v", err)
	}

	// Relative escapes are refused.
	escape := filepath.Join("..", filepath.Base(outside), "secret.txt")
	if _, err := read.Execute(ctx, mustJSON(t, map[string]any{"path": escape})); err == nil ||
		!strings.Contains(err.Error(), "escapes") {
		t.Fatalf("read_file ../ escape err = %v", err)
	}
	if _, err := write.Execute(ctx, mustJSON(t, map[string]any{"path": escape, "content": "x"})); err == nil ||
		!strings.Contains(err.Error(), "escapes") {
		t.Fatalf("write_file ../ escape err = %v", err)
	}
	if _, err := patch.Execute(ctx, mustJSON(t, map[string]any{
		"path": escape, "old_string": "secret", "new_string": "leaked",
	})); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("patch ../ escape err = %v", err)
	}
	if _, err := search.Execute(ctx, mustJSON(t, map[string]any{"path": ".."})); err == nil ||
		!strings.Contains(err.Error(), "escapes") {
		t.Fatalf("search_files ../ escape err = %v", err)
	}

	// Relative paths inside the worktree still work, including creating a new
	// file in a new subdirectory.
	if _, err := write.Execute(ctx, mustJSON(t, map[string]any{
		"path": filepath.Join("sub", "new.txt"), "content": "hello",
	})); err != nil {
		t.Fatalf("write_file inside worktree: %v", err)
	}
	if _, err := read.Execute(ctx, mustJSON(t, map[string]any{"path": filepath.Join("sub", "new.txt")})); err != nil {
		t.Fatalf("read_file inside worktree: %v", err)
	}

	// A symlink inside the root that points outside is resolved and refused.
	if runtime.GOOS != "windows" {
		link := filepath.Join(root, "link.txt")
		if err := os.Symlink(secret, link); err == nil {
			if _, err := read.Execute(ctx, mustJSON(t, map[string]any{"path": "link.txt"})); err == nil ||
				!strings.Contains(err.Error(), "escapes") {
				t.Fatalf("read_file symlink escape err = %v", err)
			}
		}
	}
}

// TestUnconfinedToolsKeepAbsolutePaths pins the previous behavior: tools at
// the top level may still use absolute paths.
func TestUnconfinedToolsKeepAbsolutePaths(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	tool := NewReadFileTool(t.TempDir())
	if _, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": file})); err != nil {
		t.Fatalf("unconfined read_file with an absolute path: %v", err)
	}
}
