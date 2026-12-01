package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// TestCronSessionsSkipBackgroundReview pins P2-21: scheduled sessions must not
// run the background learning reviewer (the reference harness disables it for
// cron because unattended runs would spend tens of thousands of tokens curating
// memories nobody reads).
func TestCronSessionsSkipBackgroundReview(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	var echoes atomic.Int32
	reg.Register(&echoTool{name: "echo", saw: &echoes})

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("Looking up.", toolCall("c1", "echo", `{"value":"x"}`)),
		textReply("Final answer."),
	}}
	cfg := h.cfg(provider, reg)
	cfg.Config.Memory.BackgroundReview = true
	cfg.Source = "cron"
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	if got := runner.Session().Source; got != "cron" {
		t.Fatalf("session source = %q, want cron", got)
	}

	res, err := runner.RunTurn(context.Background(), "nightly job", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.ToolCallsExecuted != 1 {
		t.Fatalf("tool calls = %d, want 1", res.ToolCallsExecuted)
	}

	runner.WaitBackground()
	if got := provider.requestCount(); got != 2 {
		t.Fatalf("cron turn made %d provider requests, want 2 (no review pass)", got)
	}
	content, _, err := h.mem.Read("user")
	if err != nil {
		t.Fatalf("read memory: %v", err)
	}
	if content != "" {
		t.Fatalf("cron review wrote memory: %q", content)
	}
}
