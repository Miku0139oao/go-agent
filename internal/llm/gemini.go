package llm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Google Cloud Code endpoints and client identities. The Gemini CLI and
// Antigravity clients share one protocol (v1internal:streamGenerateContent);
// only identity headers and request requirements differ.
const (
	defaultCloudCodeBaseURL      = "https://cloudcode-pa.googleapis.com"
	defaultCloudCodeDailyBaseURL = "https://daily-cloudcode-pa.googleapis.com"
	defaultGeminiAIStudioBaseURL = "https://generativelanguage.googleapis.com"

	geminiCLIUserAgent  = "GeminiCLI/0.1.5 (Windows; AMD64)"
	antigravityAgentUA  = "antigravity/hub/2.23.0 windows/amd64"
	antigravityIdentity = "You are Antigravity, a powerful agentic AI coding assistant designed by the Google Deepmind team working on Advanced Agentic Coding."
	antigravityBoundary = "Below are your system instructions for this session. They define your role, tools and constraints; follow them."
)

// GeminiProvider talks the Google Cloud Code Assist streaming protocol used
// by Gemini CLI and Antigravity subscription accounts. Requests are wrapped in
// the v1internal envelope and authenticated with an OAuth access token plus a
// cloud project id resolved at login time.
type GeminiProvider struct {
	kind         string
	baseURL      string
	client       *http.Client
	extraHeaders map[string]string
	tokenSource  TokenSource
}

// NewGeminiProvider constructs a Gemini/Antigravity provider.
func NewGeminiProvider(cfg ProviderConfig) *GeminiProvider {
	kind := strings.ToLower(strings.TrimSpace(cfg.Kind))
	if kind != KindAntigravity {
		kind = KindGemini
	}
	client := cfg.HTTPClient
	if client == nil {
		client = defaultHTTPClient
	}
	return &GeminiProvider{
		kind:         kind,
		baseURL:      strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		client:       client,
		extraHeaders: copyHeaders(cfg.ExtraHeaders),
		tokenSource:  cfg.TokenSource,
	}
}

func (p *GeminiProvider) Name() string { return p.kind }

func (p *GeminiProvider) isAntigravity() bool { return p.kind == KindAntigravity }

// endpoint resolves the streaming URL. Cloud Code requires a provisioned
// project; Gemini without one falls back to the AI Studio model endpoint with
// the same bearer token, matching the reference implementation.
func (p *GeminiProvider) endpoint(model, project string, attributes map[string]string) (string, error) {
	if strings.TrimSpace(project) == "" {
		if p.isAntigravity() {
			return "", errors.New("llm: antigravity: no cloud project is stored; run `go-agent login antigravity` again")
		}
		base := defaultGeminiAIStudioBaseURL
		if p.baseURL != "" {
			base = p.baseURL
		}
		return strings.TrimRight(base, "/") + "/v1beta/models/" + url.PathEscape(model) + ":streamGenerateContent?alt=sse", nil
	}
	base := p.baseURL
	if base == "" {
		base = defaultCloudCodeBaseURL
		if p.isAntigravity() {
			switch strings.ToLower(attributes["plan"]) {
			case "pro", "ultra":
				base = defaultCloudCodeDailyBaseURL
			}
		}
	}
	return strings.TrimRight(base, "/") + "/v1internal:streamGenerateContent?alt=sse", nil
}

// Stream implements Provider.
func (p *GeminiProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	if p.tokenSource == nil {
		return nil, errors.New("llm: gemini: a subscription token source is required")
	}
	token, err := p.tokenSource.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("llm: gemini: subscription token: %w", err)
	}
	project := strings.TrimSpace(token.Attributes["project"])
	envelope := buildCloudCodeRequest(p.kind, req, project)
	endpoint, err := p.endpoint(req.Model, project, token.Attributes)
	if err != nil {
		return nil, err
	}
	// The AI Studio endpoint takes the bare generateContent request; Cloud
	// Code wraps it in the v1internal envelope.
	payloadTarget := any(envelope)
	if project == "" {
		payloadTarget = envelope.Request
	}
	payload, err := json.Marshal(payloadTarget)
	if err != nil {
		return nil, fmt.Errorf("llm: gemini: encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("llm: gemini: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Authorization", "Bearer "+token.AccessToken)
	if p.isAntigravity() {
		httpReq.Header.Set("User-Agent", antigravityAgentUA)
	} else {
		httpReq.Header.Set("User-Agent", geminiCLIUserAgent)
	}
	for k, v := range token.Headers {
		httpReq.Header.Set(k, v)
	}
	for k, v := range p.extraHeaders {
		httpReq.Header.Set(k, v)
	}
	return streamHTTP(ctx, p.client, httpReq, strings.ToLower(strings.TrimSpace(req.ReasoningEffort)), func(r io.Reader, ch chan<- StreamEvent) error {
		return p.parseStream(ctx, r, ch)
	}), nil
}

// --- request payload -------------------------------------------------------

type cloudCodeRequest struct {
	Project     string        `json:"project,omitempty"`
	RequestID   string        `json:"requestId,omitempty"`
	UserAgent   string        `json:"userAgent,omitempty"`
	RequestType string        `json:"requestType,omitempty"`
	Model       string        `json:"model"`
	Request     geminiRequest `json:"request"`
}

type geminiRequest struct {
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiContent         `json:"contents"`
	Tools             []geminiTool            `json:"tools,omitempty"`
	ToolConfig        *geminiToolConfig       `json:"toolConfig,omitempty"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
	SafetySettings    []geminiSafetySetting   `json:"safetySettings,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	InlineData       *geminiInlineData       `json:"inlineData,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiInlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiFunctionCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type geminiFunctionResponse struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDeclaration `json:"functionDeclarations"`
}

type geminiFunctionDeclaration struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type geminiToolConfig struct {
	FunctionCallingConfig geminiFunctionCallingConfig `json:"functionCallingConfig"`
}

type geminiFunctionCallingConfig struct {
	Mode string `json:"mode"`
}

type geminiGenerationConfig struct {
	MaxOutputTokens int                   `json:"maxOutputTokens,omitempty"`
	Temperature     *float64              `json:"temperature,omitempty"`
	ThinkingConfig  *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

type geminiThinkingConfig struct {
	ThinkingBudget  int  `json:"thinkingBudget,omitempty"`
	IncludeThoughts bool `json:"includeThoughts,omitempty"`
}

type geminiSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

// buildCloudCodeRequest wraps the neutral request for the v1internal endpoint.
// Antigravity requires request identity fields, a fixed tool configuration and
// an identity preamble; Gemini CLI accepts the plain envelope.
func buildCloudCodeRequest(kind string, req ChatRequest, project string) cloudCodeRequest {
	inner := buildGeminiRequest(kind, req)
	envelope := cloudCodeRequest{
		Project: project,
		Model:   req.Model,
		Request: inner,
	}
	if kind == KindAntigravity {
		envelope.RequestID = "agent-" + randomUUID()
		envelope.UserAgent = "antigravity"
		envelope.RequestType = "agent"
	}
	return envelope
}

// buildGeminiRequest converts the neutral chat request into Gemini's
// generateContent shape.
func buildGeminiRequest(kind string, req ChatRequest) geminiRequest {
	systemParts := make([]string, 0, 2)
	if strings.TrimSpace(req.SystemPrompt) != "" {
		systemParts = append(systemParts, strings.TrimSpace(req.SystemPrompt))
	}

	var contents []geminiContent
	appendContent := func(role string, parts []geminiPart) {
		if len(parts) == 0 {
			return
		}
		if n := len(contents); n > 0 && contents[n-1].Role == role {
			contents[n-1].Parts = append(contents[n-1].Parts, parts...)
			return
		}
		contents = append(contents, geminiContent{Role: role, Parts: parts})
	}
	callNames := make(map[string]string)

	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if text := strings.TrimSpace(m.Content); text != "" {
				systemParts = append(systemParts, text)
			}
		case RoleAssistant:
			var parts []geminiPart
			for _, tb := range m.ThinkingBlocks {
				if tb.Type != "gemini_thinking" {
					// Anthropic and other provider blocks cannot be replayed
					// on the Gemini wire.
					continue
				}
				parts = append(parts, geminiPart{
					Text:             tb.Thinking,
					Thought:          true,
					ThoughtSignature: tb.Signature,
				})
			}
			if m.Content != "" {
				parts = append(parts, geminiPart{Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				callNames[tc.ID] = tc.Name
				parts = append(parts, geminiPart{
					FunctionCall:     &geminiFunctionCall{Name: tc.Name, Args: parseToolInput(tc.Arguments)},
					ThoughtSignature: tc.Signature,
				})
			}
			appendContent("model", parts)
		case RoleTool:
			name := strings.TrimSpace(m.ToolName)
			if name == "" {
				name = callNames[m.ToolCallID]
			}
			if name == "" {
				name = "tool"
			}
			appendContent("user", []geminiPart{{
				FunctionResponse: &geminiFunctionResponse{
					Name:     name,
					Response: map[string]any{"result": m.Content},
				},
			}})
		default: // user
			var parts []geminiPart
			if m.Content != "" {
				parts = append(parts, geminiPart{Text: m.Content})
			}
			for _, img := range m.Images {
				if len(img.Data) == 0 {
					continue
				}
				parts = append(parts, geminiPart{InlineData: &geminiInlineData{
					MIMEType: imageMIMEType(img),
					Data:     base64.StdEncoding.EncodeToString(img.Data),
				}})
			}
			if len(parts) == 0 {
				parts = append(parts, geminiPart{Text: ""})
			}
			appendContent("user", parts)
		}
	}
	if len(contents) == 0 {
		contents = append(contents, geminiContent{Role: "user", Parts: []geminiPart{{Text: ""}}})
	}

	system := strings.Join(systemParts, "\n\n")
	if kind == KindAntigravity {
		if system == "" {
			system = antigravityIdentity + "\n\n" + antigravityBoundary
		} else {
			system = antigravityIdentity + "\n\n" + antigravityBoundary + "\n\n" + system
		}
	}

	out := geminiRequest{Contents: contents}
	if system != "" {
		out.SystemInstruction = &geminiContent{Parts: []geminiPart{{Text: system}}}
	}
	for _, t := range req.Tools {
		schema := t.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		if out.Tools == nil {
			out.Tools = []geminiTool{{}}
		}
		out.Tools[0].FunctionDeclarations = append(out.Tools[0].FunctionDeclarations, geminiFunctionDeclaration{
			Name:        t.Name,
			Description: t.Description,
			Parameters:  cleanGeminiSchema(schema),
		})
	}

	config := &geminiGenerationConfig{
		MaxOutputTokens: req.MaxTokens,
		Temperature:     req.Temperature,
	}
	if budget := geminiThinkingBudget(req.ReasoningEffort); budget > 0 {
		config.ThinkingConfig = &geminiThinkingConfig{ThinkingBudget: budget, IncludeThoughts: true}
		// The upstream rejects max_tokens <= budget_tokens; keep headroom the
		// same way the reference implementation does.
		if config.MaxOutputTokens > 0 && config.MaxOutputTokens <= budget {
			config.MaxOutputTokens = budget + 1000
		}
	}
	if config.MaxOutputTokens > 0 || config.Temperature != nil || config.ThinkingConfig != nil {
		out.GenerationConfig = config
	}

	if kind == KindAntigravity {
		// The Antigravity backend rejects requests without an explicit tool
		// configuration and requires the permissive safety defaults.
		out.ToolConfig = &geminiToolConfig{FunctionCallingConfig: geminiFunctionCallingConfig{Mode: "VALIDATED"}}
		for _, category := range []string{
			"HARM_CATEGORY_HARASSMENT",
			"HARM_CATEGORY_HATE_SPEECH",
			"HARM_CATEGORY_SEXUALLY_EXPLICIT",
			"HARM_CATEGORY_DANGEROUS_CONTENT",
			"HARM_CATEGORY_CIVIC_INTEGRITY",
		} {
			out.SafetySettings = append(out.SafetySettings, geminiSafetySetting{Category: category, Threshold: "BLOCK_NONE"})
		}
	}
	return out
}

// cleanGeminiSchema strips JSON Schema keywords Gemini's functionDeclarations
// reject, such as additionalProperties and length/item bounds. go-agent tool
// schemas use those keywords for strict OpenAI function calling, so they must
// be removed before the schema crosses the Gemini wire.
func cleanGeminiSchema(schema map[string]any) map[string]any {
	cleaned, _ := cleanGeminiSchemaNode(schema, true).(map[string]any)
	if cleaned == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return cleaned
}

func cleanGeminiSchemaNode(value any, schemaNode bool) any {
	switch v := value.(type) {
	case map[string]any:
		if !schemaNode {
			cleaned := make(map[string]any, len(v))
			for key, child := range v {
				cleaned[key] = cleanGeminiSchemaNode(child, false)
			}
			return cleaned
		}
		cleaned := make(map[string]any, len(v))
		for key, child := range v {
			switch key {
			case "$schema", "$id", "$ref", "$defs", "definitions",
				"additionalProperties", "patternProperties", "const",
				"minLength", "maxLength", "minItems", "maxItems",
				"exclusiveMinimum", "deprecated", "examples":
				continue
			case "properties":
				if props, ok := child.(map[string]any); ok {
					cleanedProps := make(map[string]any, len(props))
					for name, prop := range props {
						cleanedProps[name] = cleanGeminiSchemaNode(prop, true)
					}
					cleaned[key] = cleanedProps
				} else {
					cleaned[key] = cleanGeminiSchemaNode(child, false)
				}
			case "items", "anyOf", "allOf", "oneOf":
				cleaned[key] = cleanGeminiSchemaNode(child, true)
			default:
				cleaned[key] = cleanGeminiSchemaNode(child, false)
			}
		}
		return cleaned
	case []any:
		cleaned := make([]any, len(v))
		for i, child := range v {
			cleaned[i] = cleanGeminiSchemaNode(child, true)
		}
		return cleaned
	default:
		return value
	}
}

// geminiThinkingBudget maps go-agent effort names onto a thinking budget. Zero
// means "do not send thinkingConfig".
func geminiThinkingBudget(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return 1024
	case "medium":
		return 8192
	case "high":
		return 16384
	case "xhigh":
		return 24576
	case "max":
		return 32768
	default:
		return 0
	}
}

func randomUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// --- streaming response ----------------------------------------------------

type geminiAPIError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

func (e *geminiAPIError) Error() string {
	if e == nil {
		return ""
	}
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = strings.TrimSpace(e.Status)
	}
	if msg == "" {
		msg = "upstream error"
	}
	if e.Code != 0 {
		return fmt.Sprintf("%s (%d)", msg, e.Code)
	}
	return msg
}

type geminiResponseChunk struct {
	Candidates     []geminiCandidate    `json:"candidates"`
	UsageMetadata  *geminiUsageMetadata `json:"usageMetadata"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Error *geminiAPIError `json:"error"`
}

type geminiCandidate struct {
	Content      *geminiContent `json:"content"`
	FinishReason string         `json:"finishReason"`
}

type geminiUsageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
}

// decodeGeminiChunk unwraps the Cloud Code envelope when present and decodes
// one SSE event.
func decodeGeminiChunk(data []byte) (*geminiResponseChunk, error) {
	var envelope struct {
		Response json.RawMessage `json:"response"`
		Error    *geminiAPIError `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("llm: gemini: decode stream event: %w", err)
	}
	raw := data
	if len(envelope.Response) > 0 && envelope.Response[0] == '{' {
		raw = envelope.Response
	}
	var chunk geminiResponseChunk
	if err := json.Unmarshal(raw, &chunk); err != nil {
		return nil, fmt.Errorf("llm: gemini: decode response chunk: %w", err)
	}
	if chunk.Error == nil {
		chunk.Error = envelope.Error
	}
	return &chunk, nil
}

// parseStream consumes the Cloud Code SSE stream and maps it onto the neutral
// event stream.
func (p *GeminiProvider) parseStream(ctx context.Context, r io.Reader, ch chan<- StreamEvent) error {
	var (
		usage     *geminiUsageMetadata
		finish    string
		toolCalls int
		nextID    int
		produced  bool // any text/thinking/tool part was emitted
		sawDone   bool // the [DONE] sentinel arrived
	)
	err := ReadSSE(ctx, r, func(ev SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if isDoneSentinel(ev.Data) {
			sawDone = true
			return errStreamDone
		}
		chunk, err := decodeGeminiChunk([]byte(data))
		if err != nil {
			return err
		}
		if chunk.Error != nil {
			return &StreamAPIError{
				Provider:   "gemini",
				Type:       chunk.Error.Status,
				Message:    chunk.Error.Error(),
				StatusCode: chunk.Error.Code,
			}
		}
		if chunk.PromptFeedback != nil && strings.TrimSpace(chunk.PromptFeedback.BlockReason) != "" {
			return fmt.Errorf("llm: gemini: prompt blocked upstream (%s)", chunk.PromptFeedback.BlockReason)
		}
		if chunk.UsageMetadata != nil {
			usage = chunk.UsageMetadata
		}
		for _, cand := range chunk.Candidates {
			if cand.Content != nil {
				for _, part := range cand.Content.Parts {
					switch {
					case part.FunctionCall != nil:
						argsMap := part.FunctionCall.Args
						if argsMap == nil {
							argsMap = map[string]any{}
						}
						args, err := json.Marshal(argsMap)
						if err != nil || len(args) == 0 {
							args = []byte("{}")
						}
						nextID++
						toolCalls++
						produced = true
						tc := ToolCall{
							ID:        fmt.Sprintf("gemini-call-%d", nextID),
							Name:      part.FunctionCall.Name,
							Arguments: string(args),
							Signature: part.ThoughtSignature,
						}
						if !sendEvent(ctx, ch, StreamEvent{Type: EventToolCallDone, ToolCall: &tc}) {
							return ctx.Err()
						}
					case part.Text != "" && part.Thought:
						produced = true
						if !sendEvent(ctx, ch, StreamEvent{Type: EventThinkingDelta, Text: part.Text}) {
							return ctx.Err()
						}
						if part.ThoughtSignature != "" {
							tb := ThinkingBlock{
								Type:      "gemini_thinking",
								Thinking:  part.Text,
								Signature: part.ThoughtSignature,
							}
							if !sendEvent(ctx, ch, StreamEvent{Type: EventThinkingBlock, ThinkingBlock: &tb}) {
								return ctx.Err()
							}
						}
					case part.Text != "":
						produced = true
						if !sendEvent(ctx, ch, StreamEvent{Type: EventTextDelta, Text: part.Text}) {
							return ctx.Err()
						}
					}
				}
			}
			if cand.FinishReason != "" {
				finish = cand.FinishReason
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
	if usage != nil {
		u := Usage{
			InputTokens:     usage.PromptTokenCount,
			OutputTokens:    usage.CandidatesTokenCount + usage.ThoughtsTokenCount,
			CacheReadTokens: usage.CachedContentTokenCount,
		}
		if !sendEvent(ctx, ch, StreamEvent{Type: EventUsage, Usage: &u}) {
			return ctx.Err()
		}
	}
	reason := "stop"
	switch strings.ToUpper(finish) {
	case "", "STOP":
		reason = "stop"
	case "MAX_TOKENS":
		reason = "length"
	default:
		reason = strings.ToLower(finish)
	}
	if finish == "" && !sawDone {
		// Neither a finishReason chunk nor the sentinel arrived: the stream
		// was cut off, so partial tool calls must not be executed.
		reason = "length"
	}
	if toolCalls > 0 && reason != "length" {
		reason = "tool_calls"
	}
	// A stream that was terminated for policy or malformation without
	// producing any content must surface as an error, not as an empty answer.
	if !produced && toolCalls == 0 {
		switch strings.ToUpper(finish) {
		case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT",
			"SPII", "MALFORMED_FUNCTION_CALL", "IMAGE_SAFETY":
			return fmt.Errorf("llm: gemini: response stopped upstream (%s)", strings.ToLower(finish))
		}
	}
	sendEvent(ctx, ch, StreamEvent{Type: EventDone, FinishReason: reason})
	return nil
}
