package mcpserve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/store"
)

const (
	// webConversationsLimit is the default page size of one history listing.
	webConversationsLimit = 50
	// webConversationsMaxLimit caps the page size the list endpoint accepts;
	// a larger (or non-positive) limit is a bad request, not a silent clamp.
	webConversationsMaxLimit = 100
	// webConversationsMaxQueryRunes bounds the search query q; longer input is
	// truncated to this many runes (same budget as the admin conversation log).
	webConversationsMaxQueryRunes = 100
	// webConversationTitleRunes mirrors the agent's stored title budget: the
	// title is the first user message collapsed to one line and cut to this
	// many runes (with an ellipsis taking the last slot when it is cut).
	webConversationTitleRunes = 60
	// webConversationPatchMaxBytes bounds PATCH /api/conversations/{id} and
	// the body read of POST /api/conversations/{id}/rewind.
	webConversationPatchMaxBytes = 16 << 10
)

type webConversationJSON struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	ArchivedAt string `json:"archived_at,omitempty"`
}

// webConversationListJSON is GET /api/conversations' response. total counts
// the matching conversations (one per conversation id) before pagination;
// has_more reports whether a further page exists after this one.
type webConversationListJSON struct {
	Conversations []webConversationJSON `json:"conversations"`
	Total         int                   `json:"total"`
	HasMore       bool                  `json:"has_more"`
	Limit         int                   `json:"limit"`
	Offset        int                   `json:"offset"`
}

type webConversationMessageJSON struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	CreatedAt string `json:"created_at"`
}

type webConversationDetailJSON struct {
	ID         string                       `json:"id"`
	Title      string                       `json:"title"`
	CreatedAt  string                       `json:"created_at"`
	UpdatedAt  string                       `json:"updated_at"`
	ArchivedAt string                       `json:"archived_at,omitempty"`
	Messages   []webConversationMessageJSON `json:"messages"`
}

// webConversationTitle keeps titles to one line of at most
// webConversationTitleRunes runes, matching what the agent stores from the
// first user message.
func webConversationTitle(title string) string {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" || utf8.RuneCountInString(title) <= webConversationTitleRunes {
		return title
	}
	return string([]rune(title)[:webConversationTitleRunes-1]) + "…"
}

func webRFC3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func webOptionalRFC3339(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return webRFC3339(*t)
}

func parseWebConversationFilter(raw string) (store.WebConversationFilter, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "false", "0", "active":
		return store.WebConversationsActive, true
	case "true", "1", "only", "archived":
		return store.WebConversationsArchived, true
	case "all":
		return store.WebConversationsAll, true
	default:
		return store.WebConversationsActive, false
	}
}

// handleWebConversations lists the caller's own conversations, newest first.
// The identity is the same one /api/ask uses (signed-in member or the
// anonymous go_agent_web visitor), so a visitor can only ever see their own
// history; an unknown or empty one answers an empty array.
//
// Query: archived (existing active/archived/all forms), q (optional search
// over the conversation's titles and every message body; trimmed and
// truncated to webConversationsMaxQueryRunes runes), limit (1..100, default
// 50) and offset (>= 0, default 0). A malformed limit or offset, or an unknown
// archived value, answers 400 bad_request. The response carries the page plus
// total (matching conversations before pagination), has_more, limit and
// offset; with no new parameters the conversations array is what it always
// was.
func (s *Server) handleWebConversations(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("webui conversations panic: %v\n%s", p, debug.Stack())
			writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversations are unavailable; retry shortly"})
		}
	}()
	sess, ok := s.resolveWebSession(w, r)
	if !ok {
		return
	}
	id := Identity{Client: WebUIClient, Guest: sess.Guest}
	if ok, retry := s.limiter.allow(id, s.now(), s.deps.Limits.PerGuestPerMinute); !ok {
		writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry})
		return
	}
	params := r.URL.Query()
	filter, validFilter := parseWebConversationFilter(params.Get("archived"))
	if !validFilter {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "archived must be true, false, or all"})
		return
	}
	limit := webConversationsLimit
	if raw := strings.TrimSpace(params.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > webConversationsMaxLimit {
			writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: fmt.Sprintf("limit must be an integer between 1 and %d", webConversationsMaxLimit)})
			return
		}
		limit = n
	}
	offset := 0
	if raw := strings.TrimSpace(params.Get("offset")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "offset must be an integer of at least 0"})
			return
		}
		offset = n
	}
	query := strings.TrimSpace(params.Get("q"))
	if utf8.RuneCountInString(query) > webConversationsMaxQueryRunes {
		query = string([]rune(query)[:webConversationsMaxQueryRunes])
	}
	list, total, err := s.deps.Store.ListWebConversationsPage(r.Context(), SessionSource, WebUIClient, sess.Guest, filter, query, limit, offset)
	if err != nil {
		s.logger.Printf("webui: list conversations: %v", err)
		writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversations are unavailable; retry shortly"})
		return
	}
	out := make([]webConversationJSON, 0, len(list))
	for _, c := range list {
		out = append(out, webConversationJSON{
			ID:         c.ID,
			Title:      webConversationTitle(c.Title),
			CreatedAt:  webRFC3339(c.CreatedAt),
			UpdatedAt:  webRFC3339(c.UpdatedAt),
			ArchivedAt: webOptionalRFC3339(c.ArchivedAt),
		})
	}
	// Guard the offset comparison first: an offset past the end can be huge
	// and must not overflow when the page length is added.
	hasMore := offset < total && offset+len(out) < total
	writeJSON(w, webConversationListJSON{
		Conversations: out,
		Total:         total,
		HasMore:       hasMore,
		Limit:         limit,
		Offset:        offset,
	})
}

func (s *Server) prepareWebConversationRequest(w http.ResponseWriter, r *http.Request) (webSession, string, bool) {
	sess, ok := s.resolveWebSession(w, r)
	if !ok {
		return webSession{}, "", false
	}
	id := Identity{Client: WebUIClient, Guest: sess.Guest}
	if ok, retry := s.limiter.allow(id, s.now(), s.deps.Limits.PerGuestPerMinute); !ok {
		writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry})
		return webSession{}, "", false
	}
	conv := strings.TrimSpace(r.PathValue("id"))
	if !validConversationID(conv) {
		// A malformed id cannot belong to anyone; answer exactly like an id
		// owned by someone else so nothing distinguishes the two.
		writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
		return webSession{}, "", false
	}
	return sess, conv, true
}

// handleWebConversation returns one conversation with its user/assistant
// messages. Ownership is part of the lookup: someone else's conversation id
// answers 404, never 403, so the endpoint cannot be used to probe for ids.
func (s *Server) handleWebConversation(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("webui conversation panic: %v\n%s", p, debug.Stack())
			writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation is unavailable; retry shortly"})
		}
	}()
	sess, conv, ok := s.prepareWebConversationRequest(w, r)
	if !ok {
		return
	}
	row, archivedAt, msgs, err := s.deps.Store.GetWebConversationWithStatus(r.Context(), SessionSource, WebUIClient, sess.Guest, conv)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
			return
		}
		s.logger.Printf("webui: get conversation: %v", err)
		writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation is unavailable; retry shortly"})
		return
	}
	out := make([]webConversationMessageJSON, 0, len(msgs))
	for _, m := range msgs {
		// Tool traffic and compression summaries never reach the page: only the
		// original user questions and the assistant's replies do, in seq order.
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		if m.Role == "assistant" && strings.TrimSpace(m.Content) == "" {
			// A pure tool-call assistant step has no reply text.
			continue
		}
		out = append(out, webConversationMessageJSON{
			Role:      m.Role,
			Content:   m.Content,
			CreatedAt: webRFC3339(m.CreatedAt),
		})
	}
	writeJSON(w, webConversationDetailJSON{
		ID:         conv,
		Title:      webConversationTitle(row.Title),
		CreatedAt:  webRFC3339(row.CreatedAt),
		UpdatedAt:  webRFC3339(row.UpdatedAt),
		ArchivedAt: webOptionalRFC3339(archivedAt),
		Messages:   out,
	})
}

type webConversationPatchInput struct {
	Archived *bool `json:"archived"`
}

// handleWebConversationUpdate archives or unarchives one owned conversation.
func (s *Server) handleWebConversationUpdate(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("webui conversation update panic: %v\n%s", p, debug.Stack())
			writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation update failed; retry shortly"})
		}
	}()
	if !webPostAllowed(w, r) {
		return
	}
	sess, conv, ok := s.prepareWebConversationRequest(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, webConversationPatchMaxBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "invalid request body"})
		return
	}
	if len(body) > webConversationPatchMaxBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, errorPayload{Code: "body_too_large", Message: "request body is too large"})
		return
	}
	var in webConversationPatchInput
	if err := json.Unmarshal(body, &in); err != nil || in.Archived == nil {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "archived boolean is required"})
		return
	}
	archivedAt, err := s.deps.Store.SetWebConversationArchived(r.Context(), SessionSource, WebUIClient, sess.Guest, conv, *in.Archived, s.now())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
			return
		}
		s.logger.Printf("webui: archive conversation: %v", err)
		writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation update failed; retry shortly"})
		return
	}
	resp := map[string]any{
		"id":       conv,
		"archived": *in.Archived,
	}
	if archivedAt != nil {
		resp["archived_at"] = webRFC3339(*archivedAt)
	}
	writeJSON(w, resp)
}

// handleWebConversationDelete permanently deletes one owned conversation and
// all of its messages.
func (s *Server) handleWebConversationDelete(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("webui conversation delete panic: %v\n%s", p, debug.Stack())
			writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation deletion failed; retry shortly"})
		}
	}()
	if !webOriginAllowed(w, r) {
		return
	}
	sess, conv, ok := s.prepareWebConversationRequest(w, r)
	if !ok {
		return
	}
	if err := s.deps.Store.DeleteWebConversation(r.Context(), SessionSource, WebUIClient, sess.Guest, conv); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
			return
		}
		s.logger.Printf("webui: delete conversation: %v", err)
		writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation deletion failed; retry shortly"})
		return
	}
	writeJSON(w, map[string]any{
		"id":      conv,
		"deleted": true,
	})
}

// handleWebConversationRewind removes the newest user turn from one owned
// conversation (the last user message and every message after it, across all
// of the conversation's sessions) so the page can regenerate the answer or
// edit and resend the question under the same conversation id.
//
// It accepts the same request checks as PATCH (Content-Type application/json
// and same-host Origin); the JSON body may be empty or {} and is bounded like
// PATCH's. Responses: 200 {"ok":true,"removed":N,"conversation_id":id};
// 404 not_found for an unknown or foreign conversation; 409 no_turn when the
// conversation exists but has no user message to remove.
func (s *Server) handleWebConversationRewind(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("webui conversation rewind panic: %v\n%s", p, debug.Stack())
			writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation rewind failed; retry shortly"})
		}
	}()
	if !webPostAllowed(w, r) {
		return
	}
	sess, conv, ok := s.prepareWebConversationRequest(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, webConversationPatchMaxBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "invalid request body"})
		return
	}
	if len(body) > webConversationPatchMaxBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, errorPayload{Code: "body_too_large", Message: "request body is too large"})
		return
	}
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 {
		var in struct{}
		if err := json.Unmarshal(trimmed, &in); err != nil {
			writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "request body must be empty or a JSON object"})
			return
		}
	}
	removed, err := s.deps.Store.RewindWebConversation(r.Context(), SessionSource, WebUIClient, sess.Guest, conv)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
		case errors.Is(err, store.ErrNoUserTurn):
			writeJSONError(w, http.StatusConflict, errorPayload{Code: "no_turn", Message: "the conversation has no user message to remove"})
		default:
			s.logger.Printf("webui: rewind conversation: %v", err)
			writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation rewind failed; retry shortly"})
		}
		return
	}
	writeJSON(w, map[string]any{
		"ok":              true,
		"removed":         removed,
		"conversation_id": conv,
	})
}
