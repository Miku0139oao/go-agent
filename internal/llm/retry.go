package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RetryPolicy configures retries for a ResilientProvider.
type RetryPolicy struct {
	// MaxRetries is the number of retries after the initial attempt. A
	// negative value selects the default (3); zero disables retries.
	MaxRetries int
	// InitialBackoff is the wait before the first retry. It doubles per
	// retry, capped at MaxBackoff. Zero selects the default (500ms).
	InitialBackoff time.Duration
	// MaxBackoff caps the exponential backoff and any honored server
	// Retry-After delay. Zero selects the default (15s).
	MaxBackoff time.Duration
	// Sleep waits for d and returns early with the context error when ctx is
	// cancelled. Nil selects a timer-based implementation; tests may supply
	// a hook.
	Sleep func(ctx context.Context, d time.Duration) error
	// Jitter perturbs a computed backoff delay before sleeping. Nil selects
	// ±25% random jitter; tests may supply an identity function for
	// determinism.
	Jitter func(d time.Duration) time.Duration
}

// Defaults applied to zero or negative RetryPolicy fields.
const (
	defaultMaxRetries     = 3
	defaultInitialBackoff = 500 * time.Millisecond
	defaultMaxBackoff     = 15 * time.Second
	// maxRetryAfter caps a server-requested Retry-After delay. It is far above
	// MaxBackoff because honoring the server's own pacing beats re-hammering an
	// overloaded endpoint; Hermes uses the same 600s ceiling.
	maxRetryAfter = 600 * time.Second
)

// withDefaults returns p with unset fields filled in.
func (p RetryPolicy) withDefaults() RetryPolicy {
	if p.MaxRetries < 0 {
		p.MaxRetries = defaultMaxRetries
	}
	if p.InitialBackoff <= 0 {
		p.InitialBackoff = defaultInitialBackoff
	}
	if p.MaxBackoff <= 0 {
		p.MaxBackoff = defaultMaxBackoff
	}
	if p.MaxBackoff < p.InitialBackoff {
		p.MaxBackoff = p.InitialBackoff
	}
	if p.Sleep == nil {
		p.Sleep = sleepContext
	}
	if p.Jitter == nil {
		p.Jitter = jitter25
	}
	return p
}

// sleepContext waits for d or until ctx is done, whichever comes first.
func sleepContext(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// jitter25 applies uniform ±25% jitter to d.
func jitter25(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return time.Duration(float64(d) * (0.75 + rand.Float64()*0.5))
}

// IsRetryable reports whether err represents a transient failure that another
// attempt might clear. Context cancellation, deadlines, and deterministic
// client-side rejections (4xx other than 408 and 429) are not retryable.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var hs *HTTPStatusError
	if errors.As(err, &hs) {
		return retryableStatus(hs.StatusCode)
	}
	var se *StreamAPIError
	if errors.As(err, &se) {
		if se.StatusCode != 0 {
			return retryableStatus(se.StatusCode)
		}
		return retryableStreamType(se.Type, se.Message)
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

// StatusOverloaded is the non-standard status several providers and proxies
// (Cloudflare included) use for a capacity overload. It is transient.
const StatusOverloaded = 529

// retryableStatus reports whether an HTTP status code is transient.
func retryableStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		StatusOverloaded:
		return true
	default:
		return false
	}
}

// retryableStreamType classifies an in-band stream error class. Providers
// deliver overloads and rate limits as ordinary stream errors; without this
// classification they were treated as permanent failures.
func retryableStreamType(kind, message string) bool {
	text := strings.ToLower(strings.TrimSpace(kind + " " + message))
	if text == "" {
		return false
	}
	for _, marker := range []string{
		"overloaded", "rate_limit", "rate limit", "too many requests",
		"server_error", "api_error", "internal", "timeout", "temporarily",
		"unavailable",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// contextOverflowMarkers are the provider error-body phrases that mean the
// request exceeded the model's context window. Retrying the identical request
// cannot succeed; the caller must compress first.
var contextOverflowMarkers = []string{
	"context_length_exceeded",
	"maximum context length",
	"context length exceeded",
	"context window",            // e.g. "exceeds the context window"
	"prompt is too long",        // Anthropic
	"input token count exceeds", // Gemini via gateways
	"exceeds the maximum number of tokens",
	"payload size exceeds",
	"request too large",
	"too many input tokens",
}

// IsContextOverflow reports whether err is a provider rejection caused by the
// prompt exceeding the model's context window. It is deliberately narrow: a
// bare 400/413 is not enough, the body must carry an overflow signature.
func IsContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	var hs *HTTPStatusError
	if errors.As(err, &hs) {
		text = strings.ToLower(hs.Body)
		if text == "" {
			text = strings.ToLower(hs.Error())
		}
	}
	for _, marker := range contextOverflowMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// ResilientConfig configures a ResilientProvider. Primary is required.
type ResilientConfig struct {
	Primary  Provider
	Fallback Provider // optional backup provider
	// FallbackModel, when non-empty, overrides the request model on the
	// fallback attempt.
	FallbackModel string
	Policy        RetryPolicy
	// OnRetry is invoked before each retry with the 1-based retry number,
	// the error that triggered it, and the delay about to be slept.
	OnRetry func(attempt int, err error, delay time.Duration)
	// OnFallback is invoked when a request is routed to Fallback, with the
	// final primary error and the fallback provider name and model.
	OnFallback func(primaryErr error, fallbackProvider, fallbackModel string)
}

// ResilientProvider wraps a primary Provider with retries and an optional
// fallback provider. Retries happen only while nothing has been streamed to
// the caller yet, so consumers never see duplicated output.
type ResilientProvider struct {
	cfg    ResilientConfig
	policy RetryPolicy

	// fallbackMu guards the fallback cooldown. A backup endpoint that keeps
	// failing is given a rest instead of being paid on every primary failure.
	fallbackMu      sync.Mutex
	fallbackFails   int
	fallbackBlocked time.Time
}

// fallbackFailureBackoff paces fallback attempts after backup failures.
var fallbackFailureBackoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}

// fallbackAvailable reports whether the fallback cooldown has expired.
func (p *ResilientProvider) fallbackAvailable() bool {
	p.fallbackMu.Lock()
	defer p.fallbackMu.Unlock()
	return !time.Now().Before(p.fallbackBlocked)
}

// recordFallbackFailure arms the fallback cooldown.
func (p *ResilientProvider) recordFallbackFailure() {
	p.fallbackMu.Lock()
	defer p.fallbackMu.Unlock()
	p.fallbackFails++
	idx := min(p.fallbackFails-1, len(fallbackFailureBackoff)-1)
	p.fallbackBlocked = time.Now().Add(fallbackFailureBackoff[idx])
}

// recordFallbackSuccess clears the fallback cooldown.
func (p *ResilientProvider) recordFallbackSuccess() {
	p.fallbackMu.Lock()
	defer p.fallbackMu.Unlock()
	p.fallbackFails = 0
	p.fallbackBlocked = time.Time{}
}

// shouldFallback reports whether a failed primary attempt is worth repeating
// on the backup provider. Retryable errors (overloads, rate limits, 5xx,
// transport failures) qualify; so do non-HTTP setup failures such as missing
// credentials, because the backup has its own. A deterministic HTTP rejection
// (bad request, auth, missing model) does not: routing it to the backup hides
// the real error behind a provider mismatch.
func shouldFallback(err error) bool {
	if err == nil {
		return false
	}
	var hs *HTTPStatusError
	if errors.As(err, &hs) {
		return retryableStatus(hs.StatusCode) || hs.StatusCode >= 500
	}
	var se *StreamAPIError
	if errors.As(err, &se) {
		if se.StatusCode != 0 {
			return retryableStatus(se.StatusCode) || se.StatusCode >= 500
		}
		return retryableStreamType(se.Type, se.Message)
	}
	return true
}

// NewResilientProvider constructs a ResilientProvider, filling in any unset
// RetryPolicy defaults.
func NewResilientProvider(cfg ResilientConfig) *ResilientProvider {
	return &ResilientProvider{cfg: cfg, policy: cfg.Policy.withDefaults()}
}

// Name implements Provider. It reports the primary provider's name.
func (p *ResilientProvider) Name() string {
	if p.cfg.Primary == nil {
		return "resilient"
	}
	return p.cfg.Primary.Name()
}

// Stream implements Provider. The request runs on a background goroutine so
// that retries and fallback are transparent to the caller: only the final
// stream (or its terminal error) reaches the channel.
func (p *ResilientProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	if p.cfg.Primary == nil {
		return nil, fmt.Errorf("llm: resilient: primary provider is required")
	}
	ch := make(chan StreamEvent)
	go func() {
		defer close(ch)
		p.run(ctx, req, ch)
	}()
	return ch, nil
}

// run performs the request with retries and fallback, forwarding events to
// out and delivering a terminal failure as an EventError.
func (p *ResilientProvider) run(ctx context.Context, req ChatRequest, out chan<- StreamEvent) {
	committed, err := streamAttempt(ctx, p.cfg.Primary, req, out)

	for retry := 1; err != nil && retry <= p.policy.MaxRetries; retry++ {
		if committed || !IsRetryable(err) || ctx.Err() != nil {
			break
		}
		delay := p.retryDelay(retry, err)
		if p.cfg.OnRetry != nil {
			p.cfg.OnRetry(retry, err, delay)
		}
		if sleepErr := p.policy.Sleep(ctx, delay); sleepErr != nil {
			sendError(ctx, out, sleepErr)
			return
		}
		committed, err = streamAttempt(ctx, p.cfg.Primary, req, out)
	}

	if err == nil {
		return
	}
	if ctx.Err() != nil {
		// Cancelled or timed out; the consumer observes the context error.
		return
	}

	if p.cfg.Fallback != nil && !committed && shouldFallback(err) && p.fallbackAvailable() {
		primaryErr := err
		fbModel := p.cfg.FallbackModel
		if p.cfg.OnFallback != nil {
			p.cfg.OnFallback(primaryErr, p.cfg.Fallback.Name(), fbModel)
		}
		fbReq := req
		if fbModel != "" {
			fbReq.Model = fbModel
		}
		fbCommitted, fbErr := streamAttempt(ctx, p.cfg.Fallback, fbReq, out)
		switch {
		case fbErr == nil:
			p.recordFallbackSuccess()
			return
		case ctx.Err() != nil:
			return
		case fbCommitted:
			// Part of the fallback stream was already shown; surface the
			// failure rather than starting yet another stream.
			p.recordFallbackFailure()
			sendError(ctx, out, fbErr)
			return
		}
		p.recordFallbackFailure()
		err = fmt.Errorf("llm: fallback provider %q failed: %w (primary: %v)", p.cfg.Fallback.Name(), fbErr, primaryErr)
	}

	sendError(ctx, out, err)
}

// streamAttempt performs one stream against provider, forwarding every
// non-error event to out. It reports whether any event was forwarded before
// the failure (the caller already saw output) and the first error encountered:
// a setup error from Stream or the first EventError. Usage events are stamped
// with the provider and model that actually served the request, so a fallback
// that took over is priced and accounted with its own usage encoding.
func streamAttempt(ctx context.Context, provider Provider, req ChatRequest, out chan<- StreamEvent) (committed bool, err error) {
	ch, err := provider.Stream(ctx, req)
	if err != nil {
		return false, err
	}
	for ev := range ch {
		if ev.Type == EventError {
			if ev.Err == nil {
				ev.Err = fmt.Errorf("llm: stream error")
			}
			return committed, ev.Err
		}
		if ev.Type == EventUsage && ev.Usage != nil {
			served := *ev.Usage
			served.Provider = provider.Name()
			served.Model = req.Model
			ev.Usage = &served
		}
		if !sendEvent(ctx, out, ev) {
			return committed, ctx.Err()
		}
		committed = true
	}
	return committed, ctx.Err()
}

// retryAfterHint returns the delay the failing side asked for, from either an
// HTTP response or an in-band stream error.
func retryAfterHint(err error) time.Duration {
	var hs *HTTPStatusError
	if errors.As(err, &hs) && hs.RetryAfter > 0 {
		return hs.RetryAfter
	}
	var se *StreamAPIError
	if errors.As(err, &se) && se.RetryAfter > 0 {
		return se.RetryAfter
	}
	return 0
}

// retryDelay computes the backoff before retry n (1-based): exponential from
// InitialBackoff, capped at MaxBackoff, raised to a server-requested
// Retry-After when that is larger and still within MaxBackoff, then jittered.
func (p *ResilientProvider) retryDelay(retry int, err error) time.Duration {
	delay := p.policy.InitialBackoff
	for i := 1; i < retry; i++ {
		if delay >= p.policy.MaxBackoff {
			break
		}
		if delay > p.policy.MaxBackoff/2 {
			delay = p.policy.MaxBackoff
			break
		}
		delay *= 2
	}
	if delay > p.policy.MaxBackoff {
		delay = p.policy.MaxBackoff
	}

	var minDelay time.Duration
	if ra := retryAfterHint(err); ra > 0 {
		if ra > maxRetryAfter {
			ra = maxRetryAfter
		}
		if ra > delay {
			delay = ra
		}
		minDelay = ra
	}

	if jittered := p.policy.Jitter(delay); jittered > 0 {
		delay = jittered
	} else {
		delay = 0
	}
	if delay < minDelay {
		delay = minDelay
	}
	// A server-requested delay may exceed the exponential cap; the cap only
	// bounds the backoff the client computes itself.
	capDelay := p.policy.MaxBackoff
	if minDelay > capDelay {
		capDelay = minDelay
	}
	if delay > capDelay {
		delay = capDelay
	}
	return delay
}
