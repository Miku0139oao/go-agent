package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestCronJobContextFromRoundTrip pins that a job's context_from list is
// stored as JSON and read back in order, and that an empty list reads nil.
func TestCronJobContextFromRoundTrip(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	withRefs := &CronJob{
		Name:         "digest",
		ScheduleType: "cron",
		ScheduleExpr: "0 9 * * *",
		Prompt:       "summarize",
		Enabled:      true,
		ContextFrom:  []string{"job-a", "job-b"},
	}
	if err := st.CreateCronJob(ctx, withRefs); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}
	got, err := st.GetCronJob(ctx, withRefs.ID)
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if len(got.ContextFrom) != 2 || got.ContextFrom[0] != "job-a" || got.ContextFrom[1] != "job-b" {
		t.Fatalf("ContextFrom = %v, want [job-a job-b]", got.ContextFrom)
	}

	plain := &CronJob{
		Name:         "plain",
		ScheduleType: "cron",
		ScheduleExpr: "0 9 * * *",
		Prompt:       "nothing",
		Enabled:      true,
	}
	if err := st.CreateCronJob(ctx, plain); err != nil {
		t.Fatalf("CreateCronJob plain: %v", err)
	}
	got, err = st.GetCronJob(ctx, plain.ID)
	if err != nil {
		t.Fatalf("GetCronJob plain: %v", err)
	}
	if got.ContextFrom != nil {
		t.Fatalf("ContextFrom = %v, want nil", got.ContextFrom)
	}
}

// TestCronRunContextRunIDsRoundTrip pins that the dedupe ledger survives
// RecordCronRun -> ListCronRuns and that a run without one reads nil.
func TestCronRunContextRunIDsRoundTrip(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	job := &CronJob{
		Name:         "target",
		ScheduleType: "cron",
		ScheduleExpr: "0 9 * * *",
		Prompt:       "run",
		Enabled:      true,
	}
	if err := st.CreateCronJob(ctx, job); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}

	withLedger := &CronRun{
		JobID:         job.ID,
		StartedAt:     time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC),
		Status:        "ok",
		ContextRunIDs: map[string]int64{"job-a": 7, "job-b": 12},
	}
	if err := st.RecordCronRun(ctx, withLedger); err != nil {
		t.Fatalf("RecordCronRun: %v", err)
	}
	withoutLedger := &CronRun{
		JobID:     job.ID,
		StartedAt: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC),
		Status:    "ok",
	}
	if err := st.RecordCronRun(ctx, withoutLedger); err != nil {
		t.Fatalf("RecordCronRun without ledger: %v", err)
	}

	runs, err := st.ListCronRuns(ctx, job.ID, 10)
	if err != nil {
		t.Fatalf("ListCronRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(runs))
	}
	newest, older := runs[0], runs[1]
	if newest.ContextRunIDs != nil {
		t.Fatalf("newest ledger = %v, want nil", newest.ContextRunIDs)
	}
	if len(older.ContextRunIDs) != 2 || older.ContextRunIDs["job-a"] != 7 || older.ContextRunIDs["job-b"] != 12 {
		t.Fatalf("older ledger = %v", older.ContextRunIDs)
	}
}

// TestLatestSuccessfulCronRun covers the selection rule: newest status "ok",
// older successes ignored, non-ok statuses never returned, ErrNotFound when
// the job never succeeded.
func TestLatestSuccessfulCronRun(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	job := &CronJob{
		Name:         "source",
		ScheduleType: "cron",
		ScheduleExpr: "0 9 * * *",
		Prompt:       "run",
		Enabled:      true,
	}
	if err := st.CreateCronJob(ctx, job); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}

	if _, err := st.LatestSuccessfulCronRun(ctx, job.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty job: err = %v, want ErrNotFound", err)
	}

	first := &CronRun{
		JobID: job.ID, StartedAt: time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC),
		Status: "ok", OutputSummary: "first",
	}
	if err := st.RecordCronRun(ctx, first); err != nil {
		t.Fatalf("RecordCronRun first: %v", err)
	}
	second := &CronRun{
		JobID: job.ID, StartedAt: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC),
		Status: "ok", OutputSummary: "second",
	}
	if err := st.RecordCronRun(ctx, second); err != nil {
		t.Fatalf("RecordCronRun second: %v", err)
	}
	failed := &CronRun{
		JobID: job.ID, StartedAt: time.Date(2026, 3, 3, 9, 0, 0, 0, time.UTC),
		Status: "error", OutputSummary: "failed",
	}
	if err := st.RecordCronRun(ctx, failed); err != nil {
		t.Fatalf("RecordCronRun failed: %v", err)
	}

	got, err := st.LatestSuccessfulCronRun(ctx, job.ID)
	if err != nil {
		t.Fatalf("LatestSuccessfulCronRun: %v", err)
	}
	if got.ID != second.ID || got.OutputSummary != "second" {
		t.Fatalf("latest ok = id %d %q, want id %d %q", got.ID, got.OutputSummary, second.ID, second.OutputSummary)
	}
}

// TestCronContextMalformedJSONFailsClosed pins that corrupt stored context
// columns surface as errors instead of silently dropping references.
func TestCronContextMalformedJSONFailsClosed(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	job := &CronJob{
		Name:         "target",
		ScheduleType: "cron",
		ScheduleExpr: "0 9 * * *",
		Prompt:       "run",
		Enabled:      true,
	}
	if err := st.CreateCronJob(ctx, job); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}
	run := &CronRun{JobID: job.ID, StartedAt: time.Now().UTC(), Status: "ok"}
	if err := st.RecordCronRun(ctx, run); err != nil {
		t.Fatalf("RecordCronRun: %v", err)
	}

	if _, err := st.DB().ExecContext(ctx,
		`UPDATE cron_jobs SET context_from = ? WHERE id = ?`, "{not json", job.ID); err != nil {
		t.Fatalf("corrupt context_from: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE cron_runs SET context_run_ids = ? WHERE id = ?`, "[not json", run.ID); err != nil {
		t.Fatalf("corrupt context_run_ids: %v", err)
	}

	if _, err := st.GetCronJob(ctx, job.ID); err == nil {
		t.Fatal("GetCronJob accepted malformed context_from")
	}
	if _, err := st.ListCronRuns(ctx, job.ID, 10); err == nil {
		t.Fatal("ListCronRuns accepted malformed context_run_ids")
	}
}

// TestMigrateAddsCronContextColumns covers the additive migration: a database
// created before cron_jobs.context_from / cron_runs.context_run_ids existed
// upgrades in place and both new columns work afterwards.
func TestMigrateAddsCronContextColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-cron.db")
	db, err := sql.Open(driverName, path+"?"+dsnPragmas)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	db.SetMaxOpenConns(1)
	legacy := []string{
		`CREATE TABLE cron_jobs (
			id                TEXT PRIMARY KEY,
			name              TEXT NOT NULL,
			schedule_type     TEXT NOT NULL,
			schedule_expr     TEXT NOT NULL,
			prompt            TEXT NOT NULL,
			delivery_platform TEXT DEFAULT '',
			delivery_target   TEXT DEFAULT '',
			allow_dangerous   INTEGER DEFAULT 0,
			enabled           INTEGER DEFAULT 1,
			next_run_at       DATETIME,
			last_run_at       DATETIME,
			last_status       TEXT DEFAULT '',
			created_at        DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE cron_runs (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			job_id         TEXT NOT NULL REFERENCES cron_jobs(id) ON DELETE CASCADE,
			started_at     DATETIME NOT NULL,
			finished_at    DATETIME,
			status         TEXT NOT NULL,
			output_summary TEXT DEFAULT '',
			error          TEXT DEFAULT ''
		)`,
		`INSERT INTO cron_jobs (id, name, schedule_type, schedule_expr, prompt)
			VALUES ('legacy-job', 'legacy', 'cron', '0 9 * * *', 'run')`,
		`INSERT INTO cron_runs (job_id, started_at, status, output_summary)
			VALUES ('legacy-job', '2026-03-01 09:00:00.000000', 'ok', 'legacy output')`,
	}
	for _, stmt := range legacy {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("legacy setup %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(legacy): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	job, err := st.GetCronJob(ctx, "legacy-job")
	if err != nil {
		t.Fatalf("GetCronJob legacy: %v", err)
	}
	if job.ContextFrom != nil {
		t.Fatalf("legacy ContextFrom = %v, want nil", job.ContextFrom)
	}
	runs, err := st.ListCronRuns(ctx, "legacy-job", 10)
	if err != nil {
		t.Fatalf("ListCronRuns legacy: %v", err)
	}
	if len(runs) != 1 || runs[0].ContextRunIDs != nil {
		t.Fatalf("legacy runs = %+v", runs)
	}

	if _, err := st.DB().ExecContext(ctx,
		`UPDATE cron_jobs SET context_from = ? WHERE id = 'legacy-job'`,
		`["other"]`); err != nil {
		t.Fatalf("write context_from after migration: %v", err)
	}
	job, err = st.GetCronJob(ctx, "legacy-job")
	if err != nil {
		t.Fatalf("GetCronJob after update: %v", err)
	}
	if len(job.ContextFrom) != 1 || job.ContextFrom[0] != "other" {
		t.Fatalf("ContextFrom after migration = %v", job.ContextFrom)
	}
}
