package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestMigrateAddsCronGateColumns upgrades a database created before pre_check
// and script existed and verifies both the ALTER and the round-trip.
func TestMigrateAddsCronGateColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	_, err = db.Exec(`CREATE TABLE cron_jobs (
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
	)`)
	if err != nil {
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

	next := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	want := &CronJob{
		Name:         "gate",
		ScheduleType: "cron",
		ScheduleExpr: "0 9 * * *",
		Prompt:       "prompt",
		PreCheck:     "exit 0",
		Script:       "echo hi",
		Enabled:      true,
		NextRunAt:    &next,
	}
	if err := st.CreateCronJob(context.Background(), want); err != nil {
		t.Fatalf("CreateCronJob after migration: %v", err)
	}
	got, err := st.GetCronJob(context.Background(), want.ID)
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if got.PreCheck != want.PreCheck || got.Script != want.Script {
		t.Fatalf("gate columns = (%q, %q), want (%q, %q)", got.PreCheck, got.Script, want.PreCheck, want.Script)
	}
}
