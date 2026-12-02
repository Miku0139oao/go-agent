package gateway

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// outboxRows lists a chat's outbox rows.
func outboxRows(t *testing.T, f *routerFixture, chatID string) []store.OutboxEntry {
	t.Helper()
	rows, err := f.store.OutboxEntriesForChat(context.Background(), "discord", chatID)
	if err != nil {
		t.Fatalf("OutboxEntriesForChat: %v", err)
	}
	return rows
}

// rowsOfKind filters outbox rows by kind.
func rowsOfKind(rows []store.OutboxEntry, kind store.OutboxKind) []store.OutboxEntry {
	var out []store.OutboxEntry
	for _, row := range rows {
		if row.Kind == kind {
			out = append(out, row)
		}
	}
	return out
}

// fixedClock overrides a router's clock.
func fixedClock(r *Router, at time.Time) {
	r.now = func() time.Time { return at }
}

// TestDeliverPersistsAndRetries pins the core deliver path: a failed send
// leaves a pending row whose next attempt is the base backoff away (H3), and
// a fresh process with the adapter delivers it exactly once.
func TestDeliverPersistsAndRetries(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Microsecond)
	fixedClock(f.router, base)
	f.adapter.setFailSends(1)

	err := f.router.Deliver(ctx, "discord", "cron-chat", "scheduled update")
	if err == nil {
		t.Fatal("Deliver with a failing adapter returned nil")
	}
	rows := outboxRows(t, f, "cron-chat")
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.Kind != store.OutboxKindDeliver || row.Status != store.OutboxPending || row.Attempts != 1 {
		t.Fatalf("row = %+v", row)
	}
	if row.InstanceID != f.router.instanceID {
		t.Fatalf("instance = %q, want the claiming router's id", row.InstanceID)
	}
	if want := base.Add(30 * time.Second); !row.NextAttemptAt.Equal(want) {
		t.Fatalf("next_attempt_at = %v, want %v (base backoff)", row.NextAttemptAt, want)
	}

	// A restarted process (fresh instance) past the backoff retries once.
	adapter2 := newMockAdapter("discord")
	fresh := f.makeRouter(adapter2)
	fixedClock(fresh, base.Add(31*time.Second))
	fresh.processOutboxOnce(ctx)
	if got := adapter2.sentTexts(); len(got) != 1 || got[0] != "scheduled update" {
		t.Fatalf("retry sends = %q", got)
	}
	rows = outboxRows(t, f, "cron-chat")
	if rows[0].Status != store.OutboxSent {
		t.Fatalf("status after retry = %q", rows[0].Status)
	}
}

// TestDeliverUnknownPlatformKeepsRow verifies a delivery to a platform this
// process has no adapter for stays pending for a process that does, and the
// caller still sees the adapter error.
func TestDeliverUnknownPlatformKeepsRow(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Microsecond)
	fixedClock(f.router, base)

	err := f.router.Deliver(ctx, "slack", "cron-chat", "hello slack")
	if err == nil || !strings.Contains(err.Error(), "slack") {
		t.Fatalf("unknown platform error = %v", err)
	}
	rows, err := f.store.OutboxEntriesForChat(ctx, "slack", "cron-chat")
	if err != nil {
		t.Fatalf("OutboxEntriesForChat: %v", err)
	}
	if len(rows) != 1 || rows[0].Status != store.OutboxPending {
		t.Fatalf("rows = %+v", rows)
	}

	slack := newMockAdapter("slack")
	fresh := f.makeRouter(slack)
	fixedClock(fresh, base.Add(31*time.Second))
	fresh.processOutboxOnce(ctx)
	if got := slack.sentTexts(); len(got) != 1 || got[0] != "hello slack" {
		t.Fatalf("late delivery = %q", got)
	}
}

// TestFinalAnswerPersisted runs a turn on an editable adapter and asserts the
// outbox holds the final (sent, reply reference preserved) and the progress
// row (done, platform message id).
func TestFinalAnswerPersisted(t *testing.T) {
	f := newRouterFixture(t)
	ed := newEditableMockAdapter("discord")
	f.router.RegisterAdapter(ed)

	sendMessage(t, f.router, ed, "chat-final", "user-1", "hello")

	replies := ed.replyCalls()
	if len(replies) != 1 {
		t.Fatalf("reply calls = %d, want 1", len(replies))
	}
	rows := outboxRows(t, f, "chat-final")
	finals := rowsOfKind(rows, store.OutboxKindFinal)
	if len(finals) != 1 {
		t.Fatalf("final rows = %+v", finals)
	}
	final := finals[0]
	if final.Status != store.OutboxSent || final.ReplyTo != "msg-hello" || final.Body != "mock reply" {
		t.Fatalf("final row = %+v", final)
	}
	progress := rowsOfKind(rows, store.OutboxKindProgress)
	if len(progress) != 1 {
		t.Fatalf("progress rows = %+v", progress)
	}
	created := ed.createdMessages()
	if len(created) != 1 || progress[0].MessageID != "live-1" {
		t.Fatalf("progress row = %+v created = %+v", progress[0], created)
	}
	if progress[0].Status != store.OutboxDone || progress[0].Body != "" {
		t.Fatalf("progress status/body = %q/%q", progress[0].Status, progress[0].Body)
	}
}

// TestFinalAnswerSurvivesShutdown fails the final's first send; the turn still
// returns, the answer stays pending, and a restarted router delivers it once.
func TestFinalAnswerSurvivesShutdown(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Microsecond)
	fixedClock(f.router, base)
	f.adapter.setFailSends(1)

	f.send("chat-down", "answer me")

	rows := outboxRows(t, f, "chat-down")
	finals := rowsOfKind(rows, store.OutboxKindFinal)
	if len(finals) != 1 {
		t.Fatalf("final rows = %+v", finals)
	}
	if finals[0].Status != store.OutboxPending || finals[0].ReplyTo != "msg-answer me" {
		t.Fatalf("final row = %+v", finals[0])
	}

	adapter2 := newMockAdapter("discord")
	fresh := f.makeRouter(adapter2)
	fixedClock(fresh, base.Add(31*time.Second))
	fresh.processOutboxOnce(ctx)
	if got := adapter2.sentTexts(); len(got) != 1 || got[0] != "mock reply" {
		t.Fatalf("late final = %q", got)
	}
	if rows := outboxRows(t, f, "chat-down"); rowsOfKind(rows, store.OutboxKindFinal)[0].Status != store.OutboxSent {
		t.Fatalf("final not marked sent: %+v", rowsOfKind(rows, store.OutboxKindFinal))
	}
	// Exactly once: the first (failed) attempt plus the retry.
	if got := len(f.adapter.sentMessages()); got != 1 {
		t.Fatalf("original adapter sends = %d, want the one failed attempt", got)
	}
}

// seedStaleLive creates a live progress row owned by f.router without ever
// finishing it, simulating a crash mid-turn, and returns its id.
func seedStaleLive(t *testing.T, f *routerFixture, adapter *editableMockAdapter) int64 {
	t.Helper()
	f.router.RegisterAdapter(adapter)
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat-stale", UserID: "u1"}, "m", 0)
	live.ledger = f.router
	live.begin(context.Background())
	t.Cleanup(live.stopWorker)
	if live.liveRowID == 0 {
		t.Fatal("live row was not recorded")
	}
	return live.liveRowID
}

// TestStaleLiveCleanupOnRestart covers the restart sweep (H1 included: the
// owner's own sweep must never touch an in-flight progress message) and the
// delete -> edit-notice -> retry fallbacks.
func TestStaleLiveCleanupOnRestart(t *testing.T) {
	t.Run("own sweep leaves in-flight rows alone", func(t *testing.T) {
		f := newRouterFixture(t)
		adapter := newEditableMockAdapter("discord")
		seedStaleLive(t, f, adapter)

		f.router.processOutboxOnce(context.Background())
		if calls := adapter.deleteCalls(); len(calls) != 0 {
			t.Fatalf("own-instance sweep deleted %+v", calls)
		}
		if edits := adapter.editCalls(); len(edits) != 0 {
			t.Fatalf("own-instance sweep edited %+v", edits)
		}
		if rows := outboxRows(t, f, "chat-stale"); rowsOfKind(rows, store.OutboxKindProgress)[0].Status != store.OutboxLive {
			t.Fatalf("own sweep changed the row: %+v", rows)
		}
	})

	t.Run("restart deletes stale progress", func(t *testing.T) {
		f := newRouterFixture(t)
		seedStaleLive(t, f, newEditableMockAdapter("discord"))

		adapterB := newEditableMockAdapter("discord")
		fresh := f.makeRouterWith(adapterB, 0)
		fixedClock(fresh, time.Now().Add(time.Minute))
		fresh.processOutboxOnce(context.Background())

		deletes := adapterB.deleteCalls()
		if len(deletes) != 1 || deletes[0].MessageID != "live-1" {
			t.Fatalf("deletes = %+v", deletes)
		}
		rows := outboxRows(t, f, "chat-stale")
		if got := rowsOfKind(rows, store.OutboxKindProgress)[0].Status; got != store.OutboxCleaned {
			t.Fatalf("status = %q, want cleaned", got)
		}
	})

	t.Run("delete failure edits the terminal notice", func(t *testing.T) {
		f := newRouterFixture(t)
		seedStaleLive(t, f, newEditableMockAdapter("discord"))

		adapterB := newEditableMockAdapter("discord")
		adapterB.setFailDeletes(true)
		fresh := f.makeRouterWith(adapterB, 0)
		fixedClock(fresh, time.Now().Add(time.Minute))
		fresh.processOutboxOnce(context.Background())

		var sawNotice bool
		for _, edit := range adapterB.editCalls() {
			if strings.Contains(edit.Text, liveRestartNotice) {
				sawNotice = true
			}
		}
		if !sawNotice {
			t.Fatalf("no terminal-notice edit: %+v", adapterB.editCalls())
		}
		rows := outboxRows(t, f, "chat-stale")
		if got := rowsOfKind(rows, store.OutboxKindProgress)[0].Status; got != store.OutboxCleaned {
			t.Fatalf("status = %q, want cleaned", got)
		}
	})

	t.Run("failed cleanup stays live with backoff", func(t *testing.T) {
		f := newRouterFixture(t)
		seedStaleLive(t, f, newEditableMockAdapter("discord"))

		adapterB := newEditableMockAdapter("discord")
		adapterB.setFailDeletes(true)
		adapterB.setFailEdits(1)
		fresh := f.makeRouterWith(adapterB, 0)
		base := time.Now().UTC().Truncate(time.Microsecond)
		fixedClock(fresh, base)
		fresh.processOutboxOnce(context.Background())

		rows := outboxRows(t, f, "chat-stale")
		row := rowsOfKind(rows, store.OutboxKindProgress)[0]
		if row.Status != store.OutboxLive {
			t.Fatalf("status = %q, want live", row.Status)
		}
		if row.Attempts != 1 {
			t.Fatalf("attempts = %d, want 1", row.Attempts)
		}
		if !row.NextAttemptAt.After(base) {
			t.Fatalf("next_attempt_at = %v, want a future backoff", row.NextAttemptAt)
		}
	})
}

// TestOutboxRedactsBodyAndError pins that neither the stored body nor the
// stored error text can carry a registered secret.
func TestOutboxRedactsBodyAndError(t *testing.T) {
	secret := "outbox-test-secret-9f8e7d6c5b4a"
	redact.RegisterSecret(secret)
	f := newRouterFixture(t)
	f.adapter.setFailSends(1)
	f.adapter.setSendErr(errors.New("send failed for token " + secret))

	err := f.router.Deliver(context.Background(), "discord", "cron-redact", "token "+secret)
	if err == nil {
		t.Fatal("Deliver with a failing adapter returned nil")
	}
	rows := outboxRows(t, f, "cron-redact")
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	if strings.Contains(rows[0].Body, secret) || !strings.Contains(rows[0].Body, redact.Placeholder) {
		t.Fatalf("body = %q", rows[0].Body)
	}
	if strings.Contains(rows[0].LastError, secret) || !strings.Contains(rows[0].LastError, redact.Placeholder) {
		t.Fatalf("last_error = %q", rows[0].LastError)
	}
}

// TestOutboxChunksAndReplies verifies long finals are chunked: first chunk as
// a reply, the rest as plain sends, each within the chunk budget.
func TestOutboxChunksAndReplies(t *testing.T) {
	f := newRouterFixture(t)
	ed := newEditableMockAdapter("discord")
	f.router.RegisterAdapter(ed)
	long := strings.Repeat("長", 6000)

	ok := f.router.deliverFinal(context.Background(), ed,
		Target{Platform: "discord", ChatID: "chat-long", UserID: "u"}, long, "msg-1")
	if !ok {
		t.Fatal("deliverFinal fell back to the direct path")
	}
	want := ChunkText(long, liveEditMaxRunes)
	replies := ed.replyCalls()
	if len(replies) != 1 || replies[0].Text != want[0] || replies[0].ReplyTo != "msg-1" {
		t.Fatalf("reply = %+v (want first chunk)", replies)
	}
	sent := ed.sentTexts()
	if len(sent) != len(want)-1 {
		t.Fatalf("follow-up sends = %d, want %d", len(sent), len(want)-1)
	}
	for i, chunk := range sent {
		if chunk != want[i+1] {
			t.Fatalf("chunk %d mismatch", i+1)
		}
	}
	rows := outboxRows(t, f, "chat-long")
	if got := rowsOfKind(rows, store.OutboxKindFinal)[0].Status; got != store.OutboxSent {
		t.Fatalf("status = %q", got)
	}
}

// TestOutboxDisabled pins the off switch: the direct path runs once and no
// rows are written (finals and progress alike).
func TestOutboxDisabled(t *testing.T) {
	f := newRouterFixture(t)
	disabled := false
	f.cfg.Gateway.Outbox.Enabled = &disabled
	ed := newEditableMockAdapter("discord")
	f.router.RegisterAdapter(ed)

	if err := f.router.Deliver(context.Background(), "discord", "cron-off", "plain"); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if got := ed.sentTexts(); len(got) != 1 || got[0] != "plain" {
		t.Fatalf("direct delivery = %q", got)
	}
	f.send("chat-off", "hi")
	// f.send drives the original mock adapter (not editable); drive the
	// editable one to prove its direct final path also skips the outbox.
	sendMessage(t, f.router, ed, "chat-off-editable", "user-1", "hi")
	if got := ed.replyCalls(); len(got) != 1 {
		t.Fatalf("direct final = %+v", got)
	}
	for _, chat := range []string{"cron-off", "chat-off", "chat-off-editable"} {
		if rows := outboxRows(t, f, chat); len(rows) != 0 {
			t.Fatalf("rows for %s = %+v", chat, rows)
		}
	}
}

// TestOutboxZeroConfigDoesNotPanic covers M9: a hand-built zero OutboxConfig
// is clamped to the package defaults, so the worker neither panics on a zero
// ticker nor degenerates the expiry window.
func TestOutboxZeroConfigDoesNotPanic(t *testing.T) {
	f := newRouterFixture(t)
	f.cfg.Gateway.Outbox = config.OutboxConfig{}
	r := f.makeRouter(newMockAdapter("discord"))
	settings := r.outboxSettings()
	if settings.poll != outboxDefaultPoll || settings.retry != outboxDefaultRetry ||
		settings.maxBackoff != outboxDefaultMaxBackoff ||
		settings.maxAttempts != outboxDefaultMaxAttempts || settings.maxAge != outboxDefaultMaxAge {
		t.Fatalf("clamped settings = %+v", settings)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.StartOutbox(ctx)
	cancel()
	done := make(chan struct{})
	go func() {
		r.outboxWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("outbox worker did not stop")
	}
	r.processOutboxOnce(context.Background())
}

// TestOutboxWorkerStopsWithRouter proves Stop joins the outbox worker.
func TestOutboxWorkerStopsWithRouter(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newMockAdapter("discord")
	f.router.RegisterAdapter(adapter)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.router.Start(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for !adapter.isStarted() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after cancel")
	}
	waitOutbox := make(chan struct{})
	go func() {
		f.router.outboxWG.Wait()
		close(waitOutbox)
	}()
	select {
	case <-waitOutbox:
	case <-time.After(2 * time.Second):
		t.Fatal("outbox worker still running after Stop")
	}
	if f.router.outboxRunning.Load() {
		t.Fatal("outboxRunning still set after Stop")
	}
}

// TestOutboxRecordLiveDetachedFromCancel covers M3: a canceled turn context
// cannot prevent the live row insert, so the platform message remains
// sweepable after a restart.
func TestOutboxRecordLiveDetachedFromCancel(t *testing.T) {
	f := newRouterFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	id := f.router.recordLive(ctx, Target{Platform: "discord", ChatID: "chat-cancel", UserID: "u"}, "m-77")
	if id == 0 {
		t.Fatal("recordLive returned 0 under a canceled context")
	}
	rows := outboxRows(t, f, "chat-cancel")
	if len(rows) != 1 || rows[0].MessageID != "m-77" || rows[0].Status != store.OutboxLive {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].InstanceID != f.router.instanceID {
		t.Fatalf("instance = %q, want the recording router's id", rows[0].InstanceID)
	}
}

// TestCommandClearCancelsOutbox pins the /clear integration: pending
// deliveries become failed with their bodies scrubbed (H4), live progress rows
// become cleaned and their platform messages are deleted, and the reply
// reports both counts.
func TestCommandClearCancelsOutbox(t *testing.T) {
	f := newRouterFixture(t)
	ed := newEditableMockAdapter("discord")
	f.router.RegisterAdapter(ed)
	ctx := context.Background()

	if _, err := f.router.enqueueOutbox(ctx, store.OutboxEntry{
		IdemKey:  "final:clear",
		Platform: "discord",
		ChatID:   "chat-clear",
		Kind:     store.OutboxKindFinal,
		Body:     "an answer that must not survive /clear",
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if id := f.router.recordLive(ctx, Target{Platform: "discord", ChatID: "chat-clear", UserID: "user-1"}, "m-live"); id == 0 {
		t.Fatal("recordLive returned 0")
	}

	sendMessage(t, f.router, ed, "chat-clear", "user-1", "/clear")
	sendMessage(t, f.router, ed, "chat-clear", "user-1", "/clear confirm")

	reply := ed.lastText()
	if !strings.Contains(reply, "Pending deliveries canceled: 2") {
		t.Fatalf("reply missing the canceled count: %q", reply)
	}
	if !strings.Contains(reply, "Progress messages: deleted 1 of 1") {
		t.Fatalf("reply missing the progress deletion line: %q", reply)
	}
	var sawDelete bool
	for _, call := range ed.deleteCalls() {
		if call.MessageID == "m-live" {
			sawDelete = true
		}
	}
	if !sawDelete {
		t.Fatalf("progress message not deleted: %+v", ed.deleteCalls())
	}
	rows := outboxRows(t, f, "chat-clear")
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	for _, row := range rows {
		if row.Body != "" || row.MessageID != "" {
			t.Fatalf("canceled row kept content: %+v", row)
		}
		if row.LastError != "canceled by /clear" {
			t.Fatalf("last_error = %q", row.LastError)
		}
		switch row.Kind {
		case store.OutboxKindFinal:
			if row.Status != store.OutboxFailed {
				t.Fatalf("final status = %q", row.Status)
			}
		case store.OutboxKindProgress:
			if row.Status != store.OutboxCleaned {
				t.Fatalf("progress status = %q", row.Status)
			}
		}
	}
}

// TestOutboxClaimRaceSendsOnce drives Deliver's synchronous attempt against
// the worker over the same row: the atomic claim lets exactly one send win
// and the loser reports no error. Both run on one router because the
// per-tick crash reset (H2) trusts the single-gateway invariant — a second
// live instance is an invalid deployment, not a supported concurrency mode.
func TestOutboxClaimRaceSendsOnce(t *testing.T) {
	f := newRouterFixture(t)
	base := time.Now().UTC().Truncate(time.Microsecond)
	fixedClock(f.router, base)

	id, err := f.router.enqueueOutbox(context.Background(), store.OutboxEntry{
		IdemKey:  "deliver:race",
		Platform: "discord",
		ChatID:   "race-chat",
		Kind:     store.OutboxKindDeliver,
		Body:     "exactly once",
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	var deliverErr error
	go func() {
		defer wg.Done()
		deliverErr = f.router.deliverNow(context.Background(), id)
	}()
	go func() {
		defer wg.Done()
		f.router.processOutboxOnce(context.Background())
	}()
	wg.Wait()
	if deliverErr != nil {
		t.Fatalf("deliverNow: %v", deliverErr)
	}
	if total := len(f.adapter.sentMessages()); total != 1 {
		t.Fatalf("total sends = %d, want exactly 1", total)
	}
	rows := outboxRows(t, f, "race-chat")
	if len(rows) != 1 || rows[0].Status != store.OutboxSent {
		t.Fatalf("rows = %+v", rows)
	}
}
