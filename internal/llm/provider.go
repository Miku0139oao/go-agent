package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// errStreamDone is a sentinel returned by an SSE handler to stop reading the
// stream after a protocol-level end-of-stream marker (OpenAI's "[DONE]").
var errStreamDone = errors.New("llm: stream done")

// copyHeaders returns a defensive copy of h.
func copyHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = v
	}
	return out
}

// VisionToolSystemPrompt keeps vision_analyze answers literal and grounded.
// The CLI and the gateway both register the tool, so the prompt lives here.
const VisionToolSystemPrompt = "You are the vision analyzer inside a coding agent. Answer the user's question about the attached image. " +
	"Be concrete: quote visible text verbatim, describe layout and noteworthy details, and say plainly when something is not visible. " +
	"Do not speculate beyond the image."

// Provider is a streaming chat-completion backend.
type Provider interface {
	// Name returns the provider's canonical identifier (e.g. "openai").
	Name() string
	// Stream starts a streaming completion. The returned channel is closed
	// when the stream is finished. A non-nil error is returned for setup
	// failures (bad request construction etc.); transport and stream errors
	// are reported as EventError values on the channel.
	Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error)
}

// ProviderConfig configures a concrete provider.
type ProviderConfig struct {
	Kind         string
	BaseURL      string
	APIKey       string
	HTTPClient   *http.Client
	ExtraHeaders map[string]string
	// TokenSource, when set, supplies OAuth credentials for subscription
	// providers. It replaces APIKey authentication: the client sends the
	// returned bearer token and provider headers on every request.
	TokenSource TokenSource
}

// Token is one resolved subscription credential.
type Token struct {
	AccessToken string
	// Headers are provider-specific request headers (for example
	// anthropic-beta). They override client defaults but yield to
	// ProviderConfig.ExtraHeaders.
	Headers map[string]string
	// Attributes carry provider-specific request parameters resolved with the
	// credential, such as Gemini's cloud project or plan tier. They never hold
	// secrets.
	Attributes map[string]string
}

// TokenSource supplies OAuth credentials for subscription-authenticated
// providers. Token is called for every request so an expiring access token is
// refreshed transparently.
type TokenSource interface {
	Token(ctx context.Context) (Token, error)
}

// Kind identifiers accepted by NewProvider.
const (
	KindOpenAI     = "openai"
	KindOpenRouter = "openrouter"
	KindOllama     = "ollama"
	KindLMStudio   = "lmstudio"
	KindCustom     = "custom"
	KindAnthropic  = "anthropic"
	// KindOpenAIResponses is the OpenAI Responses API wire format.
	KindOpenAIResponses = "openai-responses"
	// KindCodex is the ChatGPT/Codex subscription endpoint, which speaks the
	// Responses API at chatgpt.com/backend-api/codex.
	KindCodex = "codex"
	// KindGemini is the Google Cloud Code Assist endpoint used by the Gemini
	// CLI subscription OAuth flow.
	KindGemini = "gemini"
	// KindAntigravity is Google's Antigravity subscription endpoint, which
	// serves Gemini and Claude models through the same Cloud Code protocol.
	KindAntigravity = "antigravity"
)

// RequiresSubscription reports whether a provider kind only works with
// subscription OAuth credentials. These kinds speak endpoints that do not
// accept API keys, so construction without a TokenSource is rejected.
func RequiresSubscription(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case KindGemini, KindAntigravity:
		return true
	}
	return false
}

// NewProvider constructs a Provider for the requested kind.
//
// "openai" and the OpenAI-compatible aliases "openrouter", "ollama",
// "lmstudio" and "custom" all map to the OpenAI chat-completions wire format;
// "anthropic" (alias "claude") maps to the Anthropic Messages API;
// "openai-responses" (alias "codex") maps to the Responses API; "gemini" and
// "antigravity" map to the Google Cloud Code protocol.
func NewProvider(cfg ProviderConfig) (Provider, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Kind)) {
	case KindOpenAI, KindOpenRouter, KindOllama, KindLMStudio, KindCustom:
		return NewOpenAIProvider(cfg), nil
	case KindAnthropic, "claude":
		return NewAnthropicProvider(cfg), nil
	case KindOpenAIResponses, KindCodex:
		return NewOpenAIResponsesProvider(cfg), nil
	case KindGemini, KindAntigravity:
		if cfg.TokenSource == nil {
			return nil, fmt.Errorf("llm: provider %q requires subscription OAuth credentials (set auth.mode: subscription and run `go-agent login`); API keys are not accepted by its endpoint", cfg.Kind)
		}
		return NewGeminiProvider(cfg), nil
	case "":
		return nil, fmt.Errorf("llm: provider kind is required")
	default:
		return nil, fmt.Errorf("llm: unsupported provider kind %q", cfg.Kind)
	}
}

// HTTPStatusError is returned (as an EventError) when a provider endpoint
// responds with a non-2xx status.
type HTTPStatusError struct {
	StatusCode int
	Status     string
	Body       string // truncated response body
	// RetryAfter carries the delay requested by the server's Retry-After
	// header, if present and valid. Zero means the server gave no usable hint.
	RetryAfter time.Duration
}

func (e *HTTPStatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("llm: http %d %s", e.StatusCode, http.StatusText(e.StatusCode))
	}
	return fmt.Sprintf("llm: http %d %s: %s", e.StatusCode, http.StatusText(e.StatusCode), e.Body)
}

// maxErrorBodyBytes caps how much of an error response body is retained.
const maxErrorBodyBytes = 4096

// newHTTPStatusError builds an HTTPStatusError from a non-2xx response. The
// body is redacted before it is truncated (a credential split by the cut
// would survive as two harmless-looking halves) and before the error can reach
// a transcript, a log or an event stream: providers sometimes echo the request
// — including its Authorization header — back in their error body.
func newHTTPStatusError(statusCode int, status string, body []byte) *HTTPStatusError {
	text := redact.Redact(strings.TrimSpace(string(body)))
	if len(text) > maxErrorBodyBytes {
		// Truncate on a rune boundary.
		cut := maxErrorBodyBytes
		for cut > 0 && !utf8RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "…(truncated)"
	}
	return &HTTPStatusError{StatusCode: statusCode, Status: status, Body: text}
}

// utf8RuneStart reports whether b begins a UTF-8 encoding sequence.
func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// annotateEffortRejection appends a user-facing hint when a 4xx response looks
// like a rejection of the reasoning-effort parameter. Sending effort is a
// client-side decision; when a provider's API answers that it does not support
// the level, the user should see a pointer to /effort rather than a bare
// status dump.
func annotateEffortRejection(body string, statusCode int, effort string) string {
	if effort == "" || statusCode < 400 || statusCode >= 500 {
		return body
	}
	lower := strings.ToLower(body)
	rejected := false
	for _, marker := range []string{"reasoning_effort", "reasoning effort", "reasoning.effort", "output_config", "budget_tokens", "thinking"} {
		if strings.Contains(lower, marker) {
			rejected = true
			break
		}
	}
	if !rejected {
		return body
	}
	hint := fmt.Sprintf("(the provider did not accept reasoning effort %q — /effort can change or clear it)", effort)
	if body == "" {
		return hint
	}
	return body + "\n" + hint
}

// StreamAPIError is an error a provider delivered in-band on its event stream
// (an SSE "error" event) rather than as an HTTP status. Providers fill in the
// error class; some also carry a status code, which classifies it like a
// transport HTTP error. Without this type an in-band "overloaded" event looked
// like an unclassifiable error, so it was never retried.
type StreamAPIError struct {
	Provider   string
	Type       string // provider error class, e.g. "overloaded_error"
	Message    string
	StatusCode int // 0 when the payload carried no code
	// RetryAfter, when the in-band error asked for a delay, paces the retry.
	RetryAfter time.Duration
}

func (e *StreamAPIError) Error() string {
	label := strings.TrimSpace(e.Provider)
	if label == "" {
		label = "provider"
	}
	detail := strings.TrimSpace(e.Message)
	if kind := strings.TrimSpace(e.Type); kind != "" {
		if detail == "" {
			detail = kind
		} else {
			detail = kind + ": " + detail
		}
	}
	if detail == "" {
		return fmt.Sprintf("llm: %s stream error", label)
	}
	return fmt.Sprintf("llm: %s stream error: %s", label, detail)
}

// parseRetryAfter extracts a positive delay from a Retry-After response
// header, accepting both the delay-seconds ("2") and HTTP-date
// ("Wed, 21 Oct 2015 07:28:00 GMT") forms. Missing, malformed, zero,
// negative or already-past values yield zero.
func parseRetryAfter(h http.Header) time.Duration {
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// defaultImageMIMEType is assumed for image parts that omit a MIME type.
const defaultImageMIMEType = "image/png"

// imageMIMEType returns img's normalized MIME type (lowercased, parameters
// stripped, image/jpg mapped to image/jpeg), defaulting when unset.
func imageMIMEType(img ImagePart) string {
	mime := strings.TrimSpace(img.MIMEType)
	if idx := strings.IndexByte(mime, ';'); idx >= 0 {
		mime = strings.TrimSpace(mime[:idx])
	}
	mime = strings.ToLower(mime)
	if mime == "image/jpg" {
		return "image/jpeg"
	}
	if mime != "" {
		return mime
	}
	return defaultImageMIMEType
}

// sendEvent delivers ev on ch unless ctx is already done.
func sendEvent(ctx context.Context, ch chan<- StreamEvent, ev StreamEvent) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case ch <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// sendError delivers an EventError on ch.
func sendError(ctx context.Context, ch chan<- StreamEvent, err error) {
	sendEvent(ctx, ch, StreamEvent{Type: EventError, Err: err})
}

// streamHTTP performs req asynchronously and relays events produced by parse.
//
// The returned channel is closed when the goroutine exits. If ctx is
// cancelled the goroutine stops promptly: parsing aborts at the next read and
// event sends are abandoned.
// streamHTTP runs one streaming request and forwards its events. effort is
// the wire-level reasoning-effort value the request carried ("" when none);
// it is only used to turn a provider's "unsupported" rejection into a clear
// notice instead of a bare status dump.
func streamHTTP(ctx context.Context, client *http.Client, req *http.Request, effort string, parse func(io.Reader, chan<- StreamEvent) error) <-chan StreamEvent {
	ch := make(chan StreamEvent)
	go func() {
		defer close(ch)

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() == nil {
				sendError(ctx, ch, fmt.Errorf("llm: request failed: %w", err))
			}
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, int64(maxErrorBodyBytes)+1))
			httpErr := newHTTPStatusError(resp.StatusCode, resp.Status, body)
			httpErr.Body = annotateEffortRejection(httpErr.Body, resp.StatusCode, effort)
			httpErr.RetryAfter = parseRetryAfter(resp.Header)
			sendError(ctx, ch, httpErr)
			return
		}

		if err := parse(resp.Body, ch); err != nil {
			if ctx.Err() == nil {
				sendError(ctx, ch, err)
			}
		}
	}()
	return ch
}

// Collect consumes a provider stream to completion, forwarding each event to
// onEvent when it is non-nil, and returns the aggregated response. When
// req.IdleTimeout is positive, a stream that produces no event for that long is
// cancelled and reported as an idle-timeout error, so an auxiliary call (a
// summary, a title, a delegated child) can never hang forever.
//
// On failure the accumulated response is returned alongside the error, so a
// caller that cancels an in-flight request on purpose (turn redirect) can keep
// the partial text. ToolCalls are populated only on success: a truncated call
// is never executed or persisted.
func Collect(ctx context.Context, p Provider, req ChatRequest, onEvent func(StreamEvent)) (*CompletionResponse, error) {
	if p == nil {
		return nil, fmt.Errorf("llm: Collect: nil provider")
	}
	var watchdog *IdleWatchdog
	if req.IdleTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		watchdog = NewIdleWatchdog(req.IdleTimeout, cancel)
		defer watchdog.Stop()
	}
	ch, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}

	resp := &CompletionResponse{}
	acc := newCallAccumulator()

	for ev := range ch {
		watchdog.Kick()
		if onEvent != nil {
			onEvent(ev)
		}
		switch ev.Type {
		case EventTextDelta:
			resp.Content += ev.Text
		case EventThinkingDelta:
			resp.Thinking += ev.Text
		case EventThinkingBlock:
			if ev.ThinkingBlock != nil {
				resp.ThinkingBlocks = append(resp.ThinkingBlocks, *ev.ThinkingBlock)
			}
		case EventToolCallDelta:
			if ev.ToolCall != nil {
				acc.delta(*ev.ToolCall)
			}
		case EventToolCallDone:
			if ev.ToolCall != nil {
				acc.done(*ev.ToolCall)
			}
		case EventUsage:
			if ev.Usage != nil {
				resp.Usage = *ev.Usage
			}
		case EventDone:
			resp.FinishReason = ev.FinishReason
		case EventError:
			if ev.Err == nil {
				ev.Err = fmt.Errorf("llm: stream error")
			}
			if watchdog.TimedOut() {
				return resp, fmt.Errorf("llm: stream idle for %s (no output); aborted", req.IdleTimeout)
			}
			return resp, ev.Err
		}
	}

	if watchdog.TimedOut() {
		return resp, fmt.Errorf("llm: stream idle for %s (no output); aborted", req.IdleTimeout)
	}
	if err := ctx.Err(); err != nil {
		return resp, err
	}
	resp.ToolCalls = acc.result()
	return resp, nil
}

// callAccumulator assembles tool calls from delta/done events. Deltas are keyed
// by tool-call ID; the providers we ship always supply the ID on the first
// delta for a call, but an anonymous-tail fallback keeps partial-compatible
// servers usable. The final result is ordered by EventToolCallDone receipt
// order (the providers emit it in a deterministic order), with any
// never-finalized accumulations appended afterwards.
type callAccumulator struct {
	order        []string
	byID         map[string]*ToolCall
	lastID       string
	finalized    []string
	finalizedSet map[string]bool
}

func newCallAccumulator() *callAccumulator {
	return &callAccumulator{
		byID:         make(map[string]*ToolCall),
		finalizedSet: make(map[string]bool),
	}
}

func (a *callAccumulator) get(id string) *ToolCall {
	if tc, ok := a.byID[id]; ok {
		return tc
	}
	tc := &ToolCall{ID: id}
	a.byID[id] = tc
	a.order = append(a.order, id)
	return tc
}

func (a *callAccumulator) delta(tc ToolCall) {
	if tc.ID == "" && a.lastID != "" {
		// Continuation fragment for the most recent call.
		cur := a.byID[a.lastID]
		if tc.Name != "" && cur.Name == "" {
			cur.Name = tc.Name
		}
		cur.Arguments += tc.Arguments
		return
	}
	cur := a.get(tc.ID)
	if tc.Name != "" {
		cur.Name = tc.Name
	}
	cur.Arguments += tc.Arguments
	a.lastID = tc.ID
}

func (a *callAccumulator) done(tc ToolCall) {
	var cur *ToolCall
	if existing, ok := a.byID[tc.ID]; ok {
		cur = existing
	} else {
		cur = a.get(tc.ID)
	}
	*cur = tc
	a.lastID = tc.ID
	if !a.finalizedSet[tc.ID] {
		a.finalizedSet[tc.ID] = true
		a.finalized = append(a.finalized, tc.ID)
	}
}

func (a *callAccumulator) result() []ToolCall {
	out := make([]ToolCall, 0, len(a.order))
	seen := make(map[string]bool, len(a.order))
	for _, id := range a.finalized {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, *a.byID[id])
	}
	for _, id := range a.order {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, *a.byID[id])
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
