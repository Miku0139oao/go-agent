package embeddings

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

func TestFuseRRF(t *testing.T) {
	cases := []struct {
		name string
		arms [][]int64
		k    int
		want []int64
	}{
		{"empty", nil, 60, nil},
		{"single arm", [][]int64{{1, 2, 3}}, 60, []int64{1, 2, 3}},
		{"spec example", [][]int64{{1, 2, 3}, {3, 2, 4}}, 60, []int64{3, 2, 1, 4}},
		{"duplicate ids collapse", [][]int64{{1, 2, 2}, {1}}, 60, []int64{1, 2}},
		{"tie prefers newer id", [][]int64{{7}, {9}}, 60, []int64{9, 7}},
		{"zero and negative ids ignored", [][]int64{{0, -1, 5}}, 60, []int64{5}},
		{"k zero falls back to 60", [][]int64{{1}, {2, 3}}, 0, []int64{2, 1, 3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FuseRRF(tc.arms, tc.k)
			if len(got) != len(tc.want) {
				t.Fatalf("FuseRRF = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("FuseRRF = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// seedSearchStore creates a store with three sessions/messages and matching
// embeddings: cat-content embedded as [1,0], dog as [0,1], car as [0.6,0.8].
func seedSearchStore(t *testing.T) (*store.Store, map[string]int64) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	ids := map[string]int64{}
	type seed struct {
		source, title, role, content string
		vec                          []float32
	}
	for _, sd := range []seed{
		{"cli", "Cat talk", "user", "my feline likes sunbeams", []float32{1, 0}},
		{"discord", "Dog talk", "assistant", "the hound barked loudly", []float32{0, 1}},
		{"cli", "Car talk", "user", "the engine hums on the highway", []float32{0.6, 0.8}},
	} {
		sess := &store.Session{Source: sd.source, Provider: "openai", Model: "gpt-4o"}
		if err := st.CreateSession(ctx, sess); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if err := st.UpdateSession(ctx, sess.ID, sd.title, "", ""); err != nil {
			t.Fatalf("title: %v", err)
		}
		msg := &store.Message{SessionID: sess.ID, Role: sd.role, Content: sd.content}
		if err := st.AppendMessage(ctx, msg); err != nil {
			t.Fatalf("append: %v", err)
		}
		if err := st.UpsertMessageEmbedding(ctx, msg.ID, "test-model", sd.vec); err != nil {
			t.Fatalf("embed: %v", err)
		}
		ids[sd.title] = msg.ID
	}
	return st, ids
}

func TestSearcherSemanticOnlyHit(t *testing.T) {
	st, ids := seedSearchStore(t)
	// "kitty" appears in no message, so FTS finds nothing; the fake maps it to
	// the cat vector, so the vector arm must surface the feline message.
	fake := newFakeEmbedder(map[string][]float32{"kitty": {1, 0}}, []float32{0, 1})
	s := NewSearcher(st, fake, "test-model", 50, 60, 5000, 2*time.Second, func(msg string) { t.Logf("warn: %s", msg) })

	hits, err := s.SearchSessions(context.Background(), "kitty", "", 8)
	if err != nil {
		t.Fatalf("SearchSessions: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("semantic-only query returned nothing")
	}
	if hits[0].MessageID != ids["Cat talk"] {
		t.Fatalf("top hit = %d, want cat message %d", hits[0].MessageID, ids["Cat talk"])
	}
	top := hits[0]
	if top.SessionTitle != "Cat talk" || top.Source != "cli" || top.Role != "user" ||
		top.CreatedAt.IsZero() || top.Snippet == "" || top.Rank <= 0 {
		t.Fatalf("hit fields incomplete: %+v", top)
	}
}

func TestSearcherFusesArms(t *testing.T) {
	st, ids := seedSearchStore(t)
	fake := newFakeEmbedder(map[string][]float32{"feline": {1, 0}, "hound": {0, 1}}, []float32{0, 1})
	s := NewSearcher(st, fake, "test-model", 50, 60, 5000, 2*time.Second, nil)

	// "barked" matches the dog message in FTS; "kitty" maps to cat in vector.
	hits, err := s.SearchSessions(context.Background(), "barked", "", 8)
	if err != nil {
		t.Fatalf("SearchSessions: %v", err)
	}
	if len(hits) == 0 || hits[0].MessageID != ids["Dog talk"] {
		t.Fatalf("fts top hit = %+v", hits)
	}
	for _, h := range hits {
		if h.Rank <= 0 {
			t.Fatalf("hit without a fused rank: %+v", h)
		}
	}
}

func TestSearcherFallsBackAndWarnsOnceWithCooldown(t *testing.T) {
	st, ids := seedSearchStore(t)
	fake := newFakeEmbedder(map[string][]float32{"feline": {1, 0}}, []float32{0, 1})
	fake.err = errors.New("endpoint offline")
	var (
		mu    sync.Mutex
		warns []string
	)
	s := NewSearcher(st, fake, "test-model", 50, 60, 5000, 2*time.Second, func(msg string) {
		mu.Lock()
		warns = append(warns, msg)
		mu.Unlock()
	})

	hits, err := s.SearchSessions(context.Background(), "feline", "", 8)
	if err != nil {
		t.Fatalf("SearchSessions: %v", err)
	}
	if len(hits) != 1 || hits[0].MessageID != ids["Cat talk"] {
		t.Fatalf("fallback hits = %+v", hits)
	}
	if fake.callCount() != 1 {
		t.Fatalf("embed calls = %d, want 1", fake.callCount())
	}
	// Second search within the cooldown must not call the embedder again.
	if _, err := s.SearchSessions(context.Background(), "feline", "", 8); err != nil {
		t.Fatalf("second SearchSessions: %v", err)
	}
	if fake.callCount() != 1 {
		t.Fatalf("embed calls = %d after cooldown, want 1", fake.callCount())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(warns) != 1 {
		t.Fatalf("warnings = %v, want exactly one", warns)
	}
}

func TestSearcherCooldownExpires(t *testing.T) {
	st, _ := seedSearchStore(t)
	fake := newFakeEmbedder(map[string][]float32{"feline": {1, 0}}, []float32{0, 1})
	fake.err = errors.New("offline")
	s := NewSearcher(st, fake, "test-model", 50, 60, 5000, time.Second, nil)
	now := time.Now()
	s.now = func() time.Time { return now }

	if _, err := s.SearchSessions(context.Background(), "feline", "", 8); err != nil {
		t.Fatalf("first search: %v", err)
	}
	now = now.Add(failCooldown + time.Second)
	if _, err := s.SearchSessions(context.Background(), "feline", "", 8); err != nil {
		t.Fatalf("second search: %v", err)
	}
	if fake.callCount() != 2 {
		t.Fatalf("embed calls = %d, want 2 after the cooldown", fake.callCount())
	}
}

func TestSearcherCallerCancellationIsNotAFailure(t *testing.T) {
	st, _ := seedSearchStore(t)
	// The fake cancels the caller's context mid-flight, emulating a search the
	// caller abandoned while the query embedding was in progress.
	var cancel context.CancelFunc
	fake := newFakeEmbedder(map[string][]float32{"feline": {1, 0}}, []float32{0, 1})
	fake.err = context.Canceled
	warned := 0
	s := NewSearcher(st, fake, "test-model", 50, 60, 5000, time.Second, func(string) { warned++ })

	ctx, cancelFn := context.WithCancel(context.Background())
	cancel = cancelFn
	fake.onCall = func() { cancel() }
	hits, err := s.SearchSessions(ctx, "feline", "", 8)
	if err != nil {
		t.Fatalf("SearchSessions: %v", err)
	}
	if len(hits) == 0 || hits[0].MessageID == 0 {
		t.Fatalf("expected the FTS arm's hits, got %+v", hits)
	}
	if warned != 0 {
		t.Fatalf("warned %d times on caller cancellation", warned)
	}
	if fake.callCount() != 1 {
		t.Fatalf("embed calls = %d, want 1", fake.callCount())
	}
}

func TestSearcherTopNBelowLimitStillFills(t *testing.T) {
	st, ids := seedSearchStore(t)
	_ = ids
	// Add more FTS-matching messages so limit-sized results exist.
	ctx := context.Background()
	sess := &store.Session{Source: "cli", Provider: "openai", Model: "gpt-4o"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("session: %v", err)
	}
	for i := 0; i < 6; i++ {
		msg := &store.Message{SessionID: sess.ID, Role: "user", Content: "feline note number"}
		if err := st.AppendMessage(ctx, msg); err != nil {
			t.Fatalf("append: %v", err)
		}
		if err := st.UpsertMessageEmbedding(ctx, msg.ID, "test-model", []float32{1, 0}); err != nil {
			t.Fatalf("embed: %v", err)
		}
	}
	fake := newFakeEmbedder(map[string][]float32{"feline": {1, 0}}, []float32{0, 1})
	s := NewSearcher(st, fake, "test-model", 2, 60, 5000, time.Second, nil) // topN far below limit

	hits, err := s.SearchSessions(ctx, "feline", "", 8)
	if err != nil {
		t.Fatalf("SearchSessions: %v", err)
	}
	if len(hits) < 8 {
		t.Fatalf("hits = %d, want at least 8 (armN must grow to limit)", len(hits))
	}
}

func TestSearcherExcludesSession(t *testing.T) {
	st, _ := seedSearchStore(t)
	fake := newFakeEmbedder(map[string][]float32{"kitty": {1, 0}}, []float32{0, 1})
	s := NewSearcher(st, fake, "test-model", 50, 60, 5000, time.Second, nil)

	// Find the cat session id to exclude.
	hits, err := s.SearchSessions(context.Background(), "kitty", "", 8)
	if err != nil || len(hits) == 0 {
		t.Fatalf("search: %v %v", hits, err)
	}
	exclude := hits[0].SessionID
	got, err := s.SearchSessions(context.Background(), "kitty", exclude, 8)
	if err != nil {
		t.Fatalf("excluded search: %v", err)
	}
	for _, h := range got {
		if h.SessionID == exclude {
			t.Fatalf("excluded session leaked: %+v", h)
		}
	}
}

func TestSearcherEmptyQueryFTSSemantics(t *testing.T) {
	st, _ := seedSearchStore(t)
	fake := newFakeEmbedder(map[string][]float32{}, []float32{1, 0})
	s := NewSearcher(st, fake, "test-model", 50, 60, 5000, time.Second, nil)
	hits, err := s.SearchSessions(context.Background(), "   ", "", 8)
	if err != nil || len(hits) != 0 {
		t.Fatalf("blank query = (%v, %v)", hits, err)
	}
}
