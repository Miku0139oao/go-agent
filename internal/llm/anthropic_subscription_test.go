package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAnthropicSubscriptionRequest verifies the OAuth (subscription) request
// shape: Bearer auth instead of x-api-key, provider-specific headers from the
// token source, and the beta query parameter the subscription endpoint expects.
func TestAnthropicSubscriptionRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %s, want /v1/messages", r.URL.Path)
		}
		if got := r.URL.RawQuery; got != "beta=true" {
			t.Errorf("query = %q, want beta=true", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer oauth-access-token" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("x-api-key"); got != "" {
			t.Errorf("x-api-key = %q, want empty for subscription auth", got)
		}
		if got := r.Header.Get("anthropic-beta"); !strings.Contains(got, "oauth-2025-04-20") {
			t.Errorf("anthropic-beta = %q, want oauth beta flag", got)
		}
		if got := r.Header.Get("x-app"); got != "cli" {
			t.Errorf("x-app = %q, want cli", got)
		}

		sw := newSSEWriter(w)
		sw.event("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":1}}}`)
		sw.event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		sw.event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`)
		sw.event("content_block_stop", `{"type":"content_block_stop","index":0}`)
		sw.event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
		sw.event("message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := NewAnthropicProvider(ProviderConfig{
		BaseURL: srv.URL,
		TokenSource: fakeTokenSource{token: Token{
			AccessToken: "oauth-access-token",
			Headers: map[string]string{
				"anthropic-beta": "claude-code-20250219,oauth-2025-04-20",
				"x-app":          "cli",
			},
		}},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{
		Model:    "claude-test",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "ok" {
		t.Errorf("Content = %q, want ok", resp.Content)
	}
}

// TestAnthropicAPIKeyRequestHasNoBetaQuery pins the API-key path so the
// subscription-only query parameter never leaks into regular requests.
func TestAnthropicAPIKeyRequestHasNoBetaQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.RawQuery; got != "" {
			t.Errorf("query = %q, want none for API-key auth", got)
		}
		if got := r.Header.Get("x-api-key"); got != "sk-ant-test" {
			t.Errorf("x-api-key = %q", got)
		}
		sw := newSSEWriter(w)
		sw.event("message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	p := NewAnthropicProvider(ProviderConfig{BaseURL: srv.URL, APIKey: "sk-ant-test"})
	if _, err := Collect(context.Background(), p, ChatRequest{
		Model:    "claude-test",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, nil); err != nil {
		t.Fatalf("Collect: %v", err)
	}
}
