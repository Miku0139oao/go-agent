package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestWithTxReadThenWriteAcrossHandles reproduces two processes (a gateway
// service and a TUI) sharing one state.db: the first handle holds an
// uncommitted write while the second runs a read-then-write transaction. With
// a deferred BEGIN the second transaction reads the pre-commit snapshot and
// then fails with SQLITE_BUSY_SNAPSHOT on its write; BEGIN IMMEDIATE makes it
// wait for the lock instead, so the upgrade can never see a stale snapshot.
func TestWithTxReadThenWriteAcrossHandles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatalf("open first store: %v", err)
	}
	t.Cleanup(func() { _ = s1.Close() })
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("open second store: %v", err)
	}
	t.Cleanup(func() { _ = s2.Close() })

	if _, err := s1.db.Exec(`CREATE TABLE IF NOT EXISTS withtx_probe (id INTEGER PRIMARY KEY, n INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create probe table: %v", err)
	}

	started := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		<-started
		secondDone <- s2.withTx(context.Background(), func(tx *sql.Tx) error {
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM withtx_probe`).Scan(&n); err != nil {
				return err
			}
			// Hold the read snapshot while the first handle commits; a
			// deferred BEGIN turns the later write into BUSY_SNAPSHOT here.
			time.Sleep(150 * time.Millisecond)
			_, err := tx.Exec(`INSERT INTO withtx_probe (n) VALUES (?)`, n+1)
			return err
		})
	}()

	err = s1.withTx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO withtx_probe (n) VALUES (0)`); err != nil {
			return err
		}
		close(started)
		time.Sleep(50 * time.Millisecond)
		return nil
	})
	if err != nil {
		t.Fatalf("first transaction: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second handle read-then-write failed: %v", err)
	}

	var n int
	if err := s1.db.QueryRow(`SELECT COUNT(*) FROM withtx_probe`).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
}
