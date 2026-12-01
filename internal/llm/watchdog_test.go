package llm

import (
	"context"
	"strings"
	"testing"
	"time"
)

// watchdogStubProvider streams a scripted sequence, honoring ctx cancellation.
type watchdogStubProvider struct {
	events []StreamEvent
	gap    time.Duration
}

func (p *watchdogStubProvider) Name() string { return "watchdog-stub" }

func (p *watchdogStubProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	ch := make(chan StreamEvent)
	go func() {
		defer close(ch)
		for _, ev := range p.events {
			if p.gap > 0 {
				time.Sleep(p.gap)
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
		if len(p.events) == 0 {
			<-ctx.Done()
		}
	}()
	return ch, nil
}

// TestCollectIdleTimeoutAbortsStalledStream pins P2-18: a Collect call with an
// idle timeout must return an idle error instead of hanging on a provider that
// never emits.
func TestCollectIdleTimeoutAbortsStalledStream(t *testing.T) {
	ctx := context.Background()
	type result struct {
		resp *CompletionResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := Collect(ctx, &watchdogStubProvider{}, ChatRequest{IdleTimeout: 40 * time.Millisecond}, nil)
		done <- result{resp, err}
	}()

	select {
	case got := <-done:
		if got.err == nil {
			t.Fatalf("Collect returned %+v, want an idle error", got.resp)
		}
		if !strings.Contains(got.err.Error(), "stream idle") {
			t.Fatalf("error = %v, want a stream-idle error", got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Collect hung on a stalled stream despite the idle timeout")
	}
}

// TestCollectIdleTimeoutResetsPerEvent verifies the watchdog is an idle timer,
// not an overall deadline: a stream that keeps emitting may run longer than
// the timeout and still complete.
func TestCollectIdleTimeoutResetsPerEvent(t *testing.T) {
	provider := &watchdogStubProvider{
		gap: 20 * time.Millisecond,
		events: []StreamEvent{
			{Type: EventTextDelta, Text: "a"},
			{Type: EventTextDelta, Text: "b"},
			{Type: EventTextDelta, Text: "c"},
			{Type: EventTextDelta, Text: "d"},
			{Type: EventTextDelta, Text: "e"},
			{Type: EventDone, FinishReason: "stop"},
		},
	}
	resp, err := Collect(context.Background(), provider, ChatRequest{IdleTimeout: 60 * time.Millisecond}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "abcde" {
		t.Fatalf("content = %q, want abcde", resp.Content)
	}
}

// TestCollectWithoutIdleTimeoutKeepsWorking verifies the zero value preserves
// the old behavior: no watchdog is installed.
func TestCollectWithoutIdleTimeoutKeepsWorking(t *testing.T) {
	provider := &watchdogStubProvider{events: []StreamEvent{
		{Type: EventTextDelta, Text: "ok"},
		{Type: EventDone, FinishReason: "stop"},
	}}
	resp, err := Collect(context.Background(), provider, ChatRequest{}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "ok" {
		t.Fatalf("content = %q", resp.Content)
	}
}
