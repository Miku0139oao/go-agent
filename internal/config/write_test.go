package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestWriteFileAtomicDoesNotDeleteDestinationFirst pins the survival
// invariant: a replace that cannot complete must leave the destination
// exactly as it was. With the old remove-then-retry fallback, an empty
// destination directory was deleted and then replaced by the temp file; the
// same fallback could leave a user without any config at all.
func TestWriteFileAtomicDoesNotDeleteDestinationFirst(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("seed directory: %v", err)
	}

	if err := writeFileAtomic(target, []byte("new: true\n")); err == nil {
		t.Fatal("writeFileAtomic over a directory = nil, want error")
	}
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		t.Fatalf("destination was destroyed by the failed write (stat err=%v)", err)
	}
}

// TestWriteFileAtomicKeepsOriginalFile is the Windows-only counterpart: a
// read-only destination makes the replace fail, and the previous content must
// still be there afterwards.
func TestWriteFileAtomicKeepsOriginalFile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("read-only destinations are replaceable on POSIX")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("old: true\n"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })

	err := writeFileAtomic(path, []byte("new: true\n"))
	got, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("original file unreadable after the replace attempt: %v", readErr)
	}
	if err != nil && string(got) != "old: true\n" {
		t.Fatalf("failed replace changed the original content: %q", got)
	}
}

func TestRenameWithRetry(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "from")
	to := filepath.Join(dir, "to")
	if err := os.WriteFile(from, []byte("x"), 0o644); err != nil {
		t.Fatalf("seed from: %v", err)
	}
	if err := os.WriteFile(to, []byte("y"), 0o644); err != nil {
		t.Fatalf("seed to: %v", err)
	}
	if err := renameWithRetry(from, to); err != nil {
		t.Fatalf("renameWithRetry: %v", err)
	}
	if _, err := os.Stat(from); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source still exists after rename: %v", err)
	}
	got, err := os.ReadFile(to)
	if err != nil || string(got) != "x" {
		t.Fatalf("destination = %q, %v; want the renamed content", got, err)
	}

	// A failed rename leaves the destination alone.
	if err := renameWithRetry(filepath.Join(dir, "missing"), to); err == nil {
		t.Fatal("rename of a missing source = nil, want error")
	}
	got, err = os.ReadFile(to)
	if err != nil || string(got) != "x" {
		t.Fatalf("destination changed by a failed rename: %q, %v", got, err)
	}
}
