package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/hooks"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// ErrBudgetExceeded reports an API call refused by the budget guard.
var ErrBudgetExceeded = errors.New("agent: budget exceeded")

// now returns the runner clock.
func (r *SessionRunner) now() time.Time {
	if r.cfg.Now != nil {
		return r.cfg.Now()
	}
	return time.Now()
}

// PriceOverrides converts budget.prices entries for the pricing table. Every
// call site that writes ledger rows shares it so estimated costs stay
// consistent wherever usage is recorded.
func PriceOverrides(prices map[string]config.PriceConfig) map[string]llm.ModelPrice {
	if len(prices) == 0 {
		return nil
	}
	out := make(map[string]llm.ModelPrice, len(prices))
	for model, p := range prices {
		out[strings.ToLower(strings.TrimSpace(model))] = llm.ModelPrice{
			Input:      p.InputPerMTok,
			Output:     p.OutputPerMTok,
			CacheRead:  p.CacheReadPerMTok,
			CacheWrite: p.CacheWritePerMTok,
		}
	}
	return out
}

// recordUsageLedger appends one API call to usage_ledger. Accounting failures
// never fail the turn. A usage stamped by a fallback provider is recorded (and
// priced) under the adapter that actually served it.
func (r *SessionRunner) recordUsageLedger(ctx context.Context, source, provider, model string, usage llm.Usage) {
	if r.cfg.Store == nil {
		return
	}
	provider, model = usage.Serving(provider, model)
	_ = r.cfg.Store.RecordUsage(ctx, store.UsageEntry{
		Profile:          r.profile,
		Source:           source,
		SessionID:        r.session.ID,
		Provider:         provider,
		Model:            model,
		Credential:       usage.Credential,
		InputTokens:      usage.InputTokens,
		OutputTokens:     usage.OutputTokens,
		CacheReadTokens:  usage.CacheReadTokens,
		CacheWriteTokens: usage.CacheCreationTokens,
		EstimatedUSD:     llm.EstimateCostUSD(provider, model, usage, r.prices),
	})
}

// CheckSpendBudget reports whether the configured daily or session USD limit
// has already been reached, together with a human-readable reason. It is
// shared by the session loop, delegated subagents and out-of-loop tool calls
// (vision) so budget pause/warn applies to every model call, not just the main
// turn.
func CheckSpendBudget(ctx context.Context, st *store.Store, b config.BudgetConfig, sessionID string, now time.Time) (exceeded bool, msg string) {
	if st == nil {
		return false, ""
	}
	return checkSpendBudget(ctx, st, b, sessionID, now)
}

// spendLedger is the slice of the store the budget check reads; *store.Store
// implements it. The interface keeps the cancellation edge cases testable.
type spendLedger interface {
	UsageUSDSince(ctx context.Context, since time.Time) (float64, error)
	SessionUsageUSD(ctx context.Context, sessionID string) (float64, error)
}

// checkSpendBudget is CheckSpendBudget's implementation: with limits
// configured it reads the ledger and reports an exceeded budget, treating a
// read that failed because the turn was canceled as canceled rather than as a
// breach (non-context read errors still fail closed).
func checkSpendBudget(ctx context.Context, st spendLedger, b config.BudgetConfig, sessionID string, now time.Time) (exceeded bool, msg string) {
	if b.DailyUSDLimit <= 0 && b.SessionUSDLimit <= 0 {
		return false, ""
	}
	if ctx.Err() != nil {
		// The turn is already being canceled and the pending model call will
		// fail with that error; a ledger read failing for the same reason must
		// not be reported as a budget breach.
		return false, ""
	}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var reasons []string
	if b.DailyUSDLimit > 0 {
		spent, err := st.UsageUSDSince(ctx, dayStart)
		switch {
		case err != nil && ctx.Err() != nil:
			// The read failed because the turn is being canceled (for example
			// /stop while the query waited on the store's connection). The
			// pending model call will surface the cancellation, not a budget
			// breach; misreporting it would fire the one-shot budget hook and
			// hide context.Canceled from callers.
			return false, ""
		case err != nil:
			// Fail closed: a hard cap that silently stops enforcing itself
			// whenever the ledger cannot be read is not a hard cap.
			reasons = append(reasons, fmt.Sprintf("daily budget check failed (%v)", err))
		case spent >= b.DailyUSDLimit:
			reasons = append(reasons, fmt.Sprintf("daily budget $%.2f reached ($%.2f spent)", b.DailyUSDLimit, spent))
		}
	}
	if b.SessionUSDLimit > 0 && strings.TrimSpace(sessionID) != "" {
		spent, err := st.SessionUsageUSD(ctx, sessionID)
		switch {
		case err != nil && ctx.Err() != nil:
			if len(reasons) > 0 {
				// A breach was already proved by the daily read; keep it
				// instead of losing it (and its one-shot hook) to the
				// canceled session read.
				break
			}
			return false, ""
		case err != nil:
			reasons = append(reasons, fmt.Sprintf("session budget check failed (%v)", err))
		case spent >= b.SessionUSDLimit:
			reasons = append(reasons, fmt.Sprintf("session budget $%.2f reached ($%.2f spent)", b.SessionUSDLimit, spent))
		}
	}
	if len(reasons) == 0 {
		return false, ""
	}
	return true, "budget exceeded: " + strings.Join(reasons, "; ")
}

// checkBudget enforces budget.daily_usd_limit and budget.session_usd_limit
// before an API call. On "pause" the call is refused with ErrBudgetExceeded;
// on "warn" a single notice is emitted and work continues.
func (r *SessionRunner) checkBudget(ctx context.Context, sink EventSink) error {
	b := r.cfg.Config.Budget
	exceeded, msg := CheckSpendBudget(ctx, r.cfg.Store, b, r.session.ID, r.now())
	if !exceeded {
		return nil
	}
	if r.cfg.Hooks != nil && r.budgetHookFired.CompareAndSwap(false, true) {
		// Fire once per runner so a long over-budget session cannot spam the
		// hook on every API call.
		_ = r.cfg.Hooks.BudgetExceed(ctx, hooks.Event{
			SessionID: r.session.ID,
			Reason:    msg,
			OnExceed:  b.OnExceed,
		})
	}
	if strings.EqualFold(strings.TrimSpace(b.OnExceed), config.BudgetWarn) {
		if r.budgetWarned.CompareAndSwap(false, true) {
			emit(sink, Event{Type: EventNotice, Text: msg + " (on_exceed=warn; continuing)"})
		}
		return nil
	}
	return fmt.Errorf("%w: %s", ErrBudgetExceeded, msg)
}
