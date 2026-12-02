package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Retention support: archive visibility and pruning. The Session struct stays
// unchanged (sessions.go is deliberately untouched); archived_at lives only in
// the schema and is read through the queries in this file. Archived is a
// visibility flag, not an access-control boundary: FTS search still finds
// archived content until the messages are pruned.

// RetentionCandidate describes one session the pruner may delete. Messages and
// SubagentJobs are row counts; the checkpoint/spill fields are filled by the
// retention package, which owns the disk layout.
type RetentionCandidate struct {
	ID              string
	Source          string
	Title           string
	UpdatedAt       time.Time
	ArchivedAt      time.Time
	Messages        int
	SubagentJobs    int
	CheckpointFiles int
	CheckpointBytes int64
	SpillBytes      int64
}

// PruneResult reports what one prune batch removed.
type PruneResult struct {
	Sessions     int
	Messages     int
	SubagentJobs int
}

// ArchivedSessionIDs returns the ids of archived sessions, most recently
// updated first. A non-positive limit means 1000.
func (s *Store) ArchivedSessionIDs(ctx context.Context, limit int) (map[string]bool, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE archived_at IS NOT NULL
		 ORDER BY updated_at DESC, created_at DESC, id DESC
		 LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: archived session ids: %w", err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: archived session ids: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// ArchiveSession stamps archived_at on a session. It reports whether the row
// changed; an already-archived session returns (false, nil), and a missing one
// returns (false, ErrNotFound).
func (s *Store) ArchiveSession(ctx context.Context, id string, at time.Time) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, ErrNotFound
	}
	if at.IsZero() {
		at = nowUTC()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET archived_at = ? WHERE id = ? AND archived_at IS NULL`,
		formatDBTime(at), id)
	if err != nil {
		return false, fmt.Errorf("store: archive session %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: archive session %s: %w", id, err)
	}
	if n > 0 {
		return true, nil
	}
	exists, err := s.sessionExists(ctx, id)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, ErrNotFound
	}
	return false, nil
}

// UnarchiveSession clears archived_at. An unarchived session returns
// (false, nil); a missing one returns (false, ErrNotFound).
func (s *Store) UnarchiveSession(ctx context.Context, id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, ErrNotFound
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET archived_at = NULL WHERE id = ? AND archived_at IS NOT NULL`, id)
	if err != nil {
		return false, fmt.Errorf("store: unarchive session %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: unarchive session %s: %w", id, err)
	}
	if n > 0 {
		return true, nil
	}
	exists, err := s.sessionExists(ctx, id)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, ErrNotFound
	}
	return false, nil
}

// SessionExists reports whether the sessions row exists. A live runner uses it
// to notice that another process deleted its session, so the chat can start a
// fresh one before the next write fails on the foreign key.
func (s *Store) SessionExists(ctx context.Context, id string) (bool, error) {
	if strings.TrimSpace(id) == "" {
		return false, nil
	}
	return s.sessionExists(ctx, id)
}

func (s *Store) sessionExists(ctx context.Context, id string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: session lookup %s: %w", id, err)
	}
	return true, nil
}

// ListArchivableSessions returns the ids of unarchived sessions idle since
// before cutoff, oldest first, capped at 10000. It never writes; the retention
// sweep uses it to preview a dry-run archive step.
func (s *Store) ListArchivableSessions(ctx context.Context, cutoff time.Time) ([]string, error) {
	if cutoff.IsZero() {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE archived_at IS NULL AND updated_at < ?
		 ORDER BY updated_at ASC, created_at ASC, id ASC
		 LIMIT 10000`, formatDBTime(cutoff))
	if err != nil {
		return nil, fmt.Errorf("store: list archivable sessions: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: list archivable sessions: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ArchiveIdleSessions archives every unarchived session whose updated_at is
// before cutoff and returns the affected ids. Ids are selected in one query
// and updated in the same transaction, so the returned list matches the rows
// actually changed.
func (s *Store) ArchiveIdleSessions(ctx context.Context, cutoff time.Time) ([]string, error) {
	if cutoff.IsZero() {
		return nil, nil
	}
	var archived []string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id FROM sessions
			 WHERE archived_at IS NULL AND updated_at < ?
			 ORDER BY updated_at ASC, created_at ASC, id ASC
			 LIMIT 10000`, formatDBTime(cutoff))
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			archived = append(archived, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(archived) == 0 {
			return nil
		}
		args := make([]any, 0, len(archived)+1)
		args = append(args, formatDBTime(nowUTC()))
		args = append(args, stringArgs(archived)...)
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET archived_at = ?
			 WHERE archived_at IS NULL AND id IN (`+placeholders(len(archived))+`)`,
			args...); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("store: archive idle sessions: %w", err)
	}
	return archived, nil
}

// ListVisibleSessions is ListSessions restricted to non-archived sessions.
// The filter runs in SQL before LIMIT/OFFSET so paging stays dense. Limits
// follow ListSessions: non-positive means 50, capped at 500.
func (s *Store) ListVisibleSessions(ctx context.Context, limit, offset int) ([]*Session, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+sessionColumns+`
		 FROM sessions
		 WHERE archived_at IS NULL
		 ORDER BY updated_at DESC, created_at DESC, id DESC
		 LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("store: list visible sessions: %w", err)
	}
	defer rows.Close()
	sessions := make([]*Session, 0, limit)
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan session: %w", err)
		}
		sessions = append(sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list visible sessions: %w", err)
	}
	return sessions, nil
}

// retentionCandidateColumns selects one candidate plus its row counts.
// archived_at is selected directly (never through COALESCE, which would lose
// the DATETIME decltype and make the driver return TEXT).
const retentionCandidateColumns = `s.id, s.source, COALESCE(s.title, ''),
	s.updated_at, s.archived_at,
	(SELECT COUNT(*) FROM messages m WHERE m.session_id = s.id),
	(SELECT COUNT(*) FROM subagent_jobs j WHERE j.session_id = s.id)`

// ListRetentionCandidates returns prune candidates, oldest first: sessions
// idle since before olderThan (skipped when zero) plus, when maxSessions > 0,
// archived sessions outside the newest maxSessions. The overflow set is
// restricted to archived sessions so a session opened minutes ago can never be
// pruned merely for being beyond the cap. Exclusions are the caller's job.
func (s *Store) ListRetentionCandidates(ctx context.Context, olderThan time.Time, maxSessions, limit int) ([]RetentionCandidate, error) {
	if limit <= 0 {
		limit = 1000
	}
	if limit > 5000 {
		limit = 5000
	}
	out := make([]RetentionCandidate, 0, limit)
	seen := make(map[string]bool, limit)

	appendRows := func(rows *sql.Rows) error {
		defer rows.Close()
		for rows.Next() {
			c, err := scanRetentionCandidate(rows)
			if err != nil {
				return err
			}
			if seen[c.ID] || len(out) >= limit {
				continue
			}
			seen[c.ID] = true
			out = append(out, c)
		}
		return rows.Err()
	}

	if !olderThan.IsZero() {
		rows, err := s.db.QueryContext(ctx,
			`SELECT `+retentionCandidateColumns+`
			 FROM sessions s
			 WHERE s.updated_at < ?
			 ORDER BY s.updated_at ASC, s.created_at ASC, s.id ASC
			 LIMIT ?`, formatDBTime(olderThan), limit)
		if err != nil {
			return nil, fmt.Errorf("store: retention candidates: %w", err)
		}
		if err := appendRows(rows); err != nil {
			return nil, fmt.Errorf("store: retention candidates: %w", err)
		}
	}

	if maxSessions > 0 && len(out) < limit {
		// Archived sessions outside the newest maxSessions. NOT IN keeps the
		// newest N protected regardless of archiving state.
		rows, err := s.db.QueryContext(ctx,
			`SELECT `+retentionCandidateColumns+`
			 FROM sessions s
			 WHERE s.archived_at IS NOT NULL
			   AND s.id NOT IN (
			     SELECT id FROM sessions
			     ORDER BY updated_at DESC, created_at DESC, id DESC
			     LIMIT ?)
			 ORDER BY s.updated_at ASC, s.created_at ASC, s.id ASC
			 LIMIT ?`, maxSessions, limit-len(out))
		if err != nil {
			return nil, fmt.Errorf("store: retention overflow: %w", err)
		}
		if err := appendRows(rows); err != nil {
			return nil, fmt.Errorf("store: retention overflow: %w", err)
		}
	}
	return out, nil
}

func scanRetentionCandidate(sc rowScanner) (RetentionCandidate, error) {
	var (
		c          RetentionCandidate
		archivedAt sql.NullTime
	)
	if err := sc.Scan(&c.ID, &c.Source, &c.Title, &c.UpdatedAt, &archivedAt,
		&c.Messages, &c.SubagentJobs); err != nil {
		return RetentionCandidate{}, err
	}
	if archivedAt.Valid {
		c.ArchivedAt = archivedAt.Time
	}
	return c, nil
}

// PruneSessions deletes the given sessions in one transaction. Messages,
// message_embeddings and the FTS index follow via ON DELETE CASCADE and the
// FTS delete trigger; subagent_jobs has no foreign key and is removed
// explicitly. usage_ledger rows are deliberately kept for accounting. Empty
// and duplicate ids are ignored; an empty list is a no-op.
func (s *Store) PruneSessions(ctx context.Context, ids []string) (PruneResult, error) {
	var result PruneResult
	unique := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return result, nil
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		args := stringArgs(unique)
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM messages WHERE session_id IN (`+placeholders(len(unique))+`)`,
			args...).Scan(&result.Messages); err != nil {
			return err
		}
		n, err := execRowsAffected(ctx, tx,
			`DELETE FROM subagent_jobs WHERE session_id IN (`+placeholders(len(unique))+`)`,
			args...)
		if err != nil {
			return err
		}
		result.SubagentJobs = int(n)
		n, err = execRowsAffected(ctx, tx,
			`DELETE FROM sessions WHERE id IN (`+placeholders(len(unique))+`)`,
			args...)
		if err != nil {
			return err
		}
		result.Sessions = int(n)
		return nil
	})
	if err != nil {
		return PruneResult{}, fmt.Errorf("store: prune sessions: %w", err)
	}
	return result, nil
}

// PruneCronRunsBefore deletes cron run history started before the cutoff and
// reports how many rows were removed.
func (s *Store) PruneCronRunsBefore(ctx context.Context, before time.Time) (int, error) {
	if before.IsZero() {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM cron_runs WHERE started_at < ?`, formatDBTime(before))
	if err != nil {
		return 0, fmt.Errorf("store: prune cron runs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: prune cron runs: %w", err)
	}
	return int(n), nil
}

// FreelistBytes reports the free pages currently held by the database file
// (freelist_count * page_size). It is the "space VACUUM would return" metric
// used by the retention auto-vacuum threshold.
func (s *Store) FreelistBytes(ctx context.Context) (int64, error) {
	var pages, pageSize int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&pages); err != nil {
		return 0, fmt.Errorf("store: freelist_count: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("store: page_size: %w", err)
	}
	if pages < 0 || pageSize < 0 {
		return 0, nil
	}
	return pages * pageSize, nil
}

// Vacuum compacts the database file, returning its size before and after.
// In-memory databases are a no-op. The WAL is truncated around the VACUUM so
// the reported file size reflects the compacted main file; a failing
// checkpoint is reported as an error the caller may degrade to a warning.
func (s *Store) Vacuum(ctx context.Context) (beforeBytes, afterBytes int64, err error) {
	if s == nil || s.db == nil {
		return 0, 0, errors.New("store: vacuum: database is not open")
	}
	if isMemoryPath(s.path) {
		return 0, 0, nil
	}
	checkpoint := func() error {
		var busy, logFrames, checkpointed int
		if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).
			Scan(&busy, &logFrames, &checkpointed); err != nil {
			return fmt.Errorf("store: wal_checkpoint: %w", err)
		}
		return nil
	}
	if err := checkpoint(); err != nil {
		return 0, 0, err
	}
	if info, statErr := os.Stat(s.path); statErr == nil {
		beforeBytes = info.Size()
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		return beforeBytes, 0, fmt.Errorf("store: vacuum: %w", err)
	}
	if err := checkpoint(); err != nil {
		return beforeBytes, 0, err
	}
	if info, statErr := os.Stat(s.path); statErr == nil {
		afterBytes = info.Size()
	}
	return beforeBytes, afterBytes, nil
}

// stringArgs converts ids to driver arguments.
func stringArgs(ids []string) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}
