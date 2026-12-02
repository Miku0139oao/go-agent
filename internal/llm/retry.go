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

// Credential is one ordered credential slot for a provider kind. Label names
// the environment variable (or a short tag); it is never the secret and is
// safe to log, stamp into usage and name in errors.
type Credential struct {
	Label    string
	Provider Provider
}

// FallbackReason classifies why a primary attempt failed. The zero value means
// "not eligible for fallback": deterministic 4xx rejections, context-overflow
// errors and unclassifiable stream errors never move traffic to another
// provider unless an operator explicitly opts in.
type FallbackReason string

const (
	ReasonRateLimit  FallbackReason = "rate_limit" // 429 / rate-limit stream error
	ReasonOverloaded FallbackReason = "overloaded" // 503 / 529
	ReasonServer     FallbackReason = "server"     // other 5xx, server_error
	ReasonTransport  FallbackReason = "transport"  // net.Error, io.EOF, 408
	ReasonTimeout    FallbackReason = "timeout"
	ReasonSetup      FallbackReason = "setup" // non-HTTP, non-context errors
	ReasonAuth       FallbackReason = "auth"  // 401/403; opt-in for fallback
)

// DefaultFallbackReasons is the fail-closed default set: everything transient,
// plus setup failures (the backup provider has its own credentials). Auth is
// deliberately absent so an expired key cannot silently move traffic to a
// different vendor.
func DefaultFallbackReasons() []FallbackReason {
	return []FallbackReason{
		ReasonRateLimit, ReasonOverloaded, ReasonServer, ReasonTransport, ReasonTimeout, ReasonSetup,
	}
}

// ClassifyFailure maps an error to its fallback/rotation reason. Context
// cancellation, context-overflow rejections and deterministic 4xx errors
// return the zero value.
func ClassifyFailure(err error) FallbackReason {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	if IsContextOverflow(err) {
		return ""
	}
	var hs *HTTPStatusError
	if errors.As(err, &hs) {
		return classifyStatus(hs.StatusCode)
	}
	var se *StreamAPIError
	if errors.As(err, &se) {
		if se.StatusCode != 0 {
			return classifyStatus(se.StatusCode)
		}
		text := strings.ToLower(strings.TrimSpace(se.Type + " " + se.Message))
		switch {
		case strings.Contains(text, "rate_limit"), strings.Contains(text, "rate limit"),
			strings.Contains(text, "too many requests"):
			return ReasonRateLimit
		case strings.Contains(text, "overloaded"), strings.Contains(text, "529"):
			return ReasonOverloaded
		case strings.Contains(text, "unauthorized"), strings.Contains(text, "authentication"),
			strings.Contains(text, "invalid api key"), strings.Contains(text, "permission"),
			strings.Contains(text, "forbidden"):
			return ReasonAuth
		case strings.Contains(text, "timeout"), strings.Contains(text, "timed out"):
			return ReasonTimeout
		case strings.Contains(text, "server_error"), strings.Contains(text, "api_error"),
			strings.Contains(text, "internal"), strings.Contains(text, "unavailable"),
			strings.Contains(text, "temporarily"):
			return ReasonServer
		default:
			return ""
		}
	}
	var ne net.Error
	if errors.As(err, &ne) {
		if ne.Timeout() {
			return ReasonTimeout
		}
		return ReasonTransport
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return ReasonTransport
	}
	return ReasonSetup
}

// classifyStatus maps an HTTP status code to a fallback reason.
func classifyStatus(code int) FallbackReason {
	switch code {
	case http.StatusTooManyRequests:
		return ReasonRateLimit
	case http.StatusUnauthorized, http.StatusForbidden:
		return ReasonAuth
	case StatusOverloaded:
		return ReasonOverloaded
	case http.StatusServiceUnavailable:
		return ReasonOverloaded
	case http.StatusRequestTimeout:
		return ReasonTransport
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout:
		return ReasonServer
	default:
		if code >= 500 {
			return ReasonServer
		}
		return ""
	}
}

// FallbackTarget is one ordered fallback provider. Model overrides the request
// model when non-empty; Reasons restricts which failures route to this target
// (nil/empty means DefaultFallbackReasons).
type FallbackTarget struct {
	Provider Provider
	Model    string
	Reasons  []FallbackReason
}

// ResilientConfig configures a ResilientProvider. Primary is required unless
// Credentials is non-empty, in which case the pool replaces it.
type ResilientConfig struct {
	Primary Provider
	// Credentials is an ordered API-key pool for one provider kind. Pool
	// semantics (sticky health, rotation, cooldowns) apply only when it holds
	// at least two entries; a single entry behaves exactly like Primary.
	Credentials []Credential
	Fallback    Provider // optional legacy single fallback
	// FallbackModel, when non-empty, overrides the request model on the
	// legacy fallback attempt.
	FallbackModel string
	// Fallbacks is the ordered fallback chain, tried after Primary. When both
	// Fallback and Fallbacks are set, Fallback is prepended unless already
	// covered.
	Fallbacks []FallbackTarget
	Policy    RetryPolicy
	// OnRetry is invoked before each retry with the 1-based retry number,
	// the error that triggered it, and the delay about to be slept.
	OnRetry func(attempt int, err error, delay time.Duration)
	// OnFallback is invoked when a request is routed to a fallback target,
	// with the preceding error and the fallback provider name and model.
	OnFallback func(primaryErr error, fallbackProvider, fallbackModel string)
	// OnCredentialSwitch is invoked when a pool moves to another credential,
	// with labels only (never secrets) and the reason for the move.
	OnCredentialSwitch func(from, to string, reason FallbackReason)
	// Now is the clock used for cooldowns; nil means time.Now.
	Now func() time.Time
	// AuthCooldown is how long a 401/403 rests that credential; zero means
	// 600s. RateLimitCooldown is how long a 429 rests it (Retry-After wins
	// when larger); zero means 60s.
	AuthCooldown      time.Duration
	RateLimitCooldown time.Duration
}

// Cooldown defaults for credential pools.
const (
	defaultAuthCooldown      = 600 * time.Second
	defaultRateLimitCooldown = 60 * time.Second
)

// credState is one credential slot's process-local health.
type credState struct {
	index      int
	label      string
	provider   Provider
	coolUntil  time.Time
	authCooled bool // coolUntil was armed by 401/403
	lastErr    error
}

// targetState is one fallback target's cooldown state.
type targetState struct {
	fails        int
	blockedUntil time.Time
}

// ResilientProvider wraps a provider (or an ordered credential pool) with
// retries, in-pool credential rotation and an ordered fallback chain. Retries
// happen only while nothing has been streamed to the caller, so consumers
// never see duplicated output.
type ResilientProvider struct {
	cfg    ResilientConfig
	policy RetryPolicy
	now    func() time.Time

	authCooldown      time.Duration
	rateLimitCooldown time.Duration

	// poolMu guards the credential pool. Only pools with two or more entries
	// use cooldowns and rotation; a single credential keeps the historical
	// retry behavior.
	poolMu  sync.Mutex
	pool    []*credState
	current int
	lastErr error

	// targetMu guards the fallback cooldowns. A backup endpoint that keeps
	// failing is given a rest instead of being paid on every primary failure.
	targetMu sync.Mutex
	targets  []targetState
}

// fallbackFailureBackoff paces fallback attempts after backup failures.
var fallbackFailureBackoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}

// errPrimaryReported marks a failure whose terminal event was already sent.
var errPrimaryReported = errors.New("llm: primary failure already reported")

// NewResilientProvider constructs a ResilientProvider, normalizing the pool,
// the fallback chain and any unset RetryPolicy fields.
func NewResilientProvider(cfg ResilientConfig) *ResilientProvider {
	p := &ResilientProvider{cfg: cfg, policy: cfg.Policy.withDefaults()}
	p.now = cfg.Now
	if p.now == nil {
		p.now = time.Now
	}
	p.authCooldown = cfg.AuthCooldown
	if p.authCooldown <= 0 {
		p.authCooldown = defaultAuthCooldown
	}
	p.rateLimitCooldown = cfg.RateLimitCooldown
	if p.rateLimitCooldown <= 0 {
		p.rateLimitCooldown = defaultRateLimitCooldown
	}

	creds := cfg.Credentials
	if len(creds) == 0 && cfg.Primary != nil {
		creds = []Credential{{Provider: cfg.Primary}}
	}
	for _, cred := range creds {
		if cred.Provider == nil {
			continue
		}
		p.pool = append(p.pool, &credState{
			index:    len(p.pool),
			label:    cred.Label,
			provider: cred.Provider,
		})
	}

	targets := make([]FallbackTarget, 0, len(cfg.Fallbacks)+1)
	if cfg.Fallback != nil && !hasFallbackTarget(cfg.Fallbacks, cfg.Fallback, cfg.FallbackModel) {
		targets = append(targets, FallbackTarget{Provider: cfg.Fallback, Model: cfg.FallbackModel})
	}
	targets = append(targets, cfg.Fallbacks...)
	normalized := make([]FallbackTarget, 0, len(targets))
	for _, target := range targets {
		if target.Provider == nil {
			continue
		}
		if len(target.Reasons) == 0 {
			target.Reasons = DefaultFallbackReasons()
		} else {
			target.Reasons = append([]FallbackReason(nil), target.Reasons...)
		}
		normalized = append(normalized, target)
	}
	p.cfg.Fallbacks = normalized
	p.targets = make([]targetState, len(normalized))
	return p
}

// hasFallbackTarget reports whether chain already contains provider at the
// given model, so a legacy Fallback is not attempted twice.
func hasFallbackTarget(chain []FallbackTarget, provider Provider, model string) bool {
	for _, target := range chain {
		if target.Provider == nil || target.Provider.Name() != provider.Name() {
			continue
		}
		if target.Model == model {
			return true
		}
	}
	return false
}

// Name implements Provider. It reports the primary provider's name.
func (p *ResilientProvider) Name() string {
	if p.cfg.Primary != nil {
		return p.cfg.Primary.Name()
	}
	if len(p.pool) > 0 {
		return p.pool[0].provider.Name()
	}
	return "resilient"
}

// Stream implements Provider. The request runs on a background goroutine so
// that retries, rotation and fallback are transparent to the caller: only the
// final stream (or its terminal error) reaches the channel.
func (p *ResilientProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	if p.cfg.Primary == nil && len(p.pool) == 0 {
		return nil, fmt.Errorf("llm: resilient: a primary provider or credential pool is required")
	}
	ch := make(chan StreamEvent)
	go func() {
		defer close(ch)
		p.run(ctx, req, ch)
	}()
	return ch, nil
}

// run performs the request with retries/rotation and fallback, forwarding
// events to out and delivering a terminal failure as an EventError.
func (p *ResilientProvider) run(ctx context.Context, req ChatRequest, out chan<- StreamEvent) {
	committed, err := p.runPrimary(ctx, req, out)
	if err == nil || errors.Is(err, errPrimaryReported) {
		return
	}
	if ctx.Err() != nil {
		// Cancelled or timed out; the consumer observes the context error.
		return
	}
	if committed {
		sendError(ctx, out, err)
		return
	}
	if err = p.runFallbacks(ctx, req, out, err); err != nil {
		sendError(ctx, out, err)
	}
}

// runPrimary runs the primary attempts, rotating through a credential pool
// when one is configured. It returns whether anything was streamed and the
// final error.
func (p *ResilientProvider) runPrimary(ctx context.Context, req ChatRequest, out chan<- StreamEvent) (committed bool, err error) {
	poolMode := len(p.pool) > 1
	maxAttempts := 1 + p.policy.MaxRetries
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var (
		lastLabel  string
		lastReason FallbackReason
		usedCred   bool
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		last := attempt == maxAttempts-1
		var cred *credState
		if poolMode {
			var (
				wait    time.Duration
				allAuth bool
				poolErr error
			)
			cred, wait, allAuth, poolErr = p.acquire()
			if cred == nil {
				if poolErr != nil {
					err = poolErr
				} else if err == nil {
					err = errors.New("llm: no usable credential")
				}
				// Auth cooldowns have no key worth waiting for; a rate-limit
				// cooldown longer than the Retry-After ceiling is surfaced
				// instead of slept. With no attempt left, waiting is pointless.
				if allAuth || wait <= 0 || wait > maxRetryAfter || last {
					return false, err
				}
				if p.cfg.OnRetry != nil {
					p.cfg.OnRetry(attempt+1, err, wait)
				}
				if sleepErr := p.policy.Sleep(ctx, wait); sleepErr != nil {
					sendError(ctx, out, sleepErr)
					return false, errPrimaryReported
				}
				continue
			}
			if usedCred && lastLabel != cred.label && p.cfg.OnCredentialSwitch != nil {
				p.cfg.OnCredentialSwitch(lastLabel, cred.label, lastReason)
			}
			usedCred = true
			lastLabel = cred.label
		} else {
			if len(p.pool) == 0 {
				return false, errors.New("llm: no provider configured")
			}
			cred = p.pool[0]
		}

		committed, err = streamAttempt(ctx, cred.provider, cred.label, req, out)
		reason := ClassifyFailure(err)
		p.recordCredentialResult(cred, reason, err)
		if err == nil {
			return committed, nil
		}
		if committed {
			return true, err
		}
		if ctx.Err() != nil {
			return committed, err
		}
		lastReason = reason
		if last {
			return false, err
		}

		if !poolMode {
			if !IsRetryable(err) {
				return false, err
			}
			delay := p.retryDelay(attempt+1, err)
			if p.cfg.OnRetry != nil {
				p.cfg.OnRetry(attempt+1, err, delay)
			}
			if sleepErr := p.policy.Sleep(ctx, delay); sleepErr != nil {
				sendError(ctx, out, sleepErr)
				return false, errPrimaryReported
			}
			continue
		}

		// Pool mode: auth rotation is allowed even though a 401 is not
		// retryable; rate limits rotate to a healthy key immediately, while
		// other retryable failures back off normally.
		if !IsRetryable(err) && reason != ReasonAuth && reason != ReasonRateLimit {
			return false, err
		}
		delay := time.Duration(0)
		if !p.otherHealthyCredential(cred) {
			if !p.anyRecoverableCredential() {
				// Every slot is cooling after an auth failure: waiting cannot
				// produce a usable key, so surface the error immediately.
				return false, p.poolExhaustedError(err)
			}
			delay = p.retryDelay(attempt+1, err)
			if p.cfg.OnRetry != nil {
				p.cfg.OnRetry(attempt+1, err, delay)
			}
		}
		if delay > 0 {
			if sleepErr := p.policy.Sleep(ctx, delay); sleepErr != nil {
				sendError(ctx, out, sleepErr)
				return false, errPrimaryReported
			}
		}
	}
	return false, err
}

// runFallbacks walks the ordered chain. The target's eligibility is decided by
// the classification of the error from the previous attempt (a failed target
// can therefore steer the chain onward). It returns the final error, or nil
// when a target succeeded or the turn was cancelled.
func (p *ResilientProvider) runFallbacks(ctx context.Context, req ChatRequest, out chan<- StreamEvent, primaryErr error) error {
	err := primaryErr
	for i, target := range p.cfg.Fallbacks {
		if ctx.Err() != nil {
			return nil
		}
		if !p.targetAvailable(i) {
			continue
		}
		reason := ClassifyFailure(err)
		if reason == "" || !reasonEligible(target, reason) {
			continue
		}
		fbReq := req
		if target.Model != "" {
			fbReq.Model = target.Model
		}
		if p.cfg.OnFallback != nil {
			p.cfg.OnFallback(err, target.Provider.Name(), target.Model)
		}
		fbCommitted, fbErr := streamAttempt(ctx, target.Provider, "", fbReq, out)
		if fbErr == nil {
			p.recordTargetSuccess(i)
			return nil
		}
		if ctx.Err() != nil {
			return nil
		}
		if fbCommitted {
			// Part of the fallback stream was already shown; surface the
			// failure rather than starting yet another stream.
			p.recordTargetFailure(i)
			return fbErr
		}
		p.recordTargetFailure(i)
		err = fmt.Errorf("llm: fallback provider %q failed: %w (primary: %v)",
			target.Provider.Name(), fbErr, primaryErr)
	}
	return err
}

// reasonEligible reports whether target accepts failures classified as reason.
func reasonEligible(target FallbackTarget, reason FallbackReason) bool {
	reasons := target.Reasons
	if len(reasons) == 0 {
		reasons = DefaultFallbackReasons()
	}
	for _, candidate := range reasons {
		if candidate == reason {
			return true
		}
	}
	return false
}

// acquire selects the next healthy credential: the sticky one first, then the
// rest in order. With no healthy credential it reports whether every cooldown
// was auth-driven (do not wait) and, otherwise, the earliest recovery.
func (p *ResilientProvider) acquire() (cred *credState, wait time.Duration, allAuth bool, lastErr error) {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()
	n := len(p.pool)
	if n == 0 {
		return nil, 0, false, p.lastErr
	}
	now := p.now()
	for offset := 0; offset < n; offset++ {
		candidate := p.pool[(p.current+offset)%n]
		if candidate.coolUntil.IsZero() || !now.Before(candidate.coolUntil) {
			p.current = candidate.index
			return candidate, 0, false, p.lastErr
		}
	}
	allAuth = true
	var earliest time.Time
	for _, candidate := range p.pool {
		if !candidate.authCooled {
			allAuth = false
		}
		if earliest.IsZero() || candidate.coolUntil.Before(earliest) {
			earliest = candidate.coolUntil
		}
		if candidate.lastErr != nil {
			lastErr = candidate.lastErr
		}
	}
	if lastErr == nil {
		lastErr = p.lastErr
	}
	if allAuth {
		return nil, 0, true, p.poolExhaustedErrorLocked(lastErr)
	}
	return nil, earliest.Sub(now), false, lastErr
}

// poolExhaustedError wraps err with the pool's credential labels (never a
// secret) so an operator can tell which keys were rejected.
func (p *ResilientProvider) poolExhaustedError(err error) error {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()
	return p.poolExhaustedErrorLocked(err)
}

// poolExhaustedErrorLocked is poolExhaustedError for callers already holding
// poolMu.
func (p *ResilientProvider) poolExhaustedErrorLocked(err error) error {
	labels := poolLabels(p.pool)
	if err == nil {
		return fmt.Errorf("llm: pool exhausted after auth failures (credentials: %s)", labels)
	}
	return fmt.Errorf("llm: pool exhausted after auth failures (credentials: %s): %w", labels, err)
}

// poolLabels renders the labels of every slot in pool order.
func poolLabels(pool []*credState) string {
	labels := make([]string, 0, len(pool))
	for _, candidate := range pool {
		label := candidate.label
		if label == "" {
			label = "unnamed"
		}
		labels = append(labels, label)
	}
	return strings.Join(labels, ", ")
}

// otherHealthyCredential reports whether any credential other than failed is
// healthy now, so the retry loop can rotate without sleeping.
func (p *ResilientProvider) otherHealthyCredential(failed *credState) bool {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()
	now := p.now()
	for _, candidate := range p.pool {
		if candidate == failed {
			continue
		}
		if candidate.coolUntil.IsZero() || !now.Before(candidate.coolUntil) {
			return true
		}
	}
	return false
}

// anyRecoverableCredential reports whether some slot may serve again later:
// either it is healthy now or it is resting from a rate limit (an auth-cooled
// slot has no key worth waiting for).
func (p *ResilientProvider) anyRecoverableCredential() bool {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()
	now := p.now()
	for _, candidate := range p.pool {
		if candidate.coolUntil.IsZero() || !now.Before(candidate.coolUntil) {
			return true
		}
		if !candidate.authCooled {
			return true
		}
	}
	return false
}

// recordCredentialResult updates one slot's health. Pool semantics only apply
// when at least two credentials exist; a single credential keeps the
// historical behavior (no cooldowns).
func (p *ResilientProvider) recordCredentialResult(cred *credState, reason FallbackReason, err error) {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()
	if err == nil {
		cred.coolUntil = time.Time{}
		cred.authCooled = false
		cred.lastErr = nil
		p.current = cred.index
		p.lastErr = nil
		return
	}
	cred.lastErr = err
	p.lastErr = err
	if len(p.pool) <= 1 {
		return
	}
	now := p.now()
	switch reason {
	case ReasonAuth:
		cred.coolUntil = now.Add(p.authCooldown)
		cred.authCooled = true
	case ReasonRateLimit:
		cool := p.rateLimitCooldown
		if hint := retryAfterHint(err); hint > cool {
			cool = hint
		}
		if cool > maxRetryAfter {
			cool = maxRetryAfter
		}
		cred.coolUntil = now.Add(cool)
		cred.authCooled = false
	}
}

// targetAvailable reports whether fallback target i may be attempted.
func (p *ResilientProvider) targetAvailable(i int) bool {
	p.targetMu.Lock()
	defer p.targetMu.Unlock()
	return !p.now().Before(p.targets[i].blockedUntil)
}

// recordTargetFailure arms fallback target i's cooldown.
func (p *ResilientProvider) recordTargetFailure(i int) {
	p.targetMu.Lock()
	defer p.targetMu.Unlock()
	state := &p.targets[i]
	state.fails++
	idx := min(state.fails-1, len(fallbackFailureBackoff)-1)
	state.blockedUntil = p.now().Add(fallbackFailureBackoff[idx])
}

// recordTargetSuccess clears fallback target i's cooldown.
func (p *ResilientProvider) recordTargetSuccess(i int) {
	p.targetMu.Lock()
	defer p.targetMu.Unlock()
	p.targets[i] = targetState{}
}

// targetStates returns a copy of the fallback cooldown states (tests only).
func (p *ResilientProvider) targetStates() []targetState {
	p.targetMu.Lock()
	defer p.targetMu.Unlock()
	return append([]targetState(nil), p.targets...)
}

// streamAttempt performs one stream against provider, forwarding every
// non-error event to out. It reports whether answer output was forwarded
// before the failure — text or a tool call, i.e. something the user saw or
// that would be executed — and the first error encountered. Thinking deltas,
// usage and done carry no answer text, so a failure after them leaves the
// retry and fallback paths free to re-issue the request without duplicating
// anything the user saw. A setup error from Stream or the first EventError is
// returned. Usage events are stamped with the provider, model and credential
// label that actually served the request, so a fallback that took over is
// priced and accounted with its own usage encoding and a pool rotation is
// attributable.
func streamAttempt(ctx context.Context, provider Provider, credentialLabel string, req ChatRequest, out chan<- StreamEvent) (committed bool, err error) {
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
			served.Credential = credentialLabel
			ev.Usage = &served
		}
		if !sendEvent(ctx, out, ev) {
			return committed, ctx.Err()
		}
		switch ev.Type {
		case EventTextDelta, EventToolCallDelta, EventToolCallDone:
			// Only answer output commits the stream: a retry or fallback
			// would otherwise duplicate text the user already read, or run a
			// tool call twice.
			committed = true
		}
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
