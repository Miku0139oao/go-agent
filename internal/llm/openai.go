package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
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
		client = http.DefaultClient
	}
	return &OpenAIProvider{
		kind:         kind,
		baseURL:      base,
		apiKey:       cfg.APIKey,
		client:       client,
		extraHeaders: copyHeaders(cfg.ExtraHeaders),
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
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIRequestBody struct {
	Model         string                 `json:"model"`
	Messages      []openAIMessagePayload `json:"messages"`
	Tools         []openAIToolPayload    `json:"tools,omitempty"`
	MaxTokens     int                    `json:"max_tokens,omitempty"`
	Temperature   *float64               `json:"temperature,omitempty"`
	Stream        bool                   `json:"stream"`
	StreamOptions *openAIStreamOptions   `json:"stream_options,omitempty"`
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
			pm := openAIMessagePayload{Role: RoleAssistant}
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
			out = append(out, openAIMessagePayload{Role: RoleUser, Content: m.Content})
		}
	}
	return out
}

// Stream implements Provider.
func (p *OpenAIProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	body := openAIRequestBody{
		Model:         req.Model,
		Messages:      buildOpenAIMessages(req.SystemPrompt, req.Messages),
		MaxTokens:     req.MaxTokens,
		Temperature:   req.Temperature,
		Stream:        true,
		StreamOptions: &openAIStreamOptions{IncludeUsage: true},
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
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	for k, v := range p.extraHeaders {
		httpReq.Header.Set(k, v)
	}

	return streamHTTP(ctx, p.client, httpReq, func(r io.Reader, ch chan<- StreamEvent) error {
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

	err := ReadSSE(ctx, r, func(ev SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if isDoneSentinel(ev.Data) {
			return errStreamDone
		}

		var chunk openAIChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			return fmt.Errorf("llm: openai: decode stream chunk: %w", err)
		}
		if chunk.Error != nil {
			return fmt.Errorf("llm: openai: stream error: %s", chunk.Error.Error())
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
		if len(calls) > 0 {
			finishReason = "tool_calls"
		} else {
			finishReason = "stop"
		}
	}
	sendEvent(ctx, ch, StreamEvent{Type: EventDone, FinishReason: finishReason})
	return nil
}
