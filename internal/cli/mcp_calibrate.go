package cli

import (
	"context"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/mcpserve"
)

// ExpertCalibrateModelEnv overrides the model used by the internal
// expert-article calibration endpoint.
const ExpertCalibrateModelEnv = "TOS_EXPERT_CALIBRATE_MODEL"

// expertCalibrateModel picks the calibration model: the environment override
// first, then the cheapest fast chat model known to match the configured
// provider's wire format, and finally the configured main model. A cheap
// default only makes sense within the provider actually configured — sending
// a Haiku id to an OpenAI endpoint would just fail.
func expertCalibrateModel(providerKind, mainModel string) string {
	switch strings.ToLower(strings.TrimSpace(providerKind)) {
	case llm.KindAnthropic, "claude":
		return "claude-haiku-4-5"
	case llm.KindOpenAI, llm.KindOpenAIResponses:
		return "gpt-4.1-nano"
	case llm.KindGemini, llm.KindAntigravity:
		return "gemini-2.5-flash"
	}
	return strings.TrimSpace(mainModel)
}

// expertCalibrateLLM adapts the runtime's LLM pipeline to the mcpserve
// calibration seam: one bounded completion on the profile's provider and
// credentials, no tools, no session machinery.
func expertCalibrateLLM(rt *Runtime) mcpserve.ExpertCalibrateFunc {
	provider := rt.Provider
	model := strings.TrimSpace(rt.Env.Get(ExpertCalibrateModelEnv))
	if model == "" {
		model = expertCalibrateModel(rt.Cfg.Provider, rt.Cfg.Model)
	}
	if provider == nil || model == "" {
		return nil
	}
	return func(ctx context.Context, systemPrompt, userPrompt string) (string, string, error) {
		temperature := 0.2
		resp, err := llm.Collect(ctx, provider, llm.ChatRequest{
			Model:        model,
			SystemPrompt: systemPrompt,
			Messages:     []llm.Message{{Role: llm.RoleUser, Content: userPrompt}},
			MaxTokens:    4096,
			Temperature:  &temperature,
			// Calibration is a bounded review, not a reasoning task: low
			// effort keeps hidden thinking from eating the token budget
			// (reasoning models otherwise truncate the JSON reply), and the
			// 4096 cap leaves room for the object itself.
			ReasoningEffort: "low",
			// One-shot request: never pay cache-write prices.
			CacheTTL: "off",
		}, nil)
		if err != nil {
			return "", model, err
		}
		return resp.Content, model, nil
	}
}
