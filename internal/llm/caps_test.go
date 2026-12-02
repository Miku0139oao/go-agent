package llm

import (
	"reflect"
	"testing"
)

func TestEffortsFor(t *testing.T) {
	all := []string{"off", "low", "medium", "high", "xhigh", "max"}
	cases := []struct {
		provider string
		model    string
	}{
		{"anthropic", "claude-opus-5-5"},
		{"openrouter", "anthropic/claude-sonnet-5-5"},
		{"gemini", "gemini-3-pro"},
		{"openai-responses", "gpt-5.2-codex"},
		{"openai", "gpt-4.1"},
		{"ollama", "llama3.3"},
		{"custom-relay", "some-model"},
		{"", ""},
	}
	for _, tc := range cases {
		got := EffortsFor(tc.provider, tc.model)
		if !reflect.DeepEqual(got, all) {
			t.Errorf("EffortsFor(%q, %q) = %v, want %v", tc.provider, tc.model, got, all)
		}
	}
	// The table must be a copy: callers cannot mutate the shared vocabulary.
	levels := EffortsFor("anthropic", "claude-opus-5-5")
	levels[0] = "broken"
	if EffortLevels[0] != "off" {
		t.Fatal("EffortsFor returned the shared slice")
	}
}

func TestSupportsEffort(t *testing.T) {
	// Selection is client-side: every level is offered regardless of provider.
	for _, provider := range []string{"anthropic", "openai", "custom-relay", ""} {
		for _, level := range EffortLevels {
			if !SupportsEffort(provider, "some-model", level) {
				t.Fatalf("SupportsEffort(%q, some-model, %q) = false, want true", provider, level)
			}
		}
	}
	if SupportsEffort("anthropic", "claude-opus-5-5", "turbo") {
		t.Fatal("levels outside the vocabulary must not be supported")
	}
	if !SupportsEffort("anthropic", "claude-opus-5-5", "") {
		t.Fatal("unset effort must be accepted")
	}
}

func TestMaxEffort(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic", "custom-relay", ""} {
		if got := MaxEffort(provider, "m"); got != "max" {
			t.Fatalf("MaxEffort(%q) = %q, want max", provider, got)
		}
	}
}

func TestIsDeepSeekModel(t *testing.T) {
	for _, model := range []string{"deepseek-v4.1-flash", "deepseek/deepseek-reasoner", "DeepSeek-R1", "deepseek-chat"} {
		if !isDeepSeekModel(model) {
			t.Fatalf("isDeepSeekModel(%q) = false, want true", model)
		}
	}
	for _, model := range []string{"gpt-5.2", "claude-opus-5-5", "not-deepseek", ""} {
		if isDeepSeekModel(model) {
			t.Fatalf("isDeepSeekModel(%q) = true, want false", model)
		}
	}
}
