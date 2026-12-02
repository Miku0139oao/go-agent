package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/toolfmt"
)

// toolCardAt drives one EventToolStart through the model at the given terminal
// width and returns the new tool block.
func toolCardAt(t *testing.T, m *Model, width int, name, args string) *block {
	t.Helper()
	_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
	id := fmt.Sprintf("call-%d-%s", len(m.items), name)
	m.Update(agentEventMsg{ev: agent.Event{
		Type: agent.EventToolStart, ToolCallID: id, ToolName: name, ToolArgs: args,
	}})
	for i := len(m.items) - 1; i >= 0; i-- {
		if m.items[i].kind == blockTool && m.items[i].tool != nil && m.items[i].tool.id == id {
			return m.items[i]
		}
	}
	t.Fatalf("tool card %q not appended", name)
	return nil
}

// endTool drives one EventToolEnd for the card.
func endTool(t *testing.T, m *Model, b *block, output string, err error, d time.Duration) {
	t.Helper()
	m.Update(agentEventMsg{ev: agent.Event{
		Type: agent.EventToolEnd, ToolCallID: b.tool.id, ToolName: b.tool.name,
		ToolOutput: output, ToolErr: err, ToolDuration: d,
	}})
}

// TestToolCardCollapsedIsExactlyOneLine pins the card invariant across widths,
// states and content kinds: a folded card is one line, never wider than the
// transcript, and a filled meta row ends exactly at the right edge.
func TestToolCardCollapsedIsExactlyOneLine(t *testing.T) {
	type fixture struct {
		name string
		args string
	}
	fixtures := []fixture{
		{"read_file", `{"path":"internal/tui/components.go"}`},
		{"terminal", `{"command":"go test ./internal/tui/... -count=1"}`},
		{"mystery_tool", `{"workng_dir":"/tmp/a b","command":"go vet ./...","nested":{"a":1}}`},
		{"read_file", `{"path":"專案/內部/元件/超長的中文檔名測試.go"}`},
		{"write_file", `{"path":"out.txt","content":"` + strings.Repeat("內容 line\n", 40) + `"}`},
		{strings.Repeat("very_long_tool_name_", 4), `{"path":"/x"}`},
	}
	for _, width := range []int{40, 60, 80, 100, 140} {
		m := newBlockModel(t)
		for _, fx := range fixtures {
			b := toolCardAt(t, m, width, fx.name, fx.args)
			lines := m.renderedBlockLines(b)
			if len(lines) != 1 {
				t.Fatalf("width %d %q: collapsed card rendered %d lines: %q", width, fx.name, len(lines), lines)
			}
			if w := ansi.StringWidth(lines[0]); w > m.contentWidth() {
				t.Fatalf("width %d %q: card is %d cells, want <= %d: %q",
					width, fx.name, w, m.contentWidth(), stripANSI(lines[0]))
			}
			plain := stripANSI(lines[0])
			if strings.Contains(plain, `{"`) || strings.Contains(plain, `":`) {
				t.Fatalf("width %d %q: raw JSON leaked into the header: %q", width, fx.name, plain)
			}

			// Finish the call: the meta must end exactly at the right edge and
			// the card must still be one line (success does not unfold).
			endTool(t, m, b, "ok", nil, 1230*time.Millisecond)
			if !b.folded {
				t.Fatalf("width %d %q: a successful call left the folded state", width, fx.name)
			}
			lines = m.renderedBlockLines(b)
			if len(lines) != 1 {
				t.Fatalf("width %d %q: finished card rendered %d lines", width, fx.name, len(lines))
			}
			if w := ansi.StringWidth(lines[0]); w != m.contentWidth() {
				t.Fatalf("width %d %q: meta row is %d cells, want exactly %d: %q",
					width, fx.name, w, m.contentWidth(), stripANSI(lines[0]))
			}
			if !strings.Contains(stripANSI(lines[0]), "1.2s") {
				t.Fatalf("width %d %q: duration missing from card: %q", width, fx.name, stripANSI(lines[0]))
			}
		}
	}
}

// TestToolCardStatusGlyphs pins the glyph system: running ◌, success ✓,
// failure ✗ (auto-unfolded), cancelled ⊘.
func TestToolCardStatusGlyphs(t *testing.T) {
	m := newBlockModel(t)

	running := toolCardAt(t, m, 100, "terminal", `{"command":"make"}`)
	if !strings.Contains(stripANSI(m.renderedBlockLines(running)[0]), "◌") {
		t.Fatalf("running glyph missing: %q", stripANSI(m.renderedBlockLines(running)[0]))
	}

	endTool(t, m, running, "status: exited with code 1\nboom", nil, 300*time.Millisecond)
	if running.folded {
		t.Fatal("failed tool did not auto-unfold")
	}
	body := stripANSI(strings.Join(m.renderedBlockLines(running), "\n"))
	if !strings.Contains(body, "✗") || !strings.Contains(body, "status: exited with code 1") {
		t.Fatalf("failed card body = %q", body)
	}

	cancelled := toolCardAt(t, m, 100, "terminal", `{"command":"sleep 30"}`)
	endTool(t, m, cancelled, "status: canceled", nil, 0)
	if got := stripANSI(m.renderedBlockLines(cancelled)[0]); !strings.Contains(got, "⊘") {
		t.Fatalf("cancelled glyph missing: %q", got)
	}
}

// TestToolCardFinishTurnSettlesRunning pins the canceled-turn path: a card
// whose ToolEnd never arrives must not keep spinning.
func TestToolCardFinishTurnSettlesRunning(t *testing.T) {
	m := newBlockModel(t)
	b := toolCardAt(t, m, 100, "read_file", `{"path":"a.txt"}`)
	b.tool.started = time.Now().Add(-2 * time.Second)
	m.busy = true
	m.finishTurn(turnDoneMsg{})
	if b.tool.running || b.tool.status != toolfmt.Cancelled {
		t.Fatalf("running card not settled: running=%v status=%v", b.tool.running, b.tool.status)
	}
	if got := stripANSI(m.renderedBlockLines(b)[0]); !strings.Contains(got, "⊘") {
		t.Fatalf("settled card missing cancel glyph: %q", got)
	}
}

// TestToolCardLiveElapsedBuckets pins the coarse live label: a tick reports a
// change only when the bucket changes, and finished cards are untouched.
func TestToolCardLiveElapsedBuckets(t *testing.T) {
	m := newBlockModel(t)
	running := toolCardAt(t, m, 100, "read_file", `{"path":"a.txt"}`)
	running.tool.started = time.Now().Add(-1400 * time.Millisecond)
	if !m.updateRunningElapsed(time.Now()) {
		t.Fatal("bucket change did not report a change")
	}
	if running.tool.liveElapsed != "1s" {
		t.Fatalf("live label = %q, want 1s", running.tool.liveElapsed)
	}
	if m.updateRunningElapsed(time.Now()) {
		t.Fatal("same bucket reported a change")
	}

	endTool(t, m, running, "ok", nil, 3*time.Second)
	if running.tool.liveElapsed != "1s" {
		t.Fatalf("finishing moved the live label: %q", running.tool.liveElapsed)
	}
	if m.updateRunningElapsed(time.Now().Add(2 * time.Minute)) {
		t.Fatal("finished cards still drive elapsed updates")
	}
}

// TestToolCardExpandedNarrowScreens pins the expanded body at narrow widths:
// label and value columns keep a floor and every line fits.
func TestToolCardExpandedNarrowScreens(t *testing.T) {
	m := newBlockModel(t)
	b := toolCardAt(t, m, 24, "mcp_call", `{"name":"mcp_server_very_long_tool_name","arguments":{"super_long_argument_key":"value with spaces","n":2}}`)
	b.folded = false
	b.touch()
	lines := m.renderedBlockLines(b)
	if len(lines) < 2 {
		t.Fatalf("expanded card has no body: %q", lines)
	}
	for i, ln := range lines {
		if w := ansi.StringWidth(ln); w > m.contentWidth() {
			t.Fatalf("expanded line %d is %d cells, want <= %d: %q", i, w, m.contentWidth(), stripANSI(ln))
		}
	}
}

// TestToolCardCancelledWithErrorStaysCancelled pins the audit fix: terminal and
// run_go return both status: canceled and a context error; the card must show
// ⊘ and the cancelled grammar, never ✗ or an "error:" row.
func TestToolCardCancelledWithErrorStaysCancelled(t *testing.T) {
	m := newBlockModel(t)
	b := toolCardAt(t, m, 100, "terminal", `{"command":"sleep 30"}`)
	endTool(t, m, b, "status: canceled (process tree killed)", context.Canceled, 2*time.Second)

	if b.tool.status != toolfmt.Cancelled {
		t.Fatalf("status = %v, want Cancelled", b.tool.status)
	}
	if !b.folded {
		t.Fatal("a cancelled card auto-unfolded like a failure; it must stay folded")
	}
	body := stripANSI(strings.Join(m.renderedBlockLines(b), "\n"))
	if !strings.Contains(body, "⊘") {
		t.Fatalf("cancelled glyph missing: %q", body)
	}
	if strings.Contains(body, "✗") {
		t.Fatalf("cancelled card rendered the failure glyph: %q", body)
	}
	if strings.Contains(body, "error:") {
		t.Fatalf("cancelled card printed the redundant error row: %q", body)
	}

	// The expanded view must follow the same grammar. Unfold and invalidate
	// the render cache the way the fold toggle does (b.touch()).
	b.folded = false
	b.touch()
	expanded := stripANSI(strings.Join(m.renderedBlockLines(b), "\n"))
	if strings.Contains(expanded, "error:") {
		t.Fatalf("expanded cancelled card printed the error row: %q", expanded)
	}
	if !strings.Contains(expanded, "status: canceled") {
		t.Fatalf("expanded cancelled card lost its status line: %q", expanded)
	}
}

// TestToolCardStateWidthArgMatrix pins the full render matrix: four states
// (running, success, failed, cancelled) × five widths × four argument shapes
// (ASCII, CJK, key=value, empty). Folded states stay exactly one line, a
// failure unfolds, every line fits the transcript, the status glyph is right,
// and no raw JSON leaks into model-visible chrome. The event→status wiring is
// covered by the dedicated tests above; this matrix drives the renderer.
func TestToolCardStateWidthArgMatrix(t *testing.T) {
	type fixture struct{ name, args string }
	fixtures := []fixture{
		{"read_file", `{"path":"internal/tui/components.go"}`},
		{"read_file", `{"path":"專案/內部/元件/超長的中文檔名測試.go"}`},
		{"mystery_tool", `{"workng_dir":"/tmp/a b","n":2}`},
		{"skills_list", ``},
		{"skills_list", `{}`},
	}
	type state struct {
		name     string
		status   toolfmt.Status
		running  bool
		duration time.Duration
		output   string
		err      error
		glyph    string
		folded   bool
	}
	states := []state{
		{name: "running", status: toolfmt.Running, running: true, glyph: "◌", folded: true},
		{name: "success", status: toolfmt.OK, duration: 1230 * time.Millisecond, output: "ok", glyph: "✓", folded: true},
		{name: "failed", status: toolfmt.Failed, duration: 1200 * time.Millisecond, output: "boom", err: errors.New("boom"), glyph: "✗", folded: false},
		{name: "cancelled", status: toolfmt.Cancelled, duration: 900 * time.Millisecond, output: "status: canceled", err: context.Canceled, glyph: "⊘", folded: true},
	}
	for _, width := range []int{40, 60, 80, 100, 140} {
		for _, fx := range fixtures {
			for _, st := range states {
				name := fmt.Sprintf("%s/%d/%s/%q", st.name, width, fx.name, fx.args)
				t.Run(name, func(t *testing.T) {
					m := newBlockModel(t)
					_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
					analysis := toolfmt.Analyze(fx.name, fx.args)
					b := &block{kind: blockTool, folded: st.folded, at: time.Now(), tool: &toolCard{
						id: "matrix", name: fx.name, args: fx.args,
						summary: analysis.Summary, kind: analysis.Kind, fields: analysis.Fields,
						status: st.status, running: st.running, duration: st.duration,
						output: st.output, err: st.err,
					}}
					lines := m.renderedBlockLines(b)
					if st.folded && len(lines) != 1 {
						t.Fatalf("folded card rendered %d lines: %q", len(lines), lines)
					}
					for i, ln := range lines {
						if w := ansi.StringWidth(ln); w > m.contentWidth() {
							t.Fatalf("line %d is %d cells, want <= %d: %q", i, w, m.contentWidth(), stripANSI(ln))
						}
					}
					plain := stripANSI(strings.Join(lines, "\n"))
					if !strings.Contains(stripANSI(lines[0]), st.glyph) {
						t.Fatalf("header %q missing the %s glyph", stripANSI(lines[0]), st.glyph)
					}
					if strings.Contains(plain, `{"`) || strings.Contains(plain, `":`) {
						t.Fatalf("raw JSON leaked into the card: %q", plain)
					}
				})
			}
		}
	}
}

// TestToolCardStatusRowWhenNameCannotFit pins the L3 fallback of the header
// budget ladder: when the reserved meta leaves no room for the name, the card
// drops the name and keeps one status row that still ends exactly at the
// content edge. The duration cap is exercised separately.
func TestToolCardStatusRowWhenNameCannotFit(t *testing.T) {
	m := newBlockModel(t)
	// width 18 -> contentWidth() == 16, the minimum. A long-but-fitting meta
	// (11 cells + "· ") forces L3: 16 - 1(meta gap) - 13(meta) < prefix.
	duration := 123456 * time.Hour
	if got := toolfmt.Duration(duration); got != "123456h0m0s" {
		t.Fatalf("duration = %q", got)
	}
	b := toolCardAt(t, m, 18, "read_file", `{"path":"internal/tui/components.go"}`)
	endTool(t, m, b, "ok", nil, duration)

	lines := m.renderedBlockLines(b)
	if len(lines) != 1 {
		t.Fatalf("L3 card wrapped to %d lines: %q", len(lines), lines)
	}
	plain := stripANSI(lines[0])
	if strings.Contains(plain, "read_file") {
		t.Fatalf("L3 card kept a name that cannot fit: %q", plain)
	}
	if !strings.Contains(plain, "✓") || !strings.Contains(plain, "123456h0m0s") {
		t.Fatalf("L3 status row lost the glyph or meta: %q", plain)
	}
	if w := ansi.StringWidth(lines[0]); w != m.contentWidth() {
		t.Fatalf("L3 status row is %d cells, want exactly %d: %q", w, m.contentWidth(), plain)
	}

	// The expanded header follows the same ladder with the ▾ marker.
	b.folded = false
	b.touch()
	lines = m.renderedBlockLines(b)
	plain = stripANSI(lines[0])
	if !strings.Contains(plain, "▾") || strings.Contains(plain, "read_file") {
		t.Fatalf("expanded L3 header = %q", plain)
	}
	for i, ln := range lines {
		if w := ansi.StringWidth(ln); w > m.contentWidth() {
			t.Fatalf("expanded L3 line %d is %d cells: %q", i, w, stripANSI(ln))
		}
	}

	// The duration cap must degrade gracefully at the same width: even the
	// maximum duration may not wrap the card.
	cap := toolCardAt(t, m, 18, "read_file", `{"path":"x"}`)
	endTool(t, m, cap, "ok", nil, time.Duration(1<<63-1))
	lines = m.renderedBlockLines(cap)
	if len(lines) != 1 {
		t.Fatalf("duration-cap card rendered %d lines: %q", len(lines), lines)
	}
	if w := ansi.StringWidth(lines[0]); w > m.contentWidth() {
		t.Fatalf("duration-cap card is %d cells: %q", w, stripANSI(lines[0]))
	}
}
