package llm

import (
	"strings"
	"time"
)

// Role identifies the author of a chat message.
type Role = string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolCall is a model-issued request to invoke a tool.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON-encoded argument object
	// Signature is an opaque provider token attached to the call. Gemini
	// returns a thoughtSignature that must be replayed with the call on the
	// next turn; other providers ignore it.
	Signature string `json:"signature,omitempty"`
}

// ImagePart is an inline image attached to a user message.
type ImagePart struct {
	MIMEType string `json:"mime_type,omitempty"` // e.g. "image/png", "image/jpeg", "image/webp", "image/gif"
	Data     []byte `json:"data,omitempty"`
	Filename string `json:"filename,omitempty"`
}

// ThinkingBlock carries an opaque provider reasoning block (such as
// Anthropic's signed `thinking` or `redacted_thinking` blocks) that must be
// replayed verbatim before `tool_use` blocks on subsequent tool iterations.
type ThinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
}

// Message is a single chat message in provider-neutral form.
type Message struct {
	Role           string          `json:"role"`
	Content        string          `json:"content"`
	ThinkingBlocks []ThinkingBlock `json:"thinking_blocks,omitempty"`
	// Reasoning carries the assistant's provider reasoning text (the
	// OpenAI-wire reasoning_content). Thinking-mode models served through
	// OpenAI-compatible endpoints (DeepSeek, Kimi, MiMo) may require it to be
	// replayed on tool-call turns; adapters that do not use it ignore it.
	Reasoning  string      `json:"reasoning,omitempty"`
	ToolCalls  []ToolCall  `json:"tool_calls,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
	ToolName   string      `json:"tool_name,omitempty"`
	Images     []ImagePart `json:"images,omitempty"`
}

// ToolDef declares a tool the model may call.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"` // JSON schema for arguments
}

// Usage reports token accounting for one request.
type Usage struct {
	InputTokens         int `json:"input_tokens"`
	OutputTokens        int `json:"output_tokens"`
	CacheReadTokens     int `json:"cache_read_tokens"`
	CacheCreationTokens int `json:"cache_creation_tokens"`
	// Provider and Model attribute the usage to the adapter that actually
	// served the request when it differs from the caller's configured pair —
	// a fallback provider that took over after retries. The encoding of the
	// token fields follows that adapter, so pricing and context accounting
	// must read these first. Empty means the caller's configured pair.
	Provider string `json:"-"`
	Model    string `json:"-"`
	// Credential names the pool entry (its environment variable) that served
	// the request. It is a label, never a secret, and empty for single-key
	// setups and fallback providers.
	Credential string `json:"-"`
}

// Serving returns the provider and model that actually produced this usage:
// the adapter attribution when present, else the caller's configured pair.
func (u Usage) Serving(provider, model string) (string, string) {
	if u.Provider != "" {
		provider = u.Provider
	}
	if u.Model != "" {
		model = u.Model
	}
	return provider, model
}

// ChatRequest is a provider-neutral streaming chat request.
type ChatRequest struct {
	Model           string
	SystemPrompt    string
	Messages        []Message
	Tools           []ToolDef
	MaxTokens       int
	Temperature     *float64
	ReasoningEffort string // "", "off", "low", "medium", "high", "xhigh", "max"
	// PromptCacheKey opts into provider-side cache routing/correlation
	// (OpenAI-compatible prompt_cache_key). Empty omits the field entirely.
	PromptCacheKey string
	// IdleTimeout, when > 0, aborts the stream in Collect if no event arrives
	// for this long. It is consumed by Collect and never sent to providers.
	IdleTimeout time.Duration
	// CacheTTL selects prompt-cache retention where the provider supports it:
	// "" keeps the provider default (5 minutes), "1h" requests the extended
	// retention, and "off" disables cache writes entirely — one-shot requests
	// (titles, summaries, vision) should not pay cache-write prices.
	CacheTTL string
}

// StreamEventType discriminates StreamEvent payloads.
type StreamEventType string

const (
	EventTextDelta     StreamEventType = "text_delta"
	EventThinkingDelta StreamEventType = "thinking_delta"
	EventThinkingBlock StreamEventType = "thinking_block"
	EventToolCallDelta StreamEventType = "tool_call_delta"
	EventToolCallDone  StreamEventType = "tool_call_done"
	EventUsage         StreamEventType = "usage"
	EventDone          StreamEventType = "done"
	EventError         StreamEventType = "error"
)

// StreamEvent is one incremental event emitted while streaming a completion.
type StreamEvent struct {
	Type          StreamEventType
	Text          string
	ThinkingBlock *ThinkingBlock
	ToolCall      *ToolCall
	Usage         *Usage
	FinishReason  string
	Err           error
}

// CompletionResponse is the aggregated result of a streamed completion.
type CompletionResponse struct {
	Content        string
	Thinking       string
	ThinkingBlocks []ThinkingBlock
	ToolCalls      []ToolCall
	Usage          Usage
	FinishReason   string
}

// IsTruncatedFinish reports whether a provider finish reason means the
// response was cut off before the model finished: the output token limit was
// hit (length/max_tokens) or the stream ended incomplete. Tool calls in such
// a response are partial and must never be executed.
func IsTruncatedFinish(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length", "max_tokens", "incomplete":
		return true
	}
	return false
}
