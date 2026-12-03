package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// CronJob is a scheduled agent prompt. ScheduleType is one of "cron",
// "interval" or "once"; ScheduleExpr is the corresponding expression
// (cron spec, duration such as "15m", or RFC3339 timestamp).
type CronJob struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ScheduleType string `json:"schedule_type"`
	ScheduleExpr string `json:"schedule_expr"`
	Prompt       string `json:"prompt"`
	// PreCheck is an optional shell command run before the agent is woken.
	// PreCheckTrigger decides which exit code wakes the agent: "on_zero"
	// (default: exit 0 wakes, stdout is injected into the prompt) or
	// "on_nonzero".
	PreCheck        string `json:"pre_check,omitempty"`
	PreCheckTrigger string `json:"pre_check_trigger,omitempty"`
	// Script, when set, makes this a script-only job: the command runs directly
	// (no LLM) and its output is delivered unless it is empty or [SILENT].
	Script string `json:"script,omitempty"`
	// NoAgent marks a script-only job whose Prompt holds the command to run
	// directly, without calling the LLM.
	NoAgent bool `json:"no_agent,omitempty"`
	// Timezone is an IANA time zone name (e.g. "Asia/Taipei") used to evaluate
	// the schedule; empty means UTC.
	Timezone         string `json:"timezone,omitempty"`
	DeliveryPlatform string `json:"delivery_platform,omitempty"`
	DeliveryTarget   string `json:"delivery_target,omitempty"`
	// DeliverAttachments opts an agent job into MEDIA: directives: lines of
	// the form MEDIA:<absolute path> in the agent's output become attachments
	// delivered after the text. Only the CLI (`cron add --deliver-attachments`)
	// sets it; agent-created jobs always keep it false.
	DeliverAttachments bool `json:"deliver_attachments,omitempty"`
	// DeliverRaw selects raw delivery: the run's output is sent verbatim, with
	// no "Scheduled job ... finished" wrapper, and a failed run arrives as an
	// explicit failure notice. nil inherits the runtime default
	// (cron.deliver_raw, itself false = wrapped). Only the CLI
	// (`cron add --deliver-raw`) sets it; agent-created jobs leave it nil.
	DeliverRaw     *bool      `json:"deliver_raw,omitempty"`
	AllowDangerous bool       `json:"allow_dangerous"`
	Enabled        bool       `json:"enabled"`
	NextRunAt      *time.Time `json:"next_run_at,omitempty"`
	LastRunAt      *time.Time `json:"last_run_at,omitempty"`
	LastStatus     string     `json:"last_status,omitempty"`
	// RetryCount counts the retries already spent on the current streak of
	// transient failures (0 when no retry is pending).
	RetryCount int `json:"retry_count,omitempty"`
	// TimeoutSeconds bounds one run's script/no_agent command. 0 inherits the
	// scheduler default (cron.command_timeout, itself 2m). Long jobs — a PDF
	// download, a mailbox sweep — need more than the default or they time out
	// every single occurrence and never finish.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// LastErrorNotified is the error text most recently delivered, used to
	// dedupe notifications for consecutive identical failures.
	LastErrorNotified string `json:"last_error_notified,omitempty"`
	// ContextFrom lists other jobs whose most recent successful run summary is
	// injected into this job's prompt. Stored as a JSON array.
	ContextFrom []string  `json:"context_from,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// CronRun is one execution of a cron job.
type CronRun struct {
	ID            int64      `json:"id"`
	JobID         string     `json:"job_id"`
	StartedAt     time.Time  `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
	Status        string     `json:"status"`
	OutputSummary string     `json:"output_summary,omitempty"`
	Error         string     `json:"error,omitempty"`
	// ContextRunIDs is the dedupe ledger: for every ContextFrom source still
	// referenced, the id of the source run whose summary has already been
	// injected. A later run skips a source whose latest successful run id
	// matches. Stored as a JSON object.
	ContextRunIDs map[string]int64 `json:"context_run_ids,omitempty"`
}

const cronJobColumns = `id, name, schedule_type, schedule_expr, prompt,
	COALESCE(pre_check, ''), COALESCE(script, ''),
	COALESCE(delivery_platform, ''), COALESCE(delivery_target, ''),
	COALESCE(allow_dangerous, 0), COALESCE(enabled, 1),
	next_run_at, last_run_at,
	COALESCE(last_status, ''), created_at,
	COALESCE(timezone, ''), COALESCE(pre_check_trigger, ''),
	COALESCE(no_agent, 0), COALESCE(retry_count, 0),
	COALESCE(last_error_notified, ''), COALESCE(context_from, ''),
	COALESCE(deliver_attachments, 0), deliver_raw,
	COALESCE(timeout_seconds, 0)`

const cronRunColumns = `id, job_id, started_at, finished_at,
	COALESCE(status, ''), COALESCE(output_summary, ''), COALESCE(error, ''),
	COALESCE(context_run_ids, '')`

func scanCronJob(sc rowScanner) (*CronJob, error) {
	var (
		job         CronJob
		nextRunAt   sql.NullTime
		lastRunAt   sql.NullTime
		deliverRaw  sql.NullBool
		contextFrom string
	)
	if err := sc.Scan(
		&job.ID, &job.Name, &job.ScheduleType, &job.ScheduleExpr, &job.Prompt,
		&job.PreCheck, &job.Script,
		&job.DeliveryPlatform, &job.DeliveryTarget,
		&job.AllowDangerous, &job.Enabled,
		&nextRunAt, &lastRunAt,
		&job.LastStatus, &job.CreatedAt,
		&job.Timezone, &job.PreCheckTrigger,
		&job.NoAgent, &job.RetryCount,
		&job.LastErrorNotified, &contextFrom, &job.DeliverAttachments,
		&deliverRaw, &job.TimeoutSeconds,
	); err != nil {
		return nil, err
	}
	job.NextRunAt = nullTimePtr(nextRunAt)
	job.LastRunAt = nullTimePtr(lastRunAt)
	job.DeliverRaw = nullBoolPtr(deliverRaw)
	refs, err := decodeContextFrom(contextFrom)
	if err != nil {
		return nil, err
	}
	job.ContextFrom = refs
	return &job, nil
}

func scanCronRun(sc rowScanner) (*CronRun, error) {
	var (
		run           CronRun
		finishedAt    sql.NullTime
		contextRunIDs string
	)
	if err := sc.Scan(
		&run.ID, &run.JobID, &run.StartedAt, &finishedAt,
		&run.Status, &run.OutputSummary, &run.Error,
		&contextRunIDs,
	); err != nil {
		return nil, err
	}
	run.FinishedAt = nullTimePtr(finishedAt)
	ledger, err := decodeContextRunIDs(contextRunIDs)
	if err != nil {
		return nil, err
	}
	run.ContextRunIDs = ledger
	return &run, nil
}

// decodeContextFrom parses the stored JSON array. Empty means nil; malformed
// JSON is an error so a corrupt row fails closed instead of silently losing
// its context references.
func decodeContextFrom(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var refs []string
	if err := json.Unmarshal([]byte(raw), &refs); err != nil {
		return nil, fmt.Errorf("store: invalid context_from JSON: %w", err)
	}
	return refs, nil
}

// encodeContextFrom renders the deduplicated reference list for storage.
func encodeContextFrom(refs []string) (string, error) {
	if len(refs) == 0 {
		return "", nil
	}
	data, err := json.Marshal(refs)
	if err != nil {
		return "", fmt.Errorf("store: encode context_from: %w", err)
	}
	return string(data), nil
}

// decodeContextRunIDs parses the stored JSON object. Empty means nil;
// malformed JSON is an error (fail closed).
func decodeContextRunIDs(raw string) (map[string]int64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var ledger map[string]int64
	if err := json.Unmarshal([]byte(raw), &ledger); err != nil {
		return nil, fmt.Errorf("store: invalid context_run_ids JSON: %w", err)
	}
	return ledger, nil
}

// encodeContextRunIDs renders the dedupe ledger for storage.
func encodeContextRunIDs(ledger map[string]int64) (string, error) {
	if len(ledger) == 0 {
		return "", nil
	}
	data, err := json.Marshal(ledger)
	if err != nil {
		return "", fmt.Errorf("store: encode context_run_ids: %w", err)
	}
	return string(data), nil
}

func nullTimePtr(nt sql.NullTime) *time.Time {
	if !nt.Valid {
		return nil
	}
	t := nt.Time
	return &t
}

// nullBoolPtr converts a nullable 0/1 column into an optional bool: NULL means
// "not set" and is preserved as nil (distinct from an explicit false).
func nullBoolPtr(nb sql.NullBool) *bool {
	if !nb.Valid {
		return nil
	}
	v := nb.Bool
	return &v
}

// boolPtrArg renders an optional bool as NULL (not set) or 0/1.
func boolPtrArg(b *bool) any {
	if b == nil {
		return nil
	}
	return boolToInt(*b)
}

// CreateCronJob inserts job. A zero ID gets a UUID and a zero CreatedAt gets
// the current time. The Enabled field is stored as given: set it to true for
// a job the scheduler should pick up.
func (s *Store) CreateCronJob(ctx context.Context, job *CronJob) error {
	if job == nil {
		return errors.New("store: nil cron job")
	}
	if strings.TrimSpace(job.ID) == "" {
		job.ID = uuid.NewString()
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = nowUTC()
	}
	contextFrom, err := encodeContextFrom(job.ContextFrom)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO cron_jobs (
			id, name, schedule_type, schedule_expr, prompt, pre_check, script,
			delivery_platform, delivery_target, allow_dangerous, enabled,
			next_run_at, last_run_at, last_status, created_at,
			timezone, pre_check_trigger, no_agent, retry_count, last_error_notified,
			context_from, deliver_attachments, deliver_raw, timeout_seconds
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.ID, job.Name, job.ScheduleType, job.ScheduleExpr, job.Prompt,
		job.PreCheck, job.Script,
		job.DeliveryPlatform, job.DeliveryTarget,
		boolToInt(job.AllowDangerous), boolToInt(job.Enabled),
		formatDBTimePtr(job.NextRunAt), formatDBTimePtr(job.LastRunAt),
		job.LastStatus, formatDBTime(job.CreatedAt),
		job.Timezone, job.PreCheckTrigger, boolToInt(job.NoAgent),
		job.RetryCount, job.LastErrorNotified, contextFrom,
		boolToInt(job.DeliverAttachments), boolPtrArg(job.DeliverRaw), job.TimeoutSeconds)
	if err != nil {
		return fmt.Errorf("store: create cron job: %w", err)
	}
	return nil
}

// GetCronJob loads one cron job by ID.
func (s *Store) GetCronJob(ctx context.Context, id string) (*CronJob, error) {
	if strings.TrimSpace(id) == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+cronJobColumns+` FROM cron_jobs WHERE id = ?`, id)
	job, err := scanCronJob(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get cron job %s: %w", id, err)
	}
	return job, nil
}

// ListCronJobs returns cron jobs ordered by creation time. When enabledOnly
// is true, disabled jobs are omitted.
func (s *Store) ListCronJobs(ctx context.Context, enabledOnly bool) ([]*CronJob, error) {
	query := `SELECT ` + cronJobColumns + ` FROM cron_jobs`
	if enabledOnly {
		query += ` WHERE COALESCE(enabled, 1) = 1`
	}
	query += ` ORDER BY created_at ASC, name ASC, id ASC`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("store: list cron jobs: %w", err)
	}
	defer rows.Close()

	jobs := make([]*CronJob, 0, 8)
	for rows.Next() {
		job, err := scanCronJob(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan cron job: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list cron jobs: %w", err)
	}
	return jobs, nil
}

// SetCronJobEnabled enables or disables a job.
func (s *Store) SetCronJobEnabled(ctx context.Context, id string, enabled bool) error {
	if strings.TrimSpace(id) == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE cron_jobs SET enabled = ? WHERE id = ?`, boolToInt(enabled), id)
	if err != nil {
		return fmt.Errorf("store: set cron job enabled: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: set cron job enabled: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateCronJobRunState records the outcome of a run: the next scheduled time
// (nil for one-shot jobs that are finished), when the run happened, its status
// ("ok", "error", "skipped", "retrying", ...), the pending retry count and the
// dedupe marker for failure notifications.
func (s *Store) UpdateCronJobRunState(ctx context.Context, id string, nextRunAt *time.Time, lastRunAt time.Time, lastStatus string, retryCount int, lastErrorNotified string) error {
	if strings.TrimSpace(id) == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE cron_jobs
		 SET next_run_at = ?, last_run_at = ?, last_status = ?,
		     retry_count = ?, last_error_notified = ?
		 WHERE id = ?`,
		formatDBTimePtr(nextRunAt), formatDBTime(lastRunAt), lastStatus,
		retryCount, lastErrorNotified, id)
	if err != nil {
		return fmt.Errorf("store: update cron job run state: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update cron job run state: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteCronJob deletes a job and, via ON DELETE CASCADE, its run history.
func (s *Store) DeleteCronJob(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM cron_jobs WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete cron job %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete cron job %s: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClaimCronJobRun atomically claims a due job for one scheduler by moving
// next_run_at from its due value (anything <= dueBefore) to next; next is nil
// for a job that will not run again (a one-shot). Two schedulers sharing one
// state.db both list the same due job, but only the update that still sees the
// due value matches, so each occurrence runs exactly once across processes.
// A claim that loses skips the row; a process that crashes after claiming
// loses that one occurrence (at-most-once), never duplicates it.
func (s *Store) ClaimCronJobRun(ctx context.Context, id string, dueBefore time.Time, next *time.Time) (bool, error) {
	if strings.TrimSpace(id) == "" {
		return false, ErrNotFound
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE cron_jobs SET next_run_at = ?
		 WHERE id = ? AND COALESCE(enabled, 1) = 1
		   AND next_run_at IS NOT NULL AND next_run_at <= ?`,
		formatDBTimePtr(next), id, formatDBTime(dueBefore))
	if err != nil {
		return false, fmt.Errorf("store: claim cron job: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: claim cron job: %w", err)
	}
	return n == 1, nil
}

// ListDueCronJobs returns enabled jobs whose next_run_at is set and no later
// than now, soonest first.
func (s *Store) ListDueCronJobs(ctx context.Context, now time.Time) ([]*CronJob, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+cronJobColumns+`
		 FROM cron_jobs
		 WHERE COALESCE(enabled, 1) = 1
		   AND next_run_at IS NOT NULL
		   AND next_run_at <= ?
		 ORDER BY next_run_at ASC, id ASC`,
		formatDBTime(now))
	if err != nil {
		return nil, fmt.Errorf("store: list due cron jobs: %w", err)
	}
	defer rows.Close()

	jobs := make([]*CronJob, 0, 4)
	for rows.Next() {
		job, err := scanCronJob(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan cron job: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list due cron jobs: %w", err)
	}
	return jobs, nil
}

// RecordCronRun inserts a run record and fills run.ID (and run.StartedAt when
// zero).
func (s *Store) RecordCronRun(ctx context.Context, run *CronRun) error {
	if run == nil {
		return errors.New("store: nil cron run")
	}
	if strings.TrimSpace(run.JobID) == "" {
		return errors.New("store: cron run has no job_id")
	}
	if run.StartedAt.IsZero() {
		run.StartedAt = nowUTC()
	}
	contextRunIDs, err := encodeContextRunIDs(run.ContextRunIDs)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO cron_runs (
			job_id, started_at, finished_at, status, output_summary, error,
			context_run_ids
		) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		run.JobID, formatDBTime(run.StartedAt), formatDBTimePtr(run.FinishedAt),
		run.Status, run.OutputSummary, run.Error, contextRunIDs)
	if err != nil {
		return fmt.Errorf("store: record cron run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("store: record cron run: %w", err)
	}
	run.ID = id
	return nil
}

// ListCronRuns returns the most recent runs of a job, newest first. A
// non-positive limit means 50 and is capped at 500.
func (s *Store) ListCronRuns(ctx context.Context, jobID string, limit int) ([]*CronRun, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+cronRunColumns+`
		 FROM cron_runs
		 WHERE job_id = ?
		 ORDER BY started_at DESC, id DESC
		 LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list cron runs: %w", err)
	}
	defer rows.Close()

	runs := make([]*CronRun, 0, limit)
	for rows.Next() {
		run, err := scanCronRun(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan cron run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list cron runs: %w", err)
	}
	return runs, nil
}

// LatestSuccessfulCronRun returns the newest run of jobID whose status is
// "ok". It returns ErrNotFound when the job has never succeeded.
func (s *Store) LatestSuccessfulCronRun(ctx context.Context, jobID string) (*CronRun, error) {
	if strings.TrimSpace(jobID) == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+cronRunColumns+`
		 FROM cron_runs
		 WHERE job_id = ? AND status = 'ok'
		 ORDER BY id DESC
		 LIMIT 1`, jobID)
	run, err := scanCronRun(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: latest successful cron run: %w", err)
	}
	return run, nil
}
