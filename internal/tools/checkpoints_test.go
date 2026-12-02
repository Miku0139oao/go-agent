package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCheckpointRecorderRestoresExistingAndRemovesNew(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	recorder := NewCheckpointRecorder(home, "session-1")
	if recorder == nil {
		t.Fatal("recorder is nil")
	}
	existing := filepath.Join(work, "app.go")
	created := filepath.Join(work, "new", "file.txt")
	mustWrite(t, existing, "original")

	if err := recorder.Snapshot("12", existing); err != nil {
		t.Fatalf("snapshot existing: %v", err)
	}
	if err := recorder.Snapshot("12", created); err != nil {
		t.Fatalf("snapshot missing: %v", err)
	}
	// The first snapshot of a path wins within a turn, even as it changes.
	mustWrite(t, existing, "changed")
	if err := recorder.Snapshot("12", existing); err != nil {
		t.Fatalf("second snapshot: %v", err)
	}
	mustWrite(t, created, "created later")

	turns, err := recorder.ListTurns()
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if len(turns) != 1 || turns[0].TurnID != "12" || turns[0].Files != 2 {
		t.Fatalf("turns = %+v", turns)
	}

	report, err := recorder.RestoreTurn("12")
	if err != nil {
		t.Fatalf("RestoreTurn: %v", err)
	}
	if len(report.Restored) != 1 || report.Restored[0] != existing {
		t.Fatalf("restored = %v", report.Restored)
	}
	if len(report.Removed) != 1 || report.Removed[0] != created {
		t.Fatalf("removed = %v", report.Removed)
	}
	if got := mustRead(t, existing); got != "original" {
		t.Fatalf("restored content = %q", got)
	}
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Fatalf("created file still exists: %v", err)
	}
	if turns, _ := recorder.ListTurns(); len(turns) != 0 {
		t.Fatalf("turn snapshots not cleaned up: %+v", turns)
	}
	if _, err := recorder.RestoreTurn("12"); err == nil {
		t.Fatal("rollback of a consumed turn succeeded")
	}
}

func TestCheckpointRecorderSkipsLargeFiles(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	recorder := NewCheckpointRecorder(home, "session-1")
	path := filepath.Join(work, "big.bin")
	big := strings.Repeat("x", int(MaxCheckpointFileBytes)+1)
	mustWrite(t, path, big)

	if err := recorder.Snapshot("3", path); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	turns, _ := recorder.ListTurns()
	if len(turns) != 1 || turns[0].Skipped != 1 {
		t.Fatalf("turns = %+v", turns)
	}
	mustWrite(t, path, "replaced with small content")
	report, err := recorder.RestoreTurn("3")
	if err != nil {
		t.Fatalf("RestoreTurn: %v", err)
	}
	if len(report.Skipped) != 1 || !strings.Contains(report.Skipped[0], "larger than") {
		t.Fatalf("skipped = %v", report.Skipped)
	}
	if got := mustRead(t, path); got != "replaced with small content" {
		t.Fatalf("oversized file was modified by rollback: %q", got)
	}
}

func TestCheckpointRecorderRestoresSymlink(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	recorder := NewCheckpointRecorder(home, "session-1")
	target := filepath.Join(work, "target.txt")
	mustWrite(t, target, "target")
	link := filepath.Join(work, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if err := recorder.Snapshot("5", link); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, link, "replacement file")
	report, err := recorder.RestoreTurn("5")
	if err != nil || len(report.Errors) != 0 {
		t.Fatalf("RestoreTurn: %v %+v", err, report)
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("link not restored: %v mode=%v", err, info.Mode())
	}
	if got, _ := os.Readlink(link); got != target {
		t.Fatalf("link target = %q", got)
	}
}

func TestCheckpointRecorderLatestAndOrdering(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	recorder := NewCheckpointRecorder(home, "session-1")
	path := filepath.Join(work, "a.txt")
	mustWrite(t, path, "one")
	for _, turn := range []string{"2", "10", "9"} {
		if err := recorder.Snapshot(turn, path); err != nil {
			t.Fatal(err)
		}
		// Touch different content so each turn's snapshot is independent.
		mustWrite(t, path, "turn-"+turn)
	}
	turns, err := recorder.ListTurns()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, turn := range turns {
		ids = append(ids, turn.TurnID)
	}
	if strings.Join(ids, ",") != "10,9,2" {
		t.Fatalf("turn order = %v", ids)
	}
	latest, ok := recorder.LatestTurn()
	if !ok || latest.TurnID != "10" {
		t.Fatalf("latest = %+v ok=%v", latest, ok)
	}
}

func TestCheckpointRecorderRejectsBadTurnIDs(t *testing.T) {
	home := t.TempDir()
	recorder := NewCheckpointRecorder(home, "session-1")
	for _, turn := range []string{"", ".", "..", "../x", "a/b", `a\b`} {
		if err := recorder.Snapshot(turn, filepath.Join(t.TempDir(), "x")); err == nil {
			t.Fatalf("Snapshot accepted turn id %q", turn)
		}
		if _, err := recorder.RestoreTurn(turn); err == nil {
			t.Fatalf("RestoreTurn accepted turn id %q", turn)
		}
	}
}

func TestCheckpointRecorderNilAndEmptyHome(t *testing.T) {
	if rec := NewCheckpointRecorder("", "s"); rec != nil {
		t.Fatal("recorder created without a home")
	}
	if rec := NewCheckpointRecorder(t.TempDir(), ""); rec != nil {
		t.Fatal("recorder created without a session")
	}
	var rec *CheckpointRecorder
	if err := rec.Snapshot("1", "x"); err != nil {
		t.Fatalf("nil recorder Snapshot: %v", err)
	}
	if _, err := rec.RestoreTurn("1"); err == nil {
		t.Fatal("nil recorder restore succeeded")
	}
}

func TestCheckpointHookSnapshotsWriteFile(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	recorder := NewCheckpointRecorder(home, "session-1")
	path := filepath.Join(work, "notes.md")
	mustWrite(t, path, "v1")

	ctx := WithCheckpointHook(context.Background(), func(p string) error {
		return recorder.Snapshot("7", p)
	})
	tool := NewWriteFileTool(work)
	args, _ := json.Marshal(map[string]string{"path": "notes.md", "content": "v2"})
	if _, err := tool.Execute(ctx, args); err != nil {
		t.Fatalf("write_file: %v", err)
	}
	if got := mustRead(t, path); got != "v2" {
		t.Fatalf("content after write = %q", got)
	}
	// A second identical write is a no-op and adds no checkpoint.
	if _, err := tool.Execute(ctx, args); err != nil {
		t.Fatalf("second write_file: %v", err)
	}
	if turns, _ := recorder.ListTurns(); len(turns) != 1 || turns[0].Files != 1 {
		t.Fatalf("turns after no-op write = %+v", turns)
	}

	patch := NewPatchFileTool(work)
	patchArgs, _ := json.Marshal(map[string]string{
		"path": "notes.md", "old_string": "v2", "new_string": "v3",
	})
	if _, err := patch.Execute(ctx, patchArgs); err != nil {
		t.Fatalf("patch: %v", err)
	}
	if got := mustRead(t, path); got != "v3" {
		t.Fatalf("content after patch = %q", got)
	}
	// Same turn: the patch reuses the snapshot taken before the write.
	if _, err := recorder.RestoreTurn("7"); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, path); got != "v1" {
		t.Fatalf("content after rollback = %q", got)
	}
}

func TestCheckpointHookErrorBlocksWrite(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "keep.txt")
	mustWrite(t, path, "unchanged")
	ctx := WithCheckpointHook(context.Background(), func(string) error {
		return os.ErrPermission
	})
	tool := NewWriteFileTool(work)
	args, _ := json.Marshal(map[string]string{"path": "keep.txt", "content": "changed"})
	if _, err := tool.Execute(ctx, args); err == nil {
		t.Fatal("write proceeded despite a failing checkpoint hook")
	}
	if got := mustRead(t, path); got != "unchanged" {
		t.Fatalf("file changed despite hook error: %q", got)
	}
}

func TestCheckpointRetentionHelpers(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	fileA := filepath.Join(work, "a.txt")
	mustWrite(t, fileA, "hello")

	recA := NewCheckpointRecorder(home, "sess-1")
	if recA == nil {
		t.Fatal("recorder is nil")
	}
	if err := recA.Snapshot("1", fileA); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	fileB := filepath.Join(work, "b.txt")
	mustWrite(t, fileB, "world")
	recB := NewCheckpointRecorder(home, "sess-2")
	if err := recB.Snapshot("1", fileB); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	// Backdate sess-2's turn so the age sweep has a target.
	manifestPath := filepath.Join(home, checkpointDirName, "sess-2", "1", "manifest.json")
	var manifest checkpointManifest
	if err := json.Unmarshal([]byte(mustRead(t, manifestPath)), &manifest); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	manifest.CreatedAt = time.Now().AddDate(0, 0, -30)
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	mustWrite(t, manifestPath, string(data))

	files, size, err := CheckpointUsage(home, "sess-1")
	if err != nil || files == 0 || size == 0 {
		t.Fatalf("CheckpointUsage = %d, %d, %v", files, size, err)
	}

	turns, prunedFiles, prunedSize, err := PruneCheckpoints(home, time.Now().AddDate(0, 0, -7))
	if err != nil {
		t.Fatalf("PruneCheckpoints: %v", err)
	}
	if turns != 1 || prunedFiles == 0 || prunedSize == 0 {
		t.Fatalf("PruneCheckpoints = %d turns, %d files, %d bytes", turns, prunedFiles, prunedSize)
	}
	if _, err := os.Lstat(filepath.Join(home, checkpointDirName, "sess-2", "1")); !os.IsNotExist(err) {
		t.Fatalf("old turn not removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, checkpointDirName, "sess-1", "1", "manifest.json")); err != nil {
		t.Fatalf("fresh turn was removed: %v", err)
	}

	files, size, err = RemoveSessionCheckpoints(home, "sess-1")
	if err != nil || files == 0 || size == 0 {
		t.Fatalf("RemoveSessionCheckpoints = %d, %d, %v", files, size, err)
	}
	if files, _, err := CheckpointUsage(home, "sess-1"); err != nil || files != 0 {
		t.Fatalf("usage after removal = %d, %v", files, err)
	}

	// A traversal-shaped session id is sanitized, never escaped.
	outside := filepath.Join(home, "checkpoints-evil")
	mustWrite(t, filepath.Join(outside, "keep"), "keep")
	if _, _, err := RemoveSessionCheckpoints(home, "../checkpoints-evil"); err != nil {
		t.Fatalf("sanitized removal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatalf("sanitized removal escaped the checkpoint root: %v", err)
	}
}

func TestCheckpointRetentionRefusesSymlinkedRoot(t *testing.T) {
	home := t.TempDir()
	target := t.TempDir()
	mustWrite(t, filepath.Join(target, "x"), "x")
	if err := os.Symlink(target, filepath.Join(home, checkpointDirName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, _, err := RemoveSessionCheckpoints(home, "sess"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("RemoveSessionCheckpoints = %v, want symlink refusal", err)
	}
	if _, _, _, err := PruneCheckpoints(home, time.Now().AddDate(0, 0, -7)); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("PruneCheckpoints = %v, want symlink refusal", err)
	}
	if _, err := os.Stat(filepath.Join(target, "x")); err != nil {
		t.Fatal("symlink target content was touched")
	}
}
