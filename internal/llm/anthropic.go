package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// anthropicVersion is the pinned Messages API version.
const anthropicVersion = "2026-10-21"

// anthropicDefaultMaxTokens is used when a request carries no max tokens.
// Anthropic requires max_tokens on every request.
const anthropicDefaultMaxTokens = 4096

// AnthropicProvider talks the Anthropic Messages API streaming protocol.
type AnthropicProvider struct {
	baseURL      string
	apiKey       string
	client       *http.Client
	extraHeaders map[string]string
	tokenSource  TokenSource
}

// NewAnthropicProvider constructs an Anthropic provider.
func NewAnthropicProvider(cfg ProviderConfig) *AnthropicProvider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultAnthropicBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = defaultHTTPClient
	}
	return &AnthropicProvider{
		baseURL:      base,
		apiKey:       cfg.APIKey,
		client:       client,
		extraHeaders: copyHeaders(cfg.ExtraHeaders),
		tokenSource:  cfg.TokenSource,
	}
}

func (p *AnthropicProvider) Name() string { return KindAnthropic }

// endpoint returns the Messages API URL.
func (p *AnthropicProvider) endpoint() string {
	switch {
	case strings.HasSuffix(p.baseURL, "/messages"):
		return p.baseURL
	case strings.HasSuffix(p.baseURL, "/v1"):
		return p.baseURL + "/messages"
	default:
		return p.baseURL + "/v1/messages"
	}
}

// --- wire types ------------------------------------------------------------

type anthropicCacheControl struct {
	Type string `json:"type"`
	// TTL requests the extended (1h) retention; empty keeps the default 5m.
	TTL string `json:"ttl,omitempty"`
}

func ephemeralCache() *anthropicCacheControl {
	return &anthropicCacheControl{Type: "ephemeral"}
}

// anthropicCacheControlFor resolves the cache_control block for one request:
// nil disables cache writes entirely (one-shot requests), "1h" asks for the
// extended retention, and anything else keeps the default expire-after-5m
// ephemeral cache.
func anthropicCacheControlFor(ttl string) *anthropicCacheControl {
	switch strings.ToLower(strings.TrimSpace(ttl)) {
	case "off":
		return nil
	case "1h":
		return &anthropicCacheControl{Type: "ephemeral", TTL: "1h"}
	default:
		return ephemeralCache()
	}
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthropicContentBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text,omitempty"`
	Thinking     string                 `json:"thinking,omitempty"`
	Signature    string                 `json:"signature,omitempty"`
	Data         string                 `json:"data,omitempty"`
	ID           string                 `json:"id,omitempty"`
	Name         string                 `json:"name,omitempty"`
	Input        *map[string]any        `json:"input,omitempty"`
	ToolUseID    string                 `json:"tool_use_id,omitempty"`
	Content      *string                `json:"content,omitempty"`
	Source       *anthropicImageSource  `json:"source,omitempty"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  map[string]any         `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

// anthropicOutputConfig carries output_config.effort, the quality/cost knob
// used alongside adaptive thinking on Claude 4.6+ models.
type anthropicOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type anthropicRequestBody struct {
	Model        string                  `json:"model"`
	MaxTokens    int                     `json:"max_tokens"`
	System       []anthropicContentBlock `json:"system,omitempty"`
	Messages     []anthropicMessage      `json:"messages"`
	Tools        []anthropicTool         `json:"tools,omitempty"`
	Temperature  *float64                `json:"temperature,omitempty"`
	Thinking     *anthropicThinking      `json:"thinking,omitempty"`
	OutputConfig *anthropicOutputConfig  `json:"output_config,omitempty"`
	Stream       bool                    `json:"stream"`
}

func anthropicThinkingBudget(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high":
		return 16384
	case "xhigh", "max":
		return 32768
	default:
		return 0
	}
}

// anthropicThinkingFamily classifies how a model accepts the thinking
// parameter.
type anthropicThinkingFamily int

const (
	// thinkingFamilyLegacy models (pre-4.6) take {type:enabled,budget_tokens}.
	thinkingFamilyLegacy anthropicThinkingFamily = iota
	// thinkingFamilyAdaptive models (4.6+) take {type:adaptive} plus
	// output_config.effort; budget_tokens is deprecated or rejected.
	thinkingFamilyAdaptive
	// thinkingFamilyAdaptiveNoDisable models (Opus 5.5) always think and
	// reject {type:disabled}; depth is controlled with effort.
	thinkingFamilyAdaptiveNoDisable
)

// anthropicThinkingFamilyFor classifies a model name. Dots normalize to
// dashes so "claude-opus-4.8" and "claude-opus-4-8" classify alike.
func anthropicThinkingFamilyFor(model string) anthropicThinkingFamily {
	m := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(model), ".", "-"))
	switch {
	case strings.Contains(m, "opus-5-5"):
		return thinkingFamilyAdaptiveNoDisable
	case strings.Contains(m, "fable-5"), strings.Contains(m, "mythos-5"),
		strings.Contains(m, "sonnet-5"), strings.Contains(m, "opus-5"),
		strings.Contains(m, "opus-4-8"), strings.Contains(m, "opus-4-7"),
		strings.Contains(m, "opus-4-6"), strings.Contains(m, "sonnet-4-6"):
		return thinkingFamilyAdaptive
	default:
		return thinkingFamilyLegacy
	}
}

// normalizeAnthropicEffort maps the runner's effort vocabulary onto the
// output_config.effort enum. "off" is returned as-is for the caller to handle.
func normalizeAnthropicEffort(effort string) string {
	switch v := strings.ToLower(strings.TrimSpace(effort)); v {
	case "", "off":
		return v
	case "low", "medium", "high", "xhigh", "max":
		return v
	default:
		return ""
	}
}

// anthropicThinkingParams resolves the thinking and output_config payload for
// a model and effort level. Legacy (pre-4.6) models take enabled+budget_tokens;
// 4.6+ models take adaptive thinking plus output_config.effort; Opus 5.5 always
// thinks and rejects both a budget and {type:disabled}, so its depth is
// controlled with effort alone.
func anthropicThinkingParams(model, effort string, msgs []Message) (*anthropicThinking, *anthropicOutputConfig) {
	eff := normalizeAnthropicEffort(effort)
	if anthropicCurrentTurnMissingThinking(msgs) {
		// Replaying a tool-use turn whose assistant messages lost their
		// thinking blocks is rejected while thinking is on. Omit the
		// parameter for this request instead of failing; {type:disabled} is
		// itself rejected on some adaptive models.
		return nil, nil
	}
	switch anthropicThinkingFamilyFor(model) {
	case thinkingFamilyAdaptiveNoDisable:
		if eff == "" || eff == "off" {
			return nil, &anthropicOutputConfig{Effort: "low"}
		}
		return nil, &anthropicOutputConfig{Effort: eff}
	case thinkingFamilyAdaptive:
		switch eff {
		case "":
			// Unset leaves the model default: no thinking payload, exactly as
			// before. Only an explicit level opts in.
			return nil, nil
		case "off":
			// Adaptive models may think by default; disabling must be explicit.
			return &anthropicThinking{Type: "disabled"}, nil
		default:
			return &anthropicThinking{Type: "adaptive"}, &anthropicOutputConfig{Effort: eff}
		}
	default:
		if budget := anthropicThinkingBudget(eff); budget > 0 {
			return &anthropicThinking{Type: "enabled", BudgetTokens: budget}, nil
		}
		return nil, nil
	}
}

// parseToolInput decodes a JSON argument string into an object, falling back
// to an empty object when the string is empty or not a JSON object.
func parseToolInput(args string) map[string]any {
	args = strings.TrimSpace(args)
	if args == "" {
		return map[string]any{}
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(args), &input); err != nil || input == nil {
		return map[string]any{}
	}
	return input
}

// buildAnthropicMessages converts neutral messages into Anthropic messages,
// merging consecutive tool results into a single user turn and collapsing any
// adjacent same-role turns so the alternating-role requirement is met.
func buildAnthropicMessages(msgs []Message) []anthropicMessage {
	out := make([]anthropicMessage, 0, len(msgs))
	appendTurn := func(role string, blocks []anthropicContentBlock) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			return
		}
		out = append(out, anthropicMessage{Role: role, Content: blocks})
	}

	for _, m := range msgs {
		switch m.Role {
		case RoleAssistant:
			var blocks []anthropicContentBlock
			for _, tb := range m.ThinkingBlocks {
				switch tb.Type {
				case "redacted_thinking":
					blocks = append(blocks, anthropicContentBlock{
						Type: "redacted_thinking",
						Data: tb.Data,
					})
				case "thinking":
					blocks = append(blocks, anthropicContentBlock{
						Type:      "thinking",
						Thinking:  tb.Thinking,
						Signature: tb.Signature,
					})
				}
			}
			if m.Content != "" {
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				input := parseToolInput(tc.Arguments)
				blocks = append(blocks, anthropicContentBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  tc.Name,
					Input: &input,
				})
			}
			appendTurn("assistant", blocks)
		case RoleTool:
			content := m.Content
			appendTurn("user", []anthropicContentBlock{{
				Type:      "tool_result",
				ToolUseID: m.ToolCallID,
				Content:   &content,
			}})
		case RoleSystem:
			// Anthropic has no mid-conversation system role; carry the text
			// as a user turn so it is not silently dropped.
			if m.Content != "" {
				appendTurn("user", []anthropicContentBlock{{Type: "text", Text: m.Content}})
			}
		default: // user
			var blocks []anthropicContentBlock
			if m.Content != "" {
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: m.Content})
			}
			for _, img := range m.Images {
				if len(img.Data) == 0 {
					continue
				}
				blocks = append(blocks, anthropicContentBlock{
					Type: "image",
					Source: &anthropicImageSource{
						Type:      "base64",
						MediaType: imageMIMEType(img),
						Data:      base64.StdEncoding.EncodeToString(img.Data),
					},
				})
			}
			appendTurn("user", blocks)
		}
	}
	return out
}

// applyAnthropicMessageCacheBreakpoint places a cache_control breakpoint on
// the penultimate user message's last content block (the sole user message
// when the conversation has only one), enabling sliding prefix caching across
// turns. A nil cache disables the breakpoint (one-shot requests).
func applyAnthropicMessageCacheBreakpoint(msgs []anthropicMessage, cache *anthropicCacheControl) {
	if cache == nil {
		return
	}
	var userIdx []int
	for i, m := range msgs {
		if m.Role == "user" {
			userIdx = append(userIdx, i)
		}
	}
	if len(userIdx) == 0 {
		return
	}
	target := userIdx[len(userIdx)-1]
	if len(userIdx) >= 2 {
		target = userIdx[len(userIdx)-2]
	}
	blocks := msgs[target].Content
	if len(blocks) == 0 {
		return
	}
	blocks[len(blocks)-1].CacheControl = cache
}

// anthropicCurrentTurnMissingThinking reports whether any assistant tool-call
// message in the current tool loop (after the latest user prompt) lacks the
// signed thinking/redacted_thinking block Anthropic requires when extended
// thinking is enabled.
func anthropicCurrentTurnMissingThinking(msgs []Message) bool {
	lastUser := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == RoleUser {
			lastUser = i
			break
		}
	}
	for i := lastUser + 1; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == RoleAssistant && len(m.ToolCalls) > 0 && len(m.ThinkingBlocks) == 0 {
			return true
		}
	}
	return false
}

// buildAnthropicRequest assembles the full wire payload, including the three
// prompt-caching breakpoints: system prompt, last tool definition, and a
// sliding message breakpoint.
func buildAnthropicRequest(req ChatRequest) anthropicRequestBody {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = anthropicDefaultMaxTokens
	}

	thinking, outputConfig := anthropicThinkingParams(req.Model, req.ReasoningEffort, req.Messages)
	if thinking != nil && thinking.Type == "enabled" && thinking.BudgetTokens > 0 && maxTokens <= thinking.BudgetTokens {
		// Legacy thinking requires max_tokens above the budget.
		maxTokens = thinking.BudgetTokens + 2048
	}

	body := anthropicRequestBody{
		Model:        req.Model,
		MaxTokens:    maxTokens,
		Messages:     buildAnthropicMessages(req.Messages),
		Temperature:  req.Temperature,
		Thinking:     thinking,
		OutputConfig: outputConfig,
		Stream:       true,
	}
	if thinking != nil {
		// Anthropic requires temperature to be omitted (or 1) when extended
		// thinking is enabled.
		body.Temperature = nil
	}

	cache := anthropicCacheControlFor(req.CacheTTL)
	if req.SystemPrompt != "" {
		body.System = []anthropicContentBlock{{
			Type:         "text",
			Text:         req.SystemPrompt,
			CacheControl: cache,
		}}
	}

	for _, t := range req.Tools {
		schema := t.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		body.Tools = append(body.Tools, anthropicTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
		})
	}
	if n := len(body.Tools); n > 0 && cache != nil {
		body.Tools[n-1].CacheControl = cache
	}

	applyAnthropicMessageCacheBreakpoint(body.Messages, cache)
	return body
}

// Stream implements Provider.
func (p *AnthropicProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	payload, err := json.Marshal(buildAnthropicRequest(req))
	if err != nil {
		return nil, fmt.Errorf("llm: anthropic: encode request: %w", err)
	}

	endpoint := p.endpoint()
	if p.tokenSource != nil && !strings.Contains(endpoint, "?") {
		// Subscription (Claude Code) requests carry the beta query parameter.
		endpoint += "?beta=true"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("llm: anthropic: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", anthropicVersion)
	if p.tokenSource != nil {
		token, err := p.tokenSource.Token(ctx)
		if err != nil {
			return nil, fmt.Errorf("llm: anthropic: subscription token: %w", err)
		}
		if token.AccessToken != "" {
			// OAuth tokens use Authorization; sending x-api-key as well is
			// rejected by the subscription endpoint.
			httpReq.Header.Set("Authorization", "Bearer "+token.AccessToken)
		}
		for k, v := range token.Headers {
			httpReq.Header.Set(k, v)
		}
	} else if p.apiKey != "" {
		httpReq.Header.Set("x-api-key", p.apiKey)
	}
	for k, v := range p.extraHeaders {
		httpReq.Header.Set(k, v)
	}
	if req.PromptCacheKey != "" {
		// Under cache_key: auto the runner sets PromptCacheKey to a stable
		// profile+provider+model key (not the session id), so every session of
		// the same configuration routes to the same cache; relays can use the
		// same value for sticky routing. Anthropic takes it as a header only —
		// a prompt_cache_key body field 400s there.
		httpReq.Header.Set("X-Session-Id", req.PromptCacheKey)
	}

	return streamHTTP(ctx, p.client, httpReq, normalizeAnthropicEffort(req.ReasoningEffort), func(r io.Reader, ch chan<- StreamEvent) error {
		return p.parseStream(ctx, r, ch)
	}), nil
}

// --- streaming response ----------------------------------------------------

type anthropicStreamUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

func (u *anthropicStreamUsage) merge(other *anthropicStreamUsage) {
	if other == nil {
		return
	}
	if other.InputTokens != 0 {
		u.InputTokens = other.InputTokens
	}
	if other.OutputTokens != 0 {
		u.OutputTokens = other.OutputTokens
	}
	if other.CacheReadInputTokens != 0 {
		u.CacheReadInputTokens = other.CacheReadInputTokens
	}
	if other.CacheCreationInputTokens != 0 {
		u.CacheCreationInputTokens = other.CacheCreationInputTokens
	}
}

func (u *anthropicStreamUsage) toUsage() Usage {
	return Usage{
		InputTokens:         u.InputTokens,
		OutputTokens:        u.OutputTokens,
		CacheReadTokens:     u.CacheReadInputTokens,
		CacheCreationTokens: u.CacheCreationInputTokens,
	}
}

type anthropicStreamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		ID    string                `json:"id"`
		Usage *anthropicStreamUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type      string         `json:"type"`
		ID        string         `json:"id"`
		Name      string         `json:"name"`
		Input     map[string]any `json:"input"`
		Thinking  string         `json:"thinking"`
		Signature string         `json:"signature"`
		Data      string         `json:"data"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *anthropicStreamUsage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// anthropicToolBlock accumulates one streamed tool_use content block.
type anthropicToolBlock struct {
	id   string
	name string
	args strings.Builder
}

func (p *AnthropicProvider) parseStream(ctx context.Context, r io.Reader, ch chan<- StreamEvent) error {
	var (
		usage          anthropicStreamUsage
		finishReason   string
		gotMessageStop bool
		toolBlocks     = make(map[int]*anthropicToolBlock)
		thinkingBlocks = make(map[int]*ThinkingBlock)
	)

	err := ReadSSE(ctx, r, func(ev SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if isDoneSentinel(ev.Data) {
			return errStreamDone
		}

		var se anthropicStreamEvent
		if err := json.Unmarshal([]byte(ev.Data), &se); err != nil {
			return fmt.Errorf("llm: anthropic: decode stream event: %w", err)
		}
		typ := se.Type
		if typ == "" {
			typ = ev.Event
		}

		switch typ {
		case "message_start":
			if se.Message != nil {
				usage.merge(se.Message.Usage)
			}
		case "content_block_start":
			if se.ContentBlock != nil {
				switch se.ContentBlock.Type {
				case "tool_use":
					toolBlocks[se.Index] = &anthropicToolBlock{
						id:   se.ContentBlock.ID,
						name: se.ContentBlock.Name,
					}
				case "thinking":
					thinkingBlocks[se.Index] = &ThinkingBlock{
						Type:      "thinking",
						Thinking:  se.ContentBlock.Thinking,
						Signature: se.ContentBlock.Signature,
					}
				case "redacted_thinking":
					thinkingBlocks[se.Index] = &ThinkingBlock{
						Type: "redacted_thinking",
						Data: se.ContentBlock.Data,
					}
				}
			}
		case "content_block_delta":
			if se.Delta == nil {
				return nil
			}
			switch se.Delta.Type {
			case "text_delta":
				if se.Delta.Text != "" && !sendEvent(ctx, ch, StreamEvent{Type: EventTextDelta, Text: se.Delta.Text}) {
					return ctx.Err()
				}
			case "thinking_delta":
				if tb, ok := thinkingBlocks[se.Index]; ok {
					tb.Thinking += se.Delta.Thinking
				}
				if se.Delta.Thinking != "" && !sendEvent(ctx, ch, StreamEvent{Type: EventThinkingDelta, Text: se.Delta.Thinking}) {
					return ctx.Err()
				}
			case "signature_delta":
				if tb, ok := thinkingBlocks[se.Index]; ok {
					tb.Signature += se.Delta.Signature
				}
			case "input_json_delta":
				if tb, ok := toolBlocks[se.Index]; ok {
					tb.args.WriteString(se.Delta.PartialJSON)
					if !sendEvent(ctx, ch, StreamEvent{
						Type:     EventToolCallDelta,
						ToolCall: &ToolCall{ID: tb.id, Name: tb.name, Arguments: se.Delta.PartialJSON},
					}) {
						return ctx.Err()
					}
				}
			}
		case "content_block_stop":
			if tb, ok := thinkingBlocks[se.Index]; ok {
				delete(thinkingBlocks, se.Index)
				copied := *tb
				if !sendEvent(ctx, ch, StreamEvent{
					Type:          EventThinkingBlock,
					ThinkingBlock: &copied,
				}) {
					return ctx.Err()
				}
			}
			if tb, ok := toolBlocks[se.Index]; ok {
				delete(toolBlocks, se.Index)
				args := strings.TrimSpace(tb.args.String())
				if args == "" {
					args = "{}"
				}
				if !sendEvent(ctx, ch, StreamEvent{
					Type:     EventToolCallDone,
					ToolCall: &ToolCall{ID: tb.id, Name: tb.name, Arguments: args},
				}) {
					return ctx.Err()
				}
			}
		case "message_delta":
			if se.Delta != nil && se.Delta.StopReason != "" {
				finishReason = se.Delta.StopReason
			}
			usage.merge(se.Usage)
		case "message_stop":
			gotMessageStop = true
			return errStreamDone
		case "ping":
			// Keep-alive.
		case "error":
			if se.Error != nil {
				return &StreamAPIError{Provider: "anthropic", Type: se.Error.Type, Message: se.Error.Message}
			}
			return &StreamAPIError{Provider: "anthropic"}
		}
		return nil
	})
	if errors.Is(err, errStreamDone) {
		err = nil
	}
	if err != nil {
		return err
	}

	if len(thinkingBlocks) > 0 {
		idxs := make([]int, 0, len(thinkingBlocks))
		for idx := range thinkingBlocks {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		for _, idx := range idxs {
			copied := *thinkingBlocks[idx]
			if !sendEvent(ctx, ch, StreamEvent{
				Type:          EventThinkingBlock,
				ThinkingBlock: &copied,
			}) {
				return ctx.Err()
			}
		}
	}

	// Emit any tool blocks whose content_block_stop never arrived (truncated
	// stream) in index order, preserving determinism.
	if len(toolBlocks) > 0 {
		idxs := make([]int, 0, len(toolBlocks))
		for idx := range toolBlocks {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		for _, idx := range idxs {
			tb := toolBlocks[idx]
			args := strings.TrimSpace(tb.args.String())
			if args == "" {
				args = "{}"
			}
			if !sendEvent(ctx, ch, StreamEvent{
				Type:     EventToolCallDone,
				ToolCall: &ToolCall{ID: tb.id, Name: tb.name, Arguments: args},
			}) {
				return ctx.Err()
			}
		}
	}

	u := usage.toUsage()
	sendEvent(ctx, ch, StreamEvent{Type: EventUsage, Usage: &u})

	if finishReason == "" {
		if !gotMessageStop {
			// EOF without message_stop: the stream was dropped mid-response.
			// Mark it truncated so partial tool blocks are never executed.
			finishReason = "length"
		} else {
			finishReason = "end_turn"
		}
	}
	sendEvent(ctx, ch, StreamEvent{Type: EventDone, FinishReason: finishReason})
	return nil
}
