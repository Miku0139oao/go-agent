package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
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

// TestPersistToolResultsGivesEveryRowAFreshWindow pins that a row which burns
// its whole window on a held state.db lock does not consume the next row's
// window: with one shared batch context, later rows would start already
// expired and fail without writing, reopening the dangling-tool_calls hole.
func TestPersistToolResultsGivesEveryRowAFreshWindow(t *testing.T) {
	msgs := []*store.Message{
		{Role: "tool", Content: "one", ToolCallID: "w1", ToolName: "a"},
		{Role: "tool", Content: "two", ToolCallID: "w2", ToolName: "b"},
		{Role: "tool", Content: "three", ToolCallID: "w3", ToolName: "c"},
	}
	var mu sync.Mutex
	var seen []string
	appendFn := func(ctx context.Context, msg *store.Message) error {
		mu.Lock()
		seen = append(seen, msg.ToolName)
		mu.Unlock()
		if msg.ToolName == "a" {
			<-ctx.Done() // burn the whole row window, like a held db lock
			return ctx.Err()
		}
		return ctx.Err() // b and c must start with a live window
	}

	err := persistToolResultsWith(context.Background(), 100*time.Millisecond, 10*time.Second, msgs, appendFn)
	if err == nil || !strings.Contains(err.Error(), "persist a result") {
		t.Fatalf("err = %v, want row a's failure", err)
	}
	if strings.Contains(err.Error(), "persist b") || strings.Contains(err.Error(), "persist c") {
		t.Fatalf("later rows inherited an expired window: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"a", "a", "b", "c"} // a retried once, then its siblings
	if len(seen) != len(want) {
		t.Fatalf("append calls = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("append calls = %v, want %v", seen, want)
		}
	}
}

// TestPersistToolResultsReportsRowsBeyondTheBatchDeadline pins the batch
// ceiling: once it has passed, remaining rows are reported as failed (never
// silently skipped) without touching the store.
func TestPersistToolResultsReportsRowsBeyondTheBatchDeadline(t *testing.T) {
	msgs := []*store.Message{
		{Role: "tool", Content: "one", ToolCallID: "t1", ToolName: "a"},
		{Role: "tool", Content: "two", ToolCallID: "t2", ToolName: "b"},
	}
	calls := 0
	err := persistToolResultsWith(context.Background(), time.Second, -time.Second, msgs,
		func(context.Context, *store.Message) error {
			calls++
			return nil
		})
	if calls != 0 {
		t.Fatalf("store called %d time(s) past the batch deadline", calls)
	}
	if err == nil || strings.Count(err.Error(), "batch persistence deadline exceeded") != 2 {
		t.Fatalf("err = %v, want both rows reported past the batch deadline", err)
	}
}

// TestPersistToolResultsClampsAttemptsToBatchDeadline pins that an in-flight
// attempt is bounded by the remaining batch time, not a full fresh row window:
// the batch ceiling holds even when the store hangs.
func TestPersistToolResultsClampsAttemptsToBatchDeadline(t *testing.T) {
	msgs := []*store.Message{{Role: "tool", Content: "one", ToolCallID: "c1", ToolName: "a"}}
	start := time.Now()
	err := persistToolResultsWith(context.Background(), 10*time.Second, 100*time.Millisecond, msgs,
		func(ctx context.Context, _ *store.Message) error {
			<-ctx.Done()
			return ctx.Err()
		})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("hung store produced no error")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("attempt ran past the batch ceiling: %s", elapsed)
	}
}
