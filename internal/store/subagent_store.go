package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Subagent job statuses.
const (
	// SubagentRunning marks a job whose goroutine is still executing.
	SubagentRunning = "running"
	// SubagentCompleted marks a job that produced a final report.
	SubagentCompleted = "completed"
	// SubagentFailed marks a job that ended with an error.
	SubagentFailed = "failed"
	// SubagentCancelled marks a job stopped through agent_manage cancel.
	SubagentCancelled = "cancelled"
)

// SubagentJob is one asynchronous delegated task.
type SubagentJob struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"session_id"`
	Goal       string    `json:"goal"`
	Status     string    `json:"status"`
	Output     string    `json:"output,omitempty"`
	Error      string    `json:"error,omitempty"`
	Iterations int       `json:"iterations"`
	Branch     string    `json:"branch,omitempty"`
	Worktree   string    `json:"worktree,omitempty"`
	DiffStat   string    `json:"diff_stat,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

const subagentJobColumns = `id, session_id, goal, COALESCE(status, ''),
	COALESCE(output, ''), COALESCE(error, ''), COALESCE(iterations, 0),
	COALESCE(branch, ''), COALESCE(worktree, ''), COALESCE(diff_stat, ''),
	created_at, updated_at`

func scanSubagentJob(sc rowScanner) (*SubagentJob, error) {
	var job SubagentJob
	if err := sc.Scan(
		&job.ID, &job.SessionID, &job.Goal, &job.Status,
		&job.Output, &job.Error, &job.Iterations,
		&job.Branch, &job.Worktree, &job.DiffStat,
		&job.CreatedAt, &job.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &job, nil
}

// CreateSubagentJob records a job before its goroutine starts.
func (s *Store) CreateSubagentJob(ctx context.Context, job *SubagentJob) error {
	if job == nil {
		return fmt.Errorf("store: nil subagent job")
	}
	job.ID = strings.TrimSpace(job.ID)
	job.SessionID = strings.TrimSpace(job.SessionID)
	if job.ID == "" || job.SessionID == "" {
		return fmt.Errorf("store: subagent job needs id and session_id")
	}
	now := nowUTC()
	if job.CreatedAt.IsZero() {
		job.CreatedAt = now
	}
	job.UpdatedAt = now
	if strings.TrimSpace(job.Status) == "" {
		job.Status = SubagentRunning
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO subagent_jobs (
			id, session_id, goal, status, output, error, iterations,
			branch, worktree, diff_stat, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.ID, job.SessionID, job.Goal, job.Status, job.Output, job.Error, job.Iterations,
		job.Branch, job.Worktree, job.DiffStat,
		formatDBTime(job.CreatedAt), formatDBTime(job.UpdatedAt))
	if err != nil {
		return fmt.Errorf("store: create subagent job %s: %w", job.ID, err)
	}
	return nil
}

// UpdateSubagentJobResult records a terminal status and its report. Missing
// jobs return ErrNotFound.
func (s *Store) UpdateSubagentJobResult(ctx context.Context, id, status, output, errText string, iterations int, diffStat string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("store: subagent job id is required")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE subagent_jobs
		 SET status = ?, output = ?, error = ?, iterations = ?, diff_stat = ?, updated_at = ?
		 WHERE id = ?`,
		status, output, errText, iterations, diffStat, formatDBTime(nowUTC()), id)
	if err != nil {
		return fmt.Errorf("store: update subagent job %s: %w", id, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetSubagentJob loads one job by id. Missing rows return ErrNotFound.
func (s *Store) GetSubagentJob(ctx context.Context, id string) (*SubagentJob, error) {
	return s.getSubagentJob(ctx, strings.TrimSpace(id), "")
}

// GetSubagentJobForSession loads one job only when it belongs to sessionID.
// A job owned by another session is reported as ErrNotFound, so a tool bound
// to one chat can never read another chat's delegated work.
func (s *Store) GetSubagentJobForSession(ctx context.Context, id, sessionID string) (*SubagentJob, error) {
	return s.getSubagentJob(ctx, strings.TrimSpace(id), strings.TrimSpace(sessionID))
}

func (s *Store) getSubagentJob(ctx context.Context, id, sessionID string) (*SubagentJob, error) {
	query := `SELECT ` + subagentJobColumns + ` FROM subagent_jobs WHERE id = ?`
	args := []any{id}
	if sessionID != "" {
		query += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	row := s.db.QueryRowContext(ctx, query, args...)
	job, err := scanSubagentJob(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get subagent job %s: %w", id, err)
	}
	return job, nil
}

// ListSubagentJobs returns the most recent jobs, newest first. limit <= 0
// defaults to 20 and is capped at 200.
func (s *Store) ListSubagentJobs(ctx context.Context, limit int) ([]*SubagentJob, error) {
	return s.listSubagentJobs(ctx, "", limit)
}

// ListSubagentJobsBySession returns the most recent jobs owned by sessionID.
func (s *Store) ListSubagentJobsBySession(ctx context.Context, sessionID string, limit int) ([]*SubagentJob, error) {
	return s.listSubagentJobs(ctx, strings.TrimSpace(sessionID), limit)
}

func (s *Store) listSubagentJobs(ctx context.Context, sessionID string, limit int) ([]*SubagentJob, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	query := `SELECT ` + subagentJobColumns + ` FROM subagent_jobs`
	var args []any
	if sessionID != "" {
		query += ` WHERE session_id = ?`
		args = append(args, sessionID)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list subagent jobs: %w", err)
	}
	defer rows.Close()

	jobs := make([]*SubagentJob, 0, limit)
	for rows.Next() {
		job, err := scanSubagentJob(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan subagent job: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list subagent jobs: %w", err)
	}
	return jobs, nil
}
