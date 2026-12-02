package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/llm"
)

// TestRouterResetsChatWhenStoredSessionIsDeletedBetweenTurns pins the zero-waste
// path: when the sessions row was deleted while the chat was idle (typically
// `go-agent sessions delete` from another process), the next message is
// checked before it runs, the dead runner is retired, and the turn completes
// in a fresh session with a one-line notice instead of failing on FK 787.
func TestRouterResetsChatWhenStoredSessionIsDeletedBetweenTurns(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-reset", "hello")
	if got := f.lastText(); got != "mock reply" {
		t.Fatalf("first turn = %q", got)
	}
	sess := f.sessionFor("chat-reset")

	// Delete the session out from under the router: the chat keeps its cached
	// runner, exactly like a CLI delete against a live bot.
	if err := f.store.DeleteSession(context.Background(), sess.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}

	f.send("chat-reset", "still there?")
	got := f.lastText()
	if !strings.Contains(got, shortSessionID(sess.ID)) || !strings.Contains(got, "fresh session") {
		t.Fatalf("pre-turn reset notice = %q", got)
	}
	if !strings.HasSuffix(got, "mock reply") {
		t.Fatalf("turn after the reset did not run normally: %q", got)
	}
	if strings.Contains(got, "Sorry") || strings.Contains(got, "FOREIGN KEY") {
		t.Fatalf("a wasted failed turn leaked through: %q", got)
	}

	fresh := f.sessionFor("chat-reset")
	if fresh.ID == sess.ID {
		t.Fatal("chat reused the deleted session id")
	}
	ch := f.chatState("chat-reset")
	ch.mu.Lock()
	active := ch.runner
	ch.mu.Unlock()
	if active == nil || active.SessionID() != fresh.ID {
		t.Fatal("the reset runner is not bound to the fresh session")
	}
}

// TestRouterRecoversWhenStoredSessionDeletedMidTurn pins the mid-turn race:
// the session disappears after the user message was persisted but before the
// answer could be saved. That turn must fail once (nothing can undo it), the
// router must explain the reset, and the next message must start fresh.
func TestRouterRecoversWhenStoredSessionDeletedMidTurn(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-mid", "hello")
	sess := f.sessionFor("chat-mid")

	// The provider deletes the session on the next model call, simulating a
	// delete racing the turn after the user message reached SQLite.
	f.provider.setFn(func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
		if err := f.store.DeleteSession(context.Background(), sess.ID); err != nil {
			t.Errorf("DeleteSession: %v", err)
		}
		return &llm.CompletionResponse{Content: "post-delete"}, nil
	})

	f.send("chat-mid", "still there?")
	got := f.lastText()
	if !strings.Contains(got, shortSessionID(sess.ID)) || !strings.Contains(got, "fresh session") {
		t.Fatalf("mid-turn recovery reply = %q", got)
	}
	if strings.Contains(got, "FOREIGN KEY") {
		t.Fatalf("raw FK error leaked to the chat: %q", got)
	}

	f.provider.setFn(textReply("mock reply"))
	f.send("chat-mid", "again")
	if got := f.lastText(); got != "mock reply" {
		t.Fatalf("turn after recovery = %q", got)
	}
	fresh := f.sessionFor("chat-mid")
	if fresh.ID == sess.ID {
		t.Fatal("chat reused the deleted session id")
	}
}

// TestRouterRecoveryStartsFreshInsteadOfResumingOlderSession pins the relapse
// the first recovery shipped with: when the deleted session was created by
// /new while an older session still existed for the chat, the reset used to
// fall through to FindLatestSessionByExternalChat and silently resume the old
// conversation, contradicting the "fresh session" notice. The reset must
// start a new session, never resurrect an earlier one.
func TestRouterRecoveryStartsFreshInsteadOfResumingOlderSession(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-relapse", "hello")
	older := f.sessionFor("chat-relapse")

	// /new replaces the chat's session; capture the one that will be deleted.
	f.send("chat-relapse", "/new")
	current := f.sessionFor("chat-relapse")
	if current.ID == older.ID {
		t.Fatal("/new did not create a new session")
	}
	if err := f.store.DeleteSession(context.Background(), current.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}

	f.send("chat-relapse", "next")
	got := f.lastText()
	if !strings.Contains(got, "fresh session") || !strings.HasSuffix(got, "mock reply") {
		t.Fatalf("recovery reply = %q", got)
	}

	active := f.chatState("chat-relapse")
	active.mu.Lock()
	runner := active.runner
	active.mu.Unlock()
	if runner == nil {
		t.Fatal("chat has no runner after recovery")
	}
	if id := runner.SessionID(); id == older.ID || id == current.ID {
		t.Fatalf("recovery resumed session %s (older=%s deleted=%s), want a fresh one",
			shortSessionID(id), shortSessionID(older.ID), shortSessionID(current.ID))
	}
	// The older session must not have been resumed in the store either.
	if latest := f.sessionFor("chat-relapse"); latest.ID == older.ID {
		t.Fatal("chat fallback-resumed the older session")
	}
}

// TestChatStateRetireRunnerKeepsRecentRunners pins the bound on retired
// runners: a long-lived chat that keeps replacing sessions must not accumulate
// every runner (each holding its registry, provider and reviewer) forever.
func TestChatStateRetireRunnerKeepsRecentRunners(t *testing.T) {
	ch := &chatState{}
	runners := make([]*agent.SessionRunner, 0, maxRetiredRunners+3)
	for i := 0; i < maxRetiredRunners+3; i++ {
		runner := &agent.SessionRunner{}
		runners = append(runners, runner)
		ch.retireRunner(runner)
	}
	if len(ch.retiredRunners) != maxRetiredRunners {
		t.Fatalf("retired runners = %d, want the bound %d", len(ch.retiredRunners), maxRetiredRunners)
	}
	for i, want := range runners[3:] {
		if ch.retiredRunners[i] != want {
			t.Fatalf("retired runner %d is not the %dth most recent", i, i+1)
		}
	}
	ch.retireRunner(nil) // no-op
	if len(ch.retiredRunners) != maxRetiredRunners {
		t.Fatalf("retiring nil changed the list")
	}
}
