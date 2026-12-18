package gateway

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// TestRouterDoesNotAutoContinueFollowUpOffer pins the gateway chat-surface
// opt-out: the router sends only the turn's last assistant text back to the
// chat, so a reply that ends by offering to continue ("要我接著列剩下的嗎？")
// must be delivered as-is without a hidden second model call replacing it.
func TestRouterDoesNotAutoContinueFollowUpOffer(t *testing.T) {
	f := newRouterFixture(t)
	const answer = "已整理完第 1 到第 3 波。要我接著列第 4 到第 9 波嗎？"
	var calls atomic.Int32
	f.provider.setFn(func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
		if calls.Add(1) == 1 {
			return &llm.CompletionResponse{Content: answer, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}, nil
		}
		return &llm.CompletionResponse{Content: "不應被自動續答。"}, nil
	})

	f.send("chat-auto-continue", "查關卡 11950 的第 1 到第 3 波")
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (auto-continue disabled for chat gateways)", got)
	}
	if got := f.lastText(); !strings.Contains(got, "要我接著") || !strings.Contains(got, "第 1 到第 3 波") {
		t.Fatalf("reply = %q, want the original answer including the follow-up offer", got)
	}
}
