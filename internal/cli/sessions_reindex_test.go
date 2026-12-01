package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// newEmbeddingEndpoint returns a fake /embeddings server that echoes a fixed
// two-dim vector per input and counts requests.
func newEmbeddingEndpoint(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "no auth", http.StatusUnauthorized)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i := range req.Input {
			data[i] = item{Index: i, Embedding: []float32{1, 0}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":  data,
			"usage": map[string]int{"prompt_tokens": len(req.Input), "total_tokens": len(req.Input)},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// ensureHomeLayout creates the go-agent home layout and returns its paths.
func ensureHomeLayout(t *testing.T, home string) config.Paths {
	t.Helper()
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatalf("ensure dirs: %v", err)
	}
	return paths
}

// homePaths returns the already-created layout paths for home.
func homePaths(t *testing.T, home string) config.Paths {
	t.Helper()
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatalf("ensure dirs: %v", err)
	}
	return paths
}

// seedReindexHome writes config.yaml and pre-seeds messages directly in the
// profile's state.db so reindex has something to backfill.
func seedReindexHome(t *testing.T, baseURL string) (home string, messageCount int) {
	t.Helper()
	home = t.TempDir()
	const envName = "GO_AGENT_TEST_REINDEX_KEY"
	t.Setenv(envName, "sk-reindex-0123456789abcdef0123456789")
	cfg := "provider: openai\nmodel: gpt-4o\nembeddings:\n  enabled: true\n  base_url: " + baseURL + "\n  api_key_env: " + envName + "\n  model: test-embed\n  batch_size: 2\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	paths := ensureHomeLayout(t, home)
	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		sess := &store.Session{Source: "cli", Provider: "openai", Model: "gpt-4o"}
		if err := st.CreateSession(ctx, sess); err != nil {
			t.Fatalf("session: %v", err)
		}
		if err := st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: "user", Content: "message about widgets"}); err != nil {
			t.Fatalf("append: %v", err)
		}
		if err := st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: "tool", Content: "tool noise"}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	return home, 3
}

func TestSessionsReindexBackfillsAndIsIdempotent(t *testing.T) {
	srv, _ := newEmbeddingEndpoint(t)
	home, want := seedReindexHome(t, srv.URL+"/v1")

	out := mustRun(t, home, "", "sessions", "reindex")
	if !strings.Contains(out, "indexed 3 message(s) with test-embed") {
		t.Fatalf("reindex output = %q", out)
	}

	paths := homePaths(t, home)
	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	if n, err := st.CountMessageEmbeddings(context.Background(), "test-embed"); err != nil || n != want {
		t.Fatalf("stored = %d, %v; want %d", n, err, want)
	}
	// Backfill usage is recorded in the ledger under source "embeddings".
	totals, err := st.UsageTotalsBySourceSince(context.Background(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("usage totals: %v", err)
	}
	found := false
	for _, t := range totals {
		if t.Source == "embeddings" && t.InputTokens == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("embedding usage not recorded: %+v", totals)
	}

	// A second run finds nothing new.
	out = mustRun(t, home, "", "sessions", "reindex")
	if !strings.Contains(out, "indexed 0 message(s)") {
		t.Fatalf("second reindex output = %q", out)
	}
}

func TestSessionsReindexDisabledErrors(t *testing.T) {
	home := t.TempDir()
	_, _, err := runCLI(t, home, "", "sessions", "reindex")
	if err == nil {
		t.Fatal("reindex succeeded with embeddings disabled")
	}
	if !strings.Contains(err.Error(), "embeddings are disabled") {
		t.Fatalf("error = %v", err)
	}
}

func TestSessionsReindexLimit(t *testing.T) {
	srv, _ := newEmbeddingEndpoint(t)
	home, _ := seedReindexHome(t, srv.URL+"/v1")

	out := mustRun(t, home, "", "sessions", "reindex", "--limit", "2")
	if !strings.Contains(out, "indexed 2 message(s)") {
		t.Fatalf("reindex --limit output = %q", out)
	}
}

func TestSessionsReindexReset(t *testing.T) {
	srv, _ := newEmbeddingEndpoint(t)
	home, want := seedReindexHome(t, srv.URL+"/v1")

	paths := homePaths(t, home)
	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	// Seed an embedding from a stale model on the first user message.
	var msgID int64
	if err := st.DB().QueryRow(`SELECT id FROM messages WHERE role = 'user' ORDER BY id LIMIT 1`).Scan(&msgID); err != nil {
		t.Fatalf("pick message: %v", err)
	}
	if err := st.UpsertMessageEmbedding(ctx, msgID, "old-model", []float32{0, 1}); err != nil {
		t.Fatalf("seed stale: %v", err)
	}
	_ = st.Close()

	out := mustRun(t, home, "", "sessions", "reindex", "--reset")
	if !strings.Contains(out, "reset: removed 1 embedding(s)") {
		t.Fatalf("reset output = %q", out)
	}
	if !strings.Contains(out, "indexed 3 message(s)") {
		t.Fatalf("post-reset output = %q", out)
	}

	st, err = store.Open(paths.StateDB)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st.Close() }()
	if n, _ := st.CountMessageEmbeddings(context.Background(), "old-model"); n != 0 {
		t.Fatalf("old model rows = %d", n)
	}
	if n, _ := st.CountMessageEmbeddings(context.Background(), "test-embed"); n != want {
		t.Fatalf("new model rows = %d, want %d", n, want)
	}
}
