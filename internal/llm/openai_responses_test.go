package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeTokenSource struct {
	token Token
	err   error
}

func (f fakeTokenSource) Token(context.Context) (Token, error) { return f.token, f.err }

func TestBuildResponsesRequest(t *testing.T) {
	req := ChatRequest{
		Model:        "gpt-5.3-codex",
		SystemPrompt: "system rules",
		Messages: []Message{
			{Role: RoleUser, Content: "hello"},
			{Role: RoleAssistant, Content: "calling", ToolCalls: []ToolCall{
				{ID: "call-1", Name: "shell", Arguments: `{"cmd":"ls"}`},
			}, ThinkingBlocks: []ThinkingBlock{{
				Type: responsesReasoningBlockType,
				Data: `{"type":"reasoning","id":"rs_1","encrypted_content":"enc_1","summary":[{"type":"summary_text","text":"plan"}]}`,
			}}},
			{Role: RoleTool, ToolCallID: "call-1", Content: "file.txt"},
			{Role: RoleSystem, Content: "late system note"},
		},
		Tools: []ToolDef{{
			Name:        "shell",
			Description: "run a command",
			Parameters:  map[string]any{"type": "object"},
		}},
		ReasoningEffort: "high",
	}
	body := buildResponsesRequest(req)

	if body.Model != "gpt-5.3-codex" {
		t.Fatalf("model = %q", body.Model)
	}
	if body.Instructions != "system rules\n\nlate system note" {
		t.Fatalf("instructions = %q", body.Instructions)
	}
	if !body.Stream || body.Store {
		t.Fatalf("stream/store = %v/%v, want true/false", body.Stream, body.Store)
	}
	if len(body.Input) != 5 {
		t.Fatalf("input items = %d, want 5: %+v", len(body.Input), body.Input)
	}
	if body.Input[0].Role != RoleUser || body.Input[0].Content[0].Text != "hello" {
		t.Fatalf("first item = %+v", body.Input[0])
	}
	// The replayed reasoning item comes before the assistant message and its
	// function call, carrying the encrypted content verbatim.
	if body.Input[1].Type != "reasoning" || body.Input[1].ID != "rs_1" || body.Input[1].EncryptedContent != "enc_1" {
		t.Fatalf("reasoning item = %+v", body.Input[1])
	}
	if len(body.Input[1].Summary) != 1 {
		t.Fatalf("reasoning summary = %+v", body.Input[1].Summary)
	}
	if body.Input[2].Role != RoleAssistant || body.Input[2].Content[0].Type != "output_text" {
		t.Fatalf("assistant item = %+v", body.Input[2])
	}
	if body.Input[3].Type != "function_call" || body.Input[3].CallID != "call-1" || body.Input[3].Arguments != `{"cmd":"ls"}` {
		t.Fatalf("function_call item = %+v", body.Input[3])
	}
	if body.Input[4].Type != "function_call_output" || body.Input[4].Output != "file.txt" {
		t.Fatalf("function_call_output item = %+v", body.Input[4])
	}
	if len(body.Include) != 1 || body.Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("include = %v", body.Include)
	}
	if len(body.Tools) != 1 || body.Tools[0].Type != "function" || body.Tools[0].Name != "shell" {
		t.Fatalf("tools = %+v", body.Tools)
	}
	if body.Reasoning == nil || body.Reasoning.Effort != "high" || body.Reasoning.Summary != "auto" {
		t.Fatalf("reasoning = %+v", body.Reasoning)
	}
}

func TestOpenAIResponsesProviderStream(t *testing.T) {
	var (
		gotAuth    string
		gotAccount string
		gotPath    string
		gotBody    responsesRequestBody
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccount = r.Header.Get("chatgpt-account-id")
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		sse := newSSEWriter(w)
		sse.event("response.output_item.added", `{"type":"response.output_item.added","item":{"id":"item-1","type":"function_call","call_id":"call-1","name":"shell","arguments":""}}`)
		sse.event("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"item-1","delta":"{\"cmd\":"}`)
		sse.event("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"item-1","delta":"\"ls\"}"}`)
		sse.event("response.output_item.done", `{"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","encrypted_content":"enc_abc","summary":[{"type":"summary_text","text":"thinking"}]}}`)
		sse.event("response.output_item.done", `{"type":"response.output_item.done","item":{"id":"item-1","type":"function_call","call_id":"call-1","name":"shell","arguments":"{\"cmd\":\"ls\"}"}}`)
		sse.event("response.output_text.delta", `{"type":"response.output_text.delta","delta":"done"}`)
		sse.event("response.completed", `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":5,"input_tokens_details":{"cached_tokens":3}}}}`)
	}))
	defer srv.Close()

	provider := NewOpenAIResponsesProvider(ProviderConfig{
		Kind:    KindCodex,
		BaseURL: srv.URL,
		TokenSource: fakeTokenSource{token: Token{
			AccessToken: "oauth-token-abcdef",
			Headers:     map[string]string{"chatgpt-account-id": "acct-1"},
		}},
	})
	if provider.Name() != KindCodex {
		t.Fatalf("Name = %q, want %q", provider.Name(), KindCodex)
	}

	events, err := provider.Stream(context.Background(), ChatRequest{
		Model:    "gpt-5.3-codex",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	var (
		text   strings.Builder
		calls  []ToolCall
		usage  *Usage
		finish string
		blocks []ThinkingBlock
	)
	for ev := range events {
		switch ev.Type {
		case EventError:
			t.Fatalf("stream error: %v", ev.Err)
		case EventTextDelta:
			text.WriteString(ev.Text)
		case EventThinkingBlock:
			if ev.ThinkingBlock != nil {
				blocks = append(blocks, *ev.ThinkingBlock)
			}
		case EventToolCallDone:
			if ev.ToolCall != nil {
				calls = append(calls, *ev.ToolCall)
			}
		case EventUsage:
			usage = ev.Usage
		case EventDone:
			finish = ev.FinishReason
		}
	}

	if gotPath != "/responses" {
		t.Fatalf("request path = %q, want /responses", gotPath)
	}
	if gotAuth != "Bearer oauth-token-abcdef" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotAccount != "acct-1" {
		t.Fatalf("chatgpt-account-id = %q", gotAccount)
	}
	if gotBody.Store || !gotBody.Stream {
		t.Fatalf("request store/stream = %v/%v", gotBody.Store, gotBody.Stream)
	}
	if gotBody.Model != "gpt-5.3-codex" {
		t.Fatalf("request model = %q", gotBody.Model)
	}
	if text.String() != "done" {
		t.Fatalf("text = %q, want done", text.String())
	}
	if len(calls) != 1 {
		t.Fatalf("tool calls = %d, want 1: %+v", len(calls), calls)
	}
	if calls[0].ID != "call-1" || calls[0].Name != "shell" || calls[0].Arguments != `{"cmd":"ls"}` {
		t.Fatalf("tool call = %+v", calls[0])
	}
	if usage == nil || usage.InputTokens != 12 || usage.OutputTokens != 5 || usage.CacheReadTokens != 3 {
		t.Fatalf("usage = %+v", usage)
	}
	if len(blocks) != 1 || blocks[0].Type != responsesReasoningBlockType {
		t.Fatalf("thinking blocks = %+v", blocks)
	}
	var replay responsesInputItem
	if err := json.Unmarshal([]byte(blocks[0].Data), &replay); err != nil {
		t.Fatalf("decode thinking block: %v", err)
	}
	if replay.Type != "reasoning" || replay.ID != "rs_1" || replay.EncryptedContent != "enc_abc" || len(replay.Summary) != 1 {
		t.Fatalf("replay item = %+v", replay)
	}
	if finish != "tool_calls" {
		t.Fatalf("finish reason = %q, want tool_calls", finish)
	}
}

func TestOpenAIResponsesProviderFailedEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sse := newSSEWriter(w)
		sse.event("response.failed", `{"type":"response.failed","response":{"error":{"code":"invalid_request_error","message":"bad request"}}}`)
	}))
	defer srv.Close()

	provider := NewOpenAIResponsesProvider(ProviderConfig{
		Kind:    KindOpenAIResponses,
		BaseURL: srv.URL,
		APIKey:  "sk-test",
	})
	events, err := provider.Stream(context.Background(), ChatRequest{
		Model:    "gpt-5",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var streamErr error
	for ev := range events {
		if ev.Type == EventError {
			streamErr = ev.Err
		}
	}
	if streamErr == nil || !strings.Contains(streamErr.Error(), "bad request") {
		t.Fatalf("error = %v, want the failed-event message", streamErr)
	}
}

// TestOpenAIResponsesPromptCacheKeyAndSessionHeader pins audit #27: the
// Responses wire carries prompt_cache_key and the sticky X-Session-Id header
// exactly like the Chat Completions adapter.
func TestOpenAIResponsesPromptCacheKeyAndSessionHeader(t *testing.T) {
	var (
		gotBody    map[string]any
		gotSession string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody = decodeJSONMap(t, r.Body)
		gotSession = r.Header.Get("X-Session-Id")
		sse := newSSEWriter(w)
		sse.event("response.output_text.delta", `{"type":"response.output_text.delta","delta":"ok"}`)
		sse.event("response.completed", `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":3,"output_tokens":1}}}`)
	}))
	defer srv.Close()

	provider := NewOpenAIResponsesProvider(ProviderConfig{
		Kind:    KindOpenAIResponses,
		BaseURL: srv.URL,
		APIKey:  "sk-test",
	})
	if _, err := Collect(context.Background(), provider, ChatRequest{
		Model:          "gpt-5",
		Messages:       []Message{{Role: RoleUser, Content: "hi"}},
		PromptCacheKey: "session-resp-1",
	}, nil); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := gotBody["prompt_cache_key"]; got != "session-resp-1" {
		t.Fatalf("prompt_cache_key = %v, want session-resp-1", got)
	}
	if gotSession != "session-resp-1" {
		t.Fatalf("X-Session-Id = %q, want session-resp-1", gotSession)
	}
}
