package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Miku0139oao/go-agent/internal/agent"
)

// benchModel builds an 80-block transcript resembling a long session. The
// render budget from the grok-build port: View() over 80 blocks well under
// 5 ms, a TextDelta update under 2 ms, keypress Update+View under 5 ms.
func benchModel(b *testing.B, blocks int) *Model {
	b.Helper()
	m := NewModel(context.Background(), Options{})
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	for i := 0; i < blocks; i++ {
		switch i % 3 {
		case 0:
			m.items = append(m.items, &block{
				kind: blockUser, at: time.Now(),
				text: "explain this, " + strings.Repeat("with a fairly long prompt ", 4),
			})
		case 1:
			m.items = append(m.items, &block{
				kind: blockAssistant, at: time.Now(),
				text: strings.Repeat("## Section\n\nSome **markdown** body with `code` and a [link](https://example.com).\n\n", 3),
			})
		case 2:
			m.items = append(m.items, &block{
				kind: blockTool, at: time.Now(), folded: true,
				tool: &toolCard{name: "read_file", args: `{"path":"internal/tui/app.go"}`, output: strings.Repeat("output line\n", 8)},
			})
		}
	}
	m.rerender()
	return m
}

func BenchmarkView80Blocks(b *testing.B) {
	m := benchModel(b, 80)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.View()
	}
}

func BenchmarkUpdateTextDelta(b *testing.B) {
	m := benchModel(b, 80)
	m.busy = true
	m.turnStart = time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = m.Update(agentBatchMsg{events: []agent.Event{{Type: agent.EventTextDelta, Text: "token "}}})
	}
}

func BenchmarkStreamFlushRerender(b *testing.B) {
	m := benchModel(b, 80)
	m.busy = true
	active := &block{kind: blockAssistant, text: "start", at: time.Now(), active: true}
	m.items = append(m.items, active)
	m.activeAssistant = active
	m.rerender()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		active.text += "token "
		active.touch()
		m.rerender()
	}
}

func BenchmarkUpdateKeypress(b *testing.B) {
	m := benchModel(b, 80)
	_, _ = m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%16 == 0 {
			m.input.SetValue("")
		}
		_, _ = m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	}
	_ = m.View()
}
