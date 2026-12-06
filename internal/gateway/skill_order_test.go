package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// TestSkillTurnKeepsSendOrder pins the arrival order for /skill: the command
// must not do disk I/O before taking its ticket, or a message sent right after
// it can start its turn first and the model sees the later message before the
// skill instructions.
func TestSkillTurnKeepsSendOrder(t *testing.T) {
	f := newRouterFixture(t)
	// Send order is the queue-mode contract; under the default steer mode a
	// second message sent while the skill turn runs is intentionally folded
	// into it (TestRouterMidTurnSteerByMessage), which is a scheduling race
	// this test does not try to pin.
	f.cfg.Gateway.MidTurn = "queue"
	f.router = f.makeRouter(f.adapter)
	var mu sync.Mutex
	var prompts []string
	f.provider.setFn(func(_ context.Context, req llm.ChatRequest) (*llm.CompletionResponse, error) {
		mu.Lock()
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == llm.RoleUser {
				prompts = append(prompts, req.Messages[i].Content)
				break
			}
		}
		mu.Unlock()
		return &llm.CompletionResponse{Content: "ok"}, nil
	})

	ch := f.router.chatFor(Target{Platform: "discord", ChatID: "chat-skill-order"})
	// The adapter's read loop stamps tickets in send order: /skill first, the
	// next message second.
	tSkill := ch.arrival.take()
	tLater := ch.arrival.take()

	target := Target{Platform: "discord", ChatID: "chat-skill-order", UserID: "user-1"}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		f.router.HandleMessage(context.Background(), f.adapter, IncomingMessage{
			ID: "m-skill", Target: target, Text: "/skill demo-skill rotate",
			IsDM: true, Timestamp: time.Now(), arrival: tSkill, hasArrival: true,
		})
	}()
	go func() {
		defer wg.Done()
		f.router.HandleMessage(context.Background(), f.adapter, IncomingMessage{
			ID: "m-later", Target: target, Text: "later message",
			IsDM: true, Timestamp: time.Now(), arrival: tLater, hasArrival: true,
		})
	}()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 2 {
		t.Fatalf("prompts = %d, want 2", len(prompts))
	}
	if !strings.Contains(prompts[0], "<skill") || !strings.Contains(prompts[1], "later message") {
		t.Fatalf("send order inverted: model saw %q then %q", prompts[0], prompts[1])
	}
}
