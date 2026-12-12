package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// Outbox tunables. Zero-valued gateway.outbox settings are clamped to these
// (M9: a hand-built RouterConfig gets a working loop instead of a panic from
// time.NewTicker(0)).
const (
	outboxClaimBatch          = 20
	outboxSendTimeout         = 30 * time.Second
	outboxFirstAttemptTimeout = 10 * time.Second
	outboxPersistTimeout      = 5 * time.Second
	outboxBodyMaxBytes        = 1 << 20 // 1 MiB; above any realistic max_tokens output
	outboxErrorMaxRunes       = 300

	outboxDefaultPoll        = 5 * time.Second
	outboxDefaultRetry       = 30 * time.Second
	outboxDefaultMaxBackoff  = 1800 * time.Second
	outboxDefaultMaxAttempts = 8
	outboxDefaultMaxAge      = 24 * time.Hour
)

// liveRestartNotice neutralizes a progress message that could not be deleted;
// cleanupProgress (in-turn) and the restart sweep share this one wording.
const liveRestartNotice = "⚠️ 本輪已結束，答案見下"

// outboxSettings is the effective, clamped gateway.outbox configuration.
type outboxSettings struct {
	poll        time.Duration
	retry       time.Duration
	maxBackoff  time.Duration
	maxAttempts int
	maxAge      time.Duration
}

// outboxSettings returns the effective outbox settings, clamping non-positive
// values to the package defaults so a zero GatewayConfig cannot panic the
// ticker or degenerate the expiry window.
func (r *Router) outboxSettings() outboxSettings {
	cfg := r.configFor(&r.primary).Gateway.Outbox
	out := outboxSettings{
		poll:        outboxDefaultPoll,
		retry:       outboxDefaultRetry,
		maxBackoff:  outboxDefaultMaxBackoff,
		maxAttempts: outboxDefaultMaxAttempts,
		maxAge:      outboxDefaultMaxAge,
	}
	if cfg.PollSecs > 0 {
		out.poll = time.Duration(cfg.PollSecs) * time.Second
	}
	if cfg.RetrySecs > 0 {
		out.retry = time.Duration(cfg.RetrySecs) * time.Second
	}
	if cfg.MaxBackoffSecs > 0 {
		out.maxBackoff = time.Duration(cfg.MaxBackoffSecs) * time.Second
	}
	if out.maxBackoff < out.retry {
		out.maxBackoff = out.retry
	}
	if cfg.MaxAttempts > 0 {
		out.maxAttempts = cfg.MaxAttempts
	}
	if cfg.MaxAgeHours > 0 {
		out.maxAge = time.Duration(cfg.MaxAgeHours) * time.Hour
	}
	return out
}

// outboxEnabled reports whether the delivery outbox is active: it needs a
// store to persist to and gateway.outbox.enabled not set to false.
func (r *Router) outboxEnabled() bool {
	return r.deliveryStore != nil && r.configFor(&r.primary).Gateway.Outbox.IsEnabled()
}

// New outbox keys: stable identity where one exists (live rows, turn finals),
// random per enqueue for cron/webhook deliveries, which carry no caller key.
func newOutboxKey(kind store.OutboxKind) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s:%d", kind, time.Now().UnixNano())
	}
	return string(kind) + ":" + hex.EncodeToString(b[:])
}

// newInstanceID returns the 16-hex-character identifier recorded on claimed
// and live outbox rows so the restarted process can tell its own rows from a
// dead process's.
func newInstanceID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// outboxBackoff returns base*2^(attempt-1), capped at max. attempt is the
// claimed attempt count (1 after the first claim).
func outboxBackoff(attempt int, base, max time.Duration) time.Duration {
	if base <= 0 {
		base = outboxDefaultRetry
	}
	if max <= 0 {
		max = outboxDefaultMaxBackoff
	}
	if max < base {
		max = base
	}
	if attempt < 1 {
		attempt = 1
	}
	d := base
	for i := 1; i < attempt; i++ {
		if d >= max/2 {
			return max
		}
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// clipRunes truncates s to max runes (multi-byte safe), marking the cut.
func clipRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(runes[:max-1]) + "…"
}

// persistCtx returns a context that survives caller cancellation for one
// bounded persistence write, so a /stop or shutdown cannot drop a row.
func persistCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), outboxPersistTimeout)
}

// enqueueOutbox redacts and caps e.Body, fills identity/status defaults and
// inserts the row. It returns an error (without inserting) when the body is
// above the cap, letting callers fall back to a direct send instead of
// silently truncating an answer.
func (r *Router) enqueueOutbox(ctx context.Context, e store.OutboxEntry) (int64, error) {
	body := redact.Redact(e.Body)
	if len(body) > outboxBodyMaxBytes {
		return 0, fmt.Errorf("gateway: outbox body of %d bytes exceeds the %d-byte cap", len(body), outboxBodyMaxBytes)
	}
	if strings.TrimSpace(e.IdemKey) == "" {
		e.IdemKey = newOutboxKey(e.Kind)
	}
	if e.Status == "" {
		e.Status = store.OutboxPending
	}
	e.Body = body
	e.InstanceID = r.instanceID
	now := r.now()
	if e.NextAttemptAt.IsZero() {
		e.NextAttemptAt = now
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = now
	}
	pctx, cancel := persistCtx(ctx)
	defer cancel()
	id, _, err := r.deliveryStore.EnqueueOutbox(pctx, e)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// deliverNow claims the row by id and performs one attempt, then records the
// outcome. A claim miss (another claimer owns delivery) is a success no-op.
func (r *Router) deliverNow(ctx context.Context, id int64) error {
	_, _, err := r.deliverNowOutcome(ctx, id)
	return err
}

// deliverNowOutcome is deliverNow plus whether this call claimed and attempted
// the row, and whether it reached a final state: sent, or failed with no
// retries left. Callers that would otherwise never hear about the failure
// (replyFinal) use it to fall back to a direct send; callers that only care
// whether the content is in the channel now (the feedback prompt gating) use
// claimed together with err.
func (r *Router) deliverNowOutcome(ctx context.Context, id int64) (claimed, terminal bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := persistCtx(ctx)
	entry, ok, err := r.deliveryStore.ClaimOutbox(pctx, id, r.instanceID, r.now())
	cancel()
	if err != nil {
		return false, false, err
	}
	if !ok {
		return false, false, nil
	}
	actx, acancel := context.WithTimeout(ctx, outboxFirstAttemptTimeout)
	attemptErr := r.attemptOutboxEntry(actx, entry)
	acancel()
	return true, r.finishAttempt(ctx, entry, attemptErr), attemptErr
}

// attemptOutboxEntry performs one delivery attempt for a claimed row. A row
// whose answer was split into several chunks resumes at the first chunk not yet
// delivered, so a retry after a partial failure never repeats earlier text.
func (r *Router) attemptOutboxEntry(ctx context.Context, e store.OutboxEntry) error {
	adapter, ok := r.Adapter(e.Platform)
	if !ok {
		return fmt.Errorf("gateway: no adapter registered for platform %q", e.Platform)
	}
	target := Target{Platform: e.Platform, ChatID: e.ChatID, UserID: e.UserID}
	if e.Kind == store.OutboxKindProgress {
		return r.cleanupProgressMessage(ctx, adapter, target, e.MessageID)
	}
	body := redact.Redact(e.Body)
	if strings.TrimSpace(body) == "" {
		// Nothing to send (should not happen for final/deliver): treat as
		// sent rather than retrying forever.
		return nil
	}
	chunks := ChunkText(body, liveEditMaxRunes)
	if len(chunks) == 0 {
		chunks = []string{body}
	}
	sent := e.SentChunks
	if sent < 0 {
		sent = 0
	}
	if sent >= len(chunks) {
		// An earlier attempt delivered everything but died before recording it.
		// Re-sending would duplicate the answer.
		return nil
	}
	reply, canReply := adapter.(ReplyAdapter)
	for i := sent; i < len(chunks); i++ {
		if strings.TrimSpace(chunks[i]) == "" {
			// Advance the cursor over an empty chunk instead of renumbering the
			// rest, so a later resume still lines up with the chunker.
			r.recordOutboxChunks(ctx, e, i+1)
			continue
		}
		var err error
		if i == 0 && e.ReplyTo != "" && canReply {
			// Reply sends can fail where plain sends succeed; fall back to the
			// plain path for this chunk exactly like the direct send.
			if replyErr := reply.SendTextReply(ctx, target, e.ReplyTo, chunks[i]); replyErr == nil {
				err = nil
			} else {
				err = adapter.SendText(ctx, target, chunks[i])
			}
		} else {
			err = adapter.SendText(ctx, target, chunks[i])
		}
		if err != nil {
			return err
		}
		r.recordOutboxChunks(ctx, e, i+1)
	}
	return nil
}

// recordOutboxChunks persists the chunk cursor after one successful send. A
// failure here only risks repeating that chunk on a later retry, so it is
// logged rather than failing a delivery that already reached the user.
func (r *Router) recordOutboxChunks(ctx context.Context, e store.OutboxEntry, chunks int) {
	if e.ID == 0 || r.deliveryStore == nil {
		return
	}
	pctx, cancel := persistCtx(ctx)
	defer cancel()
	if err := r.deliveryStore.RecordOutboxChunks(pctx, e.ID, r.instanceID, chunks); err != nil {
		r.logf("gateway: outbox: record sent chunks: %v", err)
	}
}

// cleanupProgressMessage removes a progress message, falling back to editing
// the terminal notice when the platform cannot delete it.
func (r *Router) cleanupProgressMessage(ctx context.Context, adapter Adapter, target Target, messageID string) error {
	if strings.TrimSpace(messageID) == "" {
		return nil
	}
	if deleter, ok := adapter.(DeleteAdapter); ok {
		if err := deleter.DeleteText(ctx, target, messageID); err == nil {
			return nil
		}
	}
	if editor, ok := adapter.(EditableAdapter); ok {
		if err := editor.EditText(ctx, target, messageID, liveRestartNotice); err == nil {
			return nil
		} else {
			return err
		}
	}
	return errors.New("gateway: adapter cannot clean progress messages")
}

// finishAttempt records the outcome of one claimed attempt: sent on success,
// a scheduled retry with exponential backoff while attempts remain, or a
// terminal failure. It reports whether the row reached a final state, so a
// caller that just performed the first attempt knows no retry will follow.
func (r *Router) finishAttempt(ctx context.Context, e store.OutboxEntry, attemptErr error) bool {
	settings := r.outboxSettings()
	pctx, cancel := persistCtx(ctx)
	defer cancel()
	if attemptErr == nil {
		if err := r.deliveryStore.CompleteOutbox(pctx, e.ID, r.instanceID, store.OutboxSent, "", r.now()); err != nil {
			r.logf("gateway: outbox: mark sent: %v", err)
		}
		return true
	}
	msg := clipRunes(redact.Redact(attemptErr.Error()), outboxErrorMaxRunes)
	if e.Attempts >= settings.maxAttempts {
		r.logf("gateway: outbox: delivery of %s/%s failed permanently: %s", e.Platform, e.ChatID, msg)
		if err := r.deliveryStore.CompleteOutbox(pctx, e.ID, r.instanceID, store.OutboxFailed, msg, r.now()); err != nil {
			// The row is still "sending", so a restart's ResetOutboxSending will
			// re-queue it. Do NOT report a terminal state: the caller would send
			// directly now and the worker would send again later.
			r.logf("gateway: outbox: mark failed: %v", err)
			return false
		}
		return true
	}
	next := r.now().Add(outboxBackoff(e.Attempts, settings.retry, settings.maxBackoff))
	if err := r.deliveryStore.CompleteOutbox(pctx, e.ID, r.instanceID, store.OutboxPending, msg, next); err != nil {
		r.logf("gateway: outbox: schedule retry: %v", err)
	}
	return false
}

// maintainOutbox runs the store-only half of a worker tick: crash reset and
// expiry/prune. It runs even when the outbox is disabled (one pass at
// startup) so rows written while it was enabled cannot accumulate forever
// after an operator turns the feature off.
func (r *Router) maintainOutbox(ctx context.Context) {
	if r.deliveryStore == nil {
		return
	}
	settings := r.outboxSettings()
	now := r.now()
	pctx, cancel := persistCtx(ctx)
	defer cancel()
	if n, err := r.deliveryStore.ResetOutboxSending(pctx, r.instanceID, now); err != nil {
		r.logf("gateway: outbox: reset sending rows: %v", err)
	} else if n > 0 {
		r.logf("gateway: outbox: re-queued %d interrupted delivery row(s)", n)
	}
	if expired, pruned, err := r.deliveryStore.ExpireOutbox(pctx, now, settings.maxAge); err != nil {
		r.logf("gateway: outbox: expire rows: %v", err)
	} else if expired > 0 || pruned > 0 {
		r.logf("gateway: outbox: expired %d row(s), pruned %d", expired, pruned)
	}
	// Feedback prompts share state.db with the outbox: prune rows past their
	// retention so unrated prompts (and their question excerpts) do not grow
	// forever in chats that never /clear.
	if n, err := r.deliveryStore.PruneGatewayFeedback(pctx, now.Add(-gatewayFeedbackRetention)); err != nil {
		r.logf("gateway: feedback: prune rows: %v", err)
	} else if n > 0 {
		r.logf("gateway: feedback: pruned %d row(s)", n)
	}
}

// replayOutbox is the startup recovery pass (crash reset plus expiry).
func (r *Router) replayOutbox(ctx context.Context) {
	r.maintainOutbox(ctx)
}

// processOutboxOnce runs one worker tick: crash recovery, expiry, one batch
// of due deliveries, then one sweep of stale live progress messages. With no
// adapter registered (cron-only or webhook-only processes) it performs only
// the maintenance half: rows stay pending for a process that has the adapter,
// and expiry keeps the table bounded.
func (r *Router) processOutboxOnce(ctx context.Context) {
	if !r.outboxEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	settings := r.outboxSettings()
	now := r.now()

	r.maintainOutbox(ctx)

	if len(r.adapterList()) == 0 {
		return
	}

	cctx, ccancel := persistCtx(ctx)
	claimed, err := r.deliveryStore.ClaimDueOutbox(cctx, r.instanceID, now, outboxClaimBatch)
	ccancel()
	if err != nil {
		r.logf("gateway: outbox: claim due: %v", err)
		return
	}
	for _, e := range claimed {
		actx, acancel := context.WithTimeout(ctx, outboxSendTimeout)
		attemptErr := r.attemptOutboxEntry(actx, e)
		acancel()
		r.finishAttempt(ctx, e, attemptErr)
	}

	sctx, scancel := persistCtx(ctx)
	stale, err := r.deliveryStore.StaleOutboxLive(sctx, r.instanceID, r.now(), outboxClaimBatch)
	scancel()
	if err != nil {
		r.logf("gateway: outbox: stale live scan: %v", err)
		return
	}
	for _, e := range stale {
		actx, acancel := context.WithTimeout(ctx, outboxSendTimeout)
		delErr := r.attemptOutboxEntry(actx, e)
		acancel()
		wctx, wcancel := persistCtx(ctx)
		if delErr == nil {
			// The closer passes the row's own owner: the stale sweep runs on
			// a restarted instance while the row belongs to the dead one.
			if err := r.deliveryStore.CloseOutboxLive(wctx, e.ID, e.InstanceID, store.OutboxCleaned, ""); err != nil {
				r.logf("gateway: outbox: close stale live row: %v", err)
			}
		} else {
			msg := clipRunes(redact.Redact(delErr.Error()), outboxErrorMaxRunes)
			next := r.now().Add(outboxBackoff(e.Attempts+1, settings.retry, settings.maxBackoff))
			if err := r.deliveryStore.RetryOutboxLive(wctx, e.ID, msg, next); err != nil {
				r.logf("gateway: outbox: retry stale live row: %v", err)
			}
		}
		wcancel()
	}
}

// outboxLoop is the retry worker. When the outbox is disabled it runs one
// maintenance-only pass (so old rows do not strand) and stops; otherwise it
// recovers crashed rows and ticks until ctx ends. A second concurrent loop
// for the same router is refused (Start and StartOutbox may race).
func (r *Router) outboxLoop(ctx context.Context) {
	if !r.outboxRunning.CompareAndSwap(false, true) {
		return
	}
	defer r.outboxRunning.Store(false)
	if !r.outboxEnabled() {
		r.maintainOutbox(ctx)
		return
	}
	r.replayOutbox(ctx)
	ticker := time.NewTicker(r.outboxSettings().poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.processOutboxOnce(ctx)
		}
	}
}

// startOutboxLoop starts the single outbox worker for ctx.
func (r *Router) startOutboxLoop(ctx context.Context) {
	r.outboxWG.Add(1)
	go func() {
		defer r.outboxWG.Done()
		r.outboxLoop(ctx)
	}()
}

// StartOutbox runs the outbox retry and maintenance loop until ctx is done.
// Start already runs it when the router is started normally; call StartOutbox
// only for processes that construct a Router without Start (cron-only
// gateways, webhook-only servers), where it keeps the table bounded and
// retries deliveries whenever an adapter is present.
func (r *Router) StartOutbox(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.startOutboxLoop(ctx)
}

// recordLive persists the platform id of the live progress message (liveLedger).
// It is detached from turn cancellation (M3) so a /stop racing the insert
// cannot leave an orphaned "working" message the restart sweep will never
// find. A failed insert returns 0 and the turn proceeds unpersisted.
func (r *Router) recordLive(ctx context.Context, target Target, messageID string) int64 {
	if !r.outboxEnabled() || strings.TrimSpace(messageID) == "" {
		return 0
	}
	pctx, cancel := persistCtx(ctx)
	defer cancel()
	id, err := r.deliveryStore.RecordOutboxLive(pctx, store.OutboxEntry{
		Platform:   target.Platform,
		ChatID:     target.ChatID,
		UserID:     target.UserID,
		MessageID:  messageID,
		InstanceID: r.instanceID,
		CreatedAt:  r.now(),
	})
	if err != nil {
		r.logf("gateway: outbox: record live message: %v", err)
		return 0
	}
	return id
}

// closeLive marks a live progress row done (cleaned=false) or cleaned
// (cleaned=true). Row id 0 (persistence failed) is a no-op (M10).
func (r *Router) closeLive(ctx context.Context, rowID int64, cleaned bool) {
	if rowID == 0 || !r.outboxEnabled() {
		return
	}
	status := store.OutboxDone
	if cleaned {
		status = store.OutboxCleaned
	}
	pctx, cancel := persistCtx(ctx)
	defer cancel()
	if err := r.deliveryStore.CloseOutboxLive(pctx, rowID, r.instanceID, status, ""); err != nil {
		r.logf("gateway: outbox: close live row: %v", err)
	}
}

// deliverFinal persists a final answer and performs the first delivery
// attempt. enqueued reports whether the row was persisted; when it was,
// retries own the outcome and nothing is sent twice here. deliveredNow reports
// whether this call actually put the answer in the channel (a retryable first
// failure schedules a retry and leaves it false), so callers that decorate the
// answer — the feedback prompt — can wait until it exists.
func (r *Router) deliverFinal(ctx context.Context, adapter Adapter, target Target, text, replyTo string) (enqueued, deliveredNow bool) {
	if adapter == nil || !r.outboxEnabled() {
		return false, false
	}
	key := newOutboxKey(store.OutboxKindFinal)
	if replyTo != "" {
		// Stable identity per triggering message: an enqueue repeated for
		// the same turn is a no-op instead of a second copy.
		key = "final:" + target.Platform + ":" + target.ChatID + ":" + replyTo
	}
	id, err := r.enqueueOutbox(ctx, store.OutboxEntry{
		IdemKey:  key,
		Platform: target.Platform,
		ChatID:   target.ChatID,
		UserID:   target.UserID,
		Kind:     store.OutboxKindFinal,
		Body:     text,
		ReplyTo:  replyTo,
	})
	if err != nil {
		r.logf("gateway: outbox: enqueue final: %v", err)
		return false, false
	}
	if claimed, terminal, err := r.deliverNowOutcome(ctx, id); err != nil {
		if terminal {
			// No retry will follow, so the answer is lost unless the caller
			// falls back to a direct send.
			r.logf("gateway: outbox: final delivery failed permanently: %v", err)
			return false, false
		}
		r.logf("gateway: outbox: first final attempt failed (retry scheduled): %v", err)
		return true, false
	} else if claimed {
		return true, true
	}
	// Enqueued but not claimed here: the outbox worker may have taken the row
	// between our enqueue and claim. Wait briefly for its outcome so that race
	// does not cost the rating prompt on an answer that is about to land.
	return true, r.waitOutboxSent(ctx, id)
}

// outboxPollAttempts/outboxPollInterval bound waitOutboxSent's poll for the
// worker's outcome. Variables so tests can shorten the wait.
var (
	outboxPollAttempts = 15
	outboxPollInterval = 200 * time.Millisecond
)

// waitOutboxSent polls a just-enqueued row whose claim was lost to the outbox
// worker and reports whether it reached "sent". The wait is bounded and
// strictly informational: false means "not in the channel now" (the prompt is
// skipped), never that the answer failed — retries still own it.
func (r *Router) waitOutboxSent(ctx context.Context, id int64) bool {
	for i := 0; i < outboxPollAttempts; i++ {
		status, err := r.deliveryStore.OutboxStatusByID(ctx, id)
		if err != nil {
			r.logf("gateway: outbox: poll final status: %v", err)
			return false
		}
		switch status {
		case store.OutboxSent:
			return true
		case store.OutboxFailed, store.OutboxPending:
			// Failed rows keep a scheduled retry (or are terminal); either way
			// the answer is not in the channel right now.
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(outboxPollInterval):
		}
	}
	return false
}

// replyFinal sends a final answer through the outbox when it is available,
// falling back to the fire-and-forget reply otherwise.
func (r *Router) replyFinal(ctx context.Context, adapter Adapter, target Target, text, replyTo string) {
	if enqueued, _ := r.deliverFinal(ctx, adapter, target, text, replyTo); enqueued {
		return
	}
	r.reply(ctx, adapter, target, text)
}
