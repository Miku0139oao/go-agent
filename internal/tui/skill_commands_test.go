package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// writeTestSkill adds one skill to the test env's skill library.
func writeTestSkill(t *testing.T, env *testEnv, dir, name, description, body string) {
	t.Helper()
	skillDir := filepath.Join(env.paths.SkillsDir, dir)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill %s: %v", dir, err)
	}
	content := "---\nname: " + name + "\ndescription: " + description + "\n---\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("write skill %s: %v", dir, err)
	}
}

// TestSkillCommandAppearsInCompletion pins that installed skills show up in the
// slash completion menu with their description.
func TestSkillCommandAppearsInCompletion(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	typeKeys(m, "/demo")
	var found *slashSpec
	for _, spec := range m.slashMatches() {
		if spec.name == "demo" {
			s := spec
			found = &s
		}
	}
	if found == nil {
		t.Fatalf("skill /demo missing from completion: %+v", m.slashMatches())
	}
	if found.summary != "demo skill" {
		t.Fatalf("skill completion summary = %q, want the skill description", found.summary)
	}
}

// TestSkillCommandRunsFromTheMenuOnOneEnter pins the noArgs rule: an exactly
// typed skill command executes on the first Enter, like the builtins whose
// arguments are optional, instead of only completing to "/<slug> " and
// requiring a second Enter.
func TestSkillCommandRunsFromTheMenuOnOneEnter(t *testing.T) {
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("done"),
	}}
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	typeKeys(m, "/demo")
	if labels := menuLabels(m); len(labels) != 1 || labels[0] != "/demo" {
		t.Fatalf("menu labels = %v, want only /demo", labels)
	}
	_, _ = m.Update(keyPress("enter"))
	if !m.busy {
		t.Fatalf("the first Enter only completed the word (composer %q); a skill's arguments are optional and it must run", m.input.Value())
	}
	drainTurn(t, m)

	req := provider.lastRequest(t)
	var user string
	for _, msg := range req.Messages {
		if msg.Role == "user" {
			user = msg.Content
		}
	}
	if !strings.Contains(user, `<skill name="demo">`) {
		t.Fatalf("the one-Enter turn lacks the skill body:\n%s", user)
	}
}

// TestSkillCommandMultiLineDescriptionStaysOneLine pins that a YAML block
// scalar description is collapsed before it reaches the one-line completion
// row: an embedded newline used to add a physical line to the overlay and
// shift the composer and footer.
func TestSkillCommandMultiLineDescriptionStaysOneLine(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	dir := filepath.Join(env.paths.SkillsDir, "multiline")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	content := "---\nname: multiline\ndescription: |\n  first line\n  second line\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("write skill: %v", err)
	}
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	matches := m.slashMatchesAfterTyping("/multiline")
	if !hasSkillSpec(matches, "multiline") {
		t.Fatalf("/multiline missing from completion: %+v", matches)
	}
	for _, spec := range matches {
		if spec.name != "multiline" {
			continue
		}
		if strings.Contains(spec.summary, "\n") {
			t.Fatalf("multi-line description reached the summary: %q", spec.summary)
		}
		if spec.summary != "first line second line" {
			t.Fatalf("summary = %q, want the collapsed description", spec.summary)
		}
	}

	m.input.SetValue("/")
	m.refreshMenu()
	if m.menu == nil {
		t.Fatal("typing / did not open the menu")
	}
	for i, line := range m.overlayLines() {
		if strings.Contains(line, "\n") {
			t.Fatalf("overlay line %d spans multiple physical lines: %q", i, stripANSI(line))
		}
	}
}

// TestSkillCommandRunsTurnWithSkillBody pins the invocation contract: the turn
// prompt carries the skill's full instructions plus the user's arguments, the
// transcript shows the typed line, and expansion is skipped.
func TestSkillCommandRunsTurnWithSkillBody(t *testing.T) {
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("done"),
	}}
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.input.SetValue("/demo rotate it")
	if cmd := m.submit(); cmd == nil {
		t.Fatal("submit returned no command")
	}
	drainTurn(t, m)

	req := provider.lastRequest(t)
	var user string
	for _, msg := range req.Messages {
		if msg.Role == "user" {
			user = msg.Content
		}
	}
	if !strings.Contains(user, `<skill name="demo">`) || !strings.Contains(user, "body") {
		t.Fatalf("turn prompt lacks the skill body:\n%s", user)
	}
	if !strings.Contains(user, "rotate it") {
		t.Fatalf("turn prompt lacks the user's arguments:\n%s", user)
	}

	content := stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "/demo rotate it") {
		t.Fatalf("transcript lost the typed command:\n%s", content)
	}
	if strings.Contains(content, `<skill name=`) {
		t.Fatalf("transcript shows the expanded prompt instead of the typed line:\n%s", content)
	}
}

// TestSkillCommandRenameIsVisible pins the conflict rule: a skill whose slug is
// a builtin command is renamed to /skill-<slug>, the builtin keeps its name,
// and the rename shows in both help and completion.
func TestSkillCommandRenameIsVisible(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	writeTestSkill(t, env, "help-skill", "help", "shadow attempt", "helpy body")
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	names := make(map[string]slashSpec)
	for _, spec := range m.slashMatchesAfterTyping("/hel") {
		names[spec.name] = spec
	}
	if _, ok := names["skill-help"]; !ok {
		t.Fatalf("renamed skill command missing: %v", names)
	}
	if renamed := names["skill-help"]; !strings.Contains(renamed.summary, "renamed from /help") {
		t.Fatalf("rename not visible in the summary: %q", renamed.summary)
	}
	// The builtin still owns /help and ranks first.
	matches := m.slashMatchesAfterTyping("/hel")
	if len(matches) == 0 || matches[0].name != "help" {
		t.Fatalf("builtin /help does not outrank the skill: %+v", matches)
	}

	out, _, err := slashHelp(context.Background(), NewSession(env.opts), nil)
	if err != nil {
		t.Fatalf("slashHelp: %v", err)
	}
	if !strings.Contains(out, "/skill-help") || !strings.Contains(out, "renamed from /help") {
		t.Fatalf("help does not show the renamed skill:\n%s", out)
	}
}

// TestSkillCommandsHotUpdate pins that a skill installed while the TUI runs
// appears in completion after the next turn without a restart.
func TestSkillCommandsHotUpdate(t *testing.T) {
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("ok"),
	}}
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	if hasSkillSpec(m.slashMatchesAfterTyping("/fresh"), "fresh") {
		t.Fatalf("skill /fresh exists before installation: %+v", m.slashMatchesAfterTyping("/fresh"))
	}
	writeTestSkill(t, env, "fresh", "fresh", "installed mid-run", "fresh body")

	// A turn boundary invalidates the cached list (skill_manage can install
	// skills during a turn).
	m.input.SetValue("hello")
	if cmd := m.submit(); cmd == nil {
		t.Fatal("submit returned no command")
	}
	drainTurn(t, m)

	if !hasSkillSpec(m.slashMatchesAfterTyping("/fresh"), "fresh") {
		t.Fatalf("newly installed skill missing after the turn: %+v", m.slashMatchesAfterTyping("/fresh"))
	}
}

// hasSkillSpec reports whether specs contain a command named name.
func hasSkillSpec(specs []slashSpec, name string) bool {
	for _, spec := range specs {
		if spec.name == name {
			return true
		}
	}
	return false
}

// slashMatchesAfterTyping sets the composer to value and returns the matches.
func (m *Model) slashMatchesAfterTyping(value string) []slashSpec {
	m.input.SetValue(value)
	return m.slashMatches()
}

// TestReplSkillCommand pins the plain REPL path: skill command names resolve,
// builtins never do, and the composed prompt carries body plus args.
func TestReplSkillCommand(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	s := NewSession(env.opts)

	cmd, ok := replSkillCommand(s, "/demo rotate it")
	if !ok || cmd.Name != "demo" {
		t.Fatalf("replSkillCommand(/demo rotate it) = {%q %v}", cmd.Name, ok)
	}
	if _, ok := replSkillCommand(s, "/help"); ok {
		t.Fatal("the builtin /help matched as a skill command")
	}
	if _, ok := replSkillCommand(s, "/missing"); ok {
		t.Fatal("an unknown command matched as a skill command")
	}

	prompt, err := replSkillPrompt(context.Background(), s, cmd, "/demo rotate it")
	if err != nil {
		t.Fatalf("replSkillPrompt: %v", err)
	}
	if !strings.Contains(prompt, `<skill name="demo">`) || !strings.Contains(prompt, "body") {
		t.Fatalf("REPL prompt lacks the skill body:\n%s", prompt)
	}
	if !strings.Contains(prompt, "rotate it") {
		t.Fatalf("REPL prompt lacks the args:\n%s", prompt)
	}
}
