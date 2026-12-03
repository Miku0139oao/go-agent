package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

func newBlockModel(t *testing.T) *Model {
	t.Helper()
	env := newTestEnv(t, &mockProvider{})
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return m
}

func TestUserBlockFillsWidthAndShowsTime(t *testing.T) {
	m := newBlockModel(t)
	at := time.Date(2026, 12, 2, 8, 19, 0, 0, time.Local)
	b := &block{kind: blockUser, text: "explain the universe, with a fairly long prompt that wraps onto more than one line and mixes 中文字符 for width safety", at: at}
	lines := m.userBlockLines(b)
	if len(lines) < 3 {
		t.Fatalf("user block has %d lines, want a top border, body and bottom border", len(lines))
	}
	for i, ln := range lines {
		if w := ansi.StringWidth(ln); w != m.contentWidth() {
			t.Fatalf("user block line %d width = %d, want %d: %q", i, w, m.contentWidth(), stripANSI(ln))
		}
	}
	if !strings.Contains(stripANSI(lines[1]), "8:19 AM") {
		t.Fatalf("first body line missing timestamp: %q", stripANSI(lines[1]))
	}
	if !strings.Contains(stripANSI(lines[1]), "❯") {
		t.Fatalf("first body line missing prompt glyph: %q", stripANSI(lines[1]))
	}
}

func TestModelScrollbackSelectionAndFold(t *testing.T) {
	m := newBlockModel(t)
	m.items = []*block{
		{kind: blockUser, text: "hello", at: time.Now()},
		{kind: blockThinking, text: "reasoning", at: time.Now(), duration: 2 * time.Second, folded: true},
		{kind: blockAssistant, text: "## Title\n\nbody", at: time.Now()},
	}
	m.rerender()

	// Tab enters the scrollback with the last block selected.
	_, _ = m.Update(keyPress("tab"))
	if m.focus != focusScrollback {
		t.Fatalf("tab did not focus the scrollback")
	}
	if m.selected != 2 {
		t.Fatalf("selected = %d, want the last block (2)", m.selected)
	}
	view := viewContent(m)
	for _, want := range []string{"j/k:select", "Enter:fold", "y:copy", "f:fullscreen"} {
		if !strings.Contains(view, want) {
			t.Fatalf("scrollback footer missing %q:\n%s", want, view)
		}
	}
	if !strings.Contains(view, "▌") {
		t.Fatalf("selection bar missing:\n%s", view)
	}

	// Moving up selects the thinking block; Enter unfolds it.
	_, _ = m.Update(keyPress("up"))
	if m.selected != 1 {
		t.Fatalf("selected = %d, want 1", m.selected)
	}
	content := stripANSI(m.viewport.GetContent())
	if strings.Contains(content, "reasoning") {
		t.Fatalf("thinking text visible before unfolding:\n%s", content)
	}
	_, _ = m.Update(keyPress("enter"))
	content = stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "reasoning") {
		t.Fatalf("thinking text missing after unfolding:\n%s", content)
	}
	_, _ = m.Update(keyPress("enter"))
	content = stripANSI(m.viewport.GetContent())
	if strings.Contains(content, "reasoning") {
		t.Fatalf("thinking text still visible after folding:\n%s", content)
	}

	// Esc returns to the prompt.
	_, _ = m.Update(keyPress("esc"))
	if m.focus != focusPrompt {
		t.Fatalf("esc did not return focus to the prompt")
	}
}

func TestModelFullscreenAndRaw(t *testing.T) {
	m := newBlockModel(t)
	m.items = []*block{
		{kind: blockUser, text: "hello", at: time.Now()},
		{kind: blockAssistant, text: "## Title\n\nbody text", at: time.Now()},
	}
	m.focus = focusScrollback
	m.selected = 1
	m.follow = false
	m.rerender()

	_, _ = m.Update(keyPress("f"))
	if !m.fullscreen {
		t.Fatalf("f did not open the fullscreen view")
	}
	content := stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "assistant ·") || !strings.Contains(content, "Title") {
		t.Fatalf("fullscreen view missing rendered block:\n%s", content)
	}
	if strings.Contains(content, "##") {
		t.Fatalf("fullscreen view should render markdown by default:\n%s", content)
	}

	_, _ = m.Update(keyPress("r"))
	content = stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "## Title") {
		t.Fatalf("raw view missing markdown source:\n%s", content)
	}
	if !strings.Contains(viewContent(m), "Esc:close") {
		t.Fatalf("fullscreen footer missing Esc:close:\n%s", viewContent(m))
	}

	_, _ = m.Update(keyPress("esc"))
	if m.fullscreen {
		t.Fatalf("esc did not close the fullscreen view")
	}
	if m.raw {
		t.Fatalf("raw mode still on after closing fullscreen")
	}

	// r in the scrollback jumps straight to the raw fullscreen view.
	_, _ = m.Update(keyPress("r"))
	if !m.fullscreen || !m.raw {
		t.Fatalf("r should open raw fullscreen, got fullscreen=%v raw=%v", m.fullscreen, m.raw)
	}
}

func TestModelCopySelectedBlock(t *testing.T) {
	m := newBlockModel(t)
	raw := "## Title\n\nbody"
	m.items = []*block{
		{kind: blockUser, text: "hello", at: time.Now()},
		{kind: blockAssistant, text: raw, at: time.Now()},
	}
	m.focus = focusScrollback
	m.selected = 1
	m.rerender()

	if got := m.selectedText(); got != raw {
		t.Fatalf("selectedText = %q, want the raw markdown %q", got, raw)
	}
	cmd := m.copySelected()
	if cmd == nil {
		t.Fatalf("copySelected returned no command")
	}
	if !strings.Contains(m.toast, "copied") {
		t.Fatalf("toast = %q, want a copied message", m.toast)
	}
}

func TestModelApprovalModeCycle(t *testing.T) {
	m := newBlockModel(t)
	guard := m.sess.Opts.Guard
	if guard == nil || guard.Mode() != tools.ApprovalAsk {
		t.Fatalf("guard mode = %v, want ask", guard.Mode())
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if cmd == nil {
		t.Fatalf("shift+tab returned no toast command")
	}
	if guard.Mode() != tools.ApprovalAskAll {
		t.Fatalf("guard mode = %v, want ask-all", guard.Mode())
	}
	if view := viewContent(m); !strings.Contains(view, "ask-all") {
		t.Fatalf("composer border missing new mode:\n%s", view)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if guard.Mode() != tools.ApprovalYOLO {
		t.Fatalf("guard mode = %v, want yolo", guard.Mode())
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if guard.Mode() != tools.ApprovalDenyDangerous {
		t.Fatalf("guard mode = %v, want deny-dangerous", guard.Mode())
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if guard.Mode() != tools.ApprovalPlan {
		t.Fatalf("guard mode = %v, want plan", guard.Mode())
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if guard.Mode() != tools.ApprovalAsk {
		t.Fatalf("guard mode = %v, want ask after a full cycle", guard.Mode())
	}
}

func TestModelShortcutsOverlay(t *testing.T) {
	m := newBlockModel(t)
	_, _ = m.Update(tea.KeyPressMsg{Code: '.', Mod: tea.ModCtrl})
	if !m.showKeys {
		t.Fatalf("ctrl+. did not open the shortcuts overlay")
	}
	view := viewContent(m)
	for _, want := range []string{"keyboard shortcuts", "shift+tab", "fold or unfold"} {
		if !strings.Contains(strings.ToLower(view), want) {
			t.Fatalf("shortcuts overlay missing %q:\n%s", want, view)
		}
	}
	_, _ = m.Update(keyPress("esc"))
	if m.showKeys {
		t.Fatalf("esc did not close the shortcuts overlay")
	}
}

func TestModelClickSelectsBlock(t *testing.T) {
	m := newBlockModel(t)
	m.items = []*block{
		{kind: blockUser, text: "hello", at: time.Now()},
		{kind: blockAssistant, text: "the answer", at: time.Now()},
	}
	m.follow = true
	m.rerender()
	m.viewport.GotoBottom()

	line := m.blockTops[1]
	y := m.layout.viewportY + line - m.viewport.YOffset()
	if y < m.layout.viewportY || y >= m.layout.viewportY+m.layout.viewportHeight {
		t.Fatalf("target line %d is not visible (viewport %d..%d)", line, m.layout.viewportY, m.layout.viewportY+m.layout.viewportHeight)
	}
	_, _ = m.Update(tea.MouseClickMsg{X: 10, Y: y, Button: tea.MouseLeft})
	if m.focus != focusScrollback || m.selected != 1 {
		t.Fatalf("click gave focus=%v selected=%d, want scrollback/1", m.focus, m.selected)
	}
}

func TestStatusLineWhileBusy(t *testing.T) {
	m := newBlockModel(t)
	m.busy = true
	m.phase = phaseThinking
	m.phaseStart = time.Now().Add(-2 * time.Second)
	m.turnStart = time.Now().Add(-3 * time.Second)
	m.turnTokens = 4520
	m.rerender()

	view := viewContent(m)
	for _, want := range []string{"Thinking…", "4.5K", "[stop]", "▼"} {
		if !strings.Contains(view, want) {
			t.Fatalf("status area missing %q:\n%s", want, view)
		}
	}
}

func TestJumpArrowWhenScrolledUp(t *testing.T) {
	m := newBlockModel(t)
	m.items = []*block{{kind: blockAssistant, text: strings.Repeat("line\n\n", 60), at: time.Now()}}
	m.follow = true
	m.rerender()
	m.viewport.SetYOffset(0)
	m.follow = false
	m.rerender()
	if !strings.Contains(viewContent(m), "▼") {
		t.Fatalf("scrolled-up view missing the jump arrow")
	}
	_, _ = m.Update(tea.MouseClickMsg{X: 10, Y: m.layout.jumpY, Button: tea.MouseLeft})
	if !m.follow || !m.viewport.AtBottom() {
		t.Fatalf("clicking the arrow did not jump to the latest output")
	}
}

// TestTranscriptLinesFitWidth guards the layout invariants across terminal
// sizes: no rendered line may exceed the window width.
func TestTranscriptLinesFitWidth(t *testing.T) {
	m := newBlockModel(t)
	m.items = []*block{
		{kind: blockUser, text: "explain the universe, briefly, and mention what it looks like on the largest scales 中文", at: time.Now()},
		{kind: blockThinking, text: "weighing the options for a concise explanation", at: time.Now(), duration: 2 * time.Second, folded: true},
		{kind: blockAssistant, text: "## The Universe, briefly\n\nThe universe is everything that exists in space and time: matter, energy, the laws of physics, and the spacetime that holds it all.\n\n```go\nfmt.Println(\"a long code line that should still fit the viewport after wrapping\")\n```", at: time.Now()},
		{kind: blockTool, tool: &toolCard{name: "read_file", args: `{"path":"a/very/long/path/that/keeps/going/for/a/while.txt"}`, output: strings.Repeat("output line\n", 20), duration: 120 * time.Millisecond}, at: time.Now(), folded: false},
		{kind: blockNotice, text: "a system notice that is long enough to wrap onto several lines in a narrow terminal", at: time.Now()},
	}
	for _, width := range []int{20, 30, 40, 60, 80, 120} {
		m.width = width
		m.height = 24
		m.rerender()
		for i, ln := range strings.Split(m.viewport.GetContent(), "\n") {
			if w := ansi.StringWidth(ln); w > width {
				t.Fatalf("width %d: transcript line %d is %d columns: %q", width, i, w, stripANSI(ln))
			}
		}
	}
}

func TestModelApprovalShowsDetailAndAlwaysApprove(t *testing.T) {
	m := newBlockModel(t)
	reply := make(chan tools.ApprovalDecision, 1)
	m.pendingApproval = &approvalRequest{
		req: tools.ApprovalRequest{
			ID:         "approval-1",
			Command:    "run_go: package main",
			Reason:     "writes files",
			WorkingDir: "/work",
			Detail:     "package main\n\nfunc main() { println(\"hi\") }\n",
		},
		reply: reply,
	}
	m.rerender()

	view := viewContent(m)
	for _, want := range []string{"package main", `println("hi")`, "always approve"} {
		if !strings.Contains(view, want) {
			t.Fatalf("approval card missing %q:\n%s", want, view)
		}
	}

	_, _ = m.Update(keyPress("Y"))
	select {
	case decision := <-reply:
		if decision != tools.DecisionAllowAlways {
			t.Fatalf("decision = %q, want allow-always", decision)
		}
	default:
		t.Fatal("Y did not answer the approval request")
	}
	if m.pendingApproval != nil {
		t.Fatal("approval modal stayed open")
	}
	if len(m.items) == 0 || !strings.Contains(m.items[len(m.items)-1].text, "yolo") {
		t.Fatalf("last notice does not confirm yolo: %+v", m.items)
	}
}
