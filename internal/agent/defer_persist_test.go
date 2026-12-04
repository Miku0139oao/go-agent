package agent

import (
	"context"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

func TestDeferredSessionPersistsOnFirstTurn(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("done"),
		textReply("done again"),
	}}
	cfg := h.cfg(provider, nil)
	cfg.DeferPersist = true
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	ctx := context.Background()
	if runner.SessionID() == "" {
		t.Fatal("deferred session has no id")
	}
	if _, err := h.store.GetSession(ctx, runner.SessionID()); err == nil {
		t.Fatal("deferred session row already exists before the first turn")
	}

	if _, err := runner.RunTurn(ctx, "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	sess, err := h.store.GetSession(ctx, runner.SessionID())
	if err != nil {
		t.Fatalf("session row missing after the first turn: %v", err)
	}
	if sess.Source != "test" {
		t.Fatalf("source = %q", sess.Source)
	}
	msgs, err := h.store.GetActiveMessages(ctx, runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(msgs) < 2 {
		t.Fatalf("messages = %d, want the user+assistant rows", len(msgs))
	}

	// A second turn must not insert the row again.
	if _, err := runner.RunTurn(ctx, "again", nil); err != nil {
		t.Fatalf("second RunTurn: %v", err)
	}
}
