// Package acp implements the Agent Client Protocol (ACP) v1: a JSON-RPC 2.0
// protocol spoken over newline-delimited JSON on stdio. It is designed to be
// embedded by an editor or IDE client (Zed, JetBrains, T3 Code, ...).
//
// The package deliberately depends only on the standard library and does not
// import agent or CLI packages. Wire it to a concrete agent by implementing the
// Backend and Session interfaces.
package acp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ProtocolVersion is the ACP protocol version implemented by this package.
const ProtocolVersion = 1

// JSON-RPC 2.0 error codes.
const (
	ErrCodeParse          = -32700
	ErrCodeInvalidRequest = -32600
	ErrCodeMethodNotFound = -32601
	ErrCodeInvalidParams  = -32602
	ErrCodeInternal       = -32603
)

// Stop reasons reported by session/prompt.
const (
	StopEndTurn   = "end_turn"
	StopCancelled = "cancelled"
	StopMaxTokens = "max_tokens"
	StopRefused   = "refused"
)

// AgentName identifies this agent in initialize responses.
const AgentName = "go-agent"

// AgentVersion is the version reported in initialize responses. The CLI sets it
// from the build version so clients (and their logs) can tell builds apart
// instead of seeing a constant that never matches the binary.
var AgentVersion = "0.1.0"

// PermissionDecision is the backend-facing outcome of a permission request.
// It intentionally differs from the ACP option IDs clients send back.
type PermissionDecision string

const (
	// DecisionAllowOnce permits a single tool invocation.
	DecisionAllowOnce PermissionDecision = "allow_once"
	// DecisionAllowAlways permits the tool for the rest of the session.
	DecisionAllowAlways PermissionDecision = "allow_always"
	// DecisionDeny rejects the invocation. A cancelled permission request is
	// also reported as DecisionDeny.
	DecisionDeny PermissionDecision = "deny"
)

// Permission option IDs and kinds used in session/request_permission.
const (
	OptionAllowOnce   = "allow_once"
	OptionAllowAlways = "allow_always"
	OptionRejectOnce  = "reject_once"
)

// Permission outcome values used by ACP clients.
const (
	PermissionOutcomeSelected  = "selected"
	PermissionOutcomeCancelled = "cancelled"
)

// Session update discriminators for session/update notifications.
const (
	UpdateUserMessageChunk  = "user_message_chunk"
	UpdateAgentMessageChunk = "agent_message_chunk"
	UpdateAgentThoughtChunk = "agent_thought_chunk"
	UpdateToolCall          = "tool_call"
	UpdateToolCallUpdate    = "tool_call_update"
	// UpdateConfigOption carries a refreshed []SessionConfigOption list after a
	// configuration change.
	UpdateConfigOption = "config_option_update"
)

// Session config option categories. Clients such as T3 Code drive their model
// picker from category "model", their reasoning-effort control from
// "thought_level", and their mode picker from "mode".
const (
	ConfigCategoryMode         = "mode"
	ConfigCategoryModel        = "model"
	ConfigCategoryThoughtLevel = "thought_level"
)

// ConfigOptionTypeSelect is the only config option type emitted; every option
// is a single-choice list.
const ConfigOptionTypeSelect = "select"

// Tool call kinds.
const (
	ToolKindRead    = "read"
	ToolKindEdit    = "edit"
	ToolKindDelete  = "delete"
	ToolKindMove    = "move"
	ToolKindSearch  = "search"
	ToolKindExecute = "execute"
	ToolKindThink   = "think"
	ToolKindFetch   = "fetch"
	ToolKindOther   = "other"
)

// Tool call statuses.
const (
	ToolStatusPending    = "pending"
	ToolStatusInProgress = "in_progress"
	ToolStatusCompleted  = "completed"
	ToolStatusFailed     = "failed"
)

// ToolContentTypeContent is the ACP tool content variant carrying ContentBlock.
const ToolContentTypeContent = "content"

// Content block types.
const (
	ContentTypeText         = "text"
	ContentTypeImage        = "image"
	ContentTypeAudio        = "audio"
	ContentTypeResource     = "resource"
	ContentTypeResourceLink = "resource_link"
)

// ModeDefault is the mode advertised when a session does not report its own.
const ModeDefault = "default"

// TurnEvent type discriminators. They match the agent package's event names.
const (
	EventTextDelta     = "text_delta"
	EventThinkingDelta = "thinking_delta"
	EventToolStart     = "tool_start"
	EventToolEnd       = "tool_end"
)

// Errors a Session may return from RunPrompt to select a stop reason. Return
// a context.Canceled error (or allow the context to be cancelled) for
// StopCancelled.
var (
	ErrTurnCancelled = errors.New("acp: turn cancelled")
	ErrMaxTokens     = errors.New("acp: max tokens exceeded")
	ErrRefused       = errors.New("acp: model refused")
)

// ---------------------------------------------------------------------------
// JSON-RPC 2.0 envelope
// ---------------------------------------------------------------------------

// RPCMessage is a JSON-RPC 2.0 request, response, or notification. Method is
// set for requests and notifications; a response carries a non-empty ID and
// either Result or Error.
type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error implements the error interface.
func (e *RPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("json-rpc error %d: %s", e.Code, e.Message)
}

// ---------------------------------------------------------------------------
// initialize / authenticate
// ---------------------------------------------------------------------------

// Implementation describes a client or agent implementation.
type Implementation struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version,omitempty"`
}

// FileSystemCapability reports client filesystem support.
type FileSystemCapability struct {
	ReadTextFile  bool `json:"readTextFile,omitempty"`
	WriteTextFile bool `json:"writeTextFile,omitempty"`
}

// ClientCapabilities reports what the client can do for the agent.
type ClientCapabilities struct {
	FS       *FileSystemCapability `json:"fs,omitempty"`
	Terminal bool                  `json:"terminal,omitempty"`
}

// InitializeParams is the client's initialize request.
type InitializeParams struct {
	ProtocolVersion    int                 `json:"protocolVersion"`
	ClientCapabilities *ClientCapabilities `json:"clientCapabilities,omitempty"`
	ClientInfo         *Implementation     `json:"clientInfo,omitempty"`
}

// PromptCapabilities reports which prompt content the agent accepts.
type PromptCapabilities struct {
	Image           bool `json:"image,omitempty"`
	Audio           bool `json:"audio,omitempty"`
	EmbeddedContext bool `json:"embeddedContext,omitempty"`
}

// AgentCapabilities reports what the agent supports.
type AgentCapabilities struct {
	LoadSession        bool                `json:"loadSession,omitempty"`
	PromptCapabilities *PromptCapabilities `json:"promptCapabilities,omitempty"`
}

// AuthMethod is one advertised authentication method.
type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// InitializeResult is the agent's initialize response.
type InitializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	AgentInfo         Implementation    `json:"agentInfo"`
	AuthMethods       []AuthMethod      `json:"authMethods"`
}

// AuthenticateParams is the client's authenticate request. This server accepts
// any method and performs no authentication.
type AuthenticateParams struct {
	MethodID string `json:"methodId"`
}

// ---------------------------------------------------------------------------
// sessions
// ---------------------------------------------------------------------------

// EnvVar is a name/value pair used by MCP server environment and headers.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MCPServerSpec describes an MCP server the client asks the agent to connect.
type MCPServerSpec struct {
	Type    string   `json:"type,omitempty"` // "stdio", "http", or "sse"
	Name    string   `json:"name"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	Env     []EnvVar `json:"env,omitempty"`
	URL     string   `json:"url,omitempty"`
	Headers []EnvVar `json:"headers,omitempty"`
}

// SessionMode is one selectable session mode.
type SessionMode struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SessionModes lists a session's current and available modes.
type SessionModes struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

// SessionNewParams is the client's session/new request.
type SessionNewParams struct {
	Cwd        string          `json:"cwd"`
	MCPServers []MCPServerSpec `json:"mcpServers"`
}

// SessionNewResult is the agent's session/new response.
type SessionNewResult struct {
	SessionID string        `json:"sessionId"`
	Modes     *SessionModes `json:"modes,omitempty"`
	// ConfigOptions advertises the session's selectable configuration (model,
	// thought level, mode) with category fields. Newer clients ignore the
	// legacy modes object and drive their pickers from these.
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

// SessionLoadParams is the client's session/load request.
type SessionLoadParams struct {
	SessionID  string          `json:"sessionId"`
	Cwd        string          `json:"cwd"`
	MCPServers []MCPServerSpec `json:"mcpServers"`
}

// SessionLoadResult is the agent's session/load response.
type SessionLoadResult struct {
	Modes         *SessionModes         `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

// SessionCancelParams is the session/cancel notification payload.
type SessionCancelParams struct {
	SessionID string `json:"sessionId"`
}

// SessionSetModeParams is the session/set_mode request payload.
type SessionSetModeParams struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
}

// SessionSetModelParams is the session/set_model request payload.
type SessionSetModelParams struct {
	SessionID string `json:"sessionId"`
	ModelID   string `json:"modelId"`
}

// SessionConfigOptionValue is one selectable value of a config option.
type SessionConfigOptionValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SessionConfigOption describes one session configuration selector. Category
// tells capable clients what the option controls (model, thought_level, mode);
// clients also match on well-known ConfigID values.
type SessionConfigOption struct {
	ConfigID     string                     `json:"configId"`
	Name         string                     `json:"name"`
	Description  string                     `json:"description,omitempty"`
	Category     string                     `json:"category,omitempty"`
	Type         string                     `json:"type"`
	CurrentValue string                     `json:"currentValue"`
	Options      []SessionConfigOptionValue `json:"options"`
}

// MarshalJSON emits the option under both the current "configId" key and the
// legacy "id" key. ACP drafts moved from id to configId, and clients straddle
// both generations: T3 Code decodes session/new with either shape but decodes
// the session/load result with the strict legacy schema, which requires "id".
// Emitting both keeps one response valid for both generations.
func (o SessionConfigOption) MarshalJSON() ([]byte, error) {
	type wireOption struct {
		ID           string                     `json:"id"`
		ConfigID     string                     `json:"configId"`
		Name         string                     `json:"name"`
		Description  string                     `json:"description,omitempty"`
		Category     string                     `json:"category,omitempty"`
		Type         string                     `json:"type"`
		CurrentValue string                     `json:"currentValue"`
		Options      []SessionConfigOptionValue `json:"options"`
	}
	return json.Marshal(wireOption{
		ID:           o.ConfigID,
		ConfigID:     o.ConfigID,
		Name:         o.Name,
		Description:  o.Description,
		Category:     o.Category,
		Type:         o.Type,
		CurrentValue: o.CurrentValue,
		Options:      o.Options,
	})
}

// SessionSetConfigOptionParams is the session/set_config_option request
// payload. Value is a JSON string for the select options this server
// advertises; object forms ({"value": ...} / {"id": ...}) are also accepted.
type SessionSetConfigOptionParams struct {
	SessionID string          `json:"sessionId"`
	ConfigID  string          `json:"configId"`
	Value     json.RawMessage `json:"value"`
	Type      string          `json:"type,omitempty"`
}

// SessionSetConfigOptionResult is the session/set_config_option response: the
// refreshed config option list after the change was applied.
type SessionSetConfigOptionResult struct {
	ConfigOptions []SessionConfigOption `json:"configOptions"`
}

// DecodeConfigOptionValue accepts the wire value of a session/set_config_option
// request: a JSON string (the common case), or an object carrying the string
// under "value" or "id". boolean and null values are not supported.
func DecodeConfigOptionValue(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return s, true
	}
	var obj struct {
		Value string `json:"value"`
		ID    string `json:"id"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return "", false
	}
	if obj.Value != "" || obj.ID == "" {
		return obj.Value, true
	}
	return obj.ID, true
}

// SessionSteerParams is the session/steer request payload. Steer does not
// cancel the active prompt: the text reaches the model at its next step.
type SessionSteerParams struct {
	SessionID string `json:"sessionId"`
	Text      string `json:"text"`
}

// ---------------------------------------------------------------------------
// prompt content
// ---------------------------------------------------------------------------

// EmbeddedResource is a resource embedded directly in a prompt.
type EmbeddedResource struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"` // base64
}

// ContentBlock is one ACP content block. Type selects which fields apply:
// "text" uses Text; "image"/"audio" use Data (base64) and MIMEType;
// "resource" uses Resource (or flat URI/Text); "resource_link" uses URI/Name.
type ContentBlock struct {
	Type     string            `json:"type"`
	Text     string            `json:"text,omitempty"`
	Data     string            `json:"data,omitempty"`
	MIMEType string            `json:"mimeType,omitempty"`
	URI      string            `json:"uri,omitempty"`
	Name     string            `json:"name,omitempty"`
	Title    string            `json:"title,omitempty"`
	Resource *EmbeddedResource `json:"resource,omitempty"`
}

// PromptImage is an inline image decoded from a prompt content block.
type PromptImage struct {
	MIMEType string
	Data     []byte
	URI      string
}

// PromptResource is an embedded resource or resource link from a prompt.
type PromptResource struct {
	URI      string
	Name     string
	MIMEType string
	Text     string
}

// PromptInput is the backend-facing form of a session/prompt request.
type PromptInput struct {
	// Text is the concatenated text content, including embedded resource text
	// wrapped in <resource> tags.
	Text string
	// Images are decoded inline images.
	Images []PromptImage
	// Resources are embedded resources and resource links.
	Resources []PromptResource
}

// SessionPromptParams is the client's session/prompt request.
type SessionPromptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
}

// SessionPromptResult is the agent's session/prompt response.
type SessionPromptResult struct {
	StopReason string `json:"stopReason"`
}

// BuildPromptInput converts ACP content blocks into backend-facing input.
// Invalid base64 image data is skipped. Embedded resource text is folded into
// Text so the model sees it without changing backend plumbing.
func BuildPromptInput(blocks []ContentBlock) PromptInput {
	var in PromptInput
	var text []string
	for _, b := range blocks {
		switch b.Type {
		case ContentTypeText, "":
			if b.Text != "" {
				text = append(text, b.Text)
			}
		case ContentTypeImage:
			data, err := decodeBase64(b.Data)
			if err != nil {
				continue
			}
			in.Images = append(in.Images, PromptImage{MIMEType: b.MIMEType, Data: data, URI: b.URI})
		case ContentTypeAudio:
			// Audio prompt capability is not advertised; ignore audio blocks rather
			// than misrouting raw audio bytes into image attachments.
		case ContentTypeResource:
			res := PromptResource{URI: b.URI, MIMEType: b.MIMEType, Text: b.Text, Name: b.Name}
			if b.Resource != nil {
				res = PromptResource{URI: b.Resource.URI, MIMEType: b.Resource.MIMEType, Text: b.Resource.Text}
			}
			in.Resources = append(in.Resources, res)
			switch {
			case res.Text != "":
				text = append(text, fmt.Sprintf("<resource uri=%q>\n%s\n</resource>", res.URI, res.Text))
			case b.Resource != nil && b.Resource.Blob != "":
				text = append(text, fmt.Sprintf("<resource uri=%q mimeType=%q>[embedded binary resource, %d base64 bytes]</resource>",
					res.URI, res.MIMEType, len(b.Resource.Blob)))
			}
		case ContentTypeResourceLink:
			in.Resources = append(in.Resources, PromptResource{
				URI: b.URI, Name: b.Name, MIMEType: b.MIMEType,
			})
			if b.URI != "" || b.Name != "" {
				text = append(text, fmt.Sprintf("<resource_link uri=%q name=%q/>", b.URI, b.Name))
			}
		}
	}
	in.Text = strings.Join(text, "\n")
	return in
}

func decodeBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("acp: empty base64 data")
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if data, err := enc.DecodeString(s); err == nil {
			return data, nil
		}
	}
	return nil, errors.New("acp: invalid base64 data")
}

// ---------------------------------------------------------------------------
// session/update notifications
// ---------------------------------------------------------------------------

// UpdatePayload is the update object inside a session/update notification.
// Content is either a ContentBlock (message chunks) or []ToolCallContent
// (tool_call_update); it is typed as any so both wire shapes marshal cleanly.
type UpdatePayload struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       any             `json:"content,omitempty"`
	ToolCallID    string          `json:"toolCallId,omitempty"`
	Title         string          `json:"title,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	Status        string          `json:"status,omitempty"`
	RawInput      json.RawMessage `json:"rawInput,omitempty"`
	// ConfigOptions carries the refreshed option list for
	// UpdateConfigOption; nil for every other update kind.
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

// SessionUpdate is the session/update notification payload.
type SessionUpdate struct {
	SessionID string        `json:"sessionId"`
	Update    UpdatePayload `json:"update"`
}

// ToolCallContent is one entry in a tool_call_update content array.
type ToolCallContent struct {
	Type    string        `json:"type"`
	Content *ContentBlock `json:"content,omitempty"`
}

// ---------------------------------------------------------------------------
// session/request_permission
// ---------------------------------------------------------------------------

// ToolCallRef identifies the tool call a permission request applies to.
type ToolCallRef struct {
	ToolCallID string          `json:"toolCallId"`
	Title      string          `json:"title,omitempty"`
	Kind       string          `json:"kind,omitempty"`
	Status     string          `json:"status,omitempty"`
	RawInput   json.RawMessage `json:"rawInput,omitempty"`
}

// PermissionOption is one selectable option in a permission request.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// RequestPermissionParams is the agent's session/request_permission request.
type RequestPermissionParams struct {
	SessionID string             `json:"sessionId"`
	ToolCall  ToolCallRef        `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// PermissionOutcome is the spec-shaped permission outcome.
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

// RequestPermissionResult is the spec-shaped permission response.
type RequestPermissionResult struct {
	Outcome PermissionOutcome `json:"outcome"`
}

// DefaultPermissionOptions returns the option set sent with every permission
// request: allow once, allow for the session, or reject.
func DefaultPermissionOptions() []PermissionOption {
	return []PermissionOption{
		{OptionID: OptionAllowOnce, Name: "Allow Once", Kind: OptionAllowOnce},
		{OptionID: OptionAllowAlways, Name: "Allow for Session", Kind: OptionAllowAlways},
		{OptionID: OptionRejectOnce, Name: "Reject", Kind: OptionRejectOnce},
	}
}

// DecodePermissionResult accepts both the spec-shaped response
// {"outcome":{"outcome":"selected","optionId":"allow_once"}} (or
// {"outcome":{"outcome":"cancelled"}}) and the legacy flat response
// {"optionId":"allow_once"}. A cancelled or empty response decodes to
// DecisionDeny.
func DecodePermissionResult(raw json.RawMessage) (PermissionDecision, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return DecisionDeny, nil
	}
	var probe struct {
		Outcome  json.RawMessage `json:"outcome"`
		OptionID string          `json:"optionId"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return DecisionDeny, fmt.Errorf("acp: decode permission result: %w", err)
	}
	if len(bytes.TrimSpace(probe.Outcome)) > 0 {
		var out PermissionOutcome
		if err := json.Unmarshal(probe.Outcome, &out); err == nil && out.Outcome != "" {
			return decisionForOutcome(out.Outcome, out.OptionID)
		}
		// Some clients send {"outcome":"selected","optionId":...}.
		var flat string
		if err := json.Unmarshal(probe.Outcome, &flat); err == nil {
			return decisionForOutcome(flat, probe.OptionID)
		}
		return DecisionDeny, errors.New("acp: malformed permission outcome")
	}
	if probe.OptionID != "" {
		return decisionForOption(probe.OptionID), nil
	}
	return DecisionDeny, nil
}

func decisionForOutcome(outcome, optionID string) (PermissionDecision, error) {
	switch outcome {
	case PermissionOutcomeSelected:
		return decisionForOption(optionID), nil
	case PermissionOutcomeCancelled:
		return DecisionDeny, nil
	default:
		return DecisionDeny, fmt.Errorf("acp: unknown permission outcome %q", outcome)
	}
}

func decisionForOption(optionID string) PermissionDecision {
	switch optionID {
	case OptionAllowOnce:
		return DecisionAllowOnce
	case OptionAllowAlways:
		return DecisionAllowAlways
	default:
		return DecisionDeny
	}
}

// ---------------------------------------------------------------------------
// backend interfaces
// ---------------------------------------------------------------------------

// PermissionRequest describes a tool call awaiting client approval.
type PermissionRequest struct {
	ToolCallID string
	Title      string
	Kind       string
	Command    string
	Reason     string
}

// PermissionFunc asks the client whether a tool call may proceed. It blocks
// until the client answers or ctx is cancelled.
type PermissionFunc func(ctx context.Context, req PermissionRequest) (PermissionDecision, error)

// HistoryEntry is one persisted conversation message replayed on session/load.
type HistoryEntry struct {
	Role string
	Text string
}

// TurnEvent is one streaming update emitted by Session.RunPrompt.
// Type selects which fields are meaningful:
//
//	"text_delta" / "thinking_delta": Text
//	"tool_start": ToolCallID, ToolName, ToolArgs (JSON)
//	"tool_end":   ToolCallID, ToolName, Output, Err
type TurnEvent struct {
	Type       string
	Text       string
	ToolCallID string
	ToolName   string
	ToolArgs   string
	Output     string
	Err        error
}

// Session is one conversational session driven by the ACP server.
type Session interface {
	// ID returns the stable session identifier used on the wire.
	ID() string
	// CurrentMode returns the active mode ID (ModeDefault if unset).
	CurrentMode() string
	// RunPrompt runs one turn, invoking sink for every streaming update.
	// Returning nil ends the turn with StopEndTurn; ErrMaxTokens and
	// ErrRefused map to their stop reasons; ctx cancellation maps to
	// StopCancelled.
	RunPrompt(ctx context.Context, in PromptInput, sink func(TurnEvent)) error
	// SetMode switches the active session mode.
	SetMode(modeID string) error
	// SetModel switches the active model.
	SetModel(ctx context.Context, modelID string) error
	// History returns persisted conversation messages for session/load replay.
	History(ctx context.Context) ([]HistoryEntry, error)
}

// ModeProvider is an optional Session extension that advertises selectable
// modes. When unimplemented, a single "default" mode based on CurrentMode is
// advertised.
type ModeProvider interface {
	Modes() []SessionMode
}

// ConfigOptionProvider is an optional Session extension that advertises and
// applies session configuration options (model, thought level, mode). It is
// the extension modern ACP clients use to pass model and reasoning-effort
// selections to the agent.
type ConfigOptionProvider interface {
	// ConfigOptions returns the current option list, including each option's
	// current value.
	ConfigOptions() []SessionConfigOption
	// SetConfigOption applies one option change and returns the refreshed
	// option list.
	SetConfigOption(ctx context.Context, configID, value string) ([]SessionConfigOption, error)
}

// SteerProvider is an optional Session extension that accepts mid-turn
// guidance. A session without it refuses session/steer.
type SteerProvider interface {
	Steer(text string) bool
}

// Backend creates sessions for the ACP server.
type Backend interface {
	// NewSession creates a fresh session rooted at cwd, connecting any MCP
	// servers the client supplied. ask must be used for tool approval.
	NewSession(ctx context.Context, cwd string, mcpServers []MCPServerSpec, ask PermissionFunc) (Session, error)
	// LoadSession reopens an existing session, connecting MCP servers again.
	LoadSession(ctx context.Context, sessionID, cwd string, mcpServers []MCPServerSpec, ask PermissionFunc) (Session, error)
}
