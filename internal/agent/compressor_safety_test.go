package agent

import (
	"context"
	"fmt"
	"strings"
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
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{
				Content:      "## Decisions\n- still partial",
				FinishReason: "length",
				Usage:        llm.Usage{InputTokens: 20, OutputTokens: 10},
			}
		},
	}}
	if _, err := CompressSession(ctx, h.store, summarizer, "mock-1", sid, CompressionConfig{}); err == nil {
		t.Fatal("truncated summary was committed")
	}
	if got := summarizer.requestCount(); got != 2 {
		t.Fatalf("summarizer calls = %d, want initial + one retry", got)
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
			func(llm.ChatRequest) *llm.CompletionResponse {
				return &llm.CompletionResponse{Content: reply, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}
			},
		}}
		if _, err := CompressSession(ctx, h.store, summarizer, "mock-1", sid, CompressionConfig{}); err == nil {
			t.Fatalf("summary %q was committed", reply)
		}
		if got := summarizer.requestCount(); got != 2 {
			t.Fatalf("summary %q: summarizer calls = %d, want initial + one retry", reply, got)
		}
	}
}

// TestCompressionRetryUsesBiggerBudgetAndNoReasoning pins the P2-6/P2-16
// retry: a first summary that fails validation is retried once with a larger
// output budget and reasoning explicitly off, and the usage of both attempts is
// recorded.
func TestCompressionRetryUsesBiggerBudgetAndNoReasoning(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sid := appendCompressionFixture(t, h.store, "do the thing", 12)

	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{
				Content:      "## Decisions\n- partial",
				FinishReason: "length",
				Usage:        llm.Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 2},
			}
		},
		summaryOK,
	}}
	res, err := CompressSession(ctx, h.store, summarizer, "mock-1", sid, CompressionConfig{})
	if err != nil {
		t.Fatalf("CompressSession: %v", err)
	}
	if res.Summary == "" {
		t.Fatal("retry success did not produce a summary")
	}
	if res.Usage.InputTokens != 15 || res.Usage.OutputTokens != 10 || res.Usage.CacheReadTokens != 2 {
		t.Fatalf("usage = %+v, want both attempts summed", res.Usage)
	}

	summarizer.mu.Lock()
	reqs := append([]llm.ChatRequest(nil), summarizer.requests...)
	summarizer.mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("summarizer requests = %d, want 2", len(reqs))
	}
	if reqs[0].MaxTokens != defaultSummaryMaxTokens || reqs[0].ReasoningEffort != "" {
		t.Fatalf("first attempt = MaxTokens %d reasoning %q, want defaults", reqs[0].MaxTokens, reqs[0].ReasoningEffort)
	}
	if reqs[1].MaxTokens != retrySummaryMaxTokens || reqs[1].ReasoningEffort != "off" {
		t.Fatalf("retry = MaxTokens %d reasoning %q, want %d/off", reqs[1].MaxTokens, reqs[1].ReasoningEffort, retrySummaryMaxTokens)
	}
}

// TestCompressionEmptyContentWithThinkingNamesReasoningBudget pins the P2-6
// diagnosis: when the summarizer thinks and returns no text, the error must
// blame the output budget/reasoning and point at the model routing instead of a
// bare "empty summary" the agent would try to debug.
func TestCompressionEmptyContentWithThinkingNamesReasoningBudget(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sid := appendCompressionFixture(t, h.store, "do the thing", 12)

	thinkingOnly := func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{
			Content:      "",
			Thinking:     "I should summarize the conversation but first let me consider several angles...",
			FinishReason: "stop",
			Usage:        llm.Usage{InputTokens: 10, OutputTokens: 1500},
		}
	}
	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{thinkingOnly, thinkingOnly}}
	_, err := CompressSession(ctx, h.store, summarizer, "mock-1", sid, CompressionConfig{})
	if err == nil {
		t.Fatal("empty summary with only thinking was committed")
	}
	for _, want := range []string{"reasoning", "summary_model"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}
