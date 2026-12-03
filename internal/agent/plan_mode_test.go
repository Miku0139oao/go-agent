package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// TestPlanModeSystemPromptDirective pins that plan mode reaches the model:
// the system prompt carries the plan directive while the guard is in plan
// mode, and drops it when the user switches back to execute.
func TestPlanModeSystemPromptDirective(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("ok"),
	}}
	guard := tools.NewCommandGuard(tools.ApprovalPlan, nil)
	cfg := h.cfg(provider, nil)
	cfg.Guard = guard
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	prompt := runner.systemPromptForEffort(runner.ReasoningEffort())
	if !strings.Contains(prompt, "Plan mode is active") {
		t.Fatalf("plan-mode system prompt is missing the directive:\n%s", prompt)
	}
	if !strings.Contains(prompt, "read-only") {
		t.Fatalf("plan-mode directive does not say read-only:\n%s", prompt)
	}

	guard.SetMode(tools.ApprovalDenyDangerous)
	// The guard directly (not the runner) changed the mode; the prompt is
	// rebuilt every request, so the next one must not carry the directive.
	prompt = runner.systemPromptForEffort(runner.ReasoningEffort())
	if strings.Contains(prompt, "Plan mode is active") {
		t.Fatalf("plan directive persisted after leaving plan mode:\n%s", prompt)
	}
}
