package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// delayedProvider signals when Stream is called, then emits nothing until the
// request context is cancelled. It models a slow first token.
type delayedProvider struct {
	started chan struct{}
}

func newDelayedProvider() *delayedProvider {
	return &delayedProvider{started: make(chan struct{})}
}

func (p *delayedProvider) Name() string { return "delayed" }

func (p *delayedProvider) Stream(ctx context.Context, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	select {
	case <-p.started:
	default:
		close(p.started)
	}
	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		<-ctx.Done()
	}()
	return ch, nil
}

// TestSubmitPaintsBeforeFirstToken pins the latency contract the user keeps
// hitting: after Enter the prompt must appear in the transcript and the
// composer must stay responsive before the provider has streamed anything.
func TestSubmitPaintsBeforeFirstToken(t *testing.T) {
	provider := newDelayedProvider()
	env := newTestEnv(t, provider)
	ctx, cancel := context.WithCancel(context.Background())
	m := NewModel(ctx, env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	// End the test by cancelling the turn; the session runner holds its mutex
	// for the whole turn, so waiting for a graceful finish would burn the idle
	// watchdog's timeout.
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Wait()
	}()
	defer func() {
		_, _ = m.Update(keyPress("esc")) // interrupt the turn
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Log("turn goroutine still winding down after cancel")
		}
	}()

	typeKeys(m, "hello there")
	before := time.Now()
	_, _ = m.Update(keyPress("enter"))
	elapsed := time.Since(before)
	if elapsed > 50*time.Millisecond {
		t.Fatalf("enter handler took %s before returning; it must not wait on the model", elapsed)
	}

	select {
	case <-provider.started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn never reached the provider")
	}

	view := viewContent(m)
	if !strings.Contains(view, "hello there") {
		t.Fatalf("user prompt missing from the transcript right after Enter:\n%s", view)
	}
	if !strings.Contains(view, "Responding") {
		t.Fatalf("status line missing right after Enter:\n%s", view)
	}
	if strings.Contains(m.input.Value(), "hello there") {
		t.Fatalf("composer still holds the submitted text")
	}

	// The composer must accept input while the model has emitted nothing.
	typeKeys(m, "x")
	if !strings.Contains(m.input.Value(), "x") {
		t.Fatalf("composer dropped a keypress during the first-token wait: %q", m.input.Value())
	}
}

// TestViewDoesNotBlockOnRunningTurn pins the rendering contract: View() runs on
// the UI goroutine after every message, and the session runner holds its mutex
// for the whole turn. Any per-frame getter that takes that mutex freezes the
// entire interface until the model finishes.
func TestViewDoesNotBlockOnRunningTurn(t *testing.T) {
	provider := newDelayedProvider()
	env := newTestEnv(t, provider)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewModel(ctx, env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	defer func() {
		_, _ = m.Update(keyPress("esc"))
		cancel()
		m.Wait()
	}()

	typeKeys(m, "slow prompt")
	_, _ = m.Update(keyPress("enter"))
	select {
	case <-provider.started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn never reached the provider")
	}

	frameDone := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		_ = m.View()
		frameDone <- time.Since(start)
	}()
	select {
	case d := <-frameDone:
		if d > 100*time.Millisecond {
			t.Fatalf("View() took %s while the model was silent; the runner mutex leaked into rendering", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("View() blocked while the model was silent; the runner mutex leaked into rendering")
	}
}
