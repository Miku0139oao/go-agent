package llm

import "strings"

// EffortLevels is the reasoning-effort vocabulary shared by the runner, the
// slash commands and the providers, ordered from least to most effort.
// Selection is client-side: every level is offered for every provider. The
// wire layer translates each level into the provider's native form where one
// exists (DeepSeek's enum is none/low/high/max; the Responses API tops out at
// xhigh; Gemini maps levels onto thinking budgets), and the agent appends a
// prompt-level directive for the upper levels, so raising effort never
// depends on a provider honoring the parameter.
var EffortLevels = []string{"off", "low", "medium", "high", "xhigh", "max"}

// EffortsFor reports the effort levels offered for a provider/model pair. The
// full vocabulary is always offered — provider support is a wire-mapping
// detail, not a selection gate.
func EffortsFor(provider, model string) []string {
	return append([]string(nil), EffortLevels...)
}

// MaxEffort returns the strongest effort level in the vocabulary.
func MaxEffort(provider, model string) string {
	for i := len(EffortLevels) - 1; i >= 0; i-- {
		if EffortLevels[i] != "off" {
			return EffortLevels[i]
		}
	}
	return "off"
}

// SupportsEffort reports whether an effort level is part of the vocabulary.
// The client decides what to send; nothing is gated on provider capability.
func SupportsEffort(provider, model, level string) bool {
	level = strings.ToLower(strings.TrimSpace(level))
	return level == "" || containsString(EffortLevels, level)
}

// isDeepSeekModel reports whether the model is served by DeepSeek, which uses
// its own reasoning_effort enum (none/low/high/max). The model name is the
// signal because DeepSeek models are also served through custom base URLs and
// OpenAI-compatible relays where the provider name says nothing.
func isDeepSeekModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		m = m[i+1:]
	}
	return strings.HasPrefix(m, "deepseek")
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
