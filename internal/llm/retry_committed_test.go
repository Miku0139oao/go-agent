package llm

import (
	"context"
	"net/http"
	"testing"
)

// TestThinkingAndUsageDoNotCommitTheStream pins the narrowed commit rule: a
// stream that failed after forwarding only thinking and usage events showed
// the user no answer, so the pool may still rotate to another credential
// instead of surfacing the failure.
func TestThinkingAndUsageDoNotCommitTheStream(t *testing.T) {
	keyA := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return eventStream(
			StreamEvent{Type: EventThinkingDelta, Text: "pondering"},
			StreamEvent{Type: EventUsage, Usage: &Usage{InputTokens: 3}},
			// A rate limit cools the key, so the pool rotates to KEY_B — but
			// only because thinking/usage output did not commit the stream.
			StreamEvent{Type: EventError, Err: statusErr(http.StatusTooManyRequests)},
		), nil
	})
	keyB := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("answer"), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("KEY_A", keyA),
			poolCredential("KEY_B", keyB),
		},
		Policy: RetryPolicy{MaxRetries: 2, Sleep: noSleep, Jitter: noJitter},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "answer" {
		t.Fatalf("content = %q, want the rotated answer", resp.Content)
	}
	if a, b := keyA.calls.Load(), keyB.calls.Load(); a != 1 || b != 1 {
		t.Fatalf("calls a=%d b=%d, want one each (rotation after non-answer output)", a, b)
	}
}

// TestThinkingOnlyFailureFallsBack pins the same rule on the fallback chain:
// thinking output alone does not block a fallback target from serving.
func TestThinkingOnlyFailureFallsBack(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return eventStream(
			StreamEvent{Type: EventThinkingDelta, Text: "pondering"},
			StreamEvent{Type: EventError, Err: statusErr(http.StatusServiceUnavailable)},
		), nil
	})
	backup := newFakeProvider("backup", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("fallback answer"), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Primary: primary,
		Fallbacks: []FallbackTarget{
			{Provider: backup, Reasons: DefaultFallbackReasons()},
		},
		Policy: RetryPolicy{MaxRetries: 1, Sleep: noSleep, Jitter: noJitter},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "fallback answer" {
		t.Fatalf("content = %q", resp.Content)
	}
	if backup.calls.Load() != 1 {
		t.Fatalf("backup calls = %d, want 1", backup.calls.Load())
	}
}
