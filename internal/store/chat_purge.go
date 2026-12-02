package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// DeleteSessionsByExternalChat deletes every session tied to one gateway chat
// and, via ON DELETE CASCADE, its messages and their embeddings. Subagent job
// rows carry child output and have no foreign key, so they are removed
// explicitly in the same transaction. It returns how many sessions were
// removed; zero is not an error. An empty source or chat id deletes nothing,
// so a malformed caller can never match unrelated rows.
func (s *Store) DeleteSessionsByExternalChat(ctx context.Context, source, externalChatID string) (int, error) {
	source, externalChatID = strings.TrimSpace(source), strings.TrimSpace(externalChatID)
	if source == "" || externalChatID == "" {
		return 0, nil
	}
	var removed int64
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM subagent_jobs
			 WHERE session_id IN (SELECT id FROM sessions WHERE source = ? AND external_chat_id = ?)`,
			source, externalChatID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM sessions WHERE source = ? AND external_chat_id = ?`,
			source, externalChatID)
		if err != nil {
			return err
		}
		removed, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("store: delete sessions for chat %s/%s: %w", source, externalChatID, err)
	}
	return int(removed), nil
}
