package llm

import (
	"context"
	"errors"
	"testing"
)

// TestCollectReturnsPartialOnCancel pins the redirect contract: cancelling the
// request context mid-stream returns the text accumulated so far together with
// the context error, and never any partial tool calls.
func TestCollectReturnsPartialOnCancel(t *testing.T) {
	started := make(chan struct{})
	p := newFakeProvider("partial", func(ctx context.Context, _ ChatRequest) (<-chan StreamEvent, error) {
		ch := make(chan StreamEvent)
		go func() {
			defer close(ch)
			ch <- StreamEvent{Type: EventTextDelta, Text: "partial "}
			ch <- StreamEvent{Type: EventToolCallDelta, ToolCall: &ToolCall{ID: "call-1", Name: "read_file"}}
			close(started)
			<-ctx.Done()
		}()
		return ch, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()

	resp, err := Collect(ctx, p, ChatRequest{Model: "m"}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if resp == nil {
		t.Fatal("Collect returned a nil response on cancel; the partial text is lost")
	}
	if resp.Content != "partial " {
		t.Fatalf("partial content = %q", resp.Content)
	}
	if len(resp.ToolCalls) != 0 {
		t.Fatalf("partial tool calls leaked: %+v", resp.ToolCalls)
	}
}

// TestCollectReturnsPartialOnStreamError pins the same contract for an in-band
// stream error: the text received before the failure is kept.
func TestCollectReturnsPartialOnStreamError(t *testing.T) {
	streamErr := errors.New("stream died")
	p := newFakeProvider("partial", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return eventStream(
			StreamEvent{Type: EventTextDelta, Text: "half an answer"},
			StreamEvent{Type: EventError, Err: streamErr},
		), nil
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if !errors.Is(err, streamErr) {
		t.Fatalf("err = %v", err)
	}
	if resp == nil || resp.Content != "half an answer" {
		t.Fatalf("resp = %+v", resp)
	}
}

// TestCollectSetupErrorStaysNil pins that a provider that fails before
// streaming still returns no response; there is nothing partial to keep.
func TestCollectSetupErrorStaysNil(t *testing.T) {
	setupErr := errors.New("missing credentials")
	p := newFakeProvider("partial", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, setupErr
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if !errors.Is(err, setupErr) {
		t.Fatalf("err = %v", err)
	}
	if resp != nil {
		t.Fatalf("resp = %+v, want nil for a setup failure", resp)
	}
}
