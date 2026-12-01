package llm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestOpenAICleanEOFWithoutDoneIsTruncated pins the truncation contract: a
// body that closes without a finish_reason chunk and without the [DONE]
// sentinel is a partial response, not a completed one.
func TestOpenAICleanEOFWithoutDoneIsTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"hel"}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"lo"}}]}`+"\n\n")
	}))
	defer srv.Close()

	p := NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m", MaxTokens: 16}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "hello" {
		t.Fatalf("content = %q", resp.Content)
	}
	if resp.FinishReason != "length" {
		t.Fatalf("finish reason = %q, want length (truncated stream)", resp.FinishReason)
	}
}

// TestOpenAIDoneWithoutFinishReasonIsComplete: [DONE] is a completion marker
// even when the server omits finish_reason.
func TestOpenAIDoneWithoutFinishReasonIsComplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"hi"}}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m", MaxTokens: 16}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.FinishReason != "stop" {
		t.Fatalf("finish reason = %q, want stop", resp.FinishReason)
	}
}

// TestOpenAITruncatedToolCallIsLength: a stream cut off mid tool call keeps the
// finish reason length so the agent loop refuses to execute the partial call.
func TestOpenAITruncatedToolCallIsLength(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`+"\n\n")
	}))
	defer srv.Close()

	p := NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m", MaxTokens: 16}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.FinishReason != "length" {
		t.Fatalf("finish reason = %q, want length", resp.FinishReason)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d, want the partial call preserved for inspection", len(resp.ToolCalls))
	}
}

// TestAnthropicEOFBeforeMessageStopIsTruncated: EOF without message_stop is a
// dropped stream, never a complete end_turn.
func TestAnthropicEOFBeforeMessageStopIsTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3}}}\n\n")
		io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")
		io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	}))
	defer srv.Close()

	p := NewAnthropicProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "claude-x", MaxTokens: 16}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "hi" {
		t.Fatalf("content = %q", resp.Content)
	}
	if resp.FinishReason != "length" {
		t.Fatalf("finish reason = %q, want length", resp.FinishReason)
	}
}

// TestAnthropicMaxTokensStopReason: the provider-native max_tokens stop is
// surfaced verbatim.
func TestAnthropicMaxTokensStopReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3}}}\n\n")
		io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n")
		io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":9}}\n\n")
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	p := NewAnthropicProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "claude-x", MaxTokens: 16}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.FinishReason != "max_tokens" {
		t.Fatalf("finish reason = %q, want max_tokens", resp.FinishReason)
	}
}

// TestIsTruncatedFinish pins the normalization used by the agent loop.
func TestIsTruncatedFinish(t *testing.T) {
	for _, reason := range []string{"length", "max_tokens", "MAX_TOKENS", "incomplete"} {
		if !IsTruncatedFinish(reason) {
			t.Fatalf("IsTruncatedFinish(%q) = false", reason)
		}
	}
	for _, reason := range []string{"", "stop", "end_turn", "tool_calls", "tool_use", "content_filter"} {
		if IsTruncatedFinish(reason) {
			t.Fatalf("IsTruncatedFinish(%q) = true", reason)
		}
	}
}

// TestIsContextOverflow pins the provider error classification that triggers
// forced compression instead of a dead turn.
func TestIsContextOverflow(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&HTTPStatusError{StatusCode: 400, Body: `{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 128000 tokens"}}`}, true},
		{&HTTPStatusError{StatusCode: 400, Body: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`}, true},
		{&HTTPStatusError{StatusCode: 400, Body: `{"error":{"code":400,"message":"Request payload size exceeds the limit"}}`}, true},
		{&HTTPStatusError{StatusCode: 400, Body: `{"error":{"message":"input token count exceeds the maximum number of input tokens"}}`}, true},
		{&HTTPStatusError{StatusCode: 413, Body: `request too large`}, true},
		{&HTTPStatusError{StatusCode: 400, Body: `{"error":{"message":"invalid api key"}}`}, false},
		{&HTTPStatusError{StatusCode: 401, Body: `unauthorized`}, false},
		{&HTTPStatusError{StatusCode: 500, Body: `boom`}, false},
		{fmt.Errorf("wrapped: %w", &HTTPStatusError{StatusCode: 400, Body: `prompt is too long`}), true},
		{fmt.Errorf("network down"), false},
	}
	for _, tc := range cases {
		if got := IsContextOverflow(tc.err); got != tc.want {
			t.Fatalf("IsContextOverflow(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// TestIsContextOverflowPlainText: the overflow message may arrive as plain
// text rather than JSON.
func TestIsContextOverflowPlainText(t *testing.T) {
	err := fmt.Errorf("llm: request failed: context length exceeded for this model")
	if !IsContextOverflow(err) {
		t.Fatal("plain-text overflow not detected")
	}
}
