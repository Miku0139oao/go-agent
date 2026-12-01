package llm

import "strings"

// EffortLevels is the reasoning-effort vocabulary shared by the runner, the
// slash commands and the providers, ordered from least to most effort. "off"
// disables reasoning where the provider allows it.
var EffortLevels = []string{"off", "low", "medium", "high", "xhigh"}

// Effort family classification. The wire mappings live with each provider:
// Anthropic forwards low/medium/high/xhigh as output_config.effort, Gemini maps
// the same names onto thinkingBudget, the Responses API forwards them as
// reasoning.effort, and the OpenAI-compatible chat wire forwards
// reasoning_effort verbatim (off is omitted).
const (
	effortFamilyUnknown = iota
	effortFamilyOpenAI
	effortFamilyAnthropic
	effortFamilyGemini
	effortFamilyResponses
)

// EffortsFor reports which of EffortLevels a provider/model pair honors, in
// the canonical order. A nil result means the provider is not recognized and
// every level is allowed without a guarantee (the caller shows them plain).
func EffortsFor(provider, model string) []string {
	switch effortFamilyFor(provider, model) {
	case effortFamilyAnthropic, effortFamilyGemini, effortFamilyResponses:
		return append([]string(nil), EffortLevels...)
	case effortFamilyOpenAI:
		if openAIEffortModel(model) {
			return append([]string(nil), EffortLevels...)
		}
		// Non-reasoning OpenAI-compatible models ignore or reject xhigh; the
		// lower levels are forwarded and harmless (off omits the field).
		return []string{"off", "low", "medium", "high"}
	default:
		return nil
	}
}

// MaxEffort returns the strongest effort level a provider/model honors, or
// "xhigh" when the pair is unknown (the safest display assumption).
func MaxEffort(provider, model string) string {
	levels := EffortsFor(provider, model)
	if len(levels) == 0 {
		return "xhigh"
	}
	for i := len(levels) - 1; i >= 0; i-- {
		if levels[i] != "off" {
			return levels[i]
		}
	}
	return "off"
}

// SupportsEffort reports whether an effort level is honored by the pair. A nil
// capability table (unknown provider) accepts every level.
func SupportsEffort(provider, model, level string) bool {
	level = strings.ToLower(strings.TrimSpace(level))
	levels := EffortsFor(provider, model)
	if len(levels) == 0 {
		return level == "" || containsString(EffortLevels, level)
	}
	return level == "" || containsString(levels, level)
}

func effortFamilyFor(provider, model string) int {
	// The model name wins over the provider: OpenRouter and Antigravity serve
	// Claude and Gemini models through their own endpoints.
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		m = m[i+1:]
	}
	switch {
	case strings.HasPrefix(m, "claude"):
		return effortFamilyAnthropic
	case strings.HasPrefix(m, "gemini"):
		return effortFamilyGemini
	case isOpenAIReasoningModel(m):
		return effortFamilyOpenAI
	}
	p := strings.ToLower(strings.TrimSpace(provider))
	switch p {
	case "anthropic", "claude":
		return effortFamilyAnthropic
	case "gemini", "antigravity", "google", "vertex", "vertexai":
		return effortFamilyGemini
	case "openai-responses", "responses", "codex", "chatgpt":
		return effortFamilyResponses
	case "openai", "openrouter", "ollama", "lmstudio", "xai", "deepseek",
		"groq", "mistral", "moonshot", "kimi", "zhipu", "qwen", "together",
		"fireworks", "perplexity":
		return effortFamilyOpenAI
	}
	return effortFamilyUnknown
}

// openAIEffortModel reports whether an OpenAI-compatible model exposes more
// than the baseline effort knob (reasoning models also accept xhigh).
func openAIEffortModel(model string) bool {
	if isOpenAIReasoningModel(model) {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(model))
	for _, marker := range []string{"reasoner", "-reasoning", "thinking", "qwq"} {
		if strings.Contains(m, marker) {
			return true
		}
	}
	// DeepSeek R1 and friends: a trailing "-r1" or bare "r1".
	if m == "r1" || strings.HasSuffix(m, "-r1") {
		return true
	}
	return false
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
