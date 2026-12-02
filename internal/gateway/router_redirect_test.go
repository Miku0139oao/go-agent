package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// partialBlockProvider streams one partial delta and then blocks until the
// request is cancelled (the redirect); later calls answer normally. It lets a
// test prove that the in-flight request — and only that request — was
// cancelled and the turn continued.
type partialBlockProvider struct {
	mu       sync.Mutex
	calls    int
	requests []llm.ChatRequest

	started chan struct{}
	once    sync.Once
}

func newPartialBlockProvider() *partialBlockProvider {
	return &partialBlockProvider{started: make(chan struct{})}
}

func (p *partialBlockProvider) Name() string { return "mock" }

func (p *partialBlockProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	call := p.calls
	p.calls++
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		if call == 0 {
			ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: "partial "}
			p.once.Do(func() { close(p.started) })
			<-ctx.Done()
			return
		}
		ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: "redirected answer"}
		usage := llm.Usage{InputTokens: 5, OutputTokens: 3}
		ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: &usage}
		ch <- llm.StreamEvent{Type: llm.EventDone, FinishReason: "stop"}
	}()
	return ch, nil
}

func (p *partialBlockProvider) snapshotRequests() []llm.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.ChatRequest(nil), p.requests...)
}

// startRedirectTurn builds a router whose provider streams a partial and
// blocks, starts one turn in the background, and waits for the stream to be in
// flight.
func startRedirectTurn(t *testing.T, chatID string) (*routerFixture, *mockAdapter, *Router, *partialBlockProvider, <-chan struct{}) {
	t.Helper()
	f := newRouterFixture(t)
	adapter := newMockAdapter("discord")
	prov := newPartialBlockProvider()
	f.factory = func(string, string) (llm.Provider, error) { return prov, nil }
	router := f.makeRouter(adapter)

	done := make(chan struct{})
	go func() {
		defer close(done)
		sendMessage(t, router, adapter, chatID, "user-1", "start working")
	}()
	select {
	case <-prov.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first model call never streamed")
	}
	return f, adapter, router, prov, done
}

// waitRedirectTurn waits for the turn to finish after the redirect.
func waitRedirectTurn(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish after the redirect")
	}
}

// assertRedirected checks the post-redirect transcript: the in-flight request
// was cancelled (two model calls, one turn), the partial text was persisted
// before the steer user message, the final answer was delivered, and the
// surface's own acknowledgement (ack) reached the chat.
func assertRedirected(t *testing.T, f *routerFixture, adapter *mockAdapter, prov *partialBlockProvider, chatID, guidance, ack string) {
	t.Helper()
	requests := prov.snapshotRequests()
	if len(requests) != 2 {
		t.Fatalf("model calls = %d, want 2 (a redirect must not start a new turn)", len(requests))
	}
	last := requests[1].Messages[len(requests[1].Messages)-1]
	if last.Role != llm.RoleUser || !strings.Contains(last.Content, guidance) {
		t.Fatalf("redirect was not injected: %+v", last)
	}

	joined := strings.Join(adapter.sentTexts(), "\n")
	if !strings.Contains(joined, "redirected answer") {
		t.Fatalf("final answer missing: %q", joined)
	}
	if !strings.Contains(joined, ack) {
		t.Fatalf("acknowledgement %q missing: %q", ack, joined)
	}

	sess := f.sessionFor(chatID)
	msgs, err := f.store.GetActiveMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	partialIdx, steerIdx := -1, -1
	for i, msg := range msgs {
		switch {
		case msg.Role == "assistant" && msg.Content == "partial " && partialIdx < 0:
			partialIdx = i
		case msg.Role == "user" && strings.Contains(msg.Content, guidance):
			steerIdx = i
		case msg.Role == "tool":
			t.Fatalf("a cancelled stream left a tool row: %+v", msgs)
		}
	}
	if partialIdx < 0 || steerIdx < 0 || partialIdx > steerIdx {
		t.Fatalf("persisted rows: partial=%d steer=%d (%+v)", partialIdx, steerIdx, msgs)
	}
}

// TestRouterMidTurnRedirectByMessage pins that a plain mid-turn message from
// the turn owner redirects the running turn: the in-flight model request is
// cancelled, the partial text is persisted, and the turn continues with the
// steer instead of starting a second turn. The same-owner guard for other
// users is pinned by TestRouterMidTurnSteerRejectsOtherUser. /stop remains a
// whole-turn cancel (TestStopCancels*), which the redirect does not touch.
func TestRouterMidTurnRedirectByMessage(t *testing.T) {
	f, adapter, router, prov, done := startRedirectTurn(t, "chat-redirect")

	sendMessage(t, router, adapter, "chat-redirect", "user-1", "focus on tests")
	waitRedirectTurn(t, done)
	assertRedirected(t, f, adapter, prov, "chat-redirect", "focus on tests", "↪ steer · focus on tests")
}

// TestRouterSteerCommandRedirects pins that /steer while busy reaches the same
// redirect path, keeps its own acknowledgement, and persists the partial.
func TestRouterSteerCommandRedirects(t *testing.T) {
	f, adapter, router, prov, done := startRedirectTurn(t, "chat-steer-redirect")

	sendMessage(t, router, adapter, "chat-steer-redirect", "user-1", "/steer focus on tests")
	waitRedirectTurn(t, done)
	assertRedirected(t, f, adapter, prov, "chat-steer-redirect", "focus on tests", "Steering the active turn.")
}
