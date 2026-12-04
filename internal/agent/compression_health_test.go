package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// seedCompressibleHistory appends enough alternating filler messages for the
// default head/tail guards to leave a compressible middle.
func seedCompressibleHistory(t *testing.T, h *harness, runner *SessionRunner) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if err := h.store.AppendMessage(ctx, &store.Message{
			SessionID: runner.SessionID(),
			Role:      role,
			Content:   fmt.Sprintf("filler %d %s", i, strings.Repeat("text ", 100)),
		}); err != nil {
			t.Fatalf("seed message %d: %v", i, err)
		}
	}
}

func summaryOK(req llm.ChatRequest) *llm.CompletionResponse {
	return &llm.CompletionResponse{
		Content: "## Decisions\n- keep going\n\n## Files Modified\n- None\n\n## Open Tasks\n- None\n\n## Key Context\n- filler",
		Usage:   llm.Usage{InputTokens: 5, OutputTokens: 5},
	}
}

// TestCompressionFailureBackoffAndAttemptCap pins P2-16's protection against a
// summarizer that keeps failing: the first failure starts a backoff that blocks
// the next automatic attempt, later failures back off longer, and no more than
// maxCompressionAttemptsPerTurn automatic passes may run in one turn.
func TestCompressionFailureBackoffAndAttemptCap(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.CompressThreshold = 0.01
	cfg.Config.ContextWindow = 2000
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	seedCompressibleHistory(t, h, runner)
	runner.lastPromptTokens = 1 << 30 // force the threshold check

	summarizer := &mockProvider{errs: map[int]error{
		0: errors.New("summarizer boom"),
		1: errors.New("summarizer boom"),
		2: errors.New("summarizer boom"),
	}}
	runner.cfg.SummaryProvider = summarizer

	var notices []string
	sink := func(ev Event) {
		if ev.Type == EventNotice {
			notices = append(notices, ev.Text)
		}
	}
	result := &TurnResult{}

	// First failure arms the 30s backoff.
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	if runner.compressFails != 1 {
		t.Fatalf("compressFails = %d, want 1", runner.compressFails)
	}
	if d := time.Until(runner.compressCooldown); d < 25*time.Second || d > 31*time.Second {
		t.Fatalf("first failure backoff = %v, want ~30s", d)
	}
	if got := countNotices(notices, "context compression skipped"); got != 1 {
		t.Fatalf("skipped notices after first failure = %d (%v), want 1", got, notices)
	}

	// While the cooldown holds, the automatic path must not call the summarizer
	// and must not repeat the notice within the same turn.
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress during cooldown: %v", err)
	}
	if got := summarizer.requestCount(); got != 1 {
		t.Fatalf("summarizer calls during cooldown = %d, want 1", got)
	}
	if got := countNotices(notices, "context compression skipped"); got != 1 {
		t.Fatalf("skipped notices within one turn = %d (%v), want 1", got, notices)
	}

	// Clearing the cooldown and starting a new turn lets the second attempt
	// through; its failure backs off longer (2m).
	runner.compressCooldown = time.Time{}
	runner.compressTurnSkips = 0
	runner.compressNoticeSent = false
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	if runner.compressFails != 2 {
		t.Fatalf("compressFails = %d, want 2", runner.compressFails)
	}
	if d := time.Until(runner.compressCooldown); d < 110*time.Second || d > 125*time.Second {
		t.Fatalf("second failure backoff = %v, want ~2m", d)
	}

	// Third attempt (new turn, cooldown cleared again) backs off 10m.
	runner.compressCooldown = time.Time{}
	runner.compressTurnSkips = 0
	runner.compressNoticeSent = false
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	if d := time.Until(runner.compressCooldown); d < 9*time.Minute || d > 10*time.Minute+30*time.Second {
		t.Fatalf("third failure backoff = %v, want ~10m", d)
	}
	if got := summarizer.requestCount(); got != 3 {
		t.Fatalf("summarizer calls = %d, want 3", got)
	}

	// Even with the cooldown cleared and the per-turn skip counter exhausted,
	// the per-turn cap blocks a fourth pass.
	runner.compressCooldown = time.Time{}
	runner.compressTurnSkips = 0
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress past the cap: %v", err)
	}
	if got := summarizer.requestCount(); got != 3 {
		t.Fatalf("summarizer calls past the cap = %d, want 3", got)
	}

	skipped := countNotices(notices, "context compression skipped")
	if skipped != 3 {
		t.Fatalf("skipped notices = %d (%v), want one per failing turn", skipped, notices)
	}
	for _, n := range notices {
		if strings.Contains(n, "context compression skipped") && !strings.Contains(n, "no action needed, do not investigate") {
			t.Fatalf("compression notice lacks the do-not-investigate hint: %q", n)
		}
	}
}

// countNotices counts notice lines containing substr.
func countNotices(notices []string, substr string) int {
	count := 0
	for _, n := range notices {
		if strings.Contains(n, substr) {
			count++
		}
	}
	return count
}

// TestCompressionTurnCooldownAndSingleNotice pins the P2-6/P2-16 turn-level
// protection: after a failed pass, the next few automatic checks in the same
// turn pass over compression even when the time backoff has expired, and the
// failure notice appears once per turn so the model does not treat a harness
// hiccup as a live problem to investigate.
func TestCompressionTurnCooldownAndSingleNotice(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.CompressThreshold = 0.01
	cfg.Config.ContextWindow = 2000
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	seedCompressibleHistory(t, h, runner)
	runner.lastPromptTokens = 1 << 30

	// Validation failures trigger the in-call retry, so each automatic pass
	// costs two summarizer requests.
	bad := func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{
			Content: "Sure, here is a quick recap.",
			Usage:   llm.Usage{InputTokens: 7, OutputTokens: 3},
		}
	}
	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{bad, bad, bad, bad, bad, bad}}
	runner.cfg.SummaryProvider = summarizer

	var notices []string
	sink := func(ev Event) {
		if ev.Type == EventNotice {
			notices = append(notices, ev.Text)
		}
	}
	result := &TurnResult{}

	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	if got := summarizer.requestCount(); got != 2 {
		t.Fatalf("summarizer calls for first pass = %d, want 2 (initial + retry)", got)
	}
	if got := countNotices(notices, "context compression skipped"); got != 1 {
		t.Fatalf("notices after first failure = %d (%v), want 1", got, notices)
	}
	if !strings.Contains(notices[0], "no action needed, do not investigate") {
		t.Fatalf("notice lacks the do-not-investigate wording: %q", notices[0])
	}

	// The time backoff expiring mid-turn must not reopen the summarizer during
	// the skipped batches.
	runner.compressCooldown = time.Time{}
	for i := 0; i < compressionFailureTurnSkips; i++ {
		if err := runner.maybeCompress(ctx, sink, result); err != nil {
			t.Fatalf("maybeCompress while skipping: %v", err)
		}
	}
	if got := summarizer.requestCount(); got != 2 {
		t.Fatalf("summarizer calls during turn skips = %d, want 2", got)
	}
	if got := countNotices(notices, "context compression skipped"); got != 1 {
		t.Fatalf("notices repeated within one turn: %d (%v)", got, notices)
	}

	// The next check after the skips is allowed through and fails again; the
	// notice stays at one for this turn.
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress after skips: %v", err)
	}
	if got := summarizer.requestCount(); got != 4 {
		t.Fatalf("summarizer calls after skips = %d, want 4", got)
	}
	if got := countNotices(notices, "context compression skipped"); got != 1 {
		t.Fatalf("second failure in one turn emitted another notice: %d (%v)", got, notices)
	}

	// A new turn resets the skip counter and the notice latch.
	runner.compressTurnSkips = 0
	runner.compressNoticeSent = false
	runner.compressCooldown = time.Time{}
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress in new turn: %v", err)
	}
	if got := countNotices(notices, "context compression skipped"); got != 2 {
		t.Fatalf("new turn did not re-emit the notice: %d (%v)", got, notices)
	}
}

// TestCompressionSuccessResetsBackoff verifies a successful pass clears the
// failure state so the next over-threshold turn may compress immediately.
func TestCompressionSuccessResetsBackoff(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.CompressThreshold = 0.01
	cfg.Config.ContextWindow = 2000
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	seedCompressibleHistory(t, h, runner)
	runner.lastPromptTokens = 1 << 30

	failing := &mockProvider{errs: map[int]error{0: errors.New("boom")}}
	runner.cfg.SummaryProvider = failing
	result := &TurnResult{}
	if err := runner.maybeCompress(ctx, nil, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	if runner.compressFails != 1 || runner.compressCooldown.IsZero() {
		t.Fatalf("failure state not armed: fails=%d cooldown=%v", runner.compressFails, runner.compressCooldown)
	}

	// A later success (cooldown manually expired, new turn) clears the backoff.
	runner.compressCooldown = time.Time{}
	runner.compressTurnAttempts = 0
	runner.compressTurnSkips = 0
	runner.compressNoticeSent = false
	ok := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{summaryOK}}
	runner.cfg.SummaryProvider = ok
	if err := runner.maybeCompress(ctx, nil, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	if got := ok.requestCount(); got != 1 {
		t.Fatalf("summarizer calls = %d, want 1", got)
	}
	if runner.compressFails != 0 || !runner.compressCooldown.IsZero() {
		t.Fatalf("success did not reset the backoff: fails=%d cooldown=%v", runner.compressFails, runner.compressCooldown)
	}
}

// TestCompressionBreakerStopsAutomaticPasses pins the no-progress breaker:
// after two consecutive passes that fold a single message into its own summary
// (no shrink), automatic compression is disabled and a notice explains why.
func TestCompressionBreakerStopsAutomaticPasses(t *testing.T) {
	runner := &SessionRunner{}
	var notices []string
	sink := func(ev Event) {
		if ev.Type == EventNotice {
			notices = append(notices, ev.Text)
		}
	}

	runner.recordCompressionSuccess(sink, &CompressionResult{CompressedCount: 1})
	if runner.compressTripped {
		t.Fatal("breaker tripped after one no-progress pass")
	}
	runner.recordCompressionSuccess(sink, &CompressionResult{CompressedCount: 1})
	if !runner.compressTripped {
		t.Fatal("breaker did not trip after two consecutive no-progress passes")
	}
	hints := 0
	for _, n := range notices {
		if strings.Contains(n, "no longer shrinking") {
			hints++
		}
	}
	if hints != 1 {
		t.Fatalf("breaker notices = %d (%v), want exactly one", hints, notices)
	}

	// A real shrink between no-progress passes prevents the trip.
	fresh := &SessionRunner{}
	fresh.recordCompressionSuccess(nil, &CompressionResult{CompressedCount: 1})
	fresh.recordCompressionSuccess(nil, &CompressionResult{CompressedCount: 5})
	if fresh.compressNoProgress != 0 {
		t.Fatalf("a shrinking pass did not reset the no-progress counter: %d", fresh.compressNoProgress)
	}

	// The trip blocks automatic compression without calling the summarizer.
	h := newHarness(t)
	ctx := context.Background()
	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.CompressThreshold = 0.01
	cfg.Config.ContextWindow = 2000
	runner2, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	seedCompressibleHistory(t, h, runner2)
	runner2.lastPromptTokens = 1 << 30
	runner2.compressTripped = true
	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{summaryOK}}
	runner2.cfg.SummaryProvider = summarizer
	if err := runner2.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	if got := summarizer.requestCount(); got != 0 {
		t.Fatalf("tripped breaker still called the summarizer %d times", got)
	}
}

// TestForceCompressBypassesBackoff pins the overflow emergency path: force
// compression ignores the failure cooldown and the breaker, because retrying an
// over-window prompt unchanged can never succeed.
func TestForceCompressBypassesBackoff(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	runner := h.newRunner(&mockProvider{}, nil)
	seedCompressibleHistory(t, h, runner)

	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{summaryOK}}
	runner.cfg.SummaryProvider = summarizer
	runner.compressCooldown = time.Now().Add(time.Hour)
	runner.compressTripped = true

	result := &TurnResult{}
	if err := runner.forceCompress(ctx, nil, result); err != nil {
		t.Fatalf("forceCompress: %v", err)
	}
	if !result.Compressed {
		t.Fatal("force compression did not mark the result compressed")
	}
	if got := summarizer.requestCount(); got != 1 {
		t.Fatalf("summarizer calls = %d, want 1", got)
	}
	if runner.compressTripped {
		t.Fatal("force compression left the breaker tripped")
	}
	if !runner.compressCooldown.IsZero() {
		t.Fatalf("force compression left a cooldown: %v", runner.compressCooldown)
	}
	if runner.compressTurnAttempts != 1 {
		t.Fatalf("force compression did not count an attempt: %d", runner.compressTurnAttempts)
	}
}

// TestWireMessagesSummaryReferenceFraming pins P2-17: a compressed summary is
// framed as reference material the model must not execute, and when no real
// user message follows it the wire ends with an explicit continuation notice.
func TestWireMessagesSummaryReferenceFraming(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	runner := h.newRunner(&mockProvider{}, nil)

	appendMsg := func(role, content string) {
		t.Helper()
		if err := h.store.AppendMessage(ctx, &store.Message{SessionID: runner.SessionID(), Role: role, Content: content}); err != nil {
			t.Fatalf("append %s: %v", role, err)
		}
	}
	appendMsg("user", "first task")
	appendMsg("assistant", "working on it")
	appendMsg("summary", "## Decisions\n- old plan")
	appendMsg("assistant", "still working")

	wire, err := runner.wireMessages(ctx, false, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	var summary *llm.Message
	for i := range wire {
		if strings.HasPrefix(wire[i].Content, "[Previous conversation summary]") {
			summary = &wire[i]
		}
	}
	if summary == nil {
		t.Fatal("summary not rendered on the wire")
	}
	for _, want := range []string{"Reference only", "Do not answer or act", "later user message"} {
		if !strings.Contains(summary.Content, want) {
			t.Fatalf("summary framing missing %q: %q", want, summary.Content)
		}
	}
	last := wire[len(wire)-1]
	if last.Role != llm.RoleUser || !strings.HasPrefix(last.Content, "[Continue]") {
		t.Fatalf("last wire message = %+v, want a continuation notice", last)
	}

	// A real user message after the summary replaces the synthetic notice.
	appendMsg("user", "latest ask")
	wire, err = runner.wireMessages(ctx, false, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	last = wire[len(wire)-1]
	// The newest user turn also carries the date note on its wire copy.
	if !strings.HasPrefix(last.Content, "latest ask") {
		t.Fatalf("last wire message = %q, want the real user message", last.Content)
	}
}

// stallProvider never emits a stream event; it only closes when its context is
// cancelled.
type stallProvider struct{}

func (p *stallProvider) Name() string { return "stall" }

func (p *stallProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		<-ctx.Done()
	}()
	return ch, nil
}

// TestCompressionIdleTimeoutPreventsHang pins the P2-18 plumbing that matters
// most: compression runs under the session mutex, so a summarizer that never
// emits must be aborted by the idle watchdog instead of wedging the session.
func TestCompressionIdleTimeoutPreventsHang(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.CompressThreshold = 0.01
	cfg.Config.ContextWindow = 2000
	cfg.IdleTimeout = 50 * time.Millisecond
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	seedCompressibleHistory(t, h, runner)
	runner.lastPromptTokens = 1 << 30
	runner.cfg.SummaryProvider = &stallProvider{}

	done := make(chan error, 1)
	go func() { done <- runner.maybeCompress(ctx, nil, &TurnResult{}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("maybeCompress: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("compression hung on a stalled summarizer despite the idle timeout")
	}
	if runner.compressFails != 1 || runner.compressCooldown.IsZero() {
		t.Fatalf("idle failure did not arm the backoff: fails=%d cooldown=%v", runner.compressFails, runner.compressCooldown)
	}
}
