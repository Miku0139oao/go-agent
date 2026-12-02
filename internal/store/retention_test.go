package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestMigrateAddsArchivedAt covers the migration-order requirement: the
// archived_at column is added by the ALTER loop, and its index must be created
// only afterwards. A fresh database must open, and a database created before
// archived_at existed must upgrade without "no such column".
func TestMigrateAddsArchivedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open(driverName, path+"?"+dsnPragmas)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE sessions (
		id                TEXT PRIMARY KEY,
		source            TEXT NOT NULL,
		external_chat_id  TEXT DEFAULT '',
		title             TEXT DEFAULT '',
		provider          TEXT NOT NULL,
		model             TEXT NOT NULL,
		working_dir       TEXT DEFAULT '',
		parent_session_id TEXT DEFAULT '',
		input_tokens      INTEGER DEFAULT 0,
		output_tokens     INTEGER DEFAULT 0,
		cache_read_tokens INTEGER DEFAULT 0,
		created_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at        DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		db.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO sessions (id, source, title, provider, model)
		 VALUES ('legacy-session', 'cli', 'old one', 'openai', 'gpt-4o')`,
	); err != nil {
		db.Close()
		t.Fatalf("insert legacy session: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(legacy): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var n int
	if err := st.DB().QueryRow(
		`SELECT COUNT(1) FROM pragma_table_info('sessions') WHERE name = 'archived_at'`,
	).Scan(&n); err != nil {
		t.Fatalf("pragma_table_info: %v", err)
	}
	if n != 1 {
		t.Fatal("archived_at column missing after migration")
	}
	if err := st.DB().QueryRow(
		`SELECT COUNT(1) FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_archived'`,
	).Scan(&n); err != nil {
		t.Fatalf("sqlite_master: %v", err)
	}
	if n != 1 {
		t.Fatal("idx_sessions_archived missing after migration")
	}

	// The legacy row is unarchived and can be archived after the upgrade.
	ids, err := st.ArchivedSessionIDs(context.Background(), 0)
	if err != nil || len(ids) != 0 {
		t.Fatalf("ArchivedSessionIDs = %v, %v", ids, err)
	}
	changed, err := st.ArchiveSession(context.Background(), "legacy-session", testTime())
	if err != nil || !changed {
		t.Fatalf("ArchiveSession = %v, %v", changed, err)
	}
}

func TestArchiveSessionRoundTrip(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, st, "cli")

	changed, err := st.ArchiveSession(ctx, sess.ID, testTime())
	if err != nil || !changed {
		t.Fatalf("ArchiveSession = %v, %v", changed, err)
	}
	changed, err = st.ArchiveSession(ctx, sess.ID, testTime())
	if err != nil || changed {
		t.Fatalf("second ArchiveSession = %v, %v (want false, nil)", changed, err)
	}
	ids, err := st.ArchivedSessionIDs(ctx, 0)
	if err != nil || !ids[sess.ID] {
		t.Fatalf("ArchivedSessionIDs = %v, %v", ids, err)
	}

	changed, err = st.UnarchiveSession(ctx, sess.ID)
	if err != nil || !changed {
		t.Fatalf("UnarchiveSession = %v, %v", changed, err)
	}
	changed, err = st.UnarchiveSession(ctx, sess.ID)
	if err != nil || changed {
		t.Fatalf("second UnarchiveSession = %v, %v (want false, nil)", changed, err)
	}

	if _, err := st.ArchiveSession(ctx, "missing", testTime()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ArchiveSession(missing) = %v, want ErrNotFound", err)
	}
	if _, err := st.UnarchiveSession(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UnarchiveSession(missing) = %v, want ErrNotFound", err)
	}
}

func TestListVisibleSessionsHidesArchived(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	keep := mustCreateSession(t, st, "cli")
	archived := mustCreateSession(t, st, "cli")
	also := mustCreateSession(t, st, "discord")
	if _, err := st.ArchiveSession(ctx, archived.ID, testTime()); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}

	visible, err := st.ListVisibleSessions(ctx, 50, 0)
	if err != nil {
		t.Fatalf("ListVisibleSessions: %v", err)
	}
	if len(visible) != 2 {
		t.Fatalf("visible sessions = %d, want 2", len(visible))
	}
	for _, sess := range visible {
		if sess.ID == archived.ID {
			t.Fatal("archived session leaked into ListVisibleSessions")
		}
	}
	_ = keep
	_ = also

	all, err := st.ListSessions(ctx, 50, 0)
	if err != nil || len(all) != 3 {
		t.Fatalf("ListSessions = %d, %v (want 3)", len(all), err)
	}
}

func TestArchiveIdleSessions(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	old := testTime().AddDate(0, 0, -60)
	now := testTime()

	oldSess := mustCreateSession(t, st, "cli")
	oldSess.UpdatedAt = old
	if _, err := st.DB().Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`,
		formatDBTime(old), oldSess.ID); err != nil {
		t.Fatalf("age session: %v", err)
	}
	recent := mustCreateSession(t, st, "cli")
	_ = recent
	already := mustCreateSession(t, st, "cli")
	if _, err := st.ArchiveSession(ctx, already.ID, old); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}

	cutoff := now.AddDate(0, 0, -30)
	preview, err := st.ListArchivableSessions(ctx, cutoff)
	if err != nil {
		t.Fatalf("ListArchivableSessions: %v", err)
	}
	if len(preview) != 1 || preview[0] != oldSess.ID {
		t.Fatalf("archivable preview = %v, want [%s]", preview, oldSess.ID)
	}

	archived, err := st.ArchiveIdleSessions(ctx, cutoff)
	if err != nil {
		t.Fatalf("ArchiveIdleSessions: %v", err)
	}
	if len(archived) != 1 || archived[0] != oldSess.ID {
		t.Fatalf("archived = %v, want [%s]", archived, oldSess.ID)
	}

	ids, err := st.ArchivedSessionIDs(ctx, 0)
	if err != nil {
		t.Fatalf("ArchivedSessionIDs: %v", err)
	}
	if !ids[oldSess.ID] || !ids[already.ID] {
		t.Fatalf("archived ids = %v", ids)
	}
	if ids[recent.ID] {
		t.Fatal("recent session was archived")
	}

	// Idempotent: nothing left to archive.
	again, err := st.ArchiveIdleSessions(ctx, cutoff)
	if err != nil || len(again) != 0 {
		t.Fatalf("second ArchiveIdleSessions = %v, %v", again, err)
	}
}

func TestListRetentionCandidates(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	old := testTime().AddDate(0, 0, -120)
	now := testTime()

	aged := mustCreateSession(t, st, "cli")
	mustAppend(t, st, aged.ID, "user", "old question")
	mustAppend(t, st, aged.ID, "assistant", "old answer")
	if _, err := st.DB().Exec(
		`INSERT INTO subagent_jobs (id, session_id, goal, status, created_at, updated_at)
		 VALUES ('job-1', ?, 'goal', 'done', ?, ?)`,
		aged.ID, formatDBTime(now), formatDBTime(now)); err != nil {
		t.Fatalf("insert subagent job: %v", err)
	}
	// Age the session after appending: AppendMessage bumps updated_at, which
	// is exactly the live-session behavior the cutoff must observe.
	if _, err := st.DB().Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`,
		formatDBTime(old), aged.ID); err != nil {
		t.Fatalf("age session: %v", err)
	}

	recent := mustCreateSession(t, st, "cli")

	candidates, err := st.ListRetentionCandidates(ctx, now.AddDate(0, 0, -90), 0, 0)
	if err != nil {
		t.Fatalf("ListRetentionCandidates: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidates = %+v, want 1", candidates)
	}
	got := candidates[0]
	if got.ID != aged.ID || got.Messages != 2 || got.SubagentJobs != 1 {
		t.Fatalf("candidate = %+v", got)
	}
	if got.ArchivedAt.IsZero() == false {
		t.Fatalf("unarchived candidate ArchivedAt = %s, want zero", got.ArchivedAt)
	}

	// max_sessions overflow only considers archived sessions and never the
	// newest N, so a recent unarchived session beyond the cap is safe.
	archivedOld := mustCreateSession(t, st, "cli")
	if _, err := st.DB().Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`,
		formatDBTime(old.AddDate(0, 0, -10)), archivedOld.ID); err != nil {
		t.Fatalf("age session: %v", err)
	}
	if _, err := st.ArchiveSession(ctx, archivedOld.ID, old); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}
	overflow, err := st.ListRetentionCandidates(ctx, time.Time{}, 2, 0)
	if err != nil {
		t.Fatalf("overflow candidates: %v", err)
	}
	// max_sessions=2 protects the two newest (recent, aged in some order);
	// only archived sessions qualify, so exactly archivedOld may appear.
	for _, candidate := range overflow {
		if candidate.ID == recent.ID {
			t.Fatal("recent session appeared in the max_sessions overflow")
		}
		if candidate.ArchivedAt.IsZero() {
			t.Fatalf("overflow included an unarchived session: %+v", candidate)
		}
	}
	if len(overflow) != 1 || overflow[0].ID != archivedOld.ID {
		t.Fatalf("overflow = %+v, want [archivedOld]", overflow)
	}

	// The aged set and the overflow set dedupe.
	archivedAged := mustCreateSession(t, st, "cli")
	if _, err := st.DB().Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`,
		formatDBTime(old), archivedAged.ID); err != nil {
		t.Fatalf("age session: %v", err)
	}
	if _, err := st.ArchiveSession(ctx, archivedAged.ID, old); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}
	both, err := st.ListRetentionCandidates(ctx, now.AddDate(0, 0, -90), 2, 0)
	if err != nil {
		t.Fatalf("combined candidates: %v", err)
	}
	seen := make(map[string]int)
	for _, candidate := range both {
		seen[candidate.ID]++
	}
	if seen[archivedAged.ID] != 1 {
		t.Fatalf("archivedAged appears %d times, want 1", seen[archivedAged.ID])
	}
	if _, ok := seen[aged.ID]; !ok {
		t.Fatalf("aged session missing from combined candidates: %+v", both)
	}
}

func TestPruneSessions(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	victim := mustCreateSession(t, st, "cli")
	survivor := mustCreateSession(t, st, "cli")

	mustAppend(t, st, victim.ID, "user", "delete me")
	answer := mustAppend(t, st, victim.ID, "assistant", "deleted answer")
	mustAppend(t, st, victim.ID, "user", "surviving question")

	if _, err := st.DB().Exec(
		`INSERT INTO subagent_jobs (id, session_id, goal, status, created_at, updated_at)
		 VALUES ('job-victim', ?, 'goal', 'done', ?, ?)`,
		victim.ID, formatDBTime(testTime()), formatDBTime(testTime())); err != nil {
		t.Fatalf("insert subagent job: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO message_embeddings (message_id, model, dim, vector, updated_at)
		 VALUES (?, 'embed', 2, ?, ?)`,
		answer.ID, []byte{0, 0, 0, 0}, formatDBTime(testTime())); err != nil {
		t.Fatalf("insert embedding: %v", err)
	}
	if err := st.RecordUsage(ctx, UsageEntry{
		Source: "test", SessionID: victim.ID, Provider: "openai", Model: "gpt-4o",
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	result, err := st.PruneSessions(ctx, []string{victim.ID, victim.ID, "", "missing"})
	if err != nil {
		t.Fatalf("PruneSessions: %v", err)
	}
	if result.Sessions != 1 || result.Messages != 3 || result.SubagentJobs != 1 {
		t.Fatalf("PruneResult = %+v", result)
	}

	if _, err := st.GetSession(ctx, victim.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("victim still present: %v", err)
	}
	if _, err := st.GetSession(ctx, survivor.ID); err != nil {
		t.Fatalf("survivor missing: %v", err)
	}
	var embeddings int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM message_embeddings`).Scan(&embeddings); err != nil {
		t.Fatalf("count embeddings: %v", err)
	}
	if embeddings != 0 {
		t.Fatalf("message_embeddings = %d, want 0 (cascade)", embeddings)
	}
	hits, err := st.SearchMessages(ctx, "delete", "", 10)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	for _, hit := range hits {
		if hit.SessionID == victim.ID {
			t.Fatalf("pruned session still in FTS: %+v", hit)
		}
	}
	var usage int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM usage_ledger WHERE session_id = ?`, victim.ID).
		Scan(&usage); err != nil {
		t.Fatalf("count usage: %v", err)
	}
	if usage == 0 {
		t.Fatal("usage_ledger rows were removed; they must be kept for accounting")
	}

	empty, err := st.PruneSessions(ctx, nil)
	if err != nil || empty != (PruneResult{}) {
		t.Fatalf("PruneSessions(nil) = %+v, %v", empty, err)
	}
}

func TestPruneCronRunsBefore(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	now := testTime()
	if _, err := st.DB().Exec(
		`INSERT INTO cron_jobs (id, name, schedule_type, schedule_expr, prompt)
		 VALUES ('job-a', 'job', 'interval', '1h', 'prompt')`); err != nil {
		t.Fatalf("insert cron job: %v", err)
	}
	for _, started := range []time.Time{now.AddDate(0, 0, -40), now.AddDate(0, 0, -2)} {
		if _, err := st.DB().Exec(
			`INSERT INTO cron_runs (job_id, started_at, status) VALUES ('job-a', ?, 'ok')`,
			formatDBTime(started)); err != nil {
			t.Fatalf("insert cron run: %v", err)
		}
	}

	removed, err := st.PruneCronRunsBefore(ctx, now.AddDate(0, 0, -30))
	if err != nil {
		t.Fatalf("PruneCronRunsBefore: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	var left int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM cron_runs`).Scan(&left); err != nil {
		t.Fatalf("count cron runs: %v", err)
	}
	if left != 1 {
		t.Fatalf("cron_runs left = %d, want 1", left)
	}
}

func TestFreelistAndVacuum(t *testing.T) {
	// In-memory databases are a no-op.
	mem := openTestStore(t)
	if before, after, err := mem.Vacuum(context.Background()); err != nil || before != 0 || after != 0 {
		t.Fatalf("Vacuum(:memory:) = %d, %d, %v", before, after, err)
	}

	path := filepath.Join(t.TempDir(), "vacuum.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	keep := mustCreateSession(t, st, "cli")
	doomed := mustCreateSession(t, st, "cli")
	for i := 0; i < 20; i++ {
		mustAppend(t, st, doomed.ID, "user", "padding padding padding padding")
	}
	if _, err := st.PruneSessions(ctx, []string{doomed.ID}); err != nil {
		t.Fatalf("PruneSessions: %v", err)
	}

	if _, err := st.FreelistBytes(ctx); err != nil {
		t.Fatalf("FreelistBytes: %v", err)
	}
	before, after, err := st.Vacuum(ctx)
	if err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	if before <= 0 || after <= 0 {
		t.Fatalf("Vacuum sizes = %d -> %d, want positive file sizes", before, after)
	}
	if _, err := st.GetSession(ctx, keep.ID); err != nil {
		t.Fatalf("session lost after vacuum: %v", err)
	}
}
