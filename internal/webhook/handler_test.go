package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"text/template"
	"time"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

const handlerTestSecret = "handler-test-secret"

// fixedClock is a mutable injected clock.
type fixedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fakeRunner records events and optionally blocks until released.
type fakeRunner struct {
	mu         sync.Mutex
	events     []Event
	result     Result
	started    chan struct{}
	release    chan struct{}
	panicOnRun bool
}

func (f *fakeRunner) Run(ctx context.Context, _ Hook, ev Event) Result {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
	if f.panicOnRun {
		panic("runner boom")
	}
	if f.started != nil {
		select {
		case f.started <- struct{}{}:
		default:
		}
	}
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return Result{Status: "error", Err: ctx.Err()}
		}
	}
	return f.result
}

func (f *fakeRunner) recorded() []Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Event(nil), f.events...)
}

func testHook() Hook {
	prompt := template.Must(template.New("test").Parse("hook={{.Hook}} body={{.Body}}"))
	return Hook{
		Name:            "github-push",
		Secret:          []byte(handlerTestSecret),
		Prompt:          prompt,
		ApprovalMode:    tools.ApprovalDenyDangerous,
		MaxBodyBytes:    1024,
		MaxPayloadBytes: 65536,
	}
}

type handlerFixture struct {
	handler *Handler
	runner  *fakeRunner
	clock   *fixedClock
}

func newHandlerFixture(t *testing.T, mutate func(*Config)) *handlerFixture {
	t.Helper()
	clock := &fixedClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	cfg := Config{
		Listen:             "127.0.0.1:0",
		MaxBodyBytes:       1024,
		TimestampSkew:      5 * time.Minute,
		RateLimitPerMinute: 30,
		Hooks:              []Hook{testHook()},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	runner := &fakeRunner{result: Result{Status: "ok"}}
	handler, err := NewHandler(HandlerConfig{Config: cfg, Runner: runner, Now: clock.Now})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	t.Cleanup(handler.Close)
	return &handlerFixture{handler: handler, runner: runner, clock: clock}
}

func (f *handlerFixture) serve(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func signPayload(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// genericRequest builds a Stripe-style request: the signature covers the
// timestamp and the body.
func (f *handlerFixture) genericRequest(name string, body []byte) *http.Request {
	ts := strconv.FormatInt(f.clock.Now().Unix(), 10)
	req := httptest.NewRequest(http.MethodPost, "/hooks/"+name, bytes.NewReader(body))
	req.Header.Set("X-Webhook-Timestamp", ts)
	req.Header.Set("X-Webhook-Signature", "sha256="+signPayload(handlerTestSecret, []byte(ts+"."+string(body))))
	return req
}

// hubRequest builds a GitHub-style request: the signature covers the raw body.
func hubRequest(name string, body []byte) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/hooks/"+name, bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+signPayload(handlerTestSecret, body))
	return req
}

func TestHandlerAcceptsGenericSignature(t *testing.T) {
	f := newHandlerFixture(t, nil)
	req := f.genericRequest("github-push", []byte(`{"action":"opened"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Event-Type", "push")
	req.Header.Set("X-Webhook-ID", "delivery-1")

	rec := f.serve(req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content type = %q", ct)
	}
	var ack map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
		t.Fatalf("decode ack: %v (%s)", err, rec.Body.String())
	}
	if ack["hook"] != "github-push" || ack["status"] != "accepted" {
		t.Fatalf("ack = %v", ack)
	}
	if strings.Contains(rec.Body.String(), handlerTestSecret) {
		t.Fatal("response leaks the secret")
	}

	if err := f.handler.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	events := f.runner.recorded()
	if len(events) != 1 {
		t.Fatalf("runner calls = %d", len(events))
	}
	ev := events[0]
	if ev.Hook != "github-push" || ev.Body != `{"action":"opened"}` || ev.BodyBytes != int64(len(ev.Body)) {
		t.Fatalf("event = %+v", ev)
	}
	if ev.ContentType != "application/json" || ev.EventType != "push" || ev.DeliveryID != "delivery-1" {
		t.Fatalf("event metadata = %+v", ev)
	}
}

func TestHandlerAcceptsHubSignature(t *testing.T) {
	f := newHandlerFixture(t, nil)
	rec := f.serve(hubRequest("github-push", []byte("hello")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if err := f.handler.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
}

func TestHandlerRejectsBadSignatures(t *testing.T) {
	f := newHandlerFixture(t, nil)
	body := []byte("payload")

	cases := []struct {
		name string
		req  *http.Request
	}{
		{"missing signature", httptest.NewRequest(http.MethodPost, "/hooks/github-push", bytes.NewReader(body))},
		{"wrong secret", func() *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/hooks/github-push", bytes.NewReader(body))
			req.Header.Set("X-Webhook-Signature", "sha256="+signPayload("wrong-secret", body))
			return req
		}()},
		{"sha1 generic", func() *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/hooks/github-push", bytes.NewReader(body))
			req.Header.Set("X-Webhook-Signature", "sha1="+signPayload(handlerTestSecret, body))
			return req
		}()},
		{"sha512 hub", func() *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/hooks/github-push", bytes.NewReader(body))
			req.Header.Set("X-Hub-Signature-256", "sha512="+signPayload(handlerTestSecret, body))
			return req
		}()},
		{"non-hex digest", func() *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/hooks/github-push", bytes.NewReader(body))
			req.Header.Set("X-Webhook-Signature", "sha256=zzzz")
			return req
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if rec := f.serve(tc.req); rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
		})
	}
	if calls := len(f.runner.recorded()); calls != 0 {
		t.Fatalf("runner calls = %d, want 0", calls)
	}
}

func TestHandlerTimestampHandling(t *testing.T) {
	f := newHandlerFixture(t, nil)
	body := []byte("payload")

	build := func(ts string, signedTS string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/hooks/github-push", bytes.NewReader(body))
		req.Header.Set("X-Webhook-Timestamp", ts)
		req.Header.Set("X-Webhook-Signature", "sha256="+signPayload(handlerTestSecret, []byte(signedTS+"."+string(body))))
		return req
	}

	now := f.clock.Now().Unix()
	if rec := f.serve(build(strconv.FormatInt(now, 10), strconv.FormatInt(now, 10))); rec.Code != http.StatusAccepted {
		t.Fatalf("current timestamp status = %d", rec.Code)
	}
	if err := f.handler.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := f.serve(build(strconv.FormatInt(now-300, 10), strconv.FormatInt(now-300, 10))); rec.Code != http.StatusAccepted {
		t.Fatalf("boundary timestamp status = %d", rec.Code)
	}
	if err := f.handler.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := f.serve(build(strconv.FormatInt(now-301, 10), strconv.FormatInt(now-301, 10))); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale timestamp status = %d", rec.Code)
	}
	if rec := f.serve(build(strconv.FormatInt(now+301, 10), strconv.FormatInt(now+301, 10))); rec.Code != http.StatusUnauthorized {
		t.Fatalf("future timestamp status = %d", rec.Code)
	}
	if rec := f.serve(build("not-a-number", "not-a-number")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-numeric timestamp status = %d", rec.Code)
	}
	// Tampered timestamp: the signature covers the old value.
	if rec := f.serve(build(strconv.FormatInt(now, 10), strconv.FormatInt(now-60, 10))); rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered timestamp status = %d", rec.Code)
	}
	// A timestamp with only the GitHub-style signature is not
	// authenticated and must be rejected.
	req := httptest.NewRequest(http.MethodPost, "/hooks/github-push", bytes.NewReader(body))
	req.Header.Set("X-Webhook-Timestamp", strconv.FormatInt(now, 10))
	req.Header.Set("X-Hub-Signature-256", "sha256="+signPayload(handlerTestSecret, body))
	if rec := f.serve(req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unprotected timestamp status = %d", rec.Code)
	}
}

func TestHandlerBearerToken(t *testing.T) {
	f := newHandlerFixture(t, func(cfg *Config) { cfg.BearerToken = "token-value" })
	body := []byte("payload")

	req := f.genericRequest("github-push", body)
	if rec := f.serve(req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d", rec.Code)
	}
	req = f.genericRequest("github-push", body)
	req.Header.Set("Authorization", "Bearer wrong")
	if rec := f.serve(req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer status = %d", rec.Code)
	}
	req = f.genericRequest("github-push", body)
	req.Header.Set("Authorization", "Bearer token-value")
	if rec := f.serve(req); rec.Code != http.StatusAccepted {
		t.Fatalf("correct bearer status = %d", rec.Code)
	}
	if err := f.handler.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestHandlerBodyLimits(t *testing.T) {
	f := newHandlerFixture(t, func(cfg *Config) { cfg.Hooks[0].MaxBodyBytes = 10 })

	atLimit := []byte("0123456789")
	if rec := f.serve(hubRequest("github-push", atLimit)); rec.Code != http.StatusAccepted {
		t.Fatalf("at-limit status = %d", rec.Code)
	}
	if err := f.handler.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := f.serve(hubRequest("github-push", []byte("0123456789A"))); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-limit status = %d", rec.Code)
	}
	if rec := f.serve(hubRequest("github-push", nil)); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty body status = %d", rec.Code)
	}
}

func TestHandlerRouting(t *testing.T) {
	f := newHandlerFixture(t, nil)

	cases := []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{"unknown hook", http.MethodPost, "/hooks/nope", http.StatusNotFound},
		{"nested path", http.MethodPost, "/hooks/a/b", http.StatusNotFound},
		{"bare prefix", http.MethodPost, "/hooks/", http.StatusNotFound},
		{"unrelated path", http.MethodPost, "/other", http.StatusNotFound},
		{"get", http.MethodGet, "/hooks/github-push", http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader([]byte("x")))
			rec := f.serve(req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusMethodNotAllowed && rec.Header().Get("Allow") != http.MethodPost {
				t.Fatalf("Allow = %q", rec.Header().Get("Allow"))
			}
		})
	}
}

func TestHandlerSingleFlightAndDrain(t *testing.T) {
	f := newHandlerFixture(t, nil)
	f.runner.started = make(chan struct{}, 4)
	f.runner.release = make(chan struct{})

	if rec := f.serve(f.genericRequest("github-push", []byte("one"))); rec.Code != http.StatusAccepted {
		t.Fatalf("first status = %d", rec.Code)
	}
	select {
	case <-f.runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("runner never started")
	}

	rec := f.serve(f.genericRequest("github-push", []byte("two")))
	if rec.Code != http.StatusConflict {
		t.Fatalf("overlap status = %d, want 409", rec.Code)
	}
	if rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
	}

	drainCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := f.handler.Drain(drainCtx); err == nil {
		t.Fatal("Drain returned before the run finished")
	}

	close(f.runner.release)
	if err := f.handler.Drain(context.Background()); err != nil {
		t.Fatalf("Drain after release: %v", err)
	}
	if rec := f.serve(f.genericRequest("github-push", []byte("three"))); rec.Code != http.StatusAccepted {
		t.Fatalf("post-release status = %d", rec.Code)
	}
}

func TestHandlerRateLimit(t *testing.T) {
	f := newHandlerFixture(t, func(cfg *Config) { cfg.RateLimitPerMinute = 2 })

	for i := 0; i < 2; i++ {
		if rec := f.serve(f.genericRequest("github-push", []byte("x"))); rec.Code != http.StatusAccepted {
			t.Fatalf("request %d status = %d", i+1, rec.Code)
		}
		if err := f.handler.Drain(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	rec := f.serve(f.genericRequest("github-push", []byte("x")))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 response lacks Retry-After")
	}

	f.clock.Advance(61 * time.Second)
	if rec := f.serve(f.genericRequest("github-push", []byte("x"))); rec.Code != http.StatusAccepted {
		t.Fatalf("post-window status = %d", rec.Code)
	}
}

func TestHandlerSurvivesPanickingRunner(t *testing.T) {
	f := newHandlerFixture(t, nil)
	f.runner.panicOnRun = true

	if rec := f.serve(f.genericRequest("github-push", []byte("x"))); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
	if err := f.handler.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
}

func TestHandlerCloseCancelsRuns(t *testing.T) {
	f := newHandlerFixture(t, nil)
	f.runner.started = make(chan struct{}, 1)
	f.runner.release = make(chan struct{})

	if rec := f.serve(f.genericRequest("github-push", []byte("x"))); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
	select {
	case <-f.runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("runner never started")
	}
	f.handler.Close()
	drainCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.handler.Drain(drainCtx); err != nil {
		t.Fatalf("Drain after Close: %v", err)
	}
}
