package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// TestReasoningReplayedAcrossToolRounds pins the OpenAI-wire reasoning replay:
// the reasoning text streamed on a tool-call round must ride on that assistant
// message in the next request of the same turn. Thinking-mode models behind
// OpenAI-compatible endpoints can reject the replayed turn without it.
func TestReasoningReplayedAcrossToolRounds(t *testing.T) {
	h := newHarness(t)
	var saw atomic.Int32
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: &saw})

	call := toolCall("c1", "echo", `{"value":"x"}`)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{
				Thinking:     "I should call echo.",
				ToolCalls:    []llm.ToolCall{call},
				FinishReason: "tool_calls",
				Usage:        llm.Usage{InputTokens: 5, OutputTokens: 5},
			}
		},
		textReply("done"),
	}}
	runner := h.newRunner(provider, reg)
	if _, err := runner.RunTurn(context.Background(), "use the tool", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if got := saw.Load(); got != 1 {
		t.Fatalf("tool ran %d times", got)
	}

	req := provider.lastRequest(t)
	found := false
	for _, m := range req.Messages {
		if m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0 {
			found = true
			if m.Reasoning != "I should call echo." {
				t.Fatalf("replayed reasoning = %q, want the streamed reasoning text", m.Reasoning)
			}
		}
		if m.Role == llm.RoleAssistant && len(m.ToolCalls) == 0 && m.Reasoning != "" {
			t.Fatalf("final assistant message carries reasoning: %q", m.Reasoning)
		}
	}
	if !found {
		t.Fatal("replayed request has no assistant tool-call message")
	}
}
