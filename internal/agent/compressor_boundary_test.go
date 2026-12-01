package agent

import (
	"context"
	"fmt"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// tailBoundaryHistory builds a history whose tail boundary (len - TailKeep)
// lands on a tool result whose assistant sits exactly at the head boundary.
// Compressing that span must take the whole call/result group with it.
func tailBoundaryHistory() []*store.Message {
	msgs := []*store.Message{
		{ID: 1, Seq: 1, Role: "user", Content: "u1"},
		{ID: 2, Seq: 2, Role: "user", Content: "u2"},
		{ID: 3, Seq: 3, Role: "assistant", ToolCallsJSON: `[{"id":"c1","name":"t","arguments":"{}"},{"id":"c2","name":"t","arguments":"{}"}]`},
		{ID: 4, Seq: 4, Role: "tool", ToolCallID: "c1", ToolName: "t", Content: "r1"},
		{ID: 5, Seq: 5, Role: "tool", ToolCallID: "c2", ToolName: "t", Content: "r2"},
	}
	for i := 0; i < 11; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, &store.Message{
			ID: int64(6 + i), Seq: 6 + i, Role: role, Content: fmt.Sprintf("tail %d", i),
		})
	}
	return msgs
}

// TestSelectCompressionSpanPullsOwnedResultsIntoTheSpan pins the end-boundary
// hole: when the span already contains the assistant that issued the result at
// the boundary, cutting there would summarize away the tool_use while leaving
// its tool_result active (an orphan tool message providers reject). The whole
// result run must be compressed with its assistant.
func TestSelectCompressionSpanPullsOwnedResultsIntoTheSpan(t *testing.T) {
	msgs := tailBoundaryHistory()
	ids, middle, _ := SelectCompressionSpan(msgs, 2, 12)
	in := make(map[int64]bool, len(ids))
	for _, id := range ids {
		in[id] = true
	}
	for _, want := range []int64{3, 4, 5} { // assistant + both results
		if !in[want] {
			t.Fatalf("span %v split the tool group: message %d left active", ids, want)
		}
	}
	if len(middle) != 3 {
		t.Fatalf("middle = %d messages, want the whole group", len(middle))
	}
}

// TestSelectCompressionSpanPullsOwnedResultsWithSharedSeq is the same hole in
// the shape a repaired placeholder creates: the placeholder shares the
// assistant's seq and sorts between it and the real result.
func TestSelectCompressionSpanPullsOwnedResultsWithSharedSeq(t *testing.T) {
	msgs := []*store.Message{
		{ID: 1, Seq: 1, Role: "user", Content: "u1"},
		{ID: 2, Seq: 2, Role: "user", Content: "u2"},
		{ID: 3, Seq: 3, Role: "assistant", ToolCallsJSON: `[{"id":"c1","name":"t","arguments":"{}"},{"id":"c2","name":"t","arguments":"{}"}]`},
		{ID: 16, Seq: 3, Role: "tool", ToolCallID: "c2", ToolName: "t", Content: "placeholder"},
		{ID: 4, Seq: 4, Role: "tool", ToolCallID: "c1", ToolName: "t", Content: "r1"},
	}
	for i := 0; i < 11; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, &store.Message{
			ID: int64(6 + i), Seq: 6 + i, Role: role, Content: fmt.Sprintf("tail %d", i),
		})
	}
	ids, _, _ := SelectCompressionSpan(msgs, 2, 12)
	in := make(map[int64]bool, len(ids))
	for _, id := range ids {
		in[id] = true
	}
	for _, want := range []int64{3, 16, 4} {
		if !in[want] {
			t.Fatalf("span %v split the group around shared-seq placeholder: message %d left active", ids, want)
		}
	}
}

// TestCompressionAfterLostResultRepairKeepsWireValid is the end-to-end pin:
// a partially persisted tool batch is repaired, compression runs, and the next
// provider payload must not contain a tool result whose assistant was
// summarized away.
func TestCompressionAfterLostResultRepairKeepsWireValid(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())
	sid := runner.SessionID()

	appendStored(t, h, sid, "user", "u1", "", "", "")
	appendStored(t, h, sid, "user", "u2", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", `[{"id":"c1","name":"t","arguments":"{}"},{"id":"c2","name":"t","arguments":"{}"}]`)
	appendStored(t, h, sid, "tool", "r1", "c1", "t", "")
	for i := 0; i < 11; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		appendStored(t, h, sid, role, fmt.Sprintf("tail %d", i), "", "", "")
	}

	// First render repairs c2 and persists the placeholder.
	if _, err := runner.wireMessages(ctx, false, 0, nil, nil, nil); err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{Content: "## Decisions\n- summary of prior work", Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}
		},
	}}
	res, err := CompressSession(ctx, h.store, summarizer, "mock-1", sid, CompressionConfig{})
	if err != nil {
		t.Fatalf("CompressSession: %v", err)
	}
	if res.CompressedCount == 0 {
		t.Fatal("test setup: nothing was compressed")
	}

	wire, err := runner.wireMessages(ctx, false, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages after compression: %v", err)
	}
	for i, m := range wire {
		if m.Role != llm.RoleTool {
			continue
		}
		if i == 0 || wire[i-1].Role == llm.RoleUser {
			t.Fatalf("orphan tool result %q at wire[%d] after compression", m.ToolCallID, i)
		}
	}
}
