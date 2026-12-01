package store

import (
	"context"
	"math"
	"testing"
)

func mustUpsertEmbedding(t *testing.T, s *Store, messageID int64, model string, vec []float32) {
	t.Helper()
	if err := s.UpsertMessageEmbedding(context.Background(), messageID, model, vec); err != nil {
		t.Fatalf("UpsertMessageEmbedding(%d): %v", messageID, err)
	}
}

func countEmbeddings(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM message_embeddings`).Scan(&n); err != nil {
		t.Fatalf("count embeddings: %v", err)
	}
	return n
}

func TestEncodeDecodeVectorRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		in   []float32
	}{
		{"empty", []float32{}},
		{"unit", []float32{1, 0}},
		{"negative-and-zero", []float32{-0.5, 0, 0.5, 0.25}},
		{"single", []float32{3.25}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decoded, err := decodeVector(encodeVector(tc.in))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(decoded) != len(tc.in) {
				t.Fatalf("len = %d, want %d", len(decoded), len(tc.in))
			}
			for i := range tc.in {
				if decoded[i] != tc.in[i] {
					t.Fatalf("[%d] = %v, want %v", i, decoded[i], tc.in[i])
				}
			}
		})
	}
}

func TestDecodeVectorRejectsBadLength(t *testing.T) {
	if _, err := decodeVector([]byte{1, 2, 3}); err == nil {
		t.Fatal("decodeVector accepted a 3-byte blob")
	}
}

func TestEncodeVectorLittleEndian(t *testing.T) {
	// 1.0f is 0x3F800000; little-endian files must start with the low byte.
	buf := encodeVector([]float32{1})
	want := []byte{0x00, 0x00, 0x80, 0x3f}
	if len(buf) != 4 || buf[0] != want[0] || buf[1] != want[1] || buf[2] != want[2] || buf[3] != want[3] {
		t.Fatalf("encodeVector(1) = % x, want % x", buf, want)
	}
}

func TestCosine(t *testing.T) {
	cases := []struct {
		name string
		a, b []float32
		want float64
	}{
		{"identical", []float32{1, 0}, []float32{1, 0}, 1},
		{"orthogonal", []float32{1, 0}, []float32{0, 1}, 0},
		{"opposite", []float32{1, 0}, []float32{-1, 0}, -1},
		{"mismatched length", []float32{1, 0}, []float32{1, 0, 0}, 0},
		{"empty", nil, nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cosine(tc.a, tc.b); math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("cosine = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUpsertMessageEmbeddingRejectsBadVectors(t *testing.T) {
	s := openTestStore(t)
	sess := mustCreateSession(t, s, "cli")
	msg := mustAppend(t, s, sess.ID, "user", "hello")

	cases := []struct {
		name string
		vec  []float32
	}{
		{"empty", nil},
		{"zero", []float32{0, 0}},
		{"nan", []float32{float32(math.NaN()), 1}},
		{"inf", []float32{float32(math.Inf(1)), 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.UpsertMessageEmbedding(context.Background(), msg.ID, "m1", tc.vec); err == nil {
				t.Fatalf("upsert accepted %s vector", tc.name)
			}
			if n := countEmbeddings(t, s); n != 0 {
				t.Fatalf("rows = %d after rejected upsert", n)
			}
		})
	}
	if err := s.UpsertMessageEmbedding(context.Background(), msg.ID, "", []float32{1, 0}); err == nil {
		t.Fatal("upsert accepted an empty model")
	}
}

func TestUpsertMessageEmbeddingIdempotentAndNormalizes(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	msg := mustAppend(t, s, sess.ID, "user", "hello")

	mustUpsertEmbedding(t, s, msg.ID, "m1", []float32{3, 4})
	mustUpsertEmbedding(t, s, msg.ID, "m1", []float32{0, 2})

	if n := countEmbeddings(t, s); n != 1 {
		t.Fatalf("rows = %d, want 1 (upsert by message_id)", n)
	}
	vec, model, ok, err := s.MessageEmbedding(ctx, msg.ID)
	if err != nil || !ok {
		t.Fatalf("MessageEmbedding = (%v, %q, %v, %v)", vec, model, ok, err)
	}
	if model != "m1" {
		t.Fatalf("model = %q", model)
	}
	// {0, 2} normalizes to {0, 1}.
	if len(vec) != 2 || math.Abs(float64(vec[0])) > 1e-6 || math.Abs(float64(vec[1])-1) > 1e-6 {
		t.Fatalf("stored vector = %v, want ~[0 1]", vec)
	}
}

func TestMessageEmbeddingMissing(t *testing.T) {
	s := openTestStore(t)
	vec, model, ok, err := s.MessageEmbedding(context.Background(), 999)
	if err != nil || ok || vec != nil || model != "" {
		t.Fatalf("missing embedding = (%v, %q, %v, %v)", vec, model, ok, err)
	}
}

func TestEmbeddingsCascadeOnDeleteSession(t *testing.T) {
	s := openTestStore(t)
	sess := mustCreateSession(t, s, "cli")
	m1 := mustAppend(t, s, sess.ID, "user", "first")
	m2 := mustAppend(t, s, sess.ID, "assistant", "second")
	mustUpsertEmbedding(t, s, m1.ID, "m1", []float32{1, 0})
	mustUpsertEmbedding(t, s, m2.ID, "m1", []float32{0, 1})
	if n := countEmbeddings(t, s); n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
	if err := s.DeleteSession(context.Background(), sess.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if n := countEmbeddings(t, s); n != 0 {
		t.Fatalf("rows after DeleteSession = %d, want 0 (cascade)", n)
	}
}

func TestEmbeddingsCascadeOnDeleteLastTurn(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	u1 := mustAppend(t, s, sess.ID, "user", "old question")
	a1 := mustAppend(t, s, sess.ID, "assistant", "old answer")
	u2 := mustAppend(t, s, sess.ID, "user", "new question")
	a2 := mustAppend(t, s, sess.ID, "assistant", "new answer")
	for _, m := range []*Message{u1, a1, u2, a2} {
		mustUpsertEmbedding(t, s, m.ID, "m1", []float32{1, 0})
	}
	if _, removed, err := s.DeleteLastTurn(ctx, sess.ID); err != nil || removed != 2 {
		t.Fatalf("DeleteLastTurn = (%d, %v)", removed, err)
	}
	if n := countEmbeddings(t, s); n != 2 {
		t.Fatalf("rows = %d, want 2 (earlier turn kept)", n)
	}
	for _, id := range []int64{u1.ID, a1.ID} {
		if _, _, ok, _ := s.MessageEmbedding(ctx, id); !ok {
			t.Fatalf("embedding for early message %d vanished", id)
		}
	}
	for _, id := range []int64{u2.ID, a2.ID} {
		if _, _, ok, _ := s.MessageEmbedding(ctx, id); ok {
			t.Fatalf("embedding for deleted message %d survived", id)
		}
	}
}

func TestMessagesNeedingEmbedding(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	user := mustAppend(t, s, sess.ID, "user", "user text")
	assistant := mustAppend(t, s, sess.ID, "assistant", "assistant text")
	_ = mustAppend(t, s, sess.ID, "tool", "tool output")
	_ = mustAppend(t, s, sess.ID, "system", "system context")
	_ = mustAppend(t, s, sess.ID, "user", "   \n\t ")

	cands, err := s.MessagesNeedingEmbedding(ctx, "m1", 0, 0, 50)
	if err != nil {
		t.Fatalf("MessagesNeedingEmbedding: %v", err)
	}
	gotIDs := make([]int64, len(cands))
	for i, c := range cands {
		gotIDs[i] = c.MessageID
	}
	wantIDs := []int64{user.ID, assistant.ID}
	if len(gotIDs) != len(wantIDs) || gotIDs[0] != wantIDs[0] || gotIDs[1] != wantIDs[1] {
		t.Fatalf("candidates = %v, want %v (tool/system/blank filtered)", gotIDs, wantIDs)
	}
	if cands[0].SessionID != sess.ID || cands[0].Role != "user" || cands[0].Content != "user text" || cands[0].CreatedAt.IsZero() {
		t.Fatalf("candidate fields incomplete: %+v", cands[0])
	}

	// Once embedded for the same model, they are no longer candidates.
	mustUpsertEmbedding(t, s, user.ID, "m1", []float32{1, 0})
	mustUpsertEmbedding(t, s, assistant.ID, "m1", []float32{1, 0})
	cands, err = s.MessagesNeedingEmbedding(ctx, "m1", 0, 0, 50)
	if err != nil || len(cands) != 0 {
		t.Fatalf("after upsert candidates = %v, %v", cands, err)
	}

	// A different model makes them stale again.
	cands, err = s.MessagesNeedingEmbedding(ctx, "m2", 0, 0, 50)
	if err != nil || len(cands) != 2 {
		t.Fatalf("model switch candidates = %d, %v; want 2", len(cands), err)
	}

	// A dimension change (same model) also re-embeds.
	cands, err = s.MessagesNeedingEmbedding(ctx, "m1", 8, 0, 50)
	if err != nil || len(cands) != 2 {
		t.Fatalf("dim change candidates = %d, %v; want 2", len(cands), err)
	}

	// afterID skips older rows.
	cands, err = s.MessagesNeedingEmbedding(ctx, "m2", 0, user.ID, 50)
	if err != nil || len(cands) != 1 || cands[0].MessageID != assistant.ID {
		t.Fatalf("afterID candidates = %+v, %v", cands, err)
	}

	// limit caps the batch.
	cands, err = s.MessagesNeedingEmbedding(ctx, "m2", 0, 0, 1)
	if err != nil || len(cands) != 1 || cands[0].MessageID != user.ID {
		t.Fatalf("limit candidates = %+v, %v", cands, err)
	}
}

func TestSearchMessagesByVectorRankingAndFields(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "discord")
	if err := s.UpdateSession(ctx, sess.ID, "Vector session", "", ""); err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}
	cat := mustAppend(t, s, sess.ID, "user", "a story about a cat")
	dog := mustAppend(t, s, sess.ID, "assistant", "a story about a dog")
	car := mustAppend(t, s, sess.ID, "user", "a story about a car")

	mustUpsertEmbedding(t, s, cat.ID, "m1", []float32{1, 0, 0})
	mustUpsertEmbedding(t, s, dog.ID, "m1", []float32{0, 1, 0})
	mustUpsertEmbedding(t, s, car.ID, "m1", []float32{0.9, 0.1, 0})

	hits, truncated, err := s.SearchMessagesByVector(ctx, "m1", []float32{1, 0, 0}, "", 2, 5000)
	if err != nil {
		t.Fatalf("SearchMessagesByVector: %v", err)
	}
	if truncated {
		t.Fatal("unexpected truncation")
	}
	if len(hits) != 2 {
		t.Fatalf("hits = %d, want 2", len(hits))
	}
	if hits[0].MessageID != cat.ID || hits[1].MessageID != car.ID {
		t.Fatalf("order = [%d %d], want [%d %d]", hits[0].MessageID, hits[1].MessageID, cat.ID, car.ID)
	}
	top := hits[0]
	if top.SessionID != sess.ID || top.SessionTitle != "Vector session" || top.Source != "discord" ||
		top.Role != "user" || top.CreatedAt.IsZero() || top.Snippet == "" || top.Rank != 0 {
		t.Fatalf("hit fields incomplete: %+v", top)
	}
}

func TestSearchMessagesByVectorExcludeAndEmpty(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	msg := mustAppend(t, s, sess.ID, "user", "only message")
	mustUpsertEmbedding(t, s, msg.ID, "m1", []float32{1, 0})

	hits, _, err := s.SearchMessagesByVector(ctx, "m1", []float32{1, 0}, sess.ID, 5, 100)
	if err != nil || len(hits) != 0 {
		t.Fatalf("excluded search = %v, %v", hits, err)
	}

	fresh := openTestStore(t)
	hits, _, err = fresh.SearchMessagesByVector(ctx, "m1", []float32{1, 0}, "", 5, 100)
	if err != nil || len(hits) != 0 {
		t.Fatalf("empty store search = %v, %v", hits, err)
	}

	// A query vector of a different dim matches nothing (SQL filter).
	hits, _, err = s.SearchMessagesByVector(ctx, "m1", []float32{1, 0, 0}, "", 5, 100)
	if err != nil || len(hits) != 0 {
		t.Fatalf("dim-mismatch search = %v, %v", hits, err)
	}

	if _, _, err := s.SearchMessagesByVector(ctx, "m1", []float32{0, 0}, "", 5, 100); err == nil {
		t.Fatal("zero query vector accepted")
	}
	if _, _, err := s.SearchMessagesByVector(ctx, "m1", []float32{1, 0}, "", 5, 0); err == nil {
		t.Fatal("maxScan=0 accepted")
	}
}

func TestSearchMessagesByVectorTruncatesAtMaxScan(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	for i := 0; i < 5; i++ {
		m := mustAppend(t, s, sess.ID, "user", "message")
		mustUpsertEmbedding(t, s, m.ID, "m1", []float32{1, float32(i)})
	}
	hits, truncated, err := s.SearchMessagesByVector(ctx, "m1", []float32{1, 0}, "", 5, 3)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if !truncated {
		t.Fatal("expected truncated=true when eligible rows exceed maxScan")
	}
	if len(hits) != 3 {
		t.Fatalf("hits = %d, want 3 (bounded by maxScan)", len(hits))
	}
}

func TestSearchMessagesByVectorTieBreakPrefersNewer(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	oldMsg := mustAppend(t, s, sess.ID, "user", "old")
	newMsg := mustAppend(t, s, sess.ID, "user", "new")
	mustUpsertEmbedding(t, s, oldMsg.ID, "m1", []float32{1, 0})
	mustUpsertEmbedding(t, s, newMsg.ID, "m1", []float32{1, 0})

	hits, _, err := s.SearchMessagesByVector(ctx, "m1", []float32{1, 0}, "", 2, 100)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 2 || hits[0].MessageID != newMsg.ID {
		t.Fatalf("tie order = %+v, want newer message first", hits)
	}
}

func TestCountAndPruneMessageEmbeddings(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	m1 := mustAppend(t, s, sess.ID, "user", "one")
	m2 := mustAppend(t, s, sess.ID, "user", "two")
	mustUpsertEmbedding(t, s, m1.ID, "m1", []float32{1, 0})
	mustUpsertEmbedding(t, s, m2.ID, "m2", []float32{1, 0})

	if n, err := s.CountMessageEmbeddings(ctx, "m1"); err != nil || n != 1 {
		t.Fatalf("count m1 = %d, %v", n, err)
	}
	removed, err := s.PruneMessageEmbeddings(ctx, "m1")
	if err != nil || removed != 1 {
		t.Fatalf("prune = %d, %v", removed, err)
	}
	if n, _ := s.CountMessageEmbeddings(ctx, "m2"); n != 0 {
		t.Fatalf("m2 rows after prune = %d", n)
	}
	if _, _, ok, _ := s.MessageEmbedding(ctx, m1.ID); !ok {
		t.Fatal("kept-model row was pruned")
	}
}
