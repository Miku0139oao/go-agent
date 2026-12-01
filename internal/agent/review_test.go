package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// waitForProviderCalls blocks until the provider has recorded at least n
// requests or the deadline expires.
func waitForProviderCalls(t *testing.T, p *mockProvider, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.requestCount() >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("provider recorded %d calls, want at least %d", p.requestCount(), n)
}

func TestBackgroundReviewFlushQueuesWhileBusy(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	provider := &mockProvider{
		replies: []func(llm.ChatRequest) *llm.CompletionResponse{
			textReply("first pass done"),
			textReply("flush pass done"),
		},
		gate: func(call int) {
			if call == 0 {
				<-release
			}
		},
	}
	reviewer := NewBackgroundReviewer(BackgroundReviewerConfig{Provider: provider, Memory: h.mem})
	if reviewer == nil {
		t.Fatal("reviewer was not constructed")
	}

	// Occupy the reviewer, then queue a flush while it is busy.
	reviewer.Schedule(context.Background(), "turn excerpt one")
	waitForProviderCalls(t, provider, 1)
	reviewer.Schedule(context.Background(), "dropped while busy")
	reviewer.ScheduleFlush("span excerpt needle")
	close(release)
	reviewer.Wait()

	if got := provider.requestCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (busy Schedule dropped, flush queued)", got)
	}
	provider.mu.Lock()
	second := provider.requests[1]
	provider.mu.Unlock()
	if len(second.Messages) == 0 || !strings.Contains(second.Messages[0].Content, "span excerpt needle") {
		t.Fatalf("second review did not carry the queued flush snippet: %+v", second.Messages)
	}
}

func TestBackgroundReviewFlushStartsWhenIdle(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("NOOP"),
	}}
	reviewer := NewBackgroundReviewer(BackgroundReviewerConfig{Provider: provider, Memory: h.mem})
	if reviewer == nil {
		t.Fatal("reviewer was not constructed")
	}
	reviewer.ScheduleFlush("idle flush excerpt")
	reviewer.Wait()
	if got := provider.requestCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
	req := provider.lastRequest(t)
	if len(req.Messages) == 0 || !strings.Contains(req.Messages[0].Content, "idle flush excerpt") {
		t.Fatalf("flush snippet missing from review request: %+v", req.Messages)
	}
}

// TestBackgroundReviewerUnattendedGuards pins the unattended rules: memory
// adds apply, memory replace/remove are only staged proposals, and the
// reviewer cannot delete skills.
func TestBackgroundReviewerUnattendedGuards(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.manager.Create("deploy", "", "Deploy steps", "# Deploy\nRun it.", nil); err != nil {
		t.Fatalf("create skill: %v", err)
	}
	if _, err := h.mem.Add(memory.TargetMemory, "likes tea"); err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", llm.ToolCall{ID: "m1", Name: "memory", Arguments: `{"target":"memory","action":"add","content":"reviewer added fact"}`}),
		toolReply("", llm.ToolCall{ID: "m2", Name: "memory", Arguments: `{"target":"memory","action":"replace","old_text":"likes tea","content":"likes coffee"}`}),
		toolReply("", llm.ToolCall{ID: "s1", Name: "skill_manage", Arguments: `{"action":"delete","name":"deploy"}`}),
		textReply("done"),
	}}
	reviewer := NewBackgroundReviewer(BackgroundReviewerConfig{
		Provider:      provider,
		Memory:        h.mem,
		SkillsLoader:  h.skills,
		SkillsManager: h.manager,
	})
	if reviewer == nil {
		t.Fatal("reviewer was not constructed")
	}
	reviewer.Schedule(context.Background(), "turn excerpt")
	reviewer.Wait()

	// The add applied directly.
	content, _, err := h.mem.Read(memory.TargetMemory)
	if err != nil {
		t.Fatalf("read memory: %v", err)
	}
	if !strings.Contains(content, "reviewer added fact") {
		t.Fatalf("reviewer add not applied: %q", content)
	}
	// The replace is only staged.
	if strings.Contains(content, "likes coffee") || !strings.Contains(content, "likes tea") {
		t.Fatalf("reviewer replace applied without approval: %q", content)
	}
	ops, err := memory.ListPendingOperations(memory.PendingDir(h.mem.Dir()))
	if err != nil {
		t.Fatalf("ListPendingOperations: %v", err)
	}
	if len(ops) != 1 || ops[0].Action != memory.PendingReplace {
		t.Fatalf("pending ops = %+v, want one replace proposal", ops)
	}
	// The skill delete was refused: the skill still loads.
	if _, err := h.skills.View("deploy"); err != nil {
		t.Fatalf("skill was deleted by the reviewer: %v", err)
	}
	last := provider.lastRequest(t)
	foundRefusal, foundProposal := false, false
	for _, m := range last.Messages {
		if strings.Contains(m.Content, "may not delete skills") {
			foundRefusal = true
		}
		if strings.Contains(m.Content, "staged as a proposal") {
			foundProposal = true
		}
	}
	if !foundRefusal {
		t.Fatalf("delete refusal missing from reviewer tool results: %+v", last.Messages)
	}
	if !foundProposal {
		t.Fatalf("replace proposal notice missing from reviewer tool results: %+v", last.Messages)
	}
}

// TestRunnerReviewerUsesStagedMemoryWriter verifies the write-approval wiring:
// with ReviewMemory set, reviewer memory writes land in the pending directory
// and MEMORY.md stays untouched until the user approves.
func TestRunnerReviewerUsesStagedMemoryWriter(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", llm.ToolCall{ID: "t1", Name: "echo", Arguments: "{}"}),
		textReply("turn done"),
		toolReply("", llm.ToolCall{
			ID:        "call-1",
			Name:      "memory",
			Arguments: `{"target":"memory","action":"add","content":"durable staged fact"}`,
		}),
		textReply("saved"),
	}}
	registry := tools.NewRegistry()
	registry.Register(&echoTool{name: "echo", saw: &atomic.Int32{}})
	cfg := h.cfg(provider, registry)
	cfg.Config.Memory.BackgroundReview = true
	cfg.ReviewMemory = memory.NewStagedWriter(h.mem, memory.PendingDir(h.mem.Dir()))

	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = runner.ShutdownBackground(shutdownCtx)
	}()

	if _, err := runner.RunTurn(ctx, "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	runner.WaitBackground()

	content, _, err := h.mem.Read(memory.TargetMemory)
	if err != nil {
		t.Fatalf("read memory: %v", err)
	}
	if strings.Contains(content, "durable staged fact") {
		t.Fatalf("reviewer write reached MEMORY.md under write approval: %q", content)
	}
	ops, err := memory.ListPendingOperations(memory.PendingDir(h.mem.Dir()))
	if err != nil {
		t.Fatalf("ListPendingOperations: %v", err)
	}
	if len(ops) != 1 || ops[0].Action != memory.PendingAdd ||
		!strings.Contains(ops[0].Content, "durable staged fact") {
		t.Fatalf("pending ops = %+v", ops)
	}
}
