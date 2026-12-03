package llm

import (
	"math"
	"strings"
)

// ModelPrice is a price in USD per million tokens.
type ModelPrice struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// withDerivedCache fills cache prices from the input price when unset:
// cache reads bill at 10% and cache writes at 125% of input, the common
// published ratios. A price that sets CacheRead explicitly opts out of the
// derivation, so a vendor that bills cache reads but not cache writes
// (DeepSeek) keeps CacheWrite at zero instead of inheriting 125% of input.
func (p ModelPrice) withDerivedCache() ModelPrice {
	if p.CacheRead != 0 {
		return p
	}
	p.CacheRead = math.Round(p.Input*0.1*1000) / 1000
	if p.CacheWrite == 0 {
		p.CacheWrite = p.Input * 1.25
	}
	return p
}

// defaultModelPrices lists approximate list prices for common models. Keys
// are lower-case model prefixes; the longest matching prefix wins. Unknown
// models cost 0 unless the user supplies budget.prices overrides.
//
// DeepSeek quotes two tiers: peak hours (01:00-04:00 and 06:00-10:00 UTC on
// weekdays) cost twice the off-peak rate. The table records the off-peak
// floor, the cheapest published price, so estimates never overstate spend;
// use budget.prices to bill the peak tier instead.
var defaultModelPrices = map[string]ModelPrice{
	"claude-opus":      {Input: 15, Output: 75},
	"claude-sonnet":    {Input: 3, Output: 15},
	"claude-haiku":     {Input: 1, Output: 5},
	"gpt-4o-mini":      {Input: 0.15, Output: 0.60},
	"gpt-4o":           {Input: 2.50, Output: 10},
	"gpt-4.1-mini":     {Input: 0.40, Output: 1.60},
	"gpt-4.1-nano":     {Input: 0.10, Output: 0.40},
	"gpt-4.1":          {Input: 2.00, Output: 8.00},
	"o4-mini":          {Input: 1.10, Output: 4.40},
	"o3-mini":          {Input: 1.10, Output: 4.40},
	"o3":               {Input: 2.00, Output: 8.00},
	"gemini-2.5-flash": {Input: 0.30, Output: 2.50},
	"gemini-2.5-pro":   {Input: 1.25, Output: 10},

	// DeepSeek bills no cache-write fee and hits bill at 2% of the miss
	// rate, not 10%, so CacheRead is always explicit here.
	"deepseek-flash":      {Input: 0.15, Output: 0.60, CacheRead: 0.003},
	"deepseek-v4.1-flash": {Input: 0.15, Output: 0.60, CacheRead: 0.003},
	"deepseek-v4-flash":   {Input: 0.15, Output: 0.60, CacheRead: 0.003},
	"deepseek-v4-pro":     {Input: 0.66, Output: 1.98, CacheRead: 0.022},
	"deepseek-chat":       {Input: 0.15, Output: 0.60, CacheRead: 0.003},
	"deepseek-reasoner":   {Input: 0.66, Output: 1.98, CacheRead: 0.022},
}

// ResolveModelPrice returns the price for a model, preferring the longest
// matching prefix in overrides and falling back to the built-in table. The
// second result reports whether any price matched. A vendor-prefixed name
// ("openai/gpt-4o", common on OpenRouter) is also matched by its bare model
// segment, so prefixed models do not silently estimate $0 and disable the USD
// budget caps.
func ResolveModelPrice(model string, overrides map[string]ModelPrice) (ModelPrice, bool) {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return ModelPrice{}, false
	}
	candidates := []string{name}
	if i := strings.LastIndexByte(name, '/'); i >= 0 && i+1 < len(name) {
		candidates = append(candidates, name[i+1:])
	}
	best := ""
	var price ModelPrice
	consider := func(candidate, prefix string, p ModelPrice) {
		if prefix == "" {
			return
		}
		if strings.HasPrefix(candidate, prefix) && len(prefix) > len(best) {
			best, price = prefix, p
		}
	}
	for prefix, p := range overrides {
		prefix = strings.ToLower(strings.TrimSpace(prefix))
		for _, candidate := range candidates {
			consider(candidate, prefix, p)
		}
	}
	for prefix, p := range defaultModelPrices {
		for _, candidate := range candidates {
			consider(candidate, prefix, p)
		}
	}
	if best == "" {
		return ModelPrice{}, false
	}
	return price.withDerivedCache(), true
}

// EstimateCostUSD approximates one completion's cost in USD. The usage
// encoding follows the API adapter that reported it, not the model name: a
// direct Anthropic provider reports cache tokens outside input_tokens, while
// OpenAI-compatible adapters (OpenAI, OpenRouter, Gemini, ...) report a
// prompt_tokens total that already includes cached tokens — even when the
// model behind them is an Anthropic one (for example a Claude model served by
// OpenRouter). Subtracting cache reads for the latter avoids double billing.
func EstimateCostUSD(provider, model string, usage Usage, overrides map[string]ModelPrice) float64 {
	price, ok := ResolveModelPrice(model, overrides)
	if !ok {
		return 0
	}
	billableInput := usage.InputTokens
	if !anthropicUsage(provider) {
		if usage.CacheReadTokens > usage.InputTokens {
			// The cache count exceeds the prompt total, which is impossible
			// for an inclusive prompt_tokens; the endpoint reports
			// Anthropic-style numbers under the OpenAI schema, so the input
			// total is already the uncached part.
			billableInput = usage.InputTokens
		} else {
			billableInput -= usage.CacheReadTokens
		}
		if billableInput < 0 {
			billableInput = 0
		}
	}
	cost := float64(billableInput)*price.Input +
		float64(usage.CacheReadTokens)*price.CacheRead +
		float64(usage.CacheCreationTokens)*price.CacheWrite +
		float64(usage.OutputTokens)*price.Output
	return cost / 1_000_000
}

// anthropicUsage reports whether provider speaks the Anthropic Messages API
// (the "claude" subscription-login name is the same adapter).
func anthropicUsage(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "anthropic", "claude":
		return true
	}
	return false
}

// EffectivePromptTokens reports how many prompt tokens one call presented to
// the model, normalized across providers. Anthropic reports cache reads and
// cache creations outside input_tokens, while OpenAI- and Gemini-compatible
// APIs report a prompt_tokens total that already includes cached tokens.
// Adding cache reads unconditionally double counts the latter and makes
// context-size decisions (compression) fire far too early.
//
// The encoding is a property of the API adapter, not the model name: an
// OpenRouter-hosted Claude model still reports OpenAI-style inclusive totals.
func EffectivePromptTokens(provider string, usage Usage) int {
	if anthropicUsage(provider) {
		return usage.InputTokens + usage.CacheReadTokens + usage.CacheCreationTokens
	}
	return usage.InputTokens
}
