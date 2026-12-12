// Package store implements go-agent's persistence layer on pure-Go SQLite
// (modernc.org/sqlite, no cgo). It holds chat sessions and messages (with an
// FTS5 full-text index kept in sync by triggers), and the cron job registry.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Miku0139oao/go-agent/internal/filelock"
)

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = errors.New("store: not found")

// ErrSessionMissing marks a message write whose parent sessions row no longer
// exists: the session was deleted by another process (for example
// `go-agent sessions delete` or a retention prune) while a live runner still
// held it. Callers can errors.Is on it to reset instead of failing every later
// turn on the raw foreign-key error (SQLITE_CONSTRAINT_FOREIGNKEY, 787).
var ErrSessionMissing = errors.New("store: session missing")

const (
	driverName = "sqlite"
	// busyTimeoutDSN is the DSN fragment making SQLite wait 30 seconds on a
	// lock held by another connection or process before failing SQLITE_BUSY.
	// Thirty seconds is generous on purpose: the gateway shares one file with
	// CLI commands, the TUI and `go-agent db vacuum`, and a failed write
	// surfaces in a chat as a broken turn while a wait usually ends in
	// milliseconds. Interactive paths that must not stall (tool-result
	// persistence) clamp themselves to much shorter contexts. CheckFile reuses
	// the fragment so a file check waits like every other connection.
	busyTimeoutDSN = "_pragma=busy_timeout(30000)"
	// dsnPragmas are applied to every new connection. busy_timeout lets a
	// second process wait instead of failing immediately on a locked database;
	// foreign_keys enables ON DELETE CASCADE (SQLite leaves it off by default);
	// _txlock=immediate makes BeginTx take the write lock up front so a
	// read-then-write transaction waits via busy_timeout instead of failing
	// with SQLITE_BUSY_SNAPSHOT when another process (gateway service, TUI)
	// commits between the read and the write.
	dsnPragmas = busyTimeoutDSN + "&_pragma=foreign_keys(1)&_txlock=immediate"
	// dbTimeLayout is the fixed-width, UTC, lexicographically sortable format
	// used for every timestamp the store writes. SQLite's CURRENT_TIMESTAMP
	// default uses the same prefix (space-separated UTC), so values written by
	// either path sort consistently.
	dbTimeLayout = "2006-01-02 15:04:05.000000"
)

// RestorePendingSuffix names the marker file `go-agent db restore` creates
// next to the state database while it swaps files. The marker makes an
// interrupted restore detectable: without it, a crash between "move the old
// database aside" and "install the snapshot" would leave a missing state.db
// that the next start would silently bootstrap as a fresh, empty database.
const RestorePendingSuffix = ".restore-pending"

// ErrRestorePending reports that a go-agent database open was refused because
// an interrupted restore left its marker file next to the database.
var ErrRestorePending = errors.New("store: an interrupted state database restore left its marker")

// RestorePendingPath reports the marker file path for the database at dbPath.
func RestorePendingPath(dbPath string) string {
	return strings.TrimSpace(dbPath) + RestorePendingSuffix
}

// restoreMarkerDoc is the JSON content `db restore` writes. It is parsed here
// (not only by the restore command) so the recovery guidance can name the
// exact files to move.
type restoreMarkerDoc struct {
	Previous string `json:"previous,omitempty"`
	Staged   string `json:"staged,omitempty"`
	Phase    string `json:"phase"`
	Started  string `json:"started"`
}

// CheckRestorePending reports an interrupted-restore marker next to dbPath
// with recovery instructions tailored to the state the crash actually left on
// disk, or nil when no marker exists.
//
// The filesystem, not the marker's Phase label, is authoritative: a crash can
// land between a rename and the marker rewrite that would have recorded it.
// The dangerous state is companions (-wal/-journal holding committed data)
// already moved to <previous>-* while the old main database is still at
// state.db — that database passes quick_check on its own, so "db check says ok,
// delete the marker" would silently drop the moved-aside transactions. The
// guidance therefore always lists the concrete renames that restore the
// previous, consistent file set before the marker may be deleted.
//
// store.Open runs it while holding the shared state-db lock, so a marker seen
// there is guaranteed stale (a live restore holds the exclusive lock); the
// `db restore` command runs it under the exclusive lock before starting a new
// restore.
func CheckRestorePending(dbPath string) error {
	dbPath = strings.TrimSpace(dbPath)
	markerPath := RestorePendingPath(dbPath)
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("store: read restore marker %s: %w", markerPath, err)
	}
	var m restoreMarkerDoc
	if err := json.Unmarshal(raw, &m); err != nil {
		m = restoreMarkerDoc{} // unreadable marker: fall back to generic guidance
	}
	return fmt.Errorf("%w: %s records: %s\n%s", ErrRestorePending, markerPath, strings.TrimSpace(string(raw)), restoreRecoveryGuide(dbPath, markerPath, m))
}

// restoreRecoveryGuide renders the operator instructions for the file state an
// interrupted restore left behind. Every path it prints is one the command
// itself would have used.
func restoreRecoveryGuide(dbPath, markerPath string, m restoreMarkerDoc) string {
	targetExists := fileExists(dbPath)
	prevExists := m.Previous != "" && fileExists(m.Previous)
	var prevCompanions []string
	if m.Previous != "" {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if fileExists(m.Previous + suffix) {
				prevCompanions = append(prevCompanions, suffix)
			}
		}
	}

	var b strings.Builder
	b.WriteString("  An interrupted restore never leaves a half-swapped database; finish or undo it first,\n" +
		"  with every go-agent process stopped:\n")
	switch {
	case targetExists && len(prevCompanions) > 0:
		// The companion loop runs before the main rename, so moved companions
		// beside a present state.db mean the crash landed inside that window
		// (the previous main file may or may not exist: the main rename comes
		// last). The old -wal/-journal holds committed data the main file no
		// longer has; it must go back before anything is deleted.
		b.WriteString("  The previous database's companions were already moved aside. Move them back first:\n")
		for _, suffix := range prevCompanions {
			fmt.Fprintf(&b, "    %s -> %s\n", m.Previous+suffix, dbPath+suffix)
		}
		fmt.Fprintf(&b, "  Then verify with `go-agent db check` and delete %s.\n", markerPath)
		if m.Staged != "" && fileExists(m.Staged) {
			fmt.Fprintf(&b, "  The staged snapshot copy %s is a leftover and can be deleted too.\n", m.Staged)
		}
	case targetExists && prevExists:
		// Nothing at all was moved (or a failed install rolled everything
		// back); only the marker itself is left over.
		fmt.Fprintf(&b, "  Nothing of the current database was moved: verify it with `go-agent db check`, then delete %s.\n", markerPath)
	case prevExists:
		// The old database was moved aside and the snapshot was not installed.
		b.WriteString("  The previous database was moved aside and the new one was never installed. Move it back:\n")
		fmt.Fprintf(&b, "    %s -> %s\n", m.Previous, dbPath)
		for _, suffix := range prevCompanions {
			fmt.Fprintf(&b, "    %s -> %s\n", m.Previous+suffix, dbPath+suffix)
		}
		fmt.Fprintf(&b, "  Then verify with `go-agent db check` and delete %s (or rerun `go-agent db restore`).\n", markerPath)
	case targetExists:
		// No preserved copy and no moved companions: the swap completed (or
		// there was nothing to preserve); the marker is the only leftover.
		fmt.Fprintf(&b, "  No preserved database is left on disk, so the restore had completed:\n"+
			"  verify with `go-agent db check`, then delete %s.\n", markerPath)
	default:
		b.WriteString("  Neither the current nor a preserved database is on disk. Rerun `go-agent db restore <snapshot>`\n")
		fmt.Fprintf(&b, "  with a known-good snapshot once the marker %s has been inspected and deleted.\n", markerPath)
	}
	return b.String()
}

// fileExists reports whether path exists (any type).
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// coreTables are the tables every go-agent database has carried since the
// first schema. `db restore` uses them to refuse installing a structurally
// valid SQLite file that is not a go-agent database (for example another
// application's database passed by mistake).
var coreTables = []string{"sessions", "messages"}

// MissingCoreTables reports which core go-agent tables the database at dbPath
// lacks. It inspects the file through a plain connection (no migrations, no
// writes beyond what opening a WAL database implies) and returns nil when all
// of them exist.
func MissingCoreTables(ctx context.Context, dbPath string) ([]string, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return nil, errors.New("store: missing core tables: database path is required")
	}
	db, err := sql.Open(driverName, dbPath+"?"+busyTimeoutDSN)
	if err != nil {
		return nil, fmt.Errorf("store: inspect %q: %w", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	var missing []string
	for _, name := range coreTables {
		var n int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
			return nil, fmt.Errorf("store: inspect %q: %w", dbPath, err)
		}
		if n == 0 {
			missing = append(missing, name)
		}
	}
	return missing, nil
}

// Store wraps a SQLite database. All methods are safe for concurrent use; the
// connection pool is limited to one connection so writers serialize and the
// `:memory:` database keeps its state alive.
type Store struct {
	db   *sql.DB
	path string
	// dbLock is the shared advisory lock (state.db.lock) proving this process
	// has the database open. File-level maintenance (db restore) needs the
	// exclusive lock and fails while any shared holder lives, which is what
	// keeps restores from running under a live gateway.
	dbLock    *filelock.HomeLock
	closeOnce sync.Once
	closeErr  error
	// warnings records non-fatal problems detected while opening the
	// database (such as a WAL fallback). It is written only during Open and
	// read-only afterwards.
	warnings []string
	// journalModeQuery runs one PRAGMA journal_mode statement. It is a field
	// so tests can simulate filesystems and SQLite builds that refuse WAL.
	journalModeQuery func(ctx context.Context, pragma string) (string, error)
	// outboxOnce guards the lazily applied gateway outbox schema, which lives
	// outside schemaStatements because the table is only needed by the gateway.
	outboxOnce sync.Once
	outboxErr  error
	// feedbackOnce guards the lazily applied gateway feedback schema (also
	// gateway-only, also outside schemaStatements).
	feedbackOnce sync.Once
	feedbackErr  error
}

// Open opens (or creates) the SQLite database at dbPath and runs the idempotent
// schema migrations. The special paths ":memory:" and "" create a private
// in-memory database. WAL journaling is requested for file-backed databases
// and falls back to the rollback journal when the filesystem refuses it; the
// fallback is reported through Warnings.
//
// A file-backed open also takes the shared advisory lock (dbPath+".lock") and
// holds it until Close, which is what lets `go-agent db restore` prove that no
// process has the database open before it swaps files.
func Open(dbPath string) (*Store, error) {
	dsn := buildDSN(dbPath)
	var dbLock *filelock.HomeLock
	if lockableDBPath(dbPath) {
		lock, err := filelock.LockStateDB(dbPath)
		if err != nil {
			return nil, fmt.Errorf("store: open %q: %w", dbPath, err)
		}
		dbLock = lock
	}
	releaseLock := func() {
		if dbLock != nil {
			_ = dbLock.Release()
			dbLock = nil
		}
	}
	// The restore-marker check runs under the shared lock. A live restore
	// holds the exclusive lock and surfaces as ErrStateDBLocked above; once
	// the shared lock is ours, no restore can create a marker until we release
	// it, so a marker seen here is unambiguously left by an interrupted
	// restore. Checking before the lock left a window where a restore could
	// write its marker and die between the check and the lock acquisition,
	// after which this open would bootstrap an empty database.
	if dbLock != nil {
		if err := CheckRestorePending(dbPath); err != nil {
			releaseLock()
			return nil, fmt.Errorf("store: open %q: %w", dbPath, err)
		}
	}
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		releaseLock()
		return nil, fmt.Errorf("store: open %q: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		releaseLock()
		return nil, fmt.Errorf("store: ping %q: %w%s", dbPath, err, corruptionHint(err))
	}

	s := &Store{db: db, path: dbPath, dbLock: dbLock}
	s.journalModeQuery = func(ctx context.Context, pragma string) (string, error) {
		var mode string
		err := s.db.QueryRowContext(ctx, pragma).Scan(&mode)
		return mode, err
	}
	if !isMemoryPath(dbPath) {
		s.configureJournalMode(ctx)
	}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		releaseLock()
		return nil, fmt.Errorf("store: migrate %q: %w%s", dbPath, err, corruptionHint(err))
	}
	return s, nil
}

// lockableDBPath reports whether dbPath is a plain file path a state-DB
// advisory lock can be taken on (in-memory and "file:" URI databases are not).
func lockableDBPath(dbPath string) bool {
	p := strings.TrimSpace(dbPath)
	if isMemoryPath(p) {
		return false
	}
	return !strings.HasPrefix(strings.ToLower(p), "file:")
}

// BackupTo writes a consistent snapshot of the database to dst using SQLite's
// VACUUM INTO, which captures one read transaction even while other
// connections are writing. dst must not exist; its directory must.
func (s *Store) BackupTo(ctx context.Context, dst string) error {
	if s == nil || s.db == nil {
		return errors.New("store: backup: database is not open")
	}
	dst = strings.TrimSpace(dst)
	if dst == "" {
		return errors.New("store: backup: destination is required")
	}
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("store: backup: destination %s already exists", dst)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: backup: stat %s: %w", dst, err)
	}
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		return fmt.Errorf("store: backup: %w", err)
	}
	return nil
}

// CheckFile runs SQLite's integrity pragma against the database file at dbPath
// (quick_check, or the full integrity_check when full is set) and returns the
// pragma's result rows; a healthy database returns exactly ["ok"]. It opens
// the file directly instead of going through Open: Open runs migrations, which
// fails on a corrupt database before the check can report what is wrong. The
// handle is used for reads only, but opening a WAL database can write (recover
// or checkpoint), so callers that must not touch the original pass a copy.
func CheckFile(ctx context.Context, dbPath string, full bool) ([]string, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return nil, errors.New("store: check: database path is required")
	}
	db, err := sql.Open(driverName, dbPath+"?"+busyTimeoutDSN)
	if err != nil {
		return nil, fmt.Errorf("store: check %q: %w", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	rows, err := scanIntegrityRows(ctx, db, full)
	if err != nil {
		return rows, fmt.Errorf("store: check %q: %w", dbPath, err)
	}
	return rows, nil
}

// IntegrityCheck runs SQLite's quick_check (or integrity_check when full) on
// the open database and returns its result rows.
func (s *Store) IntegrityCheck(ctx context.Context, full bool) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store: integrity check: database is not open")
	}
	return scanIntegrityRows(ctx, s.db, full)
}

// scanIntegrityRows runs the integrity pragma and collects its result rows.
func scanIntegrityRows(ctx context.Context, db *sql.DB, full bool) ([]string, error) {
	pragma := "PRAGMA quick_check"
	if full {
		pragma = "PRAGMA integrity_check"
	}
	rows, err := db.QueryContext(ctx, pragma)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return out, err
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

// IntegrityOK reports whether an integrity pragma result set is the single
// healthy "ok" row.
func IntegrityOK(rows []string) bool {
	return len(rows) == 1 && strings.EqualFold(strings.TrimSpace(rows[0]), "ok")
}

// corruptionHint returns an operator-facing recovery note when err reports a
// corrupt database image, and "" otherwise. It rides on the migrate error so a
// gateway that cannot open a corrupt database says how to fix it instead of
// failing with SQLite's one-liner.
func corruptionHint(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "malformed") && !strings.Contains(msg, "not a database") {
		return ""
	}
	return "\n  the state database image is corrupt; stop every go-agent process and restore a verified snapshot with `go-agent db restore <snapshot>`" +
		" — never copy state.db, state.db-wal or state.db-shm by hand while a go-agent process is running"
}

// Close releases the underlying database handle and its advisory lock. Safe
// for concurrent and repeated calls.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closeErr = s.db.Close()
		if s.dbLock != nil {
			s.closeErr = errors.Join(s.closeErr, s.dbLock.Release())
			s.dbLock = nil
		}
	})
	return s.closeErr
}

// DB exposes the underlying handle for callers that need raw SQL. Prefer the
// typed methods.
func (s *Store) DB() *sql.DB {
	return s.db
}

// Path reports the database path this store was opened with.
func (s *Store) Path() string {
	return s.path
}

// Warnings returns non-fatal problems recorded while opening the database,
// such as a WAL journal-mode fallback. The slice is a copy.
func (s *Store) Warnings() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.warnings...)
}

// isMemoryPath reports whether dbPath denotes an SQLite in-memory database.
func isMemoryPath(dbPath string) bool {
	p := strings.TrimSpace(dbPath)
	return p == "" || p == ":memory:" ||
		strings.HasPrefix(p, "file::memory:") ||
		strings.Contains(p, "mode=memory")
}

// buildDSN attaches the store pragmas to the SQLite filename.
func buildDSN(dbPath string) string {
	p := strings.TrimSpace(dbPath)
	if isMemoryPath(p) {
		// A private (non-shared) in-memory database: each sql.DB gets its own.
		return ":memory:?" + dsnPragmas
	}
	base := p
	if strings.HasPrefix(base, "file:") {
		if strings.Contains(base, "?") {
			return base + "&" + dsnPragmas
		}
		return base + "?" + dsnPragmas
	}
	if strings.Contains(base, "?") {
		return base + "&" + dsnPragmas
	}
	return base + "?" + dsnPragmas
}

// configureJournalMode requests WAL journaling, falling back to the rollback
// journal when the filesystem or SQLite build refuses it. Failures are
// non-fatal, but a fallback is recorded as a startup warning so operators
// know why concurrent access may be slower.
func (s *Store) configureJournalMode(ctx context.Context) {
	query := s.journalModeQuery
	if query == nil {
		query = func(ctx context.Context, pragma string) (string, error) {
			var mode string
			err := s.db.QueryRowContext(ctx, pragma).Scan(&mode)
			return mode, err
		}
	}
	var detail string
	mode, err := query(ctx, "PRAGMA journal_mode=WAL")
	switch {
	case err == nil && strings.EqualFold(strings.TrimSpace(mode), "wal"):
		return
	case err != nil:
		detail = err.Error()
	default:
		detail = "SQLite kept journal_mode=" + strings.TrimSpace(mode)
	}

	var fallback string
	if m, ferr := query(ctx, "PRAGMA journal_mode=DELETE"); ferr == nil && strings.TrimSpace(m) != "" {
		fallback = strings.ToLower(strings.TrimSpace(m))
	} else {
		fallback = "unknown"
	}
	s.warnings = append(s.warnings, fmt.Sprintf(
		"store: WAL journaling unavailable for %s (%s); using journal_mode=%s",
		s.path, detail, fallback))
}

// migrate creates the schema. Everything is IF NOT EXISTS so it is safe to run
// on every start.
func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, stmt := range schemaStatements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
	}
	// Additive migrations for databases created by older versions. New columns
	// are always nullable/defaulted so the ALTER is safe to run once.
	for _, col := range []struct{ table, name, ddl string }{
		{"cron_jobs", "pre_check", `ALTER TABLE cron_jobs ADD COLUMN pre_check TEXT DEFAULT ''`},
		{"cron_jobs", "script", `ALTER TABLE cron_jobs ADD COLUMN script TEXT DEFAULT ''`},
		{"cron_jobs", "timezone", `ALTER TABLE cron_jobs ADD COLUMN timezone TEXT DEFAULT ''`},
		{"cron_jobs", "pre_check_trigger", `ALTER TABLE cron_jobs ADD COLUMN pre_check_trigger TEXT DEFAULT ''`},
		{"cron_jobs", "no_agent", `ALTER TABLE cron_jobs ADD COLUMN no_agent INTEGER DEFAULT 0`},
		{"cron_jobs", "retry_count", `ALTER TABLE cron_jobs ADD COLUMN retry_count INTEGER DEFAULT 0`},
		{"cron_jobs", "last_error_notified", `ALTER TABLE cron_jobs ADD COLUMN last_error_notified TEXT DEFAULT ''`},
		{"sessions", "parent_session_id", `ALTER TABLE sessions ADD COLUMN parent_session_id TEXT DEFAULT ''`},
		{"sessions", "archived_at", `ALTER TABLE sessions ADD COLUMN archived_at DATETIME DEFAULT NULL`},
		{"usage_ledger", "credential", `ALTER TABLE usage_ledger ADD COLUMN credential TEXT DEFAULT ''`},
		{"cron_jobs", "context_from", `ALTER TABLE cron_jobs ADD COLUMN context_from TEXT DEFAULT ''`},
		{"cron_jobs", "deliver_attachments", `ALTER TABLE cron_jobs ADD COLUMN deliver_attachments INTEGER DEFAULT 0`},
		// NULL means "inherit the runtime default"; existing rows stay NULL so
		// they keep the wrapped notification (zero behavior change).
		{"cron_jobs", "deliver_raw", `ALTER TABLE cron_jobs ADD COLUMN deliver_raw INTEGER`},
		{"cron_runs", "context_run_ids", `ALTER TABLE cron_runs ADD COLUMN context_run_ids TEXT DEFAULT ''`},
		{"skill_meta", "pinned", `ALTER TABLE skill_meta ADD COLUMN pinned INTEGER DEFAULT 0`},
		{"skill_meta", "locked", `ALTER TABLE skill_meta ADD COLUMN locked INTEGER DEFAULT 0`},
		// Per-job command timeout; 0 (the default) keeps inheriting the
		// scheduler-wide bound, so upgraded rows behave exactly as before.
		{"cron_jobs", "timeout_seconds", `ALTER TABLE cron_jobs ADD COLUMN timeout_seconds INTEGER DEFAULT 0`},
	} {
		exists, err := columnExists(ctx, tx, col.table, col.name)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("migrate %s.%s: %w", col.table, col.name, err)
			}
		}
	}
	// Indexes over columns created by the additive ALTERs must run *after* the
	// ALTER loop: on an upgraded database the base CREATE TABLE is a no-op, so
	// creating these in schemaStatements would fail with "no such column".
	for _, stmt := range postMigrationStatements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
	}

	ftsExisted, err := tableExists(ctx, tx, "messages_fts")
	if err != nil {
		return err
	}
	for _, stmt := range ftsStatements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("fts5 schema: %w", err)
		}
	}
	if !ftsExisted {
		// If the messages table predates the FTS index (upgrading an old
		// database), index what is already there.
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages_fts(messages_fts) VALUES('rebuild')`); err != nil {
			return fmt.Errorf("fts5 rebuild: %w", err)
		}
	}
	return tx.Commit()
}

// tableExists reports whether a table or virtual table with the given name
// exists.
func tableExists(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// rowQuerier is the query surface shared by *sql.DB and *sql.Tx, so helpers
// like columnExists work both inside a migration transaction and outside one.
type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// columnExists reports whether table already has a column named name.
func columnExists(ctx context.Context, q rowQuerier, table, name string) (bool, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			colName    string
			colType    string
			notNull    int
			defaultV   sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &colName, &colType, &notNull, &defaultV, &primaryKey); err != nil {
			return false, err
		}
		if strings.EqualFold(colName, name) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// schemaStatements are the base tables and indexes.
var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS sessions (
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
	)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_updated
		ON sessions(updated_at DESC, created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_external_chat
		ON sessions(source, external_chat_id)`,
	`CREATE TABLE IF NOT EXISTS messages (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		seq             INTEGER NOT NULL,
		role            TEXT NOT NULL,
		content         TEXT NOT NULL DEFAULT '',
		tool_calls_json TEXT DEFAULT '',
		tool_call_id    TEXT DEFAULT '',
		tool_name       TEXT DEFAULT '',
		is_compressed   INTEGER DEFAULT 0,
		created_at      DATETIME DEFAULT CURRENT_TIMESTAMP
	)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_session_seq
		ON messages(session_id, seq, id)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_session_compressed
		ON messages(session_id, is_compressed)`,
	`CREATE TABLE IF NOT EXISTS cron_jobs (
		id                TEXT PRIMARY KEY,
		name              TEXT NOT NULL,
		schedule_type     TEXT NOT NULL,
		schedule_expr     TEXT NOT NULL,
		prompt            TEXT NOT NULL,
		pre_check         TEXT DEFAULT '',
		script            TEXT DEFAULT '',
		delivery_platform TEXT DEFAULT '',
		delivery_target   TEXT DEFAULT '',
		allow_dangerous   INTEGER DEFAULT 0,
		enabled           INTEGER DEFAULT 1,
		next_run_at       DATETIME,
		last_run_at       DATETIME,
		last_status       TEXT DEFAULT '',
		created_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
		timezone          TEXT DEFAULT '',
		pre_check_trigger TEXT DEFAULT '',
		no_agent          INTEGER DEFAULT 0,
		retry_count       INTEGER DEFAULT 0,
		last_error_notified TEXT DEFAULT '',
		context_from      TEXT DEFAULT '',
		deliver_attachments INTEGER DEFAULT 0,
		deliver_raw       INTEGER,
		timeout_seconds   INTEGER DEFAULT 0
	)`,
	`CREATE INDEX IF NOT EXISTS idx_cron_jobs_due
		ON cron_jobs(enabled, next_run_at)`,
	`CREATE TABLE IF NOT EXISTS cron_runs (
		id             INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id         TEXT NOT NULL REFERENCES cron_jobs(id) ON DELETE CASCADE,
		started_at     DATETIME NOT NULL,
		finished_at    DATETIME,
		status         TEXT NOT NULL,
		output_summary TEXT DEFAULT '',
		error          TEXT DEFAULT '',
		context_run_ids TEXT DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_cron_runs_job_status
		ON cron_runs(job_id, status, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_cron_runs_job
		ON cron_runs(job_id, started_at DESC)`,
	`CREATE TABLE IF NOT EXISTS usage_ledger (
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
	)`,
	`CREATE INDEX IF NOT EXISTS idx_usage_ledger_ts
		ON usage_ledger(ts)`,
	`CREATE INDEX IF NOT EXISTS idx_usage_ledger_session
		ON usage_ledger(session_id, ts)`,
	`CREATE TABLE IF NOT EXISTS skill_meta (
		name          TEXT PRIMARY KEY,
		created_at    DATETIME NOT NULL,
		last_used_at  DATETIME,
		use_count     INTEGER DEFAULT 0,
		origin        TEXT DEFAULT 'user',
		stale         INTEGER DEFAULT 0,
		archived      INTEGER DEFAULT 0,
		pinned        INTEGER DEFAULT 0,
		locked        INTEGER DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS subagent_jobs (
		id          TEXT PRIMARY KEY,
		session_id  TEXT NOT NULL,
		goal        TEXT NOT NULL,
		status      TEXT NOT NULL,
		output      TEXT DEFAULT '',
		error       TEXT DEFAULT '',
		iterations  INTEGER DEFAULT 0,
		branch      TEXT DEFAULT '',
		worktree    TEXT DEFAULT '',
		diff_stat   TEXT DEFAULT '',
		created_at  DATETIME NOT NULL,
		updated_at  DATETIME NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_subagent_jobs_created
		ON subagent_jobs(created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_subagent_jobs_session
		ON subagent_jobs(session_id, created_at DESC)`,
	`CREATE TABLE IF NOT EXISTS webhook_runs (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		hook_name   TEXT NOT NULL,
		received_at DATETIME NOT NULL,
		started_at  DATETIME,
		finished_at DATETIME,
		status      TEXT NOT NULL,
		session_id  TEXT DEFAULT '',
		delivered   INTEGER DEFAULT 0,
		silent      INTEGER DEFAULT 0,
		error       TEXT DEFAULT '',
		duration_ms INTEGER DEFAULT 0
	)`,
	`CREATE INDEX IF NOT EXISTS idx_webhook_runs_hook
		ON webhook_runs(hook_name, received_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_webhook_runs_received
		ON webhook_runs(received_at DESC)`,
	`CREATE TABLE IF NOT EXISTS message_embeddings (
		message_id INTEGER PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
		model      TEXT NOT NULL,
		dim        INTEGER NOT NULL,
		vector     BLOB NOT NULL,
		updated_at DATETIME NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_message_embeddings_model ON message_embeddings(model)`,
	// skill_audit records curator passes and user protection changes. It is
	// append-only; rows never contain content, only names, dates and paths.
	`CREATE TABLE IF NOT EXISTS skill_audit (
		id     INTEGER PRIMARY KEY AUTOINCREMENT,
		ts     DATETIME NOT NULL,
		skill  TEXT NOT NULL DEFAULT '',
		action TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_skill_audit_ts ON skill_audit(ts DESC)`,
	// gateway_inbound_cursors records, per gateway chat, the newest inbound
	// platform message the adapter has already examined. A restarted adapter
	// fetches the messages after it so what a user sent while the bot was
	// offline is answered in the same session instead of being ignored. The
	// composite primary key also serves the per-platform lookup.
	`CREATE TABLE IF NOT EXISTS gateway_inbound_cursors (
		platform        TEXT NOT NULL,
		chat_id         TEXT NOT NULL,
		last_message_id TEXT NOT NULL,
		updated_at      DATETIME NOT NULL,
		PRIMARY KEY (platform, chat_id)
	)`,
	// mcp_quota counts guest MCP requests per caller, guest and UTC day. Rows
	// are durable so a restart never resets a daily allowance; the day index
	// serves the global daily sum.
	`CREATE TABLE IF NOT EXISTS mcp_quota (
		client     TEXT NOT NULL,
		guest_id   TEXT NOT NULL,
		day        TEXT NOT NULL,
		requests   INTEGER NOT NULL DEFAULT 0,
		tokens     INTEGER NOT NULL DEFAULT 0,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (client, guest_id, day)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_mcp_quota_day ON mcp_quota(day)`,
}

// postMigrationStatements create indexes over columns added by the additive
// ALTER loop, so they must run after it on both fresh and upgraded databases.
var postMigrationStatements = []string{
	`CREATE INDEX IF NOT EXISTS idx_sessions_archived
		ON sessions(archived_at)`,
	`CREATE INDEX IF NOT EXISTS idx_cron_runs_started
		ON cron_runs(started_at)`,
}

// ftsStatements create the FTS5 index. It is an external-content table over
// messages, and the triggers keep it in sync for inserts, updates (including
// the is_compressed flag flip) and deletes (including ON DELETE CASCADE).
var ftsStatements = []string{
	`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
		content,
		session_id UNINDEXED,
		role UNINDEXED,
		content='messages',
		content_rowid='id'
	)`,
	`CREATE TRIGGER IF NOT EXISTS messages_fts_after_insert AFTER INSERT ON messages BEGIN
		INSERT INTO messages_fts(rowid, content, session_id, role)
		VALUES (new.id, new.content, new.session_id, new.role);
	END`,
	`CREATE TRIGGER IF NOT EXISTS messages_fts_after_delete AFTER DELETE ON messages BEGIN
		INSERT INTO messages_fts(messages_fts, rowid, content, session_id, role)
		VALUES ('delete', old.id, old.content, old.session_id, old.role);
	END`,
	`CREATE TRIGGER IF NOT EXISTS messages_fts_after_update AFTER UPDATE ON messages BEGIN
		INSERT INTO messages_fts(messages_fts, rowid, content, session_id, role)
		VALUES ('delete', old.id, old.content, old.session_id, old.role);
		INSERT INTO messages_fts(rowid, content, session_id, role)
		VALUES (new.id, new.content, new.session_id, new.role);
	END`,
}

// nowUTC returns the current time truncated to the precision the database
// stores.
func nowUTC() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// formatDBTime renders t in the store's fixed UTC layout.
func formatDBTime(t time.Time) string {
	return t.UTC().Format(dbTimeLayout)
}

// formatDBTimePtr renders an optional time as NULL or text.
func formatDBTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatDBTime(*t)
}

// withTx runs fn inside a transaction, committing on success and rolling back
// on error or panic.
func (s *Store) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// execRowsAffected runs a statement and reports how many rows it changed.
func execRowsAffected(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// placeholders renders "?, ?, ?" for n values.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// int64Args converts ids to driver arguments.
func int64Args(ids []int64) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

// boolToInt maps a bool to SQLite's 0/1.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
