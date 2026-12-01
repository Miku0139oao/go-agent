// Package cron implements go-agent's built-in scheduler for agent prompt jobs
// and the cronjob_manage tool the model uses to create and inspect them.
//
// The package deliberately depends only on internal/store. Running a job and
// delivering its result are injected as callbacks (JobExecutor, DeliveryFunc),
// which keeps it decoupled from the agent loop and the chat gateways.
package cron

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	cronlib "github.com/robfig/cron/v3"

	"go-agent/internal/store"
)

const (
	// ScheduleTypeCron marks a recurring job driven by a cron expression.
	ScheduleTypeCron = "cron"
	// ScheduleTypeOnce marks a one-shot job driven by a timestamp.
	ScheduleTypeOnce = "once"

	// DefaultPollInterval is how often the scheduler looks for due jobs.
	DefaultPollInterval = 15 * time.Second
	// DefaultMaxConcurrentJobs bounds how many jobs execute at the same time.
	DefaultMaxConcurrentJobs = 4
	// DefaultOutputSummaryLimit caps the output summary persisted per run.
	DefaultOutputSummaryLimit = 4000
)

// scheduleParser accepts classic 5-field cron specs (minute hour dom month dow)
// plus descriptors such as @hourly, @daily and @every 5m. It intentionally
// omits the seconds field.
var scheduleParser = cronlib.NewParser(
	cronlib.Minute | cronlib.Hour | cronlib.Dom | cronlib.Month | cronlib.Dow | cronlib.Descriptor,
)

// JobExecutor runs one cron job and returns a short summary of the output.
// A non-nil error means the job failed; the scheduler still records the run.
type JobExecutor func(ctx context.Context, job *store.CronJob) (outputSummary string, err error)

// DeliveryFunc sends a job's formatted result to a chat platform target.
type DeliveryFunc func(ctx context.Context, platform, target, message string) error

// normalizeScheduleType canonicalizes a schedule type. It is strict: the empty
// string is an error (callers that accept a default must apply it first).
func normalizeScheduleType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ScheduleTypeCron:
		return ScheduleTypeCron, nil
	case ScheduleTypeOnce:
		return ScheduleTypeOnce, nil
	case "":
		return "", errors.New("cron: schedule type is required")
	default:
		return "", fmt.Errorf("cron: unknown schedule type %q (want %q or %q)", raw, ScheduleTypeCron, ScheduleTypeOnce)
	}
}

// parseOnceTime parses a one-shot timestamp in RFC3339 or
// "2006-01-02 15:04:05" (interpreted in the local time zone).
func parseOnceTime(expr string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, expr); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", expr, time.Local); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cron: invalid once timestamp %q (want RFC3339 or \"2006-01-02 15:04:05\")", expr)
}

// ParseAndNextRun validates scheduleType/scheduleExpr and returns the first run
// strictly after from, in UTC.
//
//   - "cron" accepts standard 5-field expressions and @descriptors.
//   - "once" accepts an RFC3339 timestamp or "2006-01-02 15:04:05" local time
//     and must be strictly after from.
func ParseAndNextRun(scheduleType, scheduleExpr string, from time.Time) (time.Time, error) {
	st, err := normalizeScheduleType(scheduleType)
	if err != nil {
		return time.Time{}, err
	}
	expr := strings.TrimSpace(scheduleExpr)
	if expr == "" {
		return time.Time{}, errors.New("cron: schedule expression is required")
	}

	switch st {
	case ScheduleTypeCron:
		sched, err := scheduleParser.Parse(expr)
		if err != nil {
			return time.Time{}, fmt.Errorf("cron: invalid cron expression %q: %w", expr, err)
		}
		next := sched.Next(from.UTC())
		if next.IsZero() {
			return time.Time{}, fmt.Errorf("cron: expression %q has no next run time", expr)
		}
		return next.UTC(), nil

	case ScheduleTypeOnce:
		at, err := parseOnceTime(expr)
		if err != nil {
			return time.Time{}, err
		}
		if !at.After(from) {
			return time.Time{}, fmt.Errorf("cron: once schedule %q is not in the future (scheduled %s, now %s)",
				expr, at.UTC().Format(time.RFC3339), from.UTC().Format(time.RFC3339))
		}
		return at.UTC(), nil
	}

	return time.Time{}, fmt.Errorf("cron: unsupported schedule type %q", st)
}

// NextRunAfterFire computes the next run time after a job has just fired.
// One-shot jobs return nil: they are finished and must be disabled.
func NextRunAfterFire(scheduleType, scheduleExpr string, from time.Time) (*time.Time, error) {
	st, err := normalizeScheduleType(scheduleType)
	if err != nil {
		return nil, err
	}
	if st == ScheduleTypeOnce {
		return nil, nil
	}
	next, err := ParseAndNextRun(st, scheduleExpr, from)
	if err != nil {
		return nil, err
	}
	return &next, nil
}

// FormatDeliveryMessage renders the concise notification sent after a run.
func FormatDeliveryMessage(job *store.CronJob, run *store.CronRun) string {
	if job == nil || run == nil {
		return ""
	}
	name := strings.TrimSpace(job.Name)
	if name == "" {
		name = job.ID
	}
	status := strings.TrimSpace(run.Status)
	if status == "" {
		status = "unknown"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Scheduled job %q finished with status %s.", name, status)
	if run.FinishedAt != nil {
		fmt.Fprintf(&b, " Finished at %s.", run.FinishedAt.UTC().Format(time.RFC3339))
	}
	if run.Error != "" {
		b.WriteString("\n\nError: ")
		b.WriteString(run.Error)
	}
	if run.OutputSummary != "" {
		b.WriteString("\n\n")
		b.WriteString(run.OutputSummary)
	}
	return b.String()
}

func truncateSummary(s string, limit int) string {
	if limit <= 0 {
		limit = DefaultOutputSummaryLimit
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return string(runes[:limit-1]) + "…"
}

// Scheduler polls the store for due cron jobs and executes them with bounded
// concurrency. A job that is still running is never launched a second time,
// even if it outlives several poll intervals.
type Scheduler struct {
	// Store is the persistence layer holding jobs and run history.
	Store *store.Store
	// Exec runs a job. Required.
	Exec JobExecutor
	// Deliver sends results to chat platforms. Optional; delivery only
	// happens for jobs that set both DeliveryPlatform and DeliveryTarget.
	Deliver DeliveryFunc
	// PollInterval is how often due jobs are queried. Defaults to
	// DefaultPollInterval when <= 0.
	PollInterval time.Duration
	// MaxConcurrent bounds simultaneously executing jobs. Defaults to
	// DefaultMaxConcurrentJobs when <= 0.
	MaxConcurrent int
	// OutputSummaryLimit caps the stored summary length. Defaults to
	// DefaultOutputSummaryLimit when <= 0.
	OutputSummaryLimit int
	// NowFunc supplies the current time. Defaults to time.Now. Set it before
	// starting the scheduler to make run timing deterministic in tests.
	NowFunc func() time.Time
	// RunCommand executes a job's pre_check or script command and reports its
	// combined output and exit code. Optional; nil uses the platform shell with
	// CommandTimeout.
	RunCommand func(ctx context.Context, job *store.CronJob, command string) (output string, exitCode int, err error)
	// CommandTimeout bounds one pre_check or script command. Defaults to
	// DefaultCommandTimeout when <= 0.
	CommandTimeout time.Duration
	// Logger receives non-fatal errors. Defaults to the standard logger.
	Logger *log.Logger

	mu       sync.Mutex
	inFlight map[string]struct{}
	sem      chan struct{}
	wg       sync.WaitGroup
}

// NewScheduler creates a scheduler. A non-positive pollInterval selects
// DefaultPollInterval.
func NewScheduler(st *store.Store, exec JobExecutor, deliver DeliveryFunc, pollInterval time.Duration) *Scheduler {
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	return &Scheduler{
		Store:        st,
		Exec:         exec,
		Deliver:      deliver,
		PollInterval: pollInterval,
	}
}

func (s *Scheduler) now() time.Time {
	if s.NowFunc != nil {
		return s.NowFunc()
	}
	return time.Now()
}

func (s *Scheduler) outputLimit() int {
	if s.OutputSummaryLimit > 0 {
		return s.OutputSummaryLimit
	}
	return DefaultOutputSummaryLimit
}

func (s *Scheduler) logf(format string, args ...any) {
	logger := s.Logger
	if logger == nil {
		logger = log.Default()
	}
	logger.Printf(format, args...)
}

// initWorkers lazily prepares the in-flight set and concurrency semaphore.
func (s *Scheduler) initWorkers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight == nil {
		s.inFlight = make(map[string]struct{})
	}
	if s.sem == nil {
		n := s.MaxConcurrent
		if n <= 0 {
			n = DefaultMaxConcurrentJobs
		}
		s.sem = make(chan struct{}, n)
	}
}

// Start polls until ctx is canceled and then returns nil. Cancellation is also
// propagated to running jobs; call Wait afterwards to let them unwind.
func (s *Scheduler) Start(ctx context.Context) error {
	if s == nil || s.Store == nil {
		return errors.New("cron: scheduler has no store")
	}
	if s.Exec == nil {
		return errors.New("cron: scheduler has no executor")
	}
	s.initWorkers()

	interval := s.PollInterval
	if interval <= 0 {
		interval = DefaultPollInterval
	}

	s.pollDue(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.pollDue(ctx)
		}
	}
}

// pollDue lists due jobs and launches whichever are not already running.
func (s *Scheduler) pollDue(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	jobs, err := s.Store.ListDueCronJobs(ctx, s.now())
	if err != nil {
		if ctx.Err() == nil {
			s.logf("cron: list due jobs: %v", err)
		}
		return
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		s.launch(ctx, job)
	}
}

// launch marks job in flight and runs it under the concurrency limit.
func (s *Scheduler) launch(ctx context.Context, job *store.CronJob) {
	s.mu.Lock()
	if _, busy := s.inFlight[job.ID]; busy {
		s.mu.Unlock()
		return
	}
	s.inFlight[job.ID] = struct{}{}
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.inFlight, job.ID)
			s.mu.Unlock()
		}()

		select {
		case s.sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-s.sem }()
		if ctx.Err() != nil {
			return
		}

		run, err := s.RunJobNow(ctx, job.ID)
		if err != nil {
			s.logf("cron: run job %s: %v", job.ID, err)
			return
		}
		if run != nil && run.Status != "" && run.Status != "ok" {
			s.logf("cron: job %s finished with status %s: %s", job.ID, run.Status, run.Error)
		}
	}()
}

// Wait blocks until every launched job has finished. Call it after the context
// passed to Start has been canceled.
func (s *Scheduler) Wait() {
	s.wg.Wait()
}

// RunJobNow executes one job immediately, persists the CronRun together with
// the job's new run state, and (when configured) delivers a notification.
//
// The returned error covers only infrastructure failures (job lookup or
// persistence). An executor failure is not returned as an error: it is
// recorded on the run as status "error" with the message in CronRun.Error, so
// callers should inspect the run.
func (s *Scheduler) RunJobNow(ctx context.Context, jobID string) (*store.CronRun, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("cron: scheduler has no store")
	}
	if s.Exec == nil {
		return nil, errors.New("cron: scheduler has no executor")
	}
	job, err := s.Store.GetCronJob(ctx, jobID)
	if err != nil {
		return nil, err
	}

	startedAt := s.now()
	run := &store.CronRun{
		JobID:     job.ID,
		StartedAt: startedAt,
		Status:    "ok",
	}

	output, skipped, silent, execErr := s.executeJob(ctx, job)
	if summary := truncateSummary(output, s.outputLimit()); summary != "" {
		run.OutputSummary = summary
	}
	switch {
	case skipped:
		run.Status = "skipped"
		run.OutputSummary = "pre-check exited 0; the agent was not woken"
	case execErr != nil:
		run.Status = "error"
		run.Error = execErr.Error()
	}
	finishedAt := s.now()
	run.FinishedAt = &finishedAt

	// Advance the schedule. A stored schedule that no longer parses must not
	// crash the scheduler: record the failure and stop rescheduling the job.
	nextRunAt, scheduleErr := NextRunAfterFire(job.ScheduleType, job.ScheduleExpr, finishedAt)
	if scheduleErr != nil {
		run.Status = "error"
		if run.Error == "" {
			run.Error = scheduleErr.Error()
		} else {
			run.Error += "; " + scheduleErr.Error()
		}
		nextRunAt = nil
	}

	// Persist with a context that ignores cancellation: a job that already
	// finished must still record its outcome when the scheduler is shutting
	// down.
	persistCtx := context.WithoutCancel(ctx)
	if err := s.Store.RecordCronRun(persistCtx, run); err != nil {
		return run, err
	}
	if err := s.Store.UpdateCronJobRunState(persistCtx, job.ID, nextRunAt, startedAt, run.Status); err != nil {
		return run, err
	}
	if nextRunAt == nil {
		// One-shot jobs (and jobs whose schedule broke) never run again.
		if err := s.Store.SetCronJobEnabled(persistCtx, job.ID, false); err != nil {
			return run, err
		}
	}

	if !skipped && !silent && s.Deliver != nil &&
		strings.TrimSpace(job.DeliveryPlatform) != "" &&
		strings.TrimSpace(job.DeliveryTarget) != "" {
		message := FormatDeliveryMessage(job, run)
		if derr := s.Deliver(ctx, job.DeliveryPlatform, job.DeliveryTarget, message); derr != nil {
			// Delivery problems are reported but never fail the run.
			s.logf("cron: deliver job %s to %s/%s: %v", job.ID, job.DeliveryPlatform, job.DeliveryTarget, derr)
		}
	}

	return run, nil
}

// executeJob applies a job's zero-LLM gates. Script jobs run directly; jobs
// with a pre_check command wake the agent only when that command exits
// non-zero. silent reports that delivery should be suppressed ([SILENT] or an
// empty script result); skipped reports that the pre-check decided there is
// nothing to do.
func (s *Scheduler) executeJob(ctx context.Context, job *store.CronJob) (output string, skipped, silent bool, err error) {
	if command := strings.TrimSpace(job.Script); command != "" {
		out, code, runErr := s.runCommand(ctx, job, command)
		if runErr != nil {
			return out, false, false, fmt.Errorf("script: %w", runErr)
		}
		if code != 0 {
			return out, false, false, fmt.Errorf("script exited with code %d", code)
		}
		if strings.TrimSpace(out) == "" || IsSilentResponse(out) {
			return out, false, true, nil
		}
		return out, false, false, nil
	}

	if command := strings.TrimSpace(job.PreCheck); command != "" {
		out, code, runErr := s.runCommand(ctx, job, command)
		if runErr != nil {
			return out, false, false, fmt.Errorf("pre_check: %w", runErr)
		}
		if code == 0 {
			s.logf("cron: job %s pre_check exited 0; skipping agent run", job.ID)
			return out, true, false, nil
		}
		s.logf("cron: job %s pre_check exited %d; waking agent", job.ID, code)
	}

	out, execErr := s.Exec(ctx, job)
	if execErr == nil && IsSilentResponse(out) {
		return out, false, true, nil
	}
	return out, false, false, execErr
}

func (s *Scheduler) runCommand(ctx context.Context, job *store.CronJob, command string) (string, int, error) {
	if s.RunCommand != nil {
		return s.RunCommand(ctx, job, command)
	}
	return runShellCommand(ctx, command, s.CommandTimeout)
}
