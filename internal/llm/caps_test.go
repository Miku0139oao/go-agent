package llm

import (
	"reflect"
	"testing"
)

func TestEffortsFor(t *testing.T) {
	all := []string{"off", "low", "medium", "high", "xhigh"}
	cases := []struct {
		provider string
		model    string
		want     []string
	}{
		{"anthropic", "claude-opus-5-5", all},
		{"openrouter", "anthropic/claude-sonnet-5-5", all},
		{"gemini", "gemini-3-pro", all},
		{"antigravity", "claude-opus-5-5", all},
		{"openai-responses", "gpt-5.2-codex", all},
		{"codex", "gpt-5.2-codex", all},
		{"openai", "gpt-5.2", all},
		{"openai", "o3-mini", all},
		{"openrouter", "deepseek/deepseek-reasoner", all},
		{"deepseek", "deepseek-reasoner", all},
		{"openai", "gpt-4.1", []string{"off", "low", "medium", "high"}},
		{"ollama", "llama3.3", []string{"off", "low", "medium", "high"}},
		{"", "", nil},
		{"custom-relay", "some-model", nil},
	}
	for _, tc := range cases {
		got := EffortsFor(tc.provider, tc.model)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("EffortsFor(%q, %q) = %v, want %v", tc.provider, tc.model, got, tc.want)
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
	if !SupportsEffort("anthropic", "claude-opus-5-5", "xhigh") {
		t.Fatal("anthropic should accept xhigh")
	}
	if SupportsEffort("openai", "gpt-4.1", "xhigh") {
		t.Fatal("non-reasoning OpenAI model should not accept xhigh")
	}
	if !SupportsEffort("openai", "gpt-4.1", "medium") {
		t.Fatal("non-reasoning OpenAI model should accept medium")
	}
	if !SupportsEffort("custom-relay", "some-model", "xhigh") {
		t.Fatal("unknown providers accept the whole vocabulary")
	}
	if SupportsEffort("anthropic", "claude-opus-5-5", "max") {
		t.Fatal("max is not part of the runner vocabulary")
	}
}

func TestMaxEffort(t *testing.T) {
	if got := MaxEffort("openai", "gpt-4.1"); got != "high" {
		t.Fatalf("MaxEffort(non-reasoning) = %q, want high", got)
	}
	if got := MaxEffort("anthropic", "claude-opus-5-5"); got != "xhigh" {
		t.Fatalf("MaxEffort(anthropic) = %q, want xhigh", got)
	}
	if got := MaxEffort("unknown", "m"); got != "xhigh" {
		t.Fatalf("MaxEffort(unknown) = %q, want xhigh", got)
	}
}
