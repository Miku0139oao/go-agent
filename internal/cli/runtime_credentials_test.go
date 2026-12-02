package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
)

// TestBuildCredentialPoolUsesCustomBaseURL pins M2: a configured custom
// base_url applies to every pool entry, so the proxy's keys never silently go
// to the provider's public endpoint.
func TestBuildCredentialPoolUsesCustomBaseURL(t *testing.T) {
	var (
		mu    sync.Mutex
		auths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	t.Setenv("GO_AGENT_TEST_POOL_KEY_1", "sk-pool-one")
	t.Setenv("GO_AGENT_TEST_POOL_KEY_2", "sk-pool-two")
	cfg := config.DefaultConfig()
	cfg.Provider = "custom"
	cfg.Model = "m"
	cfg.BaseURL = srv.URL
	cfg.Credentials.Providers = map[string][]config.CredentialConfig{
		"custom": {
			{Env: "GO_AGENT_TEST_POOL_KEY_1"},
			{Env: "GO_AGENT_TEST_POOL_KEY_2", BaseURL: srv.URL},
		},
	}
	rt := &Runtime{Cfg: cfg}
	pool := rt.buildCredentialPool("custom")
	if len(pool) != 2 {
		t.Fatalf("pool = %+v, want 2 entries", pool)
	}
	if pool[0].Label != "GO_AGENT_TEST_POOL_KEY_1" || pool[1].Label != "GO_AGENT_TEST_POOL_KEY_2" {
		t.Fatalf("labels = %q, %q", pool[0].Label, pool[1].Label)
	}
	for _, cred := range pool {
		if _, err := llm.Collect(context.Background(), cred.Provider, llm.ChatRequest{Model: "m"}, nil); err != nil {
			t.Fatalf("%s: %v", cred.Label, err)
		}
	}
	if len(auths) != 2 {
		t.Fatalf("proxy saw %d requests, want 2 (one per key)", len(auths))
	}
	want := map[string]bool{"Bearer sk-pool-one": true, "Bearer sk-pool-two": true}
	for _, auth := range auths {
		if !want[auth] {
			t.Fatalf("unexpected Authorization %q", auth)
		}
	}
}

// TestBuildCredentialPoolSkipsUnsetEnv pins that an unset variable is skipped
// with a warning naming only the variable, and that subscription mode ignores
// pools entirely.
func TestBuildCredentialPoolSkipsUnsetEnv(t *testing.T) {
	t.Setenv("GO_AGENT_TEST_POOL_KEY_SET", "sk-set-value")
	t.Setenv("GO_AGENT_TEST_POOL_KEY_UNSET", "")
	cfg := config.DefaultConfig()
	cfg.Provider = "openai"
	cfg.Credentials.Providers = map[string][]config.CredentialConfig{
		"openai": {
			{Env: "GO_AGENT_TEST_POOL_KEY_SET"},
			{Env: "GO_AGENT_TEST_POOL_KEY_UNSET"},
		},
	}
	rt := &Runtime{Cfg: cfg}
	pool := rt.buildCredentialPool("openai")
	if len(pool) != 1 || pool[0].Label != "GO_AGENT_TEST_POOL_KEY_SET" {
		t.Fatalf("pool = %+v", pool)
	}
	warnings := strings.Join(rt.WarningsSnapshot(), "\n")
	if !strings.Contains(warnings, "GO_AGENT_TEST_POOL_KEY_UNSET") {
		t.Fatalf("missing unset-env warning: %q", warnings)
	}
	if strings.Contains(warnings, "sk-set-value") {
		t.Fatalf("warning leaked a key value: %q", warnings)
	}

	// Every entry unusable: warn and fall back to the single primary.
	cfg2 := config.DefaultConfig()
	cfg2.Provider = "openai"
	cfg2.Credentials.Providers = map[string][]config.CredentialConfig{
		"openai": {{Env: "GO_AGENT_TEST_POOL_KEY_UNSET"}},
	}
	empty := &Runtime{Cfg: cfg2}
	if got := empty.buildCredentialPool("openai"); got != nil {
		t.Fatalf("empty pool = %+v, want nil", got)
	}
	if warnings := strings.Join(empty.WarningsSnapshot(), "\n"); !strings.Contains(warnings, "no usable entries") {
		t.Fatalf("missing empty-pool warning: %q", warnings)
	}

	// Subscription auth has one OAuth credential; pools are ignored.
	sub := config.DefaultConfig()
	sub.Auth.Mode = config.AuthModeSubscription
	sub.Credentials.Providers = cfg.Credentials.Providers
	if got := (&Runtime{Cfg: sub}).buildCredentialPool("openai"); got != nil {
		t.Fatalf("subscription pool = %+v, want nil", got)
	}
}

// TestWrapResilientFallbackChainPrecedence pins that fallback_providers wins
// over the legacy fallback with a warning, and that reasons are mapped.
func TestWrapResilientFallbackChainPrecedence(t *testing.T) {
	t.Setenv("GO_AGENT_TEST_FB_KEY", "sk-fb-value")
	cfg := config.DefaultConfig()
	cfg.Provider = "openai"
	cfg.Model = "m"
	cfg.Fallback = config.FallbackConfig{Provider: "openrouter", Model: "legacy-model"}
	cfg.FallbackProviders = []config.FallbackProviderConfig{{
		Provider:  "openrouter",
		Model:     "chain-model",
		APIKeyEnv: "GO_AGENT_TEST_FB_KEY",
		Reasons:   []string{"auth"},
	}}
	rt := &Runtime{Cfg: cfg}
	primary, err := llm.NewProvider(llm.ProviderConfig{Kind: "openai", APIKey: "sk-primary"})
	if err != nil {
		t.Fatalf("primary: %v", err)
	}
	if wrapped := rt.wrapResilient("openai", primary); wrapped == nil {
		t.Fatal("wrapResilient returned nil")
	}
	warnings := strings.Join(rt.WarningsSnapshot(), "\n")
	if !strings.Contains(warnings, "legacy fallback section is ignored") {
		t.Fatalf("missing precedence warning: %q", warnings)
	}
	chain := rt.buildFallbackChain()
	if len(chain) != 1 || chain[0].Model != "chain-model" {
		t.Fatalf("chain = %+v", chain)
	}
	if len(chain[0].Reasons) != 1 || chain[0].Reasons[0] != llm.ReasonAuth {
		t.Fatalf("chain reasons = %v", chain[0].Reasons)
	}
}

// TestBuildLegacyFallbackStillWorks pins that the legacy single fallback is
// still constructed when no chain is configured.
func TestBuildLegacyFallbackStillWorks(t *testing.T) {
	t.Setenv("GO_AGENT_TEST_LEGACY_FB_KEY", "sk-legacy-value")
	cfg := config.DefaultConfig()
	cfg.Provider = "openai"
	cfg.Model = "m"
	cfg.Fallback = config.FallbackConfig{
		Provider:  "openrouter",
		Model:     "fb-model",
		APIKeyEnv: "GO_AGENT_TEST_LEGACY_FB_KEY",
	}
	rt := &Runtime{Cfg: cfg}
	if got := rt.buildLegacyFallback(); got == nil {
		t.Fatal("legacy fallback was not built")
	}
	if got := rt.buildFallbackChain(); got != nil {
		t.Fatalf("chain without fallback_providers = %+v", got)
	}
}
