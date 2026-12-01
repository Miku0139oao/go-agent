package embeddings

import "sort"

// FuseRRF merges ranked arms with Reciprocal Rank Fusion:
// score(d) = Σ_arm 1/(k + rank_arm(d)), ranks starting at 1. It returns the
// distinct message ids ordered best first; ties go to the larger (newer) id so
// the result is deterministic. A non-positive k falls back to 60.
//
// For example arms [1,2,3] and [3,2,4] at k=60 score id3 = 1/63+1/61 slightly
// above id2 = 2/62, so the order is [3, 2, 1, 4].
func FuseRRF(arms [][]int64, k int) []int64 {
	if k <= 0 {
		k = 60
	}
	scores := make(map[int64]float64)
	for _, arm := range arms {
		for i, id := range arm {
			if id <= 0 {
				continue
			}
			scores[id] += 1 / float64(k+i+1)
		}
	}
	if len(scores) == 0 {
		return nil
	}
	out := make([]int64, 0, len(scores))
	for id := range scores {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool {
		si, sj := scores[out[i]], scores[out[j]]
		if si != sj {
			return si > sj
		}
		return out[i] > out[j]
	})
	return out
}

// rrfScore reports the RRF score of the id at rank (0-based) in one arm; the
// Searcher uses it to fill SearchHit.Rank.
func rrfScore(k, rank int) float64 {
	if k <= 0 {
		k = 60
	}
	return 1 / float64(k+rank+1)
}
