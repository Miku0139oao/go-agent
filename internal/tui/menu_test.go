package tui

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
)

func menuLabels(m *Model) []string {
	if m.menu == nil {
		return nil
	}
	labels := make([]string, 0, len(m.menu.items))
	for _, it := range m.menu.items {
		labels = append(labels, it.label)
	}
	return labels
}

func containsLabel(labels []string, want string) bool {
	for _, label := range labels {
		if label == want {
			return true
		}
	}
	return false
}

func TestSlashMenuOpensAboveComposer(t *testing.T) {
	m := newBlockModel(t)
	viewportHeight := m.layout.viewportHeight

	typeKeys(m, "/")
	if m.menu == nil || m.menu.kind != menuSlash {
		t.Fatalf("typing / did not open the slash menu")
	}
	if got, want := len(m.menu.items), len(slashRegistry())+len(skillSpecs(m.skillCommandList())); got != want {
		t.Fatalf("menu items = %d, want all %d commands (builtins + installed skills)", got, want)
	}
	if m.layout.viewportHeight != viewportHeight {
		t.Fatalf("menu changed the viewport height (%d → %d); it must float",
			viewportHeight, m.layout.viewportHeight)
	}

	view := viewContent(m)
	for _, want := range []string{"❯ /", "navigate", "Enter", "Esc:close"} {
		if !strings.Contains(view, want) {
			t.Fatalf("menu view missing %q:\n%s", want, view)
		}
	}
	// The panel's top rule carries the item count at the right.
	if !strings.Contains(view, "─────"+strconv.Itoa(len(m.menu.items))+" ") {
		t.Fatalf("menu top rule missing the item count:\n%s", view)
	}
	// Every panel row is exactly one terminal width.
	for i, line := range m.overlayLines() {
		if got := ansi.StringWidth(line); got != m.width {
			t.Fatalf("menu line %d is %d columns, want %d: %q", i, got, m.width, stripANSI(line))
		}
	}

	// Filters re-derive the list from the typed text (fuzzy: /me also
	// subsequence-matches /resume, /model, /compress) and reset the selection
	// to the first row, like the reference.
	m.input.SetValue("/me")
	m.refreshMenu()
	m.rerender()
	labels := menuLabels(m)
	if len(labels) == 0 || labels[0] != "/memory" {
		t.Fatalf("filtered labels = %v, want /memory first", labels)
	}
	if !containsLabel(labels, "/memory") {
		t.Fatalf("filtered labels = %v missing /memory", labels)
	}
	if m.menu.selected != 0 {
		t.Fatalf("selection = %d after query change, want 0", m.menu.selected)
	}
}

func TestSlashMenuNavigationAndEscape(t *testing.T) {
	m := newBlockModel(t)
	typeKeys(m, "/")
	if m.menu == nil || m.menu.selected != 0 {
		t.Fatalf("menu not open at the first item")
	}
	_, _ = m.Update(keyPress("down"))
	if m.menu.selected != 1 {
		t.Fatalf("down moved selection to %d, want 1", m.menu.selected)
	}
	_, _ = m.Update(keyPress("ctrl+n"))
	if m.menu.selected != 2 {
		t.Fatalf("ctrl+n moved selection to %d, want 2", m.menu.selected)
	}
	_, _ = m.Update(keyPress("up"))
	if m.menu.selected != 1 {
		t.Fatalf("up moved selection to %d, want 1", m.menu.selected)
	}
	// Paging moves by the visible window and clamps at the ends.
	_, _ = m.Update(keyPress("pgdown"))
	if m.menu.selected == 1 {
		t.Fatalf("pgdown did not move the selection")
	}
	// The typed text is untouched by navigation.
	if m.input.Value() != "/" {
		t.Fatalf("navigation edited the composer: %q", m.input.Value())
	}
	_, _ = m.Update(keyPress("esc"))
	if m.menu != nil {
		t.Fatalf("esc did not close the menu")
	}
	if m.input.Value() != "/" {
		t.Fatalf("esc cleared the composer: %q", m.input.Value())
	}
}

func TestSlashMenuTabCompletesWithoutSending(t *testing.T) {
	m := newBlockModel(t)
	m.input.SetValue("/mod")
	m.refreshMenu()
	m.rerender()
	labels := menuLabels(m)
	if len(labels) != 1 || labels[0] != "/model" {
		t.Fatalf("labels = %v, want [/model]", labels)
	}

	_, _ = m.Update(keyPress("tab"))
	if got := m.input.Value(); got != "/model " {
		t.Fatalf("after tab = %q, want %q", got, "/model ")
	}
	if m.menu != nil {
		t.Fatalf("menu stayed open after completing past the command")
	}
	if len(m.items) != 0 {
		t.Fatalf("tab executed the command; transcript has %d blocks", len(m.items))
	}
}

func TestSlashMenuEnterRunsNoArgCommand(t *testing.T) {
	m := newBlockModel(t)
	// A partial (fuzzy) match is only completed; Enter runs the command only
	// when it is typed exactly.
	m.input.SetValue("/stat")
	m.refreshMenu()
	if m.menu == nil || m.menu.items[m.menu.selected].label != "/status" {
		t.Fatalf("expected /status to be selected, got %v", menuLabels(m))
	}
	_, _ = m.Update(keyPress("enter"))
	if got := m.input.Value(); got != "/status " {
		t.Fatalf("enter on a partial match = %q, want completion only", got)
	}
	if len(m.items) != 0 {
		t.Fatalf("enter on a partial match executed the command")
	}

	m.input.SetValue("/status")
	m.refreshMenu()
	_, _ = m.Update(keyPress("enter"))
	if m.menu != nil {
		t.Fatalf("menu stayed open after running a command")
	}
	if len(m.items) != 1 || m.items[0].kind != blockNotice {
		t.Fatalf("expected one notice block from /status, got %d blocks", len(m.items))
	}
	if !strings.Contains(m.items[0].text, "gpt-4o") {
		t.Fatalf("status output = %q", m.items[0].text)
	}
}

func TestAtMenuEnterInsertsWithoutSending(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	writeTestFile(t, env.workDir, "notes/one.txt", "1")
	writeTestFile(t, env.workDir, "notes/two.txt", "2")

	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	for _, r := range "read @notes" {
		_, cmd := m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		runRefIndexCmd(t, m, cmd)
	}
	if m.menu == nil || m.menu.kind != menuAt {
		t.Fatalf("typing @ did not open the reference menu")
	}

	// Enter outside dir mode accepts the directory as a path plus a space and
	// dismisses the menu; it must never send the prompt.
	_, _ = m.Update(keyPress("enter"))
	if got := m.input.Value(); got != "read @notes/ " {
		t.Fatalf("after enter = %q", got)
	}
	if len(m.items) != 0 {
		t.Fatalf("enter on the @ menu sent the prompt")
	}
	if m.menu != nil {
		t.Fatalf("menu stayed open after accepting a directory outside dir mode")
	}

	// Dir mode (the typed query ends with '/'): the menu lists the children,
	// and accepting a file appends a space and closes.
	m.input.SetValue("read @notes/")
	runRefIndexCmd(t, m, m.refreshContextCompletion())
	m.refreshMenu()
	if m.menu == nil || m.menu.kind != menuAt {
		t.Fatalf("dir-mode query did not open the reference menu")
	}
	_, _ = m.Update(keyPress("enter"))
	value := m.input.Value()
	if !strings.HasPrefix(value, "read @notes/") || !strings.HasSuffix(value, ".txt ") {
		t.Fatalf("file completion = %q", value)
	}
	if m.menu != nil {
		t.Fatalf("menu stayed open after completing a file")
	}
	if len(m.items) != 0 {
		t.Fatalf("enter on the @ menu sent the prompt")
	}
}

func TestModelMenuListsAndSwitches(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	env.opts.Config.Fallback = config.FallbackConfig{Provider: "anthropic", Model: "claude-sonnet-5-5"}
	var gotProvider, gotModel string
	switches := 0
	env.opts.SwitchModelFn = func(_ context.Context, provider, model string) error {
		switches++
		gotProvider, gotModel = provider, model
		return nil
	}

	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.input.SetValue("/model")
	m.refreshMenu()
	_, _ = m.Update(keyPress("enter"))
	if m.menu == nil || m.menu.kind != menuModel {
		t.Fatalf("bare /model did not open the picker")
	}
	labels := menuLabels(m)
	for _, want := range []string{"gpt-4o", "claude-sonnet-5-5", "Custom model…"} {
		if !containsLabel(labels, want) {
			t.Fatalf("picker labels %v missing %q", labels, want)
		}
	}

	// The picker is modal: printable keys must not reach the composer.
	_, _ = m.Update(keyPress("x"))
	if m.input.Value() != "" {
		t.Fatalf("typing while the picker is open edited the composer: %q", m.input.Value())
	}
	if m.menu == nil {
		t.Fatalf("picker closed on a stray key")
	}

	_, _ = m.Update(keyPress("down"))
	_, _ = m.Update(keyPress("enter"))
	if switches != 1 {
		t.Fatalf("switch callback called %d times, want 1", switches)
	}
	if gotProvider != "anthropic" || gotModel != "claude-sonnet-5-5" {
		t.Fatalf("switched to %s/%s", gotProvider, gotModel)
	}
	if m.menu != nil {
		t.Fatalf("picker stayed open after switching")
	}
	if !strings.Contains(m.toast, "model → claude-sonnet-5-5") {
		t.Fatalf("toast = %q", m.toast)
	}
	if len(m.recentModels) == 0 || m.recentModels[0].model != "claude-sonnet-5-5" {
		t.Fatalf("recent models = %+v", m.recentModels)
	}
}

// TestStreamDeltasAreThrottled pins the input-starvation fix: text deltas only
// mark the transcript dirty, the flush tick renders them, and non-delta events
// still render immediately.
func TestStreamDeltasAreThrottled(t *testing.T) {
	m := newBlockModel(t)
	m.busy = true
	m.turnStart = time.Now()

	_, cmd := m.Update(agentEventMsg{ev: agent.Event{Type: agent.EventTextDelta, Text: "hello"}})
	if cmd == nil {
		t.Fatalf("first delta did not schedule a flush tick")
	}
	if strings.Contains(m.viewport.GetContent(), "hello") {
		t.Fatalf("delta rendered before the flush tick")
	}

	_, _ = m.Update(streamFlushMsg{})
	if !strings.Contains(m.viewport.GetContent(), "hello") {
		t.Fatalf("flush tick did not render the delta")
	}

	// A tool start is urgent and renders without waiting for the tick.
	_, _ = m.Update(agentEventMsg{ev: agent.Event{Type: agent.EventToolStart, ToolCallID: "t1", ToolName: "read_file", ToolArgs: `{"path":"a.txt"}`}})
	if !strings.Contains(m.viewport.GetContent(), "read_file") {
		t.Fatalf("tool start did not render immediately")
	}
}

func TestBlockRenderCacheReusesLines(t *testing.T) {
	m := newBlockModel(t)
	b := &block{kind: blockAssistant, text: "hello", at: time.Now()}
	first := m.renderedBlockLines(b)
	second := m.renderedBlockLines(b)
	if len(first) == 0 || len(second) == 0 {
		t.Fatalf("assistant block rendered no lines")
	}
	if &first[0] != &second[0] {
		t.Fatalf("unchanged block was re-rendered instead of served from cache")
	}

	b.text += " world"
	b.touch()
	third := m.renderedBlockLines(b)
	if b.cacheRev != b.rev {
		t.Fatalf("cache revision %d != block revision %d after touch", b.cacheRev, b.rev)
	}
	if !strings.Contains(stripANSI(strings.Join(third, "\n")), "world") {
		t.Fatalf("touched block still renders stale text")
	}
}

// TestModelPickerClearsWindowOverride pins the picker parity with /model: a
// window override belongs to the model it was set for, so picking another
// model must clear it and refresh the cached window figure.
func TestModelPickerClearsWindowOverride(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	env.opts.SwitchModelFn = func(_ context.Context, provider, model string) error { return nil }
	runner := env.opts.Runner

	baseline := runner.ContextWindow()
	if err := runner.SetContextWindowOverride(64_000); err != nil {
		t.Fatalf("SetContextWindowOverride: %v", err)
	}
	if got := runner.ContextWindow(); got != 64_000 {
		t.Fatalf("override window = %d, want 64000", got)
	}

	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.input.SetValue("/model")
	m.refreshMenu()
	_, _ = m.Update(keyPress("enter"))
	if m.menu == nil || m.menu.kind != menuModel {
		t.Fatalf("bare /model did not open the picker")
	}
	// Pick any row that switches (the custom row only edits the composer).
	idx := -1
	for i, it := range m.menu.items {
		if !it.header && !it.custom && !it.disabled {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("no selectable model row: %+v", m.menu.items)
	}
	m.menu.selected = idx
	_, _ = m.Update(keyPress("enter"))

	if got := runner.ContextWindow(); got != baseline {
		t.Fatalf("window after picker switch = %d, want the baseline %d (override not cleared)", got, baseline)
	}
	if m.windowTokens != baseline {
		t.Fatalf("cached windowTokens = %d, want refreshed %d", m.windowTokens, baseline)
	}
}
