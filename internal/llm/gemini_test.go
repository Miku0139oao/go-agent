package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildGeminiRequest(t *testing.T) {
	req := ChatRequest{
		Model:        "gemini-3-flash",
		SystemPrompt: "sys",
		Messages: []Message{
			{Role: RoleUser, Content: "hi"},
			{Role: RoleAssistant, Content: "calling", ToolCalls: []ToolCall{
				{ID: "call-1", Name: "shell", Arguments: `{"cmd":"ls"}`, Signature: "sig-call"},
			}},
			{Role: RoleTool, ToolCallID: "call-1", ToolName: "shell", Content: "file.txt"},
			{Role: RoleSystem, Content: "late"},
		},
		Tools: []ToolDef{{
			Name:        "shell",
			Description: "run a command",
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"cmd": map[string]any{"type": "string", "minLength": 1},
				},
			},
		}},
		ReasoningEffort: "high",
	}
	inner := buildGeminiRequest(KindGemini, req)

	if inner.SystemInstruction == nil || inner.SystemInstruction.Parts[0].Text != "sys\n\nlate" {
		t.Fatalf("systemInstruction = %+v", inner.SystemInstruction)
	}
	if len(inner.Contents) != 3 {
		t.Fatalf("contents = %d, want 3: %+v", len(inner.Contents), inner.Contents)
	}
	if inner.Contents[0].Role != "user" || inner.Contents[0].Parts[0].Text != "hi" {
		t.Fatalf("first content = %+v", inner.Contents[0])
	}
	model := inner.Contents[1]
	if model.Role != "model" || model.Parts[0].Text != "calling" {
		t.Fatalf("model content = %+v", model)
	}
	call := model.Parts[1].FunctionCall
	if call == nil || call.Name != "shell" || call.Args["cmd"] != "ls" {
		t.Fatalf("functionCall = %+v", call)
	}
	if model.Parts[1].ThoughtSignature != "sig-call" {
		t.Fatalf("functionCall signature = %q", model.Parts[1].ThoughtSignature)
	}
	toolContent := inner.Contents[2]
	if toolContent.Role != "user" || toolContent.Parts[0].FunctionResponse == nil {
		t.Fatalf("tool content = %+v", toolContent)
	}
	response := toolContent.Parts[0].FunctionResponse
	if response.Name != "shell" || response.Response["result"] != "file.txt" {
		t.Fatalf("functionResponse = %+v", response)
	}
	if len(inner.Tools) != 1 || inner.Tools[0].FunctionDeclarations[0].Name != "shell" {
		t.Fatalf("tools = %+v", inner.Tools)
	}
	params := inner.Tools[0].FunctionDeclarations[0].Parameters
	if _, exists := params["additionalProperties"]; exists {
		t.Fatalf("additionalProperties survived cleaning: %+v", params)
	}
	props, _ := params["properties"].(map[string]any)
	cmd, _ := props["cmd"].(map[string]any)
	if cmd == nil || cmd["minLength"] != nil || cmd["type"] != "string" {
		t.Fatalf("nested schema = %+v", props)
	}
	if inner.GenerationConfig == nil || inner.GenerationConfig.ThinkingConfig == nil ||
		inner.GenerationConfig.ThinkingConfig.ThinkingBudget != 16384 ||
		!inner.GenerationConfig.ThinkingConfig.IncludeThoughts {
		t.Fatalf("generationConfig = %+v", inner.GenerationConfig)
	}
	if inner.ToolConfig != nil || len(inner.SafetySettings) != 0 {
		t.Fatalf("gemini must not send antigravity-only fields: %+v", inner)
	}
}

func TestBuildGeminiRequestAntigravity(t *testing.T) {
	req := ChatRequest{
		Model:        "gemini-3-flash",
		SystemPrompt: "base instructions",
		Messages: []Message{{
			Role: RoleAssistant,
			ThinkingBlocks: []ThinkingBlock{{
				Type: "gemini_thinking", Thinking: "thought", Signature: "sig-thought",
			}},
			ToolCalls: []ToolCall{{ID: "call-1", Name: "shell", Arguments: "{}", Signature: "sig-call"}},
		}, {
			Role: RoleUser, Content: "hi",
		}},
	}
	envelope := buildCloudCodeRequest(KindAntigravity, req, "proj-123")
	if envelope.Project != "proj-123" || envelope.Model != "gemini-3-flash" {
		t.Fatalf("envelope = %+v", envelope)
	}
	if !strings.HasPrefix(envelope.RequestID, "agent-") ||
		envelope.UserAgent != "antigravity" || envelope.RequestType != "agent" {
		t.Fatalf("antigravity identity fields = %+v", envelope)
	}
	inner := envelope.Request
	system := inner.SystemInstruction.Parts[0].Text
	if !strings.HasPrefix(system, antigravityIdentity) || !strings.Contains(system, "base instructions") {
		t.Fatalf("systemInstruction = %q", system)
	}
	model := inner.Contents[0]
	if !model.Parts[0].Thought || model.Parts[0].ThoughtSignature != "sig-thought" {
		t.Fatalf("thinking part = %+v", model.Parts[0])
	}
	if model.Parts[1].FunctionCall == nil || model.Parts[1].ThoughtSignature != "sig-call" {
		t.Fatalf("functionCall part = %+v", model.Parts[1])
	}
	if inner.ToolConfig == nil || inner.ToolConfig.FunctionCallingConfig.Mode != "VALIDATED" {
		t.Fatalf("toolConfig = %+v", inner.ToolConfig)
	}
	if len(inner.SafetySettings) != 5 {
		t.Fatalf("safetySettings = %+v", inner.SafetySettings)
	}
	for _, setting := range inner.SafetySettings {
		if setting.Threshold != "BLOCK_NONE" {
			t.Fatalf("safety threshold = %q", setting.Threshold)
		}
	}
}

func TestGeminiEndpoint(t *testing.T) {
	gemini := NewGeminiProvider(ProviderConfig{Kind: KindGemini})
	url, err := gemini.endpoint("gemini-3-flash", "proj-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse" {
		t.Fatalf("cloud code url = %q", url)
	}
	url, err = gemini.endpoint("gemini-3-flash", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://generativelanguage.googleapis.com/v1beta/models/gemini-3-flash:streamGenerateContent?alt=sse" {
		t.Fatalf("ai studio url = %q", url)
	}

	antigravity := NewGeminiProvider(ProviderConfig{Kind: KindAntigravity})
	if _, err := antigravity.endpoint("gemini-3-flash", "", nil); err == nil {
		t.Fatal("antigravity without a project did not fail")
	}
	url, err = antigravity.endpoint("gemini-3-flash", "proj-1", map[string]string{"plan": "pro"})
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse" {
		t.Fatalf("paid antigravity url = %q", url)
	}

	custom := NewGeminiProvider(ProviderConfig{Kind: KindGemini, BaseURL: "https://example.test/"})
	url, err = custom.endpoint("gemini-3-flash", "proj-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://example.test/v1internal:streamGenerateContent?alt=sse" {
		t.Fatalf("custom url = %q", url)
	}
}

func TestGeminiProviderStream(t *testing.T) {
	var (
		gotPath  string
		gotQuery string
		gotAuth  string
		gotUA    string
		gotBody  cloudCodeRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		sse := newSSEWriter(w)
		sse.data(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hel"}]}}]}}`)
		sse.data(`{"response":{"candidates":[{"content":{"parts":[{"text":"lo"}]}}]}}`)
		sse.data(`{"response":{"candidates":[{"content":{"parts":[{"text":"think","thought":true,"thoughtSignature":"sig-1"}]}}]}}`)
		sse.data(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"shell","args":{"cmd":"ls"}},"thoughtSignature":"sig-2"}]}}]}}`)
		sse.data(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"cachedContentTokenCount":6}}}`)
	}))
	defer srv.Close()

	provider := NewGeminiProvider(ProviderConfig{
		Kind:    KindGemini,
		BaseURL: srv.URL,
		TokenSource: fakeTokenSource{token: Token{
			AccessToken: "google-access-token-abcdef",
			Attributes:  map[string]string{"project": "proj-123", "plan": "free"},
		}},
	})
	events, err := provider.Stream(context.Background(), ChatRequest{
		Model:    "gemini-3-flash",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	var (
		text      strings.Builder
		thinking  strings.Builder
		calls     []ToolCall
		thinkEvts []ThinkingBlock
		usage     *Usage
		finish    string
	)
	for ev := range events {
		switch ev.Type {
		case EventError:
			t.Fatalf("stream error: %v", ev.Err)
		case EventTextDelta:
			text.WriteString(ev.Text)
		case EventThinkingDelta:
			thinking.WriteString(ev.Text)
		case EventThinkingBlock:
			if ev.ThinkingBlock != nil {
				thinkEvts = append(thinkEvts, *ev.ThinkingBlock)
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

	if gotPath != "/v1internal:streamGenerateContent" || gotQuery != "alt=sse" {
		t.Fatalf("request path = %q?%s", gotPath, gotQuery)
	}
	if gotAuth != "Bearer google-access-token-abcdef" || gotUA != geminiCLIUserAgent {
		t.Fatalf("auth headers = %q / %q", gotAuth, gotUA)
	}
	if gotBody.Project != "proj-123" || gotBody.Model != "gemini-3-flash" {
		t.Fatalf("envelope = %+v", gotBody)
	}
	if len(gotBody.Request.Contents) != 1 || gotBody.Request.Contents[0].Parts[0].Text != "hi" {
		t.Fatalf("inner request = %+v", gotBody.Request)
	}
	if text.String() != "hello" {
		t.Fatalf("text = %q", text.String())
	}
	if thinking.String() != "think" {
		t.Fatalf("thinking = %q", thinking.String())
	}
	if len(thinkEvts) != 1 || thinkEvts[0].Type != "gemini_thinking" ||
		thinkEvts[0].Thinking != "think" || thinkEvts[0].Signature != "sig-1" {
		t.Fatalf("thinking block = %+v", thinkEvts)
	}
	if len(calls) != 1 || calls[0].Name != "shell" || calls[0].Arguments != `{"cmd":"ls"}` ||
		calls[0].Signature != "sig-2" || calls[0].ID == "" {
		t.Fatalf("tool calls = %+v", calls)
	}
	if usage == nil || usage.InputTokens != 10 || usage.OutputTokens != 4 || usage.CacheReadTokens != 6 {
		t.Fatalf("usage = %+v", usage)
	}
	if finish != "tool_calls" {
		t.Fatalf("finish = %q", finish)
	}
}

func TestGeminiAIStudioRequestBody(t *testing.T) {
	var path string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		sse := newSSEWriter(w)
		sse.data(`{"candidates":[{"finishReason":"STOP"}]}`)
	}))
	defer srv.Close()
	provider := NewGeminiProvider(ProviderConfig{
		Kind:        KindGemini,
		BaseURL:     srv.URL,
		TokenSource: fakeTokenSource{token: Token{AccessToken: "token"}},
	})
	events, err := provider.Stream(context.Background(), ChatRequest{
		Model:    "gemini-3-flash",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for ev := range events {
		if ev.Type == EventError {
			t.Fatalf("stream error: %v", ev.Err)
		}
	}
	if path != "/v1beta/models/gemini-3-flash:streamGenerateContent" {
		t.Fatalf("AI Studio path = %q", path)
	}
	if _, wrapped := body["request"]; wrapped {
		t.Fatalf("AI Studio request was wrapped in the Cloud Code envelope: %+v", body)
	}
	if _, model := body["model"]; model {
		t.Fatalf("AI Studio request repeats model in the body: %+v", body)
	}
	if _, contents := body["contents"]; !contents {
		t.Fatalf("AI Studio request lacks contents: %+v", body)
	}
}

func TestGeminiProviderUnwrappedChunkAndError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sse := newSSEWriter(w)
		sse.data(`{"candidates":[{"content":{"parts":[{"text":"plain"}]},"finishReason":"MAX_TOKENS"}]}`)
	}))
	defer srv.Close()
	provider := NewGeminiProvider(ProviderConfig{
		Kind:        KindGemini,
		BaseURL:     srv.URL,
		TokenSource: fakeTokenSource{token: Token{AccessToken: "token", Attributes: map[string]string{"project": "p"}}},
	})
	events, err := provider.Stream(context.Background(), ChatRequest{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	var text, finish string
	for ev := range events {
		if ev.Type == EventError {
			t.Fatalf("stream error: %v", ev.Err)
		}
		if ev.Type == EventTextDelta {
			text += ev.Text
		}
		if ev.Type == EventDone {
			finish = ev.FinishReason
		}
	}
	if text != "plain" || finish != "length" {
		t.Fatalf("text/finish = %q/%q", text, finish)
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sse := newSSEWriter(w)
		sse.data(`{"error":{"code":429,"message":"quota exhausted","status":"RESOURCE_EXHAUSTED"}}`)
	}))
	defer errSrv.Close()
	errProvider := NewGeminiProvider(ProviderConfig{
		Kind:        KindGemini,
		BaseURL:     errSrv.URL,
		TokenSource: fakeTokenSource{token: Token{AccessToken: "token", Attributes: map[string]string{"project": "p"}}},
	})
	events, err = errProvider.Stream(context.Background(), ChatRequest{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	var streamErr error
	for ev := range events {
		if ev.Type == EventError {
			streamErr = ev.Err
		}
	}
	if streamErr == nil || !strings.Contains(streamErr.Error(), "quota exhausted") {
		t.Fatalf("error = %v", streamErr)
	}
}

func TestNewProviderRequiresTokenSourceForGemini(t *testing.T) {
	if !RequiresSubscription(KindGemini) || !RequiresSubscription(KindAntigravity) {
		t.Fatal("gemini and antigravity should require subscription credentials")
	}
	if RequiresSubscription(KindOpenAI) || RequiresSubscription(KindAnthropic) {
		t.Fatal("API-key kinds must not require subscription credentials")
	}
	for _, kind := range []string{KindGemini, KindAntigravity} {
		if _, err := NewProvider(ProviderConfig{Kind: kind}); err == nil || !strings.Contains(err.Error(), "subscription") {
			t.Fatalf("NewProvider(%q) error = %v, want a subscription requirement", kind, err)
		}
	}
}
