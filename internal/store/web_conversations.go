package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNoUserTurn reports that an owned web conversation exists but carries no
// user message to rewind (for example a session that only ever recorded
// assistant traffic).
var ErrNoUserTurn = errors.New("store: conversation has no user turn")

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
// state, newest first, at most limit rows (non-positive means 50). It is the
// first page of ListWebConversationsPage with no search query.
func (s *Store) ListWebConversationsFiltered(ctx context.Context, source, client, guest string, filter WebConversationFilter, limit int) ([]WebConversationSummary, error) {
	list, _, err := s.ListWebConversationsPage(ctx, source, client, guest, filter, "", limit, 0)
	return list, err
}

// ListWebConversationsPage returns one page of a web visitor's conversations
// filtered by archive state, newest first, together with the total number of
// matching conversations before pagination.
//
// query, when non-empty after trimming, keeps only conversations whose title
// or any message content (any role, any session of the conversation) contains
// it. Matching is SQLite LIKE: ASCII case-insensitive, with %, _ and \
// matched literally. The search is conversation-wide, so a conversation whose
// newest session is returned still matches on an older session's title or
// messages, and the returned row always carries the newest session's metadata.
//
// limit <= 0 means 50 (the store applies no upper cap; the HTTP layer does);
// offset < 0 means 0.
func (s *Store) ListWebConversationsPage(ctx context.Context, source, client, guest string, filter WebConversationFilter, query string, limit, offset int) ([]WebConversationSummary, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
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
	cte := `latest AS (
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
		 )`
	cteArgs := []any{source, prefix, prefixUpperBound(prefix)}
	// The search predicate runs on the deduplicated conversation (rn = 1) and
	// looks across every session of that conversation, so the metadata shown
	// for a hit is still the newest session's and a match in an older session
	// (idle-reset continuation) counts for the conversation.
	searchClause := ""
	var searchArgs []any
	if term := strings.TrimSpace(query); term != "" {
		pattern := "%" + likeTermEscaper.Replace(term) + "%"
		searchClause = ` AND (EXISTS (
				SELECT 1 FROM sessions ts
				 WHERE ts.source = ? AND ts.external_chat_id = latest.external_chat_id
				   AND COALESCE(ts.title, '') LIKE ? ESCAPE '\')
			OR EXISTS (
				SELECT 1 FROM messages tm
				  JOIN sessions tms ON tms.id = tm.session_id
				 WHERE tms.source = ? AND tms.external_chat_id = latest.external_chat_id
				   AND tm.content LIKE ? ESCAPE '\'))`
		searchArgs = []any{source, pattern, source, pattern}
	}
	countQuery := `WITH ` + cte + `
		SELECT COUNT(*) FROM latest WHERE rn = 1` + searchClause
	var total int
	if err := s.db.QueryRowContext(ctx, countQuery, append(append([]any{}, cteArgs...), searchArgs...)...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count web conversations: %w", err)
	}
	listQuery := `WITH ` + cte + `
		SELECT external_chat_id, title, created_at, updated_at, archived_at
		  FROM latest
		 WHERE rn = 1` + searchClause + `
		 ` + orderClause + `
		 LIMIT ? OFFSET ?`
	args := append(append([]any{}, cteArgs...), searchArgs...)
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx, listQuery, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list web conversations: %w", err)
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
			return nil, 0, fmt.Errorf("store: scan web conversation: %w", err)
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
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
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

// RewindWebConversation removes the newest user turn from one web visitor's
// conversation: the latest user message and every message at or after it, so
// the page can regenerate or edit-and-resend that question under the same
// conversation id.
//
// A conversation can span several session rows (idle-reset continuations), so
// the anchor is chosen across all of them: sessions are ranked newest-first the
// same way GetWebConversation picks the conversation's session (updated_at
// DESC, created_at DESC, id DESC), and within a session messages are ordered by
// seq (then id). The newest user message wins; everything after it in its
// session is deleted, as is every message in sessions ranked newer than the
// anchor session (sessions whose user messages would otherwise sit "after" it
// in time). Earlier turns — compressed messages and summaries included — are
// never touched.
//
// Sessions left with no messages are deleted together with their subagent job
// rows (no foreign key), and the newest surviving session's updated_at is
// bumped so the conversation keeps its place and does not trip the idle-reset
// on the immediate re-ask.
//
// It returns the number of message rows removed. ErrNotFound when the visitor
// owns no session for the conversation; ErrNoUserTurn when the conversation
// exists but has no user message. A successful rewind that empties every
// session removes the conversation itself (later lookups answer ErrNotFound).
func (s *Store) RewindWebConversation(ctx context.Context, source, client, guest, conv string) (int, error) {
	conv = strings.TrimSpace(conv)
	if conv == "" {
		return 0, ErrNotFound
	}
	ext := WebConversationsPrefix(client, guest) + conv
	var removed int64
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var sessions int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sessions WHERE source = ? AND external_chat_id = ?`,
			source, ext).Scan(&sessions); err != nil {
			return err
		}
		if sessions == 0 {
			return ErrNotFound
		}
		// Anchor: the newest user message of the conversation, scanning
		// sessions newest-first and, inside one, from its last message back.
		var (
			anchorID     int64
			anchorSeq    int
			anchorRank   int
			anchorSessID string
		)
		scanErr := tx.QueryRowContext(ctx,
			`WITH ranked AS (
				SELECT id, ROW_NUMBER() OVER (
				           ORDER BY updated_at DESC, created_at DESC, id DESC
				       ) AS rnk
				  FROM sessions
				 WHERE source = ? AND external_chat_id = ?
			 )
			 SELECT m.id, m.seq, r.rnk, m.session_id
			   FROM ranked r
			   JOIN messages m ON m.session_id = r.id
			  WHERE m.role = 'user'
			  ORDER BY r.rnk ASC, m.seq DESC, m.id DESC
			  LIMIT 1`,
			source, ext).Scan(&anchorID, &anchorSeq, &anchorRank, &anchorSessID)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrNoUserTurn
		}
		if scanErr != nil {
			return scanErr
		}
		// Every message of sessions newer than the anchor session follows the
		// anchor in time. (The anchor session itself is rnk = anchorRank.)
		n, err := execRowsAffected(ctx, tx,
			`DELETE FROM messages
			  WHERE session_id IN (
			            SELECT id FROM (
			                SELECT id, ROW_NUMBER() OVER (
			                           ORDER BY updated_at DESC, created_at DESC, id DESC
			                       ) AS rnk
			                  FROM sessions
			                 WHERE source = ? AND external_chat_id = ?
			            ) WHERE rnk < ?
			        )`,
			source, ext, anchorRank)
		if err != nil {
			return err
		}
		removed += n
		// In the anchor session, the anchor message and everything ordered
		// after it (assistant, tool, summary, any role).
		n, err = execRowsAffected(ctx, tx,
			`DELETE FROM messages
			  WHERE session_id = ?
			    AND (seq > ? OR (seq = ? AND id >= ?))`,
			anchorSessID, anchorSeq, anchorSeq, anchorID)
		if err != nil {
			return err
		}
		removed += n
		// Sessions left with no messages are removed. Subagent job rows carry
		// no foreign key, so they go explicitly (same as DeleteSessionsByExternalChat).
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM subagent_jobs
			  WHERE session_id IN (
			            SELECT s.id FROM sessions s
			             WHERE s.source = ? AND s.external_chat_id = ?
			               AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id)
			        )`,
			source, ext); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM sessions
			  WHERE source = ? AND external_chat_id = ?
			    AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = sessions.id)`,
			source, ext); err != nil {
			return err
		}
		// Mark the newest surviving session as touched. No row means the
		// conversation is gone; the UPDATE then matches nothing.
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET updated_at = ?
			  WHERE id = (
			            SELECT id FROM sessions
			             WHERE source = ? AND external_chat_id = ?
			             ORDER BY updated_at DESC, created_at DESC, id DESC
			             LIMIT 1
			        )`,
			formatDBTime(nowUTC()), source, ext); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNoUserTurn) {
			return 0, err
		}
		return 0, fmt.Errorf("store: rewind web conversation: %w", err)
	}
	return int(removed), nil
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
