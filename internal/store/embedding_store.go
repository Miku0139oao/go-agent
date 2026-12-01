package store

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Message embeddings back semantic recall over session history. Vectors are
// stored L2-normalized as little-endian float32 BLOBs (the format is part of
// the store schema, so encode/decode and cosine live here); similarity is a
// brute-force scan over at most maxScan rows with a bounded top-N heap. The
// store never talks to an embedding provider — see internal/embeddings.

// vectorByteLen is the on-disk size of a float32 vector element.
const vectorByteLen = 4

// EmbeddingCandidate is one message waiting for an embedding.
type EmbeddingCandidate struct {
	MessageID int64
	SessionID string
	Role      string
	Content   string
	CreatedAt time.Time
}

// encodeVector renders v as little-endian IEEE-754 float32 bytes.
func encodeVector(v []float32) []byte {
	buf := make([]byte, len(v)*vectorByteLen)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*vectorByteLen:], math.Float32bits(f))
	}
	return buf
}

// decodeVector parses little-endian float32 bytes. A length that is not a
// multiple of 4 is rejected.
func decodeVector(b []byte) ([]float32, error) {
	if len(b)%vectorByteLen != 0 {
		return nil, fmt.Errorf("store: embedded vector has %d bytes, not a float32 multiple", len(b))
	}
	v := make([]float32, len(b)/vectorByteLen)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*vectorByteLen:]))
	}
	return v, nil
}

// normalize returns an L2-normalized copy of v. A zero vector (or one that
// contains NaN/Inf) yields nil so callers can reject it.
func normalize(v []float32) []float32 {
	var sum float64
	for _, f := range v {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return nil
		}
		sum += float64(f) * float64(f)
	}
	if sum <= 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return nil
	}
	norm := math.Sqrt(sum)
	out := make([]float32, len(v))
	for i, f := range v {
		out[i] = float32(float64(f) / norm)
	}
	return out
}

// cosine returns the similarity of two normalized vectors. Because both sides
// are unit length it is just the dot product. A length mismatch yields 0.
func cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot
}

// UpsertMessageEmbedding stores the embedding for one message. The vector is
// L2-normalized before it is written; empty, NaN/Inf or zero vectors are
// rejected so a broken provider response never becomes a permanent row.
func (s *Store) UpsertMessageEmbedding(ctx context.Context, messageID int64, model string, vec []float32) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return errors.New("store: upsert embedding: model is required")
	}
	if messageID <= 0 {
		return errors.New("store: upsert embedding: message id is required")
	}
	if len(vec) == 0 {
		return errors.New("store: upsert embedding: empty vector")
	}
	unit := normalize(vec)
	if unit == nil {
		return errors.New("store: upsert embedding: vector is zero or contains NaN/Inf")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO message_embeddings (message_id, model, dim, vector, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(message_id) DO UPDATE SET
			model = excluded.model,
			dim = excluded.dim,
			vector = excluded.vector,
			updated_at = excluded.updated_at`,
		messageID, model, len(unit), encodeVector(unit), formatDBTime(nowUTC()))
	if err != nil {
		return fmt.Errorf("store: upsert embedding: %w", err)
	}
	return nil
}

// MessageEmbedding loads the stored (already normalized) vector for a message.
func (s *Store) MessageEmbedding(ctx context.Context, messageID int64) (vec []float32, model string, ok bool, err error) {
	var blob []byte
	row := s.db.QueryRowContext(ctx,
		`SELECT model, vector FROM message_embeddings WHERE message_id = ?`, messageID)
	if scanErr := row.Scan(&model, &blob); scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil, "", false, nil
		}
		return nil, "", false, fmt.Errorf("store: message embedding: %w", scanErr)
	}
	vec, err = decodeVector(blob)
	if err != nil {
		return nil, "", false, err
	}
	return vec, model, true, nil
}

// MessagesNeedingEmbedding returns indexable messages after afterID, oldest
// first, that have no embedding for model — or whose stored dim no longer
// matches expectedDim (a positive value pins the configured dimensions). Only
// user/assistant/summary rows with non-blank content are candidates: tool
// output is high-volume noise and system rows are local context injection, so
// neither is worth sending to an embedding endpoint.
// Indexable content is anything with a visible character: SQLite's one-arg
// trim() strips only spaces, so the character set spells out whitespace.
func (s *Store) MessagesNeedingEmbedding(ctx context.Context, model string, expectedDim int, afterID int64, limit int) ([]EmbeddingCandidate, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT m.id, m.session_id, m.role, m.content, m.created_at
		 FROM messages m
		 LEFT JOIN message_embeddings e ON e.message_id = m.id
		 WHERE m.id > ?
		   AND m.role IN ('user', 'assistant', 'summary')
		   AND length(trim(m.content, char(9, 10, 13, 32))) > 0
		   AND (e.message_id IS NULL OR e.model != ?
		        OR (? > 0 AND e.dim != ?))
		 ORDER BY m.id ASC
		 LIMIT ?`,
		afterID, model, expectedDim, expectedDim, limit)
	if err != nil {
		return nil, fmt.Errorf("store: messages needing embedding: %w", err)
	}
	defer rows.Close()

	out := make([]EmbeddingCandidate, 0, limit)
	for rows.Next() {
		var c EmbeddingCandidate
		if err := rows.Scan(&c.MessageID, &c.SessionID, &c.Role, &c.Content, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SearchMessagesByVector ranks up to maxScan stored embeddings of model by
// cosine similarity to query and returns the best limit matches. The scan is
// bounded and streams one row at a time into a heap of size limit, so it never
// holds more than the result set in memory and never queries anything else
// while the single connection is checked out. Hits carry Rank 0; the caller
// fuses them with full-text results.
//
// truncated reports that more rows were eligible than maxScan, so ranking was
// done over the newest maxScan messages only.
func (s *Store) SearchMessagesByVector(ctx context.Context, model string, query []float32, excludeSessionID string, limit, maxScan int) (hits []SearchHit, truncated bool, err error) {
	model = strings.TrimSpace(model)
	if model == "" || len(query) == 0 {
		return nil, false, nil
	}
	if limit <= 0 {
		return nil, false, nil
	}
	if maxScan <= 0 {
		return nil, false, errors.New("store: vector search: max_scan must be positive")
	}
	if limit > 200 {
		limit = 200
	}
	unit := normalize(query)
	if unit == nil {
		return nil, false, errors.New("store: vector search: query vector is zero or contains NaN/Inf")
	}

	var b strings.Builder
	b.WriteString(`SELECT m.id, m.session_id, COALESCE(s.title, ''), COALESCE(s.source, ''),
		m.role, m.content, m.created_at, e.vector
	FROM message_embeddings e
	JOIN messages m ON m.id = e.message_id
	LEFT JOIN sessions s ON s.id = m.session_id
	WHERE e.model = ? AND e.dim = ?`)
	args := []any{model, len(unit)}
	if excludeSessionID != "" {
		b.WriteString(` AND m.session_id != ?`)
		args = append(args, excludeSessionID)
	}
	b.WriteString(` ORDER BY m.id DESC LIMIT ?`)
	args = append(args, maxScan+1)

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, false, fmt.Errorf("store: vector search: %w", err)
	}
	defer rows.Close()

	top := &hitHeap{}
	heap.Init(top)
	seen := 0
	for rows.Next() {
		if seen >= maxScan {
			truncated = true
			break
		}
		seen++
		var (
			h       SearchHit
			content string
			blob    []byte
		)
		if err := rows.Scan(&h.MessageID, &h.SessionID, &h.SessionTitle, &h.Source,
			&h.Role, &content, &h.CreatedAt, &blob); err != nil {
			return nil, truncated, err
		}
		vec, err := decodeVector(blob)
		if err != nil {
			// A corrupt row must not fail the whole search; skip it.
			continue
		}
		h.Snippet = collapseWhitespace(truncateRunes(content, 96))
		h.Rank = 0
		score := cosine(unit, vec)
		entry := scoredHit{score: score, hit: h}
		if top.Len() < limit {
			heap.Push(top, entry)
		} else if top.Len() > 0 && betterHit(entry, (*top)[0]) {
			(*top)[0] = entry
			heap.Fix(top, 0)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, truncated, fmt.Errorf("store: vector search: %w", err)
	}

	hits = make([]SearchHit, top.Len())
	for i := len(hits) - 1; i >= 0; i-- {
		hits[i] = heap.Pop(top).(scoredHit).hit
	}
	return hits, truncated, nil
}

// scoredHit pairs a hit with its similarity for heap ordering.
type scoredHit struct {
	score float64
	hit   SearchHit
}

// betterHit reports whether a ranks above b. Ties go to the newer (larger)
// message id so ordering is deterministic.
func betterHit(a, b scoredHit) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	return a.hit.MessageID > b.hit.MessageID
}

// hitHeap is a min-heap of scored hits: the root is the weakest match, so the
// scan can keep only the best limit entries.
type hitHeap []scoredHit

func (h hitHeap) Len() int { return len(h) }
func (h hitHeap) Less(i, j int) bool {
	// The weakest hit is "less": it sits at the root and gets replaced first.
	return betterHit(h[j], h[i])
}
func (h hitHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *hitHeap) Push(x any)   { *h = append(*h, x.(scoredHit)) }
func (h *hitHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// CountMessageEmbeddings counts stored embeddings for model.
func (s *Store) CountMessageEmbeddings(ctx context.Context, model string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM message_embeddings WHERE model = ?`, strings.TrimSpace(model)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count embeddings: %w", err)
	}
	return n, nil
}

// PruneMessageEmbeddings deletes every embedding whose model is not keepModel,
// which reclaims rows left behind by a model switch.
func (s *Store) PruneMessageEmbeddings(ctx context.Context, keepModel string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM message_embeddings WHERE model != ?`, strings.TrimSpace(keepModel))
	if err != nil {
		return 0, fmt.Errorf("store: prune embeddings: %w", err)
	}
	return res.RowsAffected()
}
