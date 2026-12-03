package cron

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// TestFailedDeliveryDoesNotSilenceLaterFailures pins the bug that made a
// failing job report nothing for days: the "already notified" marker used to be
// written before the delivery was attempted, so a failure whose notice never
// reached the user silenced every later occurrence of the same error.
func TestFailedDeliveryDoesNotSilenceLaterFailures(t *testing.T) {
	st := newTestStore(t)
	base := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	next := base
	job := &store.CronJob{
		Name: "森下仁丹", ScheduleType: ScheduleTypeCron, ScheduleExpr: "*/1 * * * *",
		Script: "notify.sh", Enabled: true, NextRunAt: &next,
		DeliveryPlatform: "whatsapp", DeliveryTarget: "85253191668@s.whatsapp.net",
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}

	var attempts int32
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		t.Fatal("script job must not reach the agent executor")
		return "", nil
	}, func(context.Context, string, string, string) error {
		atomic.AddInt32(&attempts, 1)
		return errors.New("whatsapp: connection refused")
	}, time.Minute)
	s.Logger = quietLogger()
	s.NowFunc = func() time.Time { return base }
	s.RunCommand = func(context.Context, *store.CronJob, string) (string, int, error) {
		return "", 1, errors.New("script exited with code 1")
	}

	// Three consecutive identical failures. Every one must try to notify: the
	// first two deliveries fail, so nothing was ever reported.
	for i := 0; i < 3; i++ {
		if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
			t.Fatalf("RunJobNow %d: %v", i, err)
		}
	}
	if got := atomic.LoadInt32(&attempts); got != 3 {
		t.Fatalf("delivery attempts = %d, want 3 (a failed notice must not silence the next)", got)
	}
	persisted, err := st.GetCronJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if persisted.LastErrorNotified != "" {
		t.Fatalf("last_error_notified = %q, want empty (nothing was ever delivered)", persisted.LastErrorNotified)
	}
}

// TestDeliveredFailureIsNotRepeated covers the other half: once the notice
// really goes out, the identical error is not sent again.
func TestDeliveredFailureIsNotRepeated(t *testing.T) {
	st := newTestStore(t)
	base := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	next := base
	job := &store.CronJob{
		Name: "dfi", ScheduleType: ScheduleTypeCron, ScheduleExpr: "*/1 * * * *",
		Script: "link.sh", Enabled: true, NextRunAt: &next,
		DeliveryPlatform: "whatsapp", DeliveryTarget: "242@lid",
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}

	var attempts int32
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		t.Fatal("script job must not reach the agent executor")
		return "", nil
	}, func(context.Context, string, string, string) error {
		atomic.AddInt32(&attempts, 1)
		return nil
	}, time.Minute)
	s.Logger = quietLogger()
	s.NowFunc = func() time.Time { return base }
	s.RunCommand = func(context.Context, *store.CronJob, string) (string, int, error) {
		return "", 1, errors.New("script exited with code 1")
	}

	for i := 0; i < 3; i++ {
		if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
			t.Fatalf("RunJobNow %d: %v", i, err)
		}
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("delivery attempts = %d, want 1 (the same error is reported once)", got)
	}
	persisted, err := st.GetCronJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if persisted.LastErrorNotified == "" {
		t.Fatal("last_error_notified was not recorded after a successful delivery")
	}

	// A different error is news again.
	s.RunCommand = func(context.Context, *store.CronJob, string) (string, int, error) {
		return "", 2, errors.New("script exited with code 2")
	}
	if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunJobNow after error change: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Fatalf("delivery attempts = %d, want 2 (a new error is reported)", got)
	}
}

// TestJobTimeoutOverride pins the per-job command bound: timeout_seconds wins
// over the scheduler default, and 0 keeps inheriting it.
func TestJobTimeoutOverride(t *testing.T) {
	s := NewScheduler(nil, nil, nil, time.Minute)
	if got := s.jobCommandTimeout(&store.CronJob{}); got != DefaultCommandTimeout {
		t.Fatalf("default = %v, want %v", got, DefaultCommandTimeout)
	}
	if got := s.jobCommandTimeout(&store.CronJob{TimeoutSeconds: 600}); got != 10*time.Minute {
		t.Fatalf("override = %v, want 10m", got)
	}
	s.CommandTimeout = 45 * time.Second
	if got := s.jobCommandTimeout(&store.CronJob{}); got != 45*time.Second {
		t.Fatalf("scheduler default = %v, want 45s", got)
	}
	if got := s.jobCommandTimeout(nil); got != 45*time.Second {
		t.Fatalf("nil job = %v, want 45s", got)
	}
}
