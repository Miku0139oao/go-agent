package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// OutboxKind classifies a gateway_outbox row:
//   - final: the user-facing final answer of an agent turn;
//   - deliver: a cron/webhook delivery;
//   - progress: the platform id of a live "working" message (no body).
type OutboxKind string

const (
	OutboxKindFinal    OutboxKind = "final"
	OutboxKindDeliver  OutboxKind = "deliver"
	OutboxKindProgress OutboxKind = "progress"
)

// OutboxStatus is the lifecycle state of an outbox row.
//
//	final/deliver: pending -> sending -> sent | failed (retry: back to pending)
//	progress:      live -> done | cleaned | failed
type OutboxStatus string

const (
	OutboxPending OutboxStatus = "pending"
	OutboxSending OutboxStatus = "sending"
	OutboxSent    OutboxStatus = "sent"
	OutboxFailed  OutboxStatus = "failed"
	OutboxLive    OutboxStatus = "live"
	OutboxDone    OutboxStatus = "done"
	OutboxCleaned OutboxStatus = "cleaned"
)

// OutboxEntry is one row of the gateway delivery outbox. Bodies are stored
// redacted and byte-capped by the gateway; progress rows carry only the
// platform message id.
type OutboxEntry struct {
	ID        int64
	IdemKey   string
	Platform  string
	ChatID    string
	UserID    string
	Kind      OutboxKind
	Body      string
	ReplyTo   string
	MessageID string
	Status    OutboxStatus
	Attempts  int
	// SentChunks counts how many leading chunks of Body have already been
	// delivered. A retry resumes at SentChunks instead of resending the whole
	// answer, so a failure on chunk 3 of 5 does not duplicate chunks 1-2.
	SentChunks    int
	NextAttemptAt time.Time
	LastError     string
	InstanceID    string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// outboxSchema is the idempotent DDL for the gateway outbox. It lives here
// rather than in db.go so the outbox can land without touching the shared
// migration list; every outbox method applies it lazily (see ensureOutbox).
var outboxSchema = []string{
	`CREATE TABLE IF NOT EXISTS gateway_outbox (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		idem_key        TEXT NOT NULL UNIQUE,
		platform        TEXT NOT NULL,
		chat_id         TEXT NOT NULL,
		user_id         TEXT NOT NULL DEFAULT '',
		kind            TEXT NOT NULL,
		body            TEXT NOT NULL DEFAULT '',
		reply_to        TEXT NOT NULL DEFAULT '',
		message_id      TEXT NOT NULL DEFAULT '',
		status          TEXT NOT NULL,
		attempts        INTEGER NOT NULL DEFAULT 0,
		sent_chunks     INTEGER NOT NULL DEFAULT 0,
		next_attempt_at DATETIME NOT NULL,
		last_error      TEXT NOT NULL DEFAULT '',
		instance_id     TEXT NOT NULL DEFAULT '',
		created_at      DATETIME NOT NULL,
		updated_at      DATETIME NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_gateway_outbox_due ON gateway_outbox(status, next_attempt_at)`,
	`CREATE INDEX IF NOT EXISTS idx_gateway_outbox_chat ON gateway_outbox(platform, chat_id, status)`,
}

const outboxColumns = `id, idem_key, platform, chat_id, user_id, kind, body, reply_to,
	message_id, status, attempts, sent_chunks, next_attempt_at, last_error,
	instance_id, created_at, updated_at`

// ensureOutbox applies the outbox DDL. It must run before any transaction is
// opened: the store uses a single pooled connection (SetMaxOpenConns(1)), so
// an Exec issued from inside a transaction closure would wait forever for the
// connection the transaction itself holds. Every outbox method calls it
// first — reads included — so the schema also exists on :memory: databases
// and legacy files opened before the table was introduced.
func (s *Store) ensureOutbox(ctx context.Context) error {
	s.outboxOnce.Do(func() {
		s.outboxErr = s.applyOutboxSchema(ctx)
	})
	return s.outboxErr
}

// applyOutboxSchema creates the table and adds the columns introduced after the
// first release. It must not use a transaction (see ensureOutbox's doc).
func (s *Store) applyOutboxSchema(ctx context.Context) error {
	for _, stmt := range outboxSchema {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: outbox schema: %w", err)
		}
	}
	// Chunked-delivery progress (added after the table shipped): existing
	// databases get the column here, new ones already have it.
	for _, col := range outboxAddedColumns {
		exists, err := columnExists(ctx, s.db, "gateway_outbox", col.name)
		if err != nil {
			return fmt.Errorf("store: outbox schema: %w", err)
		}
		if exists {
			continue
		}
		if _, err := s.db.ExecContext(ctx, col.ddl); err != nil {
			return fmt.Errorf("store: outbox schema %s: %w", col.name, err)
		}
	}
	return nil
}

// outboxAddedColumns are the gateway_outbox columns added after the table first
// shipped. They are applied lazily because the table itself is lazy.
var outboxAddedColumns = []struct{ name, ddl string }{
	{"sent_chunks", `ALTER TABLE gateway_outbox ADD COLUMN sent_chunks INTEGER NOT NULL DEFAULT 0`},
}

// scanOutboxEntry reads one full row. DATETIME columns are scanned through
// sql.NullTime because the SQLite driver hands them back as time.Time.
func scanOutboxEntry(scan func(dest ...any) error) (OutboxEntry, error) {
	var e OutboxEntry
	var kind, status string
	var next, created, updated sql.NullTime
	if err := scan(
		&e.ID, &e.IdemKey, &e.Platform, &e.ChatID, &e.UserID, &kind, &e.Body,
		&e.ReplyTo, &e.MessageID, &status, &e.Attempts, &e.SentChunks, &next,
		&e.LastError, &e.InstanceID, &created, &updated,
	); err != nil {
		return OutboxEntry{}, err
	}
	e.Kind = OutboxKind(kind)
	e.Status = OutboxStatus(status)
	if next.Valid {
		e.NextAttemptAt = next.Time.UTC()
	}
	if created.Valid {
		e.CreatedAt = created.Time.UTC()
	}
	if updated.Valid {
		e.UpdatedAt = updated.Time.UTC()
	}
	return e, nil
}

// EnqueueOutbox inserts a pending row. The insert is idempotent on IdemKey:
// a duplicate enqueue returns the existing row's id with inserted=false.
// Zero NextAttemptAt/CreatedAt/UpdatedAt default to now; an empty Status
// defaults to pending.
func (s *Store) EnqueueOutbox(ctx context.Context, e OutboxEntry) (id int64, inserted bool, err error) {
	if strings.TrimSpace(e.IdemKey) == "" {
		return 0, false, errors.New("store: outbox idem key is required")
	}
	if err := s.ensureOutbox(ctx); err != nil {
		return 0, false, err
	}
	status := e.Status
	if status == "" {
		status = OutboxPending
	}
	created := e.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	next := e.NextAttemptAt
	if next.IsZero() {
		next = created
	}
	updated := e.UpdatedAt
	if updated.IsZero() {
		updated = created
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO gateway_outbox
		 (idem_key, platform, chat_id, user_id, kind, body, reply_to, message_id,
		  status, attempts, next_attempt_at, last_error, instance_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(idem_key) DO NOTHING`,
		e.IdemKey, e.Platform, e.ChatID, e.UserID, string(e.Kind), e.Body,
		e.ReplyTo, e.MessageID, string(status), e.Attempts, formatDBTime(next),
		e.LastError, e.InstanceID, formatDBTime(created), formatDBTime(updated))
	if err != nil {
		return 0, false, fmt.Errorf("store: enqueue outbox: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, false, fmt.Errorf("store: enqueue outbox: %w", err)
	}
	if n > 0 {
		id, err := res.LastInsertId()
		if err != nil {
			return 0, false, fmt.Errorf("store: enqueue outbox: %w", err)
		}
		return id, true, nil
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT id FROM gateway_outbox WHERE idem_key = ?`, e.IdemKey).Scan(&id); err != nil {
		return 0, false, fmt.Errorf("store: enqueue outbox: %w", err)
	}
	return id, false, nil
}

// ClaimOutbox moves one pending final/deliver row to sending for instanceID
// and returns the claimed row (attempts already incremented). A row that is
// no longer pending returns ok=false; a claim miss means another claimer owns
// delivery, so callers treat it as a no-op.
func (s *Store) ClaimOutbox(ctx context.Context, id int64, instanceID string, now time.Time) (OutboxEntry, bool, error) {
	if err := s.ensureOutbox(ctx); err != nil {
		return OutboxEntry{}, false, err
	}
	var out OutboxEntry
	var ok bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE gateway_outbox
			 SET status = ?, attempts = attempts + 1, instance_id = ?, updated_at = ?
			 WHERE id = ? AND status = ? AND kind IN (?, ?)`,
			string(OutboxSending), instanceID, formatDBTime(now),
			id, string(OutboxPending), string(OutboxKindFinal), string(OutboxKindDeliver))
		if err != nil {
			return fmt.Errorf("store: claim outbox: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: claim outbox: %w", err)
		}
		if n == 0 {
			return nil
		}
		row := tx.QueryRowContext(ctx,
			`SELECT `+outboxColumns+` FROM gateway_outbox WHERE id = ? AND status = ?`,
			id, string(OutboxSending))
		entry, err := scanOutboxEntry(row.Scan)
		if err != nil {
			return fmt.Errorf("store: claim outbox: %w", err)
		}
		out, ok = entry, true
		return nil
	})
	return out, ok, err
}

// OutboxStatusByID reports one row's lifecycle status. deliverFinal polls it
// after losing the claim race to the outbox worker, to learn whether the
// answer actually reached the channel before deciding to skip the feedback
// prompt.
func (s *Store) OutboxStatusByID(ctx context.Context, id int64) (OutboxStatus, error) {
	if err := s.ensureOutbox(ctx); err != nil {
		return "", err
	}
	var status string
	if err := s.db.QueryRowContext(ctx,
		`SELECT status FROM gateway_outbox WHERE id = ?`, id).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("store: outbox row %d: %w", id, sql.ErrNoRows)
		}
		return "", fmt.Errorf("store: outbox status: %w", err)
	}
	return OutboxStatus(status), nil
}

// ClaimDueOutbox claims up to limit due pending final/deliver rows (ordered by
// next_attempt_at then id) for instanceID and returns them with attempts
// already incremented. Progress rows are never claimed.
func (s *Store) ClaimDueOutbox(ctx context.Context, instanceID string, now time.Time, limit int) ([]OutboxEntry, error) {
	if limit <= 0 {
		limit = 10
	}
	if err := s.ensureOutbox(ctx); err != nil {
		return nil, err
	}
	var out []OutboxEntry
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id FROM gateway_outbox
			 WHERE kind IN (?, ?) AND status = ? AND next_attempt_at <= ?
			 ORDER BY next_attempt_at, id LIMIT ?`,
			string(OutboxKindFinal), string(OutboxKindDeliver), string(OutboxPending),
			formatDBTime(now), limit)
		if err != nil {
			return fmt.Errorf("store: claim due outbox: %w", err)
		}
		ids := make([]int64, 0, limit)
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return fmt.Errorf("store: claim due outbox: %w", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: claim due outbox: %w", err)
		}
		_ = rows.Close()
		for _, id := range ids {
			res, err := tx.ExecContext(ctx,
				`UPDATE gateway_outbox
				 SET status = ?, attempts = attempts + 1, instance_id = ?, updated_at = ?
				 WHERE id = ? AND status = ?`,
				string(OutboxSending), instanceID, formatDBTime(now), id, string(OutboxPending))
			if err != nil {
				return fmt.Errorf("store: claim due outbox: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("store: claim due outbox: %w", err)
			}
			if n == 0 {
				continue
			}
			row := tx.QueryRowContext(ctx,
				`SELECT `+outboxColumns+` FROM gateway_outbox WHERE id = ?`, id)
			entry, err := scanOutboxEntry(row.Scan)
			if err != nil {
				return fmt.Errorf("store: claim due outbox: %w", err)
			}
			out = append(out, entry)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RecordOutboxChunks records how many leading chunks of a claimed row have
// been delivered, so a retry resumes at that chunk instead of resending the
// whole answer. The update is guarded by status=sending AND instance_id so a
// row canceled by /clear or swept after a crash is never touched; zero rows
// affected is not an error (the row was handled elsewhere).
func (s *Store) RecordOutboxChunks(ctx context.Context, id int64, instanceID string, chunks int) error {
	if err := s.ensureOutbox(ctx); err != nil {
		return err
	}
	if chunks < 0 {
		chunks = 0
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE gateway_outbox
		 SET sent_chunks = ?, updated_at = ?
		 WHERE id = ? AND status = ? AND instance_id = ?`,
		chunks, formatDBTime(time.Now()), id, string(OutboxSending), instanceID); err != nil {
		return fmt.Errorf("store: record outbox chunks: %w", err)
	}
	return nil
}

// CompleteOutbox records the outcome of one claimed attempt. The update is
// guarded by status=sending AND instance_id=instanceID so a row canceled by
// /clear (status failed) or swept after a crash is never revived by a late
// completion; zero rows affected is not an error (the row was already
// handled elsewhere).
func (s *Store) CompleteOutbox(ctx context.Context, id int64, instanceID string, status OutboxStatus, lastError string, next time.Time) error {
	if err := s.ensureOutbox(ctx); err != nil {
		return err
	}
	if next.IsZero() {
		next = time.Now()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE gateway_outbox
		 SET status = ?, last_error = ?, next_attempt_at = ?, updated_at = ?
		 WHERE id = ? AND status = ? AND instance_id = ?`,
		string(status), lastError, formatDBTime(next), formatDBTime(time.Now()),
		id, string(OutboxSending), instanceID)
	if err != nil {
		return fmt.Errorf("store: complete outbox: %w", err)
	}
	_, err = res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: complete outbox: %w", err)
	}
	return nil
}

// RecordOutboxLive records the platform id of a live progress message. The
// row carries instanceID so the owning process's own sweep never touches an
// in-flight "working" message (H1); a conflicting idem_key (the same platform
// message recorded twice) returns the existing row's id.
func (s *Store) RecordOutboxLive(ctx context.Context, e OutboxEntry) (int64, error) {
	if err := s.ensureOutbox(ctx); err != nil {
		return 0, err
	}
	if strings.TrimSpace(e.MessageID) == "" {
		return 0, errors.New("store: outbox live message id is required")
	}
	idem := strings.TrimSpace(e.IdemKey)
	if idem == "" {
		idem = "live:" + e.Platform + ":" + e.MessageID
	}
	now := e.CreatedAt
	if now.IsZero() {
		now = time.Now()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO gateway_outbox
		 (idem_key, platform, chat_id, user_id, kind, body, reply_to, message_id,
		  status, attempts, next_attempt_at, last_error, instance_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, 0, ?, '', ?, ?, ?)
		 ON CONFLICT(idem_key) DO NOTHING`,
		idem, e.Platform, e.ChatID, e.UserID, string(OutboxKindProgress),
		e.ReplyTo, e.MessageID, string(OutboxLive), formatDBTime(now),
		e.InstanceID, formatDBTime(now), formatDBTime(now))
	if err != nil {
		return 0, fmt.Errorf("store: record outbox live: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: record outbox live: %w", err)
	}
	if n > 0 {
		id, err := res.LastInsertId()
		if err != nil {
			return 0, fmt.Errorf("store: record outbox live: %w", err)
		}
		return id, nil
	}
	var id int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT id FROM gateway_outbox WHERE idem_key = ?`, idem).Scan(&id); err != nil {
		return 0, fmt.Errorf("store: record outbox live: %w", err)
	}
	return id, nil
}

// CloseOutboxLive marks a progress row done/cleaned. The guard on the row's
// owning instance plus status=live keeps a stale sweep from flipping a row
// another process already handled; zero rows affected is not an error.
func (s *Store) CloseOutboxLive(ctx context.Context, id int64, instanceID string, status OutboxStatus, lastError string) error {
	if err := s.ensureOutbox(ctx); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE gateway_outbox
		 SET status = ?, last_error = ?, updated_at = ?
		 WHERE id = ? AND kind = ? AND status = ? AND instance_id = ?`,
		string(status), lastError, formatDBTime(time.Now()),
		id, string(OutboxKindProgress), string(OutboxLive), instanceID)
	if err != nil {
		return fmt.Errorf("store: close outbox live: %w", err)
	}
	_, err = res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: close outbox live: %w", err)
	}
	return nil
}

// RetryOutboxLive schedules another cleanup attempt for a live progress row
// whose delete/edit failed. The row keeps its original instance id on purpose:
// a restarted process's sweep must keep selecting it until the cleanup
// succeeds or ExpireOutbox gives up.
func (s *Store) RetryOutboxLive(ctx context.Context, id int64, lastError string, next time.Time) error {
	if err := s.ensureOutbox(ctx); err != nil {
		return err
	}
	if next.IsZero() {
		next = time.Now()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE gateway_outbox
		 SET attempts = attempts + 1, last_error = ?, next_attempt_at = ?, updated_at = ?
		 WHERE id = ? AND status = ?`,
		lastError, formatDBTime(next), formatDBTime(time.Now()), id, string(OutboxLive))
	if err != nil {
		return fmt.Errorf("store: retry outbox live: %w", err)
	}
	_, err = res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: retry outbox live: %w", err)
	}
	return nil
}

// StaleOutboxLive lists live progress rows owned by some other instance whose
// next cleanup attempt is due. Own-instance rows are never listed: the owning
// turn is responsible for them while the process runs, and a crash changes
// the owner from the restarted process's point of view.
func (s *Store) StaleOutboxLive(ctx context.Context, instanceID string, now time.Time, limit int) ([]OutboxEntry, error) {
	if limit <= 0 {
		limit = 10
	}
	if err := s.ensureOutbox(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+outboxColumns+` FROM gateway_outbox
		 WHERE kind = ? AND status = ? AND COALESCE(instance_id, '') <> ? AND next_attempt_at <= ?
		 ORDER BY id LIMIT ?`,
		string(OutboxKindProgress), string(OutboxLive), instanceID,
		formatDBTime(now), limit)
	if err != nil {
		return nil, fmt.Errorf("store: stale outbox live: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []OutboxEntry
	for rows.Next() {
		entry, err := scanOutboxEntry(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("store: stale outbox live: %w", err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: stale outbox live: %w", err)
	}
	return out, nil
}

// ResetOutboxSending returns every sending row not owned by instanceID to
// pending so the current process can retry it immediately. The single-gateway
// deployment invariant makes this safe without a time lease: any sending row
// owned by another instance belongs to a process that is gone (H2).
func (s *Store) ResetOutboxSending(ctx context.Context, instanceID string, now time.Time) (int, error) {
	if err := s.ensureOutbox(ctx); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE gateway_outbox
		 SET status = ?, next_attempt_at = ?, updated_at = ?
		 WHERE status = ? AND COALESCE(instance_id, '') <> ?`,
		string(OutboxPending), formatDBTime(now), formatDBTime(now),
		string(OutboxSending), instanceID)
	if err != nil {
		return 0, fmt.Errorf("store: reset outbox sending: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: reset outbox sending: %w", err)
	}
	return int(n), nil
}

// ExpireOutbox fails pending/sending/live rows older than maxAge (scrubbing
// their bodies) and prunes terminal rows last touched more than maxAge ago,
// in one transaction. It returns the number of expired and pruned rows.
func (s *Store) ExpireOutbox(ctx context.Context, now time.Time, maxAge time.Duration) (expired, pruned int, err error) {
	if maxAge <= 0 {
		return 0, 0, nil
	}
	if err := s.ensureOutbox(ctx); err != nil {
		return 0, 0, err
	}
	cutoff := formatDBTime(now.Add(-maxAge))
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE gateway_outbox
			 SET status = ?, body = '', message_id = '', last_error = 'expired before delivery', updated_at = ?
			 WHERE status IN (?, ?, ?) AND created_at < ?`,
			string(OutboxFailed), formatDBTime(now),
			string(OutboxPending), string(OutboxSending), string(OutboxLive), cutoff)
		if err != nil {
			return fmt.Errorf("store: expire outbox: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: expire outbox: %w", err)
		}
		expired = int(n)
		res, err = tx.ExecContext(ctx,
			`DELETE FROM gateway_outbox
			 WHERE status IN (?, ?, ?, ?) AND updated_at < ?`,
			string(OutboxSent), string(OutboxFailed), string(OutboxDone), string(OutboxCleaned), cutoff)
		if err != nil {
			return fmt.Errorf("store: expire outbox: %w", err)
		}
		n, err = res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: expire outbox: %w", err)
		}
		pruned = int(n)
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return expired, pruned, nil
}

// OutboxEntriesForChat lists the chat's outbox rows in insertion order. It
// backs diagnostics and the gateway tests' status assertions.
func (s *Store) OutboxEntriesForChat(ctx context.Context, platform, chatID string) ([]OutboxEntry, error) {
	if err := s.ensureOutbox(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+outboxColumns+` FROM gateway_outbox
		 WHERE platform = ? AND chat_id = ? ORDER BY id`,
		platform, chatID)
	if err != nil {
		return nil, fmt.Errorf("store: outbox entries for chat: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []OutboxEntry
	for rows.Next() {
		entry, err := scanOutboxEntry(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("store: outbox entries for chat: %w", err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: outbox entries for chat: %w", err)
	}
	return out, nil
}

// ChatOutboxProgressIDs lists the live progress message ids for one chat, so
// /clear can delete the platform messages before CancelChatOutbox scrubs the
// rows.
func (s *Store) ChatOutboxProgressIDs(ctx context.Context, platform, chatID string) ([]string, error) {
	if err := s.ensureOutbox(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT message_id FROM gateway_outbox
		 WHERE platform = ? AND chat_id = ? AND kind = ? AND status = ? AND message_id <> ''
		 ORDER BY id`,
		platform, chatID, string(OutboxKindProgress), string(OutboxLive))
	if err != nil {
		return nil, fmt.Errorf("store: outbox progress ids: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: outbox progress ids: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: outbox progress ids: %w", err)
	}
	return ids, nil
}

// CancelChatOutbox fails the chat's pending/sending deliveries and cleans its
// live progress rows, scrubbing body and message_id so /clear does not leave
// a second readable copy of the conversation's answers in SQLite (H4).
func (s *Store) CancelChatOutbox(ctx context.Context, platform, chatID string) (int, error) {
	if err := s.ensureOutbox(ctx); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE gateway_outbox
		 SET status = CASE kind WHEN ? THEN ? ELSE ? END,
		     body = '', message_id = '', last_error = 'canceled by /clear', updated_at = ?
		 WHERE platform = ? AND chat_id = ? AND status IN (?, ?, ?)`,
		string(OutboxKindProgress), string(OutboxCleaned), string(OutboxFailed),
		formatDBTime(time.Now()), platform, chatID,
		string(OutboxPending), string(OutboxSending), string(OutboxLive))
	if err != nil {
		return 0, fmt.Errorf("store: cancel chat outbox: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: cancel chat outbox: %w", err)
	}
	return int(n), nil
}
