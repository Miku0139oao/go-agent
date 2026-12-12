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
	ok, _ := f.router.deliverFinal(context.Background(), f.adapter,
		Target{Platform: "discord", ChatID: "chat-once"}, "answer", "")
	if ok {
		t.Fatal("deliverFinal claimed the outbox owns a delivery it already failed")
	}
	rows := outboxRows(t, f, "chat-once")
	if len(rows) != 1 || rows[0].Status != store.OutboxFailed {
		t.Fatalf("rows = %+v", rows)
	}
}

// TestFinalReportsPendingRetry pins the (enqueued, deliveredNow) mapping: a
// retryable first failure leaves the answer out of the channel, so a feedback
// prompt must not be posted for it; a delivered first attempt reports true.
func TestFinalReportsPendingRetry(t *testing.T) {
	f := newRouterFixture(t)
	f.cfg.Gateway.Outbox.Enabled = boolPtr(true)
	f.router = f.makeRouter(f.adapter)
	ctx := context.Background()

	f.adapter.setFailSends(1)
	enqueued, delivered := f.router.deliverFinal(ctx, f.adapter,
		Target{Platform: "discord", ChatID: "chat-retry"}, "answer", "")
	if !enqueued || delivered {
		t.Fatalf("retryable failure = enqueued %v delivered %v, want true/false", enqueued, delivered)
	}
	rows := outboxRows(t, f, "chat-retry")
	if len(rows) != 1 || rows[0].Status != store.OutboxPending {
		t.Fatalf("rows = %+v", rows)
	}

	enqueued, delivered = f.router.deliverFinal(ctx, f.adapter,
		Target{Platform: "discord", ChatID: "chat-sent"}, "answer 2", "")
	if !enqueued || !delivered {
		t.Fatalf("successful attempt = enqueued %v delivered %v, want true/true", enqueued, delivered)
	}
}

// TestWaitOutboxSent pins the claim-miss poll: a row still in "sending" is
// polled until the worker finishes instead of being written off on the first
// look, and a row that never finishes is reported false within the bound.
func TestWaitOutboxSent(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	const worker = "worker-1"

	enqueue := func(key string) int64 {
		id, inserted, err := f.store.EnqueueOutbox(ctx, store.OutboxEntry{
			IdemKey: key, Platform: "discord", ChatID: "chat-poll",
			UserID: "u", Kind: store.OutboxKindFinal, Body: "answer",
		})
		if err != nil || !inserted {
			t.Fatalf("enqueue %s: inserted=%v err=%v", key, inserted, err)
		}
		return id
	}

	// Already terminal: sent is delivered, failed is not.
	sentID := enqueue("poll-sent")
	if _, ok, err := f.store.ClaimOutbox(ctx, sentID, worker, now); err != nil || !ok {
		t.Fatalf("claim sent row: ok=%v err=%v", ok, err)
	}
	if err := f.store.CompleteOutbox(ctx, sentID, worker, store.OutboxSent, "", now); err != nil {
		t.Fatalf("complete sent: %v", err)
	}
	if !f.router.waitOutboxSent(ctx, sentID) {
		t.Fatal("sent row reported not delivered")
	}

	failedID := enqueue("poll-failed")
	if _, ok, err := f.store.ClaimOutbox(ctx, failedID, worker, now); err != nil || !ok {
		t.Fatalf("claim failed row: ok=%v err=%v", ok, err)
	}
	if err := f.store.CompleteOutbox(ctx, failedID, worker, store.OutboxFailed, "boom", now); err != nil {
		t.Fatalf("complete failed: %v", err)
	}
	if f.router.waitOutboxSent(ctx, failedID) {
		t.Fatal("failed row reported delivered")
	}

	// The claim race's actual state: the worker owns a "sending" row for a
	// moment. The poll must wait for the transition, not give up on the first
	// read.
	slowID := enqueue("poll-sending")
	if _, ok, err := f.store.ClaimOutbox(ctx, slowID, worker, now); err != nil || !ok {
		t.Fatalf("claim slow row: ok=%v err=%v", ok, err)
	}
	go func() {
		time.Sleep(250 * time.Millisecond)
		_ = f.store.CompleteOutbox(context.Background(), slowID, worker, store.OutboxSent, "", time.Now().UTC())
	}()
	if !f.router.waitOutboxSent(ctx, slowID) {
		t.Fatal("row that finished after the first look reported not delivered")
	}

	// A row stuck in "sending" (crashed worker) is reported false once the
	// bounded wait expires.
	oldAttempts, oldInterval := outboxPollAttempts, outboxPollInterval
	outboxPollAttempts, outboxPollInterval = 3, 20*time.Millisecond
	t.Cleanup(func() { outboxPollAttempts, outboxPollInterval = oldAttempts, oldInterval })

	stuckID := enqueue("poll-stuck")
	if _, ok, err := f.store.ClaimOutbox(ctx, stuckID, worker, now); err != nil || !ok {
		t.Fatalf("claim stuck row: ok=%v err=%v", ok, err)
	}
	if f.router.waitOutboxSent(ctx, stuckID) {
		t.Fatal("stuck sending row reported delivered")
	}
}

// TestFinalPollsClaimLostToWorker drives the real claim-miss branch: the
// outbox already holds this turn's answer under the same idem key (the worker
// delivered it first), so deliverFinal loses the claim and must report the
// answer as delivered instead of skipping the rating prompt.
func TestFinalPollsClaimLostToWorker(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()
	const chat, replyTo = "chat-claim-race", "msg-race"

	id, inserted, err := f.store.EnqueueOutbox(ctx, store.OutboxEntry{
		IdemKey:  "final:discord:" + chat + ":" + replyTo,
		Platform: "discord", ChatID: chat, UserID: "u",
		Kind: store.OutboxKindFinal, Body: "answer",
	})
	if err != nil || !inserted {
		t.Fatalf("pre-enqueue: inserted=%v err=%v", inserted, err)
	}
	const worker = "worker-1"
	now := time.Now().UTC()
	if _, ok, err := f.store.ClaimOutbox(ctx, id, worker, now); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	if err := f.store.CompleteOutbox(ctx, id, worker, store.OutboxSent, "", now); err != nil {
		t.Fatalf("complete: %v", err)
	}

	enqueued, delivered := f.router.deliverFinal(ctx, f.adapter,
		Target{Platform: "discord", ChatID: chat, UserID: "u"}, "answer", replyTo)
	if !enqueued || !delivered {
		t.Fatalf("claim lost to a sent row = enqueued %v delivered %v, want true/true", enqueued, delivered)
	}
	if got := f.adapter.sentTexts(); len(got) != 0 {
		t.Fatalf("deliverFinal sent the answer again: %q", got)
	}
}
