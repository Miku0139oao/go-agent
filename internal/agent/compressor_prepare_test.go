package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// prepareFixture seeds a compressible history and returns a scripted
// summarizer that is not attached to the runner (callers pass it explicitly).
func prepareFixture(t *testing.T) (*harness, *SessionRunner, *mockProvider) {
	t.Helper()
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, nil)
	seedCompressibleHistory(t, h, runner)
	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		summaryOK, summaryOK, summaryOK,
	}}
	return h, runner, summarizer
}

func activeMessages(t *testing.T, h *harness, sessionID string) []*store.Message {
	t.Helper()
	msgs, err := h.store.GetActiveMessages(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	return msgs
}

// TestPrepareCompressionPlansWithoutWriting pins that a prepared pass costs a
// summarizer call but leaves stored history untouched.
func TestPrepareCompressionPlansWithoutWriting(t *testing.T) {
	h, runner, summarizer := prepareFixture(t)
	ctx := context.Background()
	sid := runner.SessionID()

	prep, usage, err := PrepareCompression(ctx, h.store, summarizer, "test-model", sid, CompressionConfig{})
	if err != nil {
		t.Fatalf("PrepareCompression: %v", err)
	}
	if prep == nil {
		t.Fatal("no prepared summary for a compressible history")
	}
	if usage.InputTokens != 5 || usage.OutputTokens != 5 {
		t.Fatalf("usage = %+v", usage)
	}
	if prep.SessionID != sid || prep.EndIndex <= prep.StartIndex {
		t.Fatalf("prep bounds = %+v", prep)
	}
	if len(prep.PrefixIDs) != prep.EndIndex || len(prep.SpanIDs) == 0 {
		t.Fatalf("fingerprint lengths: prefix=%d end=%d spans=%d",
			len(prep.PrefixIDs), prep.EndIndex, len(prep.SpanIDs))
	}
	if !strings.Contains(prep.Summary, "## Decisions") || prep.FinishReason == "" {
		t.Fatalf("summary/finish = %q/%q", prep.Summary, prep.FinishReason)
	}
	if got := len(activeMessages(t, h, sid)); got != 20 {
		t.Fatalf("prepare wrote history: %d active messages", got)
	}
}

// TestPrepareCompressionNoSpan verifies the nil-result contract for a history
// with nothing compressible.
func TestPrepareCompressionNoSpan(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, nil)
	summarizer := &mockProvider{}
	if err := h.store.AppendMessage(context.Background(), &store.Message{
		SessionID: runner.SessionID(), Role: "user", Content: "hi",
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	prep, usage, err := PrepareCompression(context.Background(), h.store, summarizer, "m", runner.SessionID(), CompressionConfig{})
	if err != nil || prep != nil || usage != (llm.Usage{}) {
		t.Fatalf("short history: prep=%v usage=%+v err=%v", prep, usage, err)
	}
	if summarizer.requestCount() != 0 {
		t.Fatal("short history called the summarizer")
	}
}

// TestSplicePreparedCompressionCommits verifies the happy path: the prepared
// span is replaced by its summary and the result reports the same counts the
// inline path would.
func TestSplicePreparedCompressionCommits(t *testing.T) {
	h, runner, summarizer := prepareFixture(t)
	ctx := context.Background()
	sid := runner.SessionID()

	prep, _, err := PrepareCompression(ctx, h.store, summarizer, "m", sid, CompressionConfig{})
	if err != nil || prep == nil {
		t.Fatalf("PrepareCompression: %v / %v", prep, err)
	}
	before := len(activeMessages(t, h, sid))

	res, spliced, err := SplicePreparedCompression(ctx, h.store, sid, prep, CompressionConfig{})
	if err != nil {
		t.Fatalf("SplicePreparedCompression: %v", err)
	}
	if !spliced || res == nil {
		t.Fatalf("splice = %v, res=%v", spliced, res)
	}
	if res.CompressedCount != len(prep.SpanIDs) {
		t.Fatalf("compressed = %d, want %d", res.CompressedCount, len(prep.SpanIDs))
	}
	after := activeMessages(t, h, sid)
	if len(after) != before-len(prep.SpanIDs)+1 {
		t.Fatalf("active = %d, want %d", len(after), before-len(prep.SpanIDs)+1)
	}
	var summary *store.Message
	for _, m := range after {
		if m.Role == "summary" {
			summary = m
		}
	}
	if summary == nil || summary.Content != prep.Summary {
		t.Fatalf("summary row = %+v", summary)
	}

	// The same prepared record no longer matches: history changed.
	if _, spliced, err := SplicePreparedCompression(ctx, h.store, sid, prep, CompressionConfig{}); spliced || err != nil {
		t.Fatalf("second splice = %v, %v (want stale, nil)", spliced, err)
	}
}

// TestSplicePreparedCompressionKeepsGrownTail verifies that history may only
// grow between prepare and splice: the tail boundary moves forward and the
// splice still applies exactly the prepared span.
func TestSplicePreparedCompressionKeepsGrownTail(t *testing.T) {
	h, runner, summarizer := prepareFixture(t)
	ctx := context.Background()
	sid := runner.SessionID()

	prep, _, err := PrepareCompression(ctx, h.store, summarizer, "m", sid, CompressionConfig{})
	if err != nil || prep == nil {
		t.Fatalf("PrepareCompression: %v / %v", prep, err)
	}
	for i, role := range []string{"user", "assistant", "user", "assistant"} {
		if err := h.store.AppendMessage(ctx, &store.Message{
			SessionID: sid, Role: role, Content: "appended " + string(rune('a'+i)),
		}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	res, spliced, err := SplicePreparedCompression(ctx, h.store, sid, prep, CompressionConfig{})
	if err != nil || !spliced || res == nil {
		t.Fatalf("splice = %v, res=%v, err=%v", spliced, res, err)
	}
	after := activeMessages(t, h, sid)
	if want := 24 - len(prep.SpanIDs) + 1; len(after) != want {
		t.Fatalf("active = %d, want %d", len(after), want)
	}
	var sawAppended bool
	for _, m := range after {
		if m.Content == "appended a" {
			sawAppended = true
		}
	}
	if !sawAppended {
		t.Fatal("appended tail message was folded into the prepared span")
	}
}

// TestSplicePreparedCompressionRejectsTamperedRecords covers the fail-closed
// fingerprint checks: no case may panic or commit rows.
func TestSplicePreparedCompressionRejectsTamperedRecords(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(p, base *PreparedCompression, msgs []*store.Message)
	}{
		{"session id", func(p, base *PreparedCompression, _ []*store.Message) { p.SessionID = "other" }},
		{"truncated prefix", func(p, base *PreparedCompression, _ []*store.Message) {
			p.PrefixIDs = p.PrefixIDs[:len(p.PrefixIDs)-1]
		}},
		{"prefix mismatch", func(p, base *PreparedCompression, _ []*store.Message) {
			p.PrefixIDs = append([]int64(nil), base.PrefixIDs...)
			p.PrefixIDs[0]++
		}},
		{"end beyond history", func(p, base *PreparedCompression, _ []*store.Message) {
			p.EndIndex = 99
			p.PrefixIDs = make([]int64, 99)
			copy(p.PrefixIDs, base.PrefixIDs)
		}},
		{"summary seq mismatch", func(p, base *PreparedCompression, _ []*store.Message) { p.SummarySeq++ }},
		{"span id from tail", func(p, base *PreparedCompression, msgs []*store.Message) {
			p.SpanIDs = append(append([]int64(nil), base.SpanIDs...), msgs[len(msgs)-1].ID)
		}},
		{"invalid summary", func(p, base *PreparedCompression, _ []*store.Message) {
			p.Summary = "Sure, here is a recap."
		}},
		{"empty span", func(p, base *PreparedCompression, _ []*store.Message) { p.SpanIDs = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, runner, summarizer := prepareFixture(t)
			ctx := context.Background()
			sid := runner.SessionID()
			base, _, err := PrepareCompression(ctx, h.store, summarizer, "m", sid, CompressionConfig{})
			if err != nil || base == nil {
				t.Fatalf("PrepareCompression: %v / %v", base, err)
			}
			msgs := activeMessages(t, h, sid)
			tampered := *base
			tc.mutate(&tampered, base, msgs)

			res, spliced, err := SplicePreparedCompression(ctx, h.store, sid, &tampered, CompressionConfig{})
			if err != nil || spliced || res != nil {
				t.Fatalf("tampered record spliced: res=%v spliced=%v err=%v", res, spliced, err)
			}
			if got := len(activeMessages(t, h, sid)); got != len(msgs) {
				t.Fatalf("tampered splice changed history: %d -> %d", len(msgs), got)
			}
		})
	}
}
