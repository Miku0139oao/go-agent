package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestUsageLedgerCredentialRoundTrip pins that the credential label is stored
// verbatim and that entries without one read back as empty.
func TestUsageLedgerCredentialRoundTrip(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	if err := st.RecordUsage(ctx, UsageEntry{
		Source: "chat", Provider: "openai", Model: "m",
		Credential: "OPENAI_API_KEY_2", InputTokens: 5, EstimatedUSD: 0.1,
	}); err != nil {
		t.Fatalf("RecordUsage with credential: %v", err)
	}
	if err := st.RecordUsage(ctx, UsageEntry{
		Source: "chat", Provider: "openai", Model: "m", InputTokens: 3,
	}); err != nil {
		t.Fatalf("RecordUsage without credential: %v", err)
	}

	rows, err := st.DB().QueryContext(ctx, `SELECT credential FROM usage_ledger ORDER BY id`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var credential string
		if err := rows.Scan(&credential); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, credential)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(got) != 2 || got[0] != "OPENAI_API_KEY_2" || got[1] != "" {
		t.Fatalf("credentials = %q, want [OPENAI_API_KEY_2 \"\"]", got)
	}
}

// TestMigrateAddsUsageCredential covers the additive migration: a database
// created before usage_ledger.credential existed upgrades in place, old rows
// read back empty, and new inserts carry the label.
func TestMigrateAddsUsageCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-usage.db")
	db, err := sql.Open(driverName, path+"?"+dsnPragmas)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE usage_ledger (
		id                 INTEGER PRIMARY KEY AUTOINCREMENT,
		ts                 DATETIME DEFAULT CURRENT_TIMESTAMP,
		profile            TEXT NOT NULL DEFAULT 'default',
		source             TEXT NOT NULL,
		session_id         TEXT,
		provider           TEXT NOT NULL,
		model              TEXT NOT NULL,
		input_tokens       INTEGER DEFAULT 0,
		output_tokens      INTEGER DEFAULT 0,
		cache_read_tokens  INTEGER DEFAULT 0,
		cache_write_tokens INTEGER DEFAULT 0,
		estimated_usd      REAL DEFAULT 0
	)`); err != nil {
		db.Close()
		t.Fatalf("create legacy usage_ledger: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO usage_ledger (source, provider, model) VALUES ('chat', 'openai', 'gpt-4o')`,
	); err != nil {
		db.Close()
		t.Fatalf("insert legacy row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(legacy): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var oldCredential string
	if err := st.DB().QueryRow(`SELECT credential FROM usage_ledger ORDER BY id LIMIT 1`).Scan(&oldCredential); err != nil {
		t.Fatalf("legacy row lost the credential column: %v", err)
	}
	if oldCredential != "" {
		t.Fatalf("legacy credential = %q, want empty", oldCredential)
	}

	if err := st.RecordUsage(context.Background(), UsageEntry{
		Source: "chat", Provider: "openai", Model: "gpt-4o", Credential: "KEY_B",
	}); err != nil {
		t.Fatalf("RecordUsage after migration: %v", err)
	}
	var newCredential string
	if err := st.DB().QueryRow(`SELECT credential FROM usage_ledger ORDER BY id DESC LIMIT 1`).Scan(&newCredential); err != nil {
		t.Fatalf("scan new row: %v", err)
	}
	if newCredential != "KEY_B" {
		t.Fatalf("new credential = %q", newCredential)
	}
}
