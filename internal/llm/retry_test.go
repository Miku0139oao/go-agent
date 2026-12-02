package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- test helpers ----------------------------------------------------------

// fakeProvider is a scriptable Provider for retry tests.
type fakeProvider struct {
	name   string
	calls  atomic.Int32
	mu     sync.Mutex
	models []string
	stream func(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error)
}

func newFakeProvider(name string, stream func(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error)) *fakeProvider {
	return &fakeProvider{name: name, stream: stream}
}

func (f *fakeProvider) Name() string { return f.name }

func (f *fakeProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.models = append(f.models, req.Model)
	f.mu.Unlock()
	return f.stream(ctx, req)
}

func (f *fakeProvider) lastModel() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.models) == 0 {
		return ""
	}
	return f.models[len(f.models)-1]
}

// eventStream returns a closed channel pre-loaded with events.
func eventStream(events ...StreamEvent) <-chan StreamEvent {
	ch := make(chan StreamEvent, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch
}

// textStream emits one text delta followed by a clean terminal event.
func textStream(text string) <-chan StreamEvent {
	return eventStream(
		StreamEvent{Type: EventTextDelta, Text: text},
		StreamEvent{Type: EventDone, FinishReason: "stop"},
	)
}

// statusErr builds an HTTPStatusError with no body.
func statusErr(code int) *HTTPStatusError {
	return &HTTPStatusError{StatusCode: code, Status: http.StatusText(code)}
}

// noJitter disables jitter for deterministic backoff assertions.
func noJitter(d time.Duration) time.Duration { return d }

// noSleep skips the actual wait, for retry tests that only assert behavior.
func noSleep(context.Context, time.Duration) error { return nil }

// testTimeoutError is a net.Error used to exercise network-error retryability.
type testTimeoutError struct{}

func (testTimeoutError) Error() string   { return "i/o timeout" }
func (testTimeoutError) Timeout() bool   { return true }
func (testTimeoutError) Temporary() bool { return true }

// --- Retry-After parsing ---------------------------------------------------

func TestParseRetryAfter(t *testing.T) {
	header := func(v string) http.Header {
		h := http.Header{}
		if v != "" {
			h.Set("Retry-After", v)
		}
		return h
	}

	if got := parseRetryAfter(header("2")); got != 2*time.Second {
		t.Errorf("delay-seconds = %v, want 2s", got)
	}
	if got := parseRetryAfter(header("0")); got != 0 {
		t.Errorf("zero = %v, want 0", got)
	}
	if got := parseRetryAfter(header("-5")); got != 0 {
		t.Errorf("negative = %v, want 0", got)
	}
	if got := parseRetryAfter(header("soon")); got != 0 {
		t.Errorf("garbage = %v, want 0", got)
	}
	if got := parseRetryAfter(http.Header{}); got != 0 {
		t.Errorf("missing = %v, want 0", got)
	}

	future := time.Now().Add(5 * time.Second).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(header(future)); got <= 0 || got > 5*time.Second {
		t.Errorf("http-date = %v, want (0, 5s]", got)
	}
	past := time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(header(past)); got != 0 {
		t.Errorf("past http-date = %v, want 0", got)
	}
}

func TestHTTPStatusErrorCapturesRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer srv.Close()

	p := NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL})
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	var hs *HTTPStatusError
	if !errors.As(err, &hs) {
		t.Fatalf("error %v is not *HTTPStatusError", err)
	}
	if hs.RetryAfter != 7*time.Second {
		t.Errorf("RetryAfter = %v, want 7s", hs.RetryAfter)
	}
}

// --- IsRetryable -----------------------------------------------------------

func TestIsRetryable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"wrapped canceled", fmt.Errorf("wrap: %w", context.Canceled), false},
		{"408", statusErr(http.StatusRequestTimeout), true},
		{"429", statusErr(http.StatusTooManyRequests), true},
		{"500", statusErr(http.StatusInternalServerError), true},
		{"502", statusErr(http.StatusBadGateway), true},
		{"503", statusErr(http.StatusServiceUnavailable), true},
		{"504", statusErr(http.StatusGatewayTimeout), true},
		{"400", statusErr(http.StatusBadRequest), false},
		{"401", statusErr(http.StatusUnauthorized), false},
		{"403", statusErr(http.StatusForbidden), false},
		{"404", statusErr(http.StatusNotFound), false},
		{"422", statusErr(http.StatusUnprocessableEntity), false},
		{"wrapped 503", fmt.Errorf("stream: %w", statusErr(http.StatusServiceUnavailable)), true},
		{"net timeout", testTimeoutError{}, true},
		{"wrapped net timeout", fmt.Errorf("request failed: %w", testTimeoutError{}), true},
		{"unexpected eof", io.ErrUnexpectedEOF, true},
		{"eof", io.EOF, true},
		{"plain", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsRetryable(tc.err); got != tc.want {
				t.Errorf("IsRetryable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// --- policy ----------------------------------------------------------------

func TestRetryPolicyDefaults(t *testing.T) {
	p := RetryPolicy{}.withDefaults()
	// Per the field contract, zero explicitly disables retries; a negative
	// value selects the default.
	if p.MaxRetries != 0 {
		t.Errorf("MaxRetries = %d, want 0 (zero disables retries)", p.MaxRetries)
	}
	if p.InitialBackoff != defaultInitialBackoff {
		t.Errorf("InitialBackoff = %v, want %v", p.InitialBackoff, defaultInitialBackoff)
	}
	if p.MaxBackoff != defaultMaxBackoff {
		t.Errorf("MaxBackoff = %v, want %v", p.MaxBackoff, defaultMaxBackoff)
	}
	if p.Sleep == nil || p.Jitter == nil {
		t.Error("Sleep/Jitter hooks not defaulted")
	}

	if got := (RetryPolicy{MaxRetries: -1}).withDefaults().MaxRetries; got != defaultMaxRetries {
		t.Errorf("negative MaxRetries = %d, want default %d", got, defaultMaxRetries)
	}
	if got := (RetryPolicy{MaxRetries: 0}).withDefaults().MaxRetries; got != 0 {
		t.Errorf("zero MaxRetries = %d, want 0 (disabled)", got)
	}
}

func TestRetryDelayCapping(t *testing.T) {
	p := NewResilientProvider(ResilientConfig{Policy: RetryPolicy{
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     250 * time.Millisecond,
		Jitter:         noJitter,
	}})

	cases := []struct {
		retry int
		err   error
		want  time.Duration
	}{
		{1, nil, 100 * time.Millisecond},
		{2, nil, 200 * time.Millisecond},
		{3, nil, 250 * time.Millisecond}, // capped
		{10, nil, 250 * time.Millisecond},
		// A Retry-After larger than the computed backoff wins while it fits
		// within MaxBackoff.
		{1, &HTTPStatusError{StatusCode: 429, RetryAfter: 240 * time.Millisecond}, 240 * time.Millisecond},
		// Beyond MaxBackoff the server's own pacing still wins: re-hammering
		// an overloaded endpoint because of a client-side cap is worse than
		// waiting.
		{1, &HTTPStatusError{StatusCode: 429, RetryAfter: time.Second}, time.Second},
		// But a runaway Retry-After is capped at 600s.
		{1, &HTTPStatusError{StatusCode: 429, RetryAfter: time.Hour}, maxRetryAfter},
	}
	for _, tc := range cases {
		if got := p.retryDelay(tc.retry, tc.err); got != tc.want {
			t.Errorf("retryDelay(%d, %v) = %v, want %v", tc.retry, tc.err, got, tc.want)
		}
	}
}

func TestJitter25Bounds(t *testing.T) {
	base := time.Second
	for i := 0; i < 100; i++ {
		got := jitter25(base)
		if got < 750*time.Millisecond || got > 1250*time.Millisecond {
			t.Fatalf("jitter25(1s) = %v, want within [750ms, 1.25s]", got)
		}
	}
	if got := jitter25(0); got != 0 {
		t.Errorf("jitter25(0) = %v, want 0", got)
	}
}

func TestSleepContext(t *testing.T) {
	if err := sleepContext(context.Background(), 0); err != nil {
		t.Errorf("zero sleep = %v, want nil", err)
	}
	if err := sleepContext(context.Background(), time.Millisecond); err != nil {
		t.Errorf("short sleep = %v, want nil", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepContext(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled sleep = %v, want context.Canceled", err)
	}
}

// --- ResilientProvider -----------------------------------------------------

func TestResilientProviderNameAndValidation(t *testing.T) {
	primary := NewOpenAIProvider(ProviderConfig{})
	p := NewResilientProvider(ResilientConfig{Primary: primary})
	if got := p.Name(); got != "openai" {
		t.Errorf("Name() = %q, want openai", got)
	}

	if _, err := NewResilientProvider(ResilientConfig{}).Stream(context.Background(), ChatRequest{}); err == nil {
		t.Error("Stream without primary returned nil error")
	}
	if got := NewResilientProvider(ResilientConfig{}).Name(); got != "resilient" {
		t.Errorf("Name() without primary = %q, want resilient", got)
	}
}

func TestResilientRetriesOnRetryAfterHeader(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		sw := newSSEWriter(w)
		sw.data(`{"choices":[{"index":0,"delta":{"content":"recovered"}}]}`)
		sw.data("[DONE]")
	}))
	defer srv.Close()

	var delays []time.Duration
	p := NewResilientProvider(ResilientConfig{
		Primary: NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL}),
		Policy: RetryPolicy{
			MaxRetries:     3,
			InitialBackoff: 100 * time.Millisecond,
			MaxBackoff:     30 * time.Second,
			Sleep: func(_ context.Context, d time.Duration) error {
				delays = append(delays, d)
				return nil
			},
			Jitter: noJitter,
		},
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "recovered" {
		t.Errorf("Content = %q, want recovered", resp.Content)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("requests = %d, want 2", got)
	}
	if len(delays) != 1 || delays[0] != 2*time.Second {
		t.Fatalf("delays = %v, want [2s] (server Retry-After honored)", delays)
	}
}

func TestResilientExponentialBackoffOn503(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, "busy")
			return
		}
		sw := newSSEWriter(w)
		sw.data(`{"choices":[{"index":0,"delta":{"content":"ok"}}]}`)
		sw.data("[DONE]")
	}))
	defer srv.Close()

	var (
		delays   []time.Duration
		attempts []int
	)
	p := NewResilientProvider(ResilientConfig{
		Primary: NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL}),
		Policy: RetryPolicy{
			MaxRetries:     3,
			InitialBackoff: 100 * time.Millisecond,
			MaxBackoff:     10 * time.Second,
			Sleep: func(_ context.Context, d time.Duration) error {
				delays = append(delays, d)
				return nil
			},
			Jitter: noJitter,
		},
		OnRetry: func(attempt int, err error, delay time.Duration) {
			attempts = append(attempts, attempt)
		},
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "ok" {
		t.Errorf("Content = %q, want ok", resp.Content)
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("requests = %d, want 3", got)
	}
	if want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}; len(delays) != 2 || delays[0] != want[0] || delays[1] != want[1] {
		t.Errorf("delays = %v, want %v", delays, want)
	}
	if len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 2 {
		t.Errorf("OnRetry attempts = %v, want [1 2]", attempts)
	}
}

func TestResilientRetriesStreamErrorBeforeOutput(t *testing.T) {
	var primary *fakeProvider
	primary = newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		if primary.calls.Load() == 1 {
			// Transient failure before any output: safe to retry.
			return eventStream(StreamEvent{Type: EventError, Err: io.ErrUnexpectedEOF}), nil
		}
		return textStream("recovered"), nil
	})

	p := NewResilientProvider(ResilientConfig{
		Primary: primary,
		Policy: RetryPolicy{
			MaxRetries:     2,
			InitialBackoff: time.Millisecond,
			Sleep:          noSleep,
			Jitter:         noJitter,
		},
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "recovered" {
		t.Errorf("Content = %q, want recovered", resp.Content)
	}
	if got := primary.calls.Load(); got != 2 {
		t.Errorf("primary calls = %d, want 2", got)
	}
}

func TestResilientNoRetryOnClientError(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(code)
				io.WriteString(w, "nope")
			}))
			defer srv.Close()

			var retries int
			p := NewResilientProvider(ResilientConfig{
				Primary: NewOpenAIProvider(ProviderConfig{BaseURL: srv.URL}),
				Policy: RetryPolicy{
					MaxRetries:     3,
					InitialBackoff: time.Millisecond,
					Sleep:          noSleep,
					Jitter:         noJitter,
				},
				OnRetry: func(int, error, time.Duration) { retries++ },
			})

			_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
			var hs *HTTPStatusError
			if !errors.As(err, &hs) || hs.StatusCode != code {
				t.Fatalf("error = %v, want HTTP %d", err, code)
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("requests = %d, want 1 (no retry)", got)
			}
			if retries != 0 {
				t.Errorf("OnRetry fired %d times, want 0", retries)
			}
		})
	}
}

func TestResilientFallsBackAfterExhaustedRetries(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusServiceUnavailable)
	})
	fallback := newFakeProvider("fallback", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("from fallback"), nil
	})

	var (
		onFallbackCalls int
		onFallbackErr   error
		fbProvider      string
		fbModel         string
	)
	p := NewResilientProvider(ResilientConfig{
		Primary:       primary,
		Fallback:      fallback,
		FallbackModel: "backup-model",
		Policy: RetryPolicy{
			MaxRetries:     2,
			InitialBackoff: time.Millisecond,
			Sleep:          noSleep,
			Jitter:         noJitter,
		},
		OnFallback: func(primaryErr error, fallbackProvider, fallbackModel string) {
			onFallbackCalls++
			onFallbackErr = primaryErr
			fbProvider = fallbackProvider
			fbModel = fallbackModel
		},
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "primary-model"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "from fallback" {
		t.Errorf("Content = %q, want %q", resp.Content, "from fallback")
	}
	if got := primary.calls.Load(); got != 3 {
		t.Errorf("primary calls = %d, want 3 (initial + 2 retries)", got)
	}
	if got := fallback.calls.Load(); got != 1 {
		t.Errorf("fallback calls = %d, want 1", got)
	}
	if got := fallback.lastModel(); got != "backup-model" {
		t.Errorf("fallback model = %q, want backup-model", got)
	}
	if onFallbackCalls != 1 {
		t.Errorf("OnFallback fired %d times, want 1", onFallbackCalls)
	}
	if fbProvider != "fallback" || fbModel != "backup-model" {
		t.Errorf("OnFallback args = (%q, %q), want (fallback, backup-model)", fbProvider, fbModel)
	}
	var hs *HTTPStatusError
	if !errors.As(onFallbackErr, &hs) || hs.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("OnFallback primaryErr = %v, want 503 HTTPStatusError", onFallbackErr)
	}
}

// A deterministic client rejection must surface as-is: routing it to the
// backup provider hides the real error (audit #19).
func TestResilientDoesNotFallBackOnClientError(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound} {
		primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
			return nil, statusErr(code)
		})
		fallback := newFakeProvider("fallback", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
			return textStream("fb"), nil
		})
		onFallback := 0
		p := NewResilientProvider(ResilientConfig{
			Primary:  primary,
			Fallback: fallback,
			Policy: RetryPolicy{
				MaxRetries:     3,
				InitialBackoff: time.Millisecond,
				Sleep:          noSleep,
				Jitter:         noJitter,
			},
			OnFallback: func(error, string, string) { onFallback++ },
		})

		_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
		var hs *HTTPStatusError
		if !errors.As(err, &hs) || hs.StatusCode != code {
			t.Fatalf("http %d: error = %v, want the primary rejection surfaced", code, err)
		}
		if got := primary.calls.Load(); got != 1 {
			t.Errorf("http %d: primary calls = %d, want 1 (not retried)", code, got)
		}
		if got := fallback.calls.Load(); got != 0 {
			t.Errorf("http %d: fallback calls = %d, want 0", code, got)
		}
		if onFallback != 0 {
			t.Errorf("http %d: OnFallback fired %d times, want 0", code, onFallback)
		}
	}
}

// 529 is the non-standard overload status: retried like 503, and eligible for
// the fallback provider.
func TestResilientRetriesAndFallsBackOn529(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(StatusOverloaded)
	})
	fallback := newFakeProvider("fallback", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("from fallback"), nil
	})
	var retries int
	p := NewResilientProvider(ResilientConfig{
		Primary:  primary,
		Fallback: fallback,
		Policy: RetryPolicy{
			MaxRetries:     1,
			InitialBackoff: time.Millisecond,
			Sleep:          noSleep,
			Jitter:         noJitter,
		},
		OnRetry: func(int, error, time.Duration) { retries++ },
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "from fallback" {
		t.Fatalf("Content = %q", resp.Content)
	}
	if retries != 1 {
		t.Errorf("retries = %d, want 1", retries)
	}
	if got := fallback.calls.Load(); got != 1 {
		t.Errorf("fallback calls = %d, want 1", got)
	}
}

// In-band stream errors are classified: an overloaded event is retried,
// while invalid-request events surface immediately.
func TestResilientClassifiesInBandStreamErrors(t *testing.T) {
	overloaded := &StreamAPIError{Provider: "anthropic", Type: "overloaded_error", Message: "Overloaded"}
	if !IsRetryable(overloaded) {
		t.Fatal("overloaded stream error not retryable")
	}
	if IsRetryable(&StreamAPIError{Provider: "anthropic", Type: "invalid_request_error", Message: "bad"}) {
		t.Fatal("invalid_request stream error treated as retryable")
	}
	if IsRetryable(&StreamAPIError{Provider: "gemini", Type: "INVALID_ARGUMENT", Message: "bad"}) {
		t.Fatal("INVALID_ARGUMENT stream error treated as retryable")
	}

	var primary *fakeProvider
	primary = newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		if primary.calls.Load() == 1 {
			return eventStream(StreamEvent{Type: EventError, Err: overloaded}), nil
		}
		return textStream("recovered"), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Primary: primary,
		Policy: RetryPolicy{
			MaxRetries:     2,
			InitialBackoff: time.Millisecond,
			Sleep:          noSleep,
			Jitter:         noJitter,
		},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "recovered" {
		t.Fatalf("Content = %q", resp.Content)
	}
}

// A failing backup endpoint enters a cooldown instead of being paid on every
// primary failure.
func TestResilientFallbackCooldown(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusServiceUnavailable)
	})
	fallback := newFakeProvider("fallback", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusInternalServerError)
	})
	p := NewResilientProvider(ResilientConfig{
		Primary:  primary,
		Fallback: fallback,
		Policy: RetryPolicy{
			MaxRetries:     0, // one primary attempt per call keeps the counts clear
			InitialBackoff: time.Millisecond,
			Sleep:          noSleep,
			Jitter:         noJitter,
		},
	})

	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("first Collect succeeded despite failing primary and fallback")
	}
	if got := fallback.calls.Load(); got != 1 {
		t.Fatalf("fallback calls = %d, want 1", got)
	}
	// The second call must skip the cooling-down fallback and surface the
	// primary error alone.
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err == nil {
		t.Fatal("second Collect succeeded")
	}
	if got := fallback.calls.Load(); got != 1 {
		t.Fatalf("fallback calls during cooldown = %d, want 1", got)
	}
	var hs *HTTPStatusError
	if !errors.As(err, &hs) || hs.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("error = %v, want the primary 503 surfaced", err)
	}
}

// A successful fallback clears the cooldown and resets the failure count.
func TestResilientFallbackCooldownResetOnSuccess(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusServiceUnavailable)
	})
	fallback := newFakeProvider("fallback", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("fb"), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Primary:  primary,
		Fallback: fallback,
		Policy: RetryPolicy{
			MaxRetries:     0,
			InitialBackoff: time.Millisecond,
			Sleep:          noSleep,
			Jitter:         noJitter,
		},
	})
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	states := p.targetStates()
	if len(states) != 1 {
		t.Fatalf("fallback target states = %+v", states)
	}
	if fails, blocked := states[0].fails, states[0].blockedUntil; fails != 0 || !blocked.IsZero() {
		t.Fatalf("success left fallback cooldown state: fails=%d blocked=%v", fails, blocked)
	}
}

func TestResilientPrimarySuccessSkipsFallback(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("ok"), nil
	})
	fallback := newFakeProvider("fallback", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("fb"), nil
	})

	fallbackFired := false
	p := NewResilientProvider(ResilientConfig{
		Primary:  primary,
		Fallback: fallback,
		OnFallback: func(error, string, string) {
			fallbackFired = true
		},
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "ok" {
		t.Errorf("Content = %q, want ok", resp.Content)
	}
	if fallbackFired || fallback.calls.Load() != 0 {
		t.Errorf("fallback used on a successful primary (fired=%v calls=%d)", fallbackFired, fallback.calls.Load())
	}
}

func TestResilientMidStreamErrorNotRetried(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return eventStream(
			StreamEvent{Type: EventTextDelta, Text: "partial"},
			StreamEvent{Type: EventError, Err: io.ErrUnexpectedEOF},
			StreamEvent{Type: EventTextDelta, Text: "DUP"},
		), nil
	})

	var retries int
	p := NewResilientProvider(ResilientConfig{
		Primary: primary,
		Policy: RetryPolicy{
			MaxRetries:     3,
			InitialBackoff: time.Millisecond,
			Sleep:          noSleep,
			Jitter:         noJitter,
		},
		OnRetry: func(int, error, time.Duration) { retries++ },
	})

	var text string
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, func(ev StreamEvent) {
		if ev.Type == EventTextDelta {
			text += ev.Text
		}
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Collect error = %v, want io.ErrUnexpectedEOF", err)
	}
	if text != "partial" {
		t.Errorf("streamed text = %q, want %q (no duplicate output)", text, "partial")
	}
	if got := primary.calls.Load(); got != 1 {
		t.Errorf("primary calls = %d, want 1 (no mid-stream retry)", got)
	}
	if retries != 0 {
		t.Errorf("OnRetry fired %d times, want 0", retries)
	}
}

func TestResilientContextCancelDuringBackoff(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusServiceUnavailable)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := time.Now()
	p := NewResilientProvider(ResilientConfig{
		Primary: primary,
		Policy: RetryPolicy{
			MaxRetries:     3,
			InitialBackoff: time.Second,
			MaxBackoff:     time.Minute,
			Jitter:         noJitter,
			Sleep: func(ctx context.Context, _ time.Duration) error {
				cancel() // cancellation arriving while the retry waits
				<-ctx.Done()
				return ctx.Err()
			},
		},
	})

	_, err := Collect(ctx, p, ChatRequest{Model: "m"}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Collect error = %v, want context.Canceled", err)
	}
	if got := primary.calls.Load(); got != 1 {
		t.Errorf("primary calls = %d, want 1", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Collect took %v after cancellation, want it to abort immediately", elapsed)
	}
}

// TestResilientProviderAttributesServedUsage pins that a stream served by the
// fallback stamps the usage with the fallback's provider and model. The token
// encoding follows the serving adapter (Anthropic reports input_tokens
// exclusive of cache reads), so pricing must use the stamp: a custom
// OpenAI-schema primary falling back to Anthropic would otherwise subtract
// cache reads from an input total that never contained them.
func TestResilientProviderAttributesServedUsage(t *testing.T) {
	primary := newFakeProvider("custom", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusBadGateway)
	})
	fallbackUsage := Usage{InputTokens: 800, CacheReadTokens: 300, OutputTokens: 50}
	fallback := newFakeProvider("anthropic", func(_ context.Context, _ ChatRequest) (<-chan StreamEvent, error) {
		return eventStream(
			StreamEvent{Type: EventUsage, Usage: &fallbackUsage},
			StreamEvent{Type: EventDone, FinishReason: "stop"},
		), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Primary:       primary,
		Fallback:      fallback,
		FallbackModel: "claude-sonnet-4-5",
		Policy:        RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "gpt-4o"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Usage.Provider != "anthropic" || resp.Usage.Model != "claude-sonnet-4-5" {
		t.Fatalf("served usage attribution = %q/%q, want anthropic/claude-sonnet-4-5",
			resp.Usage.Provider, resp.Usage.Model)
	}
	provider, model := resp.Usage.Serving("custom", "gpt-4o")
	if provider != "anthropic" || model != "claude-sonnet-4-5" {
		t.Fatalf("Serving() = %q/%q, want the fallback attribution", provider, model)
	}
	// cache reads bill on top of the exclusive input total, not out of it.
	want := (800*3.0 + 300*0.3 + 50*15.0) / 1_000_000
	if got := EstimateCostUSD(provider, model, resp.Usage, nil); got != want {
		t.Fatalf("estimated cost = %v, want %v (exclusive Anthropic billing)", got, want)
	}
}

// TestResilientProviderAttributesPrimaryUsage pins that the primary path is
// stamped too, so a session resumed with stale provider names still prices by
// the adapter that actually ran.
func TestResilientProviderAttributesPrimaryUsage(t *testing.T) {
	primaryUsage := Usage{InputTokens: 1000, CacheReadTokens: 400}
	primary := newFakeProvider("openai", func(_ context.Context, _ ChatRequest) (<-chan StreamEvent, error) {
		return eventStream(
			StreamEvent{Type: EventUsage, Usage: &primaryUsage},
			StreamEvent{Type: EventDone, FinishReason: "stop"},
		), nil
	})
	p := NewResilientProvider(ResilientConfig{Primary: primary, Policy: RetryPolicy{MaxRetries: 0}})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "gpt-4o"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Usage.Provider != "openai" || resp.Usage.Model != "gpt-4o" {
		t.Fatalf("primary usage attribution = %q/%q, want openai/gpt-4o",
			resp.Usage.Provider, resp.Usage.Model)
	}
}
