package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// waitJobStatus polls the chat session's subagent jobs until one matches the
// predicate.
func waitJobStatus(t *testing.T, f *routerFixture, sessionID string, done func(*store.SubagentJob) bool) *store.SubagentJob {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last []*store.SubagentJob
	for time.Now().Before(deadline) {
		jobs, err := f.store.ListSubagentJobs(context.Background(), sessionID, 50)
		if err == nil {
			last = jobs
			for _, job := range jobs {
				if done(job) {
					return job
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("subagent job did not reach the expected state; last seen: %+v", last)
	return nil
}

// blockingProviderFn makes the provider block on the first call until release
// closes (or ctx ends), signalling start when that first call is in flight.
func blockingProviderFn(release <-chan struct{}, started chan<- struct{}) func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
	var once sync.Once
	return func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		once.Do(func() {
			if started != nil {
				close(started)
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &llm.CompletionResponse{Content: "child done"}, nil
	}
}

// TestCommandBG pins the happy path: /bg starts an async job, replies with the
// job id, and the job row is scoped to the chat's session.
func TestCommandBG(t *testing.T) {
	f := newRouterFixture(t, echoTool{})

	sendMessage(t, f.router, f.adapter, "chat-bg", "user-1", "/bg write the report")
	reply := f.lastText()
	if !strings.Contains(reply, "Started background job ") {
		t.Fatalf("reply = %q", reply)
	}

	sess := f.sessionFor("chat-bg")
	job := waitJobStatus(t, f, sess.ID, func(job *store.SubagentJob) bool {
		return job.Status == store.SubagentCompleted || job.Status == store.SubagentFailed || job.Status == store.SubagentCancelled
	})
	if job.Goal != "write the report" {
		t.Fatalf("job goal = %q", job.Goal)
	}
	if job.Status != store.SubagentCompleted {
		t.Fatalf("job status = %q (err=%q)", job.Status, job.Error)
	}
	if !strings.Contains(reply, job.ID) {
		t.Fatalf("reply %q does not carry job id %q", reply, job.ID)
	}
}

// TestCommandBGErrors covers usage, the no-subagent reply, and the
// max_concurrent overflow path.
func TestCommandBGErrors(t *testing.T) {
	t.Run("usage", func(t *testing.T) {
		f := newRouterFixture(t, echoTool{})
		sendMessage(t, f.router, f.adapter, "chat-usage", "user-1", "/bg")
		if got := f.lastText(); !strings.Contains(got, "Usage: /bg") {
			t.Fatalf("reply = %q", got)
		}
	})

	t.Run("subagents disabled", func(t *testing.T) {
		f := newRouterFixture(t, echoTool{})
		f.cfg.Subagent.MaxDepth = 0
		sendMessage(t, f.router, f.adapter, "chat-nodepth", "user-1", "/bg write the report")
		if got := f.lastText(); !strings.Contains(got, "subagents are disabled") {
			t.Fatalf("reply = %q", got)
		}
	})

	t.Run("max concurrent overflow", func(t *testing.T) {
		f := newRouterFixture(t, echoTool{})
		f.cfg.Subagent.MaxConcurrent = 1
		release := make(chan struct{})
		started := make(chan struct{})
		f.provider.setFn(blockingProviderFn(release, started))

		sendMessage(t, f.router, f.adapter, "chat-overflow", "user-1", "/bg first job")
		if got := f.lastText(); !strings.Contains(got, "Started background job ") {
			t.Fatalf("first /bg reply = %q", got)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("first child never called the provider")
		}
		sendMessage(t, f.router, f.adapter, "chat-overflow", "user-1", "/bg second job")
		if got := f.lastText(); !strings.Contains(got, "already running") {
			t.Fatalf("overflow reply = %q", got)
		}
		close(release)
		sess := f.sessionFor("chat-overflow")
		waitJobStatus(t, f, sess.ID, func(job *store.SubagentJob) bool {
			return job.Status == store.SubagentCompleted
		})
	})
}

// TestCommandClearCancelsRunningBGJob pins the M5 path: /clear cancels a
// running /bg job even after /new retired the runner that owns it. The job
// row itself cascades away with the deleted session, so cancellation is
// proven through the child's context.
func TestCommandClearCancelsRunningBGJob(t *testing.T) {
	f := newRouterFixture(t, echoTool{})
	ctx := context.Background()
	release := make(chan struct{})
	started := make(chan struct{})
	providerCanceled := make(chan struct{})
	var startOnce, cancelOnce sync.Once
	f.provider.setFn(func(pctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-pctx.Done():
			cancelOnce.Do(func() { close(providerCanceled) })
			return nil, pctx.Err()
		}
		if err := pctx.Err(); err != nil {
			return nil, err
		}
		return &llm.CompletionResponse{Content: "child done"}, nil
	})

	sendMessage(t, f.router, f.adapter, "chat-clearbg", "user-1", "/bg long task")
	if got := f.lastText(); !strings.Contains(got, "Started background job ") {
		t.Fatalf("reply = %q", got)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("child never called the provider")
	}

	// A pending delivery for the same chat must be canceled too.
	if _, err := f.router.enqueueOutbox(ctx, store.OutboxEntry{
		IdemKey:  "final:clearbg",
		Platform: "discord",
		ChatID:   "chat-clearbg",
		Kind:     store.OutboxKindFinal,
		Body:     "stale answer",
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// /new retires the runner that owns the job; /clear must still cancel it.
	sendMessage(t, f.router, f.adapter, "chat-clearbg", "user-1", "/new")
	sendMessage(t, f.router, f.adapter, "chat-clearbg", "user-1", "/clear")
	sendMessage(t, f.router, f.adapter, "chat-clearbg", "user-1", "/clear confirm")

	reply := f.lastText()
	if !strings.Contains(reply, "Background jobs canceled: 1") {
		t.Fatalf("clear reply missing job count: %q", reply)
	}
	if !strings.Contains(reply, "Pending deliveries canceled: 1") {
		t.Fatalf("clear reply missing delivery count: %q", reply)
	}
	select {
	case <-providerCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the /bg child kept running after /clear")
	}
	close(release)

	rows, err := f.store.OutboxEntriesForChat(ctx, "discord", "chat-clearbg")
	if err != nil {
		t.Fatalf("OutboxEntriesForChat: %v", err)
	}
	if len(rows) != 1 || rows[0].Status != store.OutboxFailed || rows[0].Body != "" {
		t.Fatalf("outbox row = %+v", rows)
	}
}
