package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

func TestEffortPromptDirectiveLevels(t *testing.T) {
	for _, level := range []string{"", "off", "low", "medium"} {
		if got := effortPromptDirective(level); got != "" {
			t.Errorf("effortPromptDirective(%q) = %q, want none", level, got)
		}
	}
	seen := map[string]bool{}
	for _, level := range []string{"high", "xhigh", "max"} {
		got := effortPromptDirective(level)
		if got == "" {
			t.Fatalf("effortPromptDirective(%q) is empty", level)
		}
		if !strings.Contains(strings.ToLower(got), "reasoning effort: "+level) {
			t.Fatalf("effortPromptDirective(%q) = %q, want it to name the level", level, got)
		}
		if seen[got] {
			t.Fatalf("effortPromptDirective(%q) duplicates another level's directive", level)
		}
		seen[got] = true
	}
	// Case-insensitive like every other effort input.
	if effortPromptDirective("MAX") != effortPromptDirective("max") {
		t.Fatal("effort directive is case-sensitive")
	}
}

// TestRunTurnCarriesEffortDirective pins the prompt-level reinforcement: the
// request system prompt gains the directive for high efforts even when the
// provider ignores the wire parameter, and the base prompt stays intact.
func TestRunTurnCarriesEffortDirective(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{Content: "ok"}
		},
	}}
	runner := h.newRunner(provider, nil)
	if err := runner.SetReasoningEffort("max"); err != nil {
		t.Fatalf("SetReasoningEffort: %v", err)
	}
	if _, err := runner.RunTurn(context.Background(), "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	req := provider.lastRequest(t)
	if req.ReasoningEffort != "max" {
		t.Fatalf("wire effort = %q, want max", req.ReasoningEffort)
	}
	if !strings.Contains(req.SystemPrompt, "Reasoning effort: max") {
		t.Fatalf("system prompt lacks the max directive: %q", req.SystemPrompt)
	}
	base := runner.SystemPrompt()
	if !strings.HasPrefix(req.SystemPrompt, base) {
		t.Fatal("the base system prompt was not preserved as the prefix")
	}

	// Lower efforts leave the prompt untouched.
	provider2 := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{Content: "ok"}
		},
	}}
	runner2 := h.newRunner(provider2, nil)
	if err := runner2.SetReasoningEffort("medium"); err != nil {
		t.Fatalf("SetReasoningEffort: %v", err)
	}
	if _, err := runner2.RunTurn(context.Background(), "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if got := provider2.lastRequest(t).SystemPrompt; strings.Contains(got, "Reasoning effort:") {
		t.Fatalf("medium effort injected a directive: %q", got)
	}
}
