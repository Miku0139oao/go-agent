package agent

import (
	"context"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// promptEstimate computes the runner's own size estimate of the active wire,
// exactly as the trigger check and the meter do. The caller must not hold a
// turn; the helper takes r.mu itself.
func promptEstimate(t *testing.T, runner *SessionRunner) int {
	t.Helper()
	ctx := context.Background()
	runner.mu.Lock()
	defer runner.mu.Unlock()
	wire, err := runner.wireMessages(ctx, false, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	return EstimateTokens(runner.systemPromptForEffort(runner.reasoningEffort), runner.frozenTools, wire)
}

// TestCompressRefreshesPromptTokens pins the context-meter fix: a successful
// compression pass replaces the provider-reported pre-compression prompt size
// with an estimate of the compacted history, so the TUI header (which reads
// Stats().PromptTokens) drops as soon as the pass finishes instead of waiting
// for the next model call. The assertion is exact: the stored value must equal
// a fresh estimate of the compacted wire and be strictly smaller than the
// pre-compression estimate, so estimating the wrong (pre-compression) wire
// would fail it.
func TestCompressRefreshesPromptTokens(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.ContextWindow = 1 << 20
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	seedCompressibleHistory(t, h, runner)
	runner.cfg.SummaryProvider = &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{summaryOK}}

	pre := promptEstimate(t, runner)
	if pre <= 0 {
		t.Fatalf("pre-compression estimate = %d, want positive", pre)
	}
	// Stand in for the provider's last reported prompt size.
	runner.mu.Lock()
	runner.lastPromptTokens = pre
	runner.mu.Unlock()

	res, err := runner.Compress(ctx, nil)
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if res.CompressedCount == 0 {
		t.Fatal("compression did not run; nothing to assert")
	}

	post := promptEstimate(t, runner)
	if post >= pre {
		t.Fatalf("compaction did not shrink the estimate: %d -> %d", pre, post)
	}
	runner.mu.Lock()
	got := runner.lastPromptTokens
	runner.mu.Unlock()
	if got != post {
		t.Fatalf("lastPromptTokens = %d, want the post-compression estimate %d (pre %d)", got, post, pre)
	}
	stats, err := runner.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.PromptTokens != post {
		t.Fatalf("Stats().PromptTokens = %d, want the refreshed %d", stats.PromptTokens, post)
	}
}

// TestSpliceRefreshesPromptTokens pins the same meter refresh on the
// prepare-ahead path: when the background-prepared summary is spliced into the
// history, lastPromptTokens must be re-estimated from the compacted wire
// immediately, not left at the pre-splice trigger value.
func TestSpliceRefreshesPromptTokens(t *testing.T) {
	_, runner, _ := newPrepareRunner(t, true)
	ctx := context.Background()

	runner.mu.Lock()
	runner.lastPromptTokens = 80000 // band [79200, 90000): starts the prepare
	runner.mu.Unlock()
	if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress (band): %v", err)
	}
	runner.WaitBackground()
	if peekPrepared(runner) == nil {
		t.Fatal("no prepared result published")
	}

	runner.mu.Lock()
	runner.lastPromptTokens = 95000 // past the trigger: the next call splices
	runner.mu.Unlock()
	if err := runner.maybeCompress(ctx, nil, &TurnResult{}); err != nil {
		t.Fatalf("maybeCompress (splice): %v", err)
	}

	post := promptEstimate(t, runner)
	runner.mu.Lock()
	got := runner.lastPromptTokens
	runner.mu.Unlock()
	if got >= 95000 {
		t.Fatalf("lastPromptTokens stayed at the pre-splice size: %d", got)
	}
	if got != post {
		t.Fatalf("lastPromptTokens = %d, want the post-splice estimate %d", got, post)
	}
}
