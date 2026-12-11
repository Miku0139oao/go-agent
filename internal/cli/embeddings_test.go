package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/embeddings"
)

// writeEmbeddingsConfig writes a minimal config.yaml that enables embeddings.
func writeEmbeddingsConfig(t *testing.T, home, apiKeyEnv string) {
	t.Helper()
	yaml := `provider: openai
model: gpt-4o
embeddings:
  enabled: true
  base_url: http://127.0.0.1:9/v1
  api_key_env: ` + apiKeyEnv + `
  model: test-embed
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestSessionSearcherNilWhenDisabled(t *testing.T) {
	home := t.TempDir()
	rt, err := LoadRuntime(context.Background(), RuntimeOptions{HomeDir: home, SkipMCP: true})
	if err != nil {
		t.Fatalf("LoadRuntime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if rt.Embeddings != nil {
		t.Fatalf("Embeddings = %+v when disabled", rt.Embeddings)
	}
	// Must be an untyped nil, not a typed-nil interface.
	if rt.SessionSearcher() != nil {
		t.Fatal("SessionSearcher() returned non-nil when disabled")
	}
}

func TestInitEmbeddingsMissingKeyBecomesWarning(t *testing.T) {
	home := t.TempDir()
	writeEmbeddingsConfig(t, home, "GO_AGENT_TEST_MISSING_EMBED_KEY")
	rt, err := LoadRuntime(context.Background(), RuntimeOptions{HomeDir: home, SkipMCP: true})
	if err != nil {
		t.Fatalf("LoadRuntime must not fail when the embedding key is missing: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if rt.Embeddings != nil {
		t.Fatal("Embeddings initialized without a key")
	}
	if rt.SessionSearcher() != nil {
		t.Fatal("SessionSearcher() non-nil without a key")
	}
	found := false
	for _, w := range rt.WarningsSnapshot() {
		if strings.Contains(w, "GO_AGENT_TEST_MISSING_EMBED_KEY") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing-key warning not recorded: %v", rt.WarningsSnapshot())
	}
}

func TestInitEmbeddingsBuildsServiceAndStops(t *testing.T) {
	home := t.TempDir()
	const envName = "GO_AGENT_TEST_EMBED_KEY"
	t.Setenv(envName, "sk-test-012345678901234567890123456789")
	writeEmbeddingsConfig(t, home, envName)

	rt, err := LoadRuntime(context.Background(), RuntimeOptions{HomeDir: home, SkipMCP: true})
	if err != nil {
		t.Fatalf("LoadRuntime: %v", err)
	}
	if rt.Embeddings == nil || rt.Embeddings.Searcher == nil || rt.Embeddings.Indexer == nil {
		t.Fatalf("embeddings service incomplete: %+v", rt.Embeddings)
	}
	if rt.SessionSearcher() == nil {
		t.Fatal("SessionSearcher() nil with embeddings enabled")
	}
	// Close must stop the indexer before closing the store (a hang or a race
	// here fails under -race / the test timeout).
	if err := rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestBuildRegistryWiresSearcher(t *testing.T) {
	home := t.TempDir()
	const envName = "GO_AGENT_TEST_EMBED_KEY"
	t.Setenv(envName, "sk-test-0123456789abcdef0123456789abcdef")
	writeEmbeddingsConfig(t, home, envName)

	rt, err := LoadRuntime(context.Background(), RuntimeOptions{HomeDir: home, SkipMCP: true})
	if err != nil {
		t.Fatalf("LoadRuntime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	registry, _, _, err := rt.BuildRegistry(rt.WorkDir, nil, "", rt.ApprovalGuard(""), func() string { return "" }, nil, nil, false, false)
	if err != nil {
		t.Fatalf("BuildRegistry: %v", err)
	}
	tool, ok := registry.Get("session_search")
	if !ok {
		t.Fatal("session_search missing from the registry")
	}
	desc := tool.Description()
	if !strings.Contains(desc, "semantic recall") {
		t.Fatalf("session_search description lacks the hybrid sentence: %q", desc)
	}
}

func TestBuildRegistryWithoutEmbeddingsKeepsPlainSearch(t *testing.T) {
	home := t.TempDir()
	rt, err := LoadRuntime(context.Background(), RuntimeOptions{HomeDir: home, SkipMCP: true})
	if err != nil {
		t.Fatalf("LoadRuntime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	registry, _, _, err := rt.BuildRegistry(rt.WorkDir, nil, "", rt.ApprovalGuard(""), func() string { return "" }, nil, nil, false, false)
	if err != nil {
		t.Fatalf("BuildRegistry: %v", err)
	}
	tool, ok := registry.Get("session_search")
	if !ok {
		t.Fatal("session_search missing from the registry")
	}
	if strings.Contains(tool.Description(), "semantic recall") {
		t.Fatalf("disabled session_search description mentions semantic recall: %q", tool.Description())
	}
}

func TestRecordEmbeddingUsage(t *testing.T) {
	home := t.TempDir()
	rt, err := LoadRuntime(context.Background(), RuntimeOptions{HomeDir: home, SkipMCP: true})
	if err != nil {
		t.Fatalf("LoadRuntime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	rt.Cfg.Embeddings.PricePerMTok = 2.0
	rt.recordEmbeddingUsage("test-embed", embeddings.Usage{PromptTokens: 1000, TotalTokens: 1000, Requests: 1})
	totals, err := rt.Store.UsageTotalsSince(context.Background(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("UsageTotalsSince: %v", err)
	}
	if totals.InputTokens != 1000 {
		t.Fatalf("input tokens = %d", totals.InputTokens)
	}
	if totals.EstimatedUSD < 0.0019 || totals.EstimatedUSD > 0.0021 {
		t.Fatalf("estimated usd = %v, want ~0.002", totals.EstimatedUSD)
	}
}

// Guard against a config drift where the embeddings toggle stops being wired.
func TestEmbeddingsDefaultDisabled(t *testing.T) {
	def := config.DefaultConfig()
	if def.Embeddings.Enabled {
		t.Fatal("embeddings enabled by default")
	}
}
