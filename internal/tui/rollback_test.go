package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRollbackSlashCommand(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	session := NewSession(env.opts)
	recorder := env.opts.Runner.Checkpoints()
	if recorder == nil {
		t.Fatal("test runner has no checkpoint recorder")
	}

	path := filepath.Join(env.workDir, "app.txt")
	if err := os.WriteFile(path, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Snapshot("77", path); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := os.WriteFile(path, []byte("after"), 0o644); err != nil {
		t.Fatal(err)
	}

	handled, output, _, err := HandleSlashCommand(context.Background(), session, "/rollback list")
	if !handled || err != nil {
		t.Fatalf("list: handled=%v err=%v", handled, err)
	}
	if !strings.Contains(output, "turn 77") || !strings.Contains(output, "1 file(s)") {
		t.Fatalf("list output = %q", output)
	}

	_, output, _, err = HandleSlashCommand(context.Background(), session, "/rollback 77")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if !strings.Contains(output, "rolled back turn 77") || !strings.Contains(output, "restored "+path) {
		t.Fatalf("rollback output = %q", output)
	}
	if data, _ := os.ReadFile(path); string(data) != "before" {
		t.Fatalf("file after rollback = %q", data)
	}

	// With no argument and no remaining snapshots there is nothing to do.
	_, output, _, err = HandleSlashCommand(context.Background(), session, "/rollback")
	if err != nil {
		t.Fatalf("empty rollback: %v", err)
	}
	if !strings.Contains(output, "no file checkpoints") {
		t.Fatalf("empty rollback output = %q", output)
	}
}

func TestRollbackRejectsPathTraversal(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	session := NewSession(env.opts)
	if _, _, _, err := HandleSlashCommand(context.Background(), session, "/rollback ../escape"); err == nil {
		t.Fatal("rollback accepted a traversal turn id")
	}
}

func TestRollbackUsage(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	session := NewSession(env.opts)
	if _, _, _, err := HandleSlashCommand(context.Background(), session, "/rollback 1 2"); err == nil {
		t.Fatal("rollback accepted multiple arguments")
	}
}
