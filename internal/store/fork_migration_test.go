package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestMigrateAddsParentSessionColumn upgrades a database created before the
// sessions.parent_session_id column existed. The legacy CREATE below is the
// full sessions table as it was shipped before /fork, deliberately without
// parent_session_id; every other column must match what sessionColumns scans.
func TestMigrateAddsParentSessionColumn(t *testing.T) {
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

	// The additive ALTER added the column.
	var n int
	if err := st.DB().QueryRow(
		`SELECT COUNT(1) FROM pragma_table_info('sessions') WHERE name = 'parent_session_id'`,
	).Scan(&n); err != nil {
		t.Fatalf("pragma_table_info: %v", err)
	}
	if n != 1 {
		t.Fatalf("parent_session_id column missing after migration")
	}

	ctx := context.Background()

	// The legacy row reads back with an empty parent.
	legacy, err := st.GetSession(ctx, "legacy-session")
	if err != nil {
		t.Fatalf("GetSession legacy: %v", err)
	}
	if legacy.ParentSessionID != "" || legacy.Title != "old one" {
		t.Fatalf("legacy session = %+v", legacy)
	}

	// New sessions round-trip through CreateSession/GetSession.
	created := &Session{Source: "cli", Provider: "openai", Model: "gpt-4o"}
	if err := st.CreateSession(ctx, created); err != nil {
		t.Fatalf("CreateSession after migration: %v", err)
	}
	got, err := st.GetSession(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.ParentSessionID != "" {
		t.Fatalf("new session parent = %q, want empty", got.ParentSessionID)
	}

	// Forking works against the migrated database.
	if err := st.AppendMessage(ctx, &Message{SessionID: created.ID, Role: "user", Content: "before fork"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	forked, err := st.ForkSession(ctx, created.ID, 0)
	if err != nil {
		t.Fatalf("ForkSession after migration: %v", err)
	}
	if forked.ParentSessionID != created.ID {
		t.Fatalf("fork parent = %q, want %q", forked.ParentSessionID, created.ID)
	}
	msgs, err := st.GetAllMessages(ctx, forked.ID)
	if err != nil || len(msgs) != 1 || msgs[0].Content != "before fork" {
		t.Fatalf("forked messages = %+v, %v", msgs, err)
	}
}
