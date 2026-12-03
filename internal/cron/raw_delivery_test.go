package cron

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// rawBool returns a pointer for the tri-state deliver_raw field.
func rawBool(v bool) *bool { return &v }

// createRawJob inserts a due job so RunJobNow can be called directly.
func createRawJob(t *testing.T, st *store.Store, job *store.CronJob) *store.CronJob {
	t.Helper()
	next := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	job.Enabled = true
	job.NextRunAt = &next
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		t.Fatalf("create job %q: %v", job.Name, err)
	}
	return job
}

// deliveryCapture records text and file deliveries in call order.
type deliveryCapture struct {
	mu       sync.Mutex
	messages []capturedDelivery
	files    []capturedFiles
	order    []string
}

type capturedDelivery struct{ platform, target, message string }

type capturedFiles struct {
	platform, target, message string
	files                     []string
}

func (c *deliveryCapture) deliver(_ context.Context, platform, target, message string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append(c.messages, capturedDelivery{platform, target, message})
	c.order = append(c.order, "text")
	return nil
}

func (c *deliveryCapture) deliverFiles(_ context.Context, platform, target, message string, files []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files = append(c.files, capturedFiles{platform, target, message, append([]string(nil), files...)})
	c.order = append(c.order, "files")
	return nil
}

func (c *deliveryCapture) snapshot() ([]capturedDelivery, []capturedFiles, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]capturedDelivery(nil), c.messages...),
		append([]capturedFiles(nil), c.files...),
		append([]string(nil), c.order...)
}

func TestFormatRawDeliveryMessage(t *testing.T) {
	finished := time.Date(2026, 1, 2, 9, 0, 30, 0, time.UTC)
	job := &store.CronJob{ID: "job-1", Name: "move-notify"}

	if got := FormatRawDeliveryMessage(nil, &store.CronRun{Status: "ok"}); got != "" {
		t.Fatalf("nil job message = %q, want empty", got)
	}
	if got := FormatRawDeliveryMessage(job, nil); got != "" {
		t.Fatalf("nil run message = %q, want empty", got)
	}

	// Success: output verbatim (trimmed), no wrapper, no timestamp, no status.
	ok := &store.CronRun{Status: "ok", OutputSummary: "line one\nline two\n", FinishedAt: &finished}
	got := FormatRawDeliveryMessage(job, ok)
	if got != "line one\nline two" {
		t.Fatalf("raw ok message = %q", got)
	}
	for _, forbidden := range []string{"Scheduled job", "finished with status", "Finished at"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("raw ok message contains wrapper text %q: %q", forbidden, got)
		}
	}

	// Failure: still delivered, unmistakably a failure, with error and output.
	failed := &store.CronRun{
		Status:        "error",
		Error:         "script exited with code 3",
		OutputSummary: "partial output",
		FinishedAt:    &finished,
	}
	got = FormatRawDeliveryMessage(job, failed)
	for _, want := range []string{"⚠️ 工作失敗：move-notify", "script exited with code 3", "partial output"} {
		if !strings.Contains(got, want) {
			t.Fatalf("raw error message = %q, missing %q", got, want)
		}
	}
	if strings.Contains(got, "Scheduled job") {
		t.Fatalf("raw error message wrapped: %q", got)
	}

	// Failure without a name falls back to the job ID; empty output is omitted.
	anon := &store.CronRun{Status: "error", Error: "boom"}
	got = FormatRawDeliveryMessage(&store.CronJob{ID: "job-anon"}, anon)
	if !strings.Contains(got, "⚠️ 工作失敗：job-anon") || !strings.Contains(got, "boom") {
		t.Fatalf("anonymous failure message = %q", got)
	}
	if strings.Contains(got, "\n\n") {
		t.Fatalf("failure without output has an empty output block: %q", got)
	}

	// A successful run with no output has nothing to deliver.
	if got := FormatRawDeliveryMessage(job, &store.CronRun{Status: "ok"}); got != "" {
		t.Fatalf("empty raw ok message = %q, want empty", got)
	}
}

// TestSchedulerRawScriptDelivery pins the Hermes no_agent/script semantics:
// the stdout is delivered verbatim, trimmed, with no wrapper and no
// "Finished at", and the per-job flag survives the store round-trip.
func TestSchedulerRawScriptDelivery(t *testing.T) {
	cases := []struct {
		name string
		job  *store.CronJob
	}{
		{"script", &store.CronJob{Name: "script-raw", Script: "check-move"}},
		{"no_agent", &store.CronJob{Name: "no-agent-raw", NoAgent: true, Prompt: "check-move"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newTestStore(t)
			clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
			tc.job.ScheduleType = ScheduleTypeCron
			tc.job.ScheduleExpr = "0 9 * * *"
			tc.job.DeliveryPlatform = "discord"
			tc.job.DeliveryTarget = "chan-1"
			tc.job.DeliverRaw = rawBool(true)
			job := createRawJob(t, st, tc.job)

			capture := &deliveryCapture{}
			s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
				t.Error("script/no_agent job must not call the agent executor")
				return "", errors.New("unexpected agent call")
			}, capture.deliver, 0)
			s.NowFunc = clock.Now
			s.Logger = quietLogger()
			s.RunCommand = func(context.Context, *store.CronJob, string) (string, int, error) {
				return "first line\nsecond line\n", 0, nil
			}

			if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
				t.Fatalf("RunJobNow: %v", err)
			}
			messages, _, _ := capture.snapshot()
			if len(messages) != 1 {
				t.Fatalf("deliveries = %d, want 1", len(messages))
			}
			if got, want := messages[0].message, "first line\nsecond line"; got != want {
				t.Fatalf("raw script message = %q, want %q", got, want)
			}

			got, err := st.GetCronJob(context.Background(), job.ID)
			if err != nil {
				t.Fatalf("GetCronJob: %v", err)
			}
			if got.DeliverRaw == nil || !*got.DeliverRaw {
				t.Fatalf("deliver_raw did not round-trip: %v", got.DeliverRaw)
			}
		})
	}
}

func TestSchedulerRawAgentDelivery(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	job := createRawJob(t, st, &store.CronJob{
		Name: "agent-raw", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "summarize", DeliveryPlatform: "discord", DeliveryTarget: "chan-2",
		DeliverRaw: rawBool(true),
	})
	capture := &deliveryCapture{}
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		return "The final answer.", nil
	}, capture.deliver, 0)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	run, err := s.RunJobNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	if run.Status != "ok" {
		t.Fatalf("run status = %q", run.Status)
	}
	messages, _, _ := capture.snapshot()
	if len(messages) != 1 || messages[0].message != "The final answer." {
		t.Fatalf("raw agent delivery = %q, want the final reply verbatim", messages)
	}
}

func TestSchedulerRawFailureDelivery(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	job := createRawJob(t, st, &store.CronJob{
		Name: "nightly-sync", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "sync", DeliveryPlatform: "whatsapp", DeliveryTarget: "chat-3",
		DeliverRaw: rawBool(true),
	})
	capture := &deliveryCapture{}
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		return "retrieved 3 rows", errors.New("database is locked")
	}, capture.deliver, 0)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	run, err := s.RunJobNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	if run.Status != "error" {
		t.Fatalf("run status = %q, want error", run.Status)
	}
	messages, _, _ := capture.snapshot()
	if len(messages) != 1 {
		t.Fatalf("failure deliveries = %d, want 1 (failures are still delivered)", len(messages))
	}
	got := messages[0].message
	for _, want := range []string{"⚠️ 工作失敗：nightly-sync", "database is locked", "retrieved 3 rows"} {
		if !strings.Contains(got, want) {
			t.Fatalf("raw failure message = %q, missing %q", got, want)
		}
	}
}

// TestSchedulerRawMediaDelivery pins that PR3's MEDIA: attachments keep
// working in raw mode: the stripped text is delivered verbatim first, then the
// files.
func TestSchedulerRawMediaDelivery(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	mediaPath := filepath.Join(t.TempDir(), "chart.png")
	if err := os.WriteFile(mediaPath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write media fixture: %v", err)
	}
	job := createRawJob(t, st, &store.CronJob{
		Name: "chart", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "make the chart", DeliveryPlatform: "discord", DeliveryTarget: "chan-4",
		DeliverRaw: rawBool(true), DeliverAttachments: true,
	})
	capture := &deliveryCapture{}
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		return "chart attached\nMEDIA:" + mediaPath + "\n", nil
	}, capture.deliver, 0)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()
	s.DeliverFiles = capture.deliverFiles

	run, err := s.RunJobNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	if run.Status != "ok" {
		t.Fatalf("run status = %q", run.Status)
	}
	messages, files, order := capture.snapshot()
	if len(messages) != 1 || messages[0].message != "chart attached" {
		t.Fatalf("raw media text = %q, want the reply without the MEDIA line", messages)
	}
	if strings.Contains(messages[0].message, "MEDIA:") {
		t.Fatalf("raw media text still carries the directive: %q", messages[0].message)
	}
	if len(files) != 1 || len(files[0].files) != 1 || files[0].files[0] != mediaPath {
		t.Fatalf("raw media files = %+v, want [%s]", files, mediaPath)
	}
	if files[0].message != "chart attached" {
		t.Fatalf("file caption = %q, want the delivered text", files[0].message)
	}
	if len(order) != 2 || order[0] != "text" || order[1] != "files" {
		t.Fatalf("delivery order = %v, want text then files", order)
	}
}

// TestSchedulerRawMediaOnlySendsFiles covers a raw agent reply that is only
// MEDIA: lines: there is no text to send, but the attachments must still go
// out (with an empty caption) instead of being lost with the skipped text.
func TestSchedulerRawMediaOnlySendsFiles(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	mediaPath := filepath.Join(t.TempDir(), "only.png")
	if err := os.WriteFile(mediaPath, []byte("png"), 0o600); err != nil {
		t.Fatalf("write media fixture: %v", err)
	}
	job := createRawJob(t, st, &store.CronJob{
		Name: "media-only", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "make it", DeliveryPlatform: "discord", DeliveryTarget: "chan-5",
		DeliverRaw: rawBool(true), DeliverAttachments: true,
	})
	capture := &deliveryCapture{}
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		return "MEDIA:" + mediaPath, nil
	}, capture.deliver, 0)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()
	s.DeliverFiles = capture.deliverFiles

	if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	messages, files, order := capture.snapshot()
	if len(messages) != 0 {
		t.Fatalf("empty raw text still delivered: %q", messages)
	}
	if len(files) != 1 || files[0].message != "" || len(files[0].files) != 1 {
		t.Fatalf("media-only delivery = %+v, want one file with an empty caption", files)
	}
	if len(order) != 1 || order[0] != "files" {
		t.Fatalf("delivery order = %v, want files only", order)
	}
}

// TestSchedulerWrappedDeliveryUnchanged is the regression guard: a job that
// never opted into raw delivery keeps the historical wrapper, status line and
// timestamp.
func TestSchedulerWrappedDeliveryUnchanged(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	job := createRawJob(t, st, &store.CronJob{
		Name: "wrapped", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "p", DeliveryPlatform: "discord", DeliveryTarget: "chan-6",
	})
	capture := &deliveryCapture{}
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		return "body text", nil
	}, capture.deliver, 0)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()

	if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	messages, _, _ := capture.snapshot()
	if len(messages) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(messages))
	}
	got := messages[0].message
	for _, want := range []string{`Scheduled job "wrapped" finished with status ok.`, "Finished at", "body text"} {
		if !strings.Contains(got, want) {
			t.Fatalf("wrapped message = %q, missing %q", got, want)
		}
	}
	if strings.Contains(got, "⚠️") {
		t.Fatalf("wrapped success carries the failure notice: %q", got)
	}
}

// TestSchedulerDeliverRawTriState pins the inheritance rules: an unset job
// follows the scheduler default (cron.deliver_raw), while an explicit false
// keeps wrapped delivery even when the default is raw.
func TestSchedulerDeliverRawTriState(t *testing.T) {
	st := newTestStore(t)
	clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
	inherited := createRawJob(t, st, &store.CronJob{
		Name: "inherited", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "p", DeliveryPlatform: "discord", DeliveryTarget: "chan-inherit",
	})
	explicitWrapped := createRawJob(t, st, &store.CronJob{
		Name: "explicit-wrapped", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
		Prompt: "p", DeliveryPlatform: "discord", DeliveryTarget: "chan-explicit",
		DeliverRaw: rawBool(false),
	})
	capture := &deliveryCapture{}
	s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
		return "out", nil
	}, capture.deliver, 0)
	s.NowFunc = clock.Now
	s.Logger = quietLogger()
	s.DefaultDeliverRaw = true

	for _, job := range []*store.CronJob{inherited, explicitWrapped} {
		if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
			t.Fatalf("RunJobNow(%s): %v", job.Name, err)
		}
	}
	messages, _, _ := capture.snapshot()
	if len(messages) != 2 {
		t.Fatalf("deliveries = %d, want 2", len(messages))
	}
	byTarget := map[string]string{}
	for _, m := range messages {
		byTarget[m.target] = m.message
	}
	if got := byTarget["chan-inherit"]; got != "out" {
		t.Fatalf("job without deliver_raw under default true = %q, want raw %q", got, "out")
	}
	if got := byTarget["chan-explicit"]; !strings.Contains(got, "Scheduled job") {
		t.Fatalf("explicit deliver_raw=false under default true = %q, want wrapped", got)
	}
}

// TestSchedulerRawOutputLimit pins the larger raw cap and its configurability:
// raw runs are not cut at the 4000-rune wrapped limit, still have a bound, and
// custom caps apply.
func TestSchedulerRawOutputLimit(t *testing.T) {
	longOutput := strings.Repeat("x", 5000)

	t.Run("raw default cap", func(t *testing.T) {
		st := newTestStore(t)
		clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
		job := createRawJob(t, st, &store.CronJob{
			Name: "long-raw", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
			Prompt: "p", DeliveryPlatform: "discord", DeliveryTarget: "chan-7",
			DeliverRaw: rawBool(true),
		})
		capture := &deliveryCapture{}
		s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
			return longOutput, nil
		}, capture.deliver, 0)
		s.NowFunc = clock.Now
		s.Logger = quietLogger()

		if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
			t.Fatalf("RunJobNow: %v", err)
		}
		messages, _, _ := capture.snapshot()
		if len(messages) != 1 {
			t.Fatalf("deliveries = %d, want 1", len(messages))
		}
		if got := messages[0].message; got != longOutput {
			t.Fatalf("raw output was truncated: %d runes, want %d", utf8.RuneCountInString(got), len(longOutput))
		}
	})

	t.Run("wrapped cap unchanged", func(t *testing.T) {
		st := newTestStore(t)
		clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
		job := createRawJob(t, st, &store.CronJob{
			Name: "long-wrapped", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
			Prompt: "p",
		})
		s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
			return longOutput, nil
		}, nil, 0)
		s.NowFunc = clock.Now
		s.Logger = quietLogger()

		run, err := s.RunJobNow(context.Background(), job.ID)
		if err != nil {
			t.Fatalf("RunJobNow: %v", err)
		}
		if got := utf8.RuneCountInString(run.OutputSummary); got != DefaultOutputSummaryLimit {
			t.Fatalf("wrapped summary = %d runes, want %d", got, DefaultOutputSummaryLimit)
		}
		if !strings.HasSuffix(run.OutputSummary, "…") {
			t.Fatalf("wrapped summary is not marked truncated: %q", run.OutputSummary[len(run.OutputSummary)-3:])
		}
	})

	t.Run("raw default cap is 20000", func(t *testing.T) {
		// Pin the documented bound itself, not just "larger than wrapped": an
		// unset RawOutputLimit must fall back to exactly 20000 runes.
		if DefaultRawOutputLimit != 20000 {
			t.Fatalf("DefaultRawOutputLimit = %d, want the documented 20000", DefaultRawOutputLimit)
		}
		st := newTestStore(t)
		clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
		job := createRawJob(t, st, &store.CronJob{
			Name: "overlong-raw", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
			Prompt: "p", DeliveryPlatform: "discord", DeliveryTarget: "chan-overlong",
			DeliverRaw: rawBool(true),
		})
		capture := &deliveryCapture{}
		overlong := strings.Repeat("z", DefaultRawOutputLimit+3000)
		s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
			return overlong, nil
		}, capture.deliver, 0)
		s.NowFunc = clock.Now
		s.Logger = quietLogger()

		if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
			t.Fatalf("RunJobNow: %v", err)
		}
		messages, _, _ := capture.snapshot()
		if len(messages) != 1 {
			t.Fatalf("deliveries = %d, want 1", len(messages))
		}
		got := messages[0].message
		if n := utf8.RuneCountInString(got); n != DefaultRawOutputLimit {
			t.Fatalf("overlong raw output delivered %d runes, want the %d-rune cap", n, DefaultRawOutputLimit)
		}
		if !strings.HasSuffix(got, "…") {
			t.Fatalf("overlong raw output is not marked truncated: %q", got[len(got)-3:])
		}
	})

	t.Run("custom raw cap", func(t *testing.T) {
		st := newTestStore(t)
		clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
		job := createRawJob(t, st, &store.CronJob{
			Name: "short-raw", ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
			Prompt: "p", DeliveryPlatform: "discord", DeliveryTarget: "chan-8",
			DeliverRaw: rawBool(true),
		})
		capture := &deliveryCapture{}
		s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
			return strings.Repeat("y", 150), nil
		}, capture.deliver, 0)
		s.NowFunc = clock.Now
		s.Logger = quietLogger()
		s.RawOutputLimit = 100

		if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
			t.Fatalf("RunJobNow: %v", err)
		}
		messages, _, _ := capture.snapshot()
		if len(messages) != 1 {
			t.Fatalf("deliveries = %d, want 1", len(messages))
		}
		got := messages[0].message
		if n := utf8.RuneCountInString(got); n != 100 {
			t.Fatalf("custom raw cap delivered %d runes, want 100", n)
		}
		if !strings.HasSuffix(got, "…") {
			t.Fatalf("custom raw cap is not marked truncated: %q", got[len(got)-3:])
		}
	})
}

// TestSchedulerRawSilentStaysSilent pins that an empty or [SILENT] script
// result is still not delivered in raw mode.
func TestSchedulerRawSilentStaysSilent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output string
	}{
		{"silent token", "[SILENT]"},
		{"empty", "   \n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTestStore(t)
			clock := newTestClock(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC))
			job := createRawJob(t, st, &store.CronJob{
				Name: tc.name, ScheduleType: ScheduleTypeCron, ScheduleExpr: "0 9 * * *",
				Script: "check", DeliveryPlatform: "discord", DeliveryTarget: "chan-9",
				DeliverRaw: rawBool(true),
			})
			capture := &deliveryCapture{}
			s := NewScheduler(st, func(context.Context, *store.CronJob) (string, error) {
				return "", errors.New("unexpected agent call")
			}, capture.deliver, 0)
			s.NowFunc = clock.Now
			s.Logger = quietLogger()
			s.RunCommand = func(context.Context, *store.CronJob, string) (string, int, error) {
				return tc.output, 0, nil
			}

			if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
				t.Fatalf("RunJobNow: %v", err)
			}
			if messages, _, _ := capture.snapshot(); len(messages) != 0 {
				t.Fatalf("silent raw run delivered %q", messages)
			}
		})
	}
}

// Compile-time guard that the fixture satisfies the scheduler callback types.
var _ DeliverFilesFunc = (&deliveryCapture{}).deliverFiles
