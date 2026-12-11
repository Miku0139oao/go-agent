package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// WebConversationSummary is one entry of the browser chat's conversation
// history: the conversation identifier the page minted, the title derived from
// the first user message, and the activity window.
type WebConversationSummary struct {
	ID        string
	Title     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// WebConversationsPrefix returns the external-chat prefix that ties one web
// visitor's conversations together ("<client>|<guest>|"). Guest segments are
// restricted to [A-Za-z0-9._-], so the prefix cannot be split by a crafted id.
//
// The client here is the one embedded in the external chat id (the web UI
// writes "webui"), which is not the same thing as the sessions.source column
// (the web UI runs through the MCP pipeline, so source is "mcp"); callers must
// pass both.
func WebConversationsPrefix(client, guest string) string {
	return client + "|" + guest + "|"
}

// ListWebConversations returns the newest conversations recorded for one webui
// identity, at most limit rows (non-positive means 50). source filters the
// sessions.source column; client is the embedded external-chat client ("webui"
// for the browser chat). The sessions table already carries everything the
// history needs — ownership (the external chat id embeds the source and the
// visitor), the title (written from the first user message before the first
// model call), created_at/updated_at, and archived_at — so no parallel
// ownership table is written. Archived sessions and ones that never received a
// user message are omitted. A conversation can have more than one session row
// after an idle reset; the newest row per conversation id is listed once.
func (s *Store) ListWebConversations(ctx context.Context, source, client, guest string, limit int) ([]WebConversationSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	prefix := WebConversationsPrefix(client, guest)
	rows, err := s.db.QueryContext(ctx,
		`SELECT external_chat_id, title, created_at, updated_at FROM (
			SELECT s.external_chat_id AS external_chat_id,
			       COALESCE(s.title, '') AS title,
			       s.created_at AS created_at,
			       s.updated_at AS updated_at,
			       ROW_NUMBER() OVER (
			           PARTITION BY s.external_chat_id
			           ORDER BY s.updated_at DESC, s.created_at DESC, s.id DESC
			       ) AS rn
			  FROM sessions s
			 WHERE s.source = ?
			   AND s.external_chat_id >= ? AND s.external_chat_id < ?
			   AND s.archived_at IS NULL
			   AND EXISTS (SELECT 1 FROM messages m
			                WHERE m.session_id = s.id AND m.role = 'user')
		 )
		 WHERE rn = 1
		 ORDER BY updated_at DESC, created_at DESC, external_chat_id DESC
		 LIMIT ?`,
		source, prefix, prefixUpperBound(prefix), limit)
	if err != nil {
		return nil, fmt.Errorf("store: list web conversations: %w", err)
	}
	defer rows.Close()
	var out []WebConversationSummary
	for rows.Next() {
		var (
			ext     string
			title   string
			created time.Time
			updated time.Time
		)
		if err := rows.Scan(&ext, &title, &created, &updated); err != nil {
			return nil, fmt.Errorf("store: scan web conversation: %w", err)
		}
		out = append(out, WebConversationSummary{
			ID:        strings.TrimPrefix(ext, prefix),
			Title:     title,
			CreatedAt: created,
			UpdatedAt: updated,
		})
	}
	return out, rows.Err()
}

// GetWebConversation returns one web visitor's conversation: its newest
// session row and all of its messages in seq order (compressed ones included;
// callers filter roles and presentation). Ownership is enforced by the
// external chat id — a conversation id owned by another visitor (or nobody)
// resolves to ErrNotFound, indistinguishable from a missing conversation.
func (s *Store) GetWebConversation(ctx context.Context, source, client, guest, conv string) (*Session, []*Message, error) {
	sess, err := s.FindLatestSessionByExternalChat(ctx, source, WebConversationsPrefix(client, guest)+conv)
	if err != nil {
		return nil, nil, err
	}
	msgs, err := s.GetAllMessages(ctx, sess.ID)
	if err != nil {
		return nil, nil, err
	}
	return sess, msgs, nil
}
