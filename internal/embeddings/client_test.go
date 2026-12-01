package embeddings

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// noSleep replaces the client's sleep so retry tests never wait.
func noSleep(t *testing.T, c *Client) *[]time.Duration {
	t.Helper()
	var delays []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	}
	return &delays
}

func newTestClient(t *testing.T, url string, batchSize int) *Client {
	t.Helper()
	c, err := NewClient(ClientConfig{
		BaseURL:   url,
		APIKey:    "test-key",
		Model:     "test-embed",
		BatchSize: batchSize,
		Timeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func writeEmbeddingResponse(w http.ResponseWriter, vectors map[int][]float32, prompt, total int) {
	type item struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	}
	var data []item
	for idx, vec := range vectors {
		data = append(data, item{Index: idx, Embedding: vec})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": data,
		"usage": map[string]int{
			"prompt_tokens": prompt,
			"total_tokens":  total,
		},
	})
}

func TestNewClientValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  ClientConfig
	}{
		{"empty", ClientConfig{}},
		{"bad scheme", ClientConfig{BaseURL: "ftp://x", APIKey: "k", Model: "m"}},
		{"no host", ClientConfig{BaseURL: "https://", APIKey: "k", Model: "m"}},
		{"no key", ClientConfig{BaseURL: "https://x", Model: "m"}},
		{"no model", ClientConfig{BaseURL: "https://x", APIKey: "k"}},
		{"negative dims", ClientConfig{BaseURL: "https://x", APIKey: "k", Model: "m", Dimensions: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewClient(tc.cfg); err == nil {
				t.Fatal("accepted invalid config")
			}
		})
	}
}

func TestClientEmbedRequestShape(t *testing.T) {
	var got struct {
		req     embedRequest
		path    string
		auth    string
		ctype   string
		dimSent bool
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path = r.URL.Path
		got.auth = r.Header.Get("Authorization")
		got.ctype = r.Header.Get("Content-Type")
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if _, ok := raw["dimensions"]; ok {
			got.dimSent = true
		}
		data, _ := json.Marshal(raw)
		_ = json.Unmarshal(data, &got.req)
		writeEmbeddingResponse(w, map[int][]float32{
			1: {0, 1}, // out-of-order on purpose
			0: {1, 0},
		}, 7, 7)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL+"/v1", 32)
	c.dimensions = 2
	vectors, usage, err := c.Embed(context.Background(), []string{"hello", "world"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if got.path != "/v1/embeddings" {
		t.Fatalf("path = %q, want /v1/embeddings", got.path)
	}
	if got.auth != "Bearer test-key" {
		t.Fatalf("authorization = %q", got.auth)
	}
	if !strings.HasPrefix(got.ctype, "application/json") {
		t.Fatalf("content-type = %q", got.ctype)
	}
	if got.req.Model != "test-embed" || got.req.EncodingFormat != "float" || got.req.Dimensions != 2 || !got.dimSent {
		t.Fatalf("request body = %+v (dimSent=%v)", got.req, got.dimSent)
	}
	if len(got.req.Input) != 2 || got.req.Input[0] != "hello" || got.req.Input[1] != "world" {
		t.Fatalf("input = %v", got.req.Input)
	}
	// Out-of-order index handling: index 0 must be the first vector.
	if len(vectors) != 2 || vectors[0][0] != 1 || vectors[0][1] != 0 || vectors[1][0] != 0 || vectors[1][1] != 1 {
		t.Fatalf("aligned vectors = %v", vectors)
	}
	if usage.PromptTokens != 7 || usage.TotalTokens != 7 || usage.Requests != 1 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestClientEmbedDoesNotSendDimensionsWhenZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		_ = json.NewDecoder(r.Body).Decode(&raw)
		if _, ok := raw["dimensions"]; ok {
			t.Error("dimensions field sent when Dimensions=0")
		}
		writeEmbeddingResponse(w, map[int][]float32{0: {1, 0}}, 1, 1)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 0)
	if _, _, err := c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
}

func TestClientEmbedBatchesAndSumsUsage(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req embedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		vectors := make(map[int][]float32, len(req.Input))
		for i := range req.Input {
			vectors[i] = []float32{float32(calls.Load()), float32(i)}
		}
		calls.Add(1)
		writeEmbeddingResponse(w, vectors, len(req.Input), len(req.Input))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 2)
	vectors, usage, err := c.Embed(context.Background(), []string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("requests = %d, want 3", calls.Load())
	}
	if usage.Requests != 3 || usage.PromptTokens != 5 {
		t.Fatalf("usage = %+v", usage)
	}
	if len(vectors) != 5 {
		t.Fatalf("vectors = %d, want 5", len(vectors))
	}
	// Each batch's vectors must appear in input order.
	if vectors[2][0] != 1 || vectors[4][0] != 2 || vectors[4][1] != 0 {
		t.Fatalf("batch ordering = %v", vectors)
	}
}

func TestClientRetriesOn429ThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"slow down"}`))
			return
		}
		writeEmbeddingResponse(w, map[int][]float32{0: {1, 0}}, 3, 3)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 0)
	delays := noSleep(t, c)
	vectors, usage, err := c.Embed(context.Background(), []string{"x"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
	if usage.Requests != 2 {
		t.Fatalf("usage.Requests = %d, want 2 (failed retry counted)", usage.Requests)
	}
	if len(*delays) != 1 {
		t.Fatalf("slept %d times", len(*delays))
	}
	if len(vectors) != 1 {
		t.Fatalf("vectors = %d", len(vectors))
	}
}

func TestClientRespectsRetryAfter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeEmbeddingResponse(w, map[int][]float32{0: {1, 0}}, 1, 1)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 0)
	delays := noSleep(t, c)
	if _, _, err := c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(*delays) != 1 || (*delays)[0] != time.Second {
		t.Fatalf("delays = %v, want [1s] (Retry-After)", *delays)
	}
}

func TestClientRetryAfterCapped(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		writeEmbeddingResponse(w, map[int][]float32{0: {1, 0}}, 1, 1)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 0)
	delays := noSleep(t, c)
	if _, _, err := c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(*delays) != 1 || (*delays)[0] != maxRetryAfter {
		t.Fatalf("delays = %v, want [%v]", *delays, maxRetryAfter)
	}
}

func TestClientFailsAfterThreeServerErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 0)
	noSleep(t, c)
	_, usage, err := c.Embed(context.Background(), []string{"x"})
	if err == nil {
		t.Fatal("Embed succeeded after three 500s")
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3 (initial + 2 retries)", calls.Load())
	}
	if usage.Requests != 3 {
		t.Fatalf("usage.Requests = %d, want 3", usage.Requests)
	}
	if !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error lacks status/body: %v", err)
	}
}

func TestClientDoesNotRetry4xx(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad model"}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 0)
	noSleep(t, c)
	if _, _, err := c.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("Embed succeeded on 400")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (4xx is permanent)", calls.Load())
	}
}

func TestClientErrorBodyRedactedAndTruncated(t *testing.T) {
	const apiKey = "sk-testkey012345678901234567890123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"key ` + apiKey + ` rejected: ` + strings.Repeat("x", 2000) + `"}`))
	}))
	defer srv.Close()

	c, err := NewClient(ClientConfig{BaseURL: srv.URL, APIKey: apiKey, Model: "m"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, _, err = c.Embed(context.Background(), []string{"x"})
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	if strings.Contains(msg, apiKey) {
		t.Fatalf("error leaked the API key: %q", msg)
	}
	if len(msg) > 1024 {
		t.Fatalf("error message is %d chars; body not truncated", len(msg))
	}
}

func TestClientTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	c, err := NewClient(ClientConfig{BaseURL: srv.URL, APIKey: "k", Model: "m", Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := c.Embed(ctx, []string{"x"}); err == nil {
		t.Fatal("Embed succeeded despite timeout")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Embed took %v", elapsed)
	}
}

func TestClientRejectsBadResponses(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"ragged dims", `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[1]}],"usage":{}}`},
		{"empty vector", `{"data":[{"index":0,"embedding":[]},{"index":1,"embedding":[1,0]}],"usage":{}}`},
		{"nan", `{"data":[{"index":0,"embedding":[1e309,0]},{"index":1,"embedding":[1,0]}],"usage":{}}`},
		{"missing entry", `{"data":[{"index":0,"embedding":[1,0]}],"usage":{}}`},
		{"duplicate index", `{"data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[1,0]}],"usage":{}}`},
		{"index out of range", `{"data":[{"index":0,"embedding":[1,0]},{"index":5,"embedding":[1,0]}],"usage":{}}`},
		{"garbage", `not json`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := newTestClient(t, srv.URL, 0)
			if _, _, err := c.Embed(context.Background(), []string{"a", "b"}); err == nil {
				t.Fatalf("Embed accepted a bad response (%s)", tc.name)
			}
		})
	}
}

func TestClientInputLimits(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeEmbeddingResponse(w, map[int][]float32{0: {1, 0}}, 1, 1)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, 0)

	vectors, usage, err := c.Embed(context.Background(), nil)
	if err != nil || vectors != nil || usage != (Usage{}) || calls.Load() != 0 {
		t.Fatalf("empty input = (%v, %+v, %v), calls=%d", vectors, usage, err, calls.Load())
	}
	if _, _, err := c.Embed(context.Background(), []string{"ok", "  "}); err == nil {
		t.Fatal("blank input accepted")
	}
	if _, _, err := c.Embed(context.Background(), []string{""}); err == nil {
		t.Fatal("empty input string accepted")
	}
	tooMany := make([]string, MaxInputs+1)
	for i := range tooMany {
		tooMany[i] = "x"
	}
	if _, _, err := c.Embed(context.Background(), tooMany); err == nil {
		t.Fatal("oversized input accepted")
	}
	if calls.Load() != 0 {
		t.Fatalf("requests sent for rejected inputs: %d", calls.Load())
	}
}

func TestJitterWithinBounds(t *testing.T) {
	for i := 0; i < 100; i++ {
		got := jitter(100 * time.Millisecond)
		if got < 75*time.Millisecond || got > 125*time.Millisecond {
			t.Fatalf("jitter = %v outside ±25%%", got)
		}
	}
}

func TestAlignVectorsInf(t *testing.T) {
	_, err := alignVectors([]embedDataItem{{Index: 0, Embedding: []float32{float32(math.Inf(1))}}}, 1)
	if err == nil || !strings.Contains(err.Error(), "NaN/Inf") {
		t.Fatalf("Inf vector accepted: %v", err)
	}
	if !strings.Contains(fmt.Sprint(err), "NaN") {
		t.Fatalf("unexpected error: %v", err)
	}
}
