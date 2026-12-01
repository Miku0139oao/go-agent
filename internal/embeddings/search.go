package embeddings

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// failCooldown is how long a failed vector arm is skipped before another try,
// so an offline endpoint costs one timeout per cooldown window, not one per
// search.
const failCooldown = 5 * time.Minute

// Searcher answers session_search queries with Hybrid retrieval: full-text
// hits from the store plus, when enabled and healthy, vector hits from the
// embedding index, fused with reciprocal rank fusion. Any vector-arm failure
// degrades to the full-text result — it never fails the search.
type Searcher struct {
	st       *store.Store
	embedder Embedder
	model    string
	topN     int
	rrfK     int
	maxScan  int
	timeout  time.Duration
	// OnWarn receives non-fatal problems (vector arm failures, truncation).
	OnWarn func(string)
	// now is overridable in-package so tests control the failure cooldown.
	now func() time.Time

	mu          sync.Mutex
	warned      bool
	truncWarned bool
	failUntil   time.Time
}

// NewSearcher builds a Searcher over st. embedder must be non-nil; topN, rrfK,
// maxScan and timeout fall back to sane values when non-positive.
func NewSearcher(st *store.Store, embedder Embedder, model string, topN, rrfK, maxScan int, timeout time.Duration, onWarn func(string)) *Searcher {
	if topN <= 0 {
		topN = 50
	}
	if topN > 200 {
		topN = 200
	}
	if rrfK <= 0 {
		rrfK = 60
	}
	if maxScan <= 0 {
		maxScan = 5000
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Searcher{
		st:       st,
		embedder: embedder,
		model:    model,
		topN:     topN,
		rrfK:     rrfK,
		maxScan:  maxScan,
		timeout:  timeout,
		OnWarn:   onWarn,
		now:      time.Now,
	}
}

// SearchSessions returns up to limit hits, fusing full-text and vector
// results. It is the tools.SessionSearcher contract; the interface is
// structural so the tools package stays out of this package's imports.
func (s *Searcher) SearchSessions(ctx context.Context, query, excludeSessionID string, limit int) ([]store.SearchHit, error) {
	if limit <= 0 {
		limit = 8
	}
	armN := s.topN
	if limit > armN {
		armN = limit
	}
	if armN > 200 {
		armN = 200
	}

	// The full-text arm runs first: it is local and fast, so its result is
	// available even when the vector arm is cooling down or times out.
	ftsHits, err := s.st.SearchMessages(ctx, query, excludeSessionID, armN)
	if err != nil {
		// FTS errors keep their existing semantics.
		return nil, err
	}
	// A blank query has no meaningful embedding; keep the pure-FTS result
	// (SearchMessages already returns nothing for it).
	if strings.TrimSpace(query) == "" {
		return ftsHits, nil
	}
	if ctx.Err() != nil {
		return ftsHits, nil
	}

	vecHits, truncated := s.vectorArm(ctx, query, excludeSessionID, armN)
	if truncated {
		s.warnTruncated()
	}
	if len(vecHits) == 0 {
		return ftsHits, nil
	}
	if len(ftsHits) == 0 {
		// Semantic-only recall is the point of the feature: paraphrase
		// queries with no keyword overlap still find their messages.
		for i := range vecHits {
			vecHits[i].Rank = rrfScore(s.rrfK, i)
		}
		return trimHits(vecHits, limit), nil
	}

	armFTS := make([]int64, len(ftsHits))
	for i, h := range ftsHits {
		armFTS[i] = h.MessageID
	}
	armVec := make([]int64, len(vecHits))
	for i, h := range vecHits {
		armVec[i] = h.MessageID
	}
	fused := FuseRRF([][]int64{armFTS, armVec}, s.rrfK)
	if len(fused) > limit {
		fused = fused[:limit]
	}

	// Rank each fused id by its position in the arm it came from, and copy the
	// full fields of whichever arm has them.
	ftsByID := make(map[int64]store.SearchHit, len(ftsHits))
	for _, h := range ftsHits {
		ftsByID[h.MessageID] = h
	}
	vecByID := make(map[int64]store.SearchHit, len(vecHits))
	for _, h := range vecHits {
		vecByID[h.MessageID] = h
	}
	out := make([]store.SearchHit, 0, len(fused))
	for _, id := range fused {
		hit, ok := ftsByID[id]
		if !ok {
			hit = vecByID[id]
		}
		score := 0.0
		for rank, armID := range armFTS {
			if armID == id {
				score += rrfScore(s.rrfK, rank)
				break
			}
		}
		for rank, armID := range armVec {
			if armID == id {
				score += rrfScore(s.rrfK, rank)
				break
			}
		}
		hit.Rank = score
		out = append(out, hit)
	}
	return out, nil
}

// vectorArm embeds the query and scans the index. Failures (timeout, HTTP,
// dimension mismatch, DB) are reported once and start a cooldown; caller
// cancellation is not a failure. It returns nil hits so the caller can fall
// back to full-text.
func (s *Searcher) vectorArm(ctx context.Context, query, excludeSessionID string, limit int) (hits []store.SearchHit, truncated bool) {
	s.mu.Lock()
	if s.now().Before(s.failUntil) {
		s.mu.Unlock()
		return nil, false
	}
	s.mu.Unlock()

	actx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	vectors, _, err := s.embedder.Embed(actx, []string{query})
	if err == nil && len(vectors) != 1 {
		err = fmt.Errorf("embeddings: embedder returned %d vectors for one query", len(vectors))
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, false // caller cancellation: no warning, no cooldown
		}
		s.fail(err)
		return nil, false
	}

	hits, truncated, err = s.st.SearchMessagesByVector(actx, s.model, vectors[0], excludeSessionID, limit, s.maxScan)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false
		}
		s.fail(err)
		return nil, false
	}
	return hits, truncated
}

// fail records the first vector-arm failure and starts the cooldown window.
func (s *Searcher) fail(err error) {
	s.mu.Lock()
	first := !s.warned
	s.warned = true
	s.failUntil = s.now().Add(failCooldown)
	s.mu.Unlock()
	if first && s.OnWarn != nil {
		s.OnWarn("embeddings: semantic recall disabled for a while after: " + err.Error())
	}
}

// warnTruncated reports the bounded vector scan once per process.
func (s *Searcher) warnTruncated() {
	s.mu.Lock()
	first := !s.truncWarned
	s.truncWarned = true
	scan := s.maxScan
	s.mu.Unlock()
	if first && s.OnWarn != nil {
		s.OnWarn(fmt.Sprintf("embeddings: vector arm truncated at %d messages", scan))
	}
}

// trimHits caps hits at limit without mutating the caller's slice.
func trimHits(hits []store.SearchHit, limit int) []store.SearchHit {
	if len(hits) <= limit {
		return hits
	}
	return hits[:limit]
}
