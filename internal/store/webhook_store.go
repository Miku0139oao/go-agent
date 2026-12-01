package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// WebhookRun is one inbound webhook execution record.
type WebhookRun struct {
	ID         int64
	HookName   string
	ReceivedAt time.Time
	StartedAt  time.Time
	FinishedAt *time.Time
	Status     string // running | ok | silent | error
	SessionID  string
	Delivered  bool
	Silent     bool
	Error      string
	Duration   time.Duration
}

// WebhookRunResult carries the fields FinishWebhookRun updates.
type WebhookRunResult struct {
	Status     string
	SessionID  string
	Delivered  bool
	Silent     bool
	Error      string
	FinishedAt time.Time
	Duration   time.Duration
}

const webhookRunColumns = `id, hook_name, received_at, started_at, finished_at,
	status, COALESCE(session_id, ''), COALESCE(delivered, 0), COALESCE(silent, 0),
	COALESCE(error, ''), COALESCE(duration_ms, 0)`

// RecordWebhookRun inserts a run record and fills run.ID. Zero times and an
// empty status are filled with now and "running".
func (s *Store) RecordWebhookRun(ctx context.Context, run *WebhookRun) error {
	if run == nil {
		return errors.New("store: nil webhook run")
	}
	if strings.TrimSpace(run.HookName) == "" {
		return errors.New("store: webhook run has no hook_name")
	}
	if run.ReceivedAt.IsZero() {
		run.ReceivedAt = nowUTC()
	}
	if run.StartedAt.IsZero() {
		run.StartedAt = run.ReceivedAt
	}
	if strings.TrimSpace(run.Status) == "" {
		run.Status = "running"
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO webhook_runs (
			hook_name, received_at, started_at, finished_at, status, session_id,
			delivered, silent, error, duration_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.HookName, formatDBTime(run.ReceivedAt), formatDBTime(run.StartedAt),
		formatDBTimePtr(run.FinishedAt), run.Status, run.SessionID,
		boolToInt(run.Delivered), boolToInt(run.Silent), run.Error,
		run.Duration.Milliseconds())
	if err != nil {
		return fmt.Errorf("store: record webhook run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("store: record webhook run: %w", err)
	}
	run.ID = id
	return nil
}

// FinishWebhookRun updates a recorded run with its outcome. A zero FinishedAt
// becomes now and an empty status becomes "error". It returns ErrNotFound when
// id does not exist.
func (s *Store) FinishWebhookRun(ctx context.Context, id int64, res WebhookRunResult) error {
	if id <= 0 {
		return errors.New("store: invalid webhook run id")
	}
	status := strings.TrimSpace(res.Status)
	if status == "" {
		status = "error"
	}
	finishedAt := res.FinishedAt
	if finishedAt.IsZero() {
		finishedAt = nowUTC()
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE webhook_runs SET
			status = ?, session_id = ?, delivered = ?, silent = ?, error = ?,
			finished_at = ?, duration_ms = ?
		 WHERE id = ?`,
		status, res.SessionID, boolToInt(res.Delivered), boolToInt(res.Silent),
		res.Error, formatDBTime(finishedAt), res.Duration.Milliseconds(), id)
	if err != nil {
		return fmt.Errorf("store: finish webhook run: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: finish webhook run: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// ListWebhookRuns returns the most recent runs, newest first. An empty hook
// lists every hook. A non-positive limit means 50 and is capped at 500.
func (s *Store) ListWebhookRuns(ctx context.Context, hook string, limit int) ([]*WebhookRun, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	query := `SELECT ` + webhookRunColumns + ` FROM webhook_runs`
	args := make([]any, 0, 2)
	if h := strings.TrimSpace(hook); h != "" {
		query += ` WHERE hook_name = ?`
		args = append(args, h)
	}
	query += ` ORDER BY received_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list webhook runs: %w", err)
	}
	defer rows.Close()

	runs := make([]*WebhookRun, 0, limit)
	for rows.Next() {
		var (
			run        WebhookRun
			finishedAt sql.NullTime
			durationMs int64
		)
		if err := rows.Scan(
			&run.ID, &run.HookName, &run.ReceivedAt, &run.StartedAt, &finishedAt,
			&run.Status, &run.SessionID, &run.Delivered, &run.Silent, &run.Error, &durationMs,
		); err != nil {
			return nil, fmt.Errorf("store: scan webhook run: %w", err)
		}
		run.FinishedAt = nullTimePtr(finishedAt)
		run.Duration = time.Duration(durationMs) * time.Millisecond
		runs = append(runs, &run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list webhook runs: %w", err)
	}
	return runs, nil
}
