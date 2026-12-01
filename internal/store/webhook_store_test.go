package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestWebhookRunRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	received := testTime()

	run := &WebhookRun{HookName: "github-push", ReceivedAt: received, Status: "running"}
	if err := s.RecordWebhookRun(ctx, run); err != nil {
		t.Fatalf("RecordWebhookRun: %v", err)
	}
	if run.ID == 0 {
		t.Fatal("RecordWebhookRun did not fill the ID")
	}

	finished := received.Add(2 * time.Second)
	err := s.FinishWebhookRun(ctx, run.ID, WebhookRunResult{
		Status:     "ok",
		SessionID:  "sess-1",
		Delivered:  true,
		Silent:     false,
		FinishedAt: finished,
		Duration:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("FinishWebhookRun: %v", err)
	}

	runs, err := s.ListWebhookRuns(ctx, "github-push", 10)
	if err != nil {
		t.Fatalf("ListWebhookRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(runs))
	}
	got := runs[0]
	if got.HookName != "github-push" || got.Status != "ok" || got.SessionID != "sess-1" || !got.Delivered || got.Silent {
		t.Fatalf("run = %+v", got)
	}
	if got.Duration != 2*time.Second {
		t.Fatalf("duration = %v", got.Duration)
	}
	if got.FinishedAt == nil || !got.FinishedAt.Equal(finished) {
		t.Fatalf("finished_at = %v, want %v", got.FinishedAt, finished)
	}
	if !got.ReceivedAt.Equal(received) {
		t.Fatalf("received_at = %v, want %v", got.ReceivedAt, received)
	}
}

func TestWebhookRunListOrderAndLimit(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := testTime()
	for i := 0; i < 3; i++ {
		run := &WebhookRun{
			HookName:   "h",
			ReceivedAt: base.Add(time.Duration(i) * time.Second),
			Status:     "ok",
		}
		if err := s.RecordWebhookRun(ctx, run); err != nil {
			t.Fatalf("RecordWebhookRun: %v", err)
		}
	}
	other := &WebhookRun{HookName: "other", ReceivedAt: base.Add(10 * time.Second), Status: "ok"}
	if err := s.RecordWebhookRun(ctx, other); err != nil {
		t.Fatalf("RecordWebhookRun(other): %v", err)
	}

	all, err := s.ListWebhookRuns(ctx, "", 2)
	if err != nil {
		t.Fatalf("ListWebhookRuns: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("limited runs = %d, want 2", len(all))
	}
	if all[0].HookName != "other" {
		t.Fatalf("newest run = %+v, want the other hook", all[0])
	}

	filtered, err := s.ListWebhookRuns(ctx, "h", 0)
	if err != nil {
		t.Fatalf("ListWebhookRuns(h): %v", err)
	}
	if len(filtered) != 3 {
		t.Fatalf("filtered runs = %d, want 3", len(filtered))
	}
	if !filtered[0].ReceivedAt.After(filtered[1].ReceivedAt) {
		t.Fatalf("runs are not newest-first: %v vs %v", filtered[0].ReceivedAt, filtered[1].ReceivedAt)
	}
}

func TestFinishWebhookRunMissingID(t *testing.T) {
	s := openTestStore(t)
	err := s.FinishWebhookRun(context.Background(), 9999, WebhookRunResult{Status: "ok"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// TestMigrateAddsWebhookRuns verifies that opening a database created before
// webhook_runs existed adds the table.
func TestMigrateAddsWebhookRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE legacy_marker (id INTEGER PRIMARY KEY)`); err != nil {
		db.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(legacy): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	run := &WebhookRun{HookName: "legacy", Status: "running"}
	if err := st.RecordWebhookRun(context.Background(), run); err != nil {
		t.Fatalf("RecordWebhookRun after migration: %v", err)
	}
	runs, err := st.ListWebhookRuns(context.Background(), "legacy", 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListWebhookRuns = %d/%v", len(runs), err)
	}
}
