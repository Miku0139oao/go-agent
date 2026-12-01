package config

import "testing"

// TestContextWindowForResolves pins the resolution order: explicit override,
// known-model table, configured default.
func TestContextWindowForResolves(t *testing.T) {
	cfg := DefaultConfig()

	cases := []struct {
		provider, model string
		want            int
	}{
		{"anthropic", "claude-sonnet-5-5", 200_000},
		{"openai", "gpt-4o", 128_000},
		{"openai", "gpt-4.1-mini", 1_047_576},
		{"openai", "gpt-5.5", 400_000},
		{"gemini", "gemini-3-pro", 1_048_576},
		{"deepseek", "deepseek-v4.1-flash", 128_000},
		{"custom", "my-local-model", cfg.ContextWindow}, // unknown → configured default
		{"", "", cfg.ContextWindow},
	}
	for _, tc := range cases {
		if got := cfg.ContextWindowFor(tc.provider, tc.model); got != tc.want {
			t.Fatalf("ContextWindowFor(%q, %q) = %d, want %d", tc.provider, tc.model, got, tc.want)
		}
	}

	// Explicit overrides win over the table, in every key spelling and
	// case-insensitively.
	cfg.ContextWindowOverrides = map[string]int{
		"custom:my-local-model": 32000,
		"openai/gpt-4o":         64000,
		"Claude-Sonnet-5-5":     100000,
	}
	if got := cfg.ContextWindowFor("custom", "my-local-model"); got != 32000 {
		t.Fatalf("provider:model override = %d", got)
	}
	if got := cfg.ContextWindowFor("openai", "gpt-4o"); got != 64000 {
		t.Fatalf("provider/model override = %d", got)
	}
	if got := cfg.ContextWindowFor("any", "claude-sonnet-5-5"); got != 100000 {
		t.Fatalf("bare-model override = %d", got)
	}
}

// TestContextWindowOverridesValidated rejects non-positive windows.
func TestContextWindowOverridesValidated(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ContextWindowOverrides = map[string]int{"x": 0}
	if err := cfg.Validate(); err == nil {
		t.Fatal("zero context window override accepted")
	}
	cfg.ContextWindowOverrides = map[string]int{"x": 4096}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid override rejected: %v", err)
	}
}

// TestSetFieldContextWindowOverride lets `config set` address one override.
func TestSetFieldContextWindowOverride(t *testing.T) {
	cfg := DefaultConfig()
	if err := SetField(cfg, "context_window_overrides.custom:my-model", "65536"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if got := cfg.ContextWindowOverrides["custom:my-model"]; got != 65536 {
		t.Fatalf("override = %d, want 65536", got)
	}
}
