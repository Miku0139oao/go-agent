package cli

import (
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

func TestExpertCalibrateModel(t *testing.T) {
	cases := []struct {
		provider string
		main     string
		want     string
	}{
		{llm.KindAnthropic, "claude-sonnet-4-5", "claude-haiku-4-5"},
		{"claude", "claude-sonnet-4-5", "claude-haiku-4-5"},
		{llm.KindOpenAI, "gpt-4o", "gpt-4.1-nano"},
		{llm.KindOpenAIResponses, "gpt-4o", "gpt-4.1-nano"},
		{llm.KindGemini, "gemini-2.5-pro", "gemini-2.5-flash"},
		{llm.KindAntigravity, "gemini-2.5-pro", "gemini-2.5-flash"},
		// Unknown wire formats keep the configured main model: a cheap model
		// id from another vendor would not be routable there.
		{llm.KindOpenRouter, "anthropic/claude-sonnet-4", "anthropic/claude-sonnet-4"},
		{llm.KindOllama, "llama3", "llama3"},
		{llm.KindCustom, "  custom-model  ", "custom-model"},
		{"", "", ""},
	}
	for _, tc := range cases {
		if got := expertCalibrateModel(tc.provider, tc.main); got != tc.want {
			t.Fatalf("expertCalibrateModel(%q, %q) = %q, want %q", tc.provider, tc.main, got, tc.want)
		}
	}
}
