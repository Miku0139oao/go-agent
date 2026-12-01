package cli

import (
	"context"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// TestRecordUsageAttributesSession pins the ledger attribution: auxiliary
// calls (vision, subagents) must carry the session ID or session_usd_limit
// never counts them.
func TestRecordUsageAttributesSession(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rt := &Runtime{Store: st, Cfg: config.DefaultConfig()}
	rt.recordUsage("vision", "sess-v", "mock", "gpt-4o", llm.Usage{InputTokens: 1000, OutputTokens: 100})

	spent, err := st.SessionUsageUSD(context.Background(), "sess-v")
	if err != nil {
		t.Fatalf("SessionUsageUSD: %v", err)
	}
	if spent <= 0 {
		t.Fatalf("session spend = %v, want the recorded vision cost", spent)
	}
}
