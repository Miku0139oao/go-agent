package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// TestOutboxChunkResume pins the fix for duplicated chunks: when a long
// answer's send fails partway, the retry resumes at the first unsent chunk
// instead of replaying the whole answer.
func TestOutboxChunkResume(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Microsecond)
	fixedClock(f.router, base)

	long := strings.Repeat("長", 6000)
	want := ChunkText(long, liveEditMaxRunes)
	if len(want) < 3 {
		t.Fatalf("test needs at least 3 chunks, got %d", len(want))
	}

	// The first two chunks succeed, the third fails.
	f.adapter.setSucceedFirst(2)
	f.adapter.setFailSends(1)

	err := f.router.Deliver(ctx, "discord", "chat-resume", long)
	if err == nil {
		t.Fatal("Deliver with a failing chunk returned nil")
	}
	rows := outboxRows(t, f, "chat-resume")
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if rows[0].Status != store.OutboxPending {
		t.Fatalf("status = %q, want pending", rows[0].Status)
	}
	if rows[0].SentChunks != 2 {
		t.Fatalf("sent_chunks = %d, want 2 (the chunks that reached the user)", rows[0].SentChunks)
	}
	first := f.adapter.sentTexts()
	if len(first) != 3 {
		t.Fatalf("first attempt sends = %d, want 3 (two ok + the failure)", len(first))
	}

	// A fresh process retries: only the remaining chunks are sent again.
	adapter2 := newMockAdapter("discord")
	fresh := f.makeRouter(adapter2)
	fixedClock(fresh, base.Add(31*time.Second))
	fresh.processOutboxOnce(ctx)

	got := adapter2.sentTexts()
	if len(got) != len(want)-2 {
		t.Fatalf("retry sends = %d, want %d (chunks 3..%d)", len(got), len(want)-2, len(want))
	}
	for i, text := range got {
		if text != want[i+2] {
			t.Fatalf("retry chunk %d mismatch: got %q", i+3, text)
		}
	}
	if rows := outboxRows(t, f, "chat-resume"); rows[0].Status != store.OutboxSent {
		t.Fatalf("status after retry = %q", rows[0].Status)
	}
}

// TestOutboxChunkCursorTerminal pins that a row whose cursor already passed the
// last chunk is not sent a second time (an attempt that delivered everything
// but died before recording it).
func TestOutboxChunkCursorTerminal(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()

	body := strings.Repeat("長", 6000)
	chunks := ChunkText(body, liveEditMaxRunes)
	if len(chunks) < 2 {
		t.Fatalf("test needs a multi-chunk body, got %d", len(chunks))
	}

	err := f.router.attemptOutboxEntry(ctx, store.OutboxEntry{
		Platform:   "discord",
		ChatID:     "chat-cursor",
		Kind:       store.OutboxKindFinal,
		Body:       body,
		SentChunks: len(chunks),
	})
	if err != nil {
		t.Fatalf("attempt at a finished cursor: %v", err)
	}
	if got := f.adapter.sentTexts(); len(got) != 0 {
		t.Fatalf("sent %d chunks past the cursor, want 0", len(got))
	}
}

// TestFinalFallsBackWhenNoRetriesLeft pins deliverFinal's honesty: when the
// first attempt is already terminal (max_attempts reached), the caller must be
// told so it can send directly instead of losing the answer.
func TestFinalFallsBackWhenNoRetriesLeft(t *testing.T) {
	f := newRouterFixture(t)
	f.cfg.Gateway.Outbox.MaxAttempts = 1
	f.cfg.Gateway.Outbox.Enabled = boolPtr(true)
	f.router = f.makeRouter(f.adapter)

	f.adapter.setFailSends(1)
	ok := f.router.deliverFinal(context.Background(), f.adapter,
		Target{Platform: "discord", ChatID: "chat-once"}, "answer", "")
	if ok {
		t.Fatal("deliverFinal claimed the outbox owns a delivery it already failed")
	}
	rows := outboxRows(t, f, "chat-once")
	if len(rows) != 1 || rows[0].Status != store.OutboxFailed {
		t.Fatalf("rows = %+v", rows)
	}
}
