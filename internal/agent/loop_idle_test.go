package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// idleOnceProvider stalls its first call until the idle watchdog cancels it and
// delegates later calls to reply. When emitFirst is set, the first call emits
// one text delta before stalling.
type idleOnceProvider struct {
	calls     atomic.Int32
	emitFirst bool
}

func (p *idleOnceProvider) Name() string { return "idle" }

func (p *idleOnceProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent)
	call := p.calls.Add(1)
	go func() {
		defer close(ch)
		if call == 1 {
			if p.emitFirst {
				select {
				case ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: "partial"}:
				case <-ctx.Done():
					return
				}
			}
			<-ctx.Done()
			return
		}
		ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: "recovered"}
		ch <- llm.StreamEvent{Type: llm.EventDone, FinishReason: "stop"}
	}()
	return ch, nil
}

// TestIdleKillReconnectsWhenNothingVisible pins the #19 residual: an idle
// timeout before any delta is retried transparently (bounded), because nothing
// the user saw can be duplicated.
func TestIdleKillReconnectsWhenNothingVisible(t *testing.T) {
	h := newHarness(t)
	provider := &idleOnceProvider{}
	cfg := h.cfg(provider, nil)
	cfg.IdleTimeout = 20 * time.Millisecond
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	var notices []string
	result, err := runner.RunTurn(context.Background(), "go", func(ev Event) {
		if ev.Type == EventNotice {
			notices = append(notices, ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if result.FinalText != "recovered" {
		t.Fatalf("final text = %q, want the reconnected answer", result.FinalText)
	}
	if got := provider.calls.Load(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (original + one reconnect)", got)
	}
	reconnected := false
	for _, n := range notices {
		if strings.Contains(n, "reconnecting") {
			reconnected = true
		}
	}
	if !reconnected {
		t.Fatalf("no reconnect notice: %v", notices)
	}
}

// TestIdleKillAfterVisibleOutputDoesNotReconnect pins the other half: once a
// delta reached the caller, reconnecting would duplicate output, so the idle
// error stands.
func TestIdleKillAfterVisibleOutputDoesNotReconnect(t *testing.T) {
	h := newHarness(t)
	provider := &idleOnceProvider{emitFirst: true}
	cfg := h.cfg(provider, nil)
	cfg.IdleTimeout = 20 * time.Millisecond
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	_, err = runner.RunTurn(context.Background(), "go", nil)
	if err == nil || !strings.Contains(err.Error(), "idle") {
		t.Fatalf("RunTurn error = %v, want the idle abort", err)
	}
	if got := provider.calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (no reconnect after visible output)", got)
	}
}
