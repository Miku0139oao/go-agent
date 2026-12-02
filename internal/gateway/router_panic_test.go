package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// panicProvider panics synchronously inside Stream, on the same goroutine as
// the turn — the shape a bug in provider or agent code takes.
type panicProvider struct{}

func (panicProvider) Name() string { return "panic" }

func (panicProvider) Stream(context.Context, llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	panic("boom")
}

// TestRouterRecoversFromTurnPanic pins the cleanup guarantee: a panic inside a
// turn becomes a failed turn — the user is told, the live message is finalized
// through the normal failure path — instead of crashing the process and
// leaving the chat's progress message stuck at "working" forever.
func TestRouterRecoversFromTurnPanic(t *testing.T) {
	f := newRouterFixture(t)
	f.factory = func(string, string) (llm.Provider, error) { return panicProvider{}, nil }
	f.router = f.makeRouter(f.adapter)

	f.send("chat-panic", "hello")
	got := f.lastText()
	if !strings.Contains(got, "internal error") || !strings.Contains(got, "boom") {
		t.Fatalf("panic reply = %q", got)
	}
	// The chat keeps serving afterwards instead of wedging on the failed turn.
	f.send("chat-panic", "again")
	if got := f.lastText(); !strings.Contains(got, "internal error") {
		t.Fatalf("second turn after panic = %q", got)
	}
}
