package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// WebConversationSummary is one entry of the browser chat's conversation
// history: the conversation identifier the page minted, the title derived from
// the first user message, the activity window, and optional archive timestamp.
type WebConversationSummary struct {
	ID         string
	Title      string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	ArchivedAt *time.Time
}

// WebConversationFilter selects which archive state ListWebConversationsFiltered returns.
type WebConversationFilter int

const (
	WebConversationsActive WebConversationFilter = iota
	WebConversationsArchived
	WebConversationsAll
)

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

// ListWebConversations returns the newest active conversations recorded for one
// webui identity, at most limit rows (non-positive means 50).
func (s *Store) ListWebConversations(ctx context.Context, source, client, guest string, limit int) ([]WebConversationSummary, error) {
	return s.ListWebConversationsFiltered(ctx, source, client, guest, WebConversationsActive, limit)
}

// ListWebConversationsFiltered returns webui conversations filtered by archive
// state, newest first, at most limit rows (non-positive means 50).
func (s *Store) ListWebConversationsFiltered(ctx context.Context, source, client, guest string, filter WebConversationFilter, limit int) ([]WebConversationSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	prefix := WebConversationsPrefix(client, guest)
	archiveClause := "AND s.archived_at IS NULL"
	orderClause := "ORDER BY updated_at DESC, created_at DESC, external_chat_id DESC"
	switch filter {
	case WebConversationsArchived:
		archiveClause = "AND s.archived_at IS NOT NULL"
		orderClause = "ORDER BY COALESCE(archived_at, updated_at) DESC, updated_at DESC, created_at DESC, external_chat_id DESC"
	case WebConversationsAll:
		archiveClause = ""
	}
	query := `SELECT external_chat_id, title, created_at, updated_at, archived_at FROM (
			SELECT s.external_chat_id AS external_chat_id,
			       COALESCE(s.title, '') AS title,
			       s.created_at AS created_at,
			       s.updated_at AS updated_at,
			       s.archived_at AS archived_at,
			       ROW_NUMBER() OVER (
			           PARTITION BY s.external_chat_id
			           ORDER BY s.updated_at DESC, s.created_at DESC, s.id DESC
			       ) AS rn
			  FROM sessions s
			 WHERE s.source = ?
			   AND s.external_chat_id >= ? AND s.external_chat_id < ?
			   ` + archiveClause + `
			   AND EXISTS (SELECT 1 FROM messages m
			                WHERE m.session_id = s.id AND m.role = 'user')
		 )
		 WHERE rn = 1
		 ` + orderClause + `
		 LIMIT ?`
	rows, err := s.db.QueryContext(ctx, query, source, prefix, prefixUpperBound(prefix), limit)
	if err != nil {
		return nil, fmt.Errorf("store: list web conversations: %w", err)
	}
	defer rows.Close()
	var out []WebConversationSummary
	for rows.Next() {
		var (
			ext        string
			title      string
			created    time.Time
			updated    time.Time
			archivedAt sql.NullTime
		)
		if err := rows.Scan(&ext, &title, &created, &updated, &archivedAt); err != nil {
			return nil, fmt.Errorf("store: scan web conversation: %w", err)
		}
		var archPtr *time.Time
		if archivedAt.Valid {
			t := archivedAt.Time
			archPtr = &t
		}
		out = append(out, WebConversationSummary{
			ID:         strings.TrimPrefix(ext, prefix),
			Title:      title,
			CreatedAt:  created,
			UpdatedAt:  updated,
			ArchivedAt: archPtr,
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
	sess, _, msgs, err := s.GetWebConversationWithStatus(ctx, source, client, guest, conv)
	return sess, msgs, err
}

// GetWebConversationWithStatus returns one web visitor's conversation along
// with its archive timestamp (nil if active).
func (s *Store) GetWebConversationWithStatus(ctx context.Context, source, client, guest, conv string) (*Session, *time.Time, []*Message, error) {
	sess, err := s.FindLatestSessionByExternalChat(ctx, source, WebConversationsPrefix(client, guest)+conv)
	if err != nil {
		return nil, nil, nil, err
	}
	var archived sql.NullTime
	if err := s.db.QueryRowContext(ctx, `SELECT archived_at FROM sessions WHERE id = ?`, sess.ID).Scan(&archived); err != nil {
		return nil, nil, nil, fmt.Errorf("store: web conversation archive state: %w", err)
	}
	msgs, err := s.GetAllMessages(ctx, sess.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	var archPtr *time.Time
	if archived.Valid {
		t := archived.Time
		archPtr = &t
	}
	return sess, archPtr, msgs, nil
}

// SetWebConversationArchived sets or clears archived_at across every session row
// belonging to the owned web conversation, so idle-reset continuations stay in
// sync. Returns ErrNotFound if no owned session matches.
func (s *Store) SetWebConversationArchived(ctx context.Context, source, client, guest, conv string, archived bool, at time.Time) (*time.Time, error) {
	conv = strings.TrimSpace(conv)
	if conv == "" {
		return nil, ErrNotFound
	}
	ext := WebConversationsPrefix(client, guest) + conv
	if at.IsZero() {
		at = nowUTC()
	}
	var resultAt *time.Time
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sessions WHERE source = ? AND external_chat_id = ?`,
			source, ext).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			return ErrNotFound
		}
		if archived {
			stamp := at.UTC()
			if _, err := tx.ExecContext(ctx,
				`UPDATE sessions SET archived_at = ? WHERE source = ? AND external_chat_id = ? AND archived_at IS NULL`,
				formatDBTime(stamp), source, ext); err != nil {
				return err
			}
			var existing sql.NullTime
			if err := tx.QueryRowContext(ctx,
				`SELECT archived_at FROM sessions WHERE source = ? AND external_chat_id = ? AND archived_at IS NOT NULL ORDER BY archived_at DESC LIMIT 1`,
				source, ext).Scan(&existing); err != nil && err != sql.ErrNoRows {
				return err
			}
			if existing.Valid {
				t := existing.Time.UTC()
				resultAt = &t
			} else {
				resultAt = &stamp
			}
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET archived_at = NULL WHERE source = ? AND external_chat_id = ? AND archived_at IS NOT NULL`,
			source, ext); err != nil {
			return err
		}
		resultAt = nil
		return nil
	})
	if err != nil {
		if err == ErrNotFound {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: set web conversation archive: %w", err)
	}
	return resultAt, nil
}

// DeleteWebConversation removes every session (and cascaded messages) owned by
// the given visitor and conversation id. Returns ErrNotFound if nothing matched.
func (s *Store) DeleteWebConversation(ctx context.Context, source, client, guest, conv string) error {
	conv = strings.TrimSpace(conv)
	if conv == "" {
		return ErrNotFound
	}
	removed, err := s.DeleteSessionsByExternalChat(ctx, source, WebConversationsPrefix(client, guest)+conv)
	if err != nil {
		return err
	}
	if removed == 0 {
		return ErrNotFound
	}
	return nil
}

// UnarchiveExternalChat clears archived_at for all rows of an external chat id
// when a caller resumes conversation there.
func (s *Store) UnarchiveExternalChat(ctx context.Context, source, externalChatID string) error {
	source, externalChatID = strings.TrimSpace(source), strings.TrimSpace(externalChatID)
	if source == "" || externalChatID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET archived_at = NULL WHERE source = ? AND external_chat_id = ? AND archived_at IS NOT NULL`,
		source, externalChatID)
	if err != nil {
		return fmt.Errorf("store: unarchive chat %s/%s: %w", source, externalChatID, err)
	}
	return nil
}
