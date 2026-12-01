package agent

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// lengthReply scripts a response truncated at the output token limit.
func lengthReply(content string, calls ...llm.ToolCall) func(llm.ChatRequest) *llm.CompletionResponse {
	return func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{
			Content:      content,
			ToolCalls:    calls,
			FinishReason: "length",
			Usage:        llm.Usage{InputTokens: 10, OutputTokens: 8},
		}
	}
}

// toolCallsReply scripts a complete tool-call response.
func toolCallsReply(content string, calls ...llm.ToolCall) func(llm.ChatRequest) *llm.CompletionResponse {
	return func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{
			Content:      content,
			ToolCalls:    calls,
			FinishReason: "tool_calls",
			Usage:        llm.Usage{InputTokens: 10, OutputTokens: 8},
		}
	}
}

// TestTruncatedTextAnswerIsContinued pins the length-truncation contract for
// plain text: the agent asks the model to continue, and the transcript stores
// one combined assistant message.
func TestTruncatedTextAnswerIsContinued(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		lengthReply("The answer is "),
		textReply("42."),
	}}
	runner := h.newRunner(provider, tools.NewRegistry())

	res, err := runner.RunTurn(context.Background(), "what is the answer?", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.FinalText != "The answer is 42." {
		t.Fatalf("final text = %q, want the combined answer", res.FinalText)
	}
	if got := provider.requestCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (original + continuation)", got)
	}

	req := provider.lastRequest(t)
	last := req.Messages[len(req.Messages)-1]
	if last.Role != llm.RoleUser || !strings.Contains(last.Content, "cut off") {
		t.Fatalf("continuation request missing its instruction: %+v", req.Messages[len(req.Messages)-2:])
	}
	first := provider.requests[0]
	if req.MaxTokens <= first.MaxTokens {
		t.Fatalf("continuation max_tokens = %d, want > %d", req.MaxTokens, first.MaxTokens)
	}

	// One assistant row with the combined text; the continuation instruction
	// is never persisted.
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	assistants := 0
	for _, m := range msgs {
		if m.Role == "assistant" {
			assistants++
			if m.Content != "The answer is 42." {
				t.Fatalf("stored assistant content = %q", m.Content)
			}
		}
		if strings.Contains(m.Content, "cut off") {
			t.Fatalf("continuation instruction leaked into the transcript: %q", m.Content)
		}
	}
	if assistants != 1 {
		t.Fatalf("assistant rows = %d, want 1", assistants)
	}
}

// TestTruncatedToolCallIsNotExecutedAndRetried pins the tool-call truncation
// contract: a partial call (even with valid JSON) is never executed; the
// request is retried with a larger output budget.
func TestTruncatedToolCallIsNotExecutedAndRetried(t *testing.T) {
	h := newHarness(t)
	var saw atomic.Int32
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: &saw})

	call := toolCall("c1", "echo", `{"value":"hi"}`)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		lengthReply("", call),    // cut off mid tool-call
		toolCallsReply("", call), // complete after the budget bump
		textReply("finished"),
	}}
	runner := h.newRunner(provider, reg)

	res, err := runner.RunTurn(context.Background(), "use the tool", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if got := saw.Load(); got != 1 {
		t.Fatalf("tool executed %d times, want exactly 1 (after the complete retry)", got)
	}
	if res.FinalText != "finished" {
		t.Fatalf("final text = %q", res.FinalText)
	}
	requests := provider.requests
	if len(requests) != 3 {
		t.Fatalf("provider calls = %d, want 3", len(requests))
	}
	if requests[1].MaxTokens <= requests[0].MaxTokens {
		t.Fatalf("retry max_tokens = %d, want > %d", requests[1].MaxTokens, requests[0].MaxTokens)
	}
	// The truncated round must not be persisted: exactly one assistant row
	// carries tool calls.
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	withCalls := 0
	for _, m := range msgs {
		if m.Role == "assistant" && strings.TrimSpace(m.ToolCallsJSON) != "" && m.ToolCallsJSON != "null" {
			withCalls++
		}
	}
	if withCalls != 1 {
		t.Fatalf("assistant rows with tool calls = %d, want 1", withCalls)
	}
}

// TestTruncatedToolCallExhaustionFails: when every retry is still truncated,
// the turn fails loudly and no tool ran.
func TestTruncatedToolCallExhaustionFails(t *testing.T) {
	h := newHarness(t)
	var saw atomic.Int32
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: &saw})

	call := toolCall("c1", "echo", `{"value":"hi"}`)
	var replies []func(llm.ChatRequest) *llm.CompletionResponse
	for i := 0; i < 1+maxTruncatedToolRetries; i++ {
		replies = append(replies, lengthReply("", call))
	}
	provider := &mockProvider{replies: replies}
	runner := h.newRunner(provider, reg)

	_, err := runner.RunTurn(context.Background(), "use the tool", nil)
	if err == nil || !strings.Contains(err.Error(), "token limit") {
		t.Fatalf("err = %v, want a truncation error", err)
	}
	if got := saw.Load(); got != 0 {
		t.Fatalf("partial tool calls were executed %d times", got)
	}
	if got := provider.requestCount(); got != 1+maxTruncatedToolRetries {
		t.Fatalf("provider calls = %d, want %d", got, 1+maxTruncatedToolRetries)
	}
}

// TestContextOverflowForcesCompressionAndRetries pins the overflow recovery:
// a context_length_exceeded rejection triggers a forced compression and the
// same turn is retried with the compressed history.
func TestContextOverflowForcesCompressionAndRetries(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	provider := &mockProvider{
		errs: map[int]error{
			0: &llm.HTTPStatusError{
				StatusCode: 400,
				Body:       `{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 128000 tokens"}}`,
			},
		},
		replies: []func(llm.ChatRequest) *llm.CompletionResponse{
			nil, // call 0 fails above
			textReply("## Decisions\n- earlier work summarized\n\n## Files Modified\n- None\n\n## Open Tasks\n- None\n\n## Key Context\n- None"),
			textReply("recovered after compression"),
		},
	}
	runner := h.newRunner(provider, tools.NewRegistry())

	// Seed enough history for a compression span to exist. The runner keeps
	// the last ProtectLastN messages verbatim.
	for i := 0; i < 10; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if err := h.store.AppendMessage(ctx, &store.Message{
			SessionID: runner.SessionID(),
			Role:      role,
			Content:   fmt.Sprintf("seed message %d with some words to make the history non-trivial", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	runner.cfg.Config.Compression.ProtectLastN = 2

	res, err := runner.RunTurn(ctx, "continue the work", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.FinalText != "recovered after compression" {
		t.Fatalf("final text = %q", res.FinalText)
	}
	if !res.Compressed {
		t.Fatal("overflow recovery did not report a compression")
	}
	if got := provider.requestCount(); got != 3 {
		t.Fatalf("provider calls = %d, want 3 (overflow, summary, retry)", got)
	}
	// The retried request carries the compressed history, not the original.
	requests := provider.requests
	if len(requests[2].Messages) >= len(requests[0].Messages) {
		t.Fatalf("retried request has %d messages, original had %d; compression did not shrink the prompt",
			len(requests[2].Messages), len(requests[0].Messages))
	}
}

// TestOverflowWithoutCompressibleHistoryFails: with nothing to compress, the
// original overflow error surfaces instead of looping.
func TestOverflowWithoutCompressibleHistoryFails(t *testing.T) {
	h := newHarness(t)
	overflow := &llm.HTTPStatusError{StatusCode: 400, Body: `prompt is too long: 210000 tokens > 200000 maximum`}
	provider := &mockProvider{
		errs:    map[int]error{0: overflow, 1: overflow, 2: overflow, 3: overflow},
		replies: []func(llm.ChatRequest) *llm.CompletionResponse{nil, nil, nil, nil},
	}
	runner := h.newRunner(provider, tools.NewRegistry())
	_, err := runner.RunTurn(context.Background(), "short question", nil)
	if err == nil {
		t.Fatal("expected the overflow error to surface")
	}
	if provider.requestCount() > 1+maxOverflowCompressions {
		t.Fatalf("provider calls = %d, overflow retry loop not bounded", provider.requestCount())
	}
}
