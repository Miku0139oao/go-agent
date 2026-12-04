package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	defaultOpenAIResponsesBaseURL = "https://api.openai.com/v1"
	defaultCodexBaseURL           = "https://chatgpt.com/backend-api/codex"
)

// OpenAIResponsesProvider talks the OpenAI Responses API streaming protocol.
// The "codex" kind targets the ChatGPT subscription backend
// (chatgpt.com/backend-api/codex), which accepts subscription OAuth tokens and
// requires store=false plus a handful of Codex identity headers supplied by
// the TokenSource.
type OpenAIResponsesProvider struct {
	kind         string
	baseURL      string
	apiKey       string
	client       *http.Client
	extraHeaders map[string]string
	tokenSource  TokenSource
}

// NewOpenAIResponsesProvider constructs a Responses API provider.
func NewOpenAIResponsesProvider(cfg ProviderConfig) *OpenAIResponsesProvider {
	kind := strings.ToLower(strings.TrimSpace(cfg.Kind))
	if kind == "" {
		kind = KindOpenAIResponses
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		if kind == KindCodex {
			base = defaultCodexBaseURL
		} else {
			base = defaultOpenAIResponsesBaseURL
		}
	}
	client := cfg.HTTPClient
	if client == nil {
		client = defaultHTTPClient
	}
	return &OpenAIResponsesProvider{
		kind:         kind,
		baseURL:      base,
		apiKey:       cfg.APIKey,
		client:       client,
		extraHeaders: copyHeaders(cfg.ExtraHeaders),
		tokenSource:  cfg.TokenSource,
	}
}

func (p *OpenAIResponsesProvider) Name() string { return p.kind }

// endpoint returns the Responses API URL, appending the path unless the base
// URL already includes it.
func (p *OpenAIResponsesProvider) endpoint() string {
	if strings.HasSuffix(p.baseURL, "/responses") {
		return p.baseURL
	}
	return p.baseURL + "/responses"
}

// --- request payload -------------------------------------------------------

type responsesContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

type responsesInputItem struct {
	Type      string                 `json:"type,omitempty"`
	Role      string                 `json:"role,omitempty"`
	Content   []responsesContentPart `json:"content,omitempty"`
	CallID    string                 `json:"call_id,omitempty"`
	Name      string                 `json:"name,omitempty"`
	Arguments string                 `json:"arguments,omitempty"`
	Output    string                 `json:"output,omitempty"`
	// Reasoning items (type "reasoning") replayed from an earlier response.
	// With store=false the encrypted content is what preserves the model's
	// chain of thought across tool iterations.
	ID               string            `json:"id,omitempty"`
	EncryptedContent string            `json:"encrypted_content,omitempty"`
	Summary          []json.RawMessage `json:"summary,omitempty"`
}

// responsesReasoningBlockType marks ThinkingBlocks that carry a Responses
// reasoning item for replay on the next request.
const responsesReasoningBlockType = "responses_reasoning"

type responsesTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Strict      bool           `json:"strict"`
}

type responsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type responsesRequestBody struct {
	Model        string               `json:"model"`
	Instructions string               `json:"instructions,omitempty"`
	Input        []responsesInputItem `json:"input"`
	Tools        []responsesTool      `json:"tools,omitempty"`
	Reasoning    *responsesReasoning  `json:"reasoning,omitempty"`
	// PromptCacheKey opts into provider-side cache routing/correlation,
	// mirroring the Chat Completions adapter (audit #27).
	PromptCacheKey string `json:"prompt_cache_key,omitempty"`
	// Include asks for reasoning.encrypted_content so reasoning items can be
	// replayed despite store=false.
	Include []string `json:"include,omitempty"`
	Stream  bool     `json:"stream"`
	Store   bool     `json:"store"`
}

// buildResponsesRequest converts a neutral chat request to the Responses wire
// shape. Mid-conversation system messages are folded into instructions,
// because the ChatGPT backend rejects role=system input items.
func buildResponsesRequest(req ChatRequest) responsesRequestBody {
	instructions := strings.TrimSpace(req.SystemPrompt)
	input := make([]responsesInputItem, 0, len(req.Messages))
	appendSystem := func(text string) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		if instructions == "" {
			instructions = text
			return
		}
		instructions += "\n\n" + text
	}

	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			appendSystem(m.Content)
		case RoleAssistant:
			// Reasoning items replayed from the previous response must come
			// before the assistant text and its function calls.
			for _, tb := range m.ThinkingBlocks {
				if tb.Type != responsesReasoningBlockType || strings.TrimSpace(tb.Data) == "" {
					continue
				}
				var replay responsesInputItem
				if err := json.Unmarshal([]byte(tb.Data), &replay); err != nil {
					continue
				}
				if replay.ID == "" && replay.EncryptedContent == "" {
					continue
				}
				replay.Type = "reasoning"
				replay.Role = ""
				replay.Content = nil
				replay.CallID = ""
				replay.Name = ""
				replay.Arguments = ""
				replay.Output = ""
				input = append(input, replay)
			}
			if m.Content != "" || len(m.ToolCalls) == 0 {
				input = append(input, responsesInputItem{
					Type:    "message",
					Role:    RoleAssistant,
					Content: []responsesContentPart{{Type: "output_text", Text: m.Content}},
				})
			}
			for _, tc := range m.ToolCalls {
				args := tc.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				input = append(input, responsesInputItem{
					Type:      "function_call",
					CallID:    tc.ID,
					Name:      tc.Name,
					Arguments: args,
				})
			}
		case RoleTool:
			input = append(input, responsesInputItem{
				Type:   "function_call_output",
				CallID: m.ToolCallID,
				Output: m.Content,
			})
		default:
			parts := make([]responsesContentPart, 0, len(m.Images)+1)
			if m.Content != "" {
				parts = append(parts, responsesContentPart{Type: "input_text", Text: m.Content})
			}
			for _, img := range m.Images {
				if len(img.Data) == 0 {
					continue
				}
				parts = append(parts, responsesContentPart{
					Type:     "input_image",
					ImageURL: imageDataURL(img),
				})
			}
			if len(parts) == 0 {
				parts = append(parts, responsesContentPart{Type: "input_text", Text: ""})
			}
			input = append(input, responsesInputItem{Type: "message", Role: RoleUser, Content: parts})
		}
	}
	if len(input) == 0 {
		input = append(input, responsesInputItem{
			Type:    "message",
			Role:    RoleUser,
			Content: []responsesContentPart{{Type: "input_text", Text: ""}},
		})
	}

	body := responsesRequestBody{
		Model:          req.Model,
		Instructions:   instructions,
		Input:          input,
		PromptCacheKey: req.PromptCacheKey,
		Include:        []string{"reasoning.encrypted_content"},
		Stream:         true,
		Store:          false,
	}
	for _, t := range req.Tools {
		params := t.Parameters
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		body.Tools = append(body.Tools, responsesTool{
			Type:        "function",
			Name:        t.Name,
			Description: t.Description,
			Parameters:  params,
		})
	}
	if effort := responsesEffort(req.ReasoningEffort); effort != "" {
		body.Reasoning = &responsesReasoning{Effort: effort, Summary: "auto"}
	}
	return body
}

// responsesEffort maps go-agent effort names onto Responses reasoning values.
func responsesEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "", "off":
		return ""
	// The Responses enum tops out at xhigh; max degrades to it.
	case "xhigh", "max":
		return "xhigh"
	case "low", "medium", "high":
		return strings.ToLower(strings.TrimSpace(effort))
	default:
		return "medium"
	}
}

// Stream implements Provider.
func (p *OpenAIResponsesProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	payload, err := json.Marshal(buildResponsesRequest(req))
	if err != nil {
		return nil, fmt.Errorf("llm: responses: encode request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint(), bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("llm: responses: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.tokenSource != nil {
		token, err := p.tokenSource.Token(ctx)
		if err != nil {
			return nil, fmt.Errorf("llm: responses: subscription token: %w", err)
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
		// Same sticky-routing contract as the Chat Completions adapter: both
		// wires carry X-Session-Id when cache routing is enabled, and its
		// value is the stable profile-level key, not the conversation id.
		httpReq.Header.Set("X-Session-Id", req.PromptCacheKey)
	}

	return streamHTTP(ctx, p.client, httpReq, responsesEffort(req.ReasoningEffort), func(r io.Reader, ch chan<- StreamEvent) error {
		return p.parseStream(ctx, r, ch)
	}), nil
}

// --- streaming response ----------------------------------------------------

type responsesStreamError struct {
	Code    string `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (e *responsesStreamError) Error() string {
	if e == nil {
		return ""
	}
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = strings.TrimSpace(e.Code)
	}
	if e.Type != "" {
		return fmt.Sprintf("%s (%s)", msg, e.Type)
	}
	return msg
}

type responsesUsagePayload struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func (u *responsesUsagePayload) toUsage() Usage {
	if u == nil {
		return Usage{}
	}
	out := Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
	if u.InputTokensDetails != nil {
		out.CacheReadTokens = u.InputTokensDetails.CachedTokens
	}
	return out
}

type responsesStreamItem struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	// Reasoning items carry these fields when include requests them.
	EncryptedContent string            `json:"encrypted_content"`
	Summary          []json.RawMessage `json:"summary"`
}

type responsesStreamResponse struct {
	Status string                 `json:"status"`
	Usage  *responsesUsagePayload `json:"usage"`
	Error  *responsesStreamError  `json:"error"`
	Output []responsesStreamItem  `json:"output"`
}

type responsesStreamEvent struct {
	Type      string                   `json:"type"`
	Delta     string                   `json:"delta"`
	ItemID    string                   `json:"item_id"`
	Arguments string                   `json:"arguments"`
	Item      *responsesStreamItem     `json:"item"`
	Response  *responsesStreamResponse `json:"response"`
	Error     *responsesStreamError    `json:"error"`
	Message   string                   `json:"message"`
	Code      string                   `json:"code"`
}

type responsesCallAccumulator struct {
	callID    string
	name      string
	arguments strings.Builder
	done      bool
}

func (a *responsesCallAccumulator) toToolCall() ToolCall {
	args := a.arguments.String()
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	return ToolCall{ID: a.callID, Name: a.name, Arguments: args}
}

// parseStream consumes the Responses SSE stream and maps it onto the neutral
// event stream.
func (p *OpenAIResponsesProvider) parseStream(ctx context.Context, r io.Reader, ch chan<- StreamEvent) error {
	calls := make(map[string]*responsesCallAccumulator)
	finishReason := ""
	sawDone := false

	emitDoneCalls := func() bool {
		for _, acc := range calls {
			if acc.done {
				continue
			}
			tc := acc.toToolCall()
			acc.done = true
			if !sendEvent(ctx, ch, StreamEvent{Type: EventToolCallDone, ToolCall: &tc}) {
				return false
			}
		}
		return true
	}

	err := ReadSSE(ctx, r, func(ev SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if isDoneSentinel(ev.Data) {
			sawDone = true
			return errStreamDone
		}
		var event responsesStreamEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return fmt.Errorf("llm: responses: decode stream event: %w", err)
		}
		eventType := strings.TrimSpace(event.Type)
		if eventType == "" {
			eventType = strings.TrimSpace(ev.Event)
		}
		switch eventType {
		case "response.output_text.delta":
			if event.Delta != "" {
				if !sendEvent(ctx, ch, StreamEvent{Type: EventTextDelta, Text: event.Delta}) {
					return ctx.Err()
				}
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if event.Delta != "" {
				if !sendEvent(ctx, ch, StreamEvent{Type: EventThinkingDelta, Text: event.Delta}) {
					return ctx.Err()
				}
			}
		case "response.output_item.added":
			item := event.Item
			if item != nil && item.Type == "function_call" {
				acc := &responsesCallAccumulator{callID: item.CallID, name: item.Name}
				if item.Arguments != "" {
					acc.arguments.WriteString(item.Arguments)
				}
				key := item.ID
				if key == "" {
					key = item.CallID
				}
				if key != "" {
					calls[key] = acc
				}
			}
		case "response.function_call_arguments.delta":
			key := event.ItemID
			acc, ok := calls[key]
			if !ok {
				acc = &responsesCallAccumulator{}
				calls[key] = acc
			}
			acc.arguments.WriteString(event.Delta)
			if event.Delta != "" {
				if !sendEvent(ctx, ch, StreamEvent{
					Type:     EventToolCallDelta,
					ToolCall: &ToolCall{ID: acc.callID, Name: acc.name, Arguments: event.Delta},
				}) {
					return ctx.Err()
				}
			}
		case "response.function_call_arguments.done":
			key := event.ItemID
			acc, ok := calls[key]
			if !ok {
				acc = &responsesCallAccumulator{}
				calls[key] = acc
			}
			if event.Arguments != "" {
				acc.arguments.Reset()
				acc.arguments.WriteString(event.Arguments)
			}
		case "response.output_item.done":
			item := event.Item
			if item != nil && item.Type == "reasoning" && (item.ID != "" || item.EncryptedContent != "") {
				// Preserve the reasoning item so the next request can replay
				// it verbatim; with store=false the encrypted content is the
				// only way to keep the chain of thought across tool calls.
				replay := responsesInputItem{
					Type:             "reasoning",
					ID:               item.ID,
					EncryptedContent: item.EncryptedContent,
					Summary:          item.Summary,
				}
				if payload, err := json.Marshal(replay); err == nil {
					tb := ThinkingBlock{Type: responsesReasoningBlockType, Data: string(payload)}
					if !sendEvent(ctx, ch, StreamEvent{Type: EventThinkingBlock, ThinkingBlock: &tb}) {
						return ctx.Err()
					}
				}
			}
			if item != nil && item.Type == "function_call" {
				key := item.ID
				if key == "" {
					key = item.CallID
				}
				acc, ok := calls[key]
				if !ok {
					acc = &responsesCallAccumulator{}
					calls[key] = acc
				}
				if item.CallID != "" {
					acc.callID = item.CallID
				}
				if item.Name != "" {
					acc.name = item.Name
				}
				if item.Arguments != "" {
					acc.arguments.Reset()
					acc.arguments.WriteString(item.Arguments)
				}
				if !acc.done {
					tc := acc.toToolCall()
					acc.done = true
					if !sendEvent(ctx, ch, StreamEvent{Type: EventToolCallDone, ToolCall: &tc}) {
						return ctx.Err()
					}
				}
			}
		case "response.completed", "response.done":
			if event.Response != nil && event.Response.Usage != nil {
				usage := event.Response.Usage.toUsage()
				if !sendEvent(ctx, ch, StreamEvent{Type: EventUsage, Usage: &usage}) {
					return ctx.Err()
				}
			}
			if len(calls) > 0 {
				finishReason = "tool_calls"
			} else {
				finishReason = "stop"
			}
			return errStreamDone
		case "response.incomplete":
			if event.Response != nil && event.Response.Usage != nil {
				usage := event.Response.Usage.toUsage()
				if !sendEvent(ctx, ch, StreamEvent{Type: EventUsage, Usage: &usage}) {
					return ctx.Err()
				}
			}
			finishReason = "length"
			return errStreamDone
		case "response.failed":
			if event.Response != nil && event.Response.Error != nil {
				return &StreamAPIError{Provider: "responses", Type: event.Response.Error.Code, Message: event.Response.Error.Message}
			}
			return &StreamAPIError{Provider: "responses", Message: "response failed"}
		case "error":
			if event.Error != nil {
				return &StreamAPIError{Provider: "responses", Type: event.Error.Code, Message: event.Error.Message}
			}
			msg := strings.TrimSpace(event.Message)
			if msg == "" {
				msg = "upstream error event"
			}
			return &StreamAPIError{Provider: "responses", Type: event.Code, Message: msg}
		}
		return nil
	})
	if errors.Is(err, errStreamDone) {
		err = nil
	}
	if err != nil {
		return err
	}
	if !emitDoneCalls() {
		return ctx.Err()
	}
	if finishReason == "" {
		switch {
		case !sawDone:
			// Clean EOF without response.completed/incomplete or [DONE]:
			// the stream was cut off; keep partial calls non-executable.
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
