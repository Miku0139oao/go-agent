package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStagedWriterNeverTouchesFiles(t *testing.T) {
	dir := t.TempDir()
	base := New(dir, 0, 0)
	if _, err := base.Add(TargetMemory, "existing fact"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	before, _, err := base.Read(TargetMemory)
	if err != nil {
		t.Fatal(err)
	}

	staged := NewStagedWriter(base, PendingDir(dir))
	if !staged.Staged() {
		t.Fatal("StagedWriter.Staged() = false")
	}
	if _, err := staged.Add(TargetUser, "prefers dark mode"); err != nil {
		t.Fatalf("staged Add: %v", err)
	}
	if _, err := staged.Replace(TargetMemory, "existing fact", "updated fact"); err != nil {
		t.Fatalf("staged Replace: %v", err)
	}
	if _, err := staged.Remove(TargetMemory, "existing"); err != nil {
		t.Fatalf("staged Remove: %v", err)
	}

	after, _, err := base.Read(TargetMemory)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("staged writes changed MEMORY.md:\nbefore %q\nafter %q", before, after)
	}
	if user, _, _ := base.Read(TargetUser); strings.Contains(user, "dark mode") {
		t.Fatalf("staged write reached USER.md: %q", user)
	}

	ops, err := ListPendingOperations(PendingDir(dir))
	if err != nil {
		t.Fatalf("ListPendingOperations: %v", err)
	}
	if len(ops) != 3 {
		t.Fatalf("pending ops = %d, want 3", len(ops))
	}
	if ops[0].Action != PendingAdd || ops[0].Target != TargetUser ||
		!strings.Contains(ops[0].Diff(), "prefers dark mode") {
		t.Fatalf("op[0] = %+v diff=%q", ops[0], ops[0].Diff())
	}

	// Validation still applies at staging time.
	if _, err := staged.Add(TargetMemory, "   "); err == nil {
		t.Fatal("staged Add accepted an empty entry")
	}
	if _, err := staged.Add(Target("bogus"), "x"); err == nil {
		t.Fatal("staged Add accepted an invalid target")
	}
}

func TestApplyPendingOperation(t *testing.T) {
	dir := t.TempDir()
	base := New(dir, 0, 0)
	pending := PendingDir(dir)

	op, err := WritePendingOperation(pending, PendingOp{Target: TargetMemory, Action: PendingAdd, Content: "uses postgres 16"})
	if err != nil {
		t.Fatalf("WritePendingOperation: %v", err)
	}
	if _, err := ApplyPendingOperation(base, pending, op); err != nil {
		t.Fatalf("ApplyPendingOperation: %v", err)
	}
	content, stats, err := base.Read(TargetMemory)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "uses postgres 16") || stats.EntryCount != 1 {
		t.Fatalf("memory after apply = %q (%+v)", content, stats)
	}
	if ops, _ := ListPendingOperations(pending); len(ops) != 0 {
		t.Fatalf("pending file survived apply: %d ops", len(ops))
	}

	// A failing application keeps the pending file for retry.
	bad, err := WritePendingOperation(pending, PendingOp{Target: TargetUser, Action: PendingRemove, OldText: "not there"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPendingOperation(base, pending, bad); err == nil {
		t.Fatal("ApplyPendingOperation removed a nonexistent entry without error")
	}
	if ops, _ := ListPendingOperations(pending); len(ops) != 1 || ops[0].ID != bad.ID {
		t.Fatalf("failed apply did not keep its pending op: %+v", ops)
	}

	// Discard removes it.
	if err := RemovePendingOperation(pending, bad.ID); err != nil {
		t.Fatalf("RemovePendingOperation: %v", err)
	}
	if ops, _ := ListPendingOperations(pending); len(ops) != 0 {
		t.Fatalf("discard left ops: %+v", ops)
	}
}

func TestPendingOperationIDsAndFiles(t *testing.T) {
	dir := t.TempDir()
	pending := PendingDir(dir)

	op, err := WritePendingOperation(pending, PendingOp{Target: TargetMemory, Action: PendingAdd, Content: "- x"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(pending, op.ID+".json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("pending file missing: %v", err)
	}
	// Windows does not model POSIX permission bits; check them elsewhere.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("pending file mode = %v, want 0600", info.Mode().Perm())
	}

	// Path traversal in IDs is rejected.
	if _, err := LoadPendingOperation(pending, "../escape"); err == nil {
		t.Fatal("LoadPendingOperation accepted a traversal id")
	}
	if err := RemovePendingOperation(pending, "a/b"); err == nil {
		t.Fatal("RemovePendingOperation accepted a traversal id")
	}
	if _, err := LoadPendingOperation(pending, "missing"); err == nil {
		t.Fatal("LoadPendingOperation accepted a missing id")
	}

	// Unknown actions are refused.
	if _, err := WritePendingOperation(pending, PendingOp{Target: TargetMemory, Action: "explode"}); err == nil {
		t.Fatal("WritePendingOperation accepted an unknown action")
	}
}

func TestPendingOperationsKeepInsertionOrder(t *testing.T) {
	dir := t.TempDir()
	pending := PendingDir(dir)
	for i := 0; i < 8; i++ {
		if _, err := WritePendingOperation(pending, PendingOp{
			Target:  TargetUser,
			Action:  PendingAdd,
			Content: fmt.Sprintf("fact %d", i),
		}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	ops, err := ListPendingOperations(pending)
	if err != nil {
		t.Fatalf("ListPendingOperations: %v", err)
	}
	if len(ops) != 8 {
		t.Fatalf("ops = %d, want 8", len(ops))
	}
	for i, op := range ops {
		if want := fmt.Sprintf("fact %d", i); op.Content != want {
			t.Fatalf("op[%d].Content = %q, want %q (operations must list in creation order even when timestamps tie)", i, op.Content, want)
		}
	}
}
