package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"go-agent/internal/llm"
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
