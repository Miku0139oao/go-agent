package llm

import (
	"math"
	"testing"
)

func TestResolveModelPriceLongestPrefix(t *testing.T) {
	price, ok := ResolveModelPrice("gpt-4o-mini-2024-07-18", nil)
	if !ok || price.Input != 0.15 {
		t.Fatalf("gpt-4o-mini price = %+v (ok=%v)", price, ok)
	}
	price, ok = ResolveModelPrice("gpt-4o", nil)
	if !ok || price.Input != 2.50 {
		t.Fatalf("gpt-4o price = %+v (ok=%v)", price, ok)
	}
	if _, ok := ResolveModelPrice("mystery-model", nil); ok {
		t.Fatal("unknown model matched a built-in price")
	}
	price, ok = ResolveModelPrice("mystery-model", map[string]ModelPrice{
		"mystery": {Input: 1, Output: 2},
	})
	if !ok || price.CacheRead != 0.1 || price.CacheWrite != 1.25 {
		t.Fatalf("override price = %+v (ok=%v)", price, ok)
	}
}

func TestEstimateCostUSDProviderAccounting(t *testing.T) {
	// OpenAI: input and output are billed at their own rates.
	u := Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000}
	if got := EstimateCostUSD("openai", "gpt-4o", u, nil); math.Abs(got-12.5) > 1e-9 {
		t.Fatalf("gpt-4o cost = %v, want 12.5", got)
	}

	// Anthropic: cache tokens are separate from input_tokens.
	u = Usage{CacheReadTokens: 1_000_000, CacheCreationTokens: 1_000_000}
	want := 0.3 + 3.75 // sonnet: read 0.1x input, write 1.25x input
	if got := EstimateCostUSD("anthropic", "claude-sonnet-4-5", u, nil); math.Abs(got-want) > 1e-9 {
		t.Fatalf("sonnet cache cost = %v, want %v", got, want)
	}

	// OpenAI-compatible APIs include cached tokens in prompt_tokens: the
	// billable input must exclude them to avoid double billing.
	u = Usage{InputTokens: 1_000_000, CacheReadTokens: 400_000}
	want = 600_000*2.5/1e6 + 400_000*0.25/1e6
	if got := EstimateCostUSD("openai", "gpt-4o", u, nil); math.Abs(got-want) > 1e-9 {
		t.Fatalf("openai cached cost = %v, want %v", got, want)
	}

	if got := EstimateCostUSD("openai", "mystery-model", Usage{InputTokens: 1_000_000}, nil); got != 0 {
		t.Fatalf("unknown model cost = %v, want 0", got)
	}
}
