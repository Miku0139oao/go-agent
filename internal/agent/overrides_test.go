package agent

import (
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// TestRunnerOverridesArePerRunner pins the TUI-driven overrides: a context
// window or compression threshold set for one runner must not leak into the
// shared configuration that every other runner reads.
func TestRunnerOverridesArePerRunner(t *testing.T) {
	cfg := config.DefaultConfig()
	r := &SessionRunner{cfg: RunnerConfig{Config: cfg}, providerName: "openai", modelName: "gpt-4o"}

	baseWindow := r.ContextWindow()
	if baseWindow <= 0 {
		t.Fatalf("base window = %d", baseWindow)
	}
	if got := cfg.ContextWindowFor("openai", "gpt-4o"); got != baseWindow {
		t.Fatalf("ContextWindow = %d, config says %d", baseWindow, got)
	}
	if err := r.SetContextWindowOverride(64_000); err != nil {
		t.Fatalf("SetContextWindowOverride: %v", err)
	}
	if got := r.ContextWindow(); got != 64_000 {
		t.Fatalf("override window = %d, want 64000", got)
	}
	if got := cfg.ContextWindowFor("openai", "gpt-4o"); got != baseWindow {
		t.Fatalf("shared config mutated: %d", got)
	}

	baseThreshold := r.CompressThreshold()
	if err := r.SetCompressThreshold(0.9); err != nil {
		t.Fatalf("SetCompressThreshold: %v", err)
	}
	if got := r.CompressThreshold(); got != 0.9 {
		t.Fatalf("override threshold = %v, want 0.9", got)
	}
	if got := cfg.CompressThreshold; got != baseThreshold {
		t.Fatalf("shared config threshold mutated: %v → %v", baseThreshold, got)
	}

	if err := r.SetCompressThreshold(1.5); err == nil {
		t.Fatal("threshold above 1 accepted")
	}
	if err := r.SetCompressThreshold(-0.1); err == nil {
		t.Fatal("negative threshold accepted")
	}
	// Zero clears the override, restoring the configured threshold.
	if err := r.SetCompressThreshold(0); err != nil {
		t.Fatalf("clear threshold: %v", err)
	}
	if got := r.CompressThreshold(); got != baseThreshold {
		t.Fatalf("cleared threshold = %v, want the configured %v", got, baseThreshold)
	}
	if err := r.SetContextWindowOverride(-1); err == nil {
		t.Fatal("negative window accepted")
	}
	if err := r.SetContextWindowOverride(0); err != nil {
		t.Fatalf("clear window: %v", err)
	}
	if got := r.ContextWindow(); got != baseWindow {
		t.Fatalf("cleared window = %d, want the configured %d", got, baseWindow)
	}
}
