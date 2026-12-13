package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/mcpserve"
)

// ExpertCalibrateModelEnv overrides the model used by the internal
// expert-article calibration endpoint.
const ExpertCalibrateModelEnv = "TOS_EXPERT_CALIBRATE_MODEL"

// expertCalibrateModel picks the calibration model: the cheapest fast chat
// model known to match the configured provider's wire format, and otherwise
// the configured main model. A cheap default only makes sense within the
// provider actually configured — sending a Haiku id to an OpenAI endpoint
// would just fail.
func expertCalibrateModel(providerKind, mainModel string) string {
	switch strings.ToLower(strings.TrimSpace(providerKind)) {
	case llm.KindAnthropic, "claude":
		return "claude-haiku-4-5"
	case llm.KindOpenAI, llm.KindOpenAIResponses:
		return "gpt-4.1-nano"
	case llm.KindGemini, llm.KindAntigravity:
		// The model the repo pins by default for these Cloud Code
		// subscription endpoints (internal/auth); the API-key model table
		// does not apply to them.
		return "gemini-3-flash"
	}
	return strings.TrimSpace(mainModel)
}

// resolveExpertCalibrateModel applies the environment override over the
// provider-aware default.
func resolveExpertCalibrateModel(getenv func(string) string, providerKind, mainModel string) string {
	if override := strings.TrimSpace(getenv(ExpertCalibrateModelEnv)); override != "" {
		return override
	}
	return expertCalibrateModel(providerKind, mainModel)
}

// expertCalibrateChatRequest builds the one-shot completion: one user
// message, no tools, low temperature and reasoning effort, cache writes off.
func expertCalibrateChatRequest(model, systemPrompt, userPrompt string) llm.ChatRequest {
	temperature := 0.2
	return llm.ChatRequest{
		Model:        model,
		SystemPrompt: systemPrompt,
		Messages:     []llm.Message{{Role: llm.RoleUser, Content: userPrompt}},
		// Production feedback (deepseek-v4.1-flash): hidden reasoning ate a
		// 4096-token completion budget and truncated the JSON, so the cap is
		// 8192 and effort is pinned low to leave room for the answer itself.
		MaxTokens:       8192,
		Temperature:     &temperature,
		ReasoningEffort: "low",
		// One-shot request: never pay cache-write prices.
		CacheTTL: "off",
	}
}

// expertCalibrateLLM adapts the runtime's LLM pipeline to the mcpserve
// calibration seam: one bounded completion on the profile's provider and
// credentials, no tools, no session machinery — but the same spend budget and
// usage ledger as every other model call.
func expertCalibrateLLM(rt *Runtime) mcpserve.ExpertCalibrateFunc {
	provider := rt.Provider
	model := resolveExpertCalibrateModel(rt.Env.Get, rt.Cfg.Provider, rt.Cfg.Model)
	if provider == nil || model == "" {
		return nil
	}
	return func(ctx context.Context, systemPrompt, userPrompt string) (string, string, llm.Usage, error) {
		// The endpoint spends outside the agent loop; enforce the profile's
		// budget gate so pause mode stops it like guest turns.
		if exceeded, msg := agent.CheckSpendBudget(ctx, rt.Store, rt.Cfg.Budget, "", time.Now()); exceeded &&
			!strings.EqualFold(strings.TrimSpace(rt.Cfg.Budget.OnExceed), config.BudgetWarn) {
			return "", model, llm.Usage{}, fmt.Errorf("expert-calibrate: %w: %s", agent.ErrBudgetExceeded, msg)
		}
		resp, err := llm.Collect(ctx, provider, expertCalibrateChatRequest(model, systemPrompt, userPrompt), nil)
		if err != nil {
			return "", model, llm.Usage{}, err
		}
		rt.recordUsage("expert-calibrate", "", provider.Name(), model, resp.Usage)
		// Report the model that actually answered, which a fallback provider
		// may have changed.
		_, served := resp.Usage.Serving(provider.Name(), model)
		return resp.Content, served, resp.Usage, nil
	}
}
