package mcpserve

// Operator-only web conversation log (admin console).
//
// GET /internal/admin/conversations        every web conversation, newest first
// GET /internal/admin/conversations/{id}   one conversation's full transcript
//
// These endpoints exist for the co-located site backend (tos-mcpd) behind the
// admin console's read-only "使用者對話紀錄" page: the site backend
// authenticates the administrator and forwards the request here. They are
// machine-token guarded exactly like /internal/expert-calibrate — a caller
// must present X-Internal-Token matching WebUI.InternalToken, and an unset
// token fails closed. Nothing here mutates state, and the transcript is the
// stored conversation as the model saw it: user messages, assistant text and
// tool calls with their results.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/store"
)

const (
	// AdminConversationsPath is the internal admin conversation-log list
	// route; the detail route appends "/{id}" (the session id of the
	// conversation's newest session row).
	AdminConversationsPath = "/internal/admin/conversations"

	adminConversationsDefaultLimit  = 50
	adminConversationsMaxLimit      = 100
	adminConversationsMaxQueryRunes = 100
	adminConversationsMaxIDRunes    = 64
)

type adminConversationSummaryJSON struct {
	SessionID         string `json:"session_id"`
	ConversationID    string `json:"conversation_id"`
	Guest             string `json:"guest"`
	Kind              string `json:"kind"`
	Title             string `json:"title"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
	ArchivedAt        string `json:"archived_at,omitempty"`
	MessageCount      int    `json:"message_count"`
	UserMessages      int    `json:"user_messages"`
	AssistantMessages int    `json:"assistant_messages"`
	ToolMessages      int    `json:"tool_messages"`
	InputTokens       int    `json:"input_tokens"`
	OutputTokens      int    `json:"output_tokens"`
	CacheReadTokens   int    `json:"cache_read_tokens"`
}

type adminConversationListJSON struct {
	Conversations []adminConversationSummaryJSON `json:"conversations"`
	Total         int                            `json:"total"`
	Limit         int                            `json:"limit"`
	Offset        int                            `json:"offset"`
}

type adminConversationToolCallJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type adminConversationMessageJSON struct {
	Seq        int                             `json:"seq"`
	Role       string                          `json:"role"`
	Content    string                          `json:"content"`
	CreatedAt  string                          `json:"created_at"`
	Compressed bool                            `json:"compressed,omitempty"`
	ToolName   string                          `json:"tool_name,omitempty"`
	ToolCallID string                          `json:"tool_call_id,omitempty"`
	ToolCalls  []adminConversationToolCallJSON `json:"tool_calls,omitempty"`
}

type adminConversationDetailJSON struct {
	SessionID         string                         `json:"session_id"`
	ConversationID    string                         `json:"conversation_id"`
	Guest             string                         `json:"guest"`
	Kind              string                         `json:"kind"`
	Title             string                         `json:"title"`
	Provider          string                         `json:"provider"`
	Model             string                         `json:"model"`
	CreatedAt         string                         `json:"created_at"`
	UpdatedAt         string                         `json:"updated_at"`
	ArchivedAt        string                         `json:"archived_at,omitempty"`
	MessageCount      int                            `json:"message_count"`
	UserMessages      int                            `json:"user_messages"`
	AssistantMessages int                            `json:"assistant_messages"`
	ToolMessages      int                            `json:"tool_messages"`
	InputTokens       int                            `json:"input_tokens"`
	OutputTokens      int                            `json:"output_tokens"`
	CacheReadTokens   int                            `json:"cache_read_tokens"`
	Messages          []adminConversationMessageJSON `json:"messages"`
}

// adminWebGuestKind classifies the guest segment of a webui external chat id:
// "member" for signed-in members (u_<hash>), "anon" for anonymous visitors
// (a_<cookie>), and "unknown" for anything else.
func adminWebGuestKind(guest string) string {
	switch {
	case strings.HasPrefix(guest, webMemberPrefix):
		return "member"
	case strings.HasPrefix(guest, webAnonymousPrefix):
		return "anon"
	default:
		return "unknown"
	}
}

func adminConversationSummaryFromStore(c store.WebConversationAdminSummary) adminConversationSummaryJSON {
	return adminConversationSummaryJSON{
		SessionID:         c.SessionID,
		ConversationID:    c.ConversationID,
		Guest:             c.Guest,
		Kind:              adminWebGuestKind(c.Guest),
		Title:             webConversationTitle(c.Title),
		CreatedAt:         webRFC3339(c.CreatedAt),
		UpdatedAt:         webRFC3339(c.UpdatedAt),
		ArchivedAt:        webOptionalRFC3339(c.ArchivedAt),
		MessageCount:      c.MessageCount,
		UserMessages:      c.UserMessages,
		AssistantMessages: c.AssistantMessages,
		ToolMessages:      c.ToolMessages,
		InputTokens:       c.InputTokens,
		OutputTokens:      c.OutputTokens,
		CacheReadTokens:   c.CacheReadTokens,
	}
}

// validAdminConversationID keeps the path segment to the shape of a session
// id (UUID): non-empty, bounded, and free of path or quote characters.
func validAdminConversationID(id string) bool {
	if id == "" || utf8.RuneCountInString(id) > adminConversationsMaxIDRunes {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// handleInternalAdminConversations serves GET /internal/admin/conversations.
// Query: kind (member|anon|all, default all), q (title/message search),
// limit (1-100, default 50), offset (default 0).
func (s *Server) handleInternalAdminConversations(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, errorPayload{Code: "unavailable", Message: "the conversation store is not configured"})
		return
	}
	q := r.URL.Query()
	limit := adminConversationsDefaultLimit
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > adminConversationsMaxLimit {
		limit = adminConversationsMaxLimit
	}
	offset := 0
	if v := strings.TrimSpace(q.Get("offset")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			offset = n
		}
	}
	kind := strings.ToLower(strings.TrimSpace(q.Get("kind")))
	switch kind {
	case "", "all":
		kind = ""
	case "member", "anon":
	default:
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "kind must be member, anon, or omitted"})
		return
	}
	query := strings.TrimSpace(q.Get("q"))
	if utf8.RuneCountInString(query) > adminConversationsMaxQueryRunes {
		query = string([]rune(query)[:adminConversationsMaxQueryRunes])
	}
	list, total, err := s.deps.Store.ListWebConversationsAdmin(r.Context(), SessionSource, WebUIClient, store.WebConversationAdminFilter{
		Kind:   kind,
		Query:  query,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		s.logger.Printf("admin conversations: list: %v", err)
		writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation log is unavailable"})
		return
	}
	out := adminConversationListJSON{
		Conversations: make([]adminConversationSummaryJSON, 0, len(list)),
		Total:         total,
		Limit:         limit,
		Offset:        offset,
	}
	for _, c := range list {
		out.Conversations = append(out.Conversations, adminConversationSummaryFromStore(c))
	}
	writeJSON(w, out)
}

// handleInternalAdminConversationDetail serves
// GET /internal/admin/conversations/{id} with the full transcript.
func (s *Server) handleInternalAdminConversationDetail(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, errorPayload{Code: "unavailable", Message: "the conversation store is not configured"})
		return
	}
	id := r.PathValue("id")
	if !validAdminConversationID(id) {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "invalid conversation id"})
		return
	}
	sess, err := s.deps.Store.GetSession(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
			return
		}
		s.logger.Printf("admin conversations: session %s: %v", id, err)
		writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation is unavailable"})
		return
	}
	// Only browser conversations of the web UI are part of this log; other
	// sessions (gateway chats, subagents, CLI) stay out of reach even when
	// their ids are known.
	guest, conv, ok := store.SplitWebExternalChatID(sess.ExternalChatID)
	if sess.Source != SessionSource || !ok || !strings.HasPrefix(sess.ExternalChatID, WebUIClient+"|") {
		writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
		return
	}
	msgs, err := s.deps.Store.GetAllMessages(r.Context(), sess.ID)
	if err != nil {
		s.logger.Printf("admin conversations: messages %s: %v", sess.ID, err)
		writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the conversation is unavailable"})
		return
	}
	// The list only shows sessions that carry a user message; an orphan
	// session (e.g. a failed first turn) is not a conversation and is not
	// openable by id either.
	hasUser := false
	for _, m := range msgs {
		if m.Role == "user" {
			hasUser = true
			break
		}
	}
	if !hasUser {
		writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
		return
	}
	archivedAt, err := s.deps.Store.GetSessionArchivedAt(r.Context(), sess.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such conversation"})
			return
		}
		s.logger.Printf("admin conversations: archive state %s: %v", sess.ID, err)
		archivedAt = nil
	}
	out := adminConversationDetailJSON{
		SessionID:       sess.ID,
		ConversationID:  conv,
		Guest:           guest,
		Kind:            adminWebGuestKind(guest),
		Title:           webConversationTitle(sess.Title),
		Provider:        sess.Provider,
		Model:           sess.Model,
		CreatedAt:       webRFC3339(sess.CreatedAt),
		UpdatedAt:       webRFC3339(sess.UpdatedAt),
		ArchivedAt:      webOptionalRFC3339(archivedAt),
		MessageCount:    len(msgs),
		InputTokens:     sess.InputTokens,
		OutputTokens:    sess.OutputTokens,
		CacheReadTokens: sess.CacheReadTokens,
		Messages:        make([]adminConversationMessageJSON, 0, len(msgs)),
	}
	for _, m := range msgs {
		jm := adminConversationMessageJSON{
			Seq:        m.Seq,
			Role:       m.Role,
			Content:    m.Content,
			CreatedAt:  webRFC3339(m.CreatedAt),
			Compressed: m.IsCompressed,
			ToolName:   m.ToolName,
			ToolCallID: m.ToolCallID,
		}
		if m.ToolCallsJSON != "" {
			var calls []adminConversationToolCallJSON
			if err := json.Unmarshal([]byte(m.ToolCallsJSON), &calls); err == nil {
				jm.ToolCalls = calls
			}
		}
		switch m.Role {
		case "user":
			out.UserMessages++
		case "assistant":
			out.AssistantMessages++
		case "tool":
			out.ToolMessages++
		}
		out.Messages = append(out.Messages, jm)
	}
	writeJSON(w, out)
}
