package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// ---------------------------------------------------------------------------
// palette
// ---------------------------------------------------------------------------

// palette is the TUI's intentional, adaptive color set: muted slate borders
// with crisp cyan/emerald/amber accents. It is rebuilt when the terminal
// reports its background color.
type palette struct {
	dark      bool
	brand     lipgloss.Style
	accent    lipgloss.Style
	user      lipgloss.Style
	userText  lipgloss.Style
	assistant lipgloss.Style
	thinking  lipgloss.Style
	tool      lipgloss.Style
	warn      lipgloss.Style
	errStyle  lipgloss.Style
	ok        lipgloss.Style
	muted     lipgloss.Style
	faint     lipgloss.Style
	box       lipgloss.Style
}

func newPalette(hasDark bool) *palette {
	lightDark := lipgloss.LightDark(hasDark)
	c := func(light, dark string) lipgloss.Style {
		return lipgloss.NewStyle().Foreground(lightDark(lipgloss.Color(light), lipgloss.Color(dark)))
	}
	accentColor := lightDark(lipgloss.Color("#0e7490"), lipgloss.Color("#22d3ee"))
	borderColor := lightDark(lipgloss.Color("#cbd5e1"), lipgloss.Color("#334155"))

	p := &palette{
		dark:      hasDark,
		brand:     lipgloss.NewStyle().Bold(true).Foreground(lightDark(lipgloss.Color("#0f172a"), lipgloss.Color("#f8fafc"))),
		accent:    lipgloss.NewStyle().Foreground(accentColor),
		user:      c("#0369a1", "#7dd3fc"),
		userText:  lipgloss.NewStyle(),
		assistant: c("#047857", "#34d399"),
		thinking:  lipgloss.NewStyle().Faint(true).Italic(true),
		tool:      c("#b45309", "#fbbf24"),
		warn:      c("#b45309", "#fbbf24"),
		errStyle:  c("#b91c1c", "#f87171"),
		ok:        c("#047857", "#4ade80"),
		muted:     c("#475569", "#94a3b8"),
		faint:     c("#64748b", "#64748b"),
		box: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(borderColor).
			Padding(1, 2),
	}
	return p
}

// ---------------------------------------------------------------------------
// conversation model
// ---------------------------------------------------------------------------

type itemKind int

const (
	itemUser itemKind = iota
	itemAssistant
	itemThinking
	itemTool
	itemNotice
	itemError
)

// toolCard is the rendered state of one tool invocation.
type toolCard struct {
	id       string
	name     string
	args     string
	output   string
	err      error
	duration time.Duration
	running  bool
	started  time.Time
}

// convItem is one block in the conversation transcript.
type convItem struct {
	kind itemKind
	text string
	tool *toolCard
}

// contentWidth is the usable transcript width.
func (m *Model) contentWidth() int {
	w := m.width - 2
	if w < 16 {
		w = 16
	}
	return w
}

// renderContent flattens the transcript into viewport lines.
func (m *Model) renderContent() string {
	var lines []string
	for i, it := range m.items {
		if i > 0 && it.kind == itemUser {
			lines = append(lines, "")
		}
		lines = append(lines, m.itemLines(it)...)
	}
	if len(lines) == 0 {
		lines = append(lines,
			"",
			m.pal.muted.Render("  Ask anything — / help lists commands, Ctrl+O expands tool output."),
		)
	}
	return strings.Join(lines, "\n")
}

func (m *Model) itemLines(it *convItem) []string {
	switch it.kind {
	case itemUser:
		return m.textBlock(it.text, m.pal.user.Render("❯ "), m.pal.userText, 2, len("❯ "))
	case itemAssistant:
		return m.markdownBlock(it.text, m.pal.assistant.Render("▎ "), 2, 2)
	case itemThinking:
		return m.textBlock(it.text, m.pal.thinking.Render("✻ "), m.pal.thinking, 2, 2)
	case itemTool:
		return m.toolLines(it.tool)
	case itemError:
		return m.textBlock(it.text, m.pal.errStyle.Render("✗ "), m.pal.errStyle, 2, 2)
	default:
		return m.textBlock(it.text, m.pal.muted.Render("· "), m.pal.muted, 2, 2)
	}
}

// textBlock wraps text and prefixes the first line with prefix; continuation
// lines are indented to match. width is the total usable width.
func (m *Model) textBlock(text, prefix string, style lipgloss.Style, indent, prefixWidth int) []string {
	if text == "" {
		return nil
	}
	width := m.contentWidth() - indent - prefixWidth
	lines := wrapText(text, width)
	out := make([]string, 0, len(lines))
	for i, ln := range lines {
		lead := strings.Repeat(" ", indent)
		if i == 0 {
			lead += prefix
		} else {
			lead += strings.Repeat(" ", prefixWidth)
		}
		out = append(out, lead+style.Render(ln))
	}
	return out
}

// markdownBlock renders assistant text through the markdown renderer and
// prefixes the first line with prefix; continuation lines keep the matching
// indent. width matches textBlock's usable width.
func (m *Model) markdownBlock(text, prefix string, indent, prefixWidth int) []string {
	if text == "" {
		return nil
	}
	width := m.contentWidth() - indent - prefixWidth
	rendered := RenderMarkdown(text, width, DefaultMarkdownStyles(m.pal))
	lines := strings.Split(rendered, "\n")
	out := make([]string, 0, len(lines))
	pad := strings.Repeat(" ", indent)
	cont := pad + strings.Repeat(" ", prefixWidth)
	for i, ln := range lines {
		if i == 0 {
			out = append(out, pad+prefix+ln)
		} else if ln == "" {
			out = append(out, "")
		} else {
			out = append(out, cont+ln)
		}
	}
	return out
}

func (m *Model) toolLines(tc *toolCard) []string {
	if tc == nil {
		return nil
	}
	status := m.pal.ok.Render("✓")
	switch {
	case tc.running:
		status = m.spin.View()
	case tc.err != nil:
		status = m.pal.errStyle.Render("✗")
	}
	name := m.pal.tool.Bold(true).Render(tc.name)
	args := m.pal.faint.Render(clipLine(tc.args, max(24, m.contentWidth()-len(tc.name)-14)))
	meta := ""
	if tc.running {
		meta = m.pal.faint.Render(" …")
	} else if tc.duration > 0 {
		meta = m.pal.faint.Render(" " + formatDuration(tc.duration))
	}
	lines := []string{"  " + status + " " + name + " " + args + meta}

	if m.expandTools && !tc.running {
		body := strings.TrimRight(tc.output, "\n")
		if tc.err != nil {
			body = "error: " + tc.err.Error()
		}
		if strings.TrimSpace(body) == "" {
			body = "(no output)"
		}
		bodyLines := strings.Split(body, "\n")
		const maxLines = 12
		for i, ln := range bodyLines {
			if i >= maxLines {
				lines = append(lines, "      "+m.pal.faint.Render(fmt.Sprintf("… %d more line(s)", len(bodyLines)-maxLines)))
				break
			}
			lines = append(lines, "      "+m.pal.muted.Render(clipLine(ln, m.contentWidth()-6)))
		}
	}
	return lines
}

// ---------------------------------------------------------------------------
// chrome
// ---------------------------------------------------------------------------

func (m *Model) headerView() string {
	provider, modelName, sid := "—", "—", "—"
	effort := ""
	if runner := m.sess.Runner; runner != nil {
		provider = runner.ProviderName()
		modelName = runner.ModelName()
		if id := runner.SessionID(); id != "" {
			sid = shortID(id)
		}
		if level := strings.ToLower(strings.TrimSpace(runner.ReasoningEffort())); level != "" && level != "off" {
			effort = level
		}
	}
	tokens := m.totalTokens()
	cache := m.cacheHitPercent()
	separator := m.pal.faint.Render(" · ")

	parts := []string{
		m.pal.brand.Render("go-agent"),
		m.pal.accent.Render(provider + "/" + modelName),
		m.pal.faint.Render("sess " + sid),
		m.pal.faint.Render(formatCount(tokens) + " tok"),
		m.pal.faint.Render("cache " + cache),
	}
	if effort != "" {
		parts = append(parts, m.pal.faint.Render("effort "+effort))
	}
	parts = append(parts, m.modeBadge())
	if m.busy {
		parts = append(parts, m.spin.View())
	}
	return " " + strings.Join(parts, separator)
}

func (m *Model) modeBadge() string {
	switch guardMode(m.sess.Opts.Guard) {
	case tools.ApprovalYOLO:
		return m.pal.warn.Bold(true).Render(" YOLO ")
	case tools.ApprovalAskAll:
		return m.pal.accent.Bold(true).Render(" ASK-ALL ")
	case tools.ApprovalAsk:
		return m.pal.ok.Bold(true).Render(" ASK ")
	default:
		return m.pal.muted.Bold(true).Render(" DENY ")
	}
}

// tokenCounts merges the persisted session counters with live usage captured
// during the current turn. Both grow monotonically; the larger figure wins so
// a resumed session and an in-flight turn each display correctly.
func (m *Model) tokenCounts() (input, output, cacheRead int) {
	input, output, cacheRead = m.stats.InputTokens, m.stats.OutputTokens, m.stats.CacheReadTokens
	if live := m.usage.InputTokens + m.usage.OutputTokens; live > input+output {
		input, output, cacheRead = m.usage.InputTokens, m.usage.OutputTokens, m.usage.CacheReadTokens
	}
	return input, output, cacheRead
}

func (m *Model) totalTokens() int {
	input, output, _ := m.tokenCounts()
	return input + output
}

func (m *Model) cacheHitPercent() string {
	input, _, cacheRead := m.tokenCounts()
	if denom := input + cacheRead; denom > 0 {
		return fmt.Sprintf("%.0f%%", 100*float64(cacheRead)/float64(denom))
	}
	if m.hasStats {
		return fmt.Sprintf("%.0f%%", 100*m.stats.CacheHitRate)
	}
	return "—"
}

// slashMatches returns the commands matching the current composer input, or
// nil when the input is not a bare slash token.
func (m *Model) slashMatches() []slashSpec {
	value := strings.TrimSpace(m.input.Value())
	if !strings.HasPrefix(value, "/") || strings.ContainsAny(value, " \t\n") {
		return nil
	}
	prefix := strings.ToLower(value)
	registry := slashRegistry()
	var out []slashSpec
	for _, spec := range registry {
		if strings.HasPrefix("/"+spec.name, prefix) {
			out = append(out, spec)
		}
	}
	return out
}

func (m *Model) hintView() string {
	if matches := m.slashMatches(); len(matches) > 0 {
		parts := make([]string, 0, len(matches))
		for i, spec := range matches {
			label := "/" + spec.name
			if i == 0 {
				parts = append(parts, m.pal.accent.Bold(true).Render(label))
			} else {
				parts = append(parts, m.pal.muted.Render(label))
			}
		}
		return "  " + strings.Join(parts, "  ") + "  " + m.pal.faint.Render("⇥ tab")
	}
	if m.refActive {
		if len(m.refHints) > 0 {
			shown := m.refHints
			if len(shown) > 8 {
				shown = shown[:8]
			}
			parts := make([]string, 0, len(shown))
			for i, cand := range shown {
				label := "@" + cand.Path
				if i == 0 {
					parts = append(parts, m.pal.accent.Bold(true).Render(label))
				} else {
					parts = append(parts, m.pal.muted.Render(label))
				}
			}
			line := "  " + strings.Join(parts, "  ")
			if extra := len(m.refHints) - len(shown); extra > 0 {
				line += "  " + m.pal.faint.Render(fmt.Sprintf("+%d", extra))
			}
			if m.refIdx != nil && m.refIdx.truncated {
				line += "  " + m.pal.faint.Render("(partial)")
			}
			return line + "  " + m.pal.faint.Render("⇥ tab")
		}
		if m.refIndexing {
			return "  " + m.pal.faint.Render("(indexing…)")
		}
	}
	return m.pal.faint.Render("  enter send · shift+enter newline · @ reference files · ctrl+o tool output · esc interrupt · ctrl+c quit")
}

// approvalView renders the blocking approval modal.
func (m *Model) approvalView() string {
	if m.pendingApproval == nil {
		return ""
	}
	req := m.pendingApproval.req
	width := m.width - 8
	if width > 78 {
		width = 78
	}
	if width < 30 {
		width = 30
	}
	lines := []string{
		m.pal.warn.Bold(true).Render("⚠ approval required"),
		"",
		m.pal.faint.Render("command"),
	}
	for _, commandLine := range wrapText(req.Command, width-4) {
		lines = append(lines, "  "+commandLine)
	}
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		lines = append(lines, "", m.pal.warn.Render("risk  "+reason))
	}
	if dir := strings.TrimSpace(req.WorkingDir); dir != "" {
		lines = append(lines, "", m.pal.faint.Render("dir   ")+dir)
	}
	lines = append(lines, "",
		m.pal.ok.Render("y")+m.pal.muted.Render(" allow once   ")+
			m.pal.accent.Render("a")+m.pal.muted.Render(" allow session   ")+
			m.pal.errStyle.Render("n / esc")+m.pal.muted.Render(" deny"))

	return m.pal.box.Width(width).Render(strings.Join(lines, "\n"))
}

// ---------------------------------------------------------------------------
// text helpers
// ---------------------------------------------------------------------------

// wrapText word-wraps s to width display columns, preserving explicit
// newlines. Styling must be applied by the caller after wrapping.
func wrapText(s string, width int) []string {
	if width < 8 {
		width = 8
	}
	var out []string
	for _, raw := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if lipgloss.Width(raw) <= width {
			out = append(out, raw)
			continue
		}
		words := strings.Fields(raw)
		if len(words) == 0 {
			out = append(out, "")
			continue
		}
		line := ""
		for _, word := range words {
			candidate := word
			if line != "" {
				candidate = line + " " + word
			}
			if lipgloss.Width(candidate) <= width {
				line = candidate
				continue
			}
			if line != "" {
				out = append(out, line)
			}
			line = word
		}
		if line != "" {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		out = append(out, "")
	}
	return out
}
