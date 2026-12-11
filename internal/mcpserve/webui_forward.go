package mcpserve

// Forwarding to the integrating site's internal event sink, per the
// admin-console contract (§7.1 feedback, §7.4 hot questions). The sink is the
// co-located site backend (tos-mcpd) listening on loopback; its /internal/*
// endpoints are never exposed through the public proxy and authenticate with
// a machine token sent as X-Internal-Token.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// webFeedbackBodyLimit caps one /api/feedback request body (contract 7.1).
	webFeedbackBodyLimit = 8 << 10
	// webFeedbackPerIPPerHour bounds feedback submissions per client address
	// per hour: comfortably above what a person sends, far below what a script
	// needs to bury the site's digest.
	webFeedbackPerIPPerHour = 5
	// webFeedbackGateKeys bounds the hourly gate's table. Past it the gate
	// fails closed: spoofed-address floods must not grow memory without bound.
	webFeedbackGateKeys = 8192
	// webFeedbackTextRunes truncates the forwarded free-text fields (note,
	// question_excerpt, and the question itself). The page enforces the same
	// bound; this is the server-side guarantee.
	webFeedbackTextRunes = 200
	// webFeedbackTools bounds the forwarded tool-name list: at most this many
	// entries of webFeedbackToolRunes runes each.
	webFeedbackTools     = 10
	webFeedbackToolRunes = 64
	// webForwardTimeout bounds one internal forward. Feedback is synchronous
	// (the visitor sees the outcome); questions are fire-and-forget. Neither
	// is ever retried.
	webForwardTimeout = 5 * time.Second
)

// webFeedbackReasons is the reason whitelist from the contract (§6.8/§7.1).
var webFeedbackReasons = map[string]bool{
	"wrong": true, "outdated": true, "incomplete": true, "format": true, "other": true,
}

// hourGate is a per-key fixed-window hourly counter for low-volume write
// paths. Unlike the per-minute burst limiter it keeps its own tiny table and
// fails closed when that table is full, so a flood of distinct (possibly
// spoofed) keys cannot grow memory or bypass counting.
type hourGate struct {
	mu    sync.Mutex
	limit int
	slots map[string]hourGateSlot
}

type hourGateSlot struct {
	window int64 // unix hour the count belongs to
	count  int
}

func newHourGate(limit int) *hourGate {
	return &hourGate{limit: limit, slots: make(map[string]hourGateSlot)}
}

// allow records one attempt by key and reports whether it fits the window.
// The second return is the RetryAfter hint in seconds.
func (g *hourGate) allow(key string, now time.Time) (bool, int) {
	if g == nil || g.limit <= 0 {
		return true, 0
	}
	window := now.Unix() / 3600
	retry := int(3600 - now.Unix()%3600)
	if retry < 1 {
		retry = 1
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	slot, ok := g.slots[key]
	if !ok && len(g.slots) >= webFeedbackGateKeys {
		// Reclaim slots from past windows before failing closed. The cap bounds
		// memory; it must not become a lifetime lockout, because a one-off
		// flood can supply thousands of distinct keys (an IPv6 /48 alone
		// yields 65k /64s) and long-lived traffic accumulates them too.
		for k, old := range g.slots {
			if old.window != window {
				delete(g.slots, k)
			}
		}
		if len(g.slots) >= webFeedbackGateKeys {
			return false, retry
		}
	}
	if slot.window != window {
		slot = hourGateSlot{window: window}
	}
	if slot.count >= g.limit {
		g.slots[key] = slot
		return false, retry
	}
	slot.count++
	g.slots[key] = slot
	return true, 0
}

// handleWebFeedback forwards one piece of chat feedback to the site's
// internal sink (contract §7.1): same-origin POST with the visitor cookie
// (anonymous allowed under the page's usual rules), a strict body schema, a
// per-address hourly brake, and a synchronous forward carrying the machine
// token and the visitor's validated address. The site records it; this
// service stores nothing.
func (s *Server) handleWebFeedback(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	if !webPostAllowed(w, r) {
		return
	}
	sess, ok := s.resolveWebSession(w, r)
	if !ok {
		return
	}
	web := s.deps.WebUI
	if web.InternalToken == "" {
		s.logger.Printf("webui: feedback forwarding is disabled (no internal token in %s)", web.InternalTokenEnv)
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "upstream_unavailable", Message: "feedback could not be recorded; retry later"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, webFeedbackBodyLimit)
	var in struct {
		ConversationID  string   `json:"conversation_id"`
		Rating          int      `json:"rating"`
		Reason          string   `json:"reason"`
		Note            string   `json:"note"`
		QuestionExcerpt string   `json:"question_excerpt"`
		Tools           []string `json:"tools"`
		TurnMs          int      `json:"turn_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "request body must be a JSON feedback object"})
		return
	}
	if in.Rating != 1 && in.Rating != -1 {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "rating must be 1 or -1"})
		return
	}
	reason := strings.TrimSpace(in.Reason)
	if reason != "" && !webFeedbackReasons[reason] {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "reason must be one of wrong, outdated, incomplete, format, other"})
		return
	}
	convID := strings.TrimSpace(in.ConversationID)
	if convID != "" && !validConversationID(convID) {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "conversation_id is not a conversation id"})
		return
	}
	// The brake runs after validation (invalid bodies cost the sender
	// nothing) and is keyed by the address, so rotating the visitor cookie
	// never resets it.
	ip := ""
	if addr, ok := s.webRequestIP(r); ok {
		ip = addr
		if ok, retry := s.webFeedbackGate.allow(webIPQuotaKey(addr), s.now()); !ok {
			writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too much feedback; retry later", RetryAfter: retry})
			return
		}
	} else {
		s.noteWebIPUnknown(r)
	}
	userID := 0
	if sess.LoggedIn {
		if n, err := strconv.Atoi(sess.UserID); err == nil {
			userID = n
		}
	}
	turnMs := in.TurnMs
	if turnMs < 0 {
		turnMs = 0
	}
	payload := map[string]any{
		"user_id":          userID,
		"conversation_id":  convID,
		"rating":           in.Rating,
		"reason":           reason,
		"note":             truncateWebRunes(strings.TrimSpace(in.Note), webFeedbackTextRunes),
		"question_excerpt": truncateWebRunes(strings.TrimSpace(in.QuestionExcerpt), webFeedbackTextRunes),
		"tools":            sanitizeWebFeedbackTools(in.Tools),
		"turn_ms":          turnMs,
	}
	if err := s.postWebInternal("/internal/feedback", ip, payload); err != nil {
		s.logger.Printf("webui: feedback forward failed: %v", err)
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "upstream_unavailable", Message: "feedback could not be recorded; retry later"})
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// forwardWebQuestion reports one /api/ask question to the site's internal
// sink (contract §7.4). It runs detached: the caller never waits, nothing is
// logged on failure (a sink outage must not flood the log per question), and
// no user or address association is attached — the site normalizes and
// aggregates on its side.
func (s *Server) forwardWebQuestion(text string) {
	web := s.deps.WebUI
	if web.InternalToken == "" {
		return
	}
	question := truncateWebRunes(strings.TrimSpace(text), webFeedbackTextRunes)
	if question == "" {
		return
	}
	payload := map[string]any{"question": question}
	go func() {
		_ = s.postWebInternal("/internal/question", "", payload)
	}()
}

// postWebInternal POSTs one JSON event to the site's internal sink. The
// request is detached from the visitor's connection (bounded only by
// webForwardTimeout): a browser that navigates away must not abort a feedback
// write it already sent. clientIP, when non-empty, is sent as the single
// X-Forwarded-For value so the site can attribute the event; it is always an
// address webRequestIP validated and normalized.
func (s *Server) postWebInternal(path, clientIP string, payload map[string]any) error {
	web := s.deps.WebUI
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), webForwardTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(web.InternalURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build %s request: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", web.InternalToken)
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	// Never follow redirects, matching the session-check client: a 3xx from
	// whatever answers at InternalURL would re-send the machine token — and on
	// 307/308 the feedback body — to the Location host, which was never meant
	// to receive them. A 3xx therefore fails the forward like any other
	// non-2xx status.
	client := &http.Client{
		Timeout: webForwardTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("post %s: unexpected status %d", path, resp.StatusCode)
	}
	return nil
}

// truncateWebRunes cuts s to at most n runes without splitting a UTF-8
// sequence.
func truncateWebRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// sanitizeWebFeedbackTools normalizes the tool-name list: trimmed, empties
// dropped, at most webFeedbackTools entries of webFeedbackToolRunes runes.
// Always returns a non-nil slice so the forwarded JSON carries [] not null.
func sanitizeWebFeedbackTools(tools []string) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		t = truncateWebRunes(strings.TrimSpace(t), webFeedbackToolRunes)
		if t == "" {
			continue
		}
		out = append(out, t)
		if len(out) >= webFeedbackTools {
			break
		}
	}
	return out
}
