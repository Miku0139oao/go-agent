package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// TestWebDisabledOmitsWebTools pins the registry contract behind
// web.enabled: false and security.network: off.
func TestWebDisabledOmitsWebTools(t *testing.T) {
	h := newHarness(t)

	for _, tc := range []struct {
		name  string
		opts  StandardRegistryOpts
		webOn bool
	}{
		{"enabled", StandardRegistryOpts{WorkDir: h.workDir, EnableWeb: true}, true},
		{"disabled", StandardRegistryOpts{WorkDir: h.workDir}, false},
	} {
		reg := BuildStandardRegistry(tc.opts)
		_, search := reg.Get("web_search")
		_, extract := reg.Get("web_extract")
		if search != tc.webOn || extract != tc.webOn {
			t.Fatalf("%s: web_search=%v web_extract=%v, want %v", tc.name, search, extract, tc.webOn)
		}
	}
}

// TestRunnerHonorsWebConfig exercises the full NewSessionRunner path: web off
// and network off both remove the tools, and network off injects the prompt
// notice.
func TestRunnerHonorsWebConfig(t *testing.T) {
	h := newHarness(t)

	off := false
	closeCfg := func() RunnerConfig {
		cfg := h.cfg(&mockProvider{}, nil)
		cfg.Config.Web.Enabled = &off
		return cfg
	}
	runner, err := NewSessionRunner(context.Background(), closeCfg(), "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	if _, ok := runner.registry.Get("web_search"); ok {
		t.Fatal("web.enabled: false still registered web_search")
	}

	networkCfg := func() RunnerConfig {
		cfg := h.cfg(&mockProvider{}, nil)
		cfg.Config.Security.Network = config.NetworkOff
		return cfg
	}
	runner, err = NewSessionRunner(context.Background(), networkCfg(), "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	if _, ok := runner.registry.Get("web_extract"); ok {
		t.Fatal("security.network=off still registered web_extract")
	}
	if !strings.Contains(strings.ToLower(runner.SystemPrompt()), "no network") {
		t.Fatalf("network-off prompt notice missing:\n%s", runner.SystemPrompt())
	}
	if got := runner.SystemPrompt(); !strings.Contains(got, "security.network") && !strings.Contains(got, "network access") {
		t.Fatalf("prompt does not explain the policy:\n%s", got)
	}
}

// TestNetworkOffGuardRefusesCurl end-to-end: the runner's registry guard is
// policy-aware, so a terminal curl is refused under deny-dangerous.
func TestNetworkOffGuardRefusesCurl(t *testing.T) {
	h := newHarness(t)
	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.Security.Network = config.NetworkOff
	cfg.Config.ApprovalMode = config.ApprovalDenyDangerous
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	term, ok := runner.registry.Get("terminal")
	if !ok {
		t.Fatal("terminal missing")
	}
	// Drive the tool itself so the guard under test is the registry's.
	_, err = term.Execute(context.Background(), []byte(`{"command":"curl https://example.com"}`))
	if err == nil || !strings.Contains(err.Error(), "network") {
		t.Fatalf("curl under network-off: %v", err)
	}
	if _, err := term.Execute(context.Background(), []byte(`{"command":"echo ok"}`)); err != nil {
		t.Fatalf("local command refused: %v", err)
	}
}

// TestPromptNetworkOffSection pins the prompt text itself.
func TestPromptNetworkOffSection(t *testing.T) {
	on, err := BuildSystemPrompt(PromptInputs{WorkingDir: t.TempDir()})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	if strings.Contains(on, "no network access") {
		t.Fatal("network notice injected without network off")
	}
	off, err := BuildSystemPrompt(PromptInputs{WorkingDir: t.TempDir(), NetworkOff: true})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	if !strings.Contains(off, "no network access") || !strings.Contains(off, "guardrail") {
		t.Fatalf("network-off prompt missing:\n%s", off)
	}
}
