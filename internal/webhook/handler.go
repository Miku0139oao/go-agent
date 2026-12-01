package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Handler serves POST /hooks/{name}.
type Handler struct {
	hooks  map[string]Hook
	bearer string
	skew   time.Duration
	rate   int
	runner Runner
	now    func() time.Time
	logger *slog.Logger

	baseCtx context.Context
	cancel  context.CancelFunc

	mu       sync.Mutex
	inFlight map[string]struct{}
	windows  map[string]*rateWindow
	running  int
	drained  chan struct{}
}

// rateWindow tracks one hook's fixed-window request count.
type rateWindow struct {
	start time.Time
	count int
}

// HandlerConfig configures a Handler.
type HandlerConfig struct {
	Config Config
	Runner Runner
	Now    func() time.Time
	Logger *slog.Logger
}

// NewHandler validates and builds a Handler.
func NewHandler(cfg HandlerConfig) (*Handler, error) {
	if cfg.Runner == nil {
		return nil, errors.New("webhook: runner is required")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	hooks := make(map[string]Hook, len(cfg.Config.Hooks))
	for _, hook := range cfg.Config.Hooks {
		if hook.Name == "" {
			return nil, errors.New("webhook: hook with an empty name")
		}
		if _, dup := hooks[hook.Name]; dup {
			return nil, errors.New("webhook: duplicate hook " + hook.Name)
		}
		hooks[hook.Name] = hook
	}
	rate := cfg.Config.RateLimitPerMinute
	if rate <= 0 {
		rate = 30
	}
	skew := cfg.Config.TimestampSkew
	if skew <= 0 {
		skew = 5 * time.Minute
	}
	baseCtx, cancel := context.WithCancel(context.Background())
	return &Handler{
		hooks:    hooks,
		bearer:   strings.TrimSpace(cfg.Config.BearerToken),
		skew:     skew,
		rate:     rate,
		runner:   cfg.Runner,
		now:      now,
		logger:   logger,
		baseCtx:  baseCtx,
		cancel:   cancel,
		inFlight: make(map[string]struct{}, len(hooks)),
		windows:  make(map[string]*rateWindow, len(hooks)),
	}, nil
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, ok := hookNameFromPath(r.URL.Path)
	if !ok {
		writeJSON(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	hook, ok := h.hooks[name]
	if !ok {
		writeJSON(w, http.StatusNotFound, "not found")
		return
	}
	if !h.checkBearer(r) {
		writeJSON(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	body, ok := h.readBody(w, r, hook)
	if !ok {
		return
	}

	timestamp := strings.TrimSpace(r.Header.Get("X-Webhook-Timestamp"))
	if timestamp != "" {
		if !h.checkTimestamp(timestamp) {
			writeJSON(w, http.StatusUnauthorized, "unauthorized")
			return
		}
	}
	if !h.checkSignatures(hook, r, body, timestamp) {
		writeJSON(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	if retryAfter, allowed := h.checkRate(hook.Name); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}
	if !h.startRun(hook.Name) {
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusConflict, "hook is busy")
		return
	}

	event := h.buildEvent(hook, r, body)
	go h.runHook(hook, event)

	writeAccepted(w, hook.Name)
}

// hookNameFromPath extracts the single segment after "/hooks/".
func hookNameFromPath(path string) (string, bool) {
	rest, found := strings.CutPrefix(path, "/hooks/")
	if !found || rest == "" || strings.Contains(rest, "/") {
		return "", false
	}
	return rest, true
}

// checkBearer enforces the optional bearer token with a constant-time compare.
func (h *Handler) checkBearer(r *http.Request) bool {
	if h.bearer == "" {
		return true
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	token, found := strings.CutPrefix(auth, "Bearer ")
	if !found {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(h.bearer)) == 1
}

// readBody enforces the per-hook body cap and reads the payload. It writes the
// error response itself and reports whether the request may continue.
func (h *Handler) readBody(w http.ResponseWriter, r *http.Request, hook Hook) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, hook.MaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, "request body too large")
			return nil, false
		}
		writeJSON(w, http.StatusBadRequest, "cannot read body")
		return nil, false
	}
	if len(body) == 0 {
		writeJSON(w, http.StatusBadRequest, "empty body")
		return nil, false
	}
	return body, true
}

// checkTimestamp verifies the optional X-Webhook-Timestamp against the skew
// window, rejecting future timestamps outside it too.
func (h *Handler) checkTimestamp(raw string) bool {
	seconds, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return false
	}
	diff := h.now().Unix() - seconds
	if diff < 0 {
		diff = -diff
	}
	return time.Duration(diff)*time.Second <= h.skew
}

// checkSignatures enforces the HMAC headers. The GitHub-style header always
// signs the raw body; the generic header also signs the timestamp (Stripe
// style) when one is present. A timestamp without a generic signature is
// rejected, because the GitHub header does not cover it.
func (h *Handler) checkSignatures(hook Hook, r *http.Request, body []byte, timestamp string) bool {
	hubSig := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
	genericSig := strings.TrimSpace(r.Header.Get("X-Webhook-Signature"))
	if hubSig == "" && genericSig == "" {
		return false
	}
	if timestamp != "" && genericSig == "" {
		// The timestamp would otherwise be unauthenticated.
		return false
	}
	if hubSig != "" {
		digest, found := strings.CutPrefix(hubSig, "sha256=")
		if !found || !verifyDigest(digest, hook.Secret, body) {
			return false
		}
	}
	if genericSig != "" {
		digest := strings.TrimPrefix(genericSig, "sha256=")
		payload := body
		if timestamp != "" {
			payload = []byte(timestamp + "." + string(body))
		}
		if !verifyDigest(digest, hook.Secret, payload) {
			return false
		}
	}
	return true
}

// verifyDigest compares one hex HMAC-SHA256 digest with the expected value in
// constant time.
func verifyDigest(digest string, secret, payload []byte) bool {
	provided, err := hex.DecodeString(strings.TrimSpace(digest))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(payload)
	return hmac.Equal(provided, mac.Sum(nil))
}

// checkRate enforces the per-hook fixed 60-second window. It returns the
// Retry-After seconds when the request is refused.
func (h *Handler) checkRate(name string) (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	window := h.windows[name]
	if window == nil || now.Sub(window.start) >= time.Minute || now.Before(window.start) {
		h.windows[name] = &rateWindow{start: now, count: 1}
		return 0, true
	}
	if window.count >= h.rate {
		retry := int(math.Ceil(window.start.Add(time.Minute).Sub(now).Seconds()))
		if retry < 1 {
			retry = 1
		}
		return retry, false
	}
	window.count++
	return 0, true
}

// startRun claims the per-hook single-flight slot.
func (h *Handler) startRun(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, busy := h.inFlight[name]; busy {
		return false
	}
	h.inFlight[name] = struct{}{}
	if h.running == 0 {
		h.drained = make(chan struct{})
	}
	h.running++
	return true
}

// finishRun releases the single-flight slot and wakes Drain waiters when the
// last in-flight run finishes.
func (h *Handler) finishRun(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.inFlight, name)
	h.running--
	if h.running <= 0 && h.drained != nil {
		close(h.drained)
		h.drained = nil
	}
}

// buildEvent converts the request into the template's whitelisted view.
func (h *Handler) buildEvent(hook Hook, r *http.Request, body []byte) Event {
	event := Event{
		Hook:        hook.Name,
		ReceivedAt:  h.now(),
		ContentType: strings.TrimSpace(r.Header.Get("Content-Type")),
		EventType:   firstNonEmpty(r.Header.Get("X-GitHub-Event"), r.Header.Get("X-Event-Type")),
		DeliveryID:  firstNonEmpty(r.Header.Get("X-GitHub-Delivery"), r.Header.Get("X-Webhook-ID")),
		BodyBytes:   int64(len(body)),
	}
	event.Body, event.Truncated = truncatePayload(body, hook.MaxPayloadBytes)
	return event
}

// runHook executes one accepted event in the background.
func (h *Handler) runHook(hook Hook, event Event) {
	defer h.finishRun(hook.Name)
	defer func() {
		if p := recover(); p != nil {
			// A Runner implementation must not panic; never let it take down
			// the HTTP server goroutine.
			h.logger.Error("webhook run panicked", "hook", hook.Name, "panic", p)
		}
	}()

	result := h.runner.Run(h.baseCtx, hook, event)
	h.logger.Info("webhook run finished",
		"hook", hook.Name, "status", result.Status, "duration", result.Duration)
}

// Drain waits for in-flight runs to finish or for ctx to expire. Waiters share
// one channel per running batch, so an expired Drain leaves no goroutine
// behind — unlike a per-call sync.WaitGroup wait, whose abandoned waiter would
// race with the next Add.
func (h *Handler) Drain(ctx context.Context) error {
	h.mu.Lock()
	drained := h.drained
	h.mu.Unlock()
	if drained == nil {
		return nil
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close cancels the base context shared by in-flight runs.
func (h *Handler) Close() {
	if h.cancel != nil {
		h.cancel()
	}
}

// writeJSON writes one small JSON error response without leaking internals.
func writeJSON(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// writeAccepted acknowledges an event that is now running.
func writeAccepted(w http.ResponseWriter, hook string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{"hook": hook, "status": "accepted"})
}

// firstNonEmpty returns the first non-empty trimmed value.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
