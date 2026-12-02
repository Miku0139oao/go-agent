package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestAppendMessageAfterSessionDeleted pins the typed error a live runner gets
// when its sessions row is deleted by another process (for example
// `go-agent sessions delete` run against the same database while the gateway
// still holds the session): the store must report ErrSessionMissing instead of
// the opaque FK 787, so the gateway can reset the chat instead of failing
// every later turn.
func TestAppendMessageAfterSessionDeleted(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "discord")

	if err := s.AppendMessage(ctx, &Message{SessionID: sess.ID, Role: "user", Content: "hi"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := s.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}

	err := s.AppendMessage(ctx, &Message{SessionID: sess.ID, Role: "user", Content: "still there?"})
	if !errors.Is(err, ErrSessionMissing) {
		t.Fatalf("AppendMessage after delete = %v, want ErrSessionMissing", err)
	}
	if !strings.Contains(err.Error(), sess.ID) {
		t.Fatalf("error %q does not name the session", err)
	}

	// The failed append must not leave an orphan row behind.
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sess.ID).Scan(&n); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if n != 0 {
		t.Fatalf("messages for the deleted session = %d, want 0", n)
	}
}
