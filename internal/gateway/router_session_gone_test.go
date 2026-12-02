package gateway

import (
	"context"
	"strings"
	"testing"
)

// TestRouterResetsChatWhenStoredSessionIsDeleted pins the recovery path for a
// session row deleted under a live chat — typically `go-agent sessions delete`
// run from another process while the gateway still holds the session. The turn
// must report the reset (instead of the opaque FK 787), retire the dead runner,
// and the next message must start a fresh session.
func TestRouterResetsChatWhenStoredSessionIsDeleted(t *testing.T) {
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
		t.Fatalf("recovery reply = %q", got)
	}
	if strings.Contains(got, "FOREIGN KEY") {
		t.Fatalf("raw FK error leaked to the chat: %q", got)
	}

	ch := f.chatState("chat-reset")
	ch.mu.Lock()
	cached := ch.runner
	ch.mu.Unlock()
	if cached != nil {
		t.Fatal("the dead runner was not retired")
	}

	f.send("chat-reset", "again")
	if got := f.lastText(); got != "mock reply" {
		t.Fatalf("turn after reset = %q", got)
	}
	fresh := f.sessionFor("chat-reset")
	if fresh.ID == sess.ID {
		t.Fatal("chat reused the deleted session id")
	}
}
