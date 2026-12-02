package gateway

import (
	"context"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// TestRouterRecordUsageAttributesSession pins that delegated child spend lands
// in the ledger under its session, so budget.session_usd_limit counts it.
func TestRouterRecordUsageAttributesSession(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	r := &Router{primary: Resources{Store: st, Config: config.DefaultConfig()}}
	r.recordUsage(&r.primary, "subagent", "sess-g", "mock", "gpt-4o", llm.Usage{InputTokens: 1000, OutputTokens: 100})

	spent, err := st.SessionUsageUSD(context.Background(), "sess-g")
	if err != nil {
		t.Fatalf("SessionUsageUSD: %v", err)
	}
	if spent <= 0 {
		t.Fatalf("session spend = %v, want the recorded subagent cost", spent)
	}
}
