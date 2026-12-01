package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go-agent/internal/config"
	"go-agent/internal/llm"
	"go-agent/internal/store"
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
