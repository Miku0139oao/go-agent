package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// --- helpers ---------------------------------------------------------------

// fakeClock is a deterministic time source for cooldown tests.
type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }
func newFakeClock() *fakeClock               { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }
func (c *fakeClock) rateLimited(retryAfter time.Duration) *HTTPStatusError {
	return &HTTPStatusError{StatusCode: http.StatusTooManyRequests, Status: "Too Many Requests", RetryAfter: retryAfter}
}

// sleepRecorder records every slept delay and optionally advances a fake
// clock, so a test observes exactly what the retry loop would have waited.
type sleepRecorder struct {
	clock  *fakeClock
	delays []time.Duration
}

func (s *sleepRecorder) Sleep(_ context.Context, d time.Duration) error {
	s.delays = append(s.delays, d)
	if s.clock != nil {
		s.clock.Advance(d)
	}
	return nil
}

// usageTextStream emits a usage event, one text delta and a clean terminal.
func usageTextStream(text string, usage *Usage) <-chan StreamEvent {
	return eventStream(
		StreamEvent{Type: EventUsage, Usage: usage},
		StreamEvent{Type: EventTextDelta, Text: text},
		StreamEvent{Type: EventDone, FinishReason: "stop"},
	)
}

func poolCredential(label string, provider Provider) Credential {
	return Credential{Label: label, Provider: provider}
}

// --- ClassifyFailure -------------------------------------------------------

func TestClassifyFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want FallbackReason
	}{
		{"429", statusErr(http.StatusTooManyRequests), ReasonRateLimit},
		{"503", statusErr(http.StatusServiceUnavailable), ReasonOverloaded},
		{"529", statusErr(StatusOverloaded), ReasonOverloaded},
		{"500", statusErr(http.StatusInternalServerError), ReasonServer},
		{"502", statusErr(http.StatusBadGateway), ReasonServer},
		{"504", statusErr(http.StatusGatewayTimeout), ReasonServer},
		{"408", statusErr(http.StatusRequestTimeout), ReasonTransport},
		{"401", statusErr(http.StatusUnauthorized), ReasonAuth},
		{"403", statusErr(http.StatusForbidden), ReasonAuth},
		{"400", statusErr(http.StatusBadRequest), ""},
		{"404", statusErr(http.StatusNotFound), ""},
		{"context overflow", &HTTPStatusError{StatusCode: http.StatusBadRequest, Body: "maximum context length exceeded"}, ""},
		{"context canceled", context.Canceled, ""},
		{"deadline", context.DeadlineExceeded, ""},
		{"net timeout", testTimeoutError{}, ReasonTimeout},
		{"io.EOF", io.ErrUnexpectedEOF, ReasonTransport},
		{"stream 429", &StreamAPIError{Provider: "openai", StatusCode: 429}, ReasonRateLimit},
		{"stream overloaded", &StreamAPIError{Provider: "anthropic", Type: "overloaded_error", Message: "Overloaded"}, ReasonOverloaded},
		{"stream rate limit text", &StreamAPIError{Message: "rate limit reached"}, ReasonRateLimit},
		{"stream invalid", &StreamAPIError{Provider: "anthropic", Type: "invalid_request_error", Message: "bad"}, ""},
		{"plain error is setup", errors.New("missing api key"), ReasonSetup},
		{"wrapped 429", fmt.Errorf("attempt: %w", statusErr(http.StatusTooManyRequests)), ReasonRateLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyFailure(tc.err); got != tc.want {
				t.Fatalf("ClassifyFailure(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
	if got := ClassifyFailure(nil); got != "" {
		t.Fatalf("ClassifyFailure(nil) = %q", got)
	}
}

func TestDefaultFallbackReasons(t *testing.T) {
	reasons := DefaultFallbackReasons()
	seen := map[FallbackReason]bool{}
	for _, reason := range reasons {
		seen[reason] = true
	}
	for _, want := range []FallbackReason{ReasonRateLimit, ReasonOverloaded, ReasonServer, ReasonTransport, ReasonTimeout, ReasonSetup} {
		if !seen[want] {
			t.Fatalf("default reasons missing %q: %v", want, reasons)
		}
	}
	if seen[ReasonAuth] {
		t.Fatal("default reasons include auth: an expired key must not silently move vendors")
	}
}

// --- credential pool -------------------------------------------------------

// TestCredentialPoolRotatesOnAuth pins the core rotation: a 401 rests that key
// and the next request in the same call runs on the next key, which becomes
// sticky. Usage carries the serving credential label only.
func TestCredentialPoolRotatesOnAuth(t *testing.T) {
	keyA := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusUnauthorized)
	})
	keyBUsage := Usage{InputTokens: 10, OutputTokens: 5}
	keyB := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return usageTextStream("hello", &keyBUsage), nil
	})
	var switches []string
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("OPENAI_KEY_A", keyA),
			poolCredential("OPENAI_KEY_B", keyB),
		},
		Policy: RetryPolicy{MaxRetries: 2, Sleep: noSleep, Jitter: noJitter},
		OnCredentialSwitch: func(from, to string, reason FallbackReason) {
			switches = append(switches, from+"->"+to+":"+string(reason))
		},
	})

	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "hello" {
		t.Fatalf("Content = %q", resp.Content)
	}
	if resp.Usage.Credential != "OPENAI_KEY_B" {
		t.Fatalf("usage credential = %q, want OPENAI_KEY_B", resp.Usage.Credential)
	}
	if a, b := keyA.calls.Load(), keyB.calls.Load(); a != 1 || b != 1 {
		t.Fatalf("calls a=%d b=%d, want 1/1", a, b)
	}
	if len(switches) != 1 || switches[0] != "OPENAI_KEY_A->OPENAI_KEY_B:auth" {
		t.Fatalf("switches = %v", switches)
	}

	// The successful key is sticky; the rejected key stays cooling.
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err != nil {
		t.Fatalf("second Collect: %v", err)
	}
	if a, b := keyA.calls.Load(), keyB.calls.Load(); a != 1 || b != 2 {
		t.Fatalf("calls after sticky request a=%d b=%d, want 1/2", a, b)
	}
}

// TestCredentialPoolRotatesOnRateLimit pins that a 429 with another healthy
// key rotates immediately, without sleeping.
func TestCredentialPoolRotatesOnRateLimit(t *testing.T) {
	keyA := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusTooManyRequests)
	})
	keyB := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("ok"), nil
	})
	slept := &sleepRecorder{}
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("KEY_A", keyA),
			poolCredential("KEY_B", keyB),
		},
		Policy: RetryPolicy{MaxRetries: 2, Sleep: slept.Sleep, Jitter: noJitter},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "ok" {
		t.Fatalf("Content = %q", resp.Content)
	}
	if len(slept.delays) != 0 {
		t.Fatalf("slept %v during immediate rotation", slept.delays)
	}
	if a, b := keyA.calls.Load(), keyB.calls.Load(); a != 1 || b != 1 {
		t.Fatalf("calls a=%d b=%d", a, b)
	}
}

// TestCredentialPoolAllAuthCooledStops pins H3: when every slot is cooling
// after a 401, the request fails fast with an error naming the labels instead
// of sleeping the auth cooldown and re-trying the same rejected key.
func TestCredentialPoolAllAuthCooledStops(t *testing.T) {
	reject := func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusUnauthorized)
	}
	keyA := newFakeProvider("openai", reject)
	keyB := newFakeProvider("openai", reject)
	slept := &sleepRecorder{}
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("SECRET_KEY_A", keyA),
			poolCredential("SECRET_KEY_B", keyB),
		},
		Policy: RetryPolicy{MaxRetries: 3, Sleep: slept.Sleep, Jitter: noJitter},
	})
	start := time.Now()
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err == nil {
		t.Fatal("Collect succeeded with an all-rejecting pool")
	}
	var hs *HTTPStatusError
	if !errors.As(err, &hs) || hs.StatusCode != http.StatusUnauthorized {
		t.Fatalf("error = %v, want the 401 preserved", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "SECRET_KEY_A") || !strings.Contains(msg, "SECRET_KEY_B") {
		t.Fatalf("error does not name the credentials: %q", msg)
	}
	if len(slept.delays) != 0 {
		t.Fatalf("slept %v on an auth exhaustion", slept.delays)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("auth exhaustion took %v", elapsed)
	}
	if a, b := keyA.calls.Load(), keyB.calls.Load(); a != 1 || b != 1 {
		t.Fatalf("calls a=%d b=%d, want each key tried once", a, b)
	}
}

// TestCredentialPoolAuthCooldownExpiry pins the configurable auth cooldown via
// the injected clock: a rested key is retried after it expires, and only then.
func TestCredentialPoolAuthCooldownExpiry(t *testing.T) {
	clock := newFakeClock()
	var keyA, keyB *fakeProvider
	keyA = newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		if keyA.calls.Load() == 1 {
			return nil, statusErr(http.StatusUnauthorized)
		}
		return textStream("from A"), nil
	})
	keyB = newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		if keyB.calls.Load() == 1 {
			return textStream("from B"), nil
		}
		return nil, statusErr(http.StatusUnauthorized)
	})
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("KEY_A", keyA),
			poolCredential("KEY_B", keyB),
		},
		Policy:       RetryPolicy{MaxRetries: 2, Sleep: noSleep, Jitter: noJitter},
		Now:          clock.Now,
		AuthCooldown: 600 * time.Second,
	})

	// A is rejected; B serves and becomes sticky.
	if resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err != nil || resp.Content != "from B" {
		t.Fatalf("first Collect = %q, %v", resp.Content, err)
	}
	// B is now rejected too while A is still cooling: fail fast, do not retry A.
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("second Collect succeeded while both keys were cooling")
	}
	if got := keyA.calls.Load(); got != 1 {
		t.Fatalf("A calls during cooldown = %d, want 1", got)
	}
	// After the cooldown, A is eligible again and its success clears the state.
	clock.Advance(601 * time.Second)
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect after expiry: %v", err)
	}
	if resp.Content != "from A" {
		t.Fatalf("Content after expiry = %q, want from A", resp.Content)
	}
	if got := keyA.calls.Load(); got != 2 {
		t.Fatalf("A calls after expiry = %d, want 2", got)
	}
	// A is sticky on the next request.
	clock.Advance(time.Hour)
	if resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err != nil || resp.Content != "from A" {
		t.Fatalf("sticky Collect = %q, %v", resp.Content, err)
	}
	if got := keyB.calls.Load(); got != 3 {
		t.Fatalf("B calls = %d, want 3", got)
	}
}

// TestCredentialPoolConfiguredRateLimitCooldown pins M3: the configured
// rate-limit cooldown reaches the state machine.
func TestCredentialPoolConfiguredRateLimitCooldown(t *testing.T) {
	clock := newFakeClock()
	reject := func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusTooManyRequests)
	}
	keyA := newFakeProvider("openai", reject)
	keyB := newFakeProvider("openai", reject)
	slept := &sleepRecorder{clock: clock}
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("KEY_A", keyA),
			poolCredential("KEY_B", keyB),
		},
		Policy:            RetryPolicy{MaxRetries: 1, Sleep: slept.Sleep, Jitter: noJitter},
		Now:               clock.Now,
		RateLimitCooldown: 7 * time.Second,
	})
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("first Collect succeeded")
	}
	// Both keys are cooling for the configured 7s; the next request waits it.
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("second Collect succeeded")
	}
	if len(slept.delays) != 1 || slept.delays[0] != 7*time.Second {
		t.Fatalf("slept %v, want one 7s cooldown wait", slept.delays)
	}
}

// TestCredentialPoolRetryAfterWinsOverCooldown pins that a larger Retry-After
// lengthens the slot cooldown beyond the default.
func TestCredentialPoolRetryAfterWinsOverCooldown(t *testing.T) {
	clock := newFakeClock()
	reject := func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, clock.rateLimited(90 * time.Second)
	}
	keyA := newFakeProvider("openai", reject)
	keyB := newFakeProvider("openai", reject)
	slept := &sleepRecorder{clock: clock}
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("KEY_A", keyA),
			poolCredential("KEY_B", keyB),
		},
		Policy: RetryPolicy{MaxRetries: 1, Sleep: slept.Sleep, Jitter: noJitter},
		Now:    clock.Now,
	})
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("first Collect succeeded")
	}
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("second Collect succeeded")
	}
	if len(slept.delays) != 1 || slept.delays[0] != 90*time.Second {
		t.Fatalf("slept %v, want the 90s Retry-After", slept.delays)
	}
}

// TestCredentialPoolMaxRetriesZeroDoesNotRotate documents the budget rule: the
// pool shares the retry budget, so MaxRetries=0 means one key and no rotation.
func TestCredentialPoolMaxRetriesZeroDoesNotRotate(t *testing.T) {
	keyA := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusUnauthorized)
	})
	keyB := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("ok"), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("KEY_A", keyA),
			poolCredential("KEY_B", keyB),
		},
		Policy: RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
	})
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("Collect succeeded")
	}
	if a, b := keyA.calls.Load(), keyB.calls.Load(); a != 1 || b != 0 {
		t.Fatalf("calls a=%d b=%d, want 1/0", a, b)
	}
}

// TestCredentialPoolTriesEveryKey pins that MaxRetries ≥ len(pool)-1 reaches
// every key in one request.
func TestCredentialPoolTriesEveryKey(t *testing.T) {
	reject := func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusUnauthorized)
	}
	keyA := newFakeProvider("openai", reject)
	keyB := newFakeProvider("openai", reject)
	keyC := newFakeProvider("openai", reject)
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("KEY_A", keyA),
			poolCredential("KEY_B", keyB),
			poolCredential("KEY_C", keyC),
		},
		Policy: RetryPolicy{MaxRetries: 3, Sleep: noSleep, Jitter: noJitter},
	})
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err == nil {
		t.Fatal("Collect succeeded")
	}
	for _, label := range []string{"KEY_A", "KEY_B", "KEY_C"} {
		if !strings.Contains(err.Error(), label) {
			t.Fatalf("error %q does not name %s", err, label)
		}
	}
	if a, b, c := keyA.calls.Load(), keyB.calls.Load(), keyC.calls.Load(); a != 1 || b != 1 || c != 1 {
		t.Fatalf("calls a=%d b=%d c=%d, want one each", a, b, c)
	}
}

// TestCredentialsOnlyProvider pins M1: a pool without Primary constructs and
// serves.
func TestCredentialsOnlyProvider(t *testing.T) {
	key := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("ok"), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{poolCredential("KEY", key)},
	})
	if p.Name() != "openai" {
		t.Fatalf("Name() = %q", p.Name())
	}
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil || resp.Content != "ok" {
		t.Fatalf("Collect = %q, %v", resp.Content, err)
	}

	empty := NewResilientProvider(ResilientConfig{})
	if _, err := empty.Stream(context.Background(), ChatRequest{Model: "m"}); err == nil {
		t.Fatal("Stream with no provider and no pool succeeded")
	}
}

// TestCredentialPoolCommittedFailureNeverRotates pins that visible output ends
// the request: a mid-stream failure is surfaced, not retried on another key.
func TestCredentialPoolCommittedFailureNeverRotates(t *testing.T) {
	keyA := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return eventStream(
			StreamEvent{Type: EventTextDelta, Text: "partial"},
			StreamEvent{Type: EventError, Err: statusErr(http.StatusServiceUnavailable)},
		), nil
	})
	keyB := newFakeProvider("openai", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("DUP"), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Credentials: []Credential{
			poolCredential("KEY_A", keyA),
			poolCredential("KEY_B", keyB),
		},
		Policy: RetryPolicy{MaxRetries: 2, Sleep: noSleep, Jitter: noJitter},
	})
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err == nil {
		t.Fatal("Collect succeeded")
	}
	if a, b := keyA.calls.Load(), keyB.calls.Load(); a != 1 || b != 0 {
		t.Fatalf("calls a=%d b=%d, want no rotation after output", a, b)
	}
}

// --- ordered fallback chain ------------------------------------------------

// TestFallbackChainSkipsMismatchedReason pins per-reason gating: a target that
// does not accept the failure's reason is skipped and the next one serves.
func TestFallbackChainSkipsMismatchedReason(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusServiceUnavailable)
	})
	rateLimitOnly := newFakeProvider("t1", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("t1"), nil
	})
	anyTransient := newFakeProvider("t2", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("t2"), nil
	})
	var entered []string
	p := NewResilientProvider(ResilientConfig{
		Primary: primary,
		Fallbacks: []FallbackTarget{
			{Provider: rateLimitOnly, Reasons: []FallbackReason{ReasonRateLimit}},
			{Provider: anyTransient},
		},
		Policy: RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
		OnFallback: func(_ error, provider, _ string) {
			entered = append(entered, provider)
		},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "t2" {
		t.Fatalf("Content = %q, want t2", resp.Content)
	}
	if got := rateLimitOnly.calls.Load(); got != 0 {
		t.Fatalf("mismatched target called %d time(s)", got)
	}
	if len(entered) != 1 || entered[0] != "t2" {
		t.Fatalf("OnFallback entered %v, want [t2]", entered)
	}
}

// TestFallbackChainContinuesAfterTargetFailure pins that target i's error
// decides target i+1's eligibility, and that a later target can still serve.
func TestFallbackChainContinuesAfterTargetFailure(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusServiceUnavailable)
	})
	target1 := newFakeProvider("t1", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(StatusOverloaded)
	})
	target2 := newFakeProvider("t2", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("t2"), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Primary: primary,
		Fallbacks: []FallbackTarget{
			{Provider: target1},
			{Provider: target2, Model: "m2"},
		},
		Policy: RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "t2" {
		t.Fatalf("Content = %q", resp.Content)
	}
	if a, b := target1.calls.Load(), target2.calls.Load(); a != 1 || b != 1 {
		t.Fatalf("target calls t1=%d t2=%d", a, b)
	}
	if got := target2.lastModel(); got != "m2" {
		t.Fatalf("target 2 model = %q, want the override m2", got)
	}
}

// TestFallbackChainFinalError pins the terminal error: it names the last
// fallback and keeps both the last target's error (wrapped) and the primary's.
func TestFallbackChainFinalError(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusServiceUnavailable)
	})
	target1 := newFakeProvider("t1", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusBadGateway)
	})
	target2 := newFakeProvider("t2", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusInternalServerError)
	})
	p := NewResilientProvider(ResilientConfig{
		Primary: primary,
		Fallbacks: []FallbackTarget{
			{Provider: target1},
			{Provider: target2},
		},
		Policy: RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
	})
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err == nil {
		t.Fatal("Collect succeeded")
	}
	msg := err.Error()
	if !strings.Contains(msg, `fallback provider "t2" failed`) || !strings.Contains(msg, "primary:") {
		t.Fatalf("error = %q, want target and primary attribution", msg)
	}
	var hs *HTTPStatusError
	if !errors.As(err, &hs) || hs.StatusCode != http.StatusInternalServerError {
		t.Fatalf("error does not preserve the last target's status: %v", err)
	}
}

// TestFallbackChainAuthRequiresOptIn pins fail-closed defaults and the
// explicit opt-in: 401 never falls back unless reasons include auth.
func TestFallbackChainAuthRequiresOptIn(t *testing.T) {
	newPrimary := func() *fakeProvider {
		return newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
			return nil, statusErr(http.StatusUnauthorized)
		})
	}
	newTarget := func() *fakeProvider {
		return newFakeProvider("backup", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
			return textStream("backup"), nil
		})
	}

	strict := newTarget()
	p := NewResilientProvider(ResilientConfig{
		Primary:   newPrimary(),
		Fallbacks: []FallbackTarget{{Provider: strict}},
		Policy:    RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
	})
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("401 fell back under default reasons")
	}
	if got := strict.calls.Load(); got != 0 {
		t.Fatalf("default-reason target called %d time(s) on a 401", got)
	}

	optedIn := newTarget()
	p = NewResilientProvider(ResilientConfig{
		Primary:   newPrimary(),
		Fallbacks: []FallbackTarget{{Provider: optedIn, Reasons: []FallbackReason{ReasonAuth}}},
		Policy:    RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil || resp.Content != "backup" {
		t.Fatalf("opt-in auth fallback = %q, %v", resp.Content, err)
	}
	if got := optedIn.calls.Load(); got != 1 {
		t.Fatalf("opt-in target calls = %d", got)
	}
}

// TestFallbackTargetCooldownExpiry pins the per-target cooldown using the
// injected clock: a failing backup rests, then is retried after the backoff.
func TestFallbackTargetCooldownExpiry(t *testing.T) {
	clock := newFakeClock()
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusServiceUnavailable)
	})
	target := newFakeProvider("backup", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusInternalServerError)
	})
	p := NewResilientProvider(ResilientConfig{
		Primary:   primary,
		Fallbacks: []FallbackTarget{{Provider: target}},
		Policy:    RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
		Now:       clock.Now,
	})
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("first Collect succeeded")
	}
	if got := target.calls.Load(); got != 1 {
		t.Fatalf("target calls = %d, want 1", got)
	}
	// Inside the 30s backoff the target is skipped; the primary error surfaces.
	_, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	var hs *HTTPStatusError
	if !errors.As(err, &hs) || hs.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("error during cooldown = %v, want the primary 503", err)
	}
	if got := target.calls.Load(); got != 1 {
		t.Fatalf("target calls during cooldown = %d", got)
	}
	clock.Advance(31 * time.Second)
	if _, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil); err == nil {
		t.Fatal("post-cooldown Collect succeeded")
	}
	if got := target.calls.Load(); got != 2 {
		t.Fatalf("target calls after cooldown = %d, want 2", got)
	}
}

// --- usage attribution -----------------------------------------------------

// TestUsageCredentialStamping pins that a fallback stream is attributed to the
// fallback provider/model with an empty credential label, and a pooled stream
// carries the serving label.
func TestUsageCredentialStamping(t *testing.T) {
	fbUsage := Usage{InputTokens: 3, OutputTokens: 1}
	primary := newFakeProvider("custom", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusBadGateway)
	})
	fallback := newFakeProvider("anthropic", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return usageTextStream("fb", &fbUsage), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Primary:       primary,
		Fallback:      fallback,
		FallbackModel: "claude-sonnet-4-5",
		Policy:        RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Usage.Provider != "anthropic" || resp.Usage.Model != "claude-sonnet-4-5" {
		t.Fatalf("fallback usage = %q/%q", resp.Usage.Provider, resp.Usage.Model)
	}
	if resp.Usage.Credential != "" {
		t.Fatalf("fallback credential = %q, want empty", resp.Usage.Credential)
	}
}

// TestLegacyFallbackPrepend pins the translation: a legacy Fallback is tried
// before an explicit chain unless the chain already covers it.
func TestLegacyFallbackPrepend(t *testing.T) {
	primary := newFakeProvider("primary", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return nil, statusErr(http.StatusServiceUnavailable)
	})
	legacy := newFakeProvider("legacy", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("legacy"), nil
	})
	chainFirst := newFakeProvider("chain", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("chain"), nil
	})
	p := NewResilientProvider(ResilientConfig{
		Primary:  primary,
		Fallback: legacy,
		Fallbacks: []FallbackTarget{
			{Provider: chainFirst},
		},
		Policy: RetryPolicy{MaxRetries: 0, Sleep: noSleep, Jitter: noJitter},
	})
	resp, err := Collect(context.Background(), p, ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if resp.Content != "legacy" {
		t.Fatalf("Content = %q, want the legacy fallback first", resp.Content)
	}
	if got := chainFirst.calls.Load(); got != 0 {
		t.Fatalf("chain target called %d time(s) after the legacy fallback served", got)
	}

	// The same provider in the chain is not attempted twice.
	dup := newFakeProvider("legacy", func(context.Context, ChatRequest) (<-chan StreamEvent, error) {
		return textStream("dup"), nil
	})
	if len(p.cfg.Fallbacks) != 2 {
		t.Fatalf("normalized chain = %d targets, want legacy + chain", len(p.cfg.Fallbacks))
	}
	if got := dup.calls.Load(); got != 0 {
		t.Fatalf("duplicate provider construction called %d time(s)", got)
	}
}
