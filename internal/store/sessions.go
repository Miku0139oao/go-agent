package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Session is one conversation. Source identifies the entry point ("cli",
// "discord", "whatsapp", "cron", "subagent", ...); ExternalChatID ties a
// gateway conversation to its platform chat so follow-up messages resume the
// same session. ParentSessionID records the session a /fork branch was copied
// from ("" for ordinary sessions).
type Session struct {
	ID              string    `json:"id"`
	Source          string    `json:"source"`
	ExternalChatID  string    `json:"external_chat_id,omitempty"`
	ParentSessionID string    `json:"parent_session_id,omitempty"`
	Title           string    `json:"title,omitempty"`
	Provider        string    `json:"provider"`
	Model           string    `json:"model"`
	WorkingDir      string    `json:"working_dir,omitempty"`
	InputTokens     int       `json:"input_tokens"`
	OutputTokens    int       `json:"output_tokens"`
	CacheReadTokens int       `json:"cache_read_tokens"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Message is one conversation turn. Seq is the session-local ordering key;
// Role is "user", "assistant", "tool" or "summary". A compressed message is
// still stored (and searchable) but hidden from the active prompt window.
type Message struct {
	ID            int64     `json:"id"`
	SessionID     string    `json:"session_id"`
	Seq           int       `json:"seq"`
	Role          string    `json:"role"`
	Content       string    `json:"content"`
	ToolCallsJSON string    `json:"tool_calls_json,omitempty"`
	ToolCallID    string    `json:"tool_call_id,omitempty"`
	ToolName      string    `json:"tool_name,omitempty"`
	IsCompressed  bool      `json:"is_compressed"`
	CreatedAt     time.Time `json:"created_at"`
}

// rowScanner is satisfied by *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

const sessionColumns = `id, source,
	COALESCE(external_chat_id, ''),
	COALESCE(parent_session_id, ''),
	COALESCE(title, ''),
	provider, model,
	COALESCE(working_dir, ''),
	COALESCE(input_tokens, 0),
	COALESCE(output_tokens, 0),
	COALESCE(cache_read_tokens, 0),
	created_at, updated_at`

const messageColumns = `id, session_id, seq, role,
	COALESCE(content, ''),
	COALESCE(tool_calls_json, ''),
	COALESCE(tool_call_id, ''),
	COALESCE(tool_name, ''),
	COALESCE(is_compressed, 0),
	created_at`

func scanSession(sc rowScanner) (*Session, error) {
	var s Session
	if err := sc.Scan(
		&s.ID, &s.Source, &s.ExternalChatID, &s.ParentSessionID, &s.Title, &s.Provider, &s.Model,
		&s.WorkingDir, &s.InputTokens, &s.OutputTokens, &s.CacheReadTokens,
		&s.CreatedAt, &s.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &s, nil
}

func scanMessage(sc rowScanner) (*Message, error) {
	var m Message
	if err := sc.Scan(
		&m.ID, &m.SessionID, &m.Seq, &m.Role, &m.Content,
		&m.ToolCallsJSON, &m.ToolCallID, &m.ToolName, &m.IsCompressed,
		&m.CreatedAt,
	); err != nil {
		return nil, err
	}
	return &m, nil
}

// CreateSession inserts sess. A zero ID is assigned a fresh UUID, an empty
// Source becomes "cli", and zero timestamps become now.
func (s *Store) CreateSession(ctx context.Context, sess *Session) error {
	if sess == nil {
		return errors.New("store: nil session")
	}
	if strings.TrimSpace(sess.ID) == "" {
		sess.ID = uuid.NewString()
	}
	if strings.TrimSpace(sess.Source) == "" {
		sess.Source = "cli"
	}
	now := nowUTC()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (
			id, source, external_chat_id, parent_session_id, title, provider, model, working_dir,
			input_tokens, output_tokens, cache_read_tokens, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.Source, sess.ExternalChatID, sess.ParentSessionID, sess.Title, sess.Provider, sess.Model,
		sess.WorkingDir, sess.InputTokens, sess.OutputTokens, sess.CacheReadTokens,
		formatDBTime(sess.CreatedAt), formatDBTime(sess.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("store: create session: %w", err)
	}
	return nil
}

// GetSession loads a session by ID.
func (s *Store) GetSession(ctx context.Context, id string) (*Session, error) {
	if strings.TrimSpace(id) == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+sessionColumns+` FROM sessions WHERE id = ?`, id)
	sess, err := scanSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get session %s: %w", id, err)
	}
	return sess, nil
}

// FindLatestSessionByExternalChat returns the most recently updated session
// for a gateway conversation, or ErrNotFound. An empty externalChatID never
// matches.
func (s *Store) FindLatestSessionByExternalChat(ctx context.Context, source, externalChatID string) (*Session, error) {
	if strings.TrimSpace(externalChatID) == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+sessionColumns+`
		 FROM sessions
		 WHERE source = ? AND external_chat_id = ?
		 ORDER BY updated_at DESC, created_at DESC, id DESC
		 LIMIT 1`,
		source, externalChatID)
	sess, err := scanSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: find session for chat %s/%s: %w", source, externalChatID, err)
	}
	return sess, nil
}

// FindLatestSessionByExternalChatPrefix returns the most recently updated
// unarchived session whose external_chat_id starts with prefix, or ErrNotFound.
// The web UI uses it to resume a signed-in member's latest active conversation
// when the browser sends no conversation id, so their memory follows the account
// across devices without reviving archived chats.
func (s *Store) FindLatestSessionByExternalChatPrefix(ctx context.Context, source, prefix string) (*Session, error) {
	if strings.TrimSpace(prefix) == "" {
		return nil, ErrNotFound
	}
	// A half-open range on the (source, external_chat_id) index beats LIKE:
	// no wildcard escaping, and the bound is exact for ASCII prefixes.
	lower, upper := prefix, prefixUpperBound(prefix)
	row := s.db.QueryRowContext(ctx,
		`SELECT `+sessionColumns+`
		 FROM sessions
		 WHERE source = ? AND external_chat_id >= ? AND external_chat_id < ? AND archived_at IS NULL
		 ORDER BY updated_at DESC, created_at DESC, id DESC
		 LIMIT 1`,
		source, lower, upper)
	sess, err := scanSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: find session for chat prefix %s/%s: %w", source, prefix, err)
	}
	return sess, nil
}

// prefixUpperBound returns the smallest string greater than every string that
// starts with the given ASCII prefix.
func prefixUpperBound(prefix string) string {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0x7f {
			b[i]++
			return string(b[:i+1])
		}
	}
	return prefix + "\x7f"
}

// ListSessions returns sessions ordered by most recently updated first. A
// non-positive limit means 50 and is capped at 500; a negative offset is zero.
func (s *Store) ListSessions(ctx context.Context, limit, offset int) ([]*Session, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+sessionColumns+`
		 FROM sessions
		 ORDER BY updated_at DESC, created_at DESC, id DESC
		 LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("store: list sessions: %w", err)
	}
	defer rows.Close()

	sessions := make([]*Session, 0, limit)
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan session: %w", err)
		}
		sessions = append(sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list sessions: %w", err)
	}
	return sessions, nil
}

// UpdateSession changes the metadata fields that were provided (non-empty) and
// bumps updated_at. Empty arguments leave the stored value alone.
func (s *Store) UpdateSession(ctx context.Context, id, title, provider, model string) error {
	if strings.TrimSpace(id) == "" {
		return ErrNotFound
	}
	sets := make([]string, 0, 4)
	args := make([]any, 0, 5)
	if title != "" {
		sets = append(sets, "title = ?")
		args = append(args, title)
	}
	if provider != "" {
		sets = append(sets, "provider = ?")
		args = append(args, provider)
	}
	if model != "" {
		sets = append(sets, "model = ?")
		args = append(args, model)
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, formatDBTime(nowUTC()))
	args = append(args, id)

	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return fmt.Errorf("store: update session %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update session %s: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// AddTokenUsage adds usage counters to a session.
func (s *Store) AddTokenUsage(ctx context.Context, sessionID string, input, output, cacheRead int) error {
	if strings.TrimSpace(sessionID) == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions
		 SET input_tokens = COALESCE(input_tokens, 0) + ?,
		     output_tokens = COALESCE(output_tokens, 0) + ?,
		     cache_read_tokens = COALESCE(cache_read_tokens, 0) + ?,
		     updated_at = ?
		 WHERE id = ?`,
		input, output, cacheRead, formatDBTime(nowUTC()), sessionID)
	if err != nil {
		return fmt.Errorf("store: add token usage: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: add token usage: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSession deletes a session and, via ON DELETE CASCADE, all of its
// messages (which also clears them from the FTS index).
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete session %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete session %s: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// LastMessageID returns the largest stored message row id in sessionID, or 0
// when the session has no messages. Callers snapshot it before a turn so a
// failed turn rollback can distinguish its own messages from earlier ones.
func (s *Store) LastMessageID(ctx context.Context, sessionID string) (int64, error) {
	if strings.TrimSpace(sessionID) == "" {
		return 0, nil
	}
	var lastID sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT MAX(id) FROM messages WHERE session_id = ?`,
		sessionID).Scan(&lastID); err != nil {
		return 0, fmt.Errorf("store: last message id: %w", err)
	}
	return lastID.Int64, nil
}

// DeleteLastTurn removes the newest active turn from a session: the latest
// uncompressed "user" message and every active message that follows it, which
// covers the assistant's tool calls, the tool results and the final answer.
// Compressed messages (and the summaries they were folded into) are left
// alone, as are all earlier turns. The FTS index follows via its delete
// trigger.
//
// It returns the deleted user prompt and the exact number of message rows
// removed, or ErrNotFound when the session has no active user turn.
func (s *Store) DeleteLastTurn(ctx context.Context, sessionID string) (removedPrompt string, removedCount int, err error) {
	return s.deleteLastTurnAfter(ctx, sessionID, 0)
}

// DeleteLastTurnAfter is like DeleteLastTurn but removes the newest active turn
// only when its user message has id > afterID. Used to roll back an aborted or
// timed-out turn without risking earlier completed turns if the turn failed
// before persisting a new user message.
func (s *Store) DeleteLastTurnAfter(ctx context.Context, sessionID string, afterID int64) (removedPrompt string, removedCount int, err error) {
	return s.deleteLastTurnAfter(ctx, sessionID, afterID)
}

func (s *Store) deleteLastTurnAfter(ctx context.Context, sessionID string, afterID int64) (removedPrompt string, removedCount int, err error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", 0, ErrNotFound
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		// Never undo across an active compression summary boundary: find the
		// newest active summary (if any) and only consider user messages after it.
		var (
			hasSummary bool
			sumSeq     int
			sumID      int64
		)
		sumErr := tx.QueryRowContext(ctx,
			`SELECT seq, id
			 FROM messages
			 WHERE session_id = ? AND role = 'summary' AND COALESCE(is_compressed, 0) = 0
			 ORDER BY seq DESC, id DESC
			 LIMIT 1`,
			sessionID).Scan(&sumSeq, &sumID)
		if sumErr == nil {
			hasSummary = true
		} else if !errors.Is(sumErr, sql.ErrNoRows) {
			return sumErr
		}

		var (
			lastSeq int
			lastID  int64
			prompt  string
		)
		var scanErr error
		if hasSummary {
			scanErr = tx.QueryRowContext(ctx,
				`SELECT seq, id, COALESCE(content, '')
				 FROM messages
				 WHERE session_id = ?
				   AND role = 'user'
				   AND COALESCE(is_compressed, 0) = 0
				   AND (seq > ? OR (seq = ? AND id > ?))
				 ORDER BY seq DESC, id DESC
				 LIMIT 1`,
				sessionID, sumSeq, sumSeq, sumID).Scan(&lastSeq, &lastID, &prompt)
		} else {
			scanErr = tx.QueryRowContext(ctx,
				`SELECT seq, id, COALESCE(content, '')
				 FROM messages
				 WHERE session_id = ? AND role = 'user' AND COALESCE(is_compressed, 0) = 0
				 ORDER BY seq DESC, id DESC
				 LIMIT 1`,
				sessionID).Scan(&lastSeq, &lastID, &prompt)
		}
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if scanErr != nil {
			return scanErr
		}
		if afterID > 0 && lastID <= afterID {
			return ErrNotFound
		}

		// Delete the anchor message itself (id >= lastID at the anchor seq)
		// plus every active message ordered after it.
		n, err := execRowsAffected(ctx, tx,
			`DELETE FROM messages
			 WHERE session_id = ?
			   AND COALESCE(is_compressed, 0) = 0
			   AND (seq > ? OR (seq = ? AND id >= ?))`,
			sessionID, lastSeq, lastSeq, lastID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET updated_at = ? WHERE id = ?`,
			formatDBTime(nowUTC()), sessionID); err != nil {
			return err
		}
		removedPrompt = prompt
		removedCount = int(n)
		return nil
	})
	if err != nil {
		return "", 0, fmt.Errorf("store: delete last turn: %w", err)
	}
	return removedPrompt, removedCount, nil
}

// AppendMessage inserts msg, assigning the next session-local seq when
// msg.Seq is zero or negative, filling msg.ID and msg.CreatedAt, and bumping
// the session's updated_at. It returns an error when the session does not
// exist.
func (s *Store) AppendMessage(ctx context.Context, msg *Message) error {
	if msg == nil {
		return errors.New("store: nil message")
	}
	if strings.TrimSpace(msg.SessionID) == "" {
		return errors.New("store: message has no session_id")
	}
	now := nowUTC()
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = now
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		// Check the parent row first so a session deleted under a live runner
		// surfaces as ErrSessionMissing instead of the opaque FK 787. The FK
		// still backstops a delete racing between this check and the insert.
		var one int
		err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM sessions WHERE id = ?`, msg.SessionID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrSessionMissing, msg.SessionID)
		}
		if err != nil {
			return err
		}
		if msg.Seq <= 0 {
			var maxSeq sql.NullInt64
			if err := tx.QueryRowContext(ctx,
				`SELECT MAX(seq) FROM messages WHERE session_id = ?`, msg.SessionID,
			).Scan(&maxSeq); err != nil {
				return err
			}
			msg.Seq = int(maxSeq.Int64) + 1
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO messages (
				session_id, seq, role, content, tool_calls_json,
				tool_call_id, tool_name, is_compressed, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			msg.SessionID, msg.Seq, msg.Role, msg.Content, msg.ToolCallsJSON,
			msg.ToolCallID, msg.ToolName, boolToInt(msg.IsCompressed),
			formatDBTime(msg.CreatedAt))
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		msg.ID = id
		_, err = tx.ExecContext(ctx,
			`UPDATE sessions SET updated_at = ? WHERE id = ?`,
			formatDBTime(now), msg.SessionID)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: append message: %w", err)
	}
	return nil
}

// GetActiveMessages returns the uncompressed messages of a session in prompt
// order (seq, then insertion order for the summary splice).
func (s *Store) GetActiveMessages(ctx context.Context, sessionID string) ([]*Message, error) {
	return s.queryMessages(ctx,
		`SELECT `+messageColumns+`
		 FROM messages
		 WHERE session_id = ? AND COALESCE(is_compressed, 0) = 0
		 ORDER BY seq ASC, id ASC`, sessionID)
}

// GetAllMessages returns every message of a session, compressed ones included.
func (s *Store) GetAllMessages(ctx context.Context, sessionID string) ([]*Message, error) {
	return s.queryMessages(ctx,
		`SELECT `+messageColumns+`
		 FROM messages
		 WHERE session_id = ?
		 ORDER BY seq ASC, id ASC`, sessionID)
}

// MarkMessagesCompressed marks the given messages compressed without inserting
// a summary. GetActiveMessages hides compressed rows, so this caps the history
// the model sees while the rows and their FTS entries stay in the database
// (same semantics as agent compression). Used by the guest MCP server to bound
// conversation memory; no-op for an empty id list.
func (s *Store) MarkMessagesCompressed(ctx context.Context, sessionID string, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if s == nil || s.db == nil {
		return 0, errors.New("store: mark messages compressed: database is not open")
	}
	if strings.TrimSpace(sessionID) == "" {
		return 0, errors.New("store: mark messages compressed: session id is required")
	}
	var total int64
	for start := 0; start < len(ids); start += 500 {
		end := start + 500
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, sessionID)
		for _, id := range chunk {
			args = append(args, id)
		}
		res, err := s.db.ExecContext(ctx,
			`UPDATE messages SET is_compressed = 1
			 WHERE session_id = ? AND COALESCE(is_compressed, 0) = 0
			   AND id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return total, fmt.Errorf("store: mark messages compressed: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("store: mark messages compressed: %w", err)
		}
		total += n
	}
	return total, nil
}

func (s *Store) queryMessages(ctx context.Context, query string, args ...any) ([]*Message, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query messages: %w", err)
	}
	defer rows.Close()

	msgs := make([]*Message, 0, 16)
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan message: %w", err)
		}
		msgs = append(msgs, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: query messages: %w", err)
	}
	return msgs, nil
}

// CompressMessages atomically marks the given messages compressed and inserts
// a role="summary" message holding their distilled content.
//
// summarySeq is the summary's position in the session. Callers normally pass
// the seq of the first compressed message so the summary appears exactly where
// the compressed block began, between the retained head and the live tail
// (compressed messages are hidden from GetActiveMessages). A summarySeq <= 0
// derives it: the smallest seq among compressedIDs, or max(seq)+1 when no IDs
// are given.
//
// All listed IDs must belong to the session; otherwise the transaction aborts
// with nothing changed.
func (s *Store) CompressMessages(ctx context.Context, sessionID string, compressedIDs []int64, summaryContent string, summarySeq int) (*Message, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("store: compress: empty session_id")
	}
	ids := dedupeIDs(compressedIDs)

	summary := &Message{
		SessionID: sessionID,
		Role:      "summary",
		Content:   summaryContent,
		CreatedAt: nowUTC(),
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if summarySeq <= 0 {
			if len(ids) > 0 {
				args := append([]any{sessionID}, int64Args(ids)...)
				var minSeq sql.NullInt64
				if err := tx.QueryRowContext(ctx,
					`SELECT MIN(seq) FROM messages WHERE session_id = ? AND id IN (`+placeholders(len(ids))+`)`,
					args...).Scan(&minSeq); err != nil {
					return err
				}
				summarySeq = int(minSeq.Int64)
			}
			if summarySeq <= 0 {
				var maxSeq sql.NullInt64
				if err := tx.QueryRowContext(ctx,
					`SELECT MAX(seq) FROM messages WHERE session_id = ?`, sessionID,
				).Scan(&maxSeq); err != nil {
					return err
				}
				summarySeq = int(maxSeq.Int64) + 1
			}
		}
		summary.Seq = summarySeq

		if len(ids) > 0 {
			args := append([]any{sessionID}, int64Args(ids)...)
			n, err := execRowsAffected(ctx, tx,
				`UPDATE messages SET is_compressed = 1
				 WHERE session_id = ? AND id IN (`+placeholders(len(ids))+`)`, args...)
			if err != nil {
				return err
			}
			if n != int64(len(ids)) {
				return fmt.Errorf("%w: %d of %d messages not in session %s",
					ErrNotFound, len(ids)-int(n), len(ids), sessionID)
			}
		}

		res, err := tx.ExecContext(ctx,
			`INSERT INTO messages (
				session_id, seq, role, content, tool_calls_json,
				tool_call_id, tool_name, is_compressed, created_at
			) VALUES (?, ?, ?, ?, '', '', '', 0, ?)`,
			sessionID, summary.Seq, summary.Role, summary.Content,
			formatDBTime(summary.CreatedAt))
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		summary.ID = id
		_, err = tx.ExecContext(ctx,
			`UPDATE sessions SET updated_at = ? WHERE id = ?`,
			formatDBTime(nowUTC()), sessionID)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("store: compress messages: %w", err)
	}
	return summary, nil
}

// dedupeIDs returns the positive IDs in order without duplicates.
func dedupeIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}
