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
	"strconv"
	"strings"
)

// DefaultBaseURLs for the built-in providers.
const (
	defaultOpenAIBaseURL    = "https://api.openai.com/v1"
	defaultAnthropicBaseURL = "https://api.anthropic.com"
)

// OpenAIProvider talks the OpenAI /chat/completions streaming protocol. It
// also serves OpenAI-compatible backends (OpenRouter, Ollama, LM Studio,
// custom gateways).
type OpenAIProvider struct {
	kind         string
	baseURL      string
	apiKey       string
	client       *http.Client
	extraHeaders map[string]string
	tokenSource  TokenSource
}

// NewOpenAIProvider constructs an OpenAI-compatible provider. Missing kind
// defaults to "openai", missing BaseURL to the public OpenAI endpoint.
func NewOpenAIProvider(cfg ProviderConfig) *OpenAIProvider {
	kind := strings.ToLower(strings.TrimSpace(cfg.Kind))
	if kind == "" {
		kind = KindOpenAI
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultOpenAIBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = defaultHTTPClient
	}
	return &OpenAIProvider{
		kind:         kind,
		baseURL:      base,
		apiKey:       cfg.APIKey,
		client:       client,
		extraHeaders: copyHeaders(cfg.ExtraHeaders),
		tokenSource:  cfg.TokenSource,
	}
}

func (p *OpenAIProvider) Name() string { return p.kind }

// endpoint returns the chat-completions URL, appending the path unless the
// configured base URL already includes it.
func (p *OpenAIProvider) endpoint() string {
	if strings.HasSuffix(p.baseURL, "/chat/completions") {
		return p.baseURL
	}
	return p.baseURL + "/chat/completions"
}

// --- request payload -------------------------------------------------------

type openAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIToolCallPayload struct {
	ID       string             `json:"id,omitempty"`
	Type     string             `json:"type,omitempty"`
	Function openAIFunctionCall `json:"function"`
}

type openAIToolPayload struct {
	Type     string            `json:"type"`
	Function openAIFunctionDef `json:"function"`
}

type openAIFunctionDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type openAIMessagePayload struct {
	Role       string                  `json:"role"`
	Content    any                     `json:"content"`
	ToolCalls  []openAIToolCallPayload `json:"tool_calls,omitempty"`
	ToolCallID string                  `json:"tool_call_id,omitempty"`
	Name       string                  `json:"name,omitempty"`
	// ReasoningContent replays the assistant's reasoning text on tool-call
	// turns. Thinking-mode models behind OpenAI-compatible endpoints
	// (DeepSeek/Kimi/MiMo) can reject a replayed tool-call turn without it.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// openAIContentPart is one element of the multimodal content array.
type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *openAIImageURL `json:"image_url,omitempty"`
}

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIRequestBody struct {
	Model               string                 `json:"model"`
	Messages            []openAIMessagePayload `json:"messages"`
	Tools               []openAIToolPayload    `json:"tools,omitempty"`
	MaxTokens           int                    `json:"max_tokens,omitempty"`
	MaxCompletionTokens int                    `json:"max_completion_tokens,omitempty"`
	Temperature         *float64               `json:"temperature,omitempty"`
	ReasoningEffort     string                 `json:"reasoning_effort,omitempty"`
	PromptCacheKey      string                 `json:"prompt_cache_key,omitempty"`
	Stream              bool                   `json:"stream"`
	StreamOptions       *openAIStreamOptions   `json:"stream_options,omitempty"`
}

// isOpenAIReasoningModel reports whether model belongs to OpenAI's reasoning
// families (o1/o3/o4/gpt-5), which require max_completion_tokens and reject
// temperature.
func isOpenAIReasoningModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		m = m[i+1:]
	}
	for _, prefix := range []string{"o1", "o3", "o4", "gpt-5"} {
		if m == prefix || strings.HasPrefix(m, prefix+"-") || strings.HasPrefix(m, prefix+".") {
			return true
		}
	}
	return false
}

// openAIWireEffort translates the shared effort vocabulary into the chat
// wire's reasoning_effort value. DeepSeek honors its own four-level enum
// (none/low/high/max), so the shared levels fold onto it (medium→high,
// xhigh→max); other OpenAI-compatible servers receive the level verbatim.
// "off" omits the field for OpenAI-compatible servers (provider default);
// for DeepSeek it maps to "none", the only value that actually disables
// thinking.
func openAIWireEffort(model, effort string) string {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" {
		return ""
	}
	if isDeepSeekModel(model) {
		switch effort {
		case "off":
			return "none"
		case "low":
			return "low"
		case "medium", "high":
			return "high"
		case "xhigh", "max":
			return "max"
		default:
			return ""
		}
	}
	if effort == "off" {
		return ""
	}
	return effort
}

// openAIUserContent renders user-message content. Text-only turns keep the
// historical plain-string form; turns carrying images use an array of content
// parts with each image inlined as a base64 data URL.
func openAIUserContent(m Message) any {
	if len(m.Images) == 0 {
		return m.Content
	}
	parts := make([]openAIContentPart, 0, len(m.Images)+1)
	if m.Content != "" {
		parts = append(parts, openAIContentPart{Type: "text", Text: m.Content})
	}
	for _, img := range m.Images {
		if len(img.Data) == 0 {
			continue
		}
		parts = append(parts, openAIContentPart{
			Type:     "image_url",
			ImageURL: &openAIImageURL{URL: imageDataURL(img)},
		})
	}
	if len(parts) == 0 {
		return m.Content
	}
	return parts
}

// imageDataURL encodes an image part as an RFC 2397 base64 data URL.
func imageDataURL(img ImagePart) string {
	return "data:" + imageMIMEType(img) + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
}

// buildOpenAIMessages converts neutral messages to the OpenAI wire shape.
// Order is preserved exactly as supplied; system prompt is prepended.
func buildOpenAIMessages(system string, msgs []Message) []openAIMessagePayload {
	out := make([]openAIMessagePayload, 0, len(msgs)+1)
	if system != "" {
		out = append(out, openAIMessagePayload{Role: RoleSystem, Content: system})
	}
	for _, m := range msgs {
		switch m.Role {
		case RoleAssistant:
			pm := openAIMessagePayload{Role: RoleAssistant, ReasoningContent: m.Reasoning}
			if m.Content != "" || len(m.ToolCalls) == 0 {
				pm.Content = m.Content
			}
			for _, tc := range m.ToolCalls {
				args := tc.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				pm.ToolCalls = append(pm.ToolCalls, openAIToolCallPayload{
					ID:       tc.ID,
					Type:     "function",
					Function: openAIFunctionCall{Name: tc.Name, Arguments: args},
				})
			}
			out = append(out, pm)
		case RoleTool:
			out = append(out, openAIMessagePayload{
				Role:       RoleTool,
				Content:    m.Content,
				ToolCallID: m.ToolCallID,
				Name:       m.ToolName,
			})
		case RoleSystem:
			// A system message in the middle of the conversation is folded
			// in as a system role entry: OpenAI accepts it, compatible
			// servers generally do too.
			out = append(out, openAIMessagePayload{Role: RoleSystem, Content: m.Content})
		default:
			out = append(out, openAIMessagePayload{Role: RoleUser, Content: openAIUserContent(m)})
		}
	}
	return out
}

// openAIReasoningShape reports whether the request should use the reasoning
// request shape (max_completion_tokens, no temperature). The decision follows
// the requested semantic level, not the translated wire value: DeepSeek's
// "off" translates to the non-empty "none", which must still count as no
// reasoning so the request keeps max_tokens exactly as before.
func openAIReasoningShape(kind, model, requestedEffort string) bool {
	if isOpenAIReasoningModel(model) {
		return true
	}
	requested := strings.ToLower(strings.TrimSpace(requestedEffort))
	return kind == KindOpenAI && requested != "" && requested != "off"
}

// Stream implements Provider.
func (p *OpenAIProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	effort := openAIWireEffort(req.Model, req.ReasoningEffort)
	useReasoningShape := openAIReasoningShape(p.kind, req.Model, req.ReasoningEffort)
	body := openAIRequestBody{
		Model:           req.Model,
		Messages:        buildOpenAIMessages(req.SystemPrompt, req.Messages),
		ReasoningEffort: effort,
		PromptCacheKey:  req.PromptCacheKey,
		Stream:          true,
		StreamOptions:   &openAIStreamOptions{IncludeUsage: true},
	}
	if useReasoningShape {
		body.MaxCompletionTokens = req.MaxTokens
	} else {
		body.MaxTokens = req.MaxTokens
		body.Temperature = req.Temperature
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, openAIToolPayload{
			Type: "function",
			Function: openAIFunctionDef{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("llm: openai: encode request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint(), bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("llm: openai: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.tokenSource != nil {
		token, err := p.tokenSource.Token(ctx)
		if err != nil {
			return nil, fmt.Errorf("llm: openai: subscription token: %w", err)
		}
		if token.AccessToken != "" {
			httpReq.Header.Set("Authorization", "Bearer "+token.AccessToken)
		}
		for k, v := range token.Headers {
			httpReq.Header.Set(k, v)
		}
	} else if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	for k, v := range p.extraHeaders {
		httpReq.Header.Set(k, v)
	}
	if req.PromptCacheKey != "" {
		// Under cache_key: auto the runner sets PromptCacheKey to a stable
		// profile+provider+model key, not the session id, so a new session
		// reuses the cache the previous one wrote. Relays that route stickily
		// key on this header, so send it alongside the body field.
		httpReq.Header.Set("X-Session-Id", req.PromptCacheKey)
	}

	return streamHTTP(ctx, p.client, httpReq, effort, func(r io.Reader, ch chan<- StreamEvent) error {
		return p.parseStream(ctx, r, ch)
	}), nil
}

// --- streaming response ----------------------------------------------------

type openAIUsagePayload struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	// DeepSeek-style cache accounting, when present.
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens"`
}

func (u *openAIUsagePayload) toUsage() Usage {
	out := Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens}
	if u.PromptTokensDetails != nil {
		out.CacheReadTokens = u.PromptTokensDetails.CachedTokens
	}
	if out.CacheReadTokens == 0 {
		out.CacheReadTokens = u.PromptCacheHitTokens
	}
	return out
}

type openAIToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIErrorPayload struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

func (e *openAIErrorPayload) Error() string {
	if e.Type != "" {
		return fmt.Sprintf("%s (%s)", e.Message, e.Type)
	}
	return e.Message
}

// openAIErrorStatus extracts a numeric status from the loosely typed error
// code field (some servers send a number, others a code string); zero means
// the type/message classification applies instead.
func openAIErrorStatus(code any) int {
	switch v := code.(type) {
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return 0
}

type openAIChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string                `json:"role"`
			Content          string                `json:"content"`
			ReasoningContent string                `json:"reasoning_content"`
			Reasoning        string                `json:"reasoning"`
			ToolCalls        []openAIToolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsagePayload `json:"usage"`
	Error *openAIErrorPayload `json:"error"`
}

// openAICallAccumulator assembles one streamed tool call.
type openAICallAccumulator struct {
	id        string
	name      string
	arguments strings.Builder
}

func (a *openAICallAccumulator) toToolCall() ToolCall {
	args := a.arguments.String()
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	return ToolCall{ID: a.id, Name: a.name, Arguments: args}
}

func (p *OpenAIProvider) parseStream(ctx context.Context, r io.Reader, ch chan<- StreamEvent) error {
	calls := make(map[int]*openAICallAccumulator)
	var finishReason string
	sawDone := false

	err := ReadSSE(ctx, r, func(ev SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if isDoneSentinel(ev.Data) {
			sawDone = true
			return errStreamDone
		}

		var chunk openAIChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			return fmt.Errorf("llm: openai: decode stream chunk: %w", err)
		}
		if chunk.Error != nil {
			return &StreamAPIError{
				Provider:   "openai",
				Type:       chunk.Error.Type,
				Message:    chunk.Error.Message,
				StatusCode: openAIErrorStatus(chunk.Error.Code),
			}
		}

		for _, choice := range chunk.Choices {
			if choice.Index != 0 {
				continue
			}
			if choice.Delta.Content != "" {
				if !sendEvent(ctx, ch, StreamEvent{Type: EventTextDelta, Text: choice.Delta.Content}) {
					return ctx.Err()
				}
			}
			reasoning := choice.Delta.ReasoningContent
			if reasoning == "" {
				reasoning = choice.Delta.Reasoning
			}
			if reasoning != "" {
				if !sendEvent(ctx, ch, StreamEvent{Type: EventThinkingDelta, Text: reasoning}) {
					return ctx.Err()
				}
			}
			for _, dtc := range choice.Delta.ToolCalls {
				acc, ok := calls[dtc.Index]
				if !ok {
					acc = &openAICallAccumulator{}
					calls[dtc.Index] = acc
				}
				if dtc.ID != "" && (acc.id == "" || len(dtc.ID) > len(acc.id)) {
					acc.id = dtc.ID
				}
				if name := dtc.Function.Name; name != "" && name != acc.name {
					acc.name += name
				}
				acc.arguments.WriteString(dtc.Function.Arguments)

				if !sendEvent(ctx, ch, StreamEvent{
					Type: EventToolCallDelta,
					ToolCall: &ToolCall{
						ID:        acc.id,
						Name:      acc.name,
						Arguments: dtc.Function.Arguments,
					},
				}) {
					return ctx.Err()
				}
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finishReason = *choice.FinishReason
			}
		}

		if chunk.Usage != nil {
			usage := chunk.Usage.toUsage()
			if !sendEvent(ctx, ch, StreamEvent{Type: EventUsage, Usage: &usage}) {
				return ctx.Err()
			}
		}
		return nil
	})
	if errors.Is(err, errStreamDone) {
		err = nil
	}
	if err != nil {
		return err
	}

	// Emit completed tool calls deterministically in the order the model
	// streamed them (ascending index), then the terminal event.
	if len(calls) > 0 {
		idxs := make([]int, 0, len(calls))
		for idx := range calls {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		for _, idx := range idxs {
			tc := calls[idx].toToolCall()
			if !sendEvent(ctx, ch, StreamEvent{Type: EventToolCallDone, ToolCall: &tc}) {
				return ctx.Err()
			}
		}
	}

	if finishReason == "" {
		switch {
		case !sawDone:
			// The connection closed without [DONE] and without a
			// finish_reason chunk: the response is partial. Treat it like a
			// length truncation so no partial tool call is executed.
			finishReason = "length"
		case len(calls) > 0:
			finishReason = "tool_calls"
		default:
			finishReason = "stop"
		}
	}
	sendEvent(ctx, ch, StreamEvent{Type: EventDone, FinishReason: finishReason})
	return nil
}
