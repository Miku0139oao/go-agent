package store

import (
	"context"
	"testing"
)

// TestInboundCursorRoundTripAndMonotonic pins the gateway catch-up cursor
// contract: a chat without a cursor reads back as "", writes advance the
// cursor, and a write that does not sort after the stored value (an older live
// message racing an offline catch-up) is ignored instead of moving it
// backwards.
func TestInboundCursorRoundTripAndMonotonic(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if got, err := s.InboundCursor(ctx, "discord", "chat-1"); err != nil || got != "" {
		t.Fatalf("missing cursor = %q, %v; want empty", got, err)
	}

	if err := s.SetInboundCursor(ctx, "discord", "chat-1", "100"); err != nil {
		t.Fatalf("SetInboundCursor: %v", err)
	}
	if got, err := s.InboundCursor(ctx, "discord", "chat-1"); err != nil || got != "100" {
		t.Fatalf("cursor = %q, %v; want 100", got, err)
	}

	for _, older := range []string{"99", "100"} {
		if err := s.SetInboundCursor(ctx, "discord", "chat-1", older); err != nil {
			t.Fatalf("SetInboundCursor(%s): %v", older, err)
		}
		if got, _ := s.InboundCursor(ctx, "discord", "chat-1"); got != "100" {
			t.Fatalf("cursor moved backwards to %q", got)
		}
	}

	if err := s.SetInboundCursor(ctx, "discord", "chat-1", "250"); err != nil {
		t.Fatalf("SetInboundCursor(250): %v", err)
	}
	// Cursors are independent per chat and per platform.
	if err := s.SetInboundCursor(ctx, "discord", "chat-2", "7"); err != nil {
		t.Fatalf("SetInboundCursor(chat-2): %v", err)
	}
	if err := s.SetInboundCursor(ctx, "whatsapp", "chat-1", "3"); err != nil {
		t.Fatalf("SetInboundCursor(whatsapp): %v", err)
	}

	cursors, err := s.ListInboundCursors(ctx, "discord")
	if err != nil {
		t.Fatalf("ListInboundCursors: %v", err)
	}
	want := map[string]string{"chat-1": "250", "chat-2": "7"}
	if len(cursors) != len(want) {
		t.Fatalf("cursors = %v, want %v", cursors, want)
	}
	for chat, id := range want {
		if cursors[chat] != id {
			t.Fatalf("cursors = %v, want %v", cursors, want)
		}
	}
	if other, err := s.ListInboundCursors(ctx, "whatsapp"); err != nil || other["chat-1"] != "3" {
		t.Fatalf("whatsapp cursors = %v, %v", other, err)
	}
}
