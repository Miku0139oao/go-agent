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

// Vendor-prefixed model names (OpenRouter style) must resolve to the bare
// model's price, or every call estimates $0 and the USD caps never fire.
func TestResolveModelPriceVendorPrefix(t *testing.T) {
	price, ok := ResolveModelPrice("openai/gpt-4o-mini", nil)
	if !ok || price.Input != 0.15 {
		t.Fatalf("openai/gpt-4o-mini = %+v, %v", price, ok)
	}
	price, ok = ResolveModelPrice("openai/gpt-4o", nil)
	if !ok || price.Input != 2.50 {
		t.Fatalf("openai/gpt-4o = %+v, %v", price, ok)
	}
	price, ok = ResolveModelPrice("google/gemini-2.5-pro-001", nil)
	if !ok || price.Input != 1.25 {
		t.Fatalf("google/gemini-2.5-pro-001 = %+v, %v", price, ok)
	}

	// A full-name override still beats the bare-name default.
	overrides := map[string]ModelPrice{"openai/gpt-4o-mini": {Input: 9, Output: 9}}
	price, ok = ResolveModelPrice("openai/gpt-4o-mini", overrides)
	if !ok || price.Input != 9 {
		t.Fatalf("override = %+v, %v", price, ok)
	}
}

// TestEffectivePromptTokensProviderEncoding pins the per-adapter prompt
// accounting: Anthropic reports cache tokens separately, OpenAI- and
// Gemini-compatible APIs include them in prompt_tokens.
func TestEffectivePromptTokensProviderEncoding(t *testing.T) {
	u := Usage{InputTokens: 1000, CacheReadTokens: 900, CacheCreationTokens: 50}
	for _, provider := range []string{"anthropic", "claude", "Anthropic"} {
		if got := EffectivePromptTokens(provider, u); got != 1950 {
			t.Fatalf("%s effective prompt = %d, want 1950", provider, got)
		}
	}
	for _, provider := range []string{"openai", "openrouter", "gemini", "openai-responses", "codex", "custom", "antigravity"} {
		if got := EffectivePromptTokens(provider, u); got != 1000 {
			t.Fatalf("%s effective prompt = %d, want 1000 (cache already included)", provider, got)
		}
	}
}

// TestEstimateCostUSDByProviderNotModel pins that usage encoding is decided by
// the API adapter, not the model name: an OpenRouter-hosted Claude model
// reports OpenAI-style inclusive prompt_tokens, while a direct Anthropic
// provider reports cache reads outside input_tokens.
func TestEstimateCostUSDByProviderNotModel(t *testing.T) {
	prices := map[string]ModelPrice{
		"claude-sonnet-4-5": {Input: 3, Output: 15}, // cache read derives to 0.3
	}
	u := Usage{InputTokens: 1_000_000, CacheReadTokens: 400_000}

	// OpenRouter: prompt_tokens already includes the cached subset, so only
	// the uncached 600k bills at the input rate.
	wantOR := 600_000*3/1e6 + 400_000*0.3/1e6
	if got := EstimateCostUSD("openrouter", "anthropic/claude-sonnet-4-5", u, prices); math.Abs(got-wantOR) > 1e-9 {
		t.Fatalf("openrouter claude cost = %v, want %v", got, wantOR)
	}

	// Direct Anthropic: cache reads are separate from input_tokens.
	wantDirect := 1_000_000*3/1e6 + 400_000*0.3/1e6
	if got := EstimateCostUSD("anthropic", "claude-sonnet-4-5", u, prices); math.Abs(got-wantDirect) > 1e-9 {
		t.Fatalf("anthropic cost = %v, want %v", got, wantDirect)
	}

	// A gateway reporting Anthropic-style (exclusive) numbers under the OpenAI
	// schema cannot have cache reads exceed the prompt total; the input total
	// is already uncached and must not go negative.
	u = Usage{InputTokens: 500, CacheReadTokens: 900}
	wantEdge := 500*3/1e6 + 900*0.3/1e6
	if got := EstimateCostUSD("openai", "claude-sonnet-4-5", u, prices); math.Abs(got-wantEdge) > 1e-9 {
		t.Fatalf("exclusive-under-openai cost = %v, want %v", got, wantEdge)
	}
}

func TestDeepSeekPricesUseOffPeakFloor(t *testing.T) {
	// Aliases that all land on DeepSeek-V4.1-Flash must resolve to the
	// off-peak (cheapest published) tier, with cache reads at 2% of a miss
	// and no cache-write fee.
	for _, model := range []string{
		"deepseek-flash", "deepseek-v4-flash", "deepseek-v4.1-flash",
		"deepseek/deepseek-v4.1-flash",
	} {
		price, ok := ResolveModelPrice(model, nil)
		if !ok {
			t.Fatalf("%s: no built-in price", model)
		}
		if price.Input != 0.15 || price.Output != 0.60 {
			t.Fatalf("%s: price = %+v, want input 0.15 output 0.60", model, price)
		}
		if price.CacheRead != 0.003 {
			t.Fatalf("%s: cache read = %v, want 0.003", model, price.CacheRead)
		}
		if price.CacheWrite != 0 {
			t.Fatalf("%s: cache write = %v, want 0 (DeepSeek bills none)", model, price.CacheWrite)
		}
	}

	// 1M prompt tokens at 92% cache hit plus 30k output.
	u := Usage{InputTokens: 1_000_000, CacheReadTokens: 920_000, OutputTokens: 30_000}
	want := 80_000*0.15/1e6 + 920_000*0.003/1e6 + 30_000*0.60/1e6
	if got := EstimateCostUSD("custom", "deepseek-v4.1-flash", u, nil); math.Abs(got-want) > 1e-12 {
		t.Fatalf("deepseek cost = %v, want %v", got, want)
	}
}

func TestPromptTokensNormalization(t *testing.T) {
	openai := Usage{InputTokens: 1000, CacheReadTokens: 900}
	if got := EffectivePromptTokens("custom", openai); got != 1000 {
		t.Fatalf("inclusive prompt total = %d, want 1000", got)
	}
	anthropic := Usage{InputTokens: 100, CacheReadTokens: 800, CacheCreationTokens: 100}
	if got := EffectivePromptTokens("anthropic", anthropic); got != 1000 {
		t.Fatalf("exclusive prompt total = %d, want 1000", got)
	}
}
