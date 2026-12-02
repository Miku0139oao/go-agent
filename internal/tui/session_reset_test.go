package tui

import (
	"context"
	"testing"
)

// TestSessionResetDeletedSwapsDeadRunner pins the TUI/REPL recovery hook: a
// live session is never replaced, but a session row deleted by another process
// is swapped for a fresh one so the next turn does not fail on the
// messages→sessions foreign key (the Discord FK 787 incident).
func TestSessionResetDeletedSwapsDeadRunner(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	s := NewSession(env.opts)
	ctx := context.Background()
	oldID := s.Runner.SessionID()

	if reset, err := s.ResetDeleted(ctx); err != nil || reset {
		t.Fatalf("live session ResetDeleted = %v, %v; want no reset", reset, err)
	}

	if err := env.store.DeleteSession(ctx, oldID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	reset, err := s.ResetDeleted(ctx)
	if err != nil || !reset {
		t.Fatalf("ResetDeleted after delete = %v, %v", reset, err)
	}
	if s.Runner.SessionID() == oldID {
		t.Fatal("runner still points at the deleted session")
	}
	if exists, err := env.store.SessionExists(ctx, s.Runner.SessionID()); err != nil || !exists {
		t.Fatalf("fresh session missing: exists=%v err=%v", exists, err)
	}
}
