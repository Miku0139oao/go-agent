package agent

import (
	"context"
	"math"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// TestRecordUsageLedgerPricesTheServingProvider pins the fallback accounting
// fix: usage stamped by a provider that actually served the call is priced
// with that adapter's token encoding, not the configured primary's. A custom
// OpenAI-schema primary falling back to Anthropic must bill the exclusive
// input total in full instead of subtracting cache reads from it.
func TestRecordUsageLedgerPricesTheServingProvider(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())

	usage := llm.Usage{
		InputTokens: 800, CacheReadTokens: 300, OutputTokens: 50,
		Provider: "anthropic", Model: "claude-sonnet-4-5",
	}
	runner.recordUsageLedger(context.Background(), "test", "custom", "gpt-4o", usage)

	usd, err := h.store.SessionUsageUSD(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("SessionUsageUSD: %v", err)
	}
	want := llm.EstimateCostUSD("anthropic", "claude-sonnet-4-5", usage, nil)
	if want == 0 {
		t.Fatal("price table did not resolve claude-sonnet")
	}
	if math.Abs(usd-want) > 1e-9 {
		t.Fatalf("recorded cost = %v, want %v (serving provider's encoding)", usd, want)
	}
	inclusive := llm.EstimateCostUSD("custom", "claude-sonnet-4-5", usage, nil)
	if want == inclusive {
		t.Fatal("test setup: inclusive and exclusive estimates coincide")
	}
	if math.Abs(usd-inclusive) < 1e-9 {
		t.Fatalf("recorded cost used the primary's inclusive encoding (%v)", inclusive)
	}
}

// TestLastPromptTokensUsesServingProvider pins that context accounting also
// follows the adapter that served the call: an Anthropic fallback's exclusive
// numbers must be summed, even though the runner's configured provider is an
// OpenAI-schema one.
func TestLastPromptTokensUsesServingProvider(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{
				Content: "hi",
				Usage: llm.Usage{
					InputTokens: 1000, OutputTokens: 5, CacheReadTokens: 900,
					Provider: "anthropic", Model: "claude-sonnet-4-5",
				},
			}
		},
	}}
	runner := h.newRunner(provider, nil)
	if _, err := runner.RunTurn(context.Background(), "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if runner.lastPromptTokens != 1900 {
		t.Fatalf("lastPromptTokens = %d, want 1900 (exclusive input plus cache read)", runner.lastPromptTokens)
	}
}
