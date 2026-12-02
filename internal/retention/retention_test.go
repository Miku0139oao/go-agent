package retention_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/retention"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

const storeTimeLayout = "2006-01-02 15:04:05.000000"

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func createSession(t *testing.T, st *store.Store, title string) *store.Session {
	t.Helper()
	sess := &store.Session{Source: "cli", Provider: "openai", Model: "gpt-4o", Title: title}
	if err := st.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("create session: %v", err)
	}
	return sess
}

func ageSession(t *testing.T, st *store.Store, id string, at time.Time) {
	t.Helper()
	if _, err := st.DB().Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`,
		at.UTC().Format(storeTimeLayout), id); err != nil {
		t.Fatalf("age session: %v", err)
	}
}

func isArchived(t *testing.T, st *store.Store, id string) bool {
	t.Helper()
	ids, err := st.ArchivedSessionIDs(context.Background(), 0)
	if err != nil {
		t.Fatalf("ArchivedSessionIDs: %v", err)
	}
	return ids[id]
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// seedArtifacts creates one checkpoint turn and one spilled-output log for a
// session and returns their paths.
func seedArtifacts(t *testing.T, home, tmp, sessionID string) (checkpointFile, spillFile string) {
	t.Helper()
	work := t.TempDir()
	source := filepath.Join(work, "edited.txt")
	writeFile(t, source, "original")
	recorder := tools.NewCheckpointRecorder(home, sessionID)
	if recorder == nil {
		t.Fatal("checkpoint recorder disabled")
	}
	if err := recorder.Snapshot("1", source); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	spillFile = filepath.Join(tmp, "tool_"+sessionID+"_call.log")
	writeFile(t, spillFile, "spilled output")
	return filepath.Join(home, "checkpoints", sessionID, "1", "manifest.json"), spillFile
}

func TestSweepDryRunWritesNothing(t *testing.T) {
	st := newStore(t)
	home := t.TempDir()
	tmp := t.TempDir()
	now := time.Now()

	old := createSession(t, st, "old session")
	if err := st.AppendMessage(context.Background(), &store.Message{
		SessionID: old.ID, Role: "user", Content: "old question",
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	ageSession(t, st, old.ID, now.AddDate(0, 0, -90))
	checkpointFile, spillFile := seedArtifacts(t, home, tmp, old.ID)

	report, err := retention.Sweep(context.Background(), retention.Options{
		Store:   st,
		HomeDir: home,
		TmpDir:  tmp,
		Config: config.RetentionConfig{
			ArchiveAfterDays: 30,
			PruneAfterDays:   60,
		},
		Now:    func() time.Time { return now },
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(report.ArchivedIDs) != 1 || report.ArchivedIDs[0] != old.ID {
		t.Fatalf("ArchivedIDs preview = %v", report.ArchivedIDs)
	}
	if len(report.Candidates) != 1 || report.Candidates[0].ID != old.ID {
		t.Fatalf("Candidates = %+v", report.Candidates)
	}
	candidate := report.Candidates[0]
	if candidate.Messages != 1 || candidate.CheckpointBytes == 0 || candidate.SpillBytes == 0 {
		t.Fatalf("candidate sizes = %+v", candidate)
	}

	// Nothing changed: not archived, not pruned, files intact.
	if isArchived(t, st, old.ID) {
		t.Fatal("dry run archived a session")
	}
	if _, err := st.GetSession(context.Background(), old.ID); err != nil {
		t.Fatalf("dry run deleted a session: %v", err)
	}
	if _, err := os.Stat(checkpointFile); err != nil {
		t.Fatalf("dry run removed checkpoint files: %v", err)
	}
	if _, err := os.Stat(spillFile); err != nil {
		t.Fatalf("dry run removed spill files: %v", err)
	}
}

func TestSweepArchivesThenPrunes(t *testing.T) {
	st := newStore(t)
	home := t.TempDir()
	tmp := t.TempDir()
	now := time.Now()

	old := createSession(t, st, "doomed")
	ageSession(t, st, old.ID, now.AddDate(0, 0, -90))
	checkpointFile, spillFile := seedArtifacts(t, home, tmp, old.ID)

	fresh := createSession(t, st, "fresh")

	report, err := retention.Sweep(context.Background(), retention.Options{
		Store:   st,
		HomeDir: home,
		TmpDir:  tmp,
		Config: config.RetentionConfig{
			ArchiveAfterDays: 30,
			PruneAfterDays:   60,
			CheckpointDays:   7,
			SpillDays:        7,
			CronRunDays:      30,
			Vacuum:           "never",
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(report.ArchivedIDs) != 1 || report.ArchivedIDs[0] != old.ID {
		t.Fatalf("ArchivedIDs = %v", report.ArchivedIDs)
	}
	if report.PrunedSessions != 1 {
		t.Fatalf("PrunedSessions = %d, want 1", report.PrunedSessions)
	}
	if report.PrunedMessages != 0 {
		// The old session had no messages; only the archive step touched it.
		t.Fatalf("PrunedMessages = %d", report.PrunedMessages)
	}
	if _, err := st.GetSession(context.Background(), old.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("doomed session still present: %v", err)
	}
	if _, err := st.GetSession(context.Background(), fresh.ID); err != nil {
		t.Fatalf("fresh session was pruned: %v", err)
	}
	if _, err := os.Stat(checkpointFile); !os.IsNotExist(err) {
		t.Fatalf("checkpoint file survived the prune: %v", err)
	}
	if _, err := os.Stat(spillFile); !os.IsNotExist(err) {
		t.Fatalf("spill file survived the prune: %v", err)
	}
	if report.FreedBytes == 0 {
		t.Fatal("FreedBytes = 0 after removing files")
	}
}

func TestSweepHonorsExcludeSessionIDs(t *testing.T) {
	st := newStore(t)
	now := time.Now()
	live := createSession(t, st, "live")
	ageSession(t, st, live.ID, now.AddDate(0, 0, -90))

	report, err := retention.Sweep(context.Background(), retention.Options{
		Store:             st,
		Config:            config.RetentionConfig{ArchiveAfterDays: -1, PruneAfterDays: 60},
		Now:               func() time.Time { return now },
		ExcludeSessionIDs: []string{live.ID},
	})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(report.Candidates) != 0 || report.PrunedSessions != 0 {
		t.Fatalf("excluded session was a candidate: %+v", report)
	}
	if _, err := st.GetSession(context.Background(), live.ID); err != nil {
		t.Fatalf("excluded session was pruned: %v", err)
	}
}

func TestSweepPrunesCronRunsAndAgedFiles(t *testing.T) {
	st := newStore(t)
	home := t.TempDir()
	tmp := t.TempDir()
	now := time.Now()
	ctx := context.Background()

	if _, err := st.DB().Exec(
		`INSERT INTO cron_jobs (id, name, schedule_type, schedule_expr, prompt)
		 VALUES ('job-a', 'job', 'interval', '1h', 'prompt')`); err != nil {
		t.Fatalf("insert cron job: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO cron_runs (job_id, started_at, status) VALUES ('job-a', ?, 'ok')`,
		now.AddDate(0, 0, -40).UTC().Format(storeTimeLayout)); err != nil {
		t.Fatalf("insert cron run: %v", err)
	}

	// An aged checkpoint turn belonging to no session, plus an aged spill log.
	aged := createSession(t, st, "aged artifacts")
	checkpointFile, spillFile := seedArtifacts(t, home, tmp, aged.ID)
	old := now.AddDate(0, 0, -30)
	manifest := filepath.Join(filepath.Dir(checkpointFile), "manifest.json")
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	doc["created_at"] = old.UTC().Format(time.RFC3339Nano)
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, manifest, string(encoded))
	if err := os.Chtimes(filepath.Dir(checkpointFile), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(spillFile, old, old); err != nil {
		t.Fatal(err)
	}

	report, err := retention.Sweep(ctx, retention.Options{
		Store:   st,
		HomeDir: home,
		TmpDir:  tmp,
		Config: config.RetentionConfig{
			ArchiveAfterDays: -1,
			PruneAfterDays:   -1,
			CheckpointDays:   7,
			SpillDays:        7,
			CronRunDays:      30,
			Vacuum:           "never",
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if report.PrunedCronRuns != 1 {
		t.Fatalf("PrunedCronRuns = %d, want 1", report.PrunedCronRuns)
	}
	if report.CheckpointTurns != 1 || report.CheckpointFiles == 0 {
		t.Fatalf("checkpoint sweep = %d turns, %d files", report.CheckpointTurns, report.CheckpointFiles)
	}
	if report.SpillFiles != 1 {
		t.Fatalf("SpillFiles = %d, want 1", report.SpillFiles)
	}
	if _, err := os.Stat(spillFile); !os.IsNotExist(err) {
		t.Fatalf("aged spill file survived: %v", err)
	}
}

func TestVacuumPolicy(t *testing.T) {
	newFileStore := func(t *testing.T) *store.Store {
		t.Helper()
		st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}

	t.Run("auto below threshold does not vacuum", func(t *testing.T) {
		st := newFileStore(t)
		now := time.Now()
		sess := createSession(t, st, "doomed")
		ageSession(t, st, sess.ID, now.AddDate(0, 0, -120))
		report, err := retention.Sweep(context.Background(), retention.Options{
			Store:  st,
			Config: config.RetentionConfig{ArchiveAfterDays: -1, PruneAfterDays: 60, Vacuum: "auto", VacuumMinFreedMB: 1024 * 1024},
			Now:    func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if report.PrunedSessions != 1 {
			t.Fatalf("PrunedSessions = %d", report.PrunedSessions)
		}
		if report.Vacuumed {
			t.Fatal("auto vacuumed below its threshold")
		}
	})

	t.Run("always vacuums", func(t *testing.T) {
		st := newFileStore(t)
		report, err := retention.Sweep(context.Background(), retention.Options{
			Store:  st,
			Config: config.RetentionConfig{ArchiveAfterDays: -1, PruneAfterDays: -1, Vacuum: "always"},
		})
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if !report.Vacuumed {
			t.Fatal("Vacuum=always did not vacuum")
		}
	})

	t.Run("never never vacuums", func(t *testing.T) {
		st := newFileStore(t)
		report, err := retention.Sweep(context.Background(), retention.Options{
			Store:  st,
			Config: config.RetentionConfig{ArchiveAfterDays: -1, PruneAfterDays: -1},
		})
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if report.Vacuumed {
			t.Fatal("default policy vacuumed")
		}
	})
}

func TestRunDailyDisabledIsNoOp(t *testing.T) {
	var logs int
	retention.RunDaily(context.Background(), retention.Options{
		Store:  nil, // a sweep would fail and log
		Config: config.RetentionConfig{Enabled: false},
	}, func(string, ...any) { logs++ })
	if logs != 0 {
		t.Fatalf("disabled RunDaily logged %d time(s)", logs)
	}
}

func TestRunDailyRunsImmediately(t *testing.T) {
	st := newStore(t)
	now := time.Now()
	sess := createSession(t, st, "doomed")
	ageSession(t, st, sess.ID, now.AddDate(0, 0, -120))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logs := make(chan string, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		retention.RunDaily(ctx, retention.Options{
			Store:  st,
			Config: config.RetentionConfig{Enabled: true, IntervalHours: 24, ArchiveAfterDays: -1, PruneAfterDays: 60, Vacuum: "never"},
			Now:    func() time.Time { return now },
		}, func(format string, args ...any) {
			logs <- fmt.Sprintf(format, args...)
		})
	}()
	select {
	case <-logs:
	case <-time.After(5 * time.Second):
		t.Fatal("immediate sweep did not log")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunDaily did not stop after cancel")
	}
}
