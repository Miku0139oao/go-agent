package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// WebConversationAdminSummary is one entry of the operator's read-only web
// conversation log (admin console): the conversation's newest session row,
// the guest segment that owns it (member "u_<hash>" or anonymous
// "a_<cookie>"), the conversation id it was minted under, usage totals and
// per-role message counts.
type WebConversationAdminSummary struct {
	SessionID         string
	Guest             string
	ConversationID    string
	Title             string
	CreatedAt         time.Time
	UpdatedAt         time.Time
	ArchivedAt        *time.Time
	MessageCount      int
	UserMessages      int
	AssistantMessages int
	ToolMessages      int
	InputTokens       int
	OutputTokens      int
	CacheReadTokens   int
}

// WebConversationAdminFilter narrows ListWebConversationsAdmin.
type WebConversationAdminFilter struct {
	// Kind is "" (both kinds), "member" (guest "u_...") or "anon"
	// (guest "a_...").
	Kind string
	// Query is matched case-insensitively (SQLite LIKE, ASCII folding) as a
	// whitespace-separated list of terms; every term must appear in the
	// conversation title or in any of its message bodies.
	Query string
	// Limit is the page size; non-positive means 50 and it is capped at 100.
	Limit int
	// Offset is the page offset; negative means 0.
	Offset int
}

const (
	webAdminConversationsDefaultLimit = 50
	webAdminConversationsMaxLimit     = 100
	webAdminConversationsMaxTerms     = 5
)

// likeTermEscaper escapes the LIKE wildcards so operator input matches
// literally (the queries pair it with ESCAPE '\').
var likeTermEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// SplitWebExternalChatID splits a "<client>|<guest>|<conv>" external chat id
// into the guest and conversation segments. ok is false when the id does not
// have three non-empty pipe-separated parts.
func SplitWebExternalChatID(external string) (guest, conv string, ok bool) {
	parts := strings.SplitN(external, "|", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// ListWebConversationsAdmin returns every web conversation across all guests,
// newest activity first. It is the admin console's operator view: unlike
// ListWebConversationsFiltered it is not scoped to one guest and it includes
// archived conversations. The returned total counts the conversations that
// match the filter before pagination.
//
// A conversation is identified by its external chat id
// ("<client>|<guest>|<conv>"); its newest session row is the one listed and
// counted, matching GetWebConversationWithStatus. Sessions with no user
// message are excluded, as in the visitor-facing history.
func (s *Store) ListWebConversationsAdmin(ctx context.Context, source, client string, f WebConversationAdminFilter) ([]WebConversationAdminSummary, int, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = webAdminConversationsDefaultLimit
	}
	if limit > webAdminConversationsMaxLimit {
		limit = webAdminConversationsMaxLimit
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	prefix := client + "|"

	cte := `latest AS (
			SELECT s.id AS id,
			       s.external_chat_id AS external_chat_id,
			       COALESCE(s.title, '') AS title,
			       s.created_at AS created_at,
			       s.updated_at AS updated_at,
			       s.archived_at AS archived_at,
			       COALESCE(s.input_tokens, 0) AS input_tokens,
			       COALESCE(s.output_tokens, 0) AS output_tokens,
			       COALESCE(s.cache_read_tokens, 0) AS cache_read_tokens,
			       ROW_NUMBER() OVER (
			           PARTITION BY s.external_chat_id
			           ORDER BY s.updated_at DESC, s.created_at DESC, s.id DESC
			       ) AS rn
			  FROM sessions s
			 WHERE s.source = ?
			   AND s.external_chat_id >= ? AND s.external_chat_id < ?
			   AND EXISTS (SELECT 1 FROM messages m
			                WHERE m.session_id = s.id AND m.role = 'user')`
	cteArgs := []any{source, prefix, prefixUpperBound(prefix)}
	switch strings.ToLower(strings.TrimSpace(f.Kind)) {
	case "", "all":
	case "member":
		kp := prefix + "u_"
		cte += ` AND s.external_chat_id >= ? AND s.external_chat_id < ?`
		cteArgs = append(cteArgs, kp, prefixUpperBound(kp))
	case "anon":
		kp := prefix + "a_"
		cte += ` AND s.external_chat_id >= ? AND s.external_chat_id < ?`
		cteArgs = append(cteArgs, kp, prefixUpperBound(kp))
	default:
		return nil, 0, fmt.Errorf("store: list admin web conversations: unknown kind %q", f.Kind)
	}
	cte += `
		 )`

	// outer restricts the newest row of each conversation by the search
	// terms: every term must hit the title or some message body (tool
	// results included — that is what the model saw).
	outer := ""
	outerArgs := []any{}
	for _, term := range strings.Fields(f.Query) {
		if len(outerArgs)/2 >= webAdminConversationsMaxTerms {
			break
		}
		pat := "%" + likeTermEscaper.Replace(term) + "%"
		outer += ` AND (title LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM messages m WHERE m.session_id = latest.id AND m.content LIKE ? ESCAPE '\'))`
		outerArgs = append(outerArgs, pat, pat)
	}

	countQuery := `WITH ` + cte + `
		SELECT COUNT(*) FROM latest WHERE rn = 1` + outer
	var total int
	if err := s.db.QueryRowContext(ctx, countQuery, append(append([]any{}, cteArgs...), outerArgs...)...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count admin web conversations: %w", err)
	}

	query := `WITH ` + cte + `
		SELECT id, external_chat_id, title, created_at, updated_at, archived_at,
		       input_tokens, output_tokens, cache_read_tokens,
		       (SELECT COUNT(*) FROM messages m WHERE m.session_id = latest.id),
		       (SELECT COUNT(*) FROM messages m WHERE m.session_id = latest.id AND m.role = 'user'),
		       (SELECT COUNT(*) FROM messages m WHERE m.session_id = latest.id AND m.role = 'assistant'),
		       (SELECT COUNT(*) FROM messages m WHERE m.session_id = latest.id AND m.role = 'tool')
		  FROM latest
		 WHERE rn = 1` + outer + `
		 ORDER BY updated_at DESC, created_at DESC, external_chat_id DESC
		 LIMIT ? OFFSET ?`
	args := append(append([]any{}, cteArgs...), outerArgs...)
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list admin web conversations: %w", err)
	}
	defer rows.Close()
	var out []WebConversationAdminSummary
	for rows.Next() {
		var (
			rec        WebConversationAdminSummary
			ext        string
			archivedAt sql.NullTime
		)
		if err := rows.Scan(
			&rec.SessionID, &ext, &rec.Title, &rec.CreatedAt, &rec.UpdatedAt, &archivedAt,
			&rec.InputTokens, &rec.OutputTokens, &rec.CacheReadTokens,
			&rec.MessageCount, &rec.UserMessages, &rec.AssistantMessages, &rec.ToolMessages,
		); err != nil {
			return nil, 0, fmt.Errorf("store: scan admin web conversation: %w", err)
		}
		guest, conv, ok := SplitWebExternalChatID(ext)
		if !ok {
			continue
		}
		rec.Guest = guest
		rec.ConversationID = conv
		if archivedAt.Valid {
			t := archivedAt.Time
			rec.ArchivedAt = &t
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// GetSessionArchivedAt returns a session's archive timestamp (nil when the
// session is active), or ErrNotFound when the session does not exist.
func (s *Store) GetSessionArchivedAt(ctx context.Context, sessionID string) (*time.Time, error) {
	var t sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT archived_at FROM sessions WHERE id = ?`, sessionID).Scan(&t)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: session archive state %s: %w", sessionID, err)
	}
	if !t.Valid {
		return nil, nil
	}
	at := t.Time
	return &at, nil
}
