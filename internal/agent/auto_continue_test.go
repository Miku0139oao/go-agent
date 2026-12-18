package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

func TestAutoContinueOnPermissionAsk(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("Fixed the first file. 要我繼續處理剩下的嗎？"),
		textReply("All remaining files are done."),
	}}
	runner := h.newRunner(provider, nil)

	result, err := runner.RunTurn(context.Background(), "fix everything", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if result.FinalText != "All remaining files are done." {
		t.Fatalf("FinalText = %q, want the continued answer", result.FinalText)
	}
	if provider.requestCount() != 2 {
		t.Fatalf("model calls = %d, want 2 (question + continuation)", provider.requestCount())
	}

	second := provider.requestAt(t, 1)
	var gotGuidance, sawQuestion bool
	for _, m := range second.Messages {
		if strings.Contains(m.Content, autoContinueGuidance) {
			gotGuidance = true
		}
		if m.Role == "assistant" && strings.Contains(m.Content, "要我繼續") {
			sawQuestion = true
		}
	}
	if !gotGuidance {
		t.Fatalf("second request lacks the auto-continue guidance:\n%+v", second.Messages)
	}
	if !sawQuestion {
		t.Fatalf("second request lacks the persisted permission question:\n%+v", second.Messages)
	}
}

func TestAutoContinueIsBounded(t *testing.T) {
	h := newHarness(t)
	ask := func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{
			Content: "Need your go-ahead. Should I proceed?",
			Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5},
		}
	}
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{ask, ask, ask, ask, ask}}
	runner := h.newRunner(provider, nil)

	result, err := runner.RunTurn(context.Background(), "do the task", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if provider.requestCount() != 1+defaultMaxAutoContinues {
		t.Fatalf("model calls = %d, want %d", provider.requestCount(), 1+defaultMaxAutoContinues)
	}
	if !strings.Contains(result.FinalText, "Should I proceed?") {
		t.Fatalf("FinalText = %q, want the last permission question after the cap", result.FinalText)
	}
}

func TestAutoContinueRespectsBlocked(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("I cannot continue without the token. [BLOCKED: missing token] 要我繼續嗎？"),
	}}
	runner := h.newRunner(provider, nil)

	result, err := runner.RunTurn(context.Background(), "deploy", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if provider.requestCount() != 1 {
		t.Fatalf("model calls = %d, want 1 (an explicit [BLOCKED] stop is respected)", provider.requestCount())
	}
	if !strings.Contains(result.FinalText, "[BLOCKED:") {
		t.Fatalf("FinalText = %q", result.FinalText)
	}
}

func TestAutoContinueSkipsPlanMode(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("Here is the plan. Shall I proceed?"),
	}}
	cfg := h.cfg(provider, nil)
	cfg.Guard = tools.NewCommandGuard(tools.ApprovalPlan, nil)
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	result, err := runner.RunTurn(context.Background(), "plan the change", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if provider.requestCount() != 1 {
		t.Fatalf("model calls = %d, want 1 (plan mode ends on the proposal)", provider.requestCount())
	}
	if !strings.Contains(result.FinalText, "Shall I proceed?") {
		t.Fatalf("FinalText = %q", result.FinalText)
	}
}

// TestAutoContinueDisabled pins the chat-surface opt-out: a closing offer
// such as "要我接著列第 4 到第 9 波嗎？" stays the final answer (one model
// call) instead of triggering a hidden continuation that would replace the
// first assistant text for transports that only deliver FinalText.
func TestAutoContinueDisabled(t *testing.T) {
	h := newHarness(t)
	answer := "已整理完第 1 到第 3 波。要我接著列第 4 到第 9 波嗎？"
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply(answer),
		textReply("不應被自動續答。"),
	}}
	cfg := h.cfg(provider, nil)
	cfg.DisableAutoContinue = true
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	result, err := runner.RunTurn(context.Background(), "查關卡", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if provider.requestCount() != 1 {
		t.Fatalf("model calls = %d, want 1 (auto-continue disabled)", provider.requestCount())
	}
	if result.FinalText != answer {
		t.Fatalf("FinalText = %q, want the original reply %q", result.FinalText, answer)
	}
}

func TestAsksPermissionToContinue(t *testing.T) {
	positive := []string{
		"Done with step 1. 要我繼續嗎？",
		"要我接著把測試補上嗎?",
		"需要我幫你處理嗎？",
		"要不要我直接開始？",
		"All set. Shall I proceed?",
		"Want me to continue?",
		"Would you like me to go ahead?",
		"Let me know if you'd like me to proceed.",
		"May we start?",
	}
	for _, text := range positive {
		if !asksPermissionToContinue(text) {
			t.Fatalf("%q not detected as a permission ask", text)
		}
	}
	negative := []string{
		"",
		"Done.",
		"The tests pass now.",
		"要我處理的問題很多，我已經全部修好。", // no question mark
		"Should I proceed.", // not a question
		"[BLOCKED: missing token] 要我繼續嗎？",
		"I finished everything — no further action needed.",
	}
	for _, text := range negative {
		if asksPermissionToContinue(text) {
			t.Fatalf("%q wrongly detected as a permission ask", text)
		}
	}
}
