// Package store implements go-agent's persistence layer on pure-Go SQLite
// (modernc.org/sqlite, no cgo). It holds chat sessions and messages (with an
// FTS5 full-text index kept in sync by triggers), and the cron job registry.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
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
	// dsnPragmas are applied to every new connection. busy_timeout lets a
	// second process wait instead of failing immediately on a locked database;
	// foreign_keys enables ON DELETE CASCADE (SQLite leaves it off by default);
	// _txlock=immediate makes BeginTx take the write lock up front so a
	// read-then-write transaction waits via busy_timeout instead of failing
	// with SQLITE_BUSY_SNAPSHOT when another process (gateway service, TUI)
	// commits between the read and the write.
	dsnPragmas = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate"
	// dbTimeLayout is the fixed-width, UTC, lexicographically sortable format
	// used for every timestamp the store writes. SQLite's CURRENT_TIMESTAMP
	// default uses the same prefix (space-separated UTC), so values written by
	// either path sort consistently.
	dbTimeLayout = "2006-01-02 15:04:05.000000"
)

// Store wraps a SQLite database. All methods are safe for concurrent use; the
// connection pool is limited to one connection so writers serialize and the
// `:memory:` database keeps its state alive.
type Store struct {
	db        *sql.DB
	path      string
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
}

// Open opens (or creates) the SQLite database at dbPath and runs the idempotent
// schema migrations. The special paths ":memory:" and "" create a private
// in-memory database. WAL journaling is requested for file-backed databases
// and falls back to the rollback journal when the filesystem refuses it; the
// fallback is reported through Warnings.
func Open(dbPath string) (*Store, error) {
	dsn := buildDSN(dbPath)
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %q: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping %q: %w", dbPath, err)
	}

	s := &Store{db: db, path: dbPath}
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
		return nil, fmt.Errorf("store: migrate %q: %w", dbPath, err)
	}
	return s, nil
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

// Close releases the underlying database handle. Safe for concurrent and repeated calls.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closeErr = s.db.Close()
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
