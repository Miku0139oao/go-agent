package cron

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// testClock is a manually advanced clock so polling and scheduling are
// deterministic.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(t time.Time) *testClock {
	return &testClock{now: t}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func quietLogger() *log.Logger { return log.New(io.Discard, "", 0) }

// waitFor polls cond every millisecond until it holds or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// startScheduler runs s.Start in the background and guarantees shutdown before
// the test returns (including when an assertion fails), so no goroutine keeps
// using a store that a cleanup is about to close. The returned stop function is
// idempotent.
func startScheduler(t *testing.T, s *Scheduler) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Start returned %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("Start did not return after cancel")
			}
			s.Wait()
		})
	}
	t.Cleanup(stop)
	return stop
}

// ---------------------------------------------------------------------------
// ParseAndNextRun
// ---------------------------------------------------------------------------

func TestParseAndNextRunCron(t *testing.T) {
	from := time.Date(2026, 1, 2, 8, 30, 0, 0, time.UTC) // Friday
	cases := []struct {
		expr string
		want time.Time
	}{
		{"0 9 * * *", time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)},
		{"*/15 * * * *", time.Date(2026, 1, 2, 8, 45, 0, 0, time.UTC)},
		{"0 0 1 2 *", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)},
		{"@hourly", time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)},
		{"@daily", time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)},
		{"@every 5m", time.Date(2026, 1, 2, 8, 35, 0, 0, time.UTC)},
		{"@every 1h30m", time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		got, err := ParseAndNextRun(ScheduleTypeCron, tc.expr, from)
		if err != nil {
			t.Fatalf("%q: unexpected error: %v", tc.expr, err)
		}
		if !got.Equal(tc.want) {
			t.Errorf("%q: got %s, want %s", tc.expr, got.UTC(), tc.want)
		}
		if got.Location() != time.UTC {
			t.Errorf("%q: next run must be UTC, got %s", tc.expr, got.Location())
		}
	}

	// The next run is strictly after from, never equal to it.
	got, err := ParseAndNextRun(ScheduleTypeCron, "@hourly", time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("@hourly at boundary: %v", err)
	}
	if want := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("@hourly at boundary: got %s, want %s", got, want)
	}

	// A non-UTC input is normalized.
	fromNY := time.Date(2026, 1, 2, 3, 30, 0, 0, time.FixedZone("EST", -5*3600)) // 08:30 UTC
	got, err = ParseAndNextRun(ScheduleTypeCron, "0 9 * * *", fromNY)
	if err != nil {
		t.Fatalf("non-UTC from: %v", err)
	}
	if want := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("non-UTC from: got %s, want %s", got, want)
	}
}

func TestParseAndNextRunCronInvalid(t *testing.T) {
	from := time.Date(2026, 1, 2, 8, 30, 0, 0, time.UTC)
	bad := []string{
		"",
		"   ",
		"not a cron",
		"60 * * * *",     // minute out of range
		"* * * *",        // too few fields
		"* * * * * *",    // seconds field not supported
		"@every",         // missing duration
		"@nonsense",      // unknown descriptor
		"0 9 * * MONDAY", // unknown day name
	}
	for _, expr := range bad {
		if _, err := ParseAndNextRun(ScheduleTypeCron, expr, from); err == nil {
			t.Errorf("%q: expected error, got nil", expr)
		}
	}
}

func TestParseAndNextRunOnce(t *testing.T) {
	from := time.Date(2026, 1, 2, 8, 30, 0, 0, time.UTC)
	want := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

	got, err := ParseAndNextRun(ScheduleTypeOnce, "2026-03-01T09:00:00Z", from)
	if err != nil {
		t.Fatalf("RFC3339 once: %v", err)
	}
	if !got.Equal(want) {
		t.Errorf("RFC3339 once: got %s, want %s", got, want)
	}

	// RFC3339 with an offset is normalized to UTC.
	got, err = ParseAndNextRun(ScheduleTypeOnce, "2026-03-01T10:00:00+01:00", from)
	if err != nil {
		t.Fatalf("offset once: %v", err)
	}
	if !got.Equal(want) {
		t.Errorf("offset once: got %s, want %s", got, want)
	}

	// "2006-01-02 15:04:05" is parsed in the local zone.
	local := "2026-03-01 09:00:00"
	got, err = ParseAndNextRun(ScheduleTypeOnce, local, from)
	if err != nil {
		t.Fatalf("local once: %v", err)
	}
	if parsed, perr := time.ParseInLocation("2006-01-02 15:04:05", local, time.Local); perr != nil || !got.Equal(parsed) {
		t.Errorf("local once: got %s, want %s (err %v)", got, parsed, perr)
	}

	// Must be strictly after from.
	for _, expr := range []string{
		from.Format(time.RFC3339), // equal
		from.Add(-time.Minute).Format(time.RFC3339),
	} {
		if _, err := ParseAndNextRun(ScheduleTypeOnce, expr, from); err == nil {
			t.Errorf("%q: expected not-in-the-future error, got nil", expr)
		}
	}

	for _, expr := range []string{"", "tomorrow", "2026-13-01T09:00:00Z", "2026-03-01 25:00:00"} {
		if _, err := ParseAndNextRun(ScheduleTypeOnce, expr, from); err == nil {
			t.Errorf("%q: expected invalid timestamp error, got nil", expr)
		}
	}
}

func TestParseAndNextRunScheduleType(t *testing.T) {
	from := time.Date(2026, 1, 2, 8, 30, 0, 0, time.UTC)
	for _, st := range []string{"", "interval", "CRON-ish", "weekly"} {
		if _, err := ParseAndNextRun(st, "0 9 * * *", from); err == nil {
			t.Errorf("schedule type %q: expected error, got nil", st)
		}
	}
	// Types are case-insensitive.
	if _, err := ParseAndNextRun("CRON", "0 9 * * *", from); err != nil {
		t.Errorf("uppercase cron type: %v", err)
	}
}

func TestNextRunAfterFire(t *testing.T) {
	from := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)

	next, err := NextRunAfterFire(ScheduleTypeCron, "0 9 * * *", from)
	if err != nil || next == nil {
		t.Fatalf("cron: next=%v err=%v", next, err)
	}
	if want := time.Date(2026, 1, 3, 9, 0, 0, 0, time.UTC); !next.Equal(want) {
		t.Errorf("cron next: got %s, want %s", next, want)
	}

	next, err = NextRunAfterFire(ScheduleTypeOnce, from.Add(time.Minute).Format(time.RFC3339), from)
	if err != nil {
		t.Fatalf("once: %v", err)
	}
	if next != nil {
		t.Errorf("once next: got %s, want nil", next)
	}
}

// ---------------------------------------------------------------------------
// Scheduler: polling & execution
// ---------------------------------------------------------------------------

func TestSchedulerPollExecutesDueJob(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 8, 59, 0, 0, time.UTC))

	next := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	job := &store.CronJob{
		Name:         "morning",
		ScheduleType: ScheduleTypeCron,
		ScheduleExpr: "0 9 * * *",
		Prompt:       "summarize the overnight news",
		Enabled:      true,
		NextRunAt:    &next,
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	var calls int32
	s := NewScheduler(st, func(ctx context.Context, j *store.CronJob) (string, error) {
		atomic.AddInt32(&calls, 1)
		if j.ID != job.ID {
			return "", errors.New("executor saw the wrong job")
		}
		return "headline: nothing happened", nil
	}, nil, 5*time.Millisecond)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	stop := startScheduler(t, s)

	// Not due yet: nothing runs.
	time.Sleep(40 * time.Millisecond)
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Fatalf("job ran %d times before it was due", n)
	}

	clock.Set(next)
	waitFor(t, 2*time.Second, "job to run", func() bool { return atomic.LoadInt32(&calls) == 1 })

	waitFor(t, 2*time.Second, "run state to be persisted", func() bool {
		j, err := st.GetCronJob(context.Background(), job.ID)
		return err == nil && j.LastRunAt != nil
	})

	stop()

	got, err := st.GetCronJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.LastStatus != "ok" {
		t.Errorf("LastStatus = %q, want ok", got.LastStatus)
	}
	if got.LastRunAt == nil || !got.LastRunAt.Equal(next) {
		t.Errorf("LastRunAt = %v, want %s", got.LastRunAt, next)
	}
	wantNext := time.Date(2026, 1, 3, 9, 0, 0, 0, time.UTC)
	if got.NextRunAt == nil || !got.NextRunAt.Equal(wantNext) {
		t.Errorf("NextRunAt = %v, want %s", got.NextRunAt, wantNext)
	}
	if !got.Enabled {
		t.Error("recurring job was disabled")
	}

	runs, err := st.ListCronRuns(context.Background(), job.ID, 10)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("got %d runs, want 1", len(runs))
	}
	if runs[0].Status != "ok" || runs[0].OutputSummary != "headline: nothing happened" {
		t.Errorf("run = %+v", runs[0])
	}
	if runs[0].FinishedAt == nil {
		t.Error("run FinishedAt is nil")
	}
}

func TestSchedulerOnceJobAutoDisables(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC))

	fireAt := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	job := &store.CronJob{
		Name:         "one shot",
		ScheduleType: ScheduleTypeOnce,
		ScheduleExpr: fireAt.Format(time.RFC3339),
		Prompt:       "remind me",
		Enabled:      true,
		NextRunAt:    &fireAt,
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	var calls int32
	s := NewScheduler(st, func(ctx context.Context, j *store.CronJob) (string, error) {
		atomic.AddInt32(&calls, 1)
		return "reminder sent", nil
	}, nil, 5*time.Millisecond)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	stop := startScheduler(t, s)

	// Not due yet.
	time.Sleep(40 * time.Millisecond)
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Fatalf("once job ran %d times before its time", n)
	}

	clock.Set(fireAt)
	waitFor(t, 2*time.Second, "once job to run", func() bool { return atomic.LoadInt32(&calls) == 1 })
	waitFor(t, 2*time.Second, "once job to be disabled", func() bool {
		j, err := st.GetCronJob(context.Background(), job.ID)
		return err == nil && !j.Enabled
	})

	// Even after the clock jumps far ahead, a disabled job never fires again.
	clock.Advance(48 * time.Hour)
	time.Sleep(60 * time.Millisecond)
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("once job ran %d times, want exactly 1", n)
	}

	stop()

	got, err := st.GetCronJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.Enabled {
		t.Error("job still enabled after firing")
	}
	if got.NextRunAt != nil {
		t.Errorf("NextRunAt = %s, want nil", got.NextRunAt)
	}
	if got.LastStatus != "ok" {
		t.Errorf("LastStatus = %q, want ok", got.LastStatus)
	}

	due, err := st.ListDueCronJobs(context.Background(), clock.Now().Add(240*time.Hour))
	if err != nil {
		t.Fatalf("list due: %v", err)
	}
	if len(due) != 0 {
		t.Fatalf("disabled once job still due: %d jobs", len(due))
	}
}

func TestSchedulerInFlightDedupe(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))

	next := clock.Now()
	job := &store.CronJob{
		Name:         "slow",
		ScheduleType: ScheduleTypeCron,
		ScheduleExpr: "* * * * *", // every minute
		Prompt:       "slow work",
		Enabled:      true,
		NextRunAt:    &next,
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	var calls int32
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	s := NewScheduler(st, func(ctx context.Context, j *store.CronJob) (string, error) {
		atomic.AddInt32(&calls, 1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release // hold the job in flight while several polls happen
		return "done", nil
	}, nil, 5*time.Millisecond)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		cancel()
		<-done
		t.Fatal("job never started")
	}

	// Many poll ticks pass while the job is still running. Its next_run_at in
	// the store is still the past, so each tick would re-launch it without the
	// in-flight guard.
	time.Sleep(100 * time.Millisecond)
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("in-flight job launched %d times, want 1", n)
	}

	close(release)
	waitFor(t, 2*time.Second, "job to finish", func() bool {
		j, err := st.GetCronJob(context.Background(), job.ID)
		return err == nil && j.LastRunAt != nil
	})

	cancel()
	<-done
	s.Wait()

	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("job ran %d times in total, want 1", n)
	}
}

func TestSchedulerConcurrencyLimit(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	next := clock.Now()

	for i := 0; i < 8; i++ {
		job := &store.CronJob{
			Name:         "job-" + string(rune('a'+i)),
			ScheduleType: ScheduleTypeCron,
			ScheduleExpr: "0 9 * * *",
			Prompt:       "work",
			Enabled:      true,
			NextRunAt:    &next,
		}
		if err := st.CreateCronJob(context.Background(), job); err != nil {
			t.Fatalf("create job %d: %v", i, err)
		}
	}

	var (
		running   int32
		peak      int32
		completed int32
	)
	s := NewScheduler(st, func(ctx context.Context, j *store.CronJob) (string, error) {
		n := atomic.AddInt32(&running, 1)
		for {
			old := atomic.LoadInt32(&peak)
			if n <= old || atomic.CompareAndSwapInt32(&peak, old, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		atomic.AddInt32(&running, -1)
		atomic.AddInt32(&completed, 1)
		return "ok", nil
	}, nil, 5*time.Millisecond)
	s.NowFunc = clock.Now
	s.MaxConcurrent = 2
	s.Logger = quietLogger()

	stop := startScheduler(t, s)

	waitFor(t, 5*time.Second, "all jobs to complete", func() bool {
		return atomic.LoadInt32(&completed) == 8
	})
	stop()

	if p := atomic.LoadInt32(&peak); p > 2 {
		t.Errorf("peak concurrency %d exceeds limit 2", p)
	}
}

// ---------------------------------------------------------------------------
// Scheduler: delivery
// ---------------------------------------------------------------------------

func TestSchedulerDelivery(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	next := clock.Now()

	job := &store.CronJob{
		Name:             "digest",
		ScheduleType:     ScheduleTypeCron,
		ScheduleExpr:     "0 9 * * *",
		Prompt:           "write the digest",
		DeliveryPlatform: "discord",
		DeliveryTarget:   "chan-42",
		Enabled:          true,
		NextRunAt:        &next,
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	var (
		mu       sync.Mutex
		platform string
		target   string
		message  string
		deliverd int
	)
	s := NewScheduler(st, func(ctx context.Context, j *store.CronJob) (string, error) {
		return "the digest body", nil
	}, func(ctx context.Context, p, tgt, msg string) error {
		mu.Lock()
		platform, target, message = p, tgt, msg
		deliverd++
		mu.Unlock()
		return nil
	}, 5*time.Millisecond)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	stop := startScheduler(t, s)

	waitFor(t, 2*time.Second, "delivery", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return deliverd == 1
	})
	stop()

	mu.Lock()
	defer mu.Unlock()
	if platform != "discord" || target != "chan-42" {
		t.Errorf("delivered to %s/%s, want discord/chan-42", platform, target)
	}
	for _, want := range []string{"digest", "status ok", "the digest body"} {
		if !strings.Contains(message, want) {
			t.Errorf("delivery message %q does not contain %q", message, want)
		}
	}
}

func TestSchedulerDeliveryErrorsAndSkips(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	next := clock.Now()

	withTarget := &store.CronJob{
		Name: "with target", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "p", DeliveryPlatform: "whatsapp", DeliveryTarget: "chat-1",
		Enabled: true, NextRunAt: &next,
	}
	// A target without a platform must not be delivered to.
	noPlatform := &store.CronJob{
		Name: "no platform", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "p", DeliveryTarget: "chat-2",
		Enabled: true, NextRunAt: &next,
	}
	for _, j := range []*store.CronJob{withTarget, noPlatform} {
		if err := st.CreateCronJob(context.Background(), j); err != nil {
			t.Fatalf("create job: %v", err)
		}
	}

	var deliveries int32
	s := NewScheduler(st, func(ctx context.Context, j *store.CronJob) (string, error) {
		return "out", nil
	}, func(ctx context.Context, p, tgt, msg string) error {
		atomic.AddInt32(&deliveries, 1)
		return errors.New("platform unreachable")
	}, 5*time.Millisecond)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	stop := startScheduler(t, s)

	waitFor(t, 2*time.Second, "both jobs to run", func() bool {
		j, err := st.GetCronJob(context.Background(), withTarget.ID)
		if err != nil || j.LastRunAt == nil {
			return false
		}
		j, err = st.GetCronJob(context.Background(), noPlatform.ID)
		return err == nil && j.LastRunAt != nil
	})
	stop()

	if n := atomic.LoadInt32(&deliveries); n != 1 {
		t.Fatalf("got %d deliveries, want 1 (only the job with both fields)", n)
	}
	// The delivery failure must not have altered the run status.
	run, err := st.GetCronJob(context.Background(), withTarget.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if run.LastStatus != "ok" {
		t.Errorf("LastStatus = %q, want ok despite delivery failure", run.LastStatus)
	}
}

// ---------------------------------------------------------------------------
// Scheduler: failures & summaries
// ---------------------------------------------------------------------------

func TestSchedulerFailingJobAdvancesNextRun(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	next := clock.Now()

	job := &store.CronJob{
		Name:         "flaky",
		ScheduleType: ScheduleTypeCron,
		ScheduleExpr: "0 9 * * *",
		Prompt:       "p",
		Enabled:      true,
		NextRunAt:    &next,
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	s := NewScheduler(st, func(ctx context.Context, j *store.CronJob) (string, error) {
		return "", errors.New("model unavailable")
	}, nil, time.Minute)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	run, err := s.RunJobNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	if run.Status != "error" {
		t.Errorf("run status = %q, want error", run.Status)
	}
	if run.Error != "model unavailable" {
		t.Errorf("run error = %q", run.Error)
	}

	got, err := st.GetCronJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.LastStatus != "error" {
		t.Errorf("LastStatus = %q, want error", got.LastStatus)
	}
	wantNext := time.Date(2026, 1, 3, 9, 0, 0, 0, time.UTC)
	if got.NextRunAt == nil || !got.NextRunAt.Equal(wantNext) {
		t.Errorf("NextRunAt = %v, want %s (recurring job must keep going)", got.NextRunAt, wantNext)
	}
	if !got.Enabled {
		t.Error("recurring job was disabled after a failure")
	}

	runs, err := st.ListCronRuns(context.Background(), job.ID, 10)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || runs[0].Status != "error" || runs[0].Error != "model unavailable" {
		t.Fatalf("runs = %+v", runs)
	}
}

func TestSchedulerTruncatesOutputSummary(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	next := clock.Now()

	job := &store.CronJob{
		Name: "verbose", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "p", Enabled: true, NextRunAt: &next,
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	const limit = 50
	s := NewScheduler(st, func(ctx context.Context, j *store.CronJob) (string, error) {
		return strings.Repeat("é", 500), nil // multi-byte runes
	}, nil, time.Minute)
	s.NowFunc = clock.Now
	s.OutputSummaryLimit = limit
	s.Logger = quietLogger()

	if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	runs, err := st.ListCronRuns(context.Background(), job.ID, 10)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("got %d runs, want 1", len(runs))
	}
	summary := runs[0].OutputSummary
	if n := len([]rune(summary)); n != limit {
		t.Errorf("summary has %d runes, want %d", n, limit)
	}
	if !strings.HasSuffix(summary, "…") {
		t.Error("truncated summary does not end with an ellipsis")
	}
}

func TestSchedulerRunJobNowErrors(t *testing.T) {
	st := newTestStore(t)
	s := NewScheduler(st, func(ctx context.Context, j *store.CronJob) (string, error) {
		return "", nil
	}, nil, time.Minute)
	s.Logger = quietLogger()

	if _, err := s.RunJobNow(context.Background(), "does-not-exist"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing job: err = %v, want ErrNotFound", err)
	}
	if _, err := s.RunJobNow(context.Background(), ""); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("empty id: err = %v, want ErrNotFound", err)
	}

	bad := NewScheduler(nil, nil, nil, time.Minute)
	if err := bad.Start(context.Background()); err == nil {
		t.Error("Start without store/executor: expected error")
	}
	if _, err := bad.RunJobNow(context.Background(), "x"); err == nil {
		t.Error("RunJobNow without store/executor: expected error")
	}
}

func TestSchedulerDefaultPollInterval(t *testing.T) {
	st := newTestStore(t)
	if got := NewScheduler(st, nil, nil, 0).PollInterval; got != DefaultPollInterval {
		t.Errorf("poll interval = %s, want %s", got, DefaultPollInterval)
	}
	if got := NewScheduler(st, nil, nil, -time.Second).PollInterval; got != DefaultPollInterval {
		t.Errorf("negative poll interval = %s, want %s", got, DefaultPollInterval)
	}
	if got := NewScheduler(st, nil, nil, time.Second).PollInterval; got != time.Second {
		t.Errorf("poll interval = %s, want 1s", got)
	}
}

// ---------------------------------------------------------------------------
// cronjob_manage tool
// ---------------------------------------------------------------------------

func execTool(t *testing.T, tool *ManageTool, args map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	out, err := tool.Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("execute %v: %v", args, err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("tool returned non-JSON %q: %v", out, err)
	}
	return result
}

func execToolErr(t *testing.T, tool *ManageTool, args map[string]any) error {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	if _, err := tool.Execute(context.Background(), raw); err == nil {
		t.Fatalf("execute %v: expected error, got nil", args)
	}
	_, err = tool.Execute(context.Background(), raw)
	return err
}

func TestManageToolCRUD(t *testing.T) {
	st := newTestStore(t)
	tool := NewManageTool(st)
	// Exercise the human-enabled configuration: allow_dangerous is only
	// model-facing when the operator turns it on (the default fail-closed
	// behavior is covered by tool_allow_dangerous_test.go).
	tool.AllowDangerousParam = true
	tool.NowFunc = func() time.Time { return time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC) }

	// Interface conformance.
	if tool.Name() != "cronjob_manage" {
		t.Fatalf("Name = %q", tool.Name())
	}
	if tool.Description() == "" {
		t.Fatal("empty description")
	}
	schema := tool.ParametersSchema()
	if schema["type"] != "object" {
		t.Fatalf("schema type = %v", schema["type"])
	}
	if req, _ := schema["required"].([]string); len(req) != 1 || req[0] != "action" {
		t.Fatalf("required = %v", schema["required"])
	}

	// create
	created := execTool(t, tool, map[string]any{
		"action":            "create",
		"name":              "Morning digest",
		"schedule_type":     "cron",
		"schedule_expr":     "0 9 * * *",
		"prompt":            "summarize the news",
		"delivery_platform": "discord",
		"delivery_target":   "chan-7",
		"allow_dangerous":   true,
	})
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("create returned no id: %v", created)
	}
	if created["enabled"] != true {
		t.Errorf("created job enabled = %v, want true", created["enabled"])
	}
	if created["next_run_at"] == nil {
		t.Error("created job has no next_run_at")
	}
	if created["allow_dangerous"] != true {
		t.Errorf("allow_dangerous = %v, want true", created["allow_dangerous"])
	}

	// create with the default schedule_type.
	onceJob := execTool(t, tool, map[string]any{
		"action":        "create",
		"name":          "Reminder",
		"schedule_type": "once",
		"schedule_expr": "2026-03-01T09:00:00Z",
		"prompt":        "remind me",
	})
	onceID, _ := onceJob["id"].(string)
	if onceID == "" {
		t.Fatalf("once create returned no id: %v", onceJob)
	}
	if onceJob["schedule_type"] != "once" {
		t.Errorf("schedule_type = %v", onceJob["schedule_type"])
	}
	if got, ok := onceJob["delivery_platform"]; ok && got != "" {
		t.Errorf("delivery_platform = %v, want empty", got)
	}

	// no_agent jobs accept a timezone and a pre-check trigger.
	noAgentJob := execTool(t, tool, map[string]any{
		"action":            "create",
		"name":              "uptime",
		"schedule_type":     "cron",
		"schedule_expr":     "0 9 * * *",
		"timezone":          "Asia/Taipei",
		"prompt":            "uptime",
		"no_agent":          true,
		"pre_check":         "true",
		"pre_check_trigger": "on_nonzero",
	})
	noAgentID, _ := noAgentJob["id"].(string)
	if noAgentID == "" {
		t.Fatalf("no_agent create returned no id: %v", noAgentJob)
	}
	if noAgentJob["no_agent"] != true || noAgentJob["timezone"] != "Asia/Taipei" ||
		noAgentJob["pre_check_trigger"] != PreCheckOnNonzero {
		t.Errorf("no_agent job fields = %v", noAgentJob)
	}

	// list sees all jobs.
	list := execTool(t, tool, map[string]any{"action": "list"})
	if n, _ := list["count"].(float64); n != 3 {
		t.Fatalf("list count = %v, want 3", list["count"])
	}

	// pause
	paused := execTool(t, tool, map[string]any{"action": "pause", "id": id})
	if paused["enabled"] != false {
		t.Errorf("paused job enabled = %v", paused["enabled"])
	}
	got, err := st.GetCronJob(context.Background(), id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.Enabled {
		t.Error("store still reports the job enabled")
	}

	// resume
	resumed := execTool(t, tool, map[string]any{"action": "resume", "id": id})
	if resumed["enabled"] != true {
		t.Errorf("resumed job enabled = %v", resumed["enabled"])
	}
	got, err = st.GetCronJob(context.Background(), id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if !got.Enabled || got.NextRunAt == nil {
		t.Errorf("job after resume: enabled=%v next=%v", got.Enabled, got.NextRunAt)
	}

	// history: record two runs directly through the store.
	for i := 0; i < 3; i++ {
		run := &store.CronRun{
			JobID:         id,
			Status:        "ok",
			OutputSummary: "entry " + string(rune('0'+i)),
			StartedAt:     time.Date(2026, 1, 2, 9, i, 0, 0, time.UTC),
		}
		if err := st.RecordCronRun(context.Background(), run); err != nil {
			t.Fatalf("record run: %v", err)
		}
	}
	history := execTool(t, tool, map[string]any{"action": "history", "id": id, "limit": 2})
	if n, _ := history["count"].(float64); n != 2 {
		t.Errorf("history count = %v, want 2", history["count"])
	}
	runs, _ := history["runs"].([]any)
	if len(runs) != 2 {
		t.Fatalf("history runs = %v", history["runs"])
	}
	first, _ := runs[0].(map[string]any)
	if first["output_summary"] != "entry 2" {
		t.Errorf("history is not newest-first: %v", first["output_summary"])
	}

	// delete
	deleted := execTool(t, tool, map[string]any{"action": "delete", "id": id})
	if deleted["deleted"] != true || deleted["id"] != id {
		t.Errorf("delete = %v", deleted)
	}
	if _, err := st.GetCronJob(context.Background(), id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("job still exists after delete: %v", err)
	}
	historyRuns, err := st.ListCronRuns(context.Background(), id, 10)
	if err != nil {
		t.Fatalf("list runs after delete: %v", err)
	}
	if len(historyRuns) != 0 {
		t.Errorf("run history survived the delete: %d rows", len(historyRuns))
	}

	execTool(t, tool, map[string]any{"action": "delete", "id": noAgentID})
	list = execTool(t, tool, map[string]any{"action": "list"})
	if n, _ := list["count"].(float64); n != 1 {
		t.Errorf("list count after delete = %v, want 1", list["count"])
	}
}

func TestManageToolValidation(t *testing.T) {
	st := newTestStore(t)
	tool := NewManageTool(st)
	tool.NowFunc = func() time.Time { return time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC) }

	base := func(extra map[string]any) map[string]any {
		args := map[string]any{
			"action":        "create",
			"name":          "n",
			"schedule_type": "cron",
			"schedule_expr": "0 9 * * *",
			"prompt":        "p",
		}
		for k, v := range extra {
			if v == nil {
				delete(args, k)
			} else {
				args[k] = v
			}
		}
		return args
	}

	bad := []struct {
		name string
		args map[string]any
	}{
		{"unknown action", map[string]any{"action": "explode"}},
		{"missing action", map[string]any{}},
		{"missing name", base(map[string]any{"name": nil})},
		{"missing prompt", base(map[string]any{"prompt": nil})},
		{"missing schedule_expr", base(map[string]any{"schedule_expr": nil})},
		{"invalid cron", base(map[string]any{"schedule_expr": "61 * * * *"})},
		{"invalid once in the past", base(map[string]any{"schedule_type": "once", "schedule_expr": "2025-01-01T00:00:00Z"})},
		{"unknown schedule type", base(map[string]any{"schedule_type": "interval"})},
		{"unknown platform", base(map[string]any{"delivery_platform": "slack", "delivery_target": "x"})},
		{"platform without target", base(map[string]any{"delivery_platform": "discord"})},
		{"target without platform", base(map[string]any{"delivery_target": "chan"})},
		{"invalid timezone", base(map[string]any{"timezone": "Not/AZone"})},
		{"invalid pre-check trigger", base(map[string]any{"pre_check_trigger": "on_tuesday"})},
		{"no_agent with script", base(map[string]any{"no_agent": true, "script": "echo x"})},
		{"pause without id", map[string]any{"action": "pause"}},
		{"resume without id", map[string]any{"action": "resume"}},
		{"delete without id", map[string]any{"action": "delete"}},
		{"history without id", map[string]any{"action": "history"}},
		{"pause unknown id", map[string]any{"action": "pause", "id": "nope"}},
		{"history unknown id", map[string]any{"action": "history", "id": "nope"}},
	}
	for _, tc := range bad {
		execToolErr(t, tool, tc.args)
		_ = tc.name
	}

	jobs, err := st.ListCronJobs(context.Background(), false)
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs) != 0 {
		t.Fatalf("invalid creates persisted %d jobs", len(jobs))
	}

	// Malformed JSON is rejected too.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"action":`)); err == nil {
		t.Error("malformed JSON: expected error")
	}

	// Resuming a one-shot job whose time already passed is refused.
	past := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	future := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	onceJob := &store.CronJob{
		Name: "expiring", ScheduleType: ScheduleTypeOnce, ScheduleExpr: future,
		Prompt: "p", Enabled: false, NextRunAt: &past,
	}
	if err := st.CreateCronJob(context.Background(), onceJob); err != nil {
		t.Fatalf("create job: %v", err)
	}
	execToolErr(t, tool, map[string]any{"action": "resume", "id": onceJob.ID})
	got, err := st.GetCronJob(context.Background(), onceJob.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.Enabled {
		t.Error("expired one-shot job was resumed")
	}
}

func TestManageToolNilStore(t *testing.T) {
	tool := NewManageTool(nil)
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"action":"list"}`)); err == nil {
		t.Error("nil store: expected error")
	}
	tool2 := &ManageTool{}
	if _, err := tool2.Execute(context.Background(), json.RawMessage(`{"action":"list"}`)); err == nil {
		t.Error("nil receiver store: expected error")
	}
}

// TestClaimCronJobRunOnce pins the atomic claim: the first claim wins and
// moves next_run_at off the due value, the second one loses.
func TestClaimCronJobRunOnce(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	due := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	job := &store.CronJob{
		Name:         "claim",
		ScheduleType: ScheduleTypeCron,
		ScheduleExpr: "0 9 * * *",
		Prompt:       "p",
		Enabled:      true,
		NextRunAt:    &due,
	}
	if err := st.CreateCronJob(ctx, job); err != nil {
		t.Fatalf("create job: %v", err)
	}
	next := due.Add(24 * time.Hour)
	ok, err := st.ClaimCronJobRun(ctx, job.ID, due, &next)
	if err != nil || !ok {
		t.Fatalf("first claim = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = st.ClaimCronJobRun(ctx, job.ID, due, &next)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if ok {
		t.Fatal("second claim won; the occurrence was claimed twice")
	}
	got, err := st.GetCronJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.NextRunAt == nil || !got.NextRunAt.Equal(next) {
		t.Fatalf("NextRunAt = %v, want the claimed next run %s", got.NextRunAt, next)
	}
}

// TestSchedulerCrossProcessClaimRunsJobOnce runs two schedulers with their own
// store handles on one state.db, as two gateway processes would. The database
// claim must keep the shared job to a single execution and a single run row.
func TestSchedulerCrossProcessClaimRunsJobOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	stA, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store A: %v", err)
	}
	t.Cleanup(func() { _ = stA.Close() })
	stB, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store B: %v", err)
	}
	t.Cleanup(func() { _ = stB.Close() })

	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	due := clock.Now()
	job := &store.CronJob{
		Name:         "shared",
		ScheduleType: ScheduleTypeCron,
		ScheduleExpr: "0 9 * * *",
		Prompt:       "p",
		Enabled:      true,
		NextRunAt:    &due,
	}
	if err := stA.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	var calls int32
	exec := func(context.Context, *store.CronJob) (string, error) {
		atomic.AddInt32(&calls, 1)
		time.Sleep(25 * time.Millisecond) // widen the overlap window
		return "ok", nil
	}
	sA := NewScheduler(stA, exec, nil, time.Hour)
	sB := NewScheduler(stB, exec, nil, time.Hour)
	for _, s := range []*Scheduler{sA, sB} {
		s.NowFunc = clock.Now
		s.Logger = quietLogger()
		s.initWorkers()
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); sA.pollDue(context.Background()) }()
	go func() { defer wg.Done(); sB.pollDue(context.Background()) }()
	wg.Wait()
	sA.Wait()
	sB.Wait()

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("executor ran %d times, want exactly 1 across both schedulers", got)
	}
	runs, err := stA.ListCronRuns(context.Background(), job.ID, 10)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("got %d run rows, want 1", len(runs))
	}
}

func TestShutdownCanceledRunIsNotReportedAsFailure(t *testing.T) {
	st := newTestStore(t)
	base := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	next := base
	job := &store.CronJob{
		Name: "mn-dc", ScheduleType: ScheduleTypeCron, ScheduleExpr: "*/1 * * * *",
		Script: "poll.sh", Enabled: true, NextRunAt: &next,
		DeliveryPlatform: "whatsapp", DeliveryTarget: "242@lid",
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}

	var deliveries int32
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		t.Fatal("script job must not reach the agent executor")
		return "", nil
	}, func(context.Context, string, string, string) error {
		atomic.AddInt32(&deliveries, 1)
		return nil
	}, time.Minute)
	s.Logger = quietLogger()
	s.NowFunc = func() time.Time { return base }
	// The script runner reports the shutdown cancellation the shell produced.
	s.RunCommand = func(context.Context, *store.CronJob, string) (string, int, error) {
		return "", 0, context.Canceled
	}
	// Start's context is canceled: the scheduler is shutting down.
	s.stopping.Store(true)

	run, err := s.RunJobNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	if run.Status != "interrupted" {
		t.Fatalf("run status = %q, want interrupted", run.Status)
	}
	if got := atomic.LoadInt32(&deliveries); got != 0 {
		t.Fatalf("deliveries = %d, want 0 (a shutdown interrupt must not notify)", got)
	}
	persisted, err := st.GetCronJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if persisted.NextRunAt == nil {
		t.Fatal("job stopped rescheduling after a shutdown interrupt")
	}
	// The interrupted occurrence must be retried right away, not skipped until
	// the next scheduled slot: otherwise a restart silently swallows the work.
	if !persisted.NextRunAt.Equal(base) {
		t.Fatalf("next run = %v, want %v (retry the interrupted occurrence now)", persisted.NextRunAt, base)
	}
}
