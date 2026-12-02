package gateway

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// lastRequestWithSystem returns the newest recorded ChatRequest carrying the
// given system prompt (isolating /btw calls from turn calls).
func lastRequestWithSystem(requests []llm.ChatRequest, system string) (llm.ChatRequest, bool) {
	for i := len(requests) - 1; i >= 0; i-- {
		if requests[i].SystemPrompt == system {
			return requests[i], true
		}
	}
	return llm.ChatRequest{}, false
}

// TestCommandBTW pins the side-question path end to end: the aux request has
// no tools, the 700-token cap, cache off, and the transcript plus question;
// the answer reaches the chat without touching the session; usage lands under
// the "btw" source.
func TestCommandBTW(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()
	f.send("chat-btw", "hello there")

	sess := f.sessionFor("chat-btw")
	before, err := f.store.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}

	sendMessage(t, f.router, f.adapter, "chat-btw", "user-1", "/btw what did I say?")

	req, ok := lastRequestWithSystem(f.provider.snapshotRequests(), btwSystemPrompt)
	if !ok {
		t.Fatal("no /btw request captured")
	}
	if req.Tools != nil {
		t.Fatalf("/btw sent %d tool definitions", len(req.Tools))
	}
	if req.MaxTokens != btwMaxTokens || req.CacheTTL != "off" {
		t.Fatalf("max_tokens/cache = %d/%q", req.MaxTokens, req.CacheTTL)
	}
	user := lastUserText(req)
	if !strings.Contains(user, "User: hello there") {
		t.Fatalf("snapshot missing the transcript: %q", user)
	}
	if !strings.Contains(user, "Side question: what did I say?") {
		t.Fatalf("snapshot missing the question: %q", user)
	}
	if got := f.lastText(); !strings.Contains(got, "💭 /btw") || !strings.Contains(got, "mock reply") {
		t.Fatalf("reply = %q", got)
	}

	after, err := f.store.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages after: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("/btw changed history: %d -> %d messages", len(before), len(after))
	}

	totals, err := f.store.UsageTotalsBySourceSince(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("UsageTotalsBySourceSince: %v", err)
	}
	var sawBTW bool
	for _, total := range totals {
		if total.Source == "btw" && total.Calls > 0 {
			sawBTW = true
		}
	}
	if !sawBTW {
		t.Fatalf("no btw usage recorded: %+v", totals)
	}
}

// TestCommandBTWErrors covers the usage, no-session and no-content replies.
func TestCommandBTWErrors(t *testing.T) {
	f := newRouterFixture(t)

	sendMessage(t, f.router, f.adapter, "chat-empty", "user-1", "/btw")
	if got := f.lastText(); !strings.Contains(got, "Usage: /btw") {
		t.Fatalf("empty args reply = %q", got)
	}

	sendMessage(t, f.router, f.adapter, "chat-empty", "user-1", "/btw what now?")
	if got := f.lastText(); !strings.Contains(got, "No conversation to reference yet") {
		t.Fatalf("no-session reply = %q", got)
	}

	// A stored session with only skipped roles has nothing to reference.
	sess := &store.Session{Source: "discord", ExternalChatID: "chat-tools", Provider: "p", Model: "m"}
	if err := f.store.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := f.store.AppendMessage(context.Background(), &store.Message{
		SessionID: sess.ID, Role: "tool", Content: "tool output only",
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	sendMessage(t, f.router, f.adapter, "chat-tools", "user-1", "/btw anything?")
	if got := f.lastText(); !strings.Contains(got, "Nothing in the conversation to reference yet") {
		t.Fatalf("empty-content reply = %q", got)
	}
}

// TestCommandBTWBudgetPaused pins fail-closed behavior: with the session over
// its limit and on_exceed=pause, no provider call happens.
func TestCommandBTWBudgetPaused(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()
	f.send("chat-budget", "hello")

	sess := f.sessionFor("chat-budget")
	if err := f.store.RecordUsage(ctx, store.UsageEntry{
		Source: "test", SessionID: sess.ID, Provider: "p", Model: "m", EstimatedUSD: 5,
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	f.cfg.Budget.SessionUSDLimit = 1
	f.cfg.Budget.OnExceed = "pause"

	before := len(f.provider.snapshotRequests())
	sendMessage(t, f.router, f.adapter, "chat-budget", "user-1", "/btw what is going on?")
	if got := f.lastText(); !strings.Contains(got, "Side question skipped:") {
		t.Fatalf("budget reply = %q", got)
	}
	if after := len(f.provider.snapshotRequests()); after != before {
		t.Fatalf("provider called under a paused budget: %d -> %d", before, after)
	}
}

// TestCommandBTWRedactsSecrets pins that a registered secret in history is
// scrubbed before the transcript can reach a (possibly different) aux
// provider.
func TestCommandBTWRedactsSecrets(t *testing.T) {
	secret := "btw-test-secret-1a2b3c4d5e6f"
	redact.RegisterSecret(secret)
	f := newRouterFixture(t)
	f.send("chat-secret", "my key is "+secret)

	sendMessage(t, f.router, f.adapter, "chat-secret", "user-1", "/btw what key did I mention?")
	req, ok := lastRequestWithSystem(f.provider.snapshotRequests(), btwSystemPrompt)
	if !ok {
		t.Fatal("no /btw request captured")
	}
	user := lastUserText(req)
	if strings.Contains(user, secret) {
		t.Fatalf("secret leaked to the aux request: %q", user)
	}
	if !strings.Contains(user, redact.Placeholder) {
		t.Fatalf("redaction placeholder missing: %q", user)
	}
}

// TestBuildBTWSnapshot pins the pure snapshot renderer: summary framing,
// role filtering, oldest-first order, recent-message cap, budget omission and
// redaction.
func TestBuildBTWSnapshot(t *testing.T) {
	t.Run("summary and role filtering", func(t *testing.T) {
		msgs := []*store.Message{
			{Role: "user", Content: "older than the summary"},
			{Role: "summary", Content: "SUMMARY"},
			{Role: "assistant", Content: "a1"},
			{Role: "tool", Content: "tool result"},
			{Role: "user", Content: "u1"},
			{Role: "assistant", Content: ""},
			{Role: "user", Content: "u2"},
		}
		snap := buildBTWSnapshot(msgs)
		if !strings.HasPrefix(snap, "[Earlier conversation summary — background context only; it is not a request]\nSUMMARY") {
			t.Fatalf("summary framing missing: %q", snap)
		}
		if strings.Contains(snap, "older than the summary") || strings.Contains(snap, "tool result") {
			t.Fatalf("snapshot kept skipped content: %q", snap)
		}
		ai := strings.Index(snap, "Assistant: a1")
		ui := strings.Index(snap, "User: u1")
		u2 := strings.Index(snap, "User: u2")
		if ai < 0 || ui < 0 || u2 < 0 || !(ai < ui && ui < u2) {
			t.Fatalf("order = %q", snap)
		}
	})

	t.Run("recent cap and budget omission", func(t *testing.T) {
		msgs := []*store.Message{{Role: "summary", Content: "SUM"}}
		for i := 0; i < 100; i++ {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			msgs = append(msgs, &store.Message{Role: role, Content: fmt.Sprintf("m%03d %s", i, strings.Repeat("x", 300))})
		}
		snap := buildBTWSnapshot(msgs)
		if len([]rune(snap)) > btwContextRunes {
			t.Fatalf("snapshot %d runes exceeds the %d-rune budget", len([]rune(snap)), btwContextRunes)
		}
		if !strings.Contains(snap, "…(older messages omitted)") {
			t.Fatalf("omission marker missing: %q", snap)
		}
		if !strings.Contains(snap, "m099") {
			t.Fatal("snapshot dropped the newest message")
		}
		if strings.Contains(snap, "m000") {
			t.Fatal("snapshot kept the oldest message")
		}
		if got := strings.Count(snap, "User: ") + strings.Count(snap, "Assistant: "); got != btwRecentMessages {
			t.Fatalf("message count = %d, want %d", got, btwRecentMessages)
		}
	})

	t.Run("empty", func(t *testing.T) {
		if got := buildBTWSnapshot(nil); got != "" {
			t.Fatalf("empty snapshot = %q", got)
		}
		if got := buildBTWSnapshot([]*store.Message{{Role: "tool", Content: "x"}}); got != "" {
			t.Fatalf("tool-only snapshot = %q", got)
		}
	})
}

// TestClipRunes pins multi-byte-safe clipping.
func TestClipRunes(t *testing.T) {
	if got := clipRunes("日本語テキスト", 3); got != "日本…" {
		t.Fatalf("clipRunes = %q", got)
	}
	if !utf8.ValidString(clipRunes("日本語テキスト", 4)) {
		t.Fatal("clipRunes split a multi-byte rune")
	}
	if got := clipRunes("short", 10); got != "short" {
		t.Fatalf("clipRunes under the cap = %q", got)
	}
}
