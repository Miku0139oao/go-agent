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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	cronlib "github.com/robfig/cron/v3"

	"github.com/Miku0139oao/go-agent/internal/store"
)

const (
	// ScheduleTypeCron marks a recurring job driven by a cron expression.
	ScheduleTypeCron = "cron"
	// ScheduleTypeOnce marks a one-shot job driven by a timestamp.
	ScheduleTypeOnce = "once"

	// PreCheckOnZero wakes the agent when the pre-check exits 0 (default).
	PreCheckOnZero = "on_zero"
	// PreCheckOnNonzero wakes the agent when the pre-check exits non-zero.
	PreCheckOnNonzero = "on_nonzero"

	// DefaultPollInterval is how often the scheduler looks for due jobs.
	DefaultPollInterval = 15 * time.Second
	// DefaultMaxConcurrentJobs bounds how many jobs execute at the same time.
	DefaultMaxConcurrentJobs = 4
	// DefaultOutputSummaryLimit caps the output summary persisted per run.
	DefaultOutputSummaryLimit = 4000
	// DefaultRawOutputLimit caps the stored and delivered output of a raw-mode
	// run. Raw delivery exists to relay a job's output verbatim, so the
	// wrapped-mode 4000-rune summary would routinely cut notifications; the
	// larger bound still keeps a runaway job's output from filling the chat
	// and the database.
	DefaultRawOutputLimit = 20000
)

// RetryBackoffs are the waits before each retry of a transiently failing job
// (network unreachable, 429, ...), in order: 1m, 5m, 15m for three attempts.
var RetryBackoffs = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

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

// DeliverFilesFunc sends a job's attachment files after its text delivery
// succeeded. The files go out bare: the text was already delivered as its own
// message, so carrying it as a caption would show the same text twice in the
// chat. Files were already validated against the job's runtime workspace.
type DeliverFilesFunc func(ctx context.Context, platform, target string, files []string) error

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

// NormalizePreCheckTrigger canonicalizes a pre-check trigger. The empty string
// selects the default, "on_zero": an exit code of 0 wakes the agent.
func NormalizePreCheckTrigger(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", PreCheckOnZero:
		return PreCheckOnZero, nil
	case PreCheckOnNonzero:
		return PreCheckOnNonzero, nil
	default:
		return "", fmt.Errorf("cron: unknown pre-check trigger %q (want %q or %q)", raw, PreCheckOnZero, PreCheckOnNonzero)
	}
}

// LocationForTimezone resolves an IANA time zone name (e.g. "Asia/Taipei").
// The empty string means UTC, so schedules stay deterministic across machines
// unless a job opts into a zone.
func LocationForTimezone(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("cron: invalid timezone %q: %w", name, err)
	}
	return loc, nil
}

// parseOnceTime parses a one-shot timestamp in RFC3339 or
// "2006-01-02 15:04:05" (interpreted in loc, nil = local time).
func parseOnceTime(expr string, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.Local
	}
	if t, err := time.Parse(time.RFC3339Nano, expr); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", expr, loc); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cron: invalid once timestamp %q (want RFC3339 or \"2006-01-02 15:04:05\")", expr)
}

// ParseAndNextRun keeps the original contract: cron schedules are evaluated in
// UTC and a zone-less one-shot timestamp is interpreted in local time.
func ParseAndNextRun(scheduleType, scheduleExpr string, from time.Time) (time.Time, error) {
	st, err := normalizeScheduleType(scheduleType)
	if err != nil {
		return time.Time{}, err
	}
	loc := time.UTC
	if st == ScheduleTypeOnce {
		loc = time.Local
	}
	return ParseAndNextRunIn(scheduleType, scheduleExpr, from, loc)
}

// ParseAndNextRunIn validates scheduleType/scheduleExpr and returns the first
// run strictly after from, in UTC.
//
//   - "cron" accepts standard 5-field expressions and @descriptors, evaluated
//     in loc (nil or UTC evaluates in UTC).
//   - "once" accepts an RFC3339 timestamp or "2006-01-02 15:04:05" (in loc)
//     and must be strictly after from.
func ParseAndNextRunIn(scheduleType, scheduleExpr string, from time.Time, loc *time.Location) (time.Time, error) {
	st, err := normalizeScheduleType(scheduleType)
	if err != nil {
		return time.Time{}, err
	}
	if loc == nil {
		loc = time.UTC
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
		next := sched.Next(from.In(loc))
		if next.IsZero() {
			return time.Time{}, fmt.Errorf("cron: expression %q has no next run time", expr)
		}
		return next.UTC(), nil

	case ScheduleTypeOnce:
		at, err := parseOnceTime(expr, loc)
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

// NextRunAfterFire is NextRunAfterFireIn with UTC schedules.
func NextRunAfterFire(scheduleType, scheduleExpr string, from time.Time) (*time.Time, error) {
	return NextRunAfterFireIn(scheduleType, scheduleExpr, "", from)
}

// NextRunAfterFireIn computes the next run time after a job has just fired,
// evaluating the schedule in the job's IANA timezone (empty = UTC). One-shot
// jobs return nil: they are finished and must be disabled.
func NextRunAfterFireIn(scheduleType, scheduleExpr, timezone string, from time.Time) (*time.Time, error) {
	st, err := normalizeScheduleType(scheduleType)
	if err != nil {
		return nil, err
	}
	if st == ScheduleTypeOnce {
		return nil, nil
	}
	loc, err := LocationForTimezone(timezone)
	if err != nil {
		return nil, err
	}
	next, err := ParseAndNextRunIn(st, scheduleExpr, from, loc)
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

// FormatRawDeliveryMessage renders a raw-mode delivery. A successful run is
// delivered exactly as produced (trimmed), with no wrapper, status line or
// timestamp. A failed run is still delivered, prefixed with an explicit
// failure notice so it cannot be mistaken for a normal result. An empty
// message means there is nothing to send.
func FormatRawDeliveryMessage(job *store.CronJob, run *store.CronRun) string {
	if job == nil || run == nil {
		return ""
	}
	output := strings.TrimSpace(run.OutputSummary)
	if strings.EqualFold(strings.TrimSpace(run.Status), "error") {
		name := strings.TrimSpace(job.Name)
		if name == "" {
			name = job.ID
		}
		var b strings.Builder
		fmt.Fprintf(&b, "⚠️ 工作失敗：%s", name)
		if errText := strings.TrimSpace(run.Error); errText != "" {
			b.WriteString("\n")
			b.WriteString(errText)
		}
		if output != "" {
			b.WriteString("\n\n")
			b.WriteString(output)
		}
		return b.String()
	}
	return output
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
	// DeliverFiles sends a job's MEDIA: attachments after its text delivery
	// succeeded. Optional; nil means attachments are skipped (and logged) even
	// for jobs that opted in with DeliverAttachments.
	DeliverFiles DeliverFilesFunc
	// ResolveMediaPath validates one MEDIA: path against the job's runtime
	// workspace and returns its resolved absolute path (or an error explaining
	// why the file must not be sent). The runtime injects the same loader
	// interactive send_media uses, rooted at the workspace cron sessions run
	// in. Nil means attachments are validated with the tools package's
	// workspace containment alone.
	ResolveMediaPath func(ctx context.Context, job *store.CronJob, path string) (string, error)
	// OnFailure, when set, runs after a terminal failed run (status "error")
	// has been persisted. The scheduler calls it synchronously, so it must
	// return promptly; lifecycle hook timeouts apply.
	OnFailure func(ctx context.Context, job *store.CronJob, run *store.CronRun)
	// PollInterval is how often due jobs are queried. Defaults to
	// DefaultPollInterval when <= 0.
	PollInterval time.Duration
	// MaxConcurrent bounds simultaneously executing jobs. Defaults to
	// DefaultMaxConcurrentJobs when <= 0.
	MaxConcurrent int
	// OutputSummaryLimit caps the stored summary length. Defaults to
	// DefaultOutputSummaryLimit when <= 0. Raw-mode runs use RawOutputLimit
	// instead.
	OutputSummaryLimit int
	// DefaultDeliverRaw selects raw delivery for jobs that leave their own
	// deliver_raw unset (config: cron.deliver_raw). False keeps the wrapped
	// "Scheduled job ... finished" notification.
	DefaultDeliverRaw bool
	// RawOutputLimit caps the stored summary (and therefore the delivered
	// text) of a raw-mode run, in runes. Defaults to DefaultRawOutputLimit
	// when <= 0.
	RawOutputLimit int
	// NowFunc supplies the current time. Defaults to time.Now. Set it before
	// starting the scheduler to make run timing deterministic in tests.
	NowFunc func() time.Time
	// RunCommand executes a job's pre_check or script command and reports its
	// combined output and exit code. Optional; nil uses the platform shell with
	// PreCheckTimeout (pre_check) or CommandTimeout (script/no_agent).
	RunCommand func(ctx context.Context, job *store.CronJob, command string) (output string, exitCode int, err error)
	// CheckCommand, when set, vets every shell command the zero-LLM gates
	// would run (no_agent/script bodies and pre_checks) before execution and
	// returns an error to refuse it. The runtime wires it to the same
	// dangerous-command policy interactive tool calls use, so a job created
	// by the model can never schedule shell it could not run directly.
	CheckCommand func(ctx context.Context, job *store.CronJob, command string) error
	// CommandTimeout bounds one script or no_agent command. Defaults to
	// DefaultCommandTimeout when <= 0.
	CommandTimeout time.Duration
	// PreCheckTimeout bounds one pre_check command. Defaults to
	// DefaultPreCheckTimeout when <= 0.
	PreCheckTimeout time.Duration
	// Env supplies the runtime environment for spawned script and pre_check
	// commands (the process environment plus the home's .env). Nil means the
	// bare process environment.
	Env EnvResolver
	// Logger receives non-fatal errors. Defaults to the standard logger.
	Logger *log.Logger

	mu       sync.Mutex
	inFlight map[string]struct{}
	sem      chan struct{}
	wg       sync.WaitGroup
	// stopping is set when Start's context is canceled: a run canceled in
	// that window is a shutdown casualty, not a job failure, and must not be
	// reported as one.
	stopping atomic.Bool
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

// rawDelivery reports whether a job's results are delivered verbatim. An
// explicit per-job setting wins over the scheduler default (cron.deliver_raw).
func (s *Scheduler) rawDelivery(job *store.CronJob) bool {
	if job != nil && job.DeliverRaw != nil {
		return *job.DeliverRaw
	}
	return s.DefaultDeliverRaw
}

func (s *Scheduler) rawOutputLimit() int {
	if s.RawOutputLimit > 0 {
		return s.RawOutputLimit
	}
	return DefaultRawOutputLimit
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
	s.stopping.Store(false)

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
			s.stopping.Store(true)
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
		// Claim this occurrence in state.db before running it: another
		// scheduler process sharing the database lists the same due job, and
		// the atomic claim is what keeps each occurrence to a single run.
		if !s.claimDueRun(ctx, job) {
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

// claimDueRun reserves the job's current occurrence in state.db so other
// schedulers sharing the database skip it. The claimed next run is the next
// scheduled occurrence; RunJobNow rewrites it (or a retry time) when the run
// finishes. A schedule that no longer parses still claims without a next run:
// RunJobNow records the error and disables the job once.
func (s *Scheduler) claimDueRun(ctx context.Context, job *store.CronJob) bool {
	next, err := NextRunAfterFireIn(job.ScheduleType, job.ScheduleExpr, job.Timezone, s.now())
	if err != nil {
		next = nil
	}
	ok, err := s.Store.ClaimCronJobRun(ctx, job.ID, s.now(), next)
	if err != nil {
		// Fail closed: without the claim another process may be about to run
		// the same occurrence, and a duplicate run is worse than a skipped
		// poll (the next poll retries).
		s.logf("cron: claim job %s: %v", job.ID, err)
		return false
	}
	return ok
}

// Wait blocks until every launched job has finished. Call it after the context
// passed to Start has been canceled.
func (s *Scheduler) Wait() {
	s.wg.Wait()
}

// RunJobNow executes one job immediately, persists the CronRun together with
// the job's new run state, and (when configured) delivers a notification.
//
// A transient failure (network unreachable, 429, timeout, ...) is retried on
// the RetryBackoffs schedule (1m, 5m, 15m; at most three times) before it is
// reported: a retrying run gets status "retrying" and records no delivery, and
// notifications for consecutive identical terminal errors are deduped.
//
// The returned error covers only infrastructure failures (job lookup or
// persistence). An executor failure is not returned as an error: it is
// recorded on the run as status "error" (or "retrying") with the message in
// CronRun.Error, so callers should inspect the run.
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

	output, skipped, silent, contextRuns, execErr := s.executeJob(ctx, job)
	if len(contextRuns) > 0 {
		// The cumulative dedupe ledger is persisted with this run. Failed and
		// retrying attempts record none, so a retry re-injects its context.
		run.ContextRunIDs = contextRuns
	}
	// MEDIA: directives are parsed from the raw agent output, before
	// truncation (a directive must not be cut away, and directive lines must
	// not consume the summary budget). Only agent jobs that explicitly opted
	// in are scanned; script/no_agent stdout is never interpreted.
	var mediaFiles []string
	if job.DeliverAttachments && !job.NoAgent && strings.TrimSpace(job.Script) == "" && execErr == nil && !skipped {
		mediaFiles, output = ExtractMediaDirectives(output)
	}
	// Raw delivery relays the output verbatim, so it gets the larger raw cap;
	// wrapped delivery keeps the historical summarization limit.
	raw := s.rawDelivery(job)
	limit := s.outputLimit()
	if raw {
		limit = s.rawOutputLimit()
	}
	if summary := truncateSummary(output, limit); summary != "" {
		run.OutputSummary = summary
	}
	switch {
	case skipped:
		run.Status = "skipped"
		if strings.TrimSpace(run.OutputSummary) == "" {
			run.OutputSummary = "pre-check did not wake the agent"
		}
	case execErr != nil && s.stopping.Load() && isContextCanceled(execErr):
		// Shutting down canceled this run mid-flight. Recording it as a
		// failure (and delivering a raw failure notice) would turn every
		// service restart into a false alarm, so mark it interrupted and
		// deliver nothing.
		run.Status = "interrupted"
		run.Error = "interrupted by shutdown"
		execErr = nil
	case execErr != nil:
		run.Status = "error"
		run.Error = execErr.Error()
	}
	finishedAt := s.now()
	run.FinishedAt = &finishedAt

	// Advance the schedule, or schedule a backoff retry for a transient
	// failure. A stored schedule that no longer parses must not crash the
	// scheduler: record the failure and stop rescheduling the job.
	var nextRunAt *time.Time
	retryCount := 0
	if execErr != nil && isRetryableError(execErr) && job.RetryCount < len(RetryBackoffs) {
		delay := RetryBackoffs[job.RetryCount]
		retryCount = job.RetryCount + 1
		next := finishedAt.Add(delay)
		nextRunAt = &next
		run.Status = "retrying"
		run.Error = fmt.Sprintf("%s (retry %d/%d in %s)", execErr.Error(), retryCount, len(RetryBackoffs), delay)
		s.logf("cron: job %s failed transiently, retry %d/%d in %s: %v",
			job.ID, retryCount, len(RetryBackoffs), delay, execErr)
	} else {
		nextRunAt, err = NextRunAfterFireIn(job.ScheduleType, job.ScheduleExpr, job.Timezone, finishedAt)
		if err != nil {
			run.Status = "error"
			if run.Error == "" {
				run.Error = err.Error()
			} else {
				run.Error += "; " + err.Error()
			}
			nextRunAt = nil
		}
	}
	// A run cut short by a shutdown must not also lose its occurrence: the
	// normal schedule would push it to the next slot and the work would simply
	// never happen. Re-run it as soon as the service is back, without treating
	// the interruption as a failure.
	if run.Status == "interrupted" {
		retryAt := finishedAt
		nextRunAt = &retryAt
	}

	// Dedupe notifications for consecutive identical terminal errors. A
	// retrying run keeps the previous marker: it is not a terminal outcome.
	//
	// The marker is only advanced once the notice actually reached the user
	// (see the delivery block below). Advancing it here would let a failure whose
	// delivery never happened — no target, no Deliver, a network error — silence
	// every later occurrence of the same error, which is how a job can fail for a
	// day without a single notification.
	lastErrorNotified := job.LastErrorNotified
	suppressDelivery := run.Status == "error" && lastErrorNotified != "" && run.Error == lastErrorNotified
	switch run.Status {
	case "ok", "skipped", "canceled", "interrupted":
		lastErrorNotified = ""
	}
	// A terminal failure must never disappear silently: however the delivery
	// gate below resolves, say why nothing is going out. Without this a job can
	// fail every occurrence for a day and leave no trace outside cron_runs.
	if run.Status == "error" && suppressDelivery {
		s.logf("cron: job %s failed again with the same error; notification suppressed (already reported once): %s",
			job.ID, run.Error)
	}

	// Persist with a context that ignores cancellation: a job that already
	// finished must still record its outcome when the scheduler is shutting
	// down.
	persistCtx := context.WithoutCancel(ctx)
	if err := s.Store.RecordCronRun(persistCtx, run); err != nil {
		return run, err
	}
	if err := s.Store.UpdateCronJobRunState(persistCtx, job.ID, nextRunAt, startedAt, run.Status, retryCount, lastErrorNotified); err != nil {
		return run, err
	}
	if nextRunAt == nil {
		// One-shot jobs (and jobs whose schedule broke) never run again.
		if err := s.Store.SetCronJobEnabled(persistCtx, job.ID, false); err != nil {
			return run, err
		}
	}

	if s.OnFailure != nil && run.Status == "error" {
		// Failure notification must also fire while the scheduler shuts down.
		s.OnFailure(context.WithoutCancel(ctx), job, run)
	}

	failureDelivered := false
	if !skipped && !silent && run.Status != "retrying" && run.Status != "canceled" && run.Status != "interrupted" && !suppressDelivery && s.Deliver != nil &&
		strings.TrimSpace(job.DeliveryPlatform) != "" &&
		strings.TrimSpace(job.DeliveryTarget) != "" {
		message := FormatDeliveryMessage(job, run)
		if raw {
			message = FormatRawDeliveryMessage(job, run)
		}
		if strings.TrimSpace(message) == "" {
			// Raw delivery adds no wrapper, so a successful run whose text is
			// empty after MEDIA: lines were stripped has nothing to say. Its
			// attachments still go out, bare.
			if len(mediaFiles) > 0 {
				s.deliverJobFiles(ctx, job, mediaFiles)
			}
			failureDelivered = run.Status == "error"
		} else if derr := s.Deliver(ctx, job.DeliveryPlatform, job.DeliveryTarget, message); derr != nil {
			// Delivery problems are reported but never fail the run.
			s.logf("cron: deliver job %s to %s/%s: %v", job.ID, job.DeliveryPlatform, job.DeliveryTarget, derr)
		} else {
			failureDelivered = run.Status == "error"
			if len(mediaFiles) > 0 {
				s.deliverJobFiles(ctx, job, mediaFiles)
			}
		}
	} else if run.Status == "error" && !suppressDelivery {
		// Explain the remaining ways a failure notification can be dropped, so
		// "the job kept failing and nothing arrived" is a one-line diagnosis.
		switch {
		case s.Deliver == nil:
			s.logf("cron: job %s failed but no delivery function is configured", job.ID)
		case strings.TrimSpace(job.DeliveryPlatform) == "" || strings.TrimSpace(job.DeliveryTarget) == "":
			s.logf("cron: job %s failed but has no delivery target; the failure is visible only in cron_runs", job.ID)
		}
	}

	// Advance the dedupe marker only for a failure the user actually saw.
	// Everything else keeps the previous marker, so the next identical failure
	// tries to notify again instead of being silenced by a delivery that never
	// happened.
	if run.Status == "error" && failureDelivered && lastErrorNotified != run.Error {
		lastErrorNotified = run.Error
		if err := s.Store.UpdateCronJobRunState(persistCtx, job.ID, nextRunAt, startedAt, run.Status, retryCount, lastErrorNotified); err != nil {
			s.logf("cron: record failure-notification state for job %s: %v", job.ID, err)
		}
	}

	return run, nil
}

// deliverJobFiles sends one job's validated MEDIA: attachments. Every
// failure is logged and skipped; attachments never fail (or retry) the run.
func (s *Scheduler) deliverJobFiles(ctx context.Context, job *store.CronJob, files []string) {
	if len(files) == 0 {
		return
	}
	if s.DeliverFiles == nil {
		s.logf("cron: job %s declared %d attachment(s) but no file deliverer is configured; attachments skipped",
			job.ID, len(files))
		return
	}
	valid := make([]string, 0, len(files))
	for _, path := range files {
		resolved, err := s.resolveMediaPath(ctx, job, path)
		if err != nil {
			s.logf("cron: job %s: attachment %s skipped: %v", job.ID, path, err)
			continue
		}
		valid = append(valid, resolved)
	}
	if len(valid) == 0 {
		return
	}
	// Attachments follow the text delivery; a failed text delivery (still
	// retrying through the outbox) must not be followed by orphan files.
	deliverCtx := context.WithoutCancel(ctx)
	if err := s.DeliverFiles(deliverCtx, job.DeliveryPlatform, job.DeliveryTarget, valid); err != nil {
		s.logf("cron: deliver attachments for job %s to %s/%s: %v", job.ID, job.DeliveryPlatform, job.DeliveryTarget, err)
	}
}

// resolveMediaPath validates one declared file. The injected resolver runs
// the gateway's full outbound-media policy; without one, plain workspace
// containment applies and nothing else.
func (s *Scheduler) resolveMediaPath(ctx context.Context, job *store.CronJob, path string) (string, error) {
	if s.ResolveMediaPath != nil {
		return s.ResolveMediaPath(ctx, job, path)
	}
	if filepath.IsAbs(path) {
		if _, err := os.Stat(path); err != nil {
			return "", err
		}
		return path, nil
	}
	return "", fmt.Errorf("%s is not an absolute path", path)
}

// isRetryableError reports whether err looks like a transient network or
// rate-limit failure worth retrying on the backoff schedule.
func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	for _, pattern := range retryableErrorPatterns {
		if strings.Contains(low, pattern) {
			return true
		}
	}
	return false
}

// isContextCanceled reports whether err is a context-cancellation failure,
// either wrapped (errors.Is) or flattened into the message by a runner.
func isContextCanceled(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "context canceled")
}

// retryableErrorPatterns are lowercase substrings that mark a failure as
// transient. Bare "unavailable" is deliberately absent so permanent
// configuration errors are not retried.
var retryableErrorPatterns = []string{
	"connection refused",
	"connection reset",
	"connection closed",
	"broken pipe",
	"no such host",
	"network is unreachable",
	"i/o timeout",
	"deadline exceeded",
	"timed out",
	"timeout",
	"temporary failure",
	"temporarily unavailable",
	"rate limit",
	"too many requests",
	"error 429",
	"status 429",
	"http 429",
	"error 502",
	"error 503",
	"error 504",
	"status 502",
	"status 503",
	"status 504",
	"unexpected eof",
	": eof",
}

// executeJob applies a job's zero-LLM gates. no_agent and script jobs run a
// command directly; agent jobs with a pre_check run it first and wake the
// model only when the job's trigger matches the exit code, injecting the
// command's stdout into the prompt. silent reports that delivery should be
// suppressed ([SILENT] or an empty script result); skipped reports that the
// pre-check decided there is nothing to do.
//
// Agent jobs also inject the summaries of other jobs named in ContextFrom.
// contextRuns is the cumulative dedupe ledger to persist with the run: carried
// forward for sources that remain referenced, extended only with the runs
// injected now. Skipped runs carry the previous ledger forward (so a skip does
// not defeat dedupe); failed runs record none, so a retry re-injects. Script
// and no_agent jobs cannot have ContextFrom and record none.
func (s *Scheduler) executeJob(ctx context.Context, job *store.CronJob) (output string, skipped, silent bool, contextRuns map[string]int64, err error) {
	if job.NoAgent || strings.TrimSpace(job.Script) != "" {
		command := strings.TrimSpace(job.Script)
		if command == "" {
			command = strings.TrimSpace(job.Prompt)
		}
		if command == "" {
			return "", false, false, nil, errors.New("no_agent job has no command")
		}
		if err := s.checkCommand(ctx, job, command); err != nil {
			return "", false, false, nil, fmt.Errorf("script refused: %w", err)
		}
		out, code, runErr := s.runCommand(ctx, job, command, s.jobCommandTimeout(job))
		if runErr != nil {
			return out, false, false, nil, fmt.Errorf("script: %w", runErr)
		}
		if code != 0 {
			return out, false, false, nil, fmt.Errorf("script exited with code %d", code)
		}
		if strings.TrimSpace(out) == "" || IsSilentResponse(out) {
			return out, false, true, nil, nil
		}
		return out, false, false, nil, nil
	}

	prevIDs, err := s.previousContextLedger(ctx, job.ID)
	if err != nil {
		return "", false, false, nil, err
	}
	sources, carried, err := s.resolveContextSources(ctx, job, prevIDs)
	if err != nil {
		return "", false, false, nil, err
	}

	wokenJob := job
	preCheckStdout := ""
	if command := strings.TrimSpace(job.PreCheck); command != "" {
		if err := s.checkCommand(ctx, job, command); err != nil {
			return "", false, false, nil, fmt.Errorf("pre_check refused: %w", err)
		}
		out, code, runErr := s.runCommand(ctx, job, command, s.preCheckTimeout())
		if runErr != nil {
			return out, false, false, nil, fmt.Errorf("pre_check: %w", runErr)
		}
		trigger, terr := NormalizePreCheckTrigger(job.PreCheckTrigger)
		if terr != nil {
			return out, false, false, nil, fmt.Errorf("pre_check: %w", terr)
		}
		wake := code == 0
		if trigger == PreCheckOnNonzero {
			wake = code != 0
		}
		if !wake {
			s.logf("cron: job %s pre_check exit %d did not match trigger %s; skipping agent run",
				job.ID, code, trigger)
			summary := fmt.Sprintf("pre-check exit %d did not wake the agent (trigger: %s)", code, trigger)
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				summary += "\n\n" + trimmed
			}
			// Persist the carried ledger so the next waking run still dedupes.
			return summary, true, false, carried, nil
		}
		s.logf("cron: job %s pre_check exit %d matched trigger %s; waking agent", job.ID, code, trigger)
		preCheckStdout = strings.TrimSpace(out)
	}

	block, injected, err := s.buildContextBlock(ctx, job.ID, sources, prevIDs)
	if err != nil {
		return "", false, false, nil, err
	}
	nextLedger := mergeContextLedgers(carried, injected)

	parts := []string{strings.TrimSpace(job.Prompt)}
	if job.DeliverAttachments && strings.TrimSpace(job.DeliveryPlatform) != "" {
		parts = append(parts, "To attach files to the delivered result, print one line per file: MEDIA:<absolute path>")
	}
	if block != "" {
		parts = append(parts, block)
	}
	if preCheckStdout != "" {
		parts = append(parts, "[pre-check output]\n"+preCheckStdout)
	}
	if len(parts) > 1 {
		clone := *job
		clone.Prompt = strings.Join(parts, "\n\n")
		wokenJob = &clone
	}

	out, execErr := s.Exec(ctx, wokenJob)
	if execErr != nil {
		return out, false, false, nil, execErr
	}
	if IsSilentResponse(out) {
		return out, false, true, nextLedger, nil
	}
	return out, false, false, nextLedger, nil
}

// scriptTimeout bounds script/no_agent commands.
func (s *Scheduler) scriptTimeout() time.Duration {
	if s.CommandTimeout > 0 {
		return s.CommandTimeout
	}
	return DefaultCommandTimeout
}

// jobCommandTimeout resolves the command bound for one job: a per-job
// timeout_seconds wins, otherwise the scheduler-wide default. A long job (a
// PDF download, a mailbox sweep) that keeps hitting the default times out on
// every occurrence, so it has to be able to ask for more.
func (s *Scheduler) jobCommandTimeout(job *store.CronJob) time.Duration {
	if job != nil && job.TimeoutSeconds > 0 {
		return time.Duration(job.TimeoutSeconds) * time.Second
	}
	return s.scriptTimeout()
}

// preCheckTimeout bounds pre-check commands.
func (s *Scheduler) preCheckTimeout() time.Duration {
	if s.PreCheckTimeout > 0 {
		return s.PreCheckTimeout
	}
	return DefaultPreCheckTimeout
}

func (s *Scheduler) runCommand(ctx context.Context, job *store.CronJob, command string, timeout time.Duration) (string, int, error) {
	if s.RunCommand != nil {
		return s.RunCommand(ctx, job, command)
	}
	var childEnv []string
	if s.Env != nil {
		childEnv = s.Env.ChildEnv(os.Environ())
	}
	return runShellCommandEnv(ctx, command, timeout, childEnv)
}

// checkCommand applies the configured command gate; nil means no vetting.
func (s *Scheduler) checkCommand(ctx context.Context, job *store.CronJob, command string) error {
	if s.CheckCommand == nil {
		return nil
	}
	return s.CheckCommand(ctx, job, command)
}
