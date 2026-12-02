package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// InboundCursor returns the newest inbound platform message the gateway has
// examined for a chat, or "" when the chat has no cursor yet. Adapters that
// can fetch history use it to replay what arrived while the bot was offline.
func (s *Store) InboundCursor(ctx context.Context, platform, chatID string) (string, error) {
	platform = strings.TrimSpace(platform)
	chatID = strings.TrimSpace(chatID)
	if platform == "" || chatID == "" {
		return "", nil
	}
	var id string
	err := s.db.QueryRowContext(ctx,
		`SELECT last_message_id FROM gateway_inbound_cursors WHERE platform = ? AND chat_id = ?`,
		platform, chatID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: inbound cursor: %w", err)
	}
	return id, nil
}

// SetInboundCursor records messageID as the newest examined inbound message of
// a chat. Writes are monotonic: a candidate that does not sort after the
// stored cursor is ignored, so a live message and an offline catch-up racing
// to advance the same chat can never move the cursor backwards.
func (s *Store) SetInboundCursor(ctx context.Context, platform, chatID, messageID string) error {
	platform = strings.TrimSpace(platform)
	chatID = strings.TrimSpace(chatID)
	messageID = strings.TrimSpace(messageID)
	if platform == "" || chatID == "" {
		return errors.New("store: inbound cursor: platform and chat id are required")
	}
	if messageID == "" {
		return nil
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx,
			`SELECT last_message_id FROM gateway_inbound_cursors WHERE platform = ? AND chat_id = ?`,
			platform, chatID).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: inbound cursor: %w", err)
		}
		if current != "" && !inboundIDNewer(messageID, current) {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO gateway_inbound_cursors(platform, chat_id, last_message_id, updated_at)
			 VALUES(?, ?, ?, ?)
			 ON CONFLICT(platform, chat_id) DO UPDATE SET
			   last_message_id = excluded.last_message_id,
			   updated_at = excluded.updated_at`,
			platform, chatID, messageID, formatDBTime(nowUTC())); err != nil {
			return fmt.Errorf("store: inbound cursor: %w", err)
		}
		return nil
	})
}

// ListInboundCursors returns every stored cursor for platform, keyed by chat ID.
func (s *Store) ListInboundCursors(ctx context.Context, platform string) (map[string]string, error) {
	platform = strings.TrimSpace(platform)
	out := make(map[string]string)
	if platform == "" {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT chat_id, last_message_id FROM gateway_inbound_cursors WHERE platform = ?`, platform)
	if err != nil {
		return nil, fmt.Errorf("store: inbound cursors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var chatID, id string
		if err := rows.Scan(&chatID, &id); err != nil {
			return nil, fmt.Errorf("store: inbound cursors: %w", err)
		}
		out[chatID] = id
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: inbound cursors: %w", err)
	}
	return out, nil
}

// inboundIDNewer reports whether candidate sorts after current. Discord
// message IDs are decimal snowflakes, so numeric comparison is the correct
// order; for any other ID format (numeric parse fails on either side) the
// candidate is assumed to be newer so the cursor still tracks.
func inboundIDNewer(candidate, current string) bool {
	c, cerr := strconv.ParseUint(candidate, 10, 64)
	cur, curErr := strconv.ParseUint(current, 10, 64)
	if cerr != nil || curErr != nil {
		return true
	}
	return c > cur
}
