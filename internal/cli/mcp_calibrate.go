package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/mcpserve"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// ExpertCalibrateModelEnv overrides the model used by the internal
// expert-article calibration endpoint.
const ExpertCalibrateModelEnv = "TOS_EXPERT_CALIBRATE_MODEL"

const (
	// expertCalibrateMaxToolRounds bounds the model rounds that may call
	// lookup tools before the endpoint asks for the final JSON-only answer.
	// A handful of rounds covers "look up the cards/stage mentioned, then
	// review" without letting a confused model loop against the provider.
	expertCalibrateMaxToolRounds = 6
	// expertCalibrateMaxToolResultRunes caps one tool result fed back to the
	// model: TOS lookups (enemy waves, forum replies) can be long, and the
	// calibration budget is a single review, not a data dump.
	expertCalibrateMaxToolResultRunes = 3000
)

// expertCalibrateToolAllowlist names the read-only lookup tools a calibration
// may call (matched by suffix so the mcp_<server>_ prefix is tolerated). Only
// card/skill/stage/enemy/term/forum lookups are useful for fact-checking an
// article; image rendering and member checkup tools stay out.
var expertCalibrateToolAllowlist = []string{
	"tos_search",
	"tos_get_card",
	"tos_get_skill",
	"tos_get_stage",
	"tos_list_stages",
	"tos_enemy_skills",
	"tos_counters",
	"tos_find_cards_by_tag",
	"tos_terms",
	"tos_team_skill",
	"tos_extreme_rank",
	"tos_forum_search",
	"tos_forum_get",
}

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

// expertCalibrateChatRequest builds the base completion request: one user
// message, low temperature and reasoning effort, cache writes off. The
// returned request carries no tools; expertCalibrateLLM attaches the lookup
// tools it selected for the runtime.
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

// calibrateToolAllowed reports whether a tool name is on the calibration
// lookup allow-list and enabled by the profile's tools.enabled list (when
// that list is non-empty).
func calibrateToolAllowed(name string, enabled []string) bool {
	name = strings.TrimSpace(name)
	allowed := false
	for _, a := range expertCalibrateToolAllowlist {
		if name == a || strings.HasSuffix(name, "_"+a) {
			allowed = true
			break
		}
	}
	if !allowed {
		return false
	}
	if len(enabled) == 0 {
		return true
	}
	for _, e := range enabled {
		if strings.TrimSpace(e) == name {
			return true
		}
	}
	return false
}

// selectCalibrateTools filters a runtime's MCP tools down to the read-only
// lookup tools a calibration may call. Unannotated tools count as mutating and
// are excluded, mirroring the guest runtime's fail-closed rule.
func selectCalibrateTools(all []tools.Tool, enabled []string) []tools.Tool {
	out := make([]tools.Tool, 0, len(expertCalibrateToolAllowlist))
	for _, t := range all {
		if t == nil || !tools.IsReadOnly(t) {
			continue
		}
		if calibrateToolAllowed(t.Name(), enabled) {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// expertCalibrateRuntimeTools returns the calibration lookup tools the
// runtime's MCP manager currently advertises.
func expertCalibrateRuntimeTools(rt *Runtime) []tools.Tool {
	if rt == nil || rt.MCP == nil {
		return nil
	}
	var enabled []string
	if rt.Cfg != nil {
		enabled = rt.Cfg.Tools.Enabled
	}
	return selectCalibrateTools(rt.MCP.Tools(), enabled)
}

// expertCalibrateLLM adapts the runtime's LLM pipeline to the mcpserve
// calibration seam: a bounded completion loop on the profile's provider and
// credentials, with the read-only TOS lookup tools attached so the model can
// verify cards, skills, stages and mechanics against the database instead of
// guessing from memory. It stays outside session machinery but observes the
// same spend budget and usage ledger as every other model call.
func expertCalibrateLLM(rt *Runtime) mcpserve.ExpertCalibrateFunc {
	provider := rt.Provider
	model := resolveExpertCalibrateModel(rt.Env.Get, rt.Cfg.Provider, rt.Cfg.Model)
	if provider == nil || model == "" {
		return nil
	}
	ftools := expertCalibrateRuntimeTools(rt)
	byName := make(map[string]tools.Tool, len(ftools))
	defs := make([]llm.ToolDef, 0, len(ftools))
	for _, t := range ftools {
		byName[t.Name()] = t
		defs = append(defs, llm.ToolDef{
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  t.ParametersSchema(),
		})
	}
	return func(ctx context.Context, systemPrompt, userPrompt string) (string, string, llm.Usage, error) {
		req := expertCalibrateChatRequest(model, systemPrompt, userPrompt)
		req.Tools = defs
		return runExpertCalibrateLoop(ctx, rt, provider, model, req, byName)
	}
}

// runExpertCalibrateLoop runs the calibration completion. While the model
// answers with tool calls, each call runs against the allow-listed lookup
// tools and the result is fed back; the first text-only answer is returned.
// When the tool-round budget runs out, one final request without tools asks
// the model to commit to the JSON answer. Every round observes the profile's
// spend budget (pause mode stops it like guest turns) and records usage.
func runExpertCalibrateLoop(ctx context.Context, rt *Runtime, provider llm.Provider, model string, base llm.ChatRequest, byName map[string]tools.Tool) (string, string, llm.Usage, error) {
	var total llm.Usage
	served := model
	messages := append([]llm.Message(nil), base.Messages...)

	call := func(req llm.ChatRequest) (*llm.CompletionResponse, error) {
		if exceeded, msg := agent.CheckSpendBudget(ctx, rt.Store, rt.Cfg.Budget, "", time.Now()); exceeded &&
			!strings.EqualFold(strings.TrimSpace(rt.Cfg.Budget.OnExceed), config.BudgetWarn) {
			return nil, fmt.Errorf("expert-calibrate: %w: %s", agent.ErrBudgetExceeded, msg)
		}
		resp, err := llm.Collect(ctx, provider, req, nil)
		if err != nil {
			return nil, err
		}
		rt.recordUsage("expert-calibrate", "", provider.Name(), model, resp.Usage)
		total = addCalibrateUsage(total, resp.Usage)
		// Report the model that actually answered, which a fallback provider
		// may have changed.
		if _, s := resp.Usage.Serving(provider.Name(), model); s != "" {
			served = s
		}
		return resp, nil
	}

	for round := 0; round < expertCalibrateMaxToolRounds && len(base.Tools) > 0; round++ {
		req := base
		req.Messages = messages
		resp, err := call(req)
		if err != nil {
			if round == 0 && isCalibrateToolsUnsupported(err) {
				// The relay rejected the tools field: fall through to the
				// plain one-shot request rather than failing the calibration.
				break
			}
			return "", served, total, err
		}
		if len(resp.ToolCalls) == 0 {
			return resp.Content, served, total, nil
		}
		// DeepSeek-family models served over the OpenAI wire may require the
		// reasoning text to be replayed on the assistant message that carries
		// tool calls.
		messages = append(messages, llm.Message{
			Role:      llm.RoleAssistant,
			Content:   resp.Content,
			Reasoning: resp.Thinking,
			ToolCalls: resp.ToolCalls,
		})
		for _, tc := range resp.ToolCalls {
			messages = append(messages, llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Content:    runCalibrateTool(ctx, byName, tc),
			})
		}
	}

	final := base
	final.Tools = nil
	final.Messages = messages
	resp, err := call(final)
	if err != nil {
		return "", served, total, err
	}
	if len(resp.ToolCalls) > 0 {
		return "", served, total, errors.New("expert-calibrate: model kept calling tools after the final round")
	}
	return resp.Content, served, total, nil
}

// isCalibrateToolsUnsupported reports whether an upstream error looks like the
// provider refusing the request's tools field (bad request / unprocessable /
// unknown model on a relay that only serves plain chat).
func isCalibrateToolsUnsupported(err error) bool {
	var status *llm.HTTPStatusError
	if errors.As(err, &status) {
		switch status.StatusCode {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
			return true
		}
	}
	return false
}

// runCalibrateTool executes one tool call from the model and renders the
// result for the next message. Failures and unknown tools are reported back
// as text so the model can adapt instead of aborting the whole calibration.
func runCalibrateTool(ctx context.Context, byName map[string]tools.Tool, tc llm.ToolCall) string {
	t, ok := byName[tc.Name]
	if !ok {
		return fmt.Sprintf("工具 %s 不在校準可用的工具清單中。", tc.Name)
	}
	args := json.RawMessage(strings.TrimSpace(tc.Arguments))
	if len(args) == 0 || !json.Valid(args) {
		args = json.RawMessage("{}")
	}
	out, err := t.Execute(ctx, args)
	if err != nil {
		return clipCalibrateRunes(fmt.Sprintf("工具 %s 執行失敗：%v", tc.Name, err), expertCalibrateMaxToolResultRunes)
	}
	return clipCalibrateRunes(out, expertCalibrateMaxToolResultRunes)
}

// addCalibrateUsage sums token usage across the calibration's model calls and
// keeps the latest non-empty provider attribution.
func addCalibrateUsage(total, next llm.Usage) llm.Usage {
	total.InputTokens += next.InputTokens
	total.OutputTokens += next.OutputTokens
	total.CacheReadTokens += next.CacheReadTokens
	total.CacheCreationTokens += next.CacheCreationTokens
	if next.Provider != "" {
		total.Provider = next.Provider
	}
	if next.Model != "" {
		total.Model = next.Model
	}
	if next.Credential != "" {
		total.Credential = next.Credential
	}
	return total
}

func clipCalibrateRunes(s string, n int) string {
	if n <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "\n…（內容過長，已截斷）"
}
