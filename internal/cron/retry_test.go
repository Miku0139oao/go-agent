package cron

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func TestParseAndNextRunInTimezone(t *testing.T) {
	taipei := mustLocation(t, "Asia/Taipei")
	from := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC) // 08:00 in Taipei
	got, err := ParseAndNextRunIn(ScheduleTypeCron, "0 9 * * *", from, taipei)
	if err != nil {
		t.Fatalf("ParseAndNextRunIn: %v", err)
	}
	want := time.Date(2026, 3, 1, 1, 0, 0, 0, time.UTC) // 09:00 in Taipei
	if !got.Equal(want) {
		t.Fatalf("next run = %s, want %s", got, want)
	}
	if got.Location() != time.UTC {
		t.Fatalf("next run location = %s, want UTC", got.Location())
	}

	// An empty timezone means UTC, not the server timezone.
	utcNext, err := ParseAndNextRunIn(ScheduleTypeCron, "0 9 * * *", from, nil)
	if err != nil {
		t.Fatalf("UTC ParseAndNextRunIn: %v", err)
	}
	if want := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC); !utcNext.Equal(want) {
		t.Fatalf("UTC next run = %s, want %s", utcNext, want)
	}

	// The plain function keeps its UTC contract.
	plain, err := ParseAndNextRun(ScheduleTypeCron, "0 9 * * *", from)
	if err != nil || !plain.Equal(utcNext) {
		t.Fatalf("ParseAndNextRun = %s (err=%v), want %s", plain, err, utcNext)
	}

	if _, err := LocationForTimezone("Not/AZone"); err == nil {
		t.Fatal("LocationForTimezone accepted an invalid zone")
	}
}

func TestRunJobNowAdvancesInJobTimezone(t *testing.T) {
	st := newTestStore(t)
	fireAt := time.Date(2026, 3, 1, 1, 0, 0, 0, time.UTC) // 09:00 Taipei
	job := &store.CronJob{
		Name:         "tz job",
		ScheduleType: ScheduleTypeCron,
		ScheduleExpr: "0 9 * * *",
		Timezone:     "Asia/Taipei",
		Prompt:       "p",
		Enabled:      true,
		NextRunAt:    &fireAt,
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}

	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		return "ok", nil
	}, nil, time.Minute)
	s.NowFunc = func() time.Time { return fireAt }
	s.Logger = quietLogger()

	if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	persisted, err := st.GetCronJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	want := time.Date(2026, 3, 2, 1, 0, 0, 0, time.UTC) // next day 09:00 Taipei
	if persisted.NextRunAt == nil || !persisted.NextRunAt.Equal(want) {
		t.Fatalf("NextRunAt = %v, want %s", persisted.NextRunAt, want)
	}
}

func TestRetryableFailureFollowsBackoff(t *testing.T) {
	st := newTestStore(t)
	base := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	clock := newTestClock(base)
	next := base
	job := &store.CronJob{
		Name: "flaky", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "p", Enabled: true, NextRunAt: &next,
		DeliveryPlatform: "discord", DeliveryTarget: "chan-1",
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}

	const transient = "dial tcp 1.2.3.4:443: connect: connection refused"
	var deliveries int32
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		return "", errors.New(transient)
	}, func(context.Context, string, string, string) error {
		atomic.AddInt32(&deliveries, 1)
		return nil
	}, time.Minute)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	runAttempt := func(wantStatus string, wantRetry int, wantDelay time.Duration) *store.CronRun {
		t.Helper()
		now := clock.Now()
		run, err := s.RunJobNow(context.Background(), job.ID)
		if err != nil {
			t.Fatalf("RunJobNow: %v", err)
		}
		if run.Status != wantStatus {
			t.Fatalf("status = %q (%+v), want %q", run.Status, run, wantStatus)
		}
		persisted, err := st.GetCronJob(context.Background(), job.ID)
		if err != nil {
			t.Fatalf("GetCronJob: %v", err)
		}
		if persisted.RetryCount != wantRetry {
			t.Fatalf("RetryCount = %d, want %d", persisted.RetryCount, wantRetry)
		}
		wantNext := now.Add(wantDelay)
		if persisted.NextRunAt == nil || !persisted.NextRunAt.Equal(wantNext) {
			t.Fatalf("NextRunAt = %v, want %s", persisted.NextRunAt, wantNext)
		}
		if !persisted.Enabled {
			t.Fatal("recurring job was disabled during retries")
		}
		return run
	}

	// Three retries with 1m, 5m and 15m backoff; nothing is delivered yet.
	run := runAttempt("retrying", 1, time.Minute)
	if !strings.Contains(run.Error, "retry 1/3") {
		t.Fatalf("run error = %q, want retry 1/3", run.Error)
	}
	clock.Set(base.Add(time.Minute))
	runAttempt("retrying", 2, 5*time.Minute)
	clock.Set(base.Add(6 * time.Minute))
	runAttempt("retrying", 3, 15*time.Minute)
	if n := atomic.LoadInt32(&deliveries); n != 0 {
		t.Fatalf("retrying runs delivered %d notifications, want 0", n)
	}

	// The fourth failure exhausts the retries: terminal error, normal schedule,
	// one delivery.
	clock.Set(base.Add(21 * time.Minute))
	run = runAttempt("error", 0, 23*time.Hour+39*time.Minute) // Jan 2 09:21 -> Jan 3 09:00
	if run.Error != transient {
		t.Fatalf("terminal error = %q, want %q", run.Error, transient)
	}
	if n := atomic.LoadInt32(&deliveries); n != 1 {
		t.Fatalf("deliveries after exhaustion = %d, want 1", n)
	}
	persisted, err := st.GetCronJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if persisted.LastErrorNotified != transient {
		t.Fatalf("LastErrorNotified = %q, want the error text", persisted.LastErrorNotified)
	}
	if want := time.Date(2026, 1, 3, 9, 0, 0, 0, time.UTC); persisted.NextRunAt == nil || !persisted.NextRunAt.Equal(want) {
		t.Fatalf("NextRunAt after exhaustion = %v, want %s", persisted.NextRunAt, want)
	}
}

func TestConsecutiveIdenticalErrorsNotifyOnce(t *testing.T) {
	st := newTestStore(t)
	base := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	clock := newTestClock(base)
	next := base
	job := &store.CronJob{
		Name: "broken", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "p", Enabled: true, NextRunAt: &next,
		DeliveryPlatform: "discord", DeliveryTarget: "chan-1",
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}

	// "disk exploded" is not retryable, so every run is a terminal error.
	var fail atomic.Bool
	fail.Store(true)
	var failures int32
	var deliveries int32
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		if fail.Load() {
			atomic.AddInt32(&failures, 1)
			return "", errors.New("disk exploded")
		}
		return "all good", nil
	}, func(context.Context, string, string, string) error {
		atomic.AddInt32(&deliveries, 1)
		return nil
	}, time.Minute)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	runAt := func(at time.Time) *store.CronRun {
		t.Helper()
		clock.Set(at)
		run, err := s.RunJobNow(context.Background(), job.ID)
		if err != nil {
			t.Fatalf("RunJobNow: %v", err)
		}
		return run
	}

	// Two identical consecutive failures notify only once.
	run := runAt(base)
	if run.Status != "error" {
		t.Fatalf("first failure status = %q", run.Status)
	}
	if n := atomic.LoadInt32(&deliveries); n != 1 {
		t.Fatalf("deliveries after first failure = %d, want 1", n)
	}
	runAt(time.Date(2026, 1, 3, 9, 0, 0, 0, time.UTC))
	if n := atomic.LoadInt32(&deliveries); n != 1 {
		t.Fatalf("identical consecutive failure notified again (deliveries = %d)", n)
	}

	// A success clears the dedupe marker and delivers normally.
	fail.Store(false)
	runAt(time.Date(2026, 1, 4, 9, 0, 0, 0, time.UTC))
	if n := atomic.LoadInt32(&deliveries); n != 2 {
		t.Fatalf("deliveries after success = %d, want 2", n)
	}
	persisted, err := st.GetCronJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if persisted.LastErrorNotified != "" {
		t.Fatalf("LastErrorNotified = %q after success, want empty", persisted.LastErrorNotified)
	}

	// The same error after a success notifies again.
	fail.Store(true)
	runAt(time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC))
	if n := atomic.LoadInt32(&deliveries); n != 3 {
		t.Fatalf("delivery after a new failure streak = %d, want 3", n)
	}
	if got := atomic.LoadInt32(&failures); got != 3 {
		t.Fatalf("executor failures = %d, want 3", got)
	}
}

func TestIsRetryableError(t *testing.T) {
	retryable := []string{
		"dial tcp: connect: connection refused",
		"net/http: request canceled: i/o timeout",
		"context deadline exceeded",
		"anthropic: API error 429: rate_limit_error",
		"too many requests",
		"temporary failure in name resolution",
		"no such host",
		"read tcp: unexpected EOF",
	}
	for _, msg := range retryable {
		if !isRetryableError(errors.New(msg)) {
			t.Errorf("isRetryableError(%q) = false, want true", msg)
		}
	}
	notRetryable := []string{
		"",
		"model unavailable",
		"invalid api key",
		"script exited with code 2",
		"disk exploded",
	}
	for _, msg := range notRetryable {
		if isRetryableError(errors.New(msg)) {
			t.Errorf("isRetryableError(%q) = true, want false", msg)
		}
	}
	if isRetryableError(nil) {
		t.Error("isRetryableError(nil) = true")
	}
}
