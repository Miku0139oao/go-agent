package tui

import (
	"context"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// TestRenderPathsDoNotBlockOnTurnLock pins the P0 freeze fix: while a turn
// holds the runner mutex, View, the slash menu refresh and the model picker
// must all return promptly because they read cached values instead of calling
// runner getters.
func TestRenderPathsDoNotBlockOnTurnLock(t *testing.T) {
	provider := newSlowProvider()
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.input.SetValue("do something slow")
	_, _ = m.Update(keyPress("enter"))
	select {
	case <-provider.started:
	case <-time.After(3 * time.Second):
		t.Fatal("turn never started")
	}
	if !m.busy {
		t.Fatal("model should be busy while the turn runs")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = m.View()
		m.composerStatus()
		m.input.SetValue("/model")
		m.refreshMenu()
		_ = m.modelMenuItems()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a render path blocked on the runner mutex held by the turn")
	}

	// End the turn so the test leaves no background goroutine behind.
	m.menu = nil
	m.input.SetValue("")
	_, _ = m.Update(keyPress("esc"))
	drainTurn(t, m)
}
