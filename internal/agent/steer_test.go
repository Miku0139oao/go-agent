package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"go-agent/internal/llm"
	"go-agent/internal/tools"
)

// steerTool queues a steering message while it runs, simulating guidance that
// arrives during a long tool call.
type steerTool struct {
	steer func(string) bool
	saw   atomic.Int32
}

func (s *steerTool) Name() string                     { return "steer_tool" }
func (s *steerTool) Description() string              { return "queues steering guidance" }
func (s *steerTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (s *steerTool) IsReadOnly() bool                 { return true }
func (s *steerTool) Execute(context.Context, json.RawMessage) (string, error) {
	s.saw.Add(1)
	if s.steer != nil {
		s.steer("prefer the second file")
	}
	return "tool result", nil
}

func TestSteerDeliveredAfterToolResultBeforeNextCall(t *testing.T) {
	h := newHarness(t)
	tool := &steerTool{}
	reg := tools.NewRegistry()
	reg.Register(tool)

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("call-1", "steer_tool", "{}")),
		textReply("done"),
	}}
	runner := h.newRunner(provider, reg)
	tool.steer = runner.Steer

	result, err := runner.RunTurn(context.Background(), "do the thing", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if result.FinalText != "done" {
		t.Fatalf("FinalText = %q, want done", result.FinalText)
	}
	if got := tool.saw.Load(); got != 1 {
		t.Fatalf("tool ran %d times, want 1", got)
	}

	// The second request must end with the steer as a standalone user message,
	// immediately after the tool result, so role alternation stays legal.
	req := provider.lastRequest(t)
	if len(req.Messages) < 2 {
		t.Fatalf("second request has %d messages", len(req.Messages))
	}
	last := req.Messages[len(req.Messages)-1]
	prev := req.Messages[len(req.Messages)-2]
	if last.Role != llm.RoleUser || !strings.Contains(last.Content, "prefer the second file") {
		t.Fatalf("last message = %+v, want the steering user message", last)
	}
	if !strings.HasPrefix(last.Content, steerMessagePrefix) {
		t.Fatalf("steering message lacks its marker: %q", last.Content)
	}
	if prev.Role != llm.RoleTool {
		t.Fatalf("message before steering = %+v, want the tool result", prev)
	}

	// The steer is durable: a resumed session still sees it.
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	found := false
	for _, msg := range msgs {
		if msg.Role == "user" && strings.Contains(msg.Content, "prefer the second file") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("steering message was not persisted: %+v", msgs)
	}
}

func TestSteerDuringFinalAnswerContinuesTurn(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("premature answer"),
		textReply("steered answer"),
	}}
	runner := h.newRunner(provider, nil)
	provider.gate = func(call int) {
		if call == 0 && !runner.Steer("answer in French") {
			t.Error("Steer rejected a non-empty message")
		}
	}

	result, err := runner.RunTurn(context.Background(), "say hi", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if result.FinalText != "steered answer" {
		t.Fatalf("FinalText = %q, want the steered answer", result.FinalText)
	}
	if result.Iterations != 2 {
		t.Fatalf("Iterations = %d, want 2", result.Iterations)
	}
	req := provider.lastRequest(t)
	last := req.Messages[len(req.Messages)-1]
	if last.Role != llm.RoleUser || !strings.Contains(last.Content, "answer in French") {
		t.Fatalf("last message = %+v, want the steering message", last)
	}
}

func TestSteerQueuedWhileIdleAppliesToNextTurn(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("ok"),
	}}
	runner := h.newRunner(provider, nil)
	if !runner.Steer("keep it short") {
		t.Fatal("Steer rejected a non-empty message")
	}
	if runner.PendingSteer() != 1 {
		t.Fatalf("PendingSteer = %d, want 1", runner.PendingSteer())
	}
	if _, err := runner.RunTurn(context.Background(), "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	req := provider.lastRequest(t)
	var found bool
	for _, msg := range req.Messages {
		if msg.Role == llm.RoleUser && strings.Contains(msg.Content, "keep it short") {
			found = true
		}
	}
	if !found {
		t.Fatalf("queued steer was not delivered to the next turn: %+v", req.Messages)
	}
	if runner.PendingSteer() != 0 {
		t.Fatalf("PendingSteer after turn = %d, want 0", runner.PendingSteer())
	}
}

func TestStallDetectionAbortsRepeatedToolBatch(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})

	replies := make([]func(llm.ChatRequest) *llm.CompletionResponse, 10)
	for i := range replies {
		replies[i] = toolReply("", toolCall("call-same", "echo", `{"value":"same"}`))
	}
	provider := &mockProvider{replies: replies}
	cfg := h.cfg(provider, reg)
	cfg.Config.MaxIterations = 10
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	result, err := runner.RunTurn(context.Background(), "loop forever", nil)
	if err == nil || !strings.Contains(err.Error(), "identical tool-call rounds") {
		t.Fatalf("err = %v, want the stall-detection error", err)
	}
	if result == nil || result.Iterations != defaultStallRepeats {
		t.Fatalf("iterations = %v, want %d", result, defaultStallRepeats)
	}
	if provider.calls != defaultStallRepeats {
		t.Fatalf("provider calls = %d, want %d", provider.calls, defaultStallRepeats)
	}
}

func TestEmptySteerIsRejected(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, nil)
	if runner.Steer("   \n\t") {
		t.Fatal("Steer accepted whitespace-only text")
	}
	if runner.PendingSteer() != 0 {
		t.Fatalf("PendingSteer = %d, want 0", runner.PendingSteer())
	}
}
