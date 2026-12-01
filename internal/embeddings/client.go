// Package embeddings implements semantic recall over session history through
// an OpenAI-compatible /embeddings endpoint, using only the standard library:
// a batched JSON client, a background indexer that keeps message_embeddings
// fresh, and a hybrid searcher that fuses full-text and vector results with
// reciprocal rank fusion. When the endpoint is unset, offline or failing every
// path degrades to the existing pure-FTS behavior.
package embeddings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

const (
	// DefaultTimeout bounds one embedding request.
	DefaultTimeout = 5 * time.Second
	// DefaultBatchSize is how many inputs go into one HTTP request.
	DefaultBatchSize = 32
	// MaxBatchSize is the hard per-request input cap.
	MaxBatchSize = 64
	// MaxInputs rejects runaway Embed calls at the client boundary.
	MaxInputs = 512
	// maxErrorBody bounds how much of a failing response is reported.
	maxErrorBody = 512
	// retry delays: 300ms then 900ms, each ±25% jitter.
	retryBaseDelay = 300 * time.Millisecond
	// maxRetryAfter caps a server-provided Retry-After header.
	maxRetryAfter = 2 * time.Second
)

// Embedder turns text into vectors. The client implements it over HTTP; tests
// and offline paths use fakes.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, Usage, error)
}

// Usage reports the token cost and request count of one Embed call.
type Usage struct {
	PromptTokens int
	TotalTokens  int
	Requests     int // HTTP requests actually sent (after batching and retries)
}

// ClientConfig configures the HTTP client.
type ClientConfig struct {
	// BaseURL is the API root (https://api.openai.com/v1) or the full
	// .../embeddings endpoint.
	BaseURL string
	// APIKey is sent as a Bearer token. Callers read it from the environment.
	APIKey string
	// Model is the embedding model identifier.
	Model string
	// Dimensions, when positive, is sent so the provider returns that width.
	Dimensions int
	// Timeout defaults to DefaultTimeout.
	Timeout time.Duration
	// BatchSize defaults to DefaultBatchSize and is capped at MaxBatchSize.
	BatchSize int
}

// Client implements Embedder over an OpenAI-compatible endpoint.
type Client struct {
	endpoint   string
	apiKey     string
	model      string
	dimensions int
	batchSize  int
	http       *http.Client
	// sleep and now are overridable in-package so tests never wait.
	sleep func(ctx context.Context, d time.Duration) error
	now   func() time.Time
}

// NewClient validates cfg and builds a client.
func NewClient(cfg ClientConfig) (*Client, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("embeddings: invalid base_url %q", cfg.BaseURL)
	}
	endpoint := strings.TrimRight(base, "/")
	if !strings.HasSuffix(endpoint, "/embeddings") {
		endpoint += "/embeddings"
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("embeddings: API key is required")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("embeddings: model is required")
	}
	if cfg.Dimensions < 0 {
		return nil, fmt.Errorf("embeddings: dimensions must not be negative, got %d", cfg.Dimensions)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	if batchSize > MaxBatchSize {
		batchSize = MaxBatchSize
	}
	c := &Client{
		endpoint:   endpoint,
		apiKey:     apiKey,
		model:      model,
		dimensions: cfg.Dimensions,
		batchSize:  batchSize,
		http:       &http.Client{Timeout: timeout},
		sleep:      sleepCtx,
		now:        time.Now,
	}
	return c, nil
}

// sleepCtx waits d unless ctx ends first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// embedRequest is the wire body for one batch.
type embedRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	EncodingFormat string   `json:"encoding_format"`
	Dimensions     int      `json:"dimensions,omitempty"`
}

// Embed vectors every text, splitting the input into BatchSize requests and
// concatenating the results in input order. An empty input slice makes no
// request; empty or blank strings, more than MaxInputs entries, or a response
// that does not line up with the request (wrong count, ragged or empty
// vectors, NaN/Inf) fail the whole call so nothing is partially stored.
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, Usage, error) {
	if len(texts) == 0 {
		return nil, Usage{}, nil
	}
	if len(texts) > MaxInputs {
		return nil, Usage{}, fmt.Errorf("embeddings: %d inputs exceeds the %d limit", len(texts), MaxInputs)
	}
	for i, t := range texts {
		if strings.TrimSpace(t) == "" {
			return nil, Usage{}, fmt.Errorf("embeddings: input %d is empty", i)
		}
	}

	var (
		vectors [][]float32
		usage   Usage
	)
	for start := 0; start < len(texts); start += c.batchSize {
		end := start + c.batchSize
		if end > len(texts) {
			end = len(texts)
		}
		batchVectors, batchUsage, err := c.embedBatch(ctx, texts[start:end])
		if err != nil {
			// Failed requests still count, and earlier batches may already have
			// spent tokens, so report usage alongside the error.
			usage.PromptTokens += batchUsage.PromptTokens
			usage.TotalTokens += batchUsage.TotalTokens
			usage.Requests += batchUsage.Requests
			return nil, usage, err
		}
		vectors = append(vectors, batchVectors...)
		usage.PromptTokens += batchUsage.PromptTokens
		usage.TotalTokens += batchUsage.TotalTokens
		usage.Requests += batchUsage.Requests
	}
	return vectors, usage, nil
}

// embedBatch sends one HTTP request and normalizes its response.
func (c *Client) embedBatch(ctx context.Context, texts []string) ([][]float32, Usage, error) {
	body, err := json.Marshal(embedRequest{
		Model:          c.model,
		Input:          texts,
		EncodingFormat: "float",
		Dimensions:     c.dimensions,
	})
	if err != nil {
		return nil, Usage{}, fmt.Errorf("embeddings: encode request: %w", err)
	}

	var usage Usage
	var lastErr error
	for attempt := 0; attempt <= 2; attempt++ {
		if attempt > 0 {
			delay := retryBaseDelay * time.Duration(1<<(attempt-1)) // 300ms, 900ms
			delay = jitter(delay)
			if lastRetryAfter := retryAfter(lastErr); lastRetryAfter > 0 {
				delay = lastRetryAfter
			}
			if err := c.sleep(ctx, delay); err != nil {
				return nil, usage, fmt.Errorf("embeddings: request cancelled during backoff: %w", err)
			}
		}
		usage.Requests++
		vectors, promptTokens, totalTokens, retryable, err := c.doRequest(ctx, body, len(texts))
		if err == nil {
			usage.PromptTokens += promptTokens
			usage.TotalTokens += totalTokens
			return vectors, usage, nil
		}
		lastErr = err
		if !retryable {
			return nil, usage, err
		}
		if ctx.Err() != nil {
			return nil, usage, fmt.Errorf("embeddings: request cancelled: %w", ctx.Err())
		}
		if attempt == 2 {
			return nil, usage, err
		}
	}
	return nil, usage, lastErr
}

// jitter scales d by ±25%.
func jitter(d time.Duration) time.Duration {
	factor := 0.75 + rand.Float64()*0.5
	return time.Duration(float64(d) * factor)
}

// retryAfterError records a server Retry-After hint on a retryable failure.
type retryAfterError struct {
	err   error
	after time.Duration
}

func (e retryAfterError) Error() string { return e.err.Error() }
func (e retryAfterError) Unwrap() error { return e.err }

// retryAfter extracts the Retry-After hint from err, capped at maxRetryAfter.
func retryAfter(err error) time.Duration {
	var ra retryAfterError
	if errors.As(err, &ra) {
		if ra.after > maxRetryAfter {
			return maxRetryAfter
		}
		return ra.after
	}
	return 0
}

// parseRetryAfter reads a Retry-After header: delay-seconds or an HTTP date.
// Unparseable or past values yield 0 (use the default backoff).
func (c *Client) parseRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	var secs int
	if _, err := fmt.Sscanf(value, "%d", &secs); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := when.Sub(c.now()); d > 0 {
			return d
		}
	}
	return 0
}

// doRequest performs one POST. retryable reports a 429, 5xx or network error;
// 4xx responses (other than 429) are permanent.
func (c *Client) doRequest(ctx context.Context, body []byte, want int) (vectors [][]float32, promptTokens, totalTokens int, retryable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, 0, false, fmt.Errorf("embeddings: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, 0, true, fmt.Errorf("embeddings: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, 0, 0, true, fmt.Errorf("embeddings: read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		// Redact before truncating so a key split across the cut cannot leak.
		detail := redact.Redact(string(data))
		if len(detail) > maxErrorBody {
			detail = detail[:maxErrorBody]
		}
		statusErr := fmt.Errorf("embeddings: request failed: status %d: %s", resp.StatusCode, strings.TrimSpace(detail))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			after := c.parseRetryAfter(strings.TrimSpace(resp.Header.Get("Retry-After")))
			return nil, 0, 0, true, retryAfterError{err: statusErr, after: after}
		}
		return nil, 0, 0, false, statusErr
	}

	var out struct {
		Data  []embedDataItem `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, 0, 0, false, fmt.Errorf("embeddings: decode response: %w", err)
	}
	vectors, err = alignVectors(out.Data, want)
	if err != nil {
		return nil, 0, 0, false, err
	}
	promptTokens = out.Usage.PromptTokens
	totalTokens = out.Usage.TotalTokens
	if promptTokens == 0 {
		promptTokens = totalTokens
	}
	return vectors, promptTokens, totalTokens, false, nil
}

// embedDataItem is one entry of a response's data array.
type embedDataItem struct {
	Index     int       `json:"index"`
	Embedding []float32 `json:"embedding"`
}

// alignVectors places data[] by its index field and verifies the response is a
// complete, uniform set of usable vectors: exactly want entries, indices
// 0..want-1 in any order, one non-empty dimension for all, no NaN/Inf.
func alignVectors(data []embedDataItem, want int) ([][]float32, error) {
	if len(data) != want {
		return nil, fmt.Errorf("embeddings: response has %d vectors for %d inputs", len(data), want)
	}
	seen := make([]bool, want)
	out := make([][]float32, want)
	dim := -1
	for _, item := range data {
		if item.Index < 0 || item.Index >= want || seen[item.Index] {
			return nil, fmt.Errorf("embeddings: response index %d is out of range or duplicated", item.Index)
		}
		seen[item.Index] = true
		if len(item.Embedding) == 0 {
			return nil, fmt.Errorf("embeddings: response vector %d is empty", item.Index)
		}
		if dim < 0 {
			dim = len(item.Embedding)
		} else if len(item.Embedding) != dim {
			return nil, fmt.Errorf("embeddings: response vectors have inconsistent dimensions (%d vs %d)", len(item.Embedding), dim)
		}
		for _, f := range item.Embedding {
			if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
				return nil, fmt.Errorf("embeddings: response vector %d contains NaN/Inf", item.Index)
			}
		}
		out[item.Index] = item.Embedding
	}
	return out, nil
}
