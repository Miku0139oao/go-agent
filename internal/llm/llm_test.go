package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// --- test helpers ----------------------------------------------------------

type sseWriter struct {
	w  http.ResponseWriter
	fl http.Flusher
}

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	return &sseWriter{w: w, fl: fl}
}

func (s *sseWriter) data(payload string) {
	io.WriteString(s.w, "data: "+payload+"\n\n")
	if s.fl != nil {
		s.fl.Flush()
	}
}

func (s *sseWriter) event(name, payload string) {
	io.WriteString(s.w, "event: "+name+"\ndata: "+payload+"\n\n")
	if s.fl != nil {
		s.fl.Flush()
	}
}

func decodeJSONMap(t *testing.T, r io.Reader) map[string]any {
	t.Helper()
	var body map[string]any
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode request body: %v\nbody: %s", err, raw)
	}
	return body
}

func asMap(t *testing.T, v any, what string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s: want object, got %T (%v)", what, v, v)
	}
	return m
}

func asSlice(t *testing.T, v any, what string) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s: want array, got %T (%v)", what, v, v)
	}
	return s
}

// --- ReadSSE ---------------------------------------------------------------

func TestReadSSELargeLineAndFraming(t *testing.T) {
	large := strings.Repeat("A", 200<<10) // 200 KiB single line
	stream := ": keep-alive\r\n" +
		"event: big\r\n" +
		"data: " + large + "\r\n\r\n" +
		"data: line1\r\n" +
		"data: line2\r\n\r\n" +
		"data: [DONE]\n\n"

	var got []SSEEvent
	err := ReadSSE(context.Background(), strings.NewReader(stream), func(ev SSEEvent) error {
		got = append(got, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("ReadSSE: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d events, want 3: %#v", len(got), got)
	}
	if got[0].Event != "big" {
		t.Errorf("event name = %q, want %q", got[0].Event, "big")
	}
	if got[0].Data != large {
		t.Errorf("large payload mismatch: got %d bytes, want %d", len(got[0].Data), len(large))
	}
	if want := "line1\nline2"; got[1].Data != want {
		t.Errorf("multi-line data = %q, want %q", got[1].Data, want)
	}
	if !isDoneSentinel(got[2].Data) {
		t.Errorf("last event = %q, want [DONE] sentinel", got[2].Data)
	}
}

func TestReadSSETrailingDataWithoutBlankLine(t *testing.T) {
	var got []SSEEvent
	err := ReadSSE(context.Background(), strings.NewReader("data: tail"), func(ev SSEEvent) error {
		got = append(got, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("ReadSSE: %v", err)
	}
	if len(got) != 1 || got[0].Data != "tail" {
		t.Fatalf("got %#v, want single event \"tail\"", got)
	}
}

func TestReadSSEHandlerError(t *testing.T) {
	sentinel := errors.New("stop")
	err := ReadSSE(context.Background(), strings.NewReader("data: x\n\n"), func(SSEEvent) error {
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("ReadSSE returned %v, want sentinel", err)
	}
}

func TestReadSSEContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ReadSSE(ctx, strings.NewReader("data: x\n\n"), func(SSEEvent) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadSSE returned %v, want context.Canceled", err)
	}
}

// --- provider factory ------------------------------------------------------

func TestNewProvider(t *testing.T) {
	for _, kind := range []string{"openai", "openrouter", "ollama", "lmstudio", "custom"} {
		p, err := NewProvider(ProviderConfig{Kind: kind})
		if err != nil {
			t.Fatalf("NewProvider(%q): %v", kind, err)
		}
		if _, ok := p.(*OpenAIProvider); !ok {
			t.Errorf("NewProvider(%q) = %T, want *OpenAIProvider", kind, p)
		}
		if p.Name() != kind {
			t.Errorf("Name() = %q, want %q", p.Name(), kind)
		}
	}

	p, err := NewProvider(ProviderConfig{Kind: "anthropic"})
	if err != nil {
		t.Fatalf("NewProvider(anthropic): %v", err)
	}
	if _, ok := p.(*AnthropicProvider); !ok {
		t.Errorf("NewProvider(anthropic) = %T, want *AnthropicProvider", p)
	}
	if p.Name() != "anthropic" {
		t.Errorf("Name() = %q, want anthropic", p.Name())
	}

	if _, err := NewProvider(ProviderConfig{Kind: "bogus"}); err == nil {
		t.Error("NewProvider(bogus) = nil error, want error")
	}
	if _, err := NewProvider(ProviderConfig{Kind: ""}); err == nil {
		t.Error("NewProvider(empty kind) = nil error, want error")
	}
}

// --- OpenAI ----------------------------------------------------------------

func TestOpenAIStreamTextReasoningToolsAndUsage(t *testing.T) {
	var requestChecked bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestChecked = true
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %s, want /v1/chat/completions", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}

		body := decodeJSONMap(t, r.Body)
		if body["model"] != "test-model" {
			t.Errorf("model = %v", body["model"])
		}
		if body["stream"] != true {
			t.Errorf("stream = %v, want true", body["stream"])
		}
		so := asMap(t, body["stream_options"], "stream_options")
		if so["include_usage"] != true {
			t.Errorf("stream_options.include_usage = %v, want true", so["include_usage"])
		}
		if body["max_tokens"] != float64(256) {
			t.Errorf("max_tokens = %v, want 256", body["max_tokens"])
		}
		if body["temperature"] != 0.2 {
			t.Errorf("temperature = %v, want 0.2", body["temperature"])
		}

		msgs := asSlice(t, body["messages"], "messages")
		if len(msgs) != 4 {
			t.Fatalf("messages len = %d, want 4", len(msgs))
		}
		m0 := asMap(t, msgs[0], "messages[0]")
		if m0["role"] != "system" || m0["content"] != "sys prompt" {
			t.Errorf("messages[0] = %v", m0)
		}
		m2 := asMap(t, msgs[2], "messages[2]")
		tcs := asSlice(t, m2["tool_calls"], "messages[2].tool_calls")
		if len(tcs) != 1 {
			t.Fatalf("assistant tool_calls len = %d, want 1", len(tcs))
		}
		tc := asMap(t, tcs[0], "tool_calls[0]")
		fn := asMap(t, tc["function"], "tool_calls[0].function")
		if tc["id"] != "call_a" || fn["name"] != "first_tool" || fn["arguments"] != `{"x":1}` {
			t.Errorf("assistant tool call = %v", tc)
		}
		m3 := asMap(t, msgs[3], "messages[3]")
		if m3["role"] != "tool" || m3["tool_call_id"] != "call_a" {
			t.Errorf("messages[3] = %v", m3)
		}

		// Tool definitions must preserve the caller's order.
		tools := asSlice(t, body["tools"], "tools")
		if len(tools) != 2 {
			t.Fatalf("tools len = %d, want 2", len(tools))
		}
		name0 := asMap(t, asMap(t, tools[0], "tools[0]")["function"], "tools[0].function")["name"]
		name1 := asMap(t, asMap(t, tools[1], "tools[1]")["function"], "tools[1].function")["name"]
		if name0 != "first_tool" || name1 != "second_tool" {
			t.Errorf("tool order = [%v %v], want [first_tool second_tool]", name0, name1)
		}

		sw := newSSEWriter(w)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think "}}]}`)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"reasoning":"more"}}]}`)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"content":"Hel"}}]}`)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"content":"lo"}}]}`)
		// Tool call index 1 streams before index 0: completion must still be
		// reported in ascending index order.
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"second_tool","arguments":""}}]}}]}`)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"first_tool","arguments":"{\"x\":"}}]}}]}`)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"y\":2}"}}]}}]}`)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
		sw.data(`{"id":"c1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":64}}}`)
		sw.data(`[DONE]`)
	}))
	defer srv.Close()

	temp := 0.2
	req := ChatRequest{
		Model:        "test-model",
		SystemPrompt: "sys prompt",
		Messages: []Message{
			{Role: RoleUser, Content: "hi"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_a", Name: "first_tool", Arguments: `{"x":1}`}}},
			{Role: RoleTool, Content: "result-a", ToolCallID: "call_a", ToolName: "first_tool"},
		},
		Tools: []ToolDef{
			{Name: "first_tool", Description: "d1", Parameters: map[string]any{"type": "object"}},
			{Name: "second_tool", Description: "d2", Parameters: map[string]any{"type": "object"}},
		},
		MaxTokens:   256,
		Temperature: &temp,
	}

	p := NewOpenAIProvider(ProviderConfig{Kind: "openai", BaseURL: srv.URL + "/v1/", APIKey: "sk-test"})

	var events []StreamEvent
	resp, err := Collect(context.Background(), p, req, func(ev StreamEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if !requestChecked {
		t.Fatal("test server never received a request")
	}

	if resp.Content != "Hello" {
		t.Errorf("Content = %q, want %q", resp.Content, "Hello")
	}
	if resp.Thinking != "think more" {
		t.Errorf("Thinking = %q, want %q", resp.Thinking, "think more")
	}
	if resp.FinishReason != "tool_calls" {
		t.Errorf("FinishReason = %q, want tool_calls", resp.FinishReason)
	}
	wantUsage := Usage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 64}
	if resp.Usage != wantUsage {
		t.Errorf("Usage = %+v, want %+v", resp.Usage, wantUsage)
	}
	wantCalls := []ToolCall{
		{ID: "call_a", Name: "first_tool", Arguments: `{"x":1}`},
		{ID: "call_b", Name: "second_tool", Arguments: `{"y":2}`},
	}
	if !reflect.DeepEqual(resp.ToolCalls, wantCalls) {
		t.Errorf("ToolCalls = %#v, want %#v", resp.ToolCalls, wantCalls)
	}

	// Both tool calls must be finalized (in index order) immediately before
	// the terminal event.
	if n := len(events); n < 3 {
		t.Fatalf("only %d events received", n)
	}
	last := events[len(events)-1]
	if last.Type != EventDone {
		t.Fatalf("last event = %s, want done", last.Type)
	}
	prev := events[len(events)-2]
	prev2 := events[len(events)-3]
	if prev.Type != EventToolCallDone || prev.ToolCall.ID != "call_b" {
		t.Errorf("penultimate event = %+v, want tool_call_done for call_b", prev)
	}
	if prev2.Type != EventToolCallDone || prev2.ToolCall.ID != "call_a" {
		t.Errorf("event[-3] = %+v, want tool_call_done for call_a", prev2)
	}
	var sawUsage bool
	for _, ev := range events {
		if ev.Type == EventUsage && ev.Usage != nil && ev.Usage.CacheReadTokens == 64 {
			sawUsage = true
		}
	}
	if !sawUsage {
		t.Error("no usage event with cache read tokens observed")
	}
}

func TestOpenAIHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer srv.Close()

	p := NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL})
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err == nil {
		t.Fatal("Collect returned nil error for HTTP 429")
	}
	var hs *HTTPStatusError
	if !errors.As(err, &hs) {
		t.Fatalf("error %v is not *HTTPStatusError", err)
	}
	if hs.StatusCode != http.StatusTooManyRequests {
		t.Errorf("StatusCode = %d, want 429", hs.StatusCode)
	}
	if !strings.Contains(hs.Body, "rate limited") {
		t.Errorf("Body = %q, want it to contain the server message", hs.Body)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("error string %q does not mention 429", err.Error())
	}
}

func TestHTTPErrorBodyTruncated(t *testing.T) {
	longBody := strings.Repeat("x", 10000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, longBody)
	}))
	defer srv.Close()

	p := NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL})
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	var hs *HTTPStatusError
	if !errors.As(err, &hs) {
		t.Fatalf("error %v is not *HTTPStatusError", err)
	}
	if len(hs.Body) >= len(longBody) {
		t.Errorf("error body was not truncated: %d bytes", len(hs.Body))
	}
	if !strings.HasSuffix(hs.Body, "(truncated)") {
		t.Errorf("truncated body = %q", hs.Body)
	}
}

func TestOpenAIContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := newSSEWriter(w)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"content":"first"}}]}`)
		// Hold the stream open until the client goes away.
		<-r.Context().Done()
	}))
	defer srv.Close()

	p := NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := Collect(ctx, p, ChatRequest{Model: "m"}, func(ev StreamEvent) {
			cancel() // cancel as soon as the first event arrives
		})
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Collect returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Collect did not return after context cancellation")
	}
}

func TestOpenAIDefaultEndpoint(t *testing.T) {
	p := NewOpenAIProvider(ProviderConfig{})
	if got := p.endpoint(); got != "https://api.openai.com/v1/chat/completions" {
		t.Errorf("endpoint = %q", got)
	}
	p2 := NewOpenAIProvider(ProviderConfig{BaseURL: "http://localhost:11434/v1/chat/completions/"})
	if got := p2.endpoint(); got != "http://localhost:11434/v1/chat/completions" {
		t.Errorf("endpoint = %q", got)
	}
}

// --- Anthropic -------------------------------------------------------------

func TestAnthropicStreamTextThinkingToolUseAndUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %s, want /v1/messages", r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "sk-ant-test" {
			t.Errorf("x-api-key = %q", got)
		}
		if got := r.Header.Get("anthropic-version"); got != anthropicVersion {
			t.Errorf("anthropic-version = %q, want %q", got, anthropicVersion)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}

		sw := newSSEWriter(w)
		sw.event("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":120,"cache_read_input_tokens":80,"cache_creation_input_tokens":40,"output_tokens":1}}}`)
		sw.event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		sw.event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`)
		sw.event("content_block_stop", `{"type":"content_block_stop","index":0}`)
		sw.event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`)
		sw.event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"hmm"}}`)
		sw.event("content_block_stop", `{"type":"content_block_stop","index":1}`)
		sw.event("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}`)
		sw.event("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`)
		sw.event("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"cats\"}"}}`)
		sw.event("content_block_stop", `{"type":"content_block_stop","index":2}`)
		sw.event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":33}}`)
		sw.event("message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := NewAnthropicProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "sk-ant-test"})
	req := ChatRequest{
		Model:        "claude-test",
		SystemPrompt: "sys",
		Messages:     []Message{{Role: RoleUser, Content: "hi"}},
		MaxTokens:    512,
	}

	var events []StreamEvent
	resp, err := Collect(context.Background(), p, req, func(ev StreamEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	if resp.Content != "Hello" {
		t.Errorf("Content = %q, want Hello", resp.Content)
	}
	if resp.Thinking != "hmm" {
		t.Errorf("Thinking = %q, want hmm", resp.Thinking)
	}
	if resp.FinishReason != "tool_use" {
		t.Errorf("FinishReason = %q, want tool_use", resp.FinishReason)
	}
	wantUsage := Usage{InputTokens: 120, OutputTokens: 33, CacheReadTokens: 80, CacheCreationTokens: 40}
	if resp.Usage != wantUsage {
		t.Errorf("Usage = %+v, want %+v", resp.Usage, wantUsage)
	}
	wantCalls := []ToolCall{{ID: "toolu_1", Name: "lookup", Arguments: `{"q":"cats"}`}}
	if !reflect.DeepEqual(resp.ToolCalls, wantCalls) {
		t.Errorf("ToolCalls = %#v, want %#v", resp.ToolCalls, wantCalls)
	}

	// The tool call is finalized at content_block_stop, before usage/done.
	var doneIdx, usageIdx int = -1, -1
	for i, ev := range events {
		switch ev.Type {
		case EventToolCallDone:
			if doneIdx == -1 {
				doneIdx = i
			}
		case EventUsage:
			usageIdx = i
		}
	}
	if doneIdx == -1 {
		t.Fatal("no tool_call_done event")
	}
	if usageIdx == -1 {
		t.Fatal("no usage event")
	}
	last := events[len(events)-1]
	if last.Type != EventDone || last.FinishReason != "tool_use" {
		t.Errorf("last event = %+v, want done/tool_use", last)
	}
	if doneIdx > usageIdx || usageIdx > len(events)-1 {
		t.Errorf("event order wrong: tool_done=%d usage=%d last=%d", doneIdx, usageIdx, len(events)-1)
	}
}

func TestAnthropicRequestPayloadCacheControlAndMessageConversion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeJSONMap(t, r.Body)

		if body["model"] != "claude-test" {
			t.Errorf("model = %v", body["model"])
		}
		if body["max_tokens"] != float64(1024) {
			t.Errorf("max_tokens = %v, want 1024", body["max_tokens"])
		}
		if body["stream"] != true {
			t.Errorf("stream = %v, want true", body["stream"])
		}

		// Breakpoint 1: system prompt as content blocks with cache_control.
		system := asSlice(t, body["system"], "system")
		if len(system) != 1 {
			t.Fatalf("system len = %d, want 1", len(system))
		}
		sys0 := asMap(t, system[0], "system[0]")
		if sys0["type"] != "text" || sys0["text"] != "You are Hermes." {
			t.Errorf("system[0] = %v", sys0)
		}
		if !reflect.DeepEqual(sys0["cache_control"], map[string]any{"type": "ephemeral"}) {
			t.Errorf("system cache_control = %v", sys0["cache_control"])
		}

		// Breakpoint 2: only the last tool carries cache_control; order is
		// preserved.
		tools := asSlice(t, body["tools"], "tools")
		if len(tools) != 2 {
			t.Fatalf("tools len = %d, want 2", len(tools))
		}
		tool0 := asMap(t, tools[0], "tools[0]")
		tool1 := asMap(t, tools[1], "tools[1]")
		if tool0["name"] != "alpha" || tool1["name"] != "beta" {
			t.Errorf("tool order = [%v %v]", tool0["name"], tool1["name"])
		}
		if _, ok := tool0["cache_control"]; ok {
			t.Errorf("tools[0] unexpectedly has cache_control: %v", tool0["cache_control"])
		}
		if !reflect.DeepEqual(tool1["cache_control"], map[string]any{"type": "ephemeral"}) {
			t.Errorf("tools[1].cache_control = %v", tool1["cache_control"])
		}
		schema := asMap(t, tool1["input_schema"], "tools[1].input_schema")
		if schema["type"] != "object" {
			t.Errorf("tools[1].input_schema = %v", schema)
		}

		// Message conversion: consecutive tool results merge into one user
		// turn, and the adjacent user turn merges with it, yielding strict
		// alternation user/assistant/user.
		msgs := asSlice(t, body["messages"], "messages")
		if len(msgs) != 3 {
			t.Fatalf("messages len = %d, want 3: %v", len(msgs), msgs)
		}
		if got := []any{
			asMap(t, msgs[0], "messages[0]")["role"],
			asMap(t, msgs[1], "messages[1]")["role"],
			asMap(t, msgs[2], "messages[2]")["role"],
		}; !reflect.DeepEqual(got, []any{"user", "assistant", "user"}) {
			t.Fatalf("roles = %v, want [user assistant user]", got)
		}

		// Breakpoint 3: penultimate user message's last block (here the first
		// user turn) carries cache_control.
		c0 := asSlice(t, asMap(t, msgs[0], "messages[0]")["content"], "messages[0].content")
		if len(c0) != 1 {
			t.Fatalf("messages[0].content len = %d, want 1", len(c0))
		}
		b0 := asMap(t, c0[0], "messages[0].content[0]")
		if b0["type"] != "text" || b0["text"] != "first" {
			t.Errorf("messages[0].content[0] = %v", b0)
		}
		if !reflect.DeepEqual(b0["cache_control"], map[string]any{"type": "ephemeral"}) {
			t.Errorf("messages[0] cache_control = %v", b0["cache_control"])
		}

		c1 := asSlice(t, asMap(t, msgs[1], "messages[1]")["content"], "messages[1].content")
		if len(c1) != 3 {
			t.Fatalf("messages[1].content len = %d, want 3", len(c1))
		}
		text1 := asMap(t, c1[0], "messages[1].content[0]")
		if text1["type"] != "text" || text1["text"] != "calling" {
			t.Errorf("messages[1].content[0] = %v", text1)
		}
		tuA := asMap(t, c1[1], "messages[1].content[1]")
		if tuA["type"] != "tool_use" || tuA["id"] != "call_a" || tuA["name"] != "alpha" {
			t.Errorf("tool_use A = %v", tuA)
		}
		if !reflect.DeepEqual(tuA["input"], map[string]any{"x": float64(1)}) {
			t.Errorf("tool_use A input = %v", tuA["input"])
		}
		tuB := asMap(t, c1[2], "messages[1].content[2]")
		if tuB["type"] != "tool_use" || tuB["id"] != "call_b" {
			t.Errorf("tool_use B = %v", tuB)
		}
		if !reflect.DeepEqual(tuB["input"], map[string]any{}) {
			t.Errorf("tool_use B input = %v, want {}", tuB["input"])
		}

		c2 := asSlice(t, asMap(t, msgs[2], "messages[2]")["content"], "messages[2].content")
		if len(c2) != 3 {
			t.Fatalf("messages[2].content len = %d, want 3", len(c2))
		}
		trA := asMap(t, c2[0], "messages[2].content[0]")
		if trA["type"] != "tool_result" || trA["tool_use_id"] != "call_a" || trA["content"] != "ra" {
			t.Errorf("tool_result A = %v", trA)
		}
		trB := asMap(t, c2[1], "messages[2].content[1]")
		if trB["type"] != "tool_result" || trB["tool_use_id"] != "call_b" || trB["content"] != "rb" {
			t.Errorf("tool_result B = %v", trB)
		}
		lastBlock := asMap(t, c2[2], "messages[2].content[2]")
		if lastBlock["type"] != "text" || lastBlock["text"] != "second" {
			t.Errorf("messages[2].content[2] = %v", lastBlock)
		}
		if _, ok := lastBlock["cache_control"]; ok {
			t.Errorf("last user block unexpectedly has cache_control: %v", lastBlock)
		}

		sw := newSSEWriter(w)
		sw.event("message_start", `{"type":"message_start","message":{"id":"msg_x","type":"message","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":1}}}`)
		sw.event("message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := NewAnthropicProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "sk-ant-test"})
	req := ChatRequest{
		Model:        "claude-test",
		SystemPrompt: "You are Hermes.",
		Messages: []Message{
			{Role: RoleUser, Content: "first"},
			{Role: RoleAssistant, Content: "calling", ToolCalls: []ToolCall{
				{ID: "call_a", Name: "alpha", Arguments: `{"x":1}`},
				{ID: "call_b", Name: "beta"}, // empty arguments -> input {}
			}},
			{Role: RoleTool, Content: "ra", ToolCallID: "call_a", ToolName: "alpha"},
			{Role: RoleTool, Content: "rb", ToolCallID: "call_b", ToolName: "beta"},
			{Role: RoleUser, Content: "second"},
		},
		Tools: []ToolDef{
			{Name: "alpha", Description: "a", Parameters: map[string]any{"type": "object"}},
			{Name: "beta", Description: "b", Parameters: map[string]any{"type": "object"}},
		},
		MaxTokens: 1024,
	}

	if _, err := Collect(context.Background(), p, req, nil); err != nil {
		t.Fatalf("Collect: %v", err)
	}
}

func TestAnthropicSingleUserCacheBreakpointFallback(t *testing.T) {
	body := buildAnthropicRequest(ChatRequest{
		Model:    "m",
		Messages: []Message{{Role: RoleUser, Content: "only"}},
	})
	if len(body.Messages) != 1 {
		t.Fatalf("messages len = %d, want 1", len(body.Messages))
	}
	blocks := body.Messages[0].Content
	last := blocks[len(blocks)-1]
	if last.CacheControl == nil || last.CacheControl.Type != "ephemeral" {
		t.Fatalf("single user message did not get a cache breakpoint: %+v", last)
	}
}

// TestAnthropicCacheTTLOption pins audit #20: cache_ttl selects the cache
// retention ("1h" tags every breakpoint), and "off" (one-shot requests) omits
// cache_control everywhere so no cache-write price is paid.
func TestAnthropicCacheTTLOption(t *testing.T) {
	req := ChatRequest{
		Model:        "m",
		SystemPrompt: "sys",
		Messages:     []Message{{Role: RoleUser, Content: "hi"}},
		Tools:        []ToolDef{{Name: "t", Description: "d", Parameters: map[string]any{"type": "object"}}},
	}

	body := buildAnthropicRequest(req)
	if cc := body.System[0].CacheControl; cc == nil || cc.Type != "ephemeral" || cc.TTL != "" {
		t.Fatalf("default system cache_control = %+v, want ephemeral without ttl", cc)
	}
	if body.Tools[0].CacheControl == nil {
		t.Fatal("default tool breakpoint missing")
	}

	req.CacheTTL = "1h"
	body = buildAnthropicRequest(req)
	if cc := body.System[0].CacheControl; cc == nil || cc.TTL != "1h" {
		t.Fatalf("1h system cache_control = %+v, want ttl 1h", cc)
	}
	if cc := body.Tools[0].CacheControl; cc == nil || cc.TTL != "1h" {
		t.Fatalf("1h tool cache_control = %+v, want ttl 1h", cc)
	}
	mblocks := body.Messages[len(body.Messages)-1].Content
	if cc := mblocks[len(mblocks)-1].CacheControl; cc == nil || cc.TTL != "1h" {
		t.Fatalf("1h message cache_control = %+v, want ttl 1h", cc)
	}

	req.CacheTTL = "off"
	body = buildAnthropicRequest(req)
	if body.System[0].CacheControl != nil {
		t.Fatal("off wrote system cache_control")
	}
	if body.Tools[0].CacheControl != nil {
		t.Fatal("off wrote tool cache_control")
	}
	for _, m := range body.Messages {
		for _, b := range m.Content {
			if b.CacheControl != nil {
				t.Fatalf("off wrote message cache_control: %+v", b)
			}
		}
	}
}

func TestAnthropicMergesConsecutiveUserTurns(t *testing.T) {
	body := buildAnthropicRequest(ChatRequest{
		Model: "m",
		Messages: []Message{
			{Role: RoleUser, Content: "a"},
			{Role: RoleUser, Content: "b"},
		},
	})
	if len(body.Messages) != 1 {
		t.Fatalf("messages len = %d, want 1 (merged)", len(body.Messages))
	}
	blocks := body.Messages[0].Content
	if len(blocks) != 2 || blocks[0].Text != "a" || blocks[1].Text != "b" {
		t.Fatalf("content blocks = %+v, want [a b]", blocks)
	}
	if blocks[1].CacheControl == nil {
		t.Fatal("last block of merged user turn missing cache breakpoint")
	}
}

func TestAnthropicDefaultEndpointAndMaxTokens(t *testing.T) {
	p := NewAnthropicProvider(ProviderConfig{})
	if got := p.endpoint(); got != "https://api.anthropic.com/v1/messages" {
		t.Errorf("endpoint = %q", got)
	}
	p2 := NewAnthropicProvider(ProviderConfig{BaseURL: "https://proxy.example.com/v1"})
	if got := p2.endpoint(); got != "https://proxy.example.com/v1/messages" {
		t.Errorf("endpoint = %q", got)
	}
	body := buildAnthropicRequest(ChatRequest{Model: "m"})
	if body.MaxTokens != anthropicDefaultMaxTokens {
		t.Errorf("MaxTokens = %d, want %d", body.MaxTokens, anthropicDefaultMaxTokens)
	}
}

// --- multimodal vision -----------------------------------------------------

func TestOpenAIVisionWireFormat(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0}

	msgs := buildOpenAIMessages("", []Message{
		{Role: RoleUser, Content: "What is in these?", Images: []ImagePart{
			{MIMEType: "image/png", Data: png, Filename: "a.png"},
			{Data: jpeg},             // no MIME type -> image/png default
			{MIMEType: "image/webp"}, // no data -> skipped
		}},
		{Role: RoleUser, Content: "plain turn"},
	})
	if len(msgs) != 2 {
		t.Fatalf("messages len = %d, want 2", len(msgs))
	}

	parts, ok := msgs[0].Content.([]openAIContentPart)
	if !ok {
		t.Fatalf("image message content = %T, want []openAIContentPart", msgs[0].Content)
	}
	if len(parts) != 3 {
		t.Fatalf("content parts len = %d, want 3: %#v", len(parts), parts)
	}
	if parts[0].Type != "text" || parts[0].Text != "What is in these?" {
		t.Errorf("parts[0] = %+v, want text part", parts[0])
	}
	wantPNG := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	if parts[1].Type != "image_url" || parts[1].ImageURL == nil || parts[1].ImageURL.URL != wantPNG {
		t.Errorf("parts[1] = %+v, want image_url %q", parts[1], wantPNG)
	}
	wantDefault := "data:image/png;base64," + base64.StdEncoding.EncodeToString(jpeg)
	if parts[2].Type != "image_url" || parts[2].ImageURL == nil || parts[2].ImageURL.URL != wantDefault {
		t.Errorf("parts[2] = %+v, want image_url %q", parts[2], wantDefault)
	}

	// Turns without images keep the historical plain-string content form.
	if s, ok := msgs[1].Content.(string); !ok || s != "plain turn" {
		t.Errorf("text-only content = %#v, want string %q", msgs[1].Content, "plain turn")
	}

	// The marshalled wire shape must use OpenAI's content-part schema.
	raw, err := json.Marshal(msgs[0])
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	for _, want := range []string{
		`"type":"text"`,
		`"type":"image_url"`,
		`"image_url":{"url":"` + wantPNG + `"}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("wire JSON missing %s: %s", want, raw)
		}
	}
}

func TestAnthropicVisionWireFormatAndCacheControl(t *testing.T) {
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0}
	png := []byte{0x89, 'P', 'N', 'G'}

	body := buildAnthropicRequest(ChatRequest{
		Model: "claude-test",
		Messages: []Message{
			{Role: RoleUser, Content: "first:", Images: []ImagePart{{MIMEType: "image/jpeg", Data: jpeg}}},
			{Role: RoleAssistant, Content: "a cat"},
			{Role: RoleUser, Content: "second:", Images: []ImagePart{{Data: png}}},
			// Adjacent user turn merges into the previous one, images included.
			{Role: RoleUser, Content: "more text"},
		},
	})

	if len(body.Messages) != 3 {
		t.Fatalf("messages len = %d, want 3: %+v", len(body.Messages), body.Messages)
	}
	if got := []string{body.Messages[0].Role, body.Messages[1].Role, body.Messages[2].Role}; !reflect.DeepEqual(got, []string{"user", "assistant", "user"}) {
		t.Fatalf("roles = %v, want [user assistant user]", got)
	}

	// First user turn: text then image, image carrying the cache breakpoint.
	m0 := body.Messages[0].Content
	if len(m0) != 2 {
		t.Fatalf("messages[0].content len = %d, want 2: %+v", len(m0), m0)
	}
	if m0[0].Type != "text" || m0[0].Text != "first:" {
		t.Errorf("messages[0].content[0] = %+v, want text block", m0[0])
	}
	img0 := m0[1]
	if img0.Type != "image" || img0.Source == nil {
		t.Fatalf("messages[0].content[1] = %+v, want image block with source", img0)
	}
	if img0.Source.Type != "base64" || img0.Source.MediaType != "image/jpeg" ||
		img0.Source.Data != base64.StdEncoding.EncodeToString(jpeg) {
		t.Errorf("image source = %+v", img0.Source)
	}
	if img0.CacheControl == nil || img0.CacheControl.Type != "ephemeral" {
		t.Errorf("image block missing cache breakpoint: %+v", img0)
	}
	if m0[0].CacheControl != nil {
		t.Errorf("text block unexpectedly carries cache_control: %+v", m0[0])
	}

	// Merged last user turn: text, image (default MIME), then merged text.
	m2 := body.Messages[2].Content
	if len(m2) != 3 {
		t.Fatalf("messages[2].content len = %d, want 3: %+v", len(m2), m2)
	}
	if m2[0].Type != "text" || m2[0].Text != "second:" {
		t.Errorf("messages[2].content[0] = %+v", m2[0])
	}
	if m2[1].Type != "image" || m2[1].Source == nil || m2[1].Source.MediaType != "image/png" {
		t.Errorf("messages[2].content[1] = %+v, want image/png block", m2[1])
	}
	if m2[2].Type != "text" || m2[2].Text != "more text" {
		t.Errorf("messages[2].content[2] = %+v, want merged trailing text", m2[2])
	}
	if m2[2].CacheControl != nil {
		t.Errorf("last user block unexpectedly carries cache_control: %+v", m2[2])
	}

	// Wire shape: image blocks marshal as Anthropic base64 image sources.
	raw, err := json.Marshal(body.Messages[0])
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	for _, want := range []string{
		`"type":"image"`,
		`"source":{"type":"base64","media_type":"image/jpeg","data":"` + base64.StdEncoding.EncodeToString(jpeg) + `"}`,
		`"cache_control":{"type":"ephemeral"}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("wire JSON missing %s: %s", want, raw)
		}
	}
}

func TestAnthropicThinkingBlocksCapturedAndReplayed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := newSSEWriter(w)
		sw.event("message_start", `{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":10,"output_tokens":1}}}`)
		sw.event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
		sw.event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 1"}}`)
		sw.event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`)
		sw.event("content_block_stop", `{"type":"content_block_stop","index":0}`)
		sw.event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup"}}`)
		sw.event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
		sw.event("content_block_stop", `{"type":"content_block_stop","index":1}`)
		sw.event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`)
		sw.event("message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := NewAnthropicProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "sk-ant-test"})
	resp, err := Collect(context.Background(), p, ChatRequest{
		Model:           "claude-sonnet-4-5",
		ReasoningEffort: "medium",
		Messages:        []Message{{Role: RoleUser, Content: "go"}},
	}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(resp.ThinkingBlocks) != 1 || resp.ThinkingBlocks[0].Thinking != "step 1" || resp.ThinkingBlocks[0].Signature != "sig_abc" {
		t.Fatalf("ThinkingBlocks = %+v", resp.ThinkingBlocks)
	}

	// Replaying the signed thinking block keeps thinking enabled and prepends
	// the thinking block ahead of tool_use.
	next := buildAnthropicRequest(ChatRequest{
		Model:           "claude-sonnet-4-5",
		ReasoningEffort: "medium",
		Messages: []Message{
			{Role: RoleUser, Content: "go"},
			{Role: RoleAssistant, ThinkingBlocks: resp.ThinkingBlocks, ToolCalls: resp.ToolCalls},
			{Role: RoleTool, ToolCallID: "toolu_1", Content: "ok"},
		},
	})
	if next.Thinking == nil {
		t.Fatal("expected thinking enabled when signed ThinkingBlocks are replayed")
	}
	if got := next.Messages[1].Content; len(got) < 2 || got[0].Type != "thinking" || got[0].Signature != "sig_abc" || got[1].Type != "tool_use" {
		t.Fatalf("replayed assistant blocks = %+v", got)
	}

	// Missing thinking blocks on an in-turn assistant tool_use omits thinking so
	// Anthropic does not return HTTP 400.
	fallback := buildAnthropicRequest(ChatRequest{
		Model:           "claude-sonnet-4-5",
		ReasoningEffort: "medium",
		Messages: []Message{
			{Role: RoleUser, Content: "go"},
			{Role: RoleAssistant, ToolCalls: resp.ToolCalls},
			{Role: RoleTool, ToolCallID: "toolu_1", Content: "ok"},
		},
	})
	if fallback.Thinking != nil {
		t.Fatalf("expected thinking omitted when tool_use lacks signed thinking block, got %+v", fallback.Thinking)
	}
}

func TestOpenAIPromptCacheKeyOptional(t *testing.T) {
	var bodies []map[string]any
	var sessionHeaders []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodies = append(bodies, decodeJSONMap(t, r.Body))
		sessionHeaders = append(sessionHeaders, r.Header.Get("X-Session-Id"))
		sw := newSSEWriter(w)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{"content":"ok"}}]}`)
		sw.data(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
		sw.data(`[DONE]`)
	}))
	defer srv.Close()

	p := NewOpenAIProvider(ProviderConfig{Kind: "openai", BaseURL: srv.URL + "/v1/", APIKey: "sk-test"})
	cases := []struct {
		key  string
		want bool
	}{
		{"", false},
		{"session-abc-123", true},
	}
	for _, tc := range cases {
		_, err := Collect(context.Background(), p, ChatRequest{
			Model:          "test-model",
			Messages:       []Message{{Role: RoleUser, Content: "hi"}},
			MaxTokens:      16,
			PromptCacheKey: tc.key,
		}, nil)
		if err != nil {
			t.Fatalf("Collect(PromptCacheKey=%q): %v", tc.key, err)
		}
	}
	if len(bodies) != len(cases) {
		t.Fatalf("server received %d requests, want %d", len(bodies), len(cases))
	}
	for i, tc := range cases {
		value, present := bodies[i]["prompt_cache_key"]
		if present != tc.want {
			t.Fatalf("request %d prompt_cache_key present = %v, want %v", i, present, tc.want)
		}
		if present && value != tc.key {
			t.Fatalf("request %d prompt_cache_key = %v, want %q", i, value, tc.key)
		}
		if sessionHeaders[i] != tc.key {
			t.Fatalf("request %d X-Session-Id = %q, want %q", i, sessionHeaders[i], tc.key)
		}
	}
}

// TestAnthropicSessionHeaderMatchesCacheKey pins the sticky-routing header on
// the Anthropic request path as well.
func TestAnthropicSessionHeaderMatchesCacheKey(t *testing.T) {
	var headers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = append(headers, r.Header.Get("X-Session-Id"))
		w.Header().Set("Content-Type", "text/event-stream")
		sw := newSSEWriter(w)
		sw.event("message_start", `{"type":"message_start","message":{"id":"m1","usage":{"input_tokens":5,"output_tokens":0}}}`)
		sw.event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		sw.event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`)
		sw.event("content_block_stop", `{"type":"content_block_stop","index":0}`)
		sw.event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
		sw.event("message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := NewAnthropicProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "sk-ant-test"})
	for _, key := range []string{"", "session-xyz-9"} {
		if _, err := Collect(context.Background(), p, ChatRequest{
			Model:          "claude-sonnet-4-5",
			Messages:       []Message{{Role: RoleUser, Content: "hi"}},
			MaxTokens:      16,
			PromptCacheKey: key,
		}, nil); err != nil {
			t.Fatalf("Collect(PromptCacheKey=%q): %v", key, err)
		}
	}
	if len(headers) != 2 || headers[0] != "" || headers[1] != "session-xyz-9" {
		t.Fatalf("X-Session-Id headers = %q, want [\"\" \"session-xyz-9\"]", headers)
	}
}
