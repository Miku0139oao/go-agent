package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func storeBoolPtr(v bool) *bool { return &v }

// TestCronJobDeliverRawRoundTrip pins the tri-state column: NULL (unset, keeps
// inheriting the runtime default), explicit true and explicit false must all
// survive a write/read cycle and JSON encoding distinctly.
func TestCronJobDeliverRawRoundTrip(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	cases := []struct {
		name string
		raw  *bool
	}{
		{"unset", nil},
		{"explicit true", storeBoolPtr(true)},
		{"explicit false", storeBoolPtr(false)},
	}
	ids := make(map[string]string, len(cases))
	for _, tc := range cases {
		job := &CronJob{
			Name:         tc.name,
			ScheduleType: "cron",
			ScheduleExpr: "0 9 * * *",
			Prompt:       "p",
			Enabled:      true,
			DeliverRaw:   tc.raw,
		}
		if err := st.CreateCronJob(ctx, job); err != nil {
			t.Fatalf("CreateCronJob(%s): %v", tc.name, err)
		}
		got, err := st.GetCronJob(ctx, job.ID)
		if err != nil {
			t.Fatalf("GetCronJob(%s): %v", tc.name, err)
		}
		switch {
		case tc.raw == nil && got.DeliverRaw != nil:
			t.Fatalf("%s round-trip = %v, want nil", tc.name, *got.DeliverRaw)
		case tc.raw != nil && got.DeliverRaw == nil:
			t.Fatalf("%s round-trip = nil, want %v", tc.name, *tc.raw)
		case tc.raw != nil && *got.DeliverRaw != *tc.raw:
			t.Fatalf("%s round-trip = %v, want %v", tc.name, *got.DeliverRaw, *tc.raw)
		}
		ids[tc.name] = job.ID
	}

	// ListCronJobs goes through the same scan path.
	jobs, err := st.ListCronJobs(ctx, false)
	if err != nil {
		t.Fatalf("ListCronJobs: %v", err)
	}
	if len(jobs) != len(cases) {
		t.Fatalf("ListCronJobs returned %d jobs, want %d", len(jobs), len(cases))
	}
	byID := make(map[string]*CronJob, len(jobs))
	for _, j := range jobs {
		byID[j.ID] = j
	}
	if got := byID[ids["unset"]]; got == nil || got.DeliverRaw != nil {
		t.Fatalf("listed unset job deliver_raw = %+v, want nil", got)
	}
	if got := byID[ids["explicit false"]]; got == nil || got.DeliverRaw == nil || *got.DeliverRaw {
		t.Fatalf("listed explicit false = %+v, want a false pointer", got)
	}

	// JSON: unset is omitted; an explicit false is preserved (it overrides a
	// raw runtime default, so "false" must not read as "unset").
	data, err := json.Marshal(&CronJob{DeliverRaw: nil})
	if err != nil {
		t.Fatalf("marshal unset: %v", err)
	}
	if strings.Contains(string(data), "deliver_raw") {
		t.Fatalf("unset deliver_raw leaked into JSON: %s", data)
	}
	data, err = json.Marshal(&CronJob{DeliverRaw: storeBoolPtr(false)})
	if err != nil {
		t.Fatalf("marshal explicit false: %v", err)
	}
	if !strings.Contains(string(data), `"deliver_raw":false`) {
		t.Fatalf("explicit false missing from JSON: %s", data)
	}
}

// TestMigrateAddsCronDeliverRawColumn upgrades a database whose cron_jobs
// table predates the column: existing rows must come back with NULL (inherit,
// i.e. the wrapped notification), and new raw jobs must round-trip.
func TestMigrateAddsCronDeliverRawColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-raw.db")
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
	if _, err := db.Exec(`INSERT INTO cron_jobs
			(id, name, schedule_type, schedule_expr, prompt, delivery_platform, delivery_target, enabled)
		VALUES ('legacy-raw', 'legacy notify', 'cron', '0 9 * * *', 'p', 'whatsapp', 'chat-1', 1)`); err != nil {
		db.Close()
		t.Fatalf("insert legacy job: %v", err)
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

	legacy, err := st.GetCronJob(ctx, "legacy-raw")
	if err != nil {
		t.Fatalf("GetCronJob(legacy): %v", err)
	}
	if legacy.DeliverRaw != nil {
		t.Fatalf("legacy job deliver_raw = %v, want nil (inherits wrapped default)", *legacy.DeliverRaw)
	}

	raw := &CronJob{
		ID:           "new-raw",
		Name:         "new notify",
		ScheduleType: "cron",
		ScheduleExpr: "0 9 * * *",
		Prompt:       "p",
		Enabled:      true,
		DeliverRaw:   storeBoolPtr(true),
	}
	if err := st.CreateCronJob(ctx, raw); err != nil {
		t.Fatalf("CreateCronJob after migration: %v", err)
	}
	got, err := st.GetCronJob(ctx, "new-raw")
	if err != nil {
		t.Fatalf("GetCronJob(new-raw): %v", err)
	}
	if got.DeliverRaw == nil || !*got.DeliverRaw {
		t.Fatalf("new raw job deliver_raw = %v, want true", got.DeliverRaw)
	}
}
