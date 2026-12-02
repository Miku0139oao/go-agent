package cron

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// mediaFixture builds an agent job that opted into attachment delivery plus a
// scheduler whose executor returns output verbatim.
func mediaFixture(t *testing.T, output string, mutate func(*store.CronJob)) (*Scheduler, *store.CronJob, *[]string, *[]string) {
	t.Helper()
	st := newTestStore(t)
	job := newGateJob(t, st, func(j *store.CronJob) {
		j.DeliveryPlatform = "discord"
		j.DeliveryTarget = "chan-media"
		j.DeliverAttachments = true
		if mutate != nil {
			mutate(j)
		}
	})
	var texts, files []string
	s := newGateScheduler(st, func(_ context.Context, _ *store.CronJob) (string, error) {
		return output, nil
	}, func(_ context.Context, _, _, message string) error {
		texts = append(texts, message)
		return nil
	})
	s.DeliverFiles = func(_ context.Context, platform, target, message string, paths []string) error {
		files = append(files, platform+"/"+target)
		files = append(files, paths...)
		return nil
	}
	s.ResolveMediaPath = func(_ context.Context, _ *store.CronJob, path string) (string, error) {
		if strings.Contains(path, "denied") {
			return "", &notAllowedError{path}
		}
		return path, nil
	}
	return s, job, &texts, &files
}

type notAllowedError struct{ path string }

func (e *notAllowedError) Error() string { return "denied: " + e.path }

// TestRunJobDeliversMediaAttachments pins §12.2: an opted-in agent job's
// MEDIA: lines are stripped from the delivered text and the declared files
// arrive through DeliverFiles after the text.
func TestRunJobDeliversMediaAttachments(t *testing.T) {
	s, job, texts, files := mediaFixture(t,
		"report\nMEDIA:/work/a.png\nMEDIA:/work/b.pdf", nil)
	run, err := s.RunJobNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	if run.Status != "ok" {
		t.Fatalf("status = %q (%+v)", run.Status, run)
	}
	if len(*texts) != 1 || strings.Contains((*texts)[0], "MEDIA:") {
		t.Fatalf("delivered text = %q", *texts)
	}
	if strings.Contains(run.OutputSummary, "MEDIA:") {
		t.Fatalf("stored summary still carries the directive: %q", run.OutputSummary)
	}
	want := []string{"discord/chan-media", "/work/a.png", "/work/b.pdf"}
	if len(*files) != len(want) {
		t.Fatalf("DeliverFiles calls = %v, want %v", *files, want)
	}
	for i, w := range want {
		if (*files)[i] != w {
			t.Fatalf("DeliverFiles[%d] = %q, want %q", i, (*files)[i], w)
		}
	}
}

// TestRunJobSkipsAttachmentsWithoutOptIn pins the per-job opt-in: without
// DeliverAttachments the directive lines stay literal output and nothing is
// sent as a file.
func TestRunJobSkipsAttachmentsWithoutOptIn(t *testing.T) {
	s, job, texts, files := mediaFixture(t, "report\nMEDIA:/work/a.png", func(j *store.CronJob) {
		j.DeliverAttachments = false
	})
	run, err := s.RunJobNow(context.Background(), job.ID)
	if err != nil || run.Status != "ok" {
		t.Fatalf("RunJobNow = %+v, %v", run, err)
	}
	if len(*texts) != 1 || !strings.Contains((*texts)[0], "MEDIA:/work/a.png") {
		t.Fatalf("delivered text = %q", *texts)
	}
	if len(*files) != 0 {
		t.Fatalf("DeliverFiles called for a job that did not opt in: %v", *files)
	}
}

// TestScriptJobsNeverDeliverMedia pins that script/no_agent stdout is never
// scanned: a script printing MEDIA: keeps it as text.
func TestScriptJobsNeverDeliverMedia(t *testing.T) {
	s, job, texts, files := mediaFixture(t, "script out\nMEDIA:/etc/passwd", func(j *store.CronJob) {
		j.Script = "print-report"
		j.DeliverAttachments = true
	})
	s.RunCommand = func(_ context.Context, _ *store.CronJob, _ string) (string, int, error) {
		return "script out\nMEDIA:/etc/passwd", 0, nil
	}
	run, err := s.RunJobNow(context.Background(), job.ID)
	if err != nil || run.Status != "ok" {
		t.Fatalf("RunJobNow = %+v, %v", run, err)
	}
	if len(*files) != 0 {
		t.Fatalf("script output produced attachments: %v", *files)
	}
	if len(*texts) != 1 || !strings.Contains((*texts)[0], "MEDIA:/etc/passwd") {
		t.Fatalf("delivered text = %q", *texts)
	}
}

// TestMediaDeliveryToleratesFailures pins the failure policy: a rejected path
// is skipped (not delivered), a nil DeliverFiles skips with a log, and a
// DeliverFiles error never changes the run status.
func TestMediaDeliveryToleratesFailures(t *testing.T) {
	s, job, _, files := mediaFixture(t, "report\nMEDIA:/work/denied.png\nMEDIA:/work/ok.png", nil)
	run, err := s.RunJobNow(context.Background(), job.ID)
	if err != nil || run.Status != "ok" {
		t.Fatalf("RunJobNow = %+v, %v", run, err)
	}
	if len(*files) != 2 || (*files)[1] != "/work/ok.png" {
		t.Fatalf("DeliverFiles got %v, want only the allowed file", *files)
	}

	s2, job2, texts, _ := mediaFixture(t, "report\nMEDIA:/work/a.png", nil)
	s2.DeliverFiles = nil
	run2, err := s2.RunJobNow(context.Background(), job2.ID)
	if err != nil || run2.Status != "ok" {
		t.Fatalf("RunJobNow without DeliverFiles = %+v, %v", run2, err)
	}
	if len(*texts) != 1 {
		t.Fatalf("text delivery changed: %v", *texts)
	}

	s3, job3, _, _ := mediaFixture(t, "report\nMEDIA:/work/a.png", nil)
	s3.DeliverFiles = func(context.Context, string, string, string, []string) error {
		return &notAllowedError{"delivery down"}
	}
	run3, err := s3.RunJobNow(context.Background(), job3.ID)
	if err != nil || run3.Status != "ok" {
		t.Fatalf("DeliverFiles error changed the run: %+v, %v", run3, err)
	}
}

// TestMediaDirectivesPromptHint pins the agent-side hint: opted-in jobs are
// told how to attach files; plain jobs are not.
func TestMediaDirectivesPromptHint(t *testing.T) {
	st := newTestStore(t)
	var prompts []string
	job := newGateJob(t, st, func(j *store.CronJob) {
		j.DeliveryPlatform = "discord"
		j.DeliveryTarget = "chan-1"
		j.DeliverAttachments = true
	})
	s := newGateScheduler(st, func(_ context.Context, j *store.CronJob) (string, error) {
		prompts = append(prompts, j.Prompt)
		return "done", nil
	}, nil)
	if _, err := s.RunJobNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0], "MEDIA:<absolute path>") {
		t.Fatalf("prompt hint missing: %q", prompts)
	}

	plain := newGateJob(t, st, func(j *store.CronJob) {
		j.DeliveryPlatform = "discord"
		j.DeliveryTarget = "chan-2"
	})
	prompts = nil
	if _, err := s.RunJobNow(context.Background(), plain.ID); err != nil {
		t.Fatalf("RunJobNow plain: %v", err)
	}
	if len(prompts) != 1 || strings.Contains(prompts[0], "MEDIA:") {
		t.Fatalf("plain job got the hint: %q", prompts)
	}
	_ = time.Now
}
