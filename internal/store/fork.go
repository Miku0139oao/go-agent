package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// forkMessage is one row of a history copied by ForkSession. It mirrors the
// messages columns the copy needs, keeping the source ID for ordering and
// deduplication.
type forkMessage struct {
	ID            int64
	Seq           int
	Role          string
	Content       string
	ToolCallsJSON string
	ToolCallID    string
	ToolName      string
	IsCompressed  bool
	CreatedAt     time.Time
}

// ForkSession copies the history of sourceID into a new session and returns it.
// atSeq selects the cut point: atSeq <= 0 copies everything, atSeq > 0 copies
// the messages with seq <= atSeq. Copied messages keep their seq and
// created_at, so the branch is a faithful prefix of its source and
// AppendMessage continues after it.
//
// The copy never ends its active history inside a tool-call batch: when the cut
// leaves an assistant tool_calls message without (all of) its tool results, the
// matching tool result rows are copied too even past atSeq. If the source is
// missing those results, the incomplete assistant row (and any partial tool
// results) is dropped instead, because providers reject an orphaned tool_calls
// message. The source session is not modified.
//
// A forked session keeps the source's source/provider/model/working_dir, clears
// external_chat_id (a branch must never take over a gateway chat), records
// parent_session_id, zeroes token counters and gets a fresh UUID and
// timestamps. atSeq is a messages.seq value, not a user-turn ordinal.
func (s *Store) ForkSession(ctx context.Context, sourceID string, atSeq int) (*Session, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, ErrNotFound
	}

	var forked *Session
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx,
			`SELECT `+sessionColumns+` FROM sessions WHERE id = ?`, sourceID)
		source, scanErr := scanSession(row)
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return scanErr
		}

		now := nowUTC()
		forked = &Session{
			ID:              uuid.NewString(),
			Source:          source.Source,
			ParentSessionID: source.ID,
			Title:           forkTitle(source.Title),
			Provider:        source.Provider,
			Model:           source.Model,
			WorkingDir:      source.WorkingDir,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO sessions (
				id, source, external_chat_id, parent_session_id, title, provider, model,
				working_dir, input_tokens, output_tokens, cache_read_tokens, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			forked.ID, forked.Source, forked.ExternalChatID, forked.ParentSessionID,
			forked.Title, forked.Provider, forked.Model, forked.WorkingDir,
			forked.InputTokens, forked.OutputTokens, forked.CacheReadTokens,
			formatDBTime(forked.CreatedAt), formatDBTime(forked.UpdatedAt),
		); err != nil {
			return err
		}

		copied, err := queryForkMessages(ctx, tx,
			`SELECT id, seq, role, content,
				COALESCE(tool_calls_json, ''), COALESCE(tool_call_id, ''), COALESCE(tool_name, ''),
				COALESCE(is_compressed, 0), created_at
			 FROM messages
			 WHERE session_id = ? AND (? <= 0 OR seq <= ?)
			 ORDER BY seq ASC, id ASC`,
			sourceID, atSeq, atSeq)
		if err != nil {
			return err
		}

		copied, err = enforceToolCallBoundary(ctx, tx, sourceID, copied)
		if err != nil {
			return err
		}

		for _, m := range copied {
			// A plain INSERT keeps the FTS index in sync via the insert trigger.
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO messages (
					session_id, seq, role, content, tool_calls_json,
					tool_call_id, tool_name, is_compressed, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				forked.ID, m.Seq, m.Role, m.Content, m.ToolCallsJSON,
				m.ToolCallID, m.ToolName, boolToInt(m.IsCompressed),
				formatDBTime(m.CreatedAt)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("store: fork session %s: %w", sourceID, err)
	}
	return forked, nil
}

// forkTitle derives a branch title from its source: "X (fork)", or "fork" when
// the source has no title. Repeated forks accumulate suffixes.
func forkTitle(title string) string {
	if t := strings.TrimSpace(title); t != "" {
		return t + " (fork)"
	}
	return "fork"
}

// queryForkMessages runs a messages query and collects the rows.
func queryForkMessages(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]forkMessage, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := make([]forkMessage, 0, 16)
	for rows.Next() {
		var m forkMessage
		if err := rows.Scan(
			&m.ID, &m.Seq, &m.Role, &m.Content, &m.ToolCallsJSON,
			&m.ToolCallID, &m.ToolName, &m.IsCompressed, &m.CreatedAt,
		); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return msgs, nil
}

// toolCallIDs decodes the call ids stored in a tool_calls_json column. The
// second result reports whether the row actually carries tool calls (the same
// "non-empty and not null" test the loop uses).
func toolCallIDs(raw string) ([]string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}
	var calls []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(trimmed), &calls); err != nil {
		return nil, false
	}
	ids := make([]string, 0, len(calls))
	for _, call := range calls {
		if id := strings.TrimSpace(call.ID); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, false
	}
	return ids, true
}

// enforceToolCallBoundary returns the copied set adjusted so its active history
// never ends in an orphaned or partial tool-call batch.
//
// It looks at the newest active assistant message carrying tool calls. When
// some of its calls have no active tool result in the set, the missing results
// are copied from the source even when they lie past atSeq. If the source
// cannot supply every result (abnormal data), the assistant row and any of its
// partial tool results already in the set are dropped instead.
func enforceToolCallBoundary(ctx context.Context, tx *sql.Tx, sourceID string, copied []forkMessage) ([]forkMessage, error) {
	activeIdx := make([]int, 0, len(copied))
	for i := range copied {
		if !copied[i].IsCompressed {
			activeIdx = append(activeIdx, i)
		}
	}

	last := -1
	for k := len(activeIdx) - 1; k >= 0; k-- {
		m := copied[activeIdx[k]]
		if m.Role != "assistant" {
			continue
		}
		if _, ok := toolCallIDs(m.ToolCallsJSON); ok {
			last = k
			break
		}
	}
	if last < 0 {
		return copied, nil
	}
	owner := copied[activeIdx[last]]
	ids, _ := toolCallIDs(owner.ToolCallsJSON)

	covered := make(map[string]bool, len(ids))
	for k := last + 1; k < len(activeIdx); k++ {
		m := copied[activeIdx[k]]
		if m.Role == "tool" {
			covered[m.ToolCallID] = true
		}
	}
	missing := false
	for _, id := range ids {
		if !covered[id] {
			missing = true
			break
		}
	}
	if !missing {
		return copied, nil
	}

	// Extend the copy forward with the tool results that belong to this
	// assistant, wherever they are in the source.
	args := []any{sourceID, owner.Seq, owner.Seq, owner.ID}
	for _, id := range ids {
		args = append(args, id)
	}
	extension, err := queryForkMessages(ctx, tx,
		`SELECT id, seq, role, content,
			COALESCE(tool_calls_json, ''), COALESCE(tool_call_id, ''), COALESCE(tool_name, ''),
			COALESCE(is_compressed, 0), created_at
		 FROM messages
		 WHERE session_id = ? AND role = 'tool' AND COALESCE(is_compressed, 0) = 0
		   AND (seq > ? OR (seq = ? AND id > ?))
		   AND tool_call_id IN (`+placeholders(len(ids))+`)
		 ORDER BY seq ASC, id ASC`,
		args...)
	if err != nil {
		return nil, err
	}

	have := make(map[int64]bool, len(copied))
	for _, m := range copied {
		have[m.ID] = true
	}
	for _, m := range extension {
		covered[m.ToolCallID] = true
	}
	for _, id := range ids {
		if !covered[id] {
			// Some results are missing from the source: drop the incomplete
			// assistant row together with its partial results.
			idset := make(map[string]bool, len(ids))
			for _, id := range ids {
				idset[id] = true
			}
			dropped := make([]forkMessage, 0, len(copied))
			for _, m := range copied {
				if m.ID == owner.ID {
					continue
				}
				if !m.IsCompressed && m.Role == "tool" && idset[m.ToolCallID] && after(m, owner) {
					continue
				}
				dropped = append(dropped, m)
			}
			return dropped, nil
		}
	}

	for _, m := range extension {
		if !have[m.ID] {
			copied = append(copied, m)
			have[m.ID] = true
		}
	}
	sort.SliceStable(copied, func(i, j int) bool {
		return copied[i].Seq < copied[j].Seq ||
			(copied[i].Seq == copied[j].Seq && copied[i].ID < copied[j].ID)
	})
	return copied, nil
}

// after reports whether m sits after owner in (seq, id) order.
func after(m, owner forkMessage) bool {
	return m.Seq > owner.Seq || (m.Seq == owner.Seq && m.ID > owner.ID)
}
