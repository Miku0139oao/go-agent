package tools

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// fakeSearcher is a SessionSearcher returning canned hits or an error.
type fakeSearcher struct {
	mu    sync.Mutex
	hits  []store.SearchHit
	err   error
	calls int
	last  struct {
		query   string
		exclude string
		limit   int
	}
}

func (f *fakeSearcher) SearchSessions(_ context.Context, query, exclude string, limit int) ([]store.SearchHit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.last.query = query
	f.last.exclude = exclude
	f.last.limit = limit
	if f.err != nil {
		return nil, f.err
	}
	return f.hits, nil
}

func (f *fakeSearcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

const hybridDescriptionSuffix = " When semantic recall is enabled it also matches paraphrases."

func TestSessionSearchHybridUsesSearcher(t *testing.T) {
	st := openSessionSearchStore(t)
	searcher := &fakeSearcher{hits: []store.SearchHit{
		{SessionID: "s1", SessionTitle: "Semantic session", Source: "discord", MessageID: 11, Role: "user", Snippet: "semantic hit one"},
		{SessionID: "s1", SessionTitle: "Semantic session", Source: "discord", MessageID: 12, Role: "assistant", Snippet: "semantic hit two"},
	}}
	tool := NewSessionSearchTool(st, nil)
	tool.SetSearcher(searcher, nil)

	if !strings.HasSuffix(tool.Description(), hybridDescriptionSuffix) {
		t.Fatalf("hybrid description = %q", tool.Description())
	}

	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"query": "paraphrased", "limit": 5}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if searcher.callCount() != 1 {
		t.Fatalf("searcher calls = %d", searcher.callCount())
	}
	for _, want := range []string{`Found 2 match(es) for "paraphrased"`, "Semantic session", "source: discord", "- [user] semantic hit one", "- [assistant] semantic hit two"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestSessionSearchHybridFallsBackAndWarnsOnce(t *testing.T) {
	st := openSessionSearchStore(t)
	ctx := context.Background()
	sess := &store.Session{Source: "cli", Provider: "openai", Model: "gpt-4o"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("session: %v", err)
	}
	if err := st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: "user", Content: "the quarkledger index"}); err != nil {
		t.Fatalf("append: %v", err)
	}

	searcher := &fakeSearcher{err: errors.New("vector arm down")}
	var warnings []string
	tool := NewSessionSearchTool(st, nil)
	tool.SetSearcher(searcher, func(msg string) { warnings = append(warnings, msg) })

	for i := 0; i < 3; i++ {
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{"query": "quarkledger"}))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !strings.Contains(out, "quarkledger") {
			t.Fatalf("fallback output lacks the FTS hit:\n%s", out)
		}
	}
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly one", warnings)
	}
	if searcher.callCount() != 3 {
		t.Fatalf("searcher calls = %d", searcher.callCount())
	}
}

func TestSessionSearchNilSearcherBehavesAsBefore(t *testing.T) {
	st := openSessionSearchStore(t)
	ctx := context.Background()
	sess := &store.Session{Source: "cli", Provider: "openai", Model: "gpt-4o"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("session: %v", err)
	}
	if err := st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: "user", Content: "the quarkledger index"}); err != nil {
		t.Fatalf("append: %v", err)
	}

	tool := NewSessionSearchTool(st, nil)
	if strings.Contains(tool.Description(), "semantic recall") {
		t.Fatalf("description mentions semantic recall without a searcher: %q", tool.Description())
	}
	out, err := tool.Execute(ctx, mustJSON(t, map[string]any{"query": "quarkledger"}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, `Found 1 match(es) for "quarkledger"`) {
		t.Fatalf("output = %q", out)
	}

	// The old exact description survives byte-for-byte when no searcher is set.
	wantDesc := "Search past conversation history across all sessions using full-text search, " +
		"including messages that were compressed out of the active context window. " +
		"Returns grouped snippets with session title, id, source, date and role."
	if tool.Description() != wantDesc {
		t.Fatalf("nil-searcher description drifted:\n%q", tool.Description())
	}
}

// openSessionSearchStore opens an in-memory store for tool tests.
func openSessionSearchStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}
