package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// newPrepareRunner builds a runner with a compressible history and a
// summarizer provider. With a 100000-token window and a 0.9 threshold, the
// trigger is 90000 tokens and the prepare band starts at 79200; tests
// position the prompt with lastPromptTokens.
func newPrepareRunner(t *testing.T, prepare bool) (*harness, *SessionRunner, *mockProvider) {
	t.Helper()
	h := newHarness(t)
	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.Compression.PrepareAhead = prepare
	cfg.Config.ContextWindow = 100000
	cfg.Config.CompressThreshold = 0.9
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	// The runner-local override wins over the built-in model window table.
	runner.contextWindowOverride = 100000
	seedCompressibleHistory(t, h, runner)
	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		summaryOK, summaryOK, summaryOK, summaryOK,
	}}
	runner.cfg.SummaryProvider = summarizer
	return h, runner, summarizer
}

// waitPrepareState polls the preparer under its own mutex.
func waitPrepareState(t *testing.T, runner *SessionRunner, cond func(p *compressionPreparer) bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runner.prepare.mu.Lock()
		ok := cond(&runner.prepare)
		runner.prepare.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("prepare state did not reach the expected condition")
}

func peekPrepared(runner *SessionRunner) *PreparedCompression {
	runner.prepare.mu.Lock()
	defer runner.prepare.mu.Unlock()
	return runner.prepare.result
}

// TestPrepareAheadDisabledByDefault pins that the feature is inert unless the
// config key is set.
func TestPrepareAheadDisabledByDefault(t *testing.T) {
	_, runner, summarizer := newPrepareRunner(t, false)
	runner.lastPromptTokens = 80000
	if err := runner.maybeCompress(context.Background(), nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	runner.WaitBackground()
	if got := summarizer.requestCount(); got != 0 {
		t.Fatalf("prepare ran while disabled: %d call(s)", got)
	}
	if peekPrepared(runner) != nil {
		t.Fatal("disabled prepare published a result")
	}
}

// TestPrepareAheadStartsInBandAndSplices is the end-to-end path: the band
// starts a background pass without changing history, and the trigger consumes
// the result without a second summarizer call.
func TestPrepareAheadStartsInBandAndSplices(t *testing.T) {
	h, runner, summarizer := newPrepareRunner(t, true)
	ctx := context.Background()
	var events []Event
	sink := func(ev Event) { events = append(events, ev) }
	result := &TurnResult{}

	runner.lastPromptTokens = 80000 // band [79200, 90000)
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	runner.WaitBackground()
	if got := summarizer.requestCount(); got != 1 {
		t.Fatalf("prepare calls = %d, want 1", got)
	}
	prep := peekPrepared(runner)
	if prep == nil {
		t.Fatal("no prepared result published")
	}
	if result.Compressed {
		t.Fatal("the band pass compressed history")
	}
	sid := runner.SessionID()
	if got := len(activeMessages(t, h, sid)); got != 20 {
		t.Fatalf("prepare changed history: %d active", got)
	}

	runner.lastPromptTokens = 95000 // past the trigger
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress trigger: %v", err)
	}
	if got := summarizer.requestCount(); got != 1 {
		t.Fatalf("splice called the summarizer again: %d calls", got)
	}
	if !result.Compressed {
		t.Fatal("splice did not mark the turn compressed")
	}
	if got, want := len(activeMessages(t, h, sid)), 20-len(prep.SpanIDs)+1; got != want {
		t.Fatalf("active after splice = %d, want %d", got, want)
	}
	var compressedEvent bool
	for _, ev := range events {
		if ev.Type == EventCompressed {
			compressedEvent = true
		}
	}
	if !compressedEvent {
		t.Fatal("no EventCompressed for the spliced pass")
	}
}

// TestPrepareAheadSpliceKeepsGrownTail appends messages between prepare and
// trigger (tool batches) and still splices the prepared span.
func TestPrepareAheadSpliceKeepsGrownTail(t *testing.T) {
	h, runner, summarizer := newPrepareRunner(t, true)
	ctx := context.Background()
	result := &TurnResult{}

	runner.lastPromptTokens = 80000
	if err := runner.maybeCompress(ctx, nil, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	runner.WaitBackground()
	prep := peekPrepared(runner)
	if prep == nil {
		t.Fatal("no prepared result")
	}
	sid := runner.SessionID()
	for i, role := range []string{"user", "assistant", "user", "assistant"} {
		if err := h.store.AppendMessage(ctx, &store.Message{
			SessionID: sid, Role: role, Content: fmt.Sprintf("grown %d", i),
		}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	runner.lastPromptTokens = 95000
	if err := runner.maybeCompress(ctx, nil, result); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if got := summarizer.requestCount(); got != 1 {
		t.Fatalf("grown-tail splice fell back inline: %d calls", got)
	}
	if !result.Compressed {
		t.Fatal("grown-tail splice did not compress")
	}
	after := activeMessages(t, h, sid)
	if want := 24 - len(prep.SpanIDs) + 1; len(after) != want {
		t.Fatalf("active = %d, want %d", len(after), want)
	}
	var grownActive bool
	for _, m := range after {
		if m.Content == "grown 3" {
			grownActive = true
		}
	}
	if !grownActive {
		t.Fatal("grown tail lost a message")
	}
}

// TestPrepareAheadStaleSpanFallsBackInline mutates history after prepare: the
// splice must refuse and the inline pass must run exactly once, without a
// failure notice.
func TestPrepareAheadStaleSpanFallsBackInline(t *testing.T) {
	h, runner, summarizer := newPrepareRunner(t, true)
	ctx := context.Background()
	var notices []string
	sink := func(ev Event) {
		if ev.Type == EventNotice {
			notices = append(notices, ev.Text)
		}
	}
	result := &TurnResult{}

	runner.lastPromptTokens = 80000
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	runner.WaitBackground()
	prep := peekPrepared(runner)
	if prep == nil {
		t.Fatal("no prepared result")
	}
	sid := runner.SessionID()
	// A foreign compaction rewrites part of the prepared span.
	if _, err := h.store.CompressMessages(ctx, sid, []int64{prep.SpanIDs[0]},
		"## Decisions\n- foreign compaction", prep.SummarySeq); err != nil {
		t.Fatalf("foreign CompressMessages: %v", err)
	}

	runner.lastPromptTokens = 95000
	if err := runner.maybeCompress(ctx, sink, result); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if got := summarizer.requestCount(); got != 2 {
		t.Fatalf("inline fallback calls = %d, want 2 total", got)
	}
	if !result.Compressed {
		t.Fatal("inline fallback did not compress")
	}
	for _, n := range notices {
		if strings.Contains(n, "context compression skipped") {
			t.Fatalf("stale splice surfaced a failure notice: %v", notices)
		}
	}
	var summaries []string
	for _, m := range activeMessages(t, h, sid) {
		if m.Role == "summary" {
			summaries = append(summaries, m.Content)
		}
	}
	// The inline pass may fold the foreign summary into its own span, so at
	// least one active summary must be the inline one.
	var inline bool
	for _, s := range summaries {
		if strings.Contains(s, "## Decisions\n- keep going") {
			inline = true
		}
	}
	if !inline {
		t.Fatalf("inline summary missing: %v", summaries)
	}
}

// TestPrepareAheadRespectsBreakerAndCooldown pins the 0984b18 gates.
func TestPrepareAheadRespectsBreakerAndCooldown(t *testing.T) {
	_, runner, summarizer := newPrepareRunner(t, true)
	ctx := context.Background()

	runner.compressTripped = true
	runner.lastPromptTokens = 80000
	if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress (tripped): %v", err)
	}
	runner.WaitBackground()
	if got := summarizer.requestCount(); got != 0 {
		t.Fatalf("prepare ran while tripped: %d", got)
	}

	runner.compressTripped = false
	runner.compressCooldown = time.Now().Add(time.Minute)
	if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress (cooldown): %v", err)
	}
	runner.WaitBackground()
	if got := summarizer.requestCount(); got != 0 {
		t.Fatalf("prepare ran during cooldown: %d", got)
	}
}

// TestPrepareAheadFailureBackoff verifies a failed prepare arms its own
// 30s/2m/10m ladder without touching the inline path.
func TestPrepareAheadFailureBackoff(t *testing.T) {
	_, runner, summarizer := newPrepareRunner(t, true)
	summarizer.errs = map[int]error{0: errors.New("summarizer boom")}
	ctx := context.Background()

	runner.lastPromptTokens = 80000
	if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	runner.WaitBackground()
	if got := summarizer.requestCount(); got != 1 {
		t.Fatalf("failed prepare calls = %d, want 1", got)
	}
	if peekPrepared(runner) != nil {
		t.Fatal("failed prepare published a result")
	}
	runner.prepare.mu.Lock()
	fails, cooldown := runner.prepare.fails, runner.prepare.cooldown
	runner.prepare.mu.Unlock()
	if fails != 1 {
		t.Fatalf("prepare fails = %d, want 1", fails)
	}
	if d := time.Until(cooldown); d < 25*time.Second || d > 31*time.Second {
		t.Fatalf("prepare backoff = %v, want ~30s", d)
	}

	// A second band check within the cooldown must not call the summarizer.
	if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress during prepare cooldown: %v", err)
	}
	runner.WaitBackground()
	if got := summarizer.requestCount(); got != 1 {
		t.Fatalf("prepare retried during cooldown: %d", got)
	}
}

// TestPrepareAheadPerTurnCap bounds prepare starts per turn at two.
func TestPrepareAheadPerTurnCap(t *testing.T) {
	_, runner, summarizer := newPrepareRunner(t, true)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		runner.lastPromptTokens = 80000
		if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
			t.Fatalf("maybeCompress %d: %v", i, err)
		}
		runner.WaitBackground()
		if runner.takePreparedCompression() == nil {
			t.Fatalf("prepare %d did not publish", i)
		}
	}
	runner.lastPromptTokens = 80000
	if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress third: %v", err)
	}
	runner.WaitBackground()
	if got := summarizer.requestCount(); got != 2 {
		t.Fatalf("prepare calls = %d, want the per-turn cap of 2", got)
	}

	// A new turn resets the cap counter.
	runner.prepareTurnAttempts = 0
	if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress after reset: %v", err)
	}
	runner.WaitBackground()
	if got := summarizer.requestCount(); got != 3 {
		t.Fatalf("prepare calls after reset = %d, want 3", got)
	}
}

// TestPrepareAheadCancelOnTurnEnd verifies an in-flight pass is canceled when
// the turn ends and WaitBackground still returns promptly.
func TestPrepareAheadCancelOnTurnEnd(t *testing.T) {
	_, runner, _ := newPrepareRunner(t, true)
	runner.cfg.SummaryProvider = &stallProvider{}
	ctx := context.Background()

	runner.lastPromptTokens = 80000
	if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	waitPrepareState(t, runner, func(p *compressionPreparer) bool { return p.inFlight })

	runner.cancelPreparedCompression()
	done := make(chan struct{})
	go func() {
		runner.WaitBackground()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("prepare did not stop after the turn ended")
	}
	if peekPrepared(runner) != nil {
		t.Fatal("canceled prepare published a result")
	}
	runner.prepare.mu.Lock()
	fails := runner.prepare.fails
	runner.prepare.mu.Unlock()
	if fails != 0 {
		t.Fatalf("cancellation armed the failure ladder (fails=%d)", fails)
	}
}

// gatedSummaryProvider stalls its first request until the context is canceled,
// so the trigger can race an in-flight prepare; later requests answer normally.
type gatedSummaryProvider struct {
	release chan struct{}
	mu      sync.Mutex
	calls   int
}

func newGatedSummaryProvider() *gatedSummaryProvider {
	return &gatedSummaryProvider{release: make(chan struct{})}
}

func (p *gatedSummaryProvider) Name() string { return "gated-summary" }

func (p *gatedSummaryProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *gatedSummaryProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	call := p.calls
	p.calls++
	p.mu.Unlock()
	if call == 0 {
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		if err := ctx.Err(); err != nil {
			ch <- llm.StreamEvent{Type: llm.EventError, Err: err}
			return
		}
		resp := summaryOK(req)
		ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: resp.Content}
		usage := resp.Usage
		ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: &usage}
		ch <- llm.StreamEvent{Type: llm.EventDone, FinishReason: "stop"}
	}()
	return ch, nil
}

// TestPrepareAheadSupersededAtTrigger races the trigger against an in-flight
// prepare: the prepared pass is canceled, the inline path runs once, and the
// late result is discarded.
func TestPrepareAheadSupersededAtTrigger(t *testing.T) {
	h, runner, _ := newPrepareRunner(t, true)
	summarizer := newGatedSummaryProvider()
	runner.cfg.SummaryProvider = summarizer
	ctx := context.Background()
	result := &TurnResult{}

	runner.lastPromptTokens = 80000
	if err := runner.maybeCompress(ctx, nil, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	waitPrepareState(t, runner, func(p *compressionPreparer) bool { return p.inFlight })
	deadline := time.Now().Add(3 * time.Second)
	for summarizer.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := summarizer.count(); got != 1 {
		t.Fatalf("prepare requests = %d, want 1", got)
	}

	runner.lastPromptTokens = 95000
	if err := runner.maybeCompress(ctx, nil, result); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	close(summarizer.release)
	runner.WaitBackground()

	if got := summarizer.count(); got != 2 {
		t.Fatalf("summary requests = %d, want prepare + inline", got)
	}
	if !result.Compressed {
		t.Fatal("inline fallback did not compress")
	}
	if peekPrepared(runner) != nil {
		t.Fatal("superseded prepare published after the trigger")
	}
	var summaries []string
	for _, m := range activeMessages(t, h, runner.SessionID()) {
		if m.Role == "summary" {
			summaries = append(summaries, m.Content)
		}
	}
	if len(summaries) != 1 || !strings.Contains(summaries[0], "## Decisions\n- keep going") {
		t.Fatalf("stored summaries = %v", summaries)
	}
}

// TestPrepareAheadUsageRecordedOnce checks that the prepare pass records usage
// in the session counters and the splice does not add it again.
func TestPrepareAheadUsageRecordedOnce(t *testing.T) {
	h, runner, _ := newPrepareRunner(t, true)
	ctx := context.Background()
	result := &TurnResult{}
	sid := runner.SessionID()

	runner.lastPromptTokens = 80000
	if err := runner.maybeCompress(ctx, nil, result); err != nil {
		t.Fatalf("maybeCompress: %v", err)
	}
	runner.WaitBackground()
	sess, err := h.store.GetSession(ctx, sid)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.InputTokens != 5 || sess.OutputTokens != 5 {
		t.Fatalf("usage after prepare = %d/%d, want 5/5", sess.InputTokens, sess.OutputTokens)
	}

	runner.lastPromptTokens = 95000
	if err := runner.maybeCompress(ctx, nil, result); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	sess, err = h.store.GetSession(ctx, sid)
	if err != nil {
		t.Fatalf("GetSession after splice: %v", err)
	}
	if sess.InputTokens != 5 || sess.OutputTokens != 5 {
		t.Fatalf("splice double-recorded usage: %d/%d", sess.InputTokens, sess.OutputTokens)
	}
}
