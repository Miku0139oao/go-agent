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
	cfg := r.config().Gateway.Outbox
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
	return r.cfg.Store != nil && r.config().Gateway.Outbox.IsEnabled()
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
	id, _, err := r.cfg.Store.EnqueueOutbox(pctx, e)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// deliverNow claims the row by id and performs one attempt, then records the
// outcome. A claim miss (another claimer owns delivery) is a success no-op.
func (r *Router) deliverNow(ctx context.Context, id int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := persistCtx(ctx)
	entry, ok, err := r.cfg.Store.ClaimOutbox(pctx, id, r.instanceID, r.now())
	cancel()
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	actx, acancel := context.WithTimeout(ctx, outboxFirstAttemptTimeout)
	attemptErr := r.attemptOutboxEntry(actx, entry)
	acancel()
	r.finishAttempt(ctx, entry, attemptErr)
	return attemptErr
}

// attemptOutboxEntry performs one delivery attempt for a claimed row.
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
	if e.ReplyTo != "" {
		if reply, ok := adapter.(ReplyAdapter); ok {
			if err := reply.SendTextReply(ctx, target, e.ReplyTo, chunks[0]); err == nil {
				for _, chunk := range chunks[1:] {
					if strings.TrimSpace(chunk) == "" {
						continue
					}
					if err := adapter.SendText(ctx, target, chunk); err != nil {
						return err
					}
				}
				return nil
			}
			// Reply sends can fail where plain sends succeed; fall through to
			// the plain path exactly like the direct sendFinal does.
		}
	}
	return adapter.SendText(ctx, target, body)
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
// terminal failure.
func (r *Router) finishAttempt(ctx context.Context, e store.OutboxEntry, attemptErr error) {
	settings := r.outboxSettings()
	pctx, cancel := persistCtx(ctx)
	defer cancel()
	if attemptErr == nil {
		if err := r.cfg.Store.CompleteOutbox(pctx, e.ID, r.instanceID, store.OutboxSent, "", r.now()); err != nil {
			r.logf("gateway: outbox: mark sent: %v", err)
		}
		return
	}
	msg := clipRunes(redact.Redact(attemptErr.Error()), outboxErrorMaxRunes)
	if e.Attempts >= settings.maxAttempts {
		r.logf("gateway: outbox: delivery of %s/%s failed permanently: %s", e.Platform, e.ChatID, msg)
		if err := r.cfg.Store.CompleteOutbox(pctx, e.ID, r.instanceID, store.OutboxFailed, msg, r.now()); err != nil {
			r.logf("gateway: outbox: mark failed: %v", err)
		}
		return
	}
	next := r.now().Add(outboxBackoff(e.Attempts, settings.retry, settings.maxBackoff))
	if err := r.cfg.Store.CompleteOutbox(pctx, e.ID, r.instanceID, store.OutboxPending, msg, next); err != nil {
		r.logf("gateway: outbox: schedule retry: %v", err)
	}
}

// replayOutbox runs the startup recovery pass: interrupted 'sending' rows
// owned by a dead instance return to pending and over-age rows are expired.
func (r *Router) replayOutbox(ctx context.Context) {
	if !r.outboxEnabled() {
		return
	}
	settings := r.outboxSettings()
	pctx, cancel := persistCtx(ctx)
	defer cancel()
	if n, err := r.cfg.Store.ResetOutboxSending(pctx, r.instanceID, r.now()); err != nil {
		r.logf("gateway: outbox: reset sending rows: %v", err)
	} else if n > 0 {
		r.logf("gateway: outbox: re-queued %d interrupted delivery row(s)", n)
	}
	if expired, pruned, err := r.cfg.Store.ExpireOutbox(pctx, r.now(), settings.maxAge); err != nil {
		r.logf("gateway: outbox: expire rows: %v", err)
	} else if expired > 0 || pruned > 0 {
		r.logf("gateway: outbox: expired %d row(s), pruned %d", expired, pruned)
	}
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

	pctx, cancel := persistCtx(ctx)
	if n, err := r.cfg.Store.ResetOutboxSending(pctx, r.instanceID, now); err != nil {
		r.logf("gateway: outbox: reset sending rows: %v", err)
	} else if n > 0 {
		r.logf("gateway: outbox: re-queued %d interrupted delivery row(s)", n)
	}
	if expired, pruned, err := r.cfg.Store.ExpireOutbox(pctx, now, settings.maxAge); err != nil {
		r.logf("gateway: outbox: expire rows: %v", err)
	} else if expired > 0 || pruned > 0 {
		r.logf("gateway: outbox: expired %d row(s), pruned %d", expired, pruned)
	}
	cancel()

	if len(r.adapterList()) == 0 {
		return
	}

	cctx, ccancel := persistCtx(ctx)
	claimed, err := r.cfg.Store.ClaimDueOutbox(cctx, r.instanceID, now, outboxClaimBatch)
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
	stale, err := r.cfg.Store.StaleOutboxLive(sctx, r.instanceID, r.now(), outboxClaimBatch)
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
			if err := r.cfg.Store.CloseOutboxLive(wctx, e.ID, e.InstanceID, store.OutboxCleaned, ""); err != nil {
				r.logf("gateway: outbox: close stale live row: %v", err)
			}
		} else {
			msg := clipRunes(redact.Redact(delErr.Error()), outboxErrorMaxRunes)
			next := r.now().Add(outboxBackoff(e.Attempts+1, settings.retry, settings.maxBackoff))
			if err := r.cfg.Store.RetryOutboxLive(wctx, e.ID, msg, next); err != nil {
				r.logf("gateway: outbox: retry stale live row: %v", err)
			}
		}
		wcancel()
	}
}

// outboxLoop is the retry worker. It returns immediately when the outbox is
// disabled and exits when ctx ends; a second concurrent loop for the same
// router is refused (Start and StartOutbox may race).
func (r *Router) outboxLoop(ctx context.Context) {
	if !r.outboxEnabled() {
		return
	}
	if !r.outboxRunning.CompareAndSwap(false, true) {
		return
	}
	defer r.outboxRunning.Store(false)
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
	if !r.outboxEnabled() {
		return
	}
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
	id, err := r.cfg.Store.RecordOutboxLive(pctx, store.OutboxEntry{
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
	if err := r.cfg.Store.CloseOutboxLive(pctx, rowID, r.instanceID, status, ""); err != nil {
		r.logf("gateway: outbox: close live row: %v", err)
	}
}

// deliverFinal persists a final answer and performs the first delivery
// attempt. It reports whether the row was enqueued; when it was, retries own
// the outcome and nothing is sent twice here.
func (r *Router) deliverFinal(ctx context.Context, adapter Adapter, target Target, text, replyTo string) bool {
	if adapter == nil || !r.outboxEnabled() {
		return false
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
		return false
	}
	if err := r.deliverNow(ctx, id); err != nil {
		r.logf("gateway: outbox: first final attempt failed (retry scheduled): %v", err)
	}
	return true
}

// replyFinal sends a final answer through the outbox when it is available,
// falling back to the fire-and-forget reply otherwise.
func (r *Router) replyFinal(ctx context.Context, adapter Adapter, target Target, text, replyTo string) {
	if r.deliverFinal(ctx, adapter, target, text, replyTo) {
		return
	}
	r.reply(ctx, adapter, target, text)
}
