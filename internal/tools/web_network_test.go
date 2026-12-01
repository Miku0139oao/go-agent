package tools

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestWebSearchDuckDuckGoAnomalyIsError pins the reported DDG failure mode:
// HTTP 202 with a challenge page must be an error, never "No results found."
func TestWebSearchDuckDuckGoAnomalyIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `<html><body>anomaly detected</body></html>`)
	}))
	defer srv.Close()

	tool := &WebSearchTool{
		Backend: SearchBackendDuckDuckGo, HTTPClient: srv.Client(), DuckDuckGoEndpoint: srv.URL,
		MaxAttempts: 1,
	}
	_, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"query": `"quoted phrase"`}))
	if err == nil {
		t.Fatal("HTTP 202 anomaly was treated as success")
	}
	if !errors.Is(err, errAntiBotPage) {
		t.Fatalf("error = %v, want anti-bot page", err)
	}
}

// TestWebSearchDuckDuckGoAnomaly200 covers the same challenge page served with
// HTTP 200 but no result nodes.
func TestWebSearchDuckDuckGoAnomaly200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<html><body><div>Something anomalous happened</div></body></html>`)
	}))
	defer srv.Close()

	tool := &WebSearchTool{
		Backend: SearchBackendDuckDuckGo, HTTPClient: srv.Client(), DuckDuckGoEndpoint: srv.URL,
		MaxAttempts: 1,
	}
	if _, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"query": "x"})); !errors.Is(err, errAntiBotPage) {
		t.Fatalf("error = %v, want anti-bot page", err)
	}
}

// TestWebSearchRetriesTransientStatuses verifies 429/5xx are retried and then
// succeed.
func TestWebSearchRetriesTransientStatuses(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, "slow down")
			return
		}
		io.WriteString(w, `{"results":[{"title":"Recovered","url":"https://r.example","content":"ok"}]}`)
	}))
	defer srv.Close()
	t.Setenv("TAVILY_API_KEY", "k")

	var slept []time.Duration
	tool := &WebSearchTool{
		Backend: SearchBackendTavily, HTTPClient: srv.Client(), TavilyEndpoint: srv.URL,
		RetrySleep: func(d time.Duration) { slept = append(slept, d) },
	}
	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"query": "x"}))
	if err != nil {
		t.Fatalf("search after retries: %v", err)
	}
	if !strings.Contains(out, "Recovered") {
		t.Fatalf("output = %q", out)
	}
	if len(slept) != 2 || slept[0] != 200*time.Millisecond || slept[1] != 600*time.Millisecond {
		t.Fatalf("backoff = %v, want [200ms 600ms]", slept)
	}
}

// TestWebSearchNonTransientStatusIsNotRetried keeps 4xx (bad key) failures
// fast.
func TestWebSearchNonTransientStatusIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "bad key")
	}))
	defer srv.Close()
	t.Setenv("TAVILY_API_KEY", "k")

	tool := &WebSearchTool{Backend: SearchBackendTavily, HTTPClient: srv.Client(), TavilyEndpoint: srv.URL}
	if _, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"query": "x"})); err == nil {
		t.Fatal("expected an error")
	}
	if calls.Load() != 1 {
		t.Fatalf("401 was retried (%d calls)", calls.Load())
	}
}

// TestWebSearchAutoFallsBackAcrossBackends pins the cross-backend fallback: a
// failing keyed backend with auto mode falls through to the next.
func TestWebSearchAutoFallsBackAcrossBackends(t *testing.T) {
	t.Setenv("TAVILY_API_KEY", "k")
	t.Setenv("BRAVE_API_KEY", "k")
	tavily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "down")
	}))
	defer tavily.Close()
	brave := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"web":{"results":[{"title":"From Brave","url":"https://b.example","description":"ok"}]}}`)
	}))
	defer brave.Close()

	tool := &WebSearchTool{
		Backend: SearchBackendAuto, HTTPClient: tavily.Client(),
		TavilyEndpoint: tavily.URL, BraveEndpoint: brave.URL,
		RetrySleep: func(time.Duration) {},
	}
	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"query": "x"}))
	if err != nil {
		t.Fatalf("auto fallback failed: %v", err)
	}
	if !strings.Contains(out, "From Brave") {
		t.Fatalf("auto did not fall back to brave: %q", out)
	}
}

// TestWebSearchReportsBackendForEmptyResults keeps genuine empty results
// distinguishable from failures.
func TestWebSearchReportsBackendForEmptyResults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<html><body><p>nothing here</p></body></html>`)
	}))
	defer srv.Close()

	tool := &WebSearchTool{
		Backend: SearchBackendDuckDuckGo, HTTPClient: srv.Client(), DuckDuckGoEndpoint: srv.URL,
	}
	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"query": "x"}))
	if err != nil {
		t.Fatalf("empty result set must not error: %v", err)
	}
	if !strings.Contains(out, "No results found") || !strings.Contains(out, "duckduckgo") {
		t.Fatalf("output = %q", out)
	}
}

// TestWebSearchSendsAcceptLanguage pins the locale hint that improves DDG
// results for Chinese queries.
func TestWebSearchSendsAcceptLanguage(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Accept-Language")
		io.WriteString(w, `<a class="result__a" href="https://e.example">E</a>`)
	}))
	defer srv.Close()

	tool := &WebSearchTool{Backend: SearchBackendDuckDuckGo, HTTPClient: srv.Client(), DuckDuckGoEndpoint: srv.URL}
	if _, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"query": "歌詞"})); err != nil {
		t.Fatalf("search: %v", err)
	}
	if !strings.Contains(got, "zh-TW") {
		t.Fatalf("Accept-Language = %q", got)
	}
}

// TestWebExtractCachesRepeatedURLs covers the per-URL cache.
func TestWebExtractCachesRepeatedURLs(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<html><body><p>cached page</p></body></html>`)
	}))
	defer srv.Close()

	now := time.Unix(1_700_000_000, 0)
	tool := &WebExtractTool{
		HTTPClient: srv.Client(), AllowPrivateForTest: true,
		CacheTTL: 5 * time.Minute, Now: func() time.Time { return now },
	}
	args := mustJSON(t, map[string]any{"url": srv.URL})
	for i := 0; i < 2; i++ {
		out, err := tool.Execute(context.Background(), args)
		if err != nil {
			t.Fatalf("extract %d: %v", i, err)
		}
		if !strings.Contains(out, "cached page") {
			t.Fatalf("extract %d output = %q", i, out)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("server hit %d times, want 1", calls.Load())
	}

	// After the TTL, the page is fetched again.
	now = now.Add(6 * time.Minute)
	if _, err := tool.Execute(context.Background(), args); err != nil {
		t.Fatalf("extract after expiry: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("server hit %d times after expiry, want 2", calls.Load())
	}
}

// TestSafeDialContextDialsValidatedIP pins the DNS-rebinding fix: the dialer
// resolves once, validates the addresses, and dials the validated IP rather
// than the hostname (which net.Dialer would resolve a second time).
func TestSafeDialContextDialsValidatedIP(t *testing.T) {
	originalLookup := lookupIPAddrs
	originalDial := dialValidatedIP
	t.Cleanup(func() {
		lookupIPAddrs = originalLookup
		dialValidatedIP = originalDial
	})

	var dialed []string
	dialValidatedIP = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, errors.New("dial stub")
	}

	lookupIPAddrs = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	}
	_, _ = safeDialContext(false)(context.Background(), "tcp", "rebind.example:443")
	if len(dialed) != 1 || dialed[0] != "93.184.216.34:443" {
		t.Fatalf("dialed %v, want the validated IP", dialed)
	}

	// A rebound (private) answer is refused before any dial.
	dialed = nil
	lookupIPAddrs = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	if _, err := safeDialContext(false)(context.Background(), "tcp", "rebind.example:443"); err == nil {
		t.Fatal("private address was dialed")
	}
	if len(dialed) != 0 {
		t.Fatalf("dialed %v despite a blocked address", dialed)
	}

	// allowPrivate bypasses the check but keeps the original address.
	allowed := safeDialContext(true)
	_, _ = allowed(context.Background(), "tcp", "127.0.0.1:8080")
	if len(dialed) != 1 || dialed[0] != "127.0.0.1:8080" {
		t.Fatalf("allowPrivate dialed %v", dialed)
	}
}
