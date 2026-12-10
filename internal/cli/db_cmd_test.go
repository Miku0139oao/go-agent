package cli

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// TestDBCommands drives the supported database-maintenance path end to end:
// check (live and snapshot), restore (refused while a writer lives, then
// installed with the previous files preserved), and the refusal cases —
// paired snapshots, zero-byte snapshots, foreign databases, same-file
// aliases, corrupt snapshots and an interrupted-restore marker.
func TestDBCommands(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	dbPath := filepath.Join(home, "state.db")

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	sess := &store.Session{Source: "cli", Provider: "test", Model: "test", Title: "seed"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if err := st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: "user", Content: "hello"}); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	snap := filepath.Join(home, "snapshot.db")
	if err := st.BackupTo(ctx, snap); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	snapBefore, err := os.ReadFile(snap)
	if err != nil {
		t.Fatal(err)
	}

	// Diverge the live database from the snapshot, so after the restore we can
	// tell which bytes actually got installed.
	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	if err := st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: "user", Content: "after-backup"}); err != nil {
		t.Fatalf("append after backup: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	if out := mustRun(t, home, "", "db", "check"); !strings.Contains(out, "ok") {
		t.Fatalf("db check output: %q", out)
	}
	if out := mustRun(t, home, "", "db", "check", "--full"); !strings.Contains(out, "ok") {
		t.Fatalf("db check --full output: %q", out)
	}
	if out := mustRun(t, home, "", "db", "check", snap); !strings.Contains(out, "ok") {
		t.Fatalf("db check snapshot output: %q", out)
	}
	snapAfter, err := os.ReadFile(snap)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(snapBefore, snapAfter) {
		t.Fatal("db check modified the snapshot file")
	}

	// Restore must refuse while any go-agent process has the database open.
	holder, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("hold store: %v", err)
	}
	_, _, restoreErr := runCLI(t, home, "", "db", "restore", snap)
	if restoreErr == nil {
		t.Fatal("db restore succeeded while a store held the database open")
	}
	if !strings.Contains(restoreErr.Error(), "another go-agent process") {
		t.Fatalf("restore refusal = %v", restoreErr)
	}
	if err := holder.Close(); err != nil {
		t.Fatalf("release holder: %v", err)
	}

	// Same-file detection is by identity, not spelling: both the literal live
	// path and a hardlink alias must be refused.
	if _, _, err := runCLI(t, home, "", "db", "restore", dbPath); err == nil || !strings.Contains(err.Error(), "live database") {
		t.Fatalf("db restore <live path> refusal = %v", err)
	}
	alias := filepath.Join(home, "alias.db")
	if linkErr := os.Link(dbPath, alias); linkErr == nil {
		if _, _, err := runCLI(t, home, "", "db", "restore", alias); err == nil || !strings.Contains(err.Error(), "live database") {
			t.Fatalf("db restore <hardlink alias> refusal = %v", err)
		}
	} // a filesystem without hardlinks (rare) simply skips this probe

	// Companions of the current database must move aside with it — including a
	// non-hot rollback journal — and none may survive next to the installed
	// snapshot.
	if err := os.WriteFile(dbPath+"-journal", bytes.Repeat([]byte{0xAB}, 128), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath+"-shm", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	out := mustRun(t, home, "", "db", "restore", snap)
	if !strings.Contains(out, "Restored") || !strings.Contains(out, "Integrity check: ok") {
		t.Fatalf("db restore output: %q", out)
	}
	previous, err := filepath.Glob(dbPath + ".pre-restore-*")
	if err != nil || len(previous) == 0 {
		t.Fatalf("previous database not preserved (matches=%v err=%v)", previous, err)
	}
	var previousMain string
	for _, p := range previous {
		if !strings.HasSuffix(p, "-wal") && !strings.HasSuffix(p, "-shm") && !strings.HasSuffix(p, "-journal") && !strings.HasSuffix(p, ".lock") {
			previousMain = p
		}
	}
	if previousMain == "" {
		t.Fatalf("no preserved main database in %v", previous)
	}
	if _, err := os.Stat(previousMain + "-journal"); err != nil {
		t.Fatalf("previous -journal was not moved with the old database: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(dbPath + suffix); err == nil {
			t.Fatalf("old %s companion survived next to the restored database", suffix)
		}
	}

	// The restored database must hold the snapshot's bytes (one message), and
	// the preserved database the state as it was at restore time (two).
	restored, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open restored: %v", err)
	}
	msgs, err := restored.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("read restored: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "hello" {
		t.Fatalf("restored messages = %+v, want exactly the snapshot's [hello]", msgs)
	}
	if err := restored.Close(); err != nil {
		t.Fatalf("close restored: %v", err)
	}
	prevStore, err := store.Open(previousMain)
	if err != nil {
		t.Fatalf("open preserved database: %v", err)
	}
	prevMsgs, err := prevStore.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("read preserved: %v", err)
	}
	if len(prevMsgs) != 2 || prevMsgs[1].Content != "after-backup" {
		t.Fatalf("preserved messages = %+v, want the pre-restore state [hello, after-backup]", prevMsgs)
	}
	if err := prevStore.Close(); err != nil {
		t.Fatalf("close preserved: %v", err)
	}

	// A snapshot whose data still lives partly in a -wal companion is not
	// self-contained; restore must refuse instead of silently dropping those
	// transactions.
	paired := filepath.Join(home, "paired.db")
	if err := os.WriteFile(paired, snapBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paired+"-wal", []byte("uncheckpointed frames"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = runCLI(t, home, "", "db", "restore", paired)
	if err == nil {
		t.Fatal("db restore accepted a snapshot with a non-empty -wal companion")
	}
	if !strings.Contains(err.Error(), "not self-contained") {
		t.Fatalf("wal-companion refusal = %v", err)
	}

	// A data-bearing -journal companion is equally refused: replaying it into
	// the installed file is the worst case.
	journaled := filepath.Join(home, "journaled.db")
	if err := os.WriteFile(journaled, snapBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journaled+"-journal", bytes.Repeat([]byte{0xCD}, 512), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, home, "", "db", "restore", journaled); err == nil || !strings.Contains(err.Error(), "not self-contained") {
		t.Fatalf("journal-companion refusal = %v", err)
	}

	// Zero-byte files pass quick_check; they must be rejected explicitly.
	empty := filepath.Join(home, "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, home, "", "db", "restore", empty); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("zero-byte snapshot refusal = %v", err)
	}

	// A structurally valid SQLite database from another application is not a
	// go-agent database and must not be installed over the live one.
	foreign := filepath.Join(home, "foreign.db")
	rawDB, err := sql.Open("sqlite", foreign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE foo (a INTEGER)`); err != nil {
		t.Fatalf("create foreign db: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, home, "", "db", "restore", foreign); err == nil || !strings.Contains(err.Error(), "not a go-agent database") {
		t.Fatalf("foreign-database refusal = %v", err)
	}

	// A corrupt snapshot is refused and the live database is untouched.
	junk := filepath.Join(home, "junk.db")
	junkBytes := make([]byte, 8192)
	for i := range junkBytes {
		junkBytes[i] = byte(i % 251)
	}
	if err := os.WriteFile(junk, junkBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = runCLI(t, home, "", "db", "restore", junk)
	if err == nil {
		t.Fatal("db restore accepted a corrupt snapshot")
	}
	if !strings.Contains(err.Error(), "integrity check") {
		t.Fatalf("corrupt-snapshot refusal = %v", err)
	}
	afterRefusal, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("live database damaged by refused restore: %v", err)
	}
	_ = afterRefusal.Close()

	// An interrupted-restore marker blocks a new restore until it is resolved,
	// with guidance tailored to what the crash left on disk.
	marker := store.RestorePendingPath(dbPath)
	if err := os.WriteFile(marker, []byte(`{"phase":"installing"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, home, "", "db", "restore", snap); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("restore with a pending marker = %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	// db check with the live path under an exclusive lock must fail with the
	// lock error: that proves the path was recognized as the live database and
	// checked in place (the snapshot path takes no lock and would succeed).
	exclusive, err := config.LockStateDBExclusive(dbPath)
	if err != nil {
		t.Fatalf("take exclusive lock: %v", err)
	}
	if _, _, err := runCLI(t, home, "", "db", "check", dbPath); err == nil || !strings.Contains(err.Error(), "locked") {
		_ = exclusive.Release()
		t.Fatalf("db check <live path> under exclusive lock = %v, want the lock error", err)
	}
	if err := exclusive.Release(); err != nil {
		t.Fatal(err)
	}

	if out := mustRun(t, home, "", "db", "vacuum"); !strings.Contains(out, "vacuumed") {
		t.Fatalf("db vacuum output: %q", out)
	}
}

// TestDBCheckMissingHome pins the missing-directory diagnostic: a typo'd home
// must say there is no state database, not leak the lock-file ENOENT.
func TestDBCheckMissingHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "does-not-exist")
	if _, _, err := runCLI(t, home, "", "db", "check"); err == nil || !strings.Contains(err.Error(), "no state database") {
		t.Fatalf("db check with a missing home = %v", err)
	}
	if _, _, err := runCLI(t, home, "", "db", "vacuum"); err == nil || !strings.Contains(err.Error(), "no state database") {
		t.Fatalf("db vacuum with a missing home = %v", err)
	}
}

// TestDBCheckValidatesWALPair pins verifySnapshotCopy's companion copying: a
// snapshot pair (main file + -wal holding committed frames) must be checked as
// the pair SQLite would see, the files must stay byte-identical, and the
// staged copy must carry the -wal beside the main file.
func TestDBCheckValidatesWALPair(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	livePath := filepath.Join(home, "live.db")
	db, err := sql.Open("sqlite", livePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, stmt := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA wal_autocheckpoint=0`,
		`CREATE TABLE t (v TEXT)`,
		`INSERT INTO t VALUES ('committed')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	pair := filepath.Join(home, "pair.db")
	if err := copyFileSynced(livePath, pair); err != nil {
		t.Fatal(err)
	}
	if err := copyFileSynced(livePath+"-wal", pair+"-wal"); err != nil {
		t.Fatal(err)
	}
	mainBefore, err := os.ReadFile(pair)
	if err != nil {
		t.Fatal(err)
	}
	walBefore, err := os.ReadFile(pair + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, home, "", "db", "check", pair); !strings.Contains(out, "ok") {
		t.Fatalf("db check on a WAL pair: %q", out)
	}
	mainAfter, err := os.ReadFile(pair)
	if err != nil {
		t.Fatal(err)
	}
	walAfter, err := os.ReadFile(pair + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mainBefore, mainAfter) || !bytes.Equal(walBefore, walAfter) {
		t.Fatal("db check modified the snapshot pair")
	}

	// The companion must travel into the staging copy: that is what makes the
	// check validate the pair SQLite would see rather than stale main-file
	// bytes. Pin the staged -wal content directly — a regression that copies
	// only the main file fails here. (A corruption probe cannot distinguish the
	// two: SQLite ignores a WAL with an invalid header, so a damaged companion
	// yields the same "ok" either way.)
	staged, cleanup, err := stageSnapshotCopy(pair)
	if err != nil {
		t.Fatalf("stageSnapshotCopy: %v", err)
	}
	defer cleanup()
	stagedWAL, err := os.ReadFile(staged + "-wal")
	if err != nil {
		t.Fatalf("staged copy is missing its -wal companion: %v", err)
	}
	if !bytes.Equal(stagedWAL, walBefore) {
		t.Fatal("staged -wal does not match the snapshot's -wal")
	}
	stagedMain, err := os.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stagedMain, mainBefore) {
		t.Fatal("staged main file does not match the snapshot")
	}
}

// TestDBVacuumRequiresExistingDatabase pins that vacuum refuses a typo'd home
// instead of bootstrapping a fresh empty database and reporting success.
func TestDBVacuumRequiresExistingDatabase(t *testing.T) {
	if _, _, err := runCLI(t, t.TempDir(), "", "db", "vacuum"); err == nil || !strings.Contains(err.Error(), "no state database") {
		t.Fatalf("db vacuum without a database = %v", err)
	}
}

// TestGatewayStartRefusesCorruptStateDB pins the fail-fast startup check's
// error path: a database that cannot even be opened (not a database file) must
// fail `gateway start` with the restore command in the message, so the
// operator is never left with SQLite's one-liner.
func TestGatewayStartRefusesCorruptStateDB(t *testing.T) {
	home := t.TempDir()
	junk := make([]byte, 8192)
	for i := range junk {
		junk[i] = byte(i % 251)
	}
	if err := os.WriteFile(filepath.Join(home, "state.db"), junk, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := runCLI(t, home, "", "gateway", "start", "--cron-only")
	if err == nil {
		t.Fatal("gateway start succeeded on a corrupt state database")
	}
	if !strings.Contains(err.Error(), "db restore") {
		t.Fatalf("gateway start error does not point at db restore: %v", err)
	}
}

// TestGatewayStartRefusesOpenableCorruption pins the startup quick_check gate
// itself: the production incident's failure class is a database that opens and
// migrates fine (page 1 intact) but fails quick_check on damaged data pages.
// `gateway start` must refuse it with the restore path instead of serving
// turns whose every write fails with "database disk image is malformed".
func TestGatewayStartRefusesOpenableCorruption(t *testing.T) {
	home := t.TempDir()
	dbPath := filepath.Join(home, "state.db")
	ctx := context.Background()

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	sess := &store.Session{Source: "cli", Provider: "test", Model: "test", Title: "seed"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	body := strings.Repeat("data ", 100) // ~500 bytes per message, many pages
	for i := 0; i < 200; i++ {
		if err := st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: "user", Content: fmt.Sprintf("%04d %s", i, body)}); err != nil {
			t.Fatalf("seed message %d: %v", i, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Corrupt data pages while leaving page 1 (the schema root) intact, so
	// Open and migrate still succeed and only quick_check notices.
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 3*4096 {
		t.Fatalf("seeded database only %d bytes; cannot corrupt beyond page 2", len(data))
	}
	for i := 2 * 4096; i < 3*4096; i++ {
		data[i] = 0xFF
	}
	if err := os.WriteFile(dbPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, err = runCLI(t, home, "", "gateway", "start", "--cron-only")
	if err == nil {
		t.Fatal("gateway start succeeded on a quick_check-failing state database")
	}
	if !strings.Contains(err.Error(), "db restore") {
		t.Fatalf("gateway start error does not point at db restore: %v", err)
	}
	// Pin the branch: the message must come from the startup quick_check gate,
	// not from store.Open/migrate failing on an unopenable file.
	if !strings.Contains(err.Error(), "failed its startup integrity check") {
		t.Fatalf("gateway start error did not come from the startup integrity gate: %v", err)
	}
	if errors.Is(err, store.ErrRestorePending) {
		t.Fatalf("unexpected restore-pending error: %v", err)
	}
}

// TestDBCheckReportsCorruption pins the failing side of db check: the command
// exits non-zero and names the restore path for a corrupt live database.
func TestDBCheckReportsCorruption(t *testing.T) {
	home := t.TempDir()
	dbPath := filepath.Join(home, "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	sess := &store.Session{Source: "cli", Provider: "test", Model: "test", Title: "seed"}
	if err := st.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 8192 {
		// Grow the file so the corruption window exists.
		data = append(data, make([]byte, 8192)...)
	}
	for i := 4096; i < 8192; i++ {
		data[i] = 0xFF
	}
	if err := os.WriteFile(dbPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = runCLI(t, home, "", "db", "check")
	if err == nil {
		t.Fatal("db check passed on a corrupt database")
	}
	if !strings.Contains(err.Error(), "db restore") {
		t.Fatalf("db check error does not point at db restore: %v", err)
	}
}
