package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// SearchHit is one full-text search result.
type SearchHit struct {
	SessionID    string    `json:"session_id"`
	SessionTitle string    `json:"session_title,omitempty"`
	Source       string    `json:"source,omitempty"`
	MessageID    int64     `json:"message_id"`
	Role         string    `json:"role"`
	Snippet      string    `json:"snippet"`
	Rank         float64   `json:"rank"`
	CreatedAt    time.Time `json:"created_at"`
}

// SearchMessages searches every message's content across all sessions,
// including compressed history. excludeSessionID, when non-empty, hides hits
// from that session. Results are ordered best match first.
//
// FTS5 is tried first. A raw query that is invalid FTS syntax (for example
// "C++" or an unbalanced quote) is retried as a quoted phrase, and anything
// that still yields nothing falls back to a LIKE scan, which makes CJK
// substrings and punctuation searches work even though the default FTS5
// tokenizer does not segment Chinese/Japanese/Korean text.
func (s *Store) SearchMessages(ctx context.Context, query, excludeSessionID string, limit int) ([]SearchHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}

	hits, err := s.searchFTS(ctx, q, excludeSessionID, limit)
	if err == nil {
		if len(hits) > 0 {
			return hits, nil
		}
		return s.searchLike(ctx, q, excludeSessionID, limit)
	}

	// The user's text was not valid FTS5 syntax; treat it as a literal phrase.
	if phraseHits, phraseErr := s.searchFTS(ctx, quoteFTSPhrase(q), excludeSessionID, limit); phraseErr == nil && len(phraseHits) > 0 {
		return phraseHits, nil
	}
	return s.searchLike(ctx, q, excludeSessionID, limit)
}

// searchFTS runs one FTS5 MATCH query.
func (s *Store) searchFTS(ctx context.Context, match, excludeSessionID string, limit int) ([]SearchHit, error) {
	var b strings.Builder
	b.WriteString(`SELECT m.id, m.session_id,
		COALESCE(s.title, ''), COALESCE(s.source, ''), m.role,
		snippet(messages_fts, 0, '[', ']', '...', 32),
		bm25(messages_fts),
		m.created_at
	FROM messages_fts
	JOIN messages m ON m.id = messages_fts.rowid
	LEFT JOIN sessions s ON s.id = m.session_id
	WHERE messages_fts MATCH ?`)
	args := []any{match}
	if excludeSessionID != "" {
		b.WriteString(` AND m.session_id != ?`)
		args = append(args, excludeSessionID)
	}
	b.WriteString(` ORDER BY bm25(messages_fts), m.id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hits := make([]SearchHit, 0, limit)
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(
			&h.MessageID, &h.SessionID, &h.SessionTitle, &h.Source, &h.Role,
			&h.Snippet, &h.Rank, &h.CreatedAt,
		); err != nil {
			return nil, err
		}
		h.Snippet = collapseWhitespace(h.Snippet)
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hits, nil
}

// searchLike is the fallback for queries FTS5 cannot match (CJK substrings,
// punctuation, substrings of tokens, ...).
func (s *Store) searchLike(ctx context.Context, query, excludeSessionID string, limit int) ([]SearchHit, error) {
	var b strings.Builder
	b.WriteString(`SELECT m.id, m.session_id,
		COALESCE(s.title, ''), COALESCE(s.source, ''), m.role,
		m.content, m.created_at
	FROM messages m
	LEFT JOIN sessions s ON s.id = m.session_id
	WHERE m.content LIKE ? ESCAPE '\'`)
	args := []any{"%" + escapeLike(query) + "%"}
	if excludeSessionID != "" {
		b.WriteString(` AND m.session_id != ?`)
		args = append(args, excludeSessionID)
	}
	b.WriteString(` ORDER BY m.id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: search like: %w", err)
	}
	defer rows.Close()

	hits := make([]SearchHit, 0, limit)
	for rows.Next() {
		var (
			h       SearchHit
			content string
		)
		if err := rows.Scan(
			&h.MessageID, &h.SessionID, &h.SessionTitle, &h.Source, &h.Role,
			&content, &h.CreatedAt,
		); err != nil {
			return nil, err
		}
		h.Snippet = likeSnippet(content, query, 48)
		h.Rank = 0
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hits, nil
}

// quoteFTSPhrase turns arbitrary user text into one FTS5 phrase, escaping
// embedded double quotes the way FTS5 expects.
func quoteFTSPhrase(q string) string {
	return `"` + strings.ReplaceAll(q, `"`, `""`) + `"`
}

// escapeLike escapes LIKE wildcards so user text matches literally. The
// caller must use ESCAPE '\'.
func escapeLike(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(s)
}

// likeSnippet renders a bracketed excerpt around the first case-insensitive
// occurrence of query in content.
func likeSnippet(content, query string, radius int) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	runes := []rune(content)
	lower := []rune(strings.ToLower(content))
	needle := []rune(strings.ToLower(query))
	idx := indexRunes(lower, needle)
	if idx < 0 || len(lower) != len(runes) || len(needle) == 0 {
		return collapseWhitespace(truncateRunes(content, 2*radius))
	}

	start := idx - radius
	if start < 0 {
		start = 0
	}
	matchEnd := idx + len(needle)
	if matchEnd > len(runes) {
		matchEnd = len(runes)
	}
	end := matchEnd + radius
	if end > len(runes) {
		end = len(runes)
	}

	var b strings.Builder
	if start > 0 {
		b.WriteString("...")
	}
	b.WriteString(string(runes[start:idx]))
	b.WriteString("[")
	b.WriteString(string(runes[idx:matchEnd]))
	b.WriteString("]")
	b.WriteString(string(runes[matchEnd:end]))
	if end < len(runes) {
		b.WriteString("...")
	}
	return collapseWhitespace(b.String())
}

// indexRunes returns the first index of needle in hay, or -1.
func indexRunes(hay, needle []rune) int {
	if len(needle) == 0 || len(needle) > len(hay) {
		return -1
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		match := true
		for j := range needle {
			if hay[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// truncateRunes shortens s to at most n runes, appending an ellipsis.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n || n <= 0 {
		return s
	}
	return string(r[:n]) + "..."
}

// collapseWhitespace folds runs of whitespace (including newlines) into single
// spaces and trims the result.
func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
