package agent

import (
	"context"
	"strings"
	"testing"
	"time"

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

// TestPersistToolResultsSharesOneBatchDeadline pins that the batch budget is
// shared, not renewed per row: with the budget already spent, every row is
// still attempted (so none is skipped) and each fails fast instead of waiting
// out a fresh timeout. This is the regression guard against N rows × 10s of
// lock contention stalling a stopped turn.
func TestPersistToolResultsSharesOneBatchDeadline(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())

	msgs := []*store.Message{
		{SessionID: runner.SessionID(), Role: "tool", Content: "one", ToolCallID: "d1", ToolName: "a"},
		{SessionID: runner.SessionID(), Role: "tool", Content: "two", ToolCallID: "d2", ToolName: "b"},
		{SessionID: runner.SessionID(), Role: "tool", Content: "three", ToolCallID: "d3", ToolName: "c"},
	}
	start := time.Now()
	err := runner.persistToolResultsWithin(context.Background(), time.Nanosecond, msgs)
	if err == nil {
		t.Fatal("persistToolResultsWithin with an expired budget = nil, want per-row errors")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expired batch budget still took %s", elapsed)
	}
	for _, name := range []string{"a", "b", "c"} {
		if !strings.Contains(err.Error(), "persist "+name+" result") {
			t.Fatalf("row %q was not attempted: %v", name, err)
		}
	}
}
