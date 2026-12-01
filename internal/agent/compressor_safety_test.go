package agent

import (
	"context"
	"fmt"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// appendCompressionFixture creates the session and seeds a user request
// followed by n assistant/tool rounds. It returns the session id.
func appendCompressionFixture(t *testing.T, st *store.Store, userText string, rounds int) string {
	t.Helper()
	ctx := context.Background()
	sess := &store.Session{Source: "test", Provider: "mock", Model: "mock-1"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	mustAppend := func(role, content, toolCallID string) {
		t.Helper()
		if err := st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: role, Content: content, ToolCallID: toolCallID}); err != nil {
			t.Fatal(err)
		}
	}
	mustAppend("user", userText, "")
	for i := 0; i < rounds; i++ {
		mustAppend("assistant", "", "")
		mustAppend("tool", fmt.Sprintf("round %d result", i), "")
	}
	return sess.ID
}

// TestCompressionKeepsLatestUserMessageActive pins the tail anchor: a turn
// with many tool rounds must not push the user's request into the summary.
func TestCompressionKeepsLatestUserMessageActive(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// Old history, then the current request, then 10 assistant/tool rounds
	// (20 messages) — more than the default TailKeep of 12.
	sid := appendCompressionFixture(t, h.store, "old question", 0)
	for i := 0; i < 2; i++ {
		if err := h.store.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "assistant", Content: "old answer"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []*store.Message{
		{SessionID: sid, Role: "user", Content: "THE CURRENT REQUEST: fix the bug"},
	} {
		if err := h.store.AppendMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		if err := h.store.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "assistant"}); err != nil {
			t.Fatal(err)
		}
		if err := h.store.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "tool", Content: fmt.Sprintf("round %d result", i)}); err != nil {
			t.Fatal(err)
		}
	}

	msgs, err := h.store.GetActiveMessages(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	ids, _, seq := SelectCompressionSpan(msgs, DefaultHeadKeep, DefaultTailKeep)
	if len(ids) == 0 {
		t.Fatal("nothing compressible in a 26-message history")
	}
	if seq == 0 {
		t.Fatal("zero summary seq")
	}
	compressed := make(map[int64]bool, len(ids))
	for _, id := range ids {
		compressed[id] = true
	}
	for _, m := range msgs {
		if m.Role == "user" && m.Content == "THE CURRENT REQUEST: fix the bug" && compressed[m.ID] {
			t.Fatalf("compression span swallowed the current user request (TailKeep=%d, %d messages)", DefaultTailKeep, len(msgs))
		}
	}
}

// TestCompressionRefusesTruncatedSummary: a summary cut off at the output
// token limit is a failed pass; the original messages stay active.
func TestCompressionRefusesTruncatedSummary(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sid := appendCompressionFixture(t, h.store, "do the thing", 12)

	before, err := h.store.GetActiveMessages(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{
				Content:      "## Decisions\n- partial",
				FinishReason: "length",
				Usage:        llm.Usage{InputTokens: 10, OutputTokens: 5},
			}
		},
	}}
	if _, err := CompressSession(ctx, h.store, summarizer, "mock-1", sid, CompressionConfig{}); err == nil {
		t.Fatal("truncated summary was committed")
	}
	after, err := h.store.GetActiveMessages(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("history changed after a refused summary: %d → %d messages", len(before), len(after))
	}
}

// TestCompressionRefusesSectionlessSummary: a reply that ignores the required
// structure (a refusal, chatter) must not replace real history.
func TestCompressionRefusesSectionlessSummary(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sid := appendCompressionFixture(t, h.store, "do the thing", 12)

	for _, reply := range []string{
		"I'm sorry, I can't help with that request.",
		"Sure, here is a quick recap of the conversation.",
	} {
		summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
			func(llm.ChatRequest) *llm.CompletionResponse {
				return &llm.CompletionResponse{Content: reply, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}
			},
		}}
		if _, err := CompressSession(ctx, h.store, summarizer, "mock-1", sid, CompressionConfig{}); err == nil {
			t.Fatalf("summary %q was committed", reply)
		}
	}
}
