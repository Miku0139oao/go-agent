package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func outboxEntry(key string, kind OutboxKind) OutboxEntry {
	return OutboxEntry{
		IdemKey:  key,
		Platform: "discord",
		ChatID:   "chan-1",
		UserID:   "user-1",
		Kind:     kind,
		Body:     "answer text",
		ReplyTo:  "msg-1",
	}
}

// TestOutboxEnqueueIdempotency pins the idem_key contract: a duplicate enqueue
// returns the same row with inserted=false, distinct keys add rows, and a zero
// NextAttemptAt defaults to now (claimable immediately).
func TestOutboxEnqueueIdempotency(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	id1, inserted, err := s.EnqueueOutbox(ctx, outboxEntry("final:1", OutboxKindFinal))
	if err != nil || !inserted || id1 == 0 {
		t.Fatalf("first enqueue = %d, %v, %v", id1, inserted, err)
	}
	id2, inserted, err := s.EnqueueOutbox(ctx, outboxEntry("final:1", OutboxKindFinal))
	if err != nil || inserted || id2 != id1 {
		t.Fatalf("duplicate enqueue = %d, %v, %v (want id %d, false)", id2, inserted, err, id1)
	}
	id3, inserted, err := s.EnqueueOutbox(ctx, outboxEntry("final:2", OutboxKindFinal))
	if err != nil || !inserted || id3 == id1 {
		t.Fatalf("second key = %d, %v, %v", id3, inserted, err)
	}

	claimed, ok, err := s.ClaimOutbox(ctx, id1, "inst", testTime())
	if err != nil || !ok {
		t.Fatalf("claim zero-next row: %v, %v", ok, err)
	}
	if claimed.Status != OutboxSending || claimed.Attempts != 1 || claimed.InstanceID != "inst" {
		t.Fatalf("claimed = %+v", claimed)
	}
	if got := claimed.NextAttemptAt; got.IsZero() {
		t.Fatal("next_attempt_at defaulted to zero")
	}
}

// TestOutboxClaimDueOrdering exercises the due scan: future rows are skipped,
// ordering is (next_attempt_at, id), the limit is honored, attempts increment,
// and progress rows are never claimed.
func TestOutboxClaimDueOrdering(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := testTime()

	late := outboxEntry("late", OutboxKindDeliver)
	late.NextAttemptAt = now.Add(time.Minute)
	if _, _, err := s.EnqueueOutbox(ctx, late); err != nil {
		t.Fatalf("enqueue late: %v", err)
	}
	first := outboxEntry("first", OutboxKindFinal)
	first.NextAttemptAt = now.Add(-time.Minute)
	if _, _, err := s.EnqueueOutbox(ctx, first); err != nil {
		t.Fatalf("enqueue first: %v", err)
	}
	second := outboxEntry("second", OutboxKindFinal)
	second.NextAttemptAt = now.Add(-2 * time.Minute)
	if _, _, err := s.EnqueueOutbox(ctx, second); err != nil {
		t.Fatalf("enqueue second: %v", err)
	}
	live := outboxEntry("live:srv:42", OutboxKindProgress)
	live.MessageID = "42"
	if _, err := s.RecordOutboxLive(ctx, live); err != nil {
		t.Fatalf("record live: %v", err)
	}

	unlimited, err := s.ClaimDueOutbox(ctx, "inst", now, 10)
	if err != nil {
		t.Fatalf("ClaimDueOutbox: %v", err)
	}
	if len(unlimited) != 2 {
		t.Fatalf("claimed %d rows, want 2", len(unlimited))
	}
	if unlimited[0].IdemKey != "second" || unlimited[1].IdemKey != "first" {
		t.Fatalf("order = %q, %q (want second, first)", unlimited[0].IdemKey, unlimited[1].IdemKey)
	}
	if unlimited[0].Attempts != 1 || unlimited[0].Status != OutboxSending || unlimited[0].InstanceID != "inst" {
		t.Fatalf("claimed row = %+v", unlimited[0])
	}
	// A second tick claims nothing: due rows moved to sending and the future
	// row is not due.
	if again, err := s.ClaimDueOutbox(ctx, "inst", now, 10); err != nil || len(again) != 0 {
		t.Fatalf("second claim = %d, %v", len(again), err)
	}

	third := outboxEntry("third", OutboxKindFinal)
	third.NextAttemptAt = now.Add(-3 * time.Minute)
	if _, _, err := s.EnqueueOutbox(ctx, third); err != nil {
		t.Fatalf("enqueue third: %v", err)
	}
	limited, err := s.ClaimDueOutbox(ctx, "inst", now, 1)
	if err != nil || len(limited) != 1 || limited[0].IdemKey != "third" {
		t.Fatalf("limited claim = %+v, %v", limited, err)
	}
}

// TestOutboxClaimByID pins single-delivery claims: a second claim of a sending
// row returns ok=false and does not bump attempts.
func TestOutboxClaimByID(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	id, _, err := s.EnqueueOutbox(ctx, outboxEntry("final:x", OutboxKindFinal))
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	entry, ok, err := s.ClaimOutbox(ctx, id, "a", testTime())
	if err != nil || !ok || entry.Attempts != 1 {
		t.Fatalf("first claim = %+v, %v, %v", entry, ok, err)
	}
	if _, ok, err := s.ClaimOutbox(ctx, id, "b", testTime()); err != nil || ok {
		t.Fatalf("second claim = %v, %v (want false)", ok, err)
	}
}

// TestOutboxCompleteGuards pins the complete/cancel race: CompleteOutbox only
// updates a row still sending and owned by the completing instance, so a
// /clear-canceled row or one claimed by another instance is never revived.
func TestOutboxCompleteGuards(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	id, _, err := s.EnqueueOutbox(ctx, outboxEntry("final:g", OutboxKindFinal))
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	now := testTime()
	if _, ok, err := s.ClaimOutbox(ctx, id, "owner", now); err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	// Wrong instance: no-op.
	if err := s.CompleteOutbox(ctx, id, "other", OutboxSent, "", now); err != nil {
		t.Fatalf("CompleteOutbox(other): %v", err)
	}
	entries := mustListOutbox(t, s)
	if entries[0].Status != OutboxSending {
		t.Fatalf("foreign complete changed status to %q", entries[0].Status)
	}
	// Right instance: sent.
	if err := s.CompleteOutbox(ctx, id, "owner", OutboxSent, "", now); err != nil {
		t.Fatalf("CompleteOutbox(owner): %v", err)
	}
	entries = mustListOutbox(t, s)
	if entries[0].Status != OutboxSent {
		t.Fatalf("status = %q, want sent", entries[0].Status)
	}
	// Already terminated: a late complete is a silent no-op.
	if err := s.CompleteOutbox(ctx, id, "owner", OutboxFailed, "late", now); err != nil {
		t.Fatalf("late CompleteOutbox: %v", err)
	}
	if got := mustListOutbox(t, s)[0].Status; got != OutboxSent {
		t.Fatalf("late complete changed status to %q", got)
	}
}

func mustListOutbox(t *testing.T, s *Store) []OutboxEntry {
	t.Helper()
	entries, err := s.dueOutboxForTest(context.Background())
	if err != nil {
		t.Fatalf("list outbox: %v", err)
	}
	return entries
}

// dueOutboxForTest lists all rows regardless of status for assertions.
func (s *Store) dueOutboxForTest(ctx context.Context) ([]OutboxEntry, error) {
	if err := s.ensureOutbox(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+outboxColumns+` FROM gateway_outbox ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []OutboxEntry
	for rows.Next() {
		entry, err := scanOutboxEntry(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// TestOutboxExpireAndPrune verifies expiry scrubs bodies, fails stale
// pending/sending/live rows, prunes old terminal rows, and leaves fresh rows
// alone.
func TestOutboxExpireAndPrune(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := testTime()
	old := now.Add(-48 * time.Hour)

	stale := outboxEntry("stale", OutboxKindFinal)
	stale.CreatedAt = old
	stale.NextAttemptAt = old
	if _, _, err := s.EnqueueOutbox(ctx, stale); err != nil {
		t.Fatalf("enqueue stale: %v", err)
	}
	staleLive := outboxEntry("live:old:1", OutboxKindProgress)
	staleLive.MessageID = "old-1"
	staleLive.CreatedAt = old
	if _, err := s.RecordOutboxLive(ctx, staleLive); err != nil {
		t.Fatalf("record stale live: %v", err)
	}
	fresh, _, err := s.EnqueueOutbox(ctx, outboxEntry("fresh", OutboxKindFinal))
	if err != nil {
		t.Fatalf("enqueue fresh: %v", err)
	}
	done, _, err := s.EnqueueOutbox(ctx, outboxEntry("done", OutboxKindFinal))
	if err != nil {
		t.Fatalf("enqueue done: %v", err)
	}
	if _, ok, err := s.ClaimOutbox(ctx, done, "inst", now); err != nil || !ok {
		t.Fatalf("claim done: %v, %v", ok, err)
	}
	if err := s.CompleteOutbox(ctx, done, "inst", OutboxSent, "", now); err != nil {
		t.Fatalf("complete done: %v", err)
	}
	// Backdate the terminal row so the prune pass picks it up.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE gateway_outbox SET updated_at = ? WHERE id = ?`, formatDBTime(old), done); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	expired, pruned, err := s.ExpireOutbox(ctx, now, 24*time.Hour)
	if err != nil {
		t.Fatalf("ExpireOutbox: %v", err)
	}
	if expired != 2 {
		t.Fatalf("expired = %d, want 2", expired)
	}
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}
	var staleBody, staleStatus, liveMessage string
	if err := s.db.QueryRowContext(ctx,
		`SELECT body, status FROM gateway_outbox WHERE idem_key = 'stale'`).Scan(&staleBody, &staleStatus); err != nil {
		t.Fatalf("stale row: %v", err)
	}
	if staleBody != "" || staleStatus != string(OutboxFailed) {
		t.Fatalf("stale row body=%q status=%q", staleBody, staleStatus)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT message_id FROM gateway_outbox WHERE idem_key = 'live:old:1'`).Scan(&liveMessage); err != nil {
		t.Fatalf("live row: %v", err)
	}
	if liveMessage != "" {
		t.Fatalf("expired live row kept message id %q", liveMessage)
	}
	var freshStatus string
	if err := s.db.QueryRowContext(ctx,
		`SELECT status FROM gateway_outbox WHERE id = ?`, fresh).Scan(&freshStatus); err != nil {
		t.Fatalf("fresh row: %v", err)
	}
	if freshStatus != string(OutboxPending) {
		t.Fatalf("fresh row status = %q", freshStatus)
	}
}

// TestOutboxLiveLifecycle covers RecordOutboxLive/Close/Retry/Stale/Reset.
func TestOutboxLiveLifecycle(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := testTime()

	live := outboxEntry("", OutboxKindProgress)
	live.MessageID = "m-1"
	live.InstanceID = "inst-a"
	id, err := s.RecordOutboxLive(ctx, live)
	if err != nil || id == 0 {
		t.Fatalf("RecordOutboxLive = %d, %v", id, err)
	}
	// H1: the owning instance's sweep must never list its own live row.
	stale, err := s.StaleOutboxLive(ctx, "inst-a", now.Add(time.Hour), 10)
	if err != nil || len(stale) != 0 {
		t.Fatalf("own-instance stale = %d, %v (want 0)", len(stale), err)
	}
	stale, err = s.StaleOutboxLive(ctx, "inst-b", now.Add(time.Hour), 10)
	if err != nil || len(stale) != 1 || stale[0].MessageID != "m-1" {
		t.Fatalf("foreign stale = %+v, %v", stale, err)
	}
	// A future next_attempt_at hides the row from the sweeper.
	if err := s.RetryOutboxLive(ctx, id, "delete failed", now.Add(time.Hour)); err != nil {
		t.Fatalf("RetryOutboxLive: %v", err)
	}
	stale, err = s.StaleOutboxLive(ctx, "inst-b", now, 10)
	if err != nil || len(stale) != 0 {
		t.Fatalf("not-yet-due stale = %d, %v", len(stale), err)
	}
	// Closing requires the row's owning instance and status=live.
	if err := s.CloseOutboxLive(ctx, id, "inst-b", OutboxCleaned, ""); err != nil {
		t.Fatalf("CloseOutboxLive(wrong owner): %v", err)
	}
	if got := mustOutboxStatus(t, s, id); got != OutboxLive {
		t.Fatalf("foreign close changed status to %q", got)
	}
	if err := s.CloseOutboxLive(ctx, id, "inst-a", OutboxCleaned, ""); err != nil {
		t.Fatalf("CloseOutboxLive: %v", err)
	}
	if got := mustOutboxStatus(t, s, id); got != OutboxCleaned {
		t.Fatalf("status = %q, want cleaned", got)
	}
	// A terminal progress row cannot be retried or re-closed.
	if err := s.RetryOutboxLive(ctx, id, "again", now); err != nil {
		t.Fatalf("retry cleaned row: %v", err)
	}
	if err := s.CloseOutboxLive(ctx, id, "inst-a", OutboxDone, ""); err != nil {
		t.Fatalf("close cleaned row: %v", err)
	}
	if got := mustOutboxStatus(t, s, id); got != OutboxCleaned {
		t.Fatalf("terminal row revived as %q", got)
	}

	// H2: ResetOutboxSending returns other-instance sending rows to pending,
	// never the current instance's.
	sendKey, _, err := s.EnqueueOutbox(ctx, outboxEntry("send-a", OutboxKindFinal))
	if err != nil {
		t.Fatalf("enqueue send-a: %v", err)
	}
	if _, ok, err := s.ClaimOutbox(ctx, sendKey, "inst-a", now); err != nil || !ok {
		t.Fatalf("claim send-a: %v, %v", ok, err)
	}
	ownKey, _, err := s.EnqueueOutbox(ctx, outboxEntry("send-b", OutboxKindFinal))
	if err != nil {
		t.Fatalf("enqueue send-b: %v", err)
	}
	if _, ok, err := s.ClaimOutbox(ctx, ownKey, "inst-b", now); err != nil || !ok {
		t.Fatalf("claim send-b: %v, %v", ok, err)
	}
	n, err := s.ResetOutboxSending(ctx, "inst-b", now)
	if err != nil || n != 1 {
		t.Fatalf("ResetOutboxSending = %d, %v (want 1)", n, err)
	}
	if got := mustOutboxStatus(t, s, sendKey); got != OutboxPending {
		t.Fatalf("foreign sending row = %q, want pending", got)
	}
	if got := mustOutboxStatus(t, s, ownKey); got != OutboxSending {
		t.Fatalf("own sending row = %q, want sending", got)
	}
}

func mustOutboxStatus(t *testing.T, s *Store, id int64) OutboxStatus {
	t.Helper()
	entries := mustListOutbox(t, s)
	for _, e := range entries {
		if e.ID == id {
			return e.Status
		}
	}
	t.Fatalf("outbox row %d not found", id)
	return ""
}

// TestCancelChatOutbox pins H4: cancel scrubs bodies and message ids for the
// chat, cleans live progress rows, fails deliveries, and leaves other chats
// untouched.
func TestCancelChatOutbox(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	id, _, err := s.EnqueueOutbox(ctx, outboxEntry("final:c", OutboxKindFinal))
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	progress := outboxEntry("", OutboxKindProgress)
	progress.MessageID = "m-9"
	if _, err := s.RecordOutboxLive(ctx, progress); err != nil {
		t.Fatalf("record live: %v", err)
	}
	other := outboxEntry("final:other", OutboxKindFinal)
	other.ChatID = "chan-2"
	other.Body = "keep me"
	if _, _, err := s.EnqueueOutbox(ctx, other); err != nil {
		t.Fatalf("enqueue other: %v", err)
	}

	ids, err := s.ChatOutboxProgressIDs(ctx, "discord", "chan-1")
	if err != nil || len(ids) != 1 || ids[0] != "m-9" {
		t.Fatalf("progress ids = %v, %v", ids, err)
	}

	n, err := s.CancelChatOutbox(ctx, "discord", "chan-1")
	if err != nil || n != 2 {
		t.Fatalf("CancelChatOutbox = %d, %v (want 2)", n, err)
	}
	entries := mustListOutbox(t, s)
	for _, e := range entries {
		if e.ChatID != "chan-1" {
			if e.Body != "keep me" {
				t.Fatalf("other chat body = %q", e.Body)
			}
			continue
		}
		if e.Body != "" || e.MessageID != "" {
			t.Fatalf("canceled row kept body=%q message=%q", e.Body, e.MessageID)
		}
		if e.Kind == OutboxKindProgress && e.Status != OutboxCleaned {
			t.Fatalf("progress status = %q, want cleaned", e.Status)
		}
		if e.Kind != OutboxKindProgress && e.Status != OutboxFailed {
			t.Fatalf("delivery status = %q, want failed", e.Status)
		}
		if e.LastError != "canceled by /clear" {
			t.Fatalf("last_error = %q", e.LastError)
		}
	}
	if got := mustOutboxStatus(t, s, id); got != OutboxFailed {
		t.Fatalf("final status = %q", got)
	}
	if ids, err := s.ChatOutboxProgressIDs(ctx, "discord", "chan-1"); err != nil || len(ids) != 0 {
		t.Fatalf("progress ids after cancel = %v, %v", ids, err)
	}
}

// TestOutboxSchemaOnFreshAndLegacyStore runs every public method first (reads
// included) against :memory: and a legacy file database that never saw the
// outbox DDL.
func TestOutboxSchemaOnFreshAndLegacyStore(t *testing.T) {
	ctx := context.Background()
	now := testTime()

	for _, tc := range []struct {
		name string
		open func(t *testing.T) *Store
	}{
		{":memory:", func(t *testing.T) *Store { return openTestStore(t) }},
		{"legacy file", func(t *testing.T) *Store {
			path := filepath.Join(t.TempDir(), "legacy.db")
			// Create a database without the outbox table first.
			seed, err := Open(path)
			if err != nil {
				t.Fatalf("Open legacy: %v", err)
			}
			if _, err := seed.db.ExecContext(ctx, `DROP TABLE IF EXISTS gateway_outbox`); err != nil {
				t.Fatalf("drop: %v", err)
			}
			if err := seed.Close(); err != nil {
				t.Fatalf("close seed: %v", err)
			}
			s, err := Open(path)
			if err != nil {
				t.Fatalf("reopen legacy: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.open(t)
			// Reads first: these must create the schema themselves.
			if _, err := s.StaleOutboxLive(ctx, "inst", now, 5); err != nil {
				t.Fatalf("StaleOutboxLive: %v", err)
			}
			if _, err := s.ChatOutboxProgressIDs(ctx, "discord", "c"); err != nil {
				t.Fatalf("ChatOutboxProgressIDs: %v", err)
			}
			if _, err := s.ClaimDueOutbox(ctx, "inst", now, 5); err != nil {
				t.Fatalf("ClaimDueOutbox: %v", err)
			}
			id, _, err := s.EnqueueOutbox(ctx, outboxEntry("k", OutboxKindFinal))
			if err != nil {
				t.Fatalf("EnqueueOutbox: %v", err)
			}
			if _, ok, err := s.ClaimOutbox(ctx, id, "inst", now); err != nil || !ok {
				t.Fatalf("ClaimOutbox: %v, %v", ok, err)
			}
			if err := s.CompleteOutbox(ctx, id, "inst", OutboxSent, "", now); err != nil {
				t.Fatalf("CompleteOutbox: %v", err)
			}
			live := outboxEntry("", OutboxKindProgress)
			live.MessageID = "m"
			liveID, err := s.RecordOutboxLive(ctx, live)
			if err != nil {
				t.Fatalf("RecordOutboxLive: %v", err)
			}
			if _, err := s.ResetOutboxSending(ctx, "inst", now); err != nil {
				t.Fatalf("ResetOutboxSending: %v", err)
			}
			if err := s.RetryOutboxLive(ctx, liveID, "x", now); err != nil {
				t.Fatalf("RetryOutboxLive: %v", err)
			}
			if err := s.CloseOutboxLive(ctx, liveID, "", OutboxCleaned, ""); err != nil {
				t.Fatalf("CloseOutboxLive: %v", err)
			}
			if _, _, err := s.ExpireOutbox(ctx, now, time.Hour); err != nil {
				t.Fatalf("ExpireOutbox: %v", err)
			}
			if _, err := s.CancelChatOutbox(ctx, "discord", "c"); err != nil {
				t.Fatalf("CancelChatOutbox: %v", err)
			}
		})
	}
}
