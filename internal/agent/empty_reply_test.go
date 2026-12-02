package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// emptyReply is a scripted reply with no text and no tool calls.
func emptyReply() func(llm.ChatRequest) *llm.CompletionResponse {
	return func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{}
	}
}

// TestEmptyReplyRetriesOnceWithReasoningOff pins parity with the compressor:
// a reply with no text and no tool calls is retried once with reasoning
// explicitly off and a larger output budget before it fails the turn.
func TestEmptyReplyRetriesOnceWithReasoningOff(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		emptyReply(),
		textReply("recovered"),
	}}
	runner := h.newRunner(provider, nil)

	var notices []string
	result, err := runner.RunTurn(context.Background(), "go", func(ev Event) {
		if ev.Type == EventNotice {
			notices = append(notices, ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if result.FinalText != "recovered" {
		t.Fatalf("final text = %q, want the retried answer", result.FinalText)
	}
	if got := provider.requestCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (original + one empty-reply retry)", got)
	}
	provider.mu.Lock()
	first := provider.requests[0]
	second := provider.requests[1]
	provider.mu.Unlock()
	if second.ReasoningEffort != "off" {
		t.Fatalf("retry reasoning effort = %q, want off", second.ReasoningEffort)
	}
	if first.ReasoningEffort == "off" {
		t.Fatalf("the original request already had reasoning off")
	}
	if second.MaxTokens <= first.MaxTokens {
		t.Fatalf("retry max_tokens = %d, want more than the original %d", second.MaxTokens, first.MaxTokens)
	}
	found := false
	for _, notice := range notices {
		if strings.Contains(notice, "empty reply") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no empty-reply notice: %v", notices)
	}
}

// TestEmptyReplyTwiceFailsTheTurn pins that a second empty reply is surfaced
// as a turn error with a diagnosis, not a silent "done".
func TestEmptyReplyTwiceFailsTheTurn(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		emptyReply(),
		emptyReply(),
	}}
	runner := h.newRunner(provider, nil)

	_, err := runner.RunTurn(context.Background(), "go", nil)
	if err == nil {
		t.Fatal("RunTurn succeeded after two empty replies")
	}
	if !strings.Contains(err.Error(), "empty reply") {
		t.Fatalf("error = %v", err)
	}
	if got := provider.requestCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (no more retries than one)", got)
	}
}

// TestEmptyReplyWithToolCallsIsNotRetried pins the boundary: an empty text
// with tool calls is a normal tool round, not an empty reply.
func TestEmptyReplyWithToolCallsIsNotRetried(t *testing.T) {
	h := newHarness(t)
	saw := new(atomic.Int32)
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: saw})
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{ToolCalls: []llm.ToolCall{toolCall("c1", "echo", `{"value":"x"}`)}}
		},
		textReply("done"),
	}}
	runner := h.newRunner(provider, reg)

	result, err := runner.RunTurn(context.Background(), "go", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if result.FinalText != "done" {
		t.Fatalf("final text = %q", result.FinalText)
	}
	if got := provider.requestCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (tool round + answer, no empty retry)", got)
	}
}
