package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// seedSessionUSD records a ledger row for sessionID with the given cost.
func seedSessionUSD(t *testing.T, h *harness, sessionID string, usd float64) {
	t.Helper()
	if err := h.store.RecordUsage(context.Background(), store.UsageEntry{
		Profile: "default", Source: "cli", SessionID: sessionID,
		Provider: "mock", Model: "gpt-4o", EstimatedUSD: usd,
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
}

func TestBudgetPauseRefusesModelCall(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	provider := &mockProvider{}
	cfg := h.cfg(provider, nil)
	cfg.Config.Budget.SessionUSDLimit = 0.01
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	seedSessionUSD(t, h, runner.SessionID(), 0.05)

	_, err = runner.RunTurn(ctx, "hello", nil)
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("err = %v, want ErrBudgetExceeded", err)
	}
	if !strings.Contains(err.Error(), "session budget") {
		t.Fatalf("err = %v, want the session budget reason", err)
	}
	if got := provider.requestCount(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 (call refused)", got)
	}
}

func TestBudgetWarnContinuesAndNoticesOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("hello there"),
		textReply("again"),
	}}
	cfg := h.cfg(provider, nil)
	cfg.Config.Budget.DailyUSDLimit = 0.01
	cfg.Config.Budget.OnExceed = config.BudgetWarn
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	if err := h.store.RecordUsage(ctx, store.UsageEntry{
		Profile: "default", Source: "cron", Provider: "mock", Model: "gpt-4o", EstimatedUSD: 0.05,
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	var notices int
	sink := func(ev Event) {
		if ev.Type == EventNotice && strings.Contains(ev.Text, "budget exceeded") {
			notices++
		}
	}
	if _, err := runner.RunTurn(ctx, "first", sink); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if _, err := runner.RunTurn(ctx, "second", sink); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if notices != 1 {
		t.Fatalf("budget notices = %d, want exactly 1", notices)
	}
	if got := provider.requestCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (warn mode continues)", got)
	}
}

func TestTurnRecordsUsageLedger(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("ok"),
	}}
	runner := h.newRunner(provider, nil)
	since := time.Now().Add(-time.Second)

	if _, err := runner.RunTurn(ctx, "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	totals, err := h.store.UsageTotalsSince(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	if totals.Calls != 1 || totals.InputTokens != 10 || totals.OutputTokens != 5 {
		t.Fatalf("ledger totals = %+v", totals)
	}
	if totals.EstimatedUSD <= 0 {
		t.Fatalf("estimated usd = %v, want > 0 for gpt-4o", totals.EstimatedUSD)
	}
	sessionUSD, err := h.store.SessionUsageUSD(ctx, runner.SessionID())
	if err != nil || sessionUSD <= 0 {
		t.Fatalf("session usd = %v (err=%v)", sessionUSD, err)
	}
}

// A delegated child spends through the same budget: pause mode must refuse
// its model calls, not just the parent's.
func TestSubagentBudgetPauseRefusesChildCall(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("should not run"),
	}}
	sub := NewSubagentRunner(SubagentConfig{
		Provider:       provider,
		Model:          "mock-model",
		MaxTokens:      1024,
		MaxDepth:       1,
		MaxIterations:  3,
		BaseRegistry:   tools.NewRegistry(),
		DefaultWorkDir: h.workDir,
		Store:          h.store,
		SessionID:      func() string { return "sess-budget" },
		Budget:         config.BudgetConfig{SessionUSDLimit: 0.01},
	}, 0)
	seedSessionUSD(t, h, "sess-budget", 0.05)

	outputs, err := sub.RunTasks(ctx, []tools.DelegateTaskInput{{Goal: "do work"}})
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	if len(outputs) != 1 || !strings.Contains(outputs[0].Err, "budget exceeded") {
		t.Fatalf("outputs = %+v, want a budget refusal", outputs)
	}
	if got := provider.requestCount(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 (call refused)", got)
	}
}

// Warn mode keeps the child working.
func TestSubagentBudgetWarnContinues(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("done"),
	}}
	sub := NewSubagentRunner(SubagentConfig{
		Provider:       provider,
		Model:          "mock-model",
		MaxTokens:      1024,
		MaxDepth:       1,
		MaxIterations:  3,
		BaseRegistry:   tools.NewRegistry(),
		DefaultWorkDir: h.workDir,
		Store:          h.store,
		SessionID:      func() string { return "sess-warn" },
		Budget:         config.BudgetConfig{SessionUSDLimit: 0.01, OnExceed: config.BudgetWarn},
	}, 0)
	seedSessionUSD(t, h, "sess-warn", 0.05)

	outputs, err := sub.RunTasks(context.Background(), []tools.DelegateTaskInput{{Goal: "do work"}})
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	if len(outputs) != 1 || outputs[0].Err != "" || !strings.Contains(outputs[0].Output, "done") {
		t.Fatalf("outputs = %+v, want a completed child", outputs)
	}
	if got := provider.requestCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
}

// TestCheckSpendBudgetFailsClosed pins the guard: when the ledger cannot be
// read, the hard cap must refuse spending instead of silently disabling
// itself, and the reason must say why.
func TestCheckSpendBudgetFailsClosed(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	b := config.BudgetConfig{DailyUSDLimit: 1, SessionUSDLimit: 1}
	exceeded, msg := CheckSpendBudget(context.Background(), st, b, "sess-x", time.Now())
	if !exceeded {
		t.Fatal("CheckSpendBudget() = not exceeded with an unreadable ledger, want fail-closed")
	}
	if !strings.Contains(msg, "check failed") {
		t.Fatalf("msg = %q, want a check-failed reason", msg)
	}
}

// TestCheckSpendBudgetSkipsCanceledContext keeps a canceled turn reporting as
// canceled: the pending call fails with ctx.Err(), not a false budget breach.
func TestCheckSpendBudgetSkipsCanceledContext(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := config.BudgetConfig{DailyUSDLimit: 1, SessionUSDLimit: 1}
	if exceeded, msg := CheckSpendBudget(ctx, st, b, "sess-y", time.Now()); exceeded {
		t.Fatalf("CheckSpendBudget with canceled ctx = exceeded (%q), want skipped", msg)
	}
}

// TestSubagentOnUsageCarriesSession pins the ledger attribution: child usage
// is reported with the parent session ID so session_usd_limit counts it.
func TestSubagentOnUsageCarriesSession(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("done"),
	}}
	var gotSession, gotProvider, gotModel string
	var gotUsage llm.Usage
	sub := NewSubagentRunner(SubagentConfig{
		Provider:       provider,
		Model:          "mock-model",
		MaxTokens:      1024,
		MaxDepth:       1,
		MaxIterations:  3,
		BaseRegistry:   tools.NewRegistry(),
		DefaultWorkDir: h.workDir,
		Store:          h.store,
		SessionID:      func() string { return "sess-usage" },
		OnUsage: func(sessionID, providerName, model string, usage llm.Usage) {
			gotSession, gotProvider, gotModel, gotUsage = sessionID, providerName, model, usage
		},
	}, 0)

	if _, err := sub.RunTasks(context.Background(), []tools.DelegateTaskInput{{Goal: "do work"}}); err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	if gotSession != "sess-usage" {
		t.Fatalf("OnUsage session = %q, want sess-usage", gotSession)
	}
	if gotProvider == "" || gotModel != "mock-model" {
		t.Fatalf("OnUsage provider/model = %q/%q", gotProvider, gotModel)
	}
	if gotUsage.InputTokens == 0 {
		t.Fatalf("OnUsage usage = %+v, want token counts", gotUsage)
	}
}

// midReadCancelContext reports live on its first Err() observation (the
// pre-call check) and canceled on every later one, like a /stop arriving while
// the ledger query waits on the store's single connection.
type midReadCancelContext struct {
	context.Context
	checks atomic.Int32
}

func (c *midReadCancelContext) Err() error {
	if c.checks.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

func (c *midReadCancelContext) Done() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// TestCheckSpendBudgetMidReadCancellationIsNotABreach pins the exemption for a
// cancellation that lands after the pre-check: the failing ledger read must
// not be reported as a budget breach (which would fire the one-shot budget
// hook and hide context.Canceled from the caller).
func TestCheckSpendBudgetMidReadCancellationIsNotABreach(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	b := config.BudgetConfig{DailyUSDLimit: 1, SessionUSDLimit: 1}
	ctx := &midReadCancelContext{Context: context.Background()}
	if exceeded, msg := CheckSpendBudget(ctx, st, b, "sess-z", time.Now()); exceeded {
		t.Fatalf("mid-read cancellation reported as a budget breach (%q)", msg)
	}
}

// stubSpendLedger gives checkSpendBudget explicit per-read outcomes.
type stubSpendLedger struct {
	daily    float64
	dailyErr error
	session  func(ctx context.Context) (float64, error)
}

func (s *stubSpendLedger) UsageUSDSince(context.Context, time.Time) (float64, error) {
	return s.daily, s.dailyErr
}

func (s *stubSpendLedger) SessionUsageUSD(ctx context.Context, _ string) (float64, error) {
	if s.session != nil {
		return s.session(ctx)
	}
	return 0, nil
}

// TestCheckSpendBudgetKeepsDailyBreachOnSessionReadCancellation pins that a
// breach already proved by the daily read is reported even when the session
// read is canceled mid-flight; only the cancellation-caused failure itself is
// exempt.
func TestCheckSpendBudgetKeepsDailyBreachOnSessionReadCancellation(t *testing.T) {
	ledger := &stubSpendLedger{
		daily:   2,
		session: func(context.Context) (float64, error) { return 0, context.Canceled },
	}
	ctx := &midReadCancelContext{Context: context.Background()}
	b := config.BudgetConfig{DailyUSDLimit: 1, SessionUSDLimit: 1}
	exceeded, msg := checkSpendBudget(ctx, ledger, b, "sess-k", time.Now())
	if !exceeded || !strings.Contains(msg, "daily budget") {
		t.Fatalf("exceeded=%v msg=%q, want the already-detected daily breach", exceeded, msg)
	}
	if strings.Contains(msg, "session budget check failed") {
		t.Fatalf("msg = %q, canceled session read must not become a breach reason", msg)
	}
}

// TestCheckSpendBudgetExemptsSessionReadCancellationWithoutBreach pins the
// other half: with no breach already proved, a canceled session read reports
// not-exceeded instead of a false budget breach.
func TestCheckSpendBudgetExemptsSessionReadCancellationWithoutBreach(t *testing.T) {
	ledger := &stubSpendLedger{
		session: func(context.Context) (float64, error) { return 0, context.Canceled },
	}
	ctx := &midReadCancelContext{Context: context.Background()}
	b := config.BudgetConfig{DailyUSDLimit: 1, SessionUSDLimit: 1}
	if exceeded, msg := checkSpendBudget(ctx, ledger, b, "sess-l", time.Now()); exceeded {
		t.Fatalf("canceled session read reported as a breach (%q)", msg)
	}
}
