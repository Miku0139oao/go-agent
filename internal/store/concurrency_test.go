package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// TestConcurrentStoresStayConsistent simulates gateway-mode load: two Store
// handles on one file (the gateway plus a CLI/TUI process), eight goroutines
// writing sessions and messages through both, reads interleaved. The database
// must accept every write (busy_timeout covers cross-connection lock waits)
// and still pass a full integrity_check when the dust settles.
func TestConcurrentStoresStayConsistent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	a, err := Open(path)
	if err != nil {
		t.Fatalf("open a: %v", err)
	}
	b, err := Open(path)
	if err != nil {
		_ = a.Close()
		t.Fatalf("open b: %v", err)
	}
	ctx := context.Background()

	const workers = 8
	const perWorker = 25
	sessions := make([]*Session, workers)
	for i := range sessions {
		sessions[i] = &Session{Source: "cli", Provider: "test", Model: "test", Title: fmt.Sprintf("worker-%d", i)}
		if err := a.CreateSession(ctx, sessions[i]); err != nil {
			t.Fatalf("seed session %d: %v", i, err)
		}
	}

	var wg sync.WaitGroup
	errOnce := sync.Once{}
	var firstErr error
	fail := func(err error) {
		errOnce.Do(func() { firstErr = err })
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Alternate between the two handles so writes interleave across
			// what the driver sees as two independent connections.
			st := a
			if i%2 == 1 {
				st = b
			}
			for j := 0; j < perWorker; j++ {
				msg := &Message{SessionID: sessions[i].ID, Role: "user", Content: fmt.Sprintf("w%d-%d", i, j)}
				if err := st.AppendMessage(context.Background(), msg); err != nil {
					fail(fmt.Errorf("worker %d append: %w", i, err))
					return
				}
				if _, err := st.GetActiveMessages(context.Background(), sessions[i].ID); err != nil {
					fail(fmt.Errorf("worker %d read: %w", i, err))
					return
				}
			}
		}(i)
	}
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("concurrent traffic failed: %v", firstErr)
	}

	for _, sess := range sessions {
		msgs, err := a.GetActiveMessages(ctx, sess.ID)
		if err != nil {
			t.Fatalf("final read: %v", err)
		}
		if len(msgs) != perWorker {
			t.Fatalf("session %s has %d messages, want %d", sess.ID, len(msgs), perWorker)
		}
	}
	problems, err := a.IntegrityCheck(ctx, true)
	if err != nil {
		t.Fatalf("IntegrityCheck: %v", err)
	}
	if !IntegrityOK(problems) {
		t.Fatalf("integrity check after concurrent load: %v", problems)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("close b: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("close a: %v", err)
	}
}

// TestOpenHoldsSharedLockUntilClose pins the restore guard: while a Store has
// the database open, the exclusive lock db restore needs cannot be taken; after
// Close it can.
func TestOpenHoldsSharedLockUntilClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if lock, err := config.LockStateDBExclusive(path); err == nil {
		_ = lock.Release()
		t.Fatal("exclusive lock succeeded while the store was open")
	} else if !errors.Is(err, config.ErrStateDBLocked) {
		t.Fatalf("exclusive error = %v, want ErrStateDBLocked", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	lock, err := config.LockStateDBExclusive(path)
	if err != nil {
		t.Fatalf("exclusive lock after Close: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

// TestOpenRefusesWhileRestoreHoldsExclusiveLock pins the other direction: a
// restore in progress (exclusive lock) makes new opens fail with a clear
// error instead of letting a reader race the file swap.
func TestOpenRefusesWhileRestoreHoldsExclusiveLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	lock, err := config.LockStateDBExclusive(path)
	if err != nil {
		t.Fatalf("exclusive: %v", err)
	}
	defer func() { _ = lock.Release() }()
	if st, err := Open(path); err == nil {
		_ = st.Close()
		t.Fatal("Open succeeded while the exclusive restore lock was held")
	} else if !errors.Is(err, config.ErrStateDBLocked) {
		t.Fatalf("Open error = %v, want ErrStateDBLocked", err)
	}
}

// TestOpenCorruptDatabasePointsAtRestore pins the recovery hint: a file that
// is not a database must fail with the supported restore path in the error,
// not just SQLite's one-liner.
func TestOpenCorruptDatabasePointsAtRestore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	junk := make([]byte, 8192)
	for i := range junk {
		junk[i] = byte(i % 251)
	}
	if err := os.WriteFile(path, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err == nil {
		_ = st.Close()
		t.Fatal("Open succeeded on a corrupt database file")
	}
	if !strings.Contains(err.Error(), "db restore") {
		t.Fatalf("corruption error does not point at `go-agent db restore`: %v", err)
	}
}

// TestOpenRefusesPendingRestoreMarker pins the crash-window guard: an
// interrupted `db restore` leaves state.db.restore-pending next to the
// database, and Open must fail closed instead of bootstrapping a fresh empty
// database over a half-completed swap.
func TestOpenRefusesPendingRestoreMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	marker := RestorePendingPath(path)
	if err := os.WriteFile(marker, []byte(`{"previous":"state.db.pre-restore-x","phase":"installing"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err := Open(path); err == nil {
		_ = st.Close()
		t.Fatal("Open succeeded while a restore marker was present")
	} else if !errors.Is(err, ErrRestorePending) {
		t.Fatalf("Open error = %v, want ErrRestorePending", err)
	} else if !strings.Contains(err.Error(), "pre-restore-x") {
		t.Fatalf("Open error does not name what the marker records: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open after marker removal: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCheckRestorePendingGuidesCompanionRecovery pins the crash-window
// guidance: after companions are moved aside but before the main database is
// moved, the old state.db exists and passes a main-only check while its
// committed -wal frames sit beside the preserved copy. The advice must tell
// the operator to move those companions back first — deleting the marker on a
// passing check would silently drop those transactions.
func TestCheckRestorePendingGuidesCompanionRecovery(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	previous := dbPath + ".pre-restore-20261211-120000.000"
	if err := os.WriteFile(dbPath, []byte("old main"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(previous, []byte("old main"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(previous+"-wal", []byte("committed frames"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := RestorePendingPath(dbPath)
	doc := fmt.Sprintf(`{"previous":%q,"staged":%q,"phase":"moving"}`, previous, dbPath+".restore-x.tmp")
	if err := os.WriteFile(marker, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	err := CheckRestorePending(dbPath)
	if !errors.Is(err, ErrRestorePending) {
		t.Fatalf("CheckRestorePending = %v, want ErrRestorePending", err)
	}
	wantMove := previous + "-wal -> " + dbPath + "-wal"
	if !strings.Contains(err.Error(), wantMove) {
		t.Fatalf("guidance does not say to move the moved-aside -wal back (%q):\n%v", wantMove, err)
	}

	// Crash landed between the companion moves and the main move: the previous
	// main file does not exist yet, but its -wal does — the guidance must still
	// demand moving the companion back and must not claim nothing moved.
	if err := os.Remove(previous); err != nil {
		t.Fatal(err)
	}
	err = CheckRestorePending(dbPath)
	if !errors.Is(err, ErrRestorePending) {
		t.Fatalf("CheckRestorePending (companions only) = %v, want ErrRestorePending", err)
	}
	if !strings.Contains(err.Error(), wantMove) {
		t.Fatalf("guidance does not move the companion back when only companions moved:\n%v", err)
	}
	if strings.Contains(err.Error(), "Nothing of the current database was moved") {
		t.Fatalf("guidance claims nothing moved while the moved-aside -wal holds committed data:\n%v", err)
	}

	// Crash after the main rename: the guidance must say to move the previous
	// database itself back, together with its companions.
	if err := os.WriteFile(previous, []byte("old main"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dbPath); err != nil {
		t.Fatal(err)
	}
	err = CheckRestorePending(dbPath)
	if !errors.Is(err, ErrRestorePending) {
		t.Fatalf("CheckRestorePending (main moved) = %v, want ErrRestorePending", err)
	}
	wantMain := previous + " -> " + dbPath
	if !strings.Contains(err.Error(), wantMain) {
		t.Fatalf("guidance does not say to move the previous database back (%q):\n%v", wantMain, err)
	}
	if !strings.Contains(err.Error(), wantMove) {
		t.Fatalf("guidance does not also move the -wal back:\n%v", err)
	}
}

// TestOpenPinsBusyTimeout pins the documented 30 s cross-process lock wait
// (raised from 5 s on 2026-12-11). Nothing else in the suite waits long enough
// for the value to matter, so without this the pragma could silently regress.
func TestOpenPinsBusyTimeout(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	var timeout int
	if err := st.DB().QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if timeout != 30000 {
		t.Fatalf("busy_timeout = %d, want 30000", timeout)
	}
}

// TestMissingCoreTables pins the restore sanity check that keeps a valid but
// foreign SQLite database from being installed over go-agent's state.
func TestMissingCoreTables(t *testing.T) {
	ctx := context.Background()
	good := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(good)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if missing, err := MissingCoreTables(ctx, good); err != nil || len(missing) != 0 {
		t.Fatalf("go-agent database: missing=%v err=%v", missing, err)
	}

	foreign := filepath.Join(t.TempDir(), "foreign.db")
	db, err := sql.Open(driverName, foreign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE foo (a INTEGER)`); err != nil {
		t.Fatalf("create foreign db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	missing, err := MissingCoreTables(ctx, foreign)
	if err != nil {
		t.Fatalf("MissingCoreTables(foreign): %v", err)
	}
	if len(missing) != 2 || missing[0] != "sessions" || missing[1] != "messages" {
		t.Fatalf("foreign database missing = %v, want [sessions messages]", missing)
	}
}

// TestCheckFileReportsCorruption pins the check used by `go-agent db check`
// and by db restore's snapshot verification: a healthy file returns ["ok"],
// and a corrupted file is never reported healthy (an error or problem rows,
// but never IntegrityOK).
func TestCheckFileReportsCorruption(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	sess := &Session{Source: "cli", Provider: "test", Model: "test", Title: "seed"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for i := 0; i < 50; i++ {
		if err := st.AppendMessage(ctx, &Message{SessionID: sess.ID, Role: "user", Content: strings.Repeat("x", 200)}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	problems, err := CheckFile(ctx, path, true)
	if err != nil || !IntegrityOK(problems) {
		t.Fatalf("healthy file: problems=%v err=%v", problems, err)
	}

	// Corrupt the b-tree region, keeping the file's header plausible so the
	// error is a structural one rather than "file is not a database".
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 4096; i < len(data) && i < 8192; i++ {
		data[i] = 0xFF
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	problems, err = CheckFile(ctx, path, false)
	if err == nil && IntegrityOK(problems) {
		t.Fatal("corrupt file reported healthy")
	}
}
