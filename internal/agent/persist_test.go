package agent

import (
	"context"
	"testing"

	"go-agent/internal/store"
	"go-agent/internal/tools"
)

// TestPersistToolResultsWritesEveryRowDespiteFailure pins the dangling-batch
// hole: one row that cannot be written (here a session that does not exist, so
// the foreign key rejects it) must not stop its siblings from landing.
func TestPersistToolResultsWritesEveryRowDespiteFailure(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())
	ctx := context.Background()

	msgs := []*store.Message{
		{SessionID: runner.SessionID(), Role: "tool", Content: "first", ToolCallID: "c1", ToolName: "t"},
		{SessionID: "no-such-session", Role: "tool", Content: "orphan", ToolCallID: "c2", ToolName: "t"},
		{SessionID: runner.SessionID(), Role: "tool", Content: "third", ToolCallID: "c3", ToolName: "t"},
	}
	if err := runner.persistToolResults(ctx, msgs); err == nil {
		t.Fatal("persistToolResults() = nil, want the orphaned row's error")
	}

	stored, err := h.store.GetActiveMessages(ctx, runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	got := make(map[string]bool, len(stored))
	for _, m := range stored {
		if m.Role == "tool" {
			got[m.ToolCallID] = true
		}
	}
	for _, want := range []string{"c1", "c3"} {
		if !got[want] {
			t.Fatalf("tool result %q was skipped after a sibling failed; stored: %v", want, got)
		}
	}
	if got["c2"] {
		t.Fatal("orphaned row unexpectedly persisted")
	}
}

// TestPersistToolResultsIgnoresCanceledContext documents the detached context:
// the turn was canceled, but the rows still land so the tool_calls never
// dangle.
func TestPersistToolResultsIgnoresCanceledContext(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	msgs := []*store.Message{
		{SessionID: runner.SessionID(), Role: "tool", Content: "interrupted by user", ToolCallID: "cx", ToolName: "t"},
	}
	if err := runner.persistToolResults(ctx, msgs); err != nil {
		t.Fatalf("persistToolResults with canceled ctx: %v", err)
	}
	stored, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	for _, m := range stored {
		if m.ToolCallID == "cx" {
			return
		}
	}
	t.Fatal("tool result was not persisted after cancellation")
}
