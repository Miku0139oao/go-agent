package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

func newArgModel(t *testing.T) (*Model, *testEnv) {
	t.Helper()
	env := newTestEnv(t, &mockProvider{})
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return m, env
}

func menuValueIndex(m *Model, value string) int {
	if m.menu == nil {
		return -1
	}
	for i, it := range m.menu.items {
		if it.value == value {
			return i
		}
	}
	return -1
}

// pumpSessions runs the one session-list command and feeds its result back.
func pumpSessions(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("maybeLoadSessions returned no command")
	}
	msg := cmd()
	sm, ok := msg.(sessionsMsg)
	if !ok {
		t.Fatalf("session load produced %T, want sessionsMsg", msg)
	}
	m.Update(sm)
}

// TestResumeArgCompletion pins the /resume source: an asynchronous store read,
// current-session exclusion, full-UUID insertion, and Enter never switching
// sessions on its own.
func TestResumeArgCompletion(t *testing.T) {
	m, env := newArgModel(t)
	initialID := m.sess.Runner.SessionID()
	id1 := "11111111-1111-4111-8111-111111111111"
	id2 := "22222222-2222-4222-8222-222222222222"
	for _, sess := range []*store.Session{
		{ID: id1, Title: "alpha launch notes", Provider: "mock", Model: "gpt-4o"},
		{ID: id2, Title: "beta cleanup", Provider: "mock", Model: "gpt-4o"},
	} {
		if err := env.store.CreateSession(context.Background(), sess); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
	}

	m.input.SetValue("/resume ")
	m.refreshMenu()
	if m.menu == nil || !containsLabel(menuLabels(m), "loading sessions…") {
		t.Fatalf("empty cache did not show the loading row: %v", menuLabels(m))
	}
	pumpSessions(t, m, m.maybeLoadSessions())

	labels := menuLabels(m)
	// Rows are labelled by title; the short id lives in the description.
	if !containsLabel(labels, "alpha launch notes") || !containsLabel(labels, "beta cleanup") {
		t.Fatalf("session list = %v, want both titles", labels)
	}
	alpha := menuValueIndex(m, id1)
	if alpha < 0 || !strings.Contains(m.menu.items[alpha].desc, shortID(id1)) {
		t.Fatalf("session row for %s = %+v", id1, m.menu.items)
	}

	// Filter as you type: the title participates in matching.
	m.input.SetValue("/resume alpha")
	m.refreshMenu()
	if labels := menuLabels(m); len(labels) != 1 || labels[0] != "alpha launch notes" {
		t.Fatalf("filtered sessions = %v, want only the alpha session", labels)
	}

	// Tab fills the full UUID plus a space; nothing is switched and the
	// transcript is untouched.
	_, _ = m.Update(keyPress("tab"))
	if got, want := m.input.Value(), "/resume "+id1+" "; got != want {
		t.Fatalf("tab fill = %q, want %q", got, want)
	}
	if m.menu != nil {
		t.Fatal("menu stayed open after filling a session id")
	}
	if len(m.items) != 0 {
		t.Fatalf("accepting a session appended transcript blocks: %d", len(m.items))
	}

	// Enter applies the same fill-only rule: a stray Enter must not clear the
	// screen by resuming a session.
	m.input.SetValue("/resume ")
	m.argDismissed = ""
	m.refreshMenu()
	idx := menuValueIndex(m, id2)
	if idx < 0 {
		t.Fatalf("second session missing from %v", menuLabels(m))
	}
	m.menu.selected = idx
	_, _ = m.Update(keyPress("enter"))
	if got := m.input.Value(); got != "/resume "+id2+" " {
		t.Fatalf("enter fill = %q, want the full id", got)
	}
	if got := m.sess.Runner.SessionID(); got != initialID {
		t.Fatalf("enter switched sessions on its own: %q", got)
	}
}

// TestResumeArgEnterGuard pins the non-UUID rule and the exact-id escape hatch.
func TestResumeArgEnterGuard(t *testing.T) {
	m, env := newArgModel(t)
	filler := "44444444-4444-4444-8444-444444444444"
	if err := env.store.CreateSession(context.Background(), &store.Session{
		ID: filler, Title: "cached row", Provider: "mock", Model: "gpt-4o",
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	m.input.SetValue("/resume ")
	m.refreshMenu()
	pumpSessions(t, m, m.maybeLoadSessions())

	// Created after the cache was read, so only the exact-id escape hatch can
	// reach it.
	id := "33333333-3333-4333-8333-333333333333"
	if err := env.store.CreateSession(context.Background(), &store.Session{
		ID: id, Title: "exact id target", Provider: "mock", Model: "gpt-4o",
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// A non-UUID query cannot be submitted.
	m.input.SetValue("/resume deadbeef")
	m.argDismissed = ""
	m.refreshMenu()
	if !containsLabel(menuLabels(m), "no matching session") {
		t.Fatalf("non-UUID query menu = %v", menuLabels(m))
	}
	_, _ = m.Update(keyPress("enter"))
	if m.menu != nil || len(m.items) != 0 {
		t.Fatalf("non-UUID enter submitted: menu=%v items=%d", m.menu != nil, len(m.items))
	}
	if !strings.Contains(m.toast, "not a session id") {
		t.Fatalf("toast = %q, want the session-id guard", m.toast)
	}

	// An exact UUID outside the cached rows resumes through the handler.
	m.input.SetValue("/resume " + id)
	m.argDismissed = ""
	m.refreshMenu()
	_, cmd := m.Update(keyPress("enter"))
	if cmd != nil {
		_ = cmd()
	}
	if got := m.sess.Runner.SessionID(); got != id {
		t.Fatalf("exact-id resume runner = %q, want %q", got, id)
	}
}

// TestResumeArgDuplicateLabels drives two sessions whose short ids collide:
// identity is the value, so the second row accepts the second UUID.
func TestResumeArgDuplicateLabels(t *testing.T) {
	m, _ := newArgModel(t)
	id1 := "aaaaaaaa-1111-4111-8111-111111111111"
	id2 := "aaaaaaaa-2222-4222-8222-222222222222"
	m.sessionCache = []*store.Session{
		{ID: id1, Title: "(untitled)"},
		{ID: id2, Title: "(untitled)"},
	}
	m.sessionCacheAt = time.Now()
	m.input.SetValue("/resume ")
	m.refreshMenu()

	idx := menuValueIndex(m, id2)
	if idx < 0 {
		t.Fatalf("value-keyed row for %s missing: %+v", id2, m.menu.items)
	}
	m.menu.selected = idx
	_, _ = m.Update(keyPress("tab"))
	if got := m.input.Value(); got != "/resume "+id2+" " {
		t.Fatalf("tabular acceptance = %q, want the second UUID", got)
	}
}

// TestModelArgCompletion pins grouping, current-row selection, provider
// qualification and the signature slots.
func TestModelArgCompletion(t *testing.T) {
	m := newBlockModel(t)
	m.curProvider = "openai"
	m.curModel = "gpt-4o"
	m.recentModels = []modelChoice{{provider: "deepseek", model: "deepseek-chat"}}
	m.input.SetValue("/model ")
	m.refreshMenu()
	if m.menu == nil {
		t.Fatal("model argument menu did not open")
	}

	var headers []string
	current := -1
	for i, it := range m.menu.items {
		if it.header {
			headers = append(headers, it.label)
		}
		if it.current {
			current = i
		}
	}
	if len(headers) == 0 {
		t.Fatalf("model list has no provider group headers: %+v", m.menu.items)
	}
	if current < 0 || m.menu.selected != current {
		t.Fatalf("initial selection = %d, want the current row %d", m.menu.selected, current)
	}
	deep := menuValueIndex(m, "deepseek:deepseek-chat")
	if deep < 0 {
		t.Fatalf("provider-qualified insertion missing: %+v", m.menu.items)
	}
	if m.menu.sigName != "model" || len(m.menu.sigSlots) != 3 || m.menu.sigActive != 0 {
		t.Fatalf("signature = %q %v active %d", m.menu.sigName, m.menu.sigSlots, m.menu.sigActive)
	}

	// Filtering by model name keeps the group header and the qualified value.
	m.input.SetValue("/model dee")
	m.refreshMenu()
	if labels := menuLabels(m); len(labels) < 2 || !containsLabel(labels, "deepseek-chat") {
		t.Fatalf("filtered model labels = %v", labels)
	}
	_, _ = m.Update(keyPress("tab"))
	if got := m.input.Value(); got != "/model deepseek:deepseek-chat " {
		t.Fatalf("model fill = %q", got)
	}

	// Slot 2 completes windows, slot 3 efforts filtered by the chosen model.
	m.input.SetValue("/model deepseek:deepseek-chat ")
	m.argDismissed = ""
	m.refreshMenu()
	if m.menu == nil || m.menu.sigActive != 1 || !containsLabel(menuLabels(m), "200k") {
		t.Fatalf("window slot = %v", menuLabels(m))
	}
	m.input.SetValue("/model deepseek:deepseek-chat 200k ")
	m.argDismissed = ""
	m.refreshMenu()
	if m.menu == nil || m.menu.sigActive != 2 {
		t.Fatalf("effort slot did not open: %+v", m.menu)
	}
	// Selection is client-side: every level, including max, stays selectable
	// regardless of the chosen model.
	for _, want := range []string{"xhigh", "max"} {
		found := false
		for _, it := range m.menu.items {
			if it.label != want {
				continue
			}
			found = true
			if it.disabled {
				t.Fatalf("%s is disabled for deepseek-chat; level selection must stay client-side", want)
			}
			if strings.Contains(it.desc, "ignored by") {
				t.Fatalf("%s description = %q, want no capability gating", want, it.desc)
			}
		}
		if !found {
			t.Fatalf("level %q missing from the effort menu", want)
		}
	}
}

// TestEffortArgMenuOffersFullVocabulary pins the client-side effort policy:
// every level is offered and selectable regardless of provider support, the
// menu never marks a level as ignored, and the current-row default holds.
func TestEffortArgMenuOffersFullVocabulary(t *testing.T) {
	m := newBlockModel(t)
	m.curProvider = "openai"
	m.curModel = "gpt-4.1"
	m.effortLevel = ""
	m.input.SetValue("/effort ")
	m.refreshMenu()
	if m.menu == nil {
		t.Fatal("effort argument menu did not open")
	}
	// An unset override means "provider default", which is its own leading row
	// and the initial selection.
	def := menuValueIndex(m, "default")
	if def < 0 || m.menu.selected != def {
		t.Fatalf("initial effort selection = %d, want default at %d", m.menu.selected, def)
	}
	for _, level := range llm.EffortLevels {
		idx := menuValueIndex(m, level)
		if idx < 0 {
			t.Fatalf("level %q missing from the effort menu", level)
		}
		it := m.menu.items[idx]
		if it.disabled {
			t.Fatalf("level %q disabled for gpt-4.1; selection must stay client-side", level)
		}
		if strings.Contains(it.desc, "ignored by") {
			t.Fatalf("level %q description = %q, want no capability gating", level, it.desc)
		}
	}

	m.input.SetValue("/effort h")
	m.refreshMenu()
	if labels := menuLabels(m); len(labels) != 2 || labels[0] != "high" || labels[1] != "xhigh" {
		t.Fatalf("filtered effort labels = %v", labels)
	}
	// Arrow navigation moves through every level: nothing is skipped.
	_, _ = m.Update(keyPress("down"))
	if it := m.menu.items[m.menu.selected]; it.label != "xhigh" {
		t.Fatalf("selection after down = %+v, want xhigh", it)
	}

	// An explicit "off" keeps "off" current; "default" must not also claim it.
	m.effortRaw = "off"
	m.input.SetValue("/effort ")
	m.argDismissed = ""
	m.refreshMenu()
	if it := m.menu.items[menuValueIndex(m, "default")]; it.current {
		t.Fatalf("default marked current for an explicit off: %+v", it)
	}
	if it := m.menu.items[menuValueIndex(m, "off")]; !it.current {
		t.Fatalf("off not marked current: %+v", it)
	}
}

// TestCompressArgPresets pins the ratio presets, their token estimates and the
// per-runner threshold override (the shared config must never change).
func TestCompressArgPresets(t *testing.T) {
	m, env := newArgModel(t)
	m.input.SetValue("/compress ")
	m.refreshMenu()
	if m.menu == nil || !containsLabel(menuLabels(m), "0.65") {
		t.Fatalf("compress presets = %v", menuLabels(m))
	}
	for _, it := range m.menu.items {
		if it.label == "0.65" && !strings.Contains(it.desc, "65%") {
			t.Fatalf("preset description = %q", it.desc)
		}
	}

	before := env.opts.Config.CompressThreshold
	_, output, _, err := HandleSlashCommand(context.Background(), NewSession(env.opts), "/compress 0.65")
	if err != nil {
		t.Fatalf("/compress 0.65: %v", err)
	}
	if !strings.Contains(output, "65%") {
		t.Fatalf("output = %q", output)
	}
	if got := env.opts.Runner.CompressThreshold(); got != 0.65 {
		t.Fatalf("runner threshold = %v, want 0.65", got)
	}
	if env.opts.Config.CompressThreshold != before {
		t.Fatalf("shared config mutated: %v → %v", before, env.opts.Config.CompressThreshold)
	}
}

// TestModelWindowAndEffortArgs pins the positional /model handler and its
// runner-local window override.
func TestModelWindowAndEffortArgs(t *testing.T) {
	_, env := newArgModel(t)
	switched := ""
	env.opts.SwitchModelFn = func(_ context.Context, provider, model string) error {
		switched = provider + "/" + model
		return nil
	}
	session := NewSession(env.opts)
	_, output, _, err := HandleSlashCommand(context.Background(), session, "/model mock:other 64k high")
	if err != nil {
		t.Fatalf("/model with window and effort: %v", err)
	}
	if switched != "mock/other" {
		t.Fatalf("switched to %q", switched)
	}
	if !strings.Contains(output, "window 64K") {
		t.Fatalf("output = %q", output)
	}
	if got := env.opts.Runner.ContextWindow(); got != 64_000 {
		t.Fatalf("runner window = %d, want 64000", got)
	}
	if got := env.opts.Runner.ReasoningEffort(); got != "high" {
		t.Fatalf("effort = %q", got)
	}
	configured := env.opts.Config.ContextWindowFor("mock", "other")
	if configured == 64_000 {
		t.Fatal("test config already has the override; pick a distinct window")
	}
	// A later switch without a window clears the override instead of leaking
	// it onto the next model.
	if _, _, _, err := HandleSlashCommand(context.Background(), session, "/model mock:third"); err != nil {
		t.Fatalf("/model without window: %v", err)
	}
	if got := env.opts.Runner.ContextWindow(); got != env.opts.Config.ContextWindowFor("mock", "third") {
		t.Fatalf("stale window override = %d", got)
	}
}

// TestCompressPrefixEnterRuns pins the explicit noArgs rule: a unique prefix
// of /compress executes instead of stopping at the argument phase.
func TestCompressPrefixEnterRuns(t *testing.T) {
	m := newBlockModel(t)
	m.input.SetValue("/comp")
	m.refreshMenu()
	if labels := menuLabels(m); len(labels) != 1 || labels[0] != "/compress" {
		t.Fatalf("labels = %v", labels)
	}
	_, cmd := m.Update(keyPress("enter"))
	if m.menu != nil {
		t.Fatal("menu stayed open after running /compress")
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("composer = %q, want reset after execution", got)
	}
	if !m.slashPending {
		t.Fatal("compress did not start")
	}
	if cmd != nil {
		if msg, ok := cmd().(slashResultMsg); ok {
			m.Update(msg)
		}
	}
	if m.slashPending {
		t.Fatal("compress result never settled")
	}
}

// TestCompletionFooterWhileBusy pins the footer priority: an open completion
// panel owns the hints even while a turn is running.
func TestCompletionFooterWhileBusy(t *testing.T) {
	m := newBlockModel(t)
	m.busy = true
	m.input.SetValue("/model ")
	m.refreshMenu()
	view := stripANSI(m.footerView())
	for _, want := range []string{"navigate", "select", "complete", "close"} {
		if !strings.Contains(view, want) {
			t.Fatalf("completion footer missing %q: %q", want, view)
		}
	}
	if strings.Contains(view, "stop") {
		t.Fatalf("busy hints leaked into an open completion: %q", view)
	}

	m.menu = nil
	view = stripANSI(m.footerView())
	if !strings.Contains(view, "interrupt") {
		t.Fatalf("busy footer = %q, want the interrupt hint", view)
	}
}

// TestComposerFocusFollowsModals pins the app-focus/widget-focus sync.
func TestComposerFocusFollowsModals(t *testing.T) {
	m := newBlockModel(t)
	if !m.input.Focused() {
		t.Fatal("composer starts unfocused")
	}
	m.showKeys = true
	m.syncComposerFocus()
	if m.input.Focused() {
		t.Fatal("composer stayed focused behind the shortcuts sheet")
	}
	m.showKeys = false
	m.syncComposerFocus()
	if !m.input.Focused() {
		t.Fatal("composer did not regain focus after the sheet")
	}

	m.pendingApproval = &approvalRequest{}
	m.syncComposerFocus()
	if m.input.Focused() {
		t.Fatal("composer stayed focused behind an approval card")
	}
	m.pendingApproval = nil
	m.syncComposerFocus()

	m.fullscreen = true
	m.syncComposerFocus()
	if m.input.Focused() {
		t.Fatal("composer stayed focused in fullscreen")
	}
	m.fullscreen = false
	m.syncComposerFocus()
	if !m.input.Focused() {
		t.Fatal("composer did not regain focus after fullscreen")
	}

	m.busy = true
	m.syncComposerPlaceholder()
	if !strings.Contains(m.input.Placeholder, "redirect") {
		t.Fatalf("busy placeholder = %q", m.input.Placeholder)
	}
	m.busy = false
	m.syncComposerPlaceholder()
	if strings.Contains(m.input.Placeholder, "redirect") {
		t.Fatalf("idle placeholder = %q", m.input.Placeholder)
	}
}

// TestMenuHighlightOnlyOnLabel pins the highlight rule: matched runes are
// accented only when the query matched the label itself, and styling never
// nests.
func TestMenuHighlightOnlyOnLabel(t *testing.T) {
	base := lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	match := lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	plain := base.Render("deepseek-chat")

	if got := highlightLabel("deepseek-chat", "dsc", base, match); stripANSI(got) != "deepseek-chat" {
		t.Fatalf("highlight changed the text: %q", got)
	} else if got == plain {
		t.Fatal("label match was not highlighted")
	}
	if got := highlightLabel("deepseek-chat", "xyz", base, match); got != plain {
		t.Fatalf("non-match label styled: %q", got)
	}
	// A session matched by title must not paint its short-id label.
	if got := highlightLabel("11111111", "alpha", base, match); got != base.Render("11111111") {
		t.Fatalf("secondary-column match painted the label: %q", got)
	}
}

// TestMenuWideCJKLabel pins the label column rule: a single wide CJK label
// informs the column width instead of collapsing to the narrowest sibling.
func TestMenuWideCJKLabel(t *testing.T) {
	m := newBlockModel(t)
	wide := strings.Repeat("中", 30)
	items := []menuItem{
		{label: "ok", value: "ok"},
		{label: wide, value: "wide"},
	}
	m.setMenu(menuSlash, items, 0, 0)
	lines := m.menuLines()
	if len(lines) < 3 {
		t.Fatalf("menu lines = %d", len(lines))
	}
	joined := stripANSI(strings.Join(lines, "\n"))
	if got := strings.Count(joined, "中"); got < 15 {
		t.Fatalf("wide CJK label collapsed to %d runes:\n%s", got, joined)
	}
}

// TestResumeRowShowsCurrentBadgeAndAge pins the row layout: title label,
// short id / model / relative age in the description, and a "current" badge
// for the on-screen session (which stays visible while filtering).
func TestResumeRowShowsCurrentBadgeAndAge(t *testing.T) {
	m, env := newArgModel(t)
	current := m.sess.Runner.SessionID()
	older := "55555555-5555-4555-8555-555555555555"
	now := time.Now()
	m.sessionCache = []*store.Session{
		{ID: current, Title: "on screen", Model: "mock-a", UpdatedAt: now.Add(-30 * time.Second)},
		{ID: older, Title: "old thread", Model: "mock-b", UpdatedAt: now.Add(-3 * time.Hour)},
	}
	m.sessionCacheAt = now
	_ = env

	m.input.SetValue("/resume o") // matches both titles so the current session is not excluded
	m.argDismissed = ""
	m.refreshMenu()
	cur := menuValueIndex(m, current)
	if cur < 0 {
		t.Fatalf("current session missing from %v", menuLabels(m))
	}
	desc := m.menu.items[cur].desc
	if !strings.Contains(desc, "current") || !strings.Contains(desc, shortID(current)) {
		t.Fatalf("current row desc = %q, want the badge and short id", desc)
	}
	if !strings.Contains(desc, "just now") {
		t.Fatalf("current row desc = %q, want the relative age", desc)
	}
	old := menuValueIndex(m, older)
	if old < 0 || !strings.Contains(m.menu.items[old].desc, "3h ago") {
		t.Fatalf("older row = %+v, want 3h ago", m.menu.items)
	}
	if m.menu.items[old].label != "old thread" {
		t.Fatalf("older row label = %q, want the title", m.menu.items[old].label)
	}
}

// TestRelativeAge pins the relative-age buckets.
func TestRelativeAge(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
	cases := []struct {
		t    time.Time
		want string
	}{
		{now.Add(-30 * time.Second), "just now"},
		{now.Add(-5 * time.Minute), "5m ago"},
		{now.Add(-3 * time.Hour), "3h ago"},
		{now.Add(-2 * 24 * time.Hour), "2d ago"},
		{now.Add(-30 * 24 * time.Hour), "2026-11-02"},
	}
	for _, c := range cases {
		if got := relativeAge(c.t, now); got != c.want {
			t.Fatalf("relativeAge(%v) = %q, want %q", now.Sub(c.t), got, c.want)
		}
	}
}

// TestModelArgFourthSlotHasNoList pins the slot rule: /model accepts three
// positional arguments, so a fourth slot must not offer a list the handler
// rejects.
func TestModelArgFourthSlotHasNoList(t *testing.T) {
	m := newBlockModel(t)
	m.curProvider = "openai"
	m.curModel = "gpt-4o"
	for slot := 1; slot <= 2; slot++ {
		if items := m.modelArgItems(slot, ""); len(items) == 0 {
			t.Fatalf("slot %d offered no completion", slot)
		}
	}
	if items := m.modelArgItems(3, ""); len(items) != 0 {
		t.Fatalf("slot 3 offered %d rows", len(items))
	}
	if items := m.modelArgItems(4, ""); len(items) != 0 {
		t.Fatalf("slot 4 offered %d rows", len(items))
	}
}

// TestResumeEnterOpensArgumentPanelLoadsSessions pins the slash-menu Enter
// path: completing /resume from the command list must start the session read
// immediately instead of parking the panel on "loading sessions…".
func TestResumeEnterOpensArgumentPanelLoadsSessions(t *testing.T) {
	m, env := newArgModel(t)
	if err := env.store.CreateSession(context.Background(), &store.Session{
		ID: "66666666-6666-4666-8666-666666666666", Title: "listed session", Provider: "mock", Model: "gpt-4o",
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	m.input.SetValue("/res")
	m.refreshMenu()
	if m.menu == nil {
		t.Fatal("slash menu did not open for /res")
	}
	idx := -1
	for i, it := range m.menu.items {
		if it.label == "/resume" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatalf("resume missing from %v", menuLabels(m))
	}
	m.menu.selected = idx
	_, cmd := m.Update(keyPress("enter"))
	if cmd == nil {
		t.Fatal("enter on /resume returned no command")
	}
	// The batched command must include the session read; drain it until the
	// cache is populated.
	drainUntilSessionsLoaded(t, m, cmd)
	labels := menuLabels(m)
	if !containsLabel(labels, "listed session") {
		t.Fatalf("argument panel = %v, want the loaded session", labels)
	}
}

// drainUntilSessionsLoaded runs cmd (which may be a tea.Batch) and feeds the
// resulting messages back until a sessionsMsg lands.
func drainUntilSessionsLoaded(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	queue := []tea.Cmd{cmd}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if next == nil {
			continue
		}
		msg := next()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				queue = append(queue, sub)
			}
			continue
		}
		_, follow := m.Update(msg)
		if _, ok := msg.(sessionsMsg); ok && !m.sessionCacheAt.IsZero() {
			// sessionsMsg may arrive inside a batch; the cache is written,
			// so the panel can be rendered from it after one refresh.
			return
		}
		if follow != nil {
			queue = append(queue, follow)
		}
	}
}

// TestSessionCacheInvalidatedBySessionChanges pins the invalidation points:
// executeSlash (new/resume/fork/undo/retry/compress) and finishTurn.
func TestSessionCacheInvalidatedBySessionChanges(t *testing.T) {
	m := newBlockModel(t)
	m.sessionCacheAt = time.Now()
	if err := m.executeSlash("/help"); err != nil {
		t.Fatalf("executeSlash: %v", err)
	}
	if !m.sessionCacheAt.IsZero() {
		t.Fatal("executeSlash left the session cache fresh")
	}

	m.sessionCacheAt = time.Now()
	m.finishTurn(turnDoneMsg{})
	if !m.sessionCacheAt.IsZero() {
		t.Fatal("finishTurn left the session cache fresh")
	}
}

// TestStaleSessionLoadDoesNotRepopulateCache pins the generation guard: a read
// that started before a session-changing command must not write its
// pre-change rows into the cache, and a fresh read must start.
func TestStaleSessionLoadDoesNotRepopulateCache(t *testing.T) {
	m, _ := newArgModel(t)
	m.input.SetValue("/resume ")
	m.refreshMenu()
	cmd := m.maybeLoadSessions()
	if cmd == nil {
		t.Fatal("maybeLoadSessions returned no command")
	}
	// A session-changing command lands while the read is in flight.
	m.invalidateSessionCache()
	stale := cmd()
	if _, ok := stale.(sessionsMsg); !ok {
		t.Fatalf("load produced %T", stale)
	}
	_, follow := m.Update(stale)
	if !m.sessionCacheAt.IsZero() {
		t.Fatal("stale load repopulated the cache after invalidation")
	}
	if follow == nil || !m.sessionLoading {
		t.Fatal("no fresh load started for the still-open /resume panel")
	}
	fresh, ok := follow().(sessionsMsg)
	if !ok {
		t.Fatal("fresh load produced no sessionsMsg")
	}
	m.Update(fresh)
	if m.sessionCacheAt.IsZero() {
		t.Fatal("fresh load did not populate the cache")
	}
}

// TestCompressZeroClearsOverride pins the 0-as-default contract end to end:
// /compress 0 clears the runner override and reports the configured threshold
// that is back in effect, not a 0% that never applies.
func TestCompressZeroClearsOverride(t *testing.T) {
	_, env := newArgModel(t)
	sess := NewSession(env.opts)
	if _, _, _, err := HandleSlashCommand(context.Background(), sess, "/compress 0.8"); err != nil {
		t.Fatalf("/compress 0.8: %v", err)
	}
	if got := env.opts.Runner.CompressThreshold(); got != 0.8 {
		t.Fatalf("threshold = %v, want 0.8", got)
	}
	_, output, _, err := HandleSlashCommand(context.Background(), sess, "/compress 0")
	if err != nil {
		t.Fatalf("/compress 0: %v", err)
	}
	effective := env.opts.Runner.CompressThreshold()
	if effective == 0 || effective == 0.8 {
		t.Fatalf("threshold after clear = %v, want the configured default", effective)
	}
	if !strings.Contains(output, "default") {
		t.Fatalf("output = %q, want the default wording", output)
	}
	if want := fmt.Sprintf("%d%%", int(effective*100)); !strings.Contains(output, want) {
		t.Fatalf("output = %q, want the effective threshold %s", output, want)
	}
}
