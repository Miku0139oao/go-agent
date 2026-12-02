package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// ---------------------------------------------------------------------------
// web_search
// ---------------------------------------------------------------------------

// WebSearch backends.
const (
	SearchBackendAuto       = "auto"
	SearchBackendTavily     = "tavily"
	SearchBackendBrave      = "brave"
	SearchBackendDuckDuckGo = "duckduckgo"
)

// DefaultWebSearchEndpoint values; override on the tool for testing.
const (
	defaultTavilyEndpoint     = "https://api.tavily.com/search"
	defaultBraveEndpoint      = "https://api.search.brave.com/res/v1/web/search"
	defaultDuckDuckGoEndpoint = "https://html.duckduckgo.com/html/"
)

// SearchResult is one web search hit.
type SearchResult struct {
	Title   string
	URL     string
	Snippet string
}

// WebSearchTool searches the web through Tavily, Brave, or DuckDuckGo.
type WebSearchTool struct {
	// Backend is one of "auto", "tavily", "brave", "duckduckgo".
	Backend string
	// Env resolves TAVILY_API_KEY/BRAVE_API_KEY for this runtime (process
	// first, then the home's .env). Nil means the process environment.
	Env EnvResolver
	// HTTPClient is used for all requests. Defaults to a 20s-timeout client.
	HTTPClient *http.Client
	// Endpoint overrides (mainly for tests).
	TavilyEndpoint     string
	BraveEndpoint      string
	DuckDuckGoEndpoint string
	// MaxAttempts caps attempts per backend, including the first (default 3).
	// Zero or negative selects the default; 1 disables retries.
	MaxAttempts int
	// RetryBaseDelay is the first backoff step (default 200ms; grows 200ms,
	// 600ms, ...). Tests set it to zero to run instantly.
	RetryBaseDelay time.Duration
	// RetrySleep is injectable for tests; nil means time.Sleep.
	RetrySleep func(time.Duration)
}

// defaultWebSearchAttempts is the retry budget for transient search failures.
const defaultWebSearchAttempts = 3

// errAntiBotPage reports a search backend answering with a challenge page
// (DuckDuckGo's HTTP 202 anomaly page) instead of results. It is retried like
// a 429/5xx and is never reported as "no results".
var errAntiBotPage = errors.New("web_search: duckduckgo returned an anti-bot page; retry later or set TAVILY_API_KEY/BRAVE_API_KEY")

// NewWebSearchTool creates a search tool with backend "auto".
func NewWebSearchTool() *WebSearchTool {
	return &WebSearchTool{Backend: SearchBackendAuto}
}

// Name implements Tool.
func (t *WebSearchTool) Name() string { return "web_search" }

// Description implements Tool.
func (t *WebSearchTool) Description() string {
	return "Search the web and return titles, URLs and snippets. " +
		"Uses Tavily when TAVILY_API_KEY is set, else Brave when BRAVE_API_KEY is set, else the DuckDuckGo HTML endpoint (no key required)."
}

// ParametersSchema implements Tool.
func (t *WebSearchTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":       map[string]any{"type": "string", "description": "Search query."},
			"max_results": map[string]any{"type": "integer", "description": "Number of results (default 5, max 10)."},
		},
		"required":             []string{"query"},
		"additionalProperties": false,
	}
}

// IsReadOnly implements ReadOnlyTool.
func (t *WebSearchTool) IsReadOnly() bool { return true }

type webSearchArgs struct {
	Query      string `json:"query"`
	MaxResults int    `json:"max_results"`
}

// Execute implements Tool.
func (t *WebSearchTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args webSearchArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("web_search: invalid arguments: %w", err)
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", errors.New("web_search: query is required")
	}
	maxResults := args.MaxResults
	if maxResults <= 0 {
		maxResults = 5
	}
	if maxResults > 10 {
		maxResults = 10
	}

	results, backendName, err := t.search(ctx, query, maxResults)
	if err != nil {
		return "", err
	}
	if len(results) == 0 {
		return fmt.Sprintf("No results found (backend: %s).", backendName), nil
	}
	if len(results) > maxResults {
		results = results[:maxResults]
	}
	var b strings.Builder
	for i, r := range results {
		fmt.Fprintf(&b, "%d. %s\n", i+1, strings.TrimSpace(r.Title))
		if r.URL != "" {
			fmt.Fprintf(&b, "   %s\n", r.URL)
		}
		if s := strings.TrimSpace(r.Snippet); s != "" {
			fmt.Fprintf(&b, "   %s\n", strings.Join(strings.Fields(s), " "))
		}
	}
	return b.String(), nil
}

// search runs the configured backend with retries. In "auto" mode an explicit
// backend failure falls back to the remaining keyed backends in preference
// order (Tavily, Brave, DuckDuckGo), so one flaky provider does not take
// search down.
func (t *WebSearchTool) search(ctx context.Context, query string, maxResults int) ([]SearchResult, string, error) {
	configured := strings.ToLower(strings.TrimSpace(t.Backend))
	auto := configured == "" || configured == SearchBackendAuto
	backend := t.resolveBackend()
	order := []string{backend}
	if auto {
		order = []string{SearchBackendTavily, SearchBackendBrave, SearchBackendDuckDuckGo}
	}
	var errs []error
	for _, name := range order {
		if auto && !t.backendConfigured(name) {
			continue
		}
		results, err := t.searchBackendWithRetry(ctx, name, query, maxResults)
		if err == nil {
			return results, name, nil
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	if !auto {
		return nil, backend, errs[0]
	}
	return nil, backend, errors.Join(errs...)
}

// backendConfigured reports whether a named backend can run with the runtime's
// environment (keys present).
func (t *WebSearchTool) backendConfigured(name string) bool {
	switch name {
	case SearchBackendTavily:
		return envGet(t.Env, "TAVILY_API_KEY") != ""
	case SearchBackendBrave:
		return envGet(t.Env, "BRAVE_API_KEY") != ""
	case SearchBackendDuckDuckGo:
		return true
	default:
		return false
	}
}

func (t *WebSearchTool) searchBackend(ctx context.Context, name, query string, maxResults int) ([]SearchResult, error) {
	switch name {
	case SearchBackendTavily:
		return t.searchTavily(ctx, query, maxResults)
	case SearchBackendBrave:
		return t.searchBrave(ctx, query, maxResults)
	case SearchBackendDuckDuckGo:
		return t.searchDuckDuckGo(ctx, query, maxResults)
	default:
		return nil, fmt.Errorf("web_search: unknown backend %q", name)
	}
}

// searchBackendWithRetry retries transient failures (429, 5xx, the DDG
// anti-bot page) with 200ms/600ms/... backoff. Other errors (bad key, 4xx)
// are returned immediately.
func (t *WebSearchTool) searchBackendWithRetry(ctx context.Context, name, query string, maxResults int) ([]SearchResult, error) {
	attempts := t.MaxAttempts
	if attempts <= 0 {
		attempts = defaultWebSearchAttempts
	}
	base := t.RetryBaseDelay
	if base == 0 {
		base = 200 * time.Millisecond
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			delay := base * time.Duration(1+2*(attempt-1))
			if t.RetrySleep != nil {
				t.RetrySleep(delay)
			} else {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(delay):
				}
			}
		}
		results, err := t.searchBackend(ctx, name, query, maxResults)
		if err == nil {
			return results, nil
		}
		lastErr = err
		if !isTransientSearchError(err) || ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// isTransientSearchError reports whether a backend failure is worth retrying.
func isTransientSearchError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errAntiBotPage) {
		return true
	}
	var transient *transientHTTPError
	if errors.As(err, &transient) {
		return true
	}
	return false
}

// transientHTTPError marks a retryable backend HTTP status.
type transientHTTPError struct {
	backend string
	status  int
	body    string
}

func (e *transientHTTPError) Error() string {
	return fmt.Sprintf("web_search: %s returned HTTP %d: %s", e.backend, e.status, e.body)
}

func httpStatusError(backend string, status int, body string) error {
	err := &transientHTTPError{backend: backend, status: status, body: body}
	if status == http.StatusTooManyRequests || status >= 500 || status == http.StatusAccepted {
		return err
	}
	// A non-transient status is reported verbatim but never retried.
	return fmt.Errorf("web_search: %s returned HTTP %d: %s", backend, status, body)
}

func (t *WebSearchTool) resolveBackend() string {
	backend := strings.ToLower(strings.TrimSpace(t.Backend))
	switch backend {
	case "", SearchBackendAuto:
		if envGet(t.Env, "TAVILY_API_KEY") != "" {
			return SearchBackendTavily
		}
		if envGet(t.Env, "BRAVE_API_KEY") != "" {
			return SearchBackendBrave
		}
		return SearchBackendDuckDuckGo
	case SearchBackendTavily, SearchBackendBrave, SearchBackendDuckDuckGo:
		return backend
	default:
		return backend
	}
}

func (t *WebSearchTool) client() *http.Client {
	if t.HTTPClient != nil {
		return t.HTTPClient
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func (t *WebSearchTool) endpoint(configured, fallback string) string {
	if configured != "" {
		return configured
	}
	return fallback
}

func (t *WebSearchTool) searchTavily(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	apiKey := envGet(t.Env, "TAVILY_API_KEY")
	if apiKey == "" {
		return nil, errors.New("web_search: TAVILY_API_KEY is not set")
	}
	body, err := json.Marshal(map[string]any{
		"api_key":     apiKey,
		"query":       query,
		"max_results": maxResults,
	})
	if err != nil {
		return nil, fmt.Errorf("web_search: encode request: %w", err)
	}
	endpoint := t.endpoint(t.TavilyEndpoint, defaultTavilyEndpoint)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("web_search: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := t.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("web_search: tavily request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, httpStatusError("tavily", resp.StatusCode, readErrBody(resp.Body))
	}
	var payload struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("web_search: decode tavily response: %w", err)
	}
	out := make([]SearchResult, 0, len(payload.Results))
	for _, r := range payload.Results {
		out = append(out, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return out, nil
}

func (t *WebSearchTool) searchBrave(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	apiKey := envGet(t.Env, "BRAVE_API_KEY")
	if apiKey == "" {
		return nil, errors.New("web_search: BRAVE_API_KEY is not set")
	}
	endpoint := t.endpoint(t.BraveEndpoint, defaultBraveEndpoint)
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("web_search: invalid brave endpoint: %w", err)
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("count", fmt.Sprintf("%d", maxResults))
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("web_search: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", apiKey)
	resp, err := t.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("web_search: brave request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, httpStatusError("brave", resp.StatusCode, readErrBody(resp.Body))
	}
	var payload struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("web_search: decode brave response: %w", err)
	}
	out := make([]SearchResult, 0, len(payload.Web.Results))
	for _, r := range payload.Web.Results {
		out = append(out, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Description})
	}
	return out, nil
}

func (t *WebSearchTool) searchDuckDuckGo(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	endpoint := t.endpoint(t.DuckDuckGoEndpoint, defaultDuckDuckGoEndpoint)
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("web_search: invalid duckduckgo endpoint: %w", err)
	}
	q := u.Query()
	q.Set("q", query)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("web_search: build request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) go-agent/1.0")
	req.Header.Set("Accept", "text/html")
	req.Header.Set("Accept-Language", "zh-TW,zh;q=0.9,en;q=0.8")
	resp, err := t.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("web_search: duckduckgo request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		return nil, errAntiBotPage
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, httpStatusError("duckduckgo", resp.StatusCode, readErrBody(resp.Body))
	}
	limited := io.LimitReader(resp.Body, 4<<20)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("web_search: read duckduckgo response: %w", err)
	}
	if bytes.Contains(bytes.ToLower(body), []byte("anomal")) && !bytes.Contains(body, []byte("result__a")) {
		// DDG served its challenge page with HTTP 200 instead of 202.
		return nil, errAntiBotPage
	}
	results, err := parseDuckDuckGoHTML(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("web_search: parse duckduckgo results: %w", err)
	}
	if len(results) > maxResults {
		results = results[:maxResults]
	}
	return results, nil
}

// parseDuckDuckGoHTML extracts results from the DuckDuckGo HTML ("lite")
// search page. Mocked pages in tests can use the same result__a /
// result__snippet classes.
func parseDuckDuckGoHTML(r io.Reader) ([]SearchResult, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, err
	}
	var results []SearchResult
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			class := attrValue(n, "class")
			href := attrValue(n, "href")
			switch {
			case hasClass(class, "result__a"):
				title := strings.TrimSpace(nodeText(n))
				results = append(results, SearchResult{Title: title, URL: decodeDuckDuckGoURL(href)})
			case hasClass(class, "result__snippet"):
				if len(results) > 0 && results[len(results)-1].Snippet == "" {
					results[len(results)-1].Snippet = strings.TrimSpace(nodeText(n))
				}
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return results, nil
}

func decodeDuckDuckGoURL(href string) string {
	u, err := url.Parse(href)
	if err != nil {
		return href
	}
	if strings.HasSuffix(strings.ToLower(u.Hostname()), "duckduckgo.com") && strings.HasPrefix(u.Path, "/l/") {
		if target := u.Query().Get("uddg"); target != "" {
			if decoded, err := url.QueryUnescape(target); err == nil {
				return decoded
			}
			return target
		}
	}
	return href
}

func hasClass(class, want string) bool {
	for _, c := range strings.Fields(class) {
		if c == want {
			return true
		}
	}
	return false
}

func readErrBody(r io.Reader) string {
	data, _ := io.ReadAll(io.LimitReader(r, 2048))
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "(empty body)"
	}
	return s
}

// ---------------------------------------------------------------------------
// web_extract
// ---------------------------------------------------------------------------

// WebExtractTool fetches a URL and converts its HTML into readable text.
type WebExtractTool struct {
	// HTTPClient is used for requests. When nil, a guarded client with its
	// own dialer and redirect policy is built.
	HTTPClient *http.Client
	// MaxBytes caps the downloaded body (default 2MB).
	MaxBytes int64
	// DefaultMaxChars overrides the default and maximum extracted text length
	// when > 0 (default 16000).
	DefaultMaxChars int
	// AllowPrivateForTest permits loopback/private addresses, for httptest.
	// Never enable this in production.
	AllowPrivateForTest bool
	// CacheTTL enables a small in-memory cache of extracted pages keyed by
	// URL (default 5 minutes). Zero disables it; tests set a tiny TTL.
	CacheTTL time.Duration
	// Now optionally replaces the clock (tests).
	Now func() time.Time

	mu    sync.Mutex
	cache map[string]extractCacheEntry
}

// extractCacheEntry is one cached extraction.
type extractCacheEntry struct {
	text    string
	expires time.Time
}

// extractCacheMaxEntries bounds the cache; pages are capped at 16K chars, so
// this is at most a few MB.
const extractCacheMaxEntries = 64

// defaultExtractCacheTTL is how long an extracted page is reused within the
// process.
const defaultExtractCacheTTL = 5 * time.Minute

// cachedExtract returns the cached text for u when it is fresh.
func (t *WebExtractTool) cachedExtract(u string, now time.Time) (string, bool) {
	if t.CacheTTL == 0 {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.cache[u]
	if !ok || now.After(entry.expires) {
		return "", false
	}
	return entry.text, true
}

// storeExtract caches one extraction, evicting the earliest-expiring entry
// when full.
func (t *WebExtractTool) storeExtract(u, text string, now time.Time) {
	if t.CacheTTL == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cache == nil {
		t.cache = make(map[string]extractCacheEntry)
	}
	if len(t.cache) >= extractCacheMaxEntries {
		var oldestKey string
		var oldest time.Time
		for key, entry := range t.cache {
			if oldestKey == "" || entry.expires.Before(oldest) {
				oldestKey, oldest = key, entry.expires
			}
		}
		delete(t.cache, oldestKey)
	}
	t.cache[u] = extractCacheEntry{text: text, expires: now.Add(t.CacheTTL)}
}

func (t *WebExtractTool) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// NewWebExtractTool creates an extraction tool with SSRF protection enabled.
func NewWebExtractTool() *WebExtractTool {
	return &WebExtractTool{MaxBytes: 2 << 20, CacheTTL: defaultExtractCacheTTL}
}

// Name implements Tool.
func (t *WebExtractTool) Name() string { return "web_extract" }

// Description implements Tool.
func (t *WebExtractTool) Description() string {
	return "Fetch a URL over http/https and return its readable text (HTML is converted to headings, paragraphs, links and code). " +
		"Blocks localhost, private networks, link-local and cloud metadata addresses. Output is capped by max_chars."
}

// ParametersSchema implements Tool.
func (t *WebExtractTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":       map[string]any{"type": "string", "description": "http or https URL to fetch."},
			"max_chars": map[string]any{"type": "integer", "description": "Maximum characters of extracted text (default 16000)."},
		},
		"required":             []string{"url"},
		"additionalProperties": false,
	}
}

// IsReadOnly implements ReadOnlyTool.
func (t *WebExtractTool) IsReadOnly() bool { return true }

type webExtractArgs struct {
	URL      string `json:"url"`
	MaxChars int    `json:"max_chars"`
}

const defaultExtractMaxChars = 16000

// Execute implements Tool.
func (t *WebExtractTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args webExtractArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("web_extract: invalid arguments: %w", err)
	}
	rawURL := strings.TrimSpace(args.URL)
	if rawURL == "" {
		return "", errors.New("web_extract: url is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("web_extract: invalid url: %w", err)
	}
	if err := validateFetchURL(ctx, u, t.AllowPrivateForTest); err != nil {
		return "", err
	}
	now := t.now()
	if text, ok := t.cachedExtract(u.String(), now); ok {
		return truncateRunes(text, t.effectiveMaxChars(args.MaxChars)), nil
	}

	defaultCap := t.DefaultMaxChars
	if defaultCap <= 0 {
		defaultCap = defaultExtractMaxChars
	}
	maxChars := args.MaxChars
	if maxChars <= 0 {
		maxChars = defaultCap
	} else if t.DefaultMaxChars > 0 && maxChars > t.DefaultMaxChars {
		maxChars = t.DefaultMaxChars
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("web_extract: build request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; go-agent/1.0)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,application/json;q=0.9,*/*;q=0.8")

	resp, err := t.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("web_extract: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("web_extract: %s returned HTTP %d: %s", u.String(), resp.StatusCode, readErrBody(resp.Body))
	}

	maxBytes := t.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 2 << 20
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return "", fmt.Errorf("web_extract: read response: %w", err)
	}
	if int64(len(body)) > maxBytes {
		return "", fmt.Errorf("web_extract: response from %s exceeds the %d-byte limit", u.String(), maxBytes)
	}

	contentType := resp.Header.Get("Content-Type")
	decoded, err := charset.NewReader(bytes.NewReader(body), contentType)
	if err != nil {
		decoded = bytes.NewReader(body)
	}
	content, err := io.ReadAll(io.LimitReader(decoded, maxBytes*4))
	if err != nil {
		return "", fmt.Errorf("web_extract: decode response: %w", err)
	}

	lowerCT := strings.ToLower(contentType)
	isHTML := strings.Contains(lowerCT, "html") ||
		(lowerCT == "" && looksLikeHTML(content)) ||
		(strings.Contains(lowerCT, "text/") && !strings.Contains(lowerCT, "plain") && looksLikeHTML(content))

	var text string
	if isHTML {
		title, extracted, err := extractReadableHTML(bytes.NewReader(content))
		if err != nil {
			return "", fmt.Errorf("web_extract: parse html: %w", err)
		}
		text = extracted
		if title != "" {
			text = "Title: " + title + "\n\n" + text
		}
	} else {
		text = strings.TrimSpace(strings.ToValidUTF8(string(content), "�"))
	}
	if text == "" {
		return "", fmt.Errorf("web_extract: no readable content found at %s", u.String())
	}
	text = redact.Redact(text)
	t.storeExtract(u.String(), text, now)
	return truncateRunes(text, maxChars), nil
}

// effectiveMaxChars resolves the character cap for one call (used on cache
// hits, where the extraction step is skipped).
func (t *WebExtractTool) effectiveMaxChars(requested int) int {
	defaultCap := t.DefaultMaxChars
	if defaultCap <= 0 {
		defaultCap = defaultExtractMaxChars
	}
	if requested <= 0 {
		return defaultCap
	}
	if t.DefaultMaxChars > 0 && requested > t.DefaultMaxChars {
		return t.DefaultMaxChars
	}
	return requested
}

func (t *WebExtractTool) client() *http.Client {
	base := t.HTTPClient
	if base == nil {
		base = &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				DialContext:           safeDialContext(t.AllowPrivateForTest),
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 15 * time.Second,
				MaxIdleConns:          8,
			},
		}
	}
	c := *base
	originalCheck := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("web_extract: too many redirects")
		}
		if err := validateFetchURL(req.Context(), req.URL, t.AllowPrivateForTest); err != nil {
			return err
		}
		if originalCheck != nil {
			return originalCheck(req, via)
		}
		return nil
	}
	return &c
}

// lookupIPAddrs is the resolver hook shared by validateFetchURL and
// safeDialContext. Tests replace it to simulate DNS rebinding.
var lookupIPAddrs = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

// validateFetchURL enforces http/https and, unless allowPrivate, blocks
// addresses that are not safe to reach (SSRF protection). It is shared by
// web_extract and vision_analyze.
func validateFetchURL(ctx context.Context, u *url.URL, allowPrivate bool) error {
	if u == nil {
		return errors.New("fetch: url is required")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("fetch: unsupported URL scheme %q (only http and https are allowed)", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("fetch: URL %q has no host", u.String())
	}
	if allowPrivate {
		return nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return fmt.Errorf("fetch: refusing to fetch local address %q", host)
	}
	ips, err := lookupIPAddrs(ctx, host)
	if err != nil {
		return fmt.Errorf("fetch: cannot resolve host %q: %w", host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("fetch: host %q resolved to no addresses", host)
	}
	for _, ip := range ips {
		if blockedIP(ip.IP) {
			return fmt.Errorf("fetch: refusing to fetch %s: host %q resolves to blocked address %s", u.String(), host, ip.IP)
		}
	}
	return nil
}

// blockedIP reports whether an address must not be contacted.
func blockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsUnspecified() ||
		ip.IsMulticast()
}

// dialValidatedIP dials an address; tests replace it to pin the dial target.
var dialValidatedIP = func(ctx context.Context, network, addr string) (net.Conn, error) {
	return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, addr)
}

// safeDialContext resolves the host once, validates every address and then
// dials a validated IP directly, so a second (attacker-controlled, TTL=0) DNS
// answer cannot move the connection to a private address between the check
// and the dial. TLS SNI/Host stay the original hostname because the transport
// uses req.URL.Host for the handshake, not the dial address.
func safeDialContext(allowPrivate bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if allowPrivate {
			return dialValidatedIP(ctx, network, addr)
		}
		var ips []net.IPAddr
		if ip := net.ParseIP(host); ip != nil {
			ips = []net.IPAddr{{IP: ip}}
		} else {
			ips, err = lookupIPAddrs(ctx, host)
			if err != nil {
				return nil, err
			}
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("fetch: host %q resolved to no addresses", host)
		}
		for _, ip := range ips {
			if blockedIP(ip.IP) {
				return nil, fmt.Errorf("fetch: refusing to connect to blocked address %s", ip.IP)
			}
		}
		var dialErr error
		for _, ip := range ips {
			conn, err := dialValidatedIP(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			dialErr = err
			if ctx.Err() != nil {
				break
			}
		}
		return nil, dialErr
	}
}

func looksLikeHTML(data []byte) bool {
	head := data
	if len(head) > 1024 {
		head = head[:1024]
	}
	lower := strings.ToLower(string(head))
	return strings.Contains(lower, "<html") || strings.Contains(lower, "<body") ||
		strings.Contains(lower, "<!doctype html") || strings.Contains(lower, "<p>")
}

// extractReadableHTML converts an HTML document to plain readable text.
func extractReadableHTML(r io.Reader) (title, text string, err error) {
	doc, err := html.Parse(r)
	if err != nil {
		return "", "", err
	}
	title = findDocumentTitle(doc)
	var b textBuf
	renderNode(&b, doc, false)
	return title, cleanupRenderedText(b.String()), nil
}

func findDocumentTitle(n *html.Node) string {
	if n.Type == html.ElementNode && strings.EqualFold(n.Data, "title") {
		return strings.TrimSpace(collapseWhitespace(nodeText(n)))
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if t := findDocumentTitle(c); t != "" {
			return t
		}
	}
	return ""
}

var skippedElements = map[string]struct{}{
	"script": {}, "style": {}, "noscript": {}, "svg": {}, "template": {},
	"iframe": {}, "object": {}, "embed": {}, "canvas": {}, "head": {}, "title": {},
}

var blockElements = map[string]struct{}{
	"p": {}, "div": {}, "section": {}, "article": {}, "header": {}, "footer": {},
	"main": {}, "aside": {}, "nav": {}, "blockquote": {}, "ul": {}, "ol": {},
	"table": {}, "tr": {}, "dl": {}, "dt": {}, "dd": {}, "figure": {}, "figcaption": {},
	"form": {}, "fieldset": {}, "details": {}, "summary": {},
}

func renderNode(b *textBuf, n *html.Node, preformatted bool) {
	switch n.Type {
	case html.DocumentNode:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderNode(b, c, preformatted)
		}
	case html.TextNode:
		if preformatted {
			b.WriteString(n.Data)
			return
		}
		collapsed := collapseWhitespace(n.Data)
		b.WriteString(collapsed)
	case html.ElementNode:
		tag := strings.ToLower(n.Data)
		if _, skip := skippedElements[tag]; skip {
			return
		}
		switch tag {
		case "br":
			b.WriteString("\n")
		case "hr":
			ensureNewlines(b, 2)
			b.WriteString("---")
			ensureNewlines(b, 2)
		case "h1", "h2", "h3", "h4", "h5", "h6":
			level := int(tag[1] - '0')
			ensureNewlines(b, 2)
			b.WriteString(strings.Repeat("#", level))
			b.WriteString(" ")
			renderChildren(b, n, preformatted)
			ensureNewlines(b, 2)
		case "pre":
			ensureNewlines(b, 2)
			b.WriteString("```\n")
			b.WriteString(strings.Trim(strings.TrimRight(rawText(n), "\n "), "\n"))
			b.WriteString("\n```")
			ensureNewlines(b, 2)
		case "code":
			if preformatted {
				renderChildren(b, n, true)
				return
			}
			b.WriteString("`")
			b.WriteString(strings.TrimSpace(collapseWhitespace(rawText(n))))
			b.WriteString("`")
		case "a":
			renderLink(b, n, preformatted)
		case "img":
			if alt := strings.TrimSpace(attrValue(n, "alt")); alt != "" {
				b.WriteString("[image: ")
				b.WriteString(alt)
				b.WriteString("]")
			}
		case "li":
			ensureNewlines(b, 1)
			b.WriteString("- ")
			renderChildren(b, n, preformatted)
			ensureNewlines(b, 1)
		default:
			if _, block := blockElements[tag]; block {
				ensureNewlines(b, 2)
				renderChildren(b, n, preformatted)
				ensureNewlines(b, 2)
				return
			}
			renderChildren(b, n, preformatted)
		}
	}
}

func renderChildren(b *textBuf, n *html.Node, preformatted bool) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		renderNode(b, c, preformatted)
	}
}

func renderLink(b *textBuf, n *html.Node, preformatted bool) {
	href := strings.TrimSpace(attrValue(n, "href"))
	label := strings.TrimSpace(collapseWhitespace(nodeText(n)))
	switch {
	case label == "" && href == "":
		return
	case label == "":
		b.WriteString(href)
	case href == "" || strings.HasPrefix(href, "#"):
		b.WriteString(label)
	default:
		b.WriteString(label)
		b.WriteString(" (")
		b.WriteString(href)
		b.WriteString(")")
	}
}

// textBuf is a strings.Builder that tracks trailing newlines so block
// separators can be added without copying the whole buffer on every call.
type textBuf struct {
	b          strings.Builder
	trailingNL int
}

func (t *textBuf) WriteString(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	n, err := t.b.WriteString(s)
	trailing := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\n'; i-- {
		trailing++
	}
	if trailing == len(s) {
		t.trailingNL += trailing
	} else {
		t.trailingNL = trailing
	}
	return n, err
}

func (t *textBuf) String() string { return t.b.String() }

func ensureNewlines(b *textBuf, count int) {
	for i := b.trailingNL; i < count; i++ {
		_, _ = b.WriteString("\n")
	}
}

func cleanupRenderedText(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	inFence := false
	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t\r")
		isFence := strings.HasPrefix(strings.TrimSpace(trimmed), "```")
		if isFence {
			inFence = !inFence
		}
		if !inFence && !isFence {
			trimmed = strings.TrimSpace(trimmed)
		}
		if !inFence && strings.TrimSpace(trimmed) == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		out = append(out, trimmed)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func nodeText(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		if x.Type == html.TextNode {
			b.WriteString(x.Data)
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func rawText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		if x.Type == html.TextNode {
			b.WriteString(x.Data)
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func attrValue(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func collapseWhitespace(s string) string {
	var b strings.Builder
	pendingSpace := false
	for _, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r', '\f', '\v':
			if b.Len() > 0 {
				pendingSpace = true
			}
		default:
			if pendingSpace {
				b.WriteByte(' ')
				pendingSpace = false
			}
			b.WriteRune(r)
		}
	}
	if pendingSpace {
		b.WriteByte(' ')
	}
	return b.String()
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max]) + "\n...[truncated]"
}
