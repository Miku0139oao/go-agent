package tui

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// lastNoticeText returns the newest notice block's text, or "".
func lastNoticeText(m *Model) string {
	for i := len(m.items) - 1; i >= 0; i-- {
		if m.items[i].kind == blockNotice {
			return m.items[i].text
		}
	}
	return ""
}

// TestBusyRunsReadOnlySlashCommands pins the mid-turn allowlist: /help and the
// other read-only listings run while a turn is in flight, while mutating
// commands are queued for the turn's end instead of rejected.
func TestBusyRunsReadOnlySlashCommands(t *testing.T) {
	m := newBlockModel(t)
	m.busy = true
	sessionID := m.sess.Runner.SessionID()

	m.input.SetValue("/help")
	if cmd := m.submit(); cmd != nil {
		t.Fatalf("/help while busy returned a command (turn?) instead of answering inline")
	}
	if m.input.Value() != "" {
		t.Fatalf("composer kept %q after a mid-turn /help", m.input.Value())
	}
	if got := lastNoticeText(m); !strings.Contains(got, "commands:") {
		t.Fatalf("mid-turn /help output = %q", got)
	}

	m.input.SetValue("/skills")
	m.submit()
	if got := lastNoticeText(m); strings.Contains(got, "turn is running") {
		t.Fatalf("mid-turn /skills was rejected: %q", got)
	}

	// The approve/discard forms apply staged file writes that share files
	// with the running turn's tools, so those wait even though the listing
	// command is allowed.
	m.input.SetValue("/skills approve all")
	m.submit()
	if got := lastNoticeText(m); !strings.Contains(got, "staged writes") {
		t.Fatalf("mid-turn /skills approve was not rejected: %q", got)
	}
	m.input.SetValue("/memory discard 1")
	m.submit()
	if got := lastNoticeText(m); !strings.Contains(got, "staged writes") {
		t.Fatalf("mid-turn /memory discard was not rejected: %q", got)
	}

	// /new cannot swap the session out from under the turn, so it is queued
	// and runs when the turn finishes — one Enter is enough, no second press.
	m.input.SetValue("/new")
	m.submit()
	if got := lastNoticeText(m); !strings.Contains(got, "queued") {
		t.Fatalf("mid-turn /new was not queued: %q", got)
	}
	if got := lastNoticeText(m); !strings.Contains(got, "esc cancels") {
		t.Fatalf("queue notice does not say Esc cancels: %q", got)
	}
	if got := m.sess.Runner.SessionID(); got != sessionID {
		t.Fatalf("queued /new switched the session mid-turn: %s -> %s", sessionID, got)
	}
	if len(m.queuedSlashes) != 1 || m.queuedSlashes[0] != "/new" {
		t.Fatalf("queue = %v, want [/new]", m.queuedSlashes)
	}
	m.queuedSlashes = nil // the queue has its own tests below

	// The same holds for the other mutating commands.
	for _, line := range []string{"/compress", "/model test-model"} {
		m.input.SetValue(line)
		m.submit()
		if got := lastNoticeText(m); !strings.Contains(got, "queued") {
			t.Fatalf("mid-turn %s was not queued: %q", line, got)
		}
	}
	m.queuedSlashes = nil
}

// TestSlashAllowsMidTurn pins the allowlist itself so a future command can
// only opt in explicitly.
func TestSlashAllowsMidTurn(t *testing.T) {
	for _, name := range []string{"help", "skills", "memory", "sessions", "agents", "effort", "/help", " Help "} {
		if !SlashAllowsMidTurn(name) {
			t.Fatalf("SlashAllowsMidTurn(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"new", "compress", "model", "status", "export", "undo", "retry", "resume", "fork", "", "nope"} {
		if SlashAllowsMidTurn(name) {
			t.Fatalf("SlashAllowsMidTurn(%q) = true, want false", name)
		}
	}
	for _, line := range []string{"/skills approve all", "/skills discard 3", "/memory approve", "/memory reject 2", "/skills", "/memory pending"} {
		want := strings.Contains(line, "approve") || strings.Contains(line, "discard") || strings.Contains(line, "reject")
		if got := reviewCommandApplies(line); got != want {
			t.Fatalf("reviewCommandApplies(%q) = %v, want %v", line, got, want)
		}
	}
}

// gateProvider blocks the first model call until release closes, so a test can
// hold a real turn in flight (the runner mutex is held for its whole
// duration), then lets the turn finish.
type gateProvider struct {
	release chan struct{}
	started chan struct{}
	once    sync.Once
}

func (p *gateProvider) Name() string { return "gate" }

func (p *gateProvider) Stream(ctx context.Context, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		p.once.Do(func() {
			close(p.started)
			select {
			case <-p.release:
			case <-ctx.Done():
				return
			}
		})
		ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: "done"}
		usage := llm.Usage{InputTokens: 1, OutputTokens: 1}
		ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: &usage}
		ch <- llm.StreamEvent{Type: llm.EventDone, FinishReason: "stop"}
	}()
	return ch, nil
}

// TestMidTurnCommandsDoNotBlockOnTheTurnMutex pins the real requirement behind
// the allowlist: the runner's mutex is held for the entire running turn (the
// production situation), and an allowlisted command submitted mid-turn must
// still answer on the UI goroutine instead of deadlocking until the turn ends.
func TestMidTurnCommandsDoNotBlockOnTheTurnMutex(t *testing.T) {
	provider := &gateProvider{release: make(chan struct{}), started: make(chan struct{})}
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.input.SetValue("hello")
	m.submit() // starts a real turn; RunTurnWithMedia holds the runner mutex
	select {
	case <-provider.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the turn never reached the provider")
	}
	if !m.busy {
		t.Fatal("model is not busy while a turn is in flight")
	}

	answered := make(chan struct{})
	go func() {
		m.input.SetValue("/help")
		m.submit()
		close(answered)
	}()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("mid-turn /help blocked on the runner mutex the turn holds")
	}
	if got := lastNoticeText(m); !strings.Contains(got, "commands:") {
		t.Fatalf("mid-turn /help output = %q", got)
	}

	close(provider.release)
	// The turn goroutine (and the runner mutex it held) finishes without any
	// further UI pumping; busy clears in finishTurn when the event loop reads
	// turnDoneMsg, which this test does not drive.
	m.wg.Wait()
}

// TestQueuedSlashRunsWhenTurnEnds pins the single-Enter fix: a command that
// cannot run mid-turn is queued, clears the composer, and executes when the
// turn finishes instead of waiting for another Enter.
func TestQueuedSlashRunsWhenTurnEnds(t *testing.T) {
	m := newBlockModel(t)
	m.busy = true
	m.input.SetValue("/status")
	if cmd := m.submit(); cmd != nil {
		t.Fatal("/status was expected to queue, not run a command")
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("composer kept %q after queueing", got)
	}
	if len(m.queuedSlashes) != 1 || m.queuedSlashes[0] != "/status" {
		t.Fatalf("queue = %v, want [/status]", m.queuedSlashes)
	}
	if got := lastNoticeText(m); !strings.Contains(got, "queued") {
		t.Fatalf("queue notice = %q", got)
	}

	// The turn ends; the queue drains without any further input.
	_, _ = m.Update(turnDoneMsg{})
	if len(m.queuedSlashes) != 0 {
		t.Fatalf("queue not drained: %v", m.queuedSlashes)
	}
	view := stripANSI(m.viewport.GetContent())
	if !strings.Contains(view, "running queued /status") {
		t.Fatalf("transcript missing the queued-run notice:\n%s", view)
	}
	if !strings.Contains(view, "provider") || !strings.Contains(view, "messages") {
		t.Fatalf("queued /status did not produce its report:\n%s", view)
	}
}

// TestInterruptClearsQueuedSlashes pins the escape hatch: Esc while busy
// cancels the turn and the queued commands with it.
func TestInterruptClearsQueuedSlashes(t *testing.T) {
	m := newBlockModel(t)
	m.busy = true
	m.input.SetValue("/compress")
	m.submit()
	if len(m.queuedSlashes) != 1 {
		t.Fatalf("queue = %v, want one entry", m.queuedSlashes)
	}
	m.interrupt()
	if len(m.queuedSlashes) != 0 {
		t.Fatalf("interrupt kept queued commands: %v", m.queuedSlashes)
	}
	view := stripANSI(m.viewport.GetContent())
	if !strings.Contains(view, "queued commands cleared") || !strings.Contains(view, "interrupted") {
		t.Fatalf("interrupt notices missing:\n%s", view)
	}
}

// TestQueuedAsyncCommandChains pins ordering: an asynchronous queued command
// (/compress) delays the next queued one until its result lands, then the
// queue keeps draining.
func TestQueuedAsyncCommandChains(t *testing.T) {
	m := newBlockModel(t)
	m.busy = true
	m.input.SetValue("/compress")
	m.submit()
	m.input.SetValue("/status")
	m.submit()
	if len(m.queuedSlashes) != 2 {
		t.Fatalf("queue = %v, want two entries", m.queuedSlashes)
	}

	_, cmd := m.Update(turnDoneMsg{})
	if !m.slashPending {
		t.Fatal("queued /compress did not start")
	}
	if cmd == nil {
		t.Fatal("queued /compress returned no command")
	}
	if len(m.queuedSlashes) != 1 || m.queuedSlashes[0] != "/status" {
		t.Fatalf("queue = %v, want [/status] left behind the async command", m.queuedSlashes)
	}

	// The async result arrives; the next queued command runs in that handler.
	_, _ = m.Update(slashResultMsg{output: "compressed 3 messages into a summary"})
	if len(m.queuedSlashes) != 0 {
		t.Fatalf("queue not drained after the async result: %v", m.queuedSlashes)
	}
	view := stripANSI(m.viewport.GetContent())
	if !strings.Contains(view, "compressed 3 messages") || !strings.Contains(view, "running queued /status") {
		t.Fatalf("drain order lost:\n%s", view)
	}
}

// TestMidTurnEffortAppliesWithoutBlocking pins /effort during a real turn: it
// must answer on the UI goroutine while the turn holds the runner mutex, take
// effect, and tell the user it applies from the next round.
func TestMidTurnEffortAppliesWithoutBlocking(t *testing.T) {
	provider := &gateProvider{release: make(chan struct{}), started: make(chan struct{})}
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.input.SetValue("hello")
	m.submit()
	select {
	case <-provider.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the turn never reached the provider")
	}

	answered := make(chan struct{})
	go func() {
		m.input.SetValue("/effort max")
		m.submit()
		close(answered)
	}()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("mid-turn /effort blocked on the runner mutex the turn holds")
	}
	if got := m.sess.Runner.ReasoningEffort(); got != "max" {
		t.Fatalf("effort = %q, want max", got)
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("composer kept %q after a mid-turn /effort", got)
	}
	if got := lastNoticeText(m); !strings.Contains(got, "next round") {
		t.Fatalf("effort notice = %q, want the next-round hint", got)
	}

	close(provider.release)
	m.wg.Wait()
}
