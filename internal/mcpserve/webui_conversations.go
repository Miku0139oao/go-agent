package mcpserve

import (
	"errors"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/store"
)

const (
	// webConversationsLimit caps one history listing.
	webConversationsLimit = 50
	// webConversationTitleRunes mirrors the agent's stored title budget: the
	// title is the first user message collapsed to one line and cut to this
	// many runes (with an ellipsis taking the last slot when it is cut).
	webConversationTitleRunes = 60
)

type webConversationJSON struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type webConversationMessageJSON struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	CreatedAt string `json:"created_at"`
}

type webConversationDetailJSON struct {
	ID        string                       `json:"id"`
	Title     string                       `json:"title"`
	CreatedAt string                       `json:"created_at"`
	UpdatedAt string                       `json:"updated_at"`
	Messages  []webConversationMessageJSON `json:"messages"`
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

// handleWebConversations lists the caller's own conversations, newest first.
// The identity is the same one /api/ask uses (signed-in member or the
// anonymous go_agent_web visitor), so a visitor can only ever see their own
// history; an unknown or empty one answers an empty array.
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
	list, err := s.deps.Store.ListWebConversations(r.Context(), SessionSource, WebUIClient, sess.Guest, webConversationsLimit)
	if err != nil {
		s.logger.Printf("webui: list conversations: %v", err)
		writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversations are unavailable; retry shortly"})
		return
	}
	out := make([]webConversationJSON, 0, len(list))
	for _, c := range list {
		out = append(out, webConversationJSON{
			ID:        c.ID,
			Title:     webConversationTitle(c.Title),
			CreatedAt: webRFC3339(c.CreatedAt),
			UpdatedAt: webRFC3339(c.UpdatedAt),
		})
	}
	writeJSON(w, map[string]any{"conversations": out})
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
	sess, ok := s.resolveWebSession(w, r)
	if !ok {
		return
	}
	id := Identity{Client: WebUIClient, Guest: sess.Guest}
	if ok, retry := s.limiter.allow(id, s.now(), s.deps.Limits.PerGuestPerMinute); !ok {
		writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry})
		return
	}
	conv := strings.TrimSpace(r.PathValue("id"))
	if !validConversationID(conv) {
		// A malformed id cannot belong to anyone; answer exactly like an id
		// owned by someone else so nothing distinguishes the two.
		writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
		return
	}
	row, msgs, err := s.deps.Store.GetWebConversation(r.Context(), SessionSource, WebUIClient, sess.Guest, conv)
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
		ID:        conv,
		Title:     webConversationTitle(row.Title),
		CreatedAt: webRFC3339(row.CreatedAt),
		UpdatedAt: webRFC3339(row.UpdatedAt),
		Messages:  out,
	})
}
