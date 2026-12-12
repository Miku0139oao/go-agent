package mcp

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

type captureTransport struct{ got http.Header }

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.got = req.Header.Clone()
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

func TestHeaderTransportContextBearer(t *testing.T) {
	cases := []struct {
		name      string
		headers   map[string]string
		ctxBearer string
		want      string
	}{
		{"static only", map[string]string{"Authorization": "Bearer svc"}, "", "Bearer svc"},
		{"user overrides", map[string]string{"Authorization": "Bearer svc"}, "user-tok", "Bearer user-tok"},
		{"case-insensitive key", map[string]string{"authorization": "Bearer svc"}, "user-tok", "Bearer user-tok"},
		{"no auth configured", map[string]string{"X-Other": "1"}, "user-tok", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captureTransport{}
			h := &headerTransport{base: cap, headers: tc.headers}
			ctx := context.Background()
			if tc.ctxBearer != "" {
				ctx = WithBearer(ctx, tc.ctxBearer)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://example.invalid/mcp", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.RoundTrip(req); err != nil {
				t.Fatal(err)
			}
			if got := cap.got.Get("Authorization"); got != tc.want {
				t.Fatalf("Authorization = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWithBearerEmpty(t *testing.T) {
	ctx := context.Background()
	if got := WithBearer(ctx, ""); got != ctx {
		t.Fatal("WithBearer with an empty token must return the original context")
	}
	if _, ok := BearerFromContext(ctx); ok {
		t.Fatal("plain context must not carry a bearer")
	}
}
