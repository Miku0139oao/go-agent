package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// cancelTool cancels the turn context while it runs; it mutates state, so a
// batch containing it always executes sequentially and ordering is exact.
type batchCancelTool struct {
	cancel context.CancelFunc
	saw    atomic.Int32
}

func (c *batchCancelTool) Name() string                     { return "cancel_tool" }
func (c *batchCancelTool) Description() string              { return "cancels the turn" }
func (c *batchCancelTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (c *batchCancelTool) IsReadOnly() bool                 { return false }
func (c *batchCancelTool) Execute(context.Context, json.RawMessage) (string, error) {
	c.saw.Add(1)
	c.cancel()
	return "first done", nil
}

// countTool records whether it was executed after the cancellation.
type afterCancelCountTool struct{ saw atomic.Int32 }

func (c *afterCancelCountTool) Name() string        { return "count_tool" }
func (c *afterCancelCountTool) Description() string { return "counts executions" }
func (c *afterCancelCountTool) ParametersSchema() map[string]any {
	return map[string]any{"type": "object"}
}
func (c *afterCancelCountTool) IsReadOnly() bool { return false }
func (c *afterCancelCountTool) Execute(context.Context, json.RawMessage) (string, error) {
	c.saw.Add(1)
	return "second done", nil
}

// TestExecuteToolCallsSkipsRemainingAfterCancel pins the batch semantics: once
// the turn is canceled, tools that have not started must not run; they still
// receive an "interrupted by user" result so no tool_call dangles.
func TestExecuteToolCallsSkipsRemainingAfterCancel(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := &batchCancelTool{cancel: cancel}
	second := &afterCancelCountTool{}
	reg := tools.NewRegistry()
	reg.Register(first)
	reg.Register(second)
	runner := h.newRunner(&mockProvider{}, reg)

	outs := runner.executeToolCalls(ctx, []llm.ToolCall{
		toolCall("c1", "cancel_tool", "{}"),
		toolCall("c2", "count_tool", "{}"),
	}, nil)

	if got := first.saw.Load(); got != 1 {
		t.Fatalf("first tool ran %d times, want 1", got)
	}
	if got := second.saw.Load(); got != 0 {
		t.Fatalf("second tool ran %d times after cancellation, want 0", got)
	}
	if outs[1].text != "interrupted by user" {
		t.Fatalf("second outcome text = %q, want the interruption marker", outs[1].text)
	}
	if !errors.Is(outs[1].err, context.Canceled) {
		t.Fatalf("second outcome err = %v, want context.Canceled", outs[1].err)
	}
	// The first tool's own outcome races its cancellation (empty text +
	// context.Canceled, or its real result); either way it did run.
}
