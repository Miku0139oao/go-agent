package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// openRefMenu installs a fixed candidate index and opens the @ dropdown.
func openRefMenu(t *testing.T, m *Model, cands []refCandidate) {
	t.Helper()
	m.refIdx = &refIndex{candidates: cands}
	m.refActive = true
	m.input.SetValue("@")
	m.refHints = m.refIdx.match("", maxRefCandidates)
	m.refreshMenu()
	if m.menu == nil || m.menu.kind != menuAt {
		t.Fatalf("@ popup did not open (hints=%d)", len(m.refHints))
	}
}

func testRefCandidates() []refCandidate {
	return []refCandidate{{Path: "a.txt"}, {Path: "b.txt"}, {Path: "c.txt"}}
}

func TestSlashFuzzyMatching(t *testing.T) {
	m := newBlockModel(t)
	cases := map[string]string{
		"/stus": "/status",
		"/efor": "/effort",
		"/cnfg": "", // no command contains this subsequence
	}
	for query, want := range cases {
		m.input.SetValue(query)
		matches := m.slashMatches()
		names := make([]string, 0, len(matches))
		for _, spec := range matches {
			names = append(names, "/"+spec.name)
		}
		if want == "" {
			if len(names) != 0 {
				t.Fatalf("slashMatches(%q) = %v, want none", query, names)
			}
			continue
		}
		if len(names) == 0 || names[0] != want {
			t.Fatalf("slashMatches(%q) = %v, want %q first", query, names, want)
		}
	}
}

func TestSlashEnterOnArgsCommandOpensArgPhase(t *testing.T) {
	m := newBlockModel(t)
	m.input.SetValue("/effort")
	m.refreshMenu()

	_, _ = m.Update(keyPress("enter"))
	if got := m.input.Value(); got != "/effort " {
		t.Fatalf("enter on /effort = %q, want completion into the argument phase", got)
	}
	if len(m.items) != 0 {
		t.Fatalf("enter on /effort executed the command")
	}
	if m.menu == nil || m.menu.kind != menuSlash {
		t.Fatalf("argument phase did not open")
	}
	for _, want := range []string{"off", "low", "medium", "high", "xhigh"} {
		if !containsLabel(menuLabels(m), want) {
			t.Fatalf("argument menu %v missing %q", menuLabels(m), want)
		}
	}

	// Typing narrows the argument menu; accepting a choice appends it.
	_, _ = m.Update(keyPress("h"))
	if labels := menuLabels(m); len(labels) == 0 || labels[0] != "high" {
		t.Fatalf("argument filter = %v, want high first", labels)
	}
	_, _ = m.Update(keyPress("enter"))
	if got := m.input.Value(); got != "/effort high " {
		t.Fatalf("after accepting an argument = %q", got)
	}
	if len(m.items) != 0 {
		t.Fatalf("accepting an argument executed the command")
	}
}

func TestSlashMenuWrapsAround(t *testing.T) {
	m := newBlockModel(t)
	typeKeys(m, "/")
	if m.menu == nil {
		t.Fatal("slash menu did not open")
	}
	last := len(m.menu.items) - 1

	_, _ = m.Update(keyPress("up"))
	if m.menu.selected != last {
		t.Fatalf("up from the first row = %d, want wrap to %d", m.menu.selected, last)
	}
	_, _ = m.Update(keyPress("down"))
	if m.menu.selected != 0 {
		t.Fatalf("down from the last row = %d, want wrap to 0", m.menu.selected)
	}
}

func TestAtMenuMaxRowsAndChrome(t *testing.T) {
	m := newBlockModel(t)
	cands := make([]refCandidate, 12)
	for i := range cands {
		cands[i] = refCandidate{Path: string(rune('a'+i)) + ".txt"}
	}
	openRefMenu(t, m, cands)
	if got := m.menuRows(); got != 8 {
		t.Fatalf("@ menu rows = %d, want 8", got)
	}
	if hint := m.menuCountHint(); hint != fmt.Sprintf("%d/12", len(m.menu.items)) {
		t.Fatalf("count hint = %q, want matches/total", hint)
	}
}

func TestAtMenuExtendedKeys(t *testing.T) {
	m := newBlockModel(t)
	openRefMenu(t, m, testRefCandidates())
	rows := m.menuRows()

	// ctrl+k / ctrl+j move like up / down, wrapping at the ends.
	_, _ = m.Update(keyPress("ctrl+k"))
	if m.menu.selected != len(m.menu.items)-1 {
		t.Fatalf("ctrl+k from row 0 = %d, want wrap to last", m.menu.selected)
	}
	_, _ = m.Update(keyPress("ctrl+j"))
	if m.menu.selected != 0 {
		t.Fatalf("ctrl+j from last = %d, want wrap to 0", m.menu.selected)
	}
	// ctrl+u / ctrl+d page.
	_, _ = m.Update(keyPress("ctrl+d"))
	if want := min(rows, len(m.menu.items)-1); m.menu.selected != want {
		t.Fatalf("ctrl+d = %d, want %d", m.menu.selected, want)
	}
	_, _ = m.Update(keyPress("ctrl+u"))
	if m.menu.selected != 0 {
		t.Fatalf("ctrl+u = %d, want 0", m.menu.selected)
	}

	// Right accepts without a trailing space and dismisses. Row 0 is the fixed
	// @diff candidate, so row 1 is a.txt.
	m.menu.selected = 1
	_, _ = m.Update(keyPress("right"))
	if got := m.input.Value(); got != "@a.txt" {
		t.Fatalf("right accept = %q, want @a.txt without a space", got)
	}
	if m.menu != nil {
		t.Fatalf("menu stayed open after right accept")
	}

	// ':' accepts like Tab (path plus space).
	m.input.SetValue("@")
	m.refreshMenu()
	m.menu.selected = 1
	_, _ = m.Update(keyPress(":"))
	if got := m.input.Value(); got != "@a.txt " {
		t.Fatalf("':' accept = %q, want @a.txt with a space", got)
	}
}

func TestAtEscCancelsCompletion(t *testing.T) {
	m := newBlockModel(t)
	openRefMenu(t, m, testRefCandidates())

	_, _ = m.Update(keyPress("esc"))
	if m.menu != nil {
		t.Fatal("esc did not close the menu")
	}
	_, _ = m.Update(keyPress("tab"))
	if got := m.input.Value(); got != "@" {
		t.Fatalf("tab after esc completed the cancelled token: %q", got)
	}

	// Editing the composer re-enables completion.
	_, _ = m.Update(keyPress("tab")) // return to the prompt from scrollback
	_, _ = m.Update(keyPress("a"))
	if m.menu == nil || m.menu.kind != menuAt {
		t.Fatalf("typing after esc did not reopen the @ menu (value %q)", m.input.Value())
	}
}

func TestAtMenuClickAcceptsRow(t *testing.T) {
	m := newBlockModel(t)
	openRefMenu(t, m, testRefCandidates())
	rows := m.menuRows()
	y := m.layout.jumpY - rows + 2 // the third item row (row 0 is @diff, row 1 a.txt, row 2 b.txt)
	_, _ = m.Update(tea.MouseClickMsg{X: 5, Y: y, Button: tea.MouseLeft})
	if got := m.input.Value(); got != "@b.txt " {
		t.Fatalf("click on row 1 = %q, want @b.txt ", got)
	}
	if m.menu != nil {
		t.Fatalf("menu stayed open after a click accept")
	}
}

func TestAtMenuWheelMovesSelection(t *testing.T) {
	m := newBlockModel(t)
	openRefMenu(t, m, testRefCandidates())
	rows := m.menuRows()
	y := m.layout.jumpY - rows
	_, _ = m.Update(tea.MouseWheelMsg{X: 5, Y: y, Button: tea.MouseWheelDown})
	if m.menu == nil || m.menu.selected != 1 {
		t.Fatalf("wheel down selection = %+v, want row 1", m.menu)
	}
	if m.input.Value() != "@" {
		t.Fatalf("wheel edited the composer: %q", m.input.Value())
	}
	_, _ = m.Update(tea.MouseWheelMsg{X: 5, Y: y, Button: tea.MouseWheelUp})
	if m.menu.selected != 0 {
		t.Fatalf("wheel up selection = %d, want 0", m.menu.selected)
	}
}

func TestCompletionTokenAtCursor(t *testing.T) {
	// A cursor inside a token completes from the text before the cursor only.
	value := "read @src/main.go tail"
	cursor := strings.Index(value, "main") + 2
	tok, ok := completionTokenAt(value, cursor)
	if !ok || tok.Start != 5 || tok.Query != "src/ma" || tok.End != len(value)-5 {
		t.Fatalf("completionTokenAt(mid token) = %+v, %v", tok, ok)
	}

	// The reference also opens completion after '(' and '/' predecessors;
	// only alphanumeric or '_' immediately before '@' disqualifies.
	if tok, ok := completionTokenAt("(@src", 5); !ok || tok.Start != 1 || tok.Query != "src" {
		t.Fatalf("completionTokenAt('(@src') = %+v, %v", tok, ok)
	}
	if tok, ok := completionTokenAt("path/@x", 7); !ok || tok.Start != 5 || tok.Query != "x" {
		t.Fatalf("completionTokenAt('path/@x') = %+v, %v", tok, ok)
	}
	if _, ok := completionTokenAt("foo@bar", 7); ok {
		t.Fatal("alphanumeric predecessor must not open completion")
	}
	// A cursor past the token does not complete.
	if _, ok := completionTokenAt("@a b", 4); ok {
		t.Fatal("cursor beyond the token must not complete")
	}
}

func TestRefIndexFuzzyAndHidden(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "config/app.yaml", "x")
	writeTestFile(t, dir, ".env", "SECRET=1")
	writeTestFile(t, dir, "visible.txt", "x")
	idx := buildRefIndex(dir, 0)

	fuzzy := idx.match("cfg", 10)
	found := false
	for _, cand := range fuzzy {
		if cand.Path == "config/app.yaml" {
			found = true
		}
	}
	if !found {
		t.Fatalf("fuzzy match for cfg = %+v, want config/app.yaml", fuzzy)
	}

	for _, cand := range idx.match("", 100) {
		if refPathHidden(cand.Path) {
			t.Fatalf("hidden candidate %q listed without hidden mode", cand.Path)
		}
	}
	hidden := idx.match("!env", 10)
	found = false
	for _, cand := range hidden {
		if cand.Path == ".env" {
			found = true
		}
	}
	if !found {
		t.Fatalf("hidden mode match = %+v, want .env", hidden)
	}
	if len(idx.match("!src", 10)) != 0 {
		t.Fatalf("hidden mode matched a non-hidden query")
	}
}
