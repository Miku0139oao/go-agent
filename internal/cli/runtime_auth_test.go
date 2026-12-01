package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/auth"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
)

func TestBuildSubscriptionProvider(t *testing.T) {
	paths := config.NewPaths(t.TempDir())
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	store := auth.NewStore(paths.AuthDir)
	cfg := config.DefaultConfig()
	cfg.Provider = "gemini"
	cfg.Auth = config.AuthConfig{Mode: config.AuthModeSubscription, Provider: "gemini"}
	rt := &Runtime{Cfg: cfg, AuthStore: store}

	if _, err := rt.buildProvider("gemini"); err == nil || !strings.Contains(err.Error(), "go-agent login gemini") {
		t.Fatalf("missing-login error = %v", err)
	}

	if err := store.Save(&auth.Credential{
		Provider:    "gemini",
		AccessToken: "google-access-token-abcdef",
		ExpiresAt:   time.Now().Add(time.Hour),
		ProjectID:   "proj-1",
	}); err != nil {
		t.Fatal(err)
	}
	provider, err := rt.buildProvider("gemini")
	if err != nil {
		t.Fatalf("buildProvider: %v", err)
	}
	if provider.Name() != llm.KindGemini {
		t.Fatalf("provider = %q, want gemini", provider.Name())
	}

	if _, err := rt.buildProvider("anthropic"); err == nil ||
		!strings.Contains(err.Error(), "cannot serve provider") {
		t.Fatalf("mismatched provider error = %v", err)
	}
}

func TestProviderAPIKeyDoesNotLeakAcrossKinds(t *testing.T) {
	t.Setenv("GO_AGENT_TEST_ANTHROPIC_KEY", "sk-ant-secret")
	t.Setenv("OPENAI_API_KEY", "")
	cfg := config.DefaultConfig()
	cfg.Provider = "anthropic"
	cfg.APIKeyEnv = "GO_AGENT_TEST_ANTHROPIC_KEY"

	if got := providerAPIKey(cfg, "anthropic"); got != "sk-ant-secret" {
		t.Fatalf("anthropic key = %q, want the configured key", got)
	}
	if got := providerAPIKey(cfg, "openai"); got != "" {
		t.Fatalf("openai key = %q, want empty (must not inherit the anthropic key)", got)
	}
}

func TestResolveAuxiliaryClearsModelWhenProviderUnavailable(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Provider = "openai"
	cfg.Model = "gpt-test"
	cfg.Auxiliary.Compression = config.AuxModelConfig{Provider: "gemini", Model: "gemini-2.5-pro"}
	rt := &Runtime{Cfg: cfg}

	rt.resolveAuxiliary()

	if rt.CompressionProvider != nil {
		t.Fatal("compression provider should be nil when its kind cannot be built")
	}
	if rt.CompressionModel != "" {
		t.Fatalf("compression model = %q, want empty so the role reuses the main model", rt.CompressionModel)
	}
	found := false
	for _, warning := range rt.WarningsSnapshot() {
		if strings.Contains(warning, "compression") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("warnings = %v, want one mentioning the compression provider", rt.WarningsSnapshot())
	}
}
