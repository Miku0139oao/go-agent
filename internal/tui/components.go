package tui

import (
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/toolfmt"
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

	// Chrome for the block layout: the user band, its rounded edge, the
	// composer border, timestamps and the footer key hints.
	bandBg    color.Color
	menuSelBg color.Color
	band      lipgloss.Style
	bandEdge  lipgloss.Style
	border    lipgloss.Style
	ts        lipgloss.Style
	key       lipgloss.Style
	label     lipgloss.Style
}

func newPalette(hasDark bool) *palette {
	lightDark := lipgloss.LightDark(hasDark)
	c := func(light, dark string) lipgloss.Style {
		return lipgloss.NewStyle().Foreground(lightDark(lipgloss.Color(light), lipgloss.Color(dark)))
	}
	accentColor := lightDark(lipgloss.Color("#0e7490"), lipgloss.Color("#22d3ee"))
	borderColor := lightDark(lipgloss.Color("#c3ccd8"), lipgloss.Color("#3d4350"))
	bandColor := lightDark(lipgloss.Color("#e9eef5"), lipgloss.Color("#1b1e25"))
	menuSelColor := lightDark(lipgloss.Color("#d5deea"), lipgloss.Color("#2a3040"))

	p := &palette{
		dark:      hasDark,
		brand:     lipgloss.NewStyle().Bold(true).Foreground(lightDark(lipgloss.Color("#0f172a"), lipgloss.Color("#f8fafc"))),
		accent:    lipgloss.NewStyle().Foreground(accentColor),
		user:      c("#0369a1", "#7dd3fc"),
		userText:  lipgloss.NewStyle().Bold(true),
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

		bandBg:    bandColor,
		menuSelBg: menuSelColor,
		band:      lipgloss.NewStyle().Background(bandColor),
		bandEdge:  lipgloss.NewStyle().Foreground(bandColor),
		border:    lipgloss.NewStyle().Foreground(borderColor),
		ts:        lipgloss.NewStyle().Faint(true),
		key:       lipgloss.NewStyle().Bold(true),
		label:     c("#475569", "#94a3b8"),
	}
	return p
}

// ---------------------------------------------------------------------------
// conversation model
// ---------------------------------------------------------------------------

type blockKind int

const (
	blockUser blockKind = iota
	blockAssistant
	blockThinking
	blockTool
	blockNotice
	blockError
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

	// summary/kind/fields are computed once at EventToolStart so rendering
	// never re-parses large argument payloads.
	summary string
	kind    toolfmt.Kind
	fields  []toolfmt.Field
	// status is the terminal state; zero value OK matches old cards.
	status toolfmt.Status
	// liveElapsed is the coarse elapsed bucket shown while running. The
	// spinner tick updates it and only re-renders when the bucket changes.
	liveElapsed string
}

// block is one addressable entry in the transcript. Blocks are the unit of
// selection, folding, copying and fullscreen viewing.
type block struct {
	id       int
	kind     blockKind
	text     string
	tool     *toolCard
	at       time.Time
	duration time.Duration
	started  time.Time
	active   bool
	folded   bool

	// rev/cache implement the per-block render cache: rev is bumped on every
	// mutation, and the rendered lines are reused until rev or width changes.
	rev        int
	cache      []string
	cacheRev   int
	cacheWidth int
	cacheValid bool
}

// touch marks the block as changed so the next render bypasses its cache.
func (b *block) touch() {
	b.rev++
	b.cacheValid = false
}

// contentWidth is the usable transcript width, leaving a two-column gutter
// for the selection marker.
func (m *Model) contentWidth() int {
	w := m.width - 2
	if w < 16 {
		w = 16
	}
	return w
}

// gutter is the two-column left margin shared by every transcript line. When
// the scrollback is focused, the selected block gets a bright bar.
func (m *Model) gutter(selected bool) string {
	if selected {
		return m.pal.accent.Bold(true).Render("▌") + " "
	}
	return "  "
}

// renderContent flattens the transcript into viewport lines and records each
// block's line span for mouse hit testing. While a block is fullscreen the
// viewport shows only that block.
func (m *Model) renderContent() string {
	if m.fullscreen && m.selected >= 0 && m.selected < len(m.items) {
		return strings.Join(fitLines(m.fullscreenLines(), m.contentWidth()), "\n")
	}
	m.blockTops = m.blockTops[:0]
	m.blockHeights = m.blockHeights[:0]
	var lines []string
	for i, b := range m.items {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		m.blockTops = append(m.blockTops, len(lines))
		bl := m.renderedBlockLines(b)
		selected := m.focus == focusScrollback && i == m.selected
		for _, ln := range bl {
			if ln == "" {
				lines = append(lines, "")
				continue
			}
			lines = append(lines, m.gutter(selected)+ln)
		}
		m.blockHeights = append(m.blockHeights, len(bl))
	}
	if len(m.items) == 0 {
		lines = []string{
			"",
			"  " + m.pal.muted.Render("Ask anything — /help lists commands, Shift+Tab cycles approval mode."),
		}
	}
	return strings.Join(lines, "\n")
}

// renderedBlockLines returns the cached, width-fitted lines for one block.
// Only blocks whose revision or width changed are re-rendered.
func (m *Model) renderedBlockLines(b *block) []string {
	width := m.contentWidth()
	if b.cacheValid && b.cacheRev == b.rev && b.cacheWidth == width {
		return b.cache
	}
	lines := fitLines(m.blockLines(b), width)
	b.cache = lines
	b.cacheRev = b.rev
	b.cacheWidth = width
	b.cacheValid = true
	return lines
}

func (m *Model) blockLines(b *block) []string {
	switch b.kind {
	case blockUser:
		return m.userBlockLines(b)
	case blockAssistant:
		return m.assistantBlockLines(b)
	case blockThinking:
		return m.thinkingBlockLines(b)
	case blockTool:
		return m.toolBlockLines(b)
	case blockError:
		return m.noticeBlockLines(b)
	default:
		return m.noticeBlockLines(b)
	}
}

// userBlockLines renders the prompt as a filled, rounded band with the time
// on the right of its first line. Each line is exactly contentWidth wide.
func (m *Model) userBlockLines(b *block) []string {
	width := m.contentWidth()
	if width < 16 {
		width = 16
	}
	textArea := width - 2 // one padding column on each side
	stamp := b.at.Format("3:04 PM")
	stampW := ansi.StringWidth(stamp)
	prompt := "❯ "
	promptW := ansi.StringWidth(prompt)
	body := strings.TrimRight(b.text, "\n")

	firstWidth := textArea - promptW - stampW - 2
	if firstWidth < 12 {
		firstWidth = 12
	}
	restWidth := textArea - promptW
	if restWidth < 12 {
		restWidth = 12
	}
	wrapped := wrapRagged(body, firstWidth, restWidth)

	glyph := m.pal.user.Bold(true).Background(m.pal.bandBg)
	textStyle := m.pal.userText.Background(m.pal.bandBg)
	tsStyle := m.pal.ts.Background(m.pal.bandBg)

	lines := []string{m.pal.bandEdge.Render("╭" + strings.Repeat("─", width-2) + "╮")}
	for i, ln := range wrapped {
		textLen := ansi.StringWidth(ln)
		used := 1 + promptW + textLen
		var content string
		if i == 0 {
			gap := textArea - promptW - textLen - stampW
			if gap < 1 {
				gap = 1
			}
			content = glyph.Render(prompt) + textStyle.Render(ln) +
				m.pal.band.Render(strings.Repeat(" ", gap)) + tsStyle.Render(stamp)
			used += gap + stampW
		} else {
			content = glyph.Render(strings.Repeat(" ", promptW)) + textStyle.Render(ln)
		}
		pad := width - used
		if pad < 0 {
			pad = 0
		}
		lines = append(lines, m.pal.band.Render(" ")+content+m.pal.band.Render(strings.Repeat(" ", pad)))
	}
	lines = append(lines, m.pal.bandEdge.Render("╰"+strings.Repeat("─", width-2)+"╯"))
	return lines
}

// assistantBlockLines renders markdown with the response time at the right of
// the first line. A streaming block ends with a caret.
func (m *Model) assistantBlockLines(b *block) []string {
	width := m.contentWidth()
	rendered := RenderMarkdown(b.text, width, DefaultMarkdownStyles(m.pal))
	lines := strings.Split(rendered, "\n")
	if len(lines) == 0 || (len(lines) == 1 && lines[0] == "") {
		return nil
	}
	if b.folded {
		head := lines[0]
		return []string{m.pal.faint.Render("▸ ") + head + m.pal.faint.Render(fmt.Sprintf("  … %d line(s)", len(lines)))}
	}
	stamp := b.at.Format("3:04 PM")
	if !b.at.IsZero() {
		w := ansi.StringWidth(lines[0])
		if w+2+len(stamp) <= width {
			lines[0] += strings.Repeat(" ", width-w-len(stamp)) + m.pal.ts.Render(stamp)
		} else {
			lines = append([]string{strings.Repeat(" ", width-len(stamp)) + m.pal.ts.Render(stamp)}, lines...)
		}
	}
	if b.active && len(lines) > 0 {
		lines[len(lines)-1] += m.pal.accent.Render("▍")
	}
	return lines
}

// thinkingBlockLines renders thinking as a one-line summary once complete;
// while streaming the text stays visible. Folding hides the body.
func (m *Model) thinkingBlockLines(b *block) []string {
	width := m.contentWidth()
	var head string
	switch {
	case b.active:
		head = m.pal.faint.Render("✻ Thinking…")
	case b.duration > 0:
		head = m.pal.faint.Render("✦ Thought for " + thoughtDuration(b.duration))
	default:
		head = m.pal.faint.Render("✦ Thought")
	}
	if !b.active {
		marker := ""
		if !b.folded {
			marker = "▾ "
		}
		head = m.pal.faint.Render(marker) + head
	}
	if b.folded || strings.TrimSpace(b.text) == "" {
		return []string{head}
	}
	body := wrapText(strings.TrimRight(b.text, "\n"), width-2)
	lines := []string{head}
	for _, ln := range body {
		if ln == "" {
			lines = append(lines, "")
			continue
		}
		lines = append(lines, "  "+m.pal.thinking.Render(ln))
	}
	return lines
}

func thoughtDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return formatDuration(d)
}

// toolBlockLines renders the one-line tool card and, when expanded, the
// argument fields and captured output. A collapsed card is always exactly one
// line: the meta is never truncated, the summary yields space first, then the
// name, and at the narrowest width the row degrades to glyph + meta.
func (m *Model) toolBlockLines(b *block) []string {
	tc := b.tool
	if tc == nil {
		return nil
	}
	header := m.toolHeaderLine(b, m.contentWidth())
	if b.folded {
		return []string{header}
	}
	return append([]string{header}, m.toolBodyLines(b)...)
}

// toolHeaderLine renders the card row shared by the collapsed, expanded and
// fullscreen views.
func (m *Model) toolHeaderLine(b *block, width int) string {
	tc := b.tool
	if tc == nil || width <= 0 {
		return ""
	}
	marker := ""
	if !b.folded {
		marker = "▾ "
	}
	glyphStyle := m.pal.faint
	glyph := "◌"
	switch {
	case tc.running:
	case tc.status == toolfmt.Failed:
		glyph, glyphStyle = "✗", m.pal.errStyle
	case tc.status == toolfmt.Cancelled:
		glyph, glyphStyle = "⊘", m.pal.muted
	default:
		glyph, glyphStyle = "✓", m.pal.ok
	}
	prefixW := ansi.StringWidth(marker) + 2 // marker + glyph + space

	meta := ""
	switch {
	case tc.running:
		if tc.liveElapsed != "" {
			meta = "· " + tc.liveElapsed
		}
	case tc.duration > 0:
		meta = "· " + toolfmt.Duration(tc.duration)
	case tc.liveElapsed != "":
		meta = "· " + tc.liveElapsed
	}
	metaW := ansi.StringWidth(meta)
	if meta != "" {
		metaW++ // at least one gap cell before the meta
	}

	renderPrefix := func() string {
		return m.pal.faint.Render(marker) + glyphStyle.Render(glyph) + " "
	}
	statusRow := func() string {
		left := marker + glyph
		leftW := ansi.StringWidth(left)
		if meta == "" || leftW+metaW > width {
			return renderPrefix()
		}
		return m.pal.faint.Render(marker) + glyphStyle.Render(glyph) +
			strings.Repeat(" ", width-leftW-metaW+1) + m.pal.faint.Render(meta)
	}

	// Reserve the meta first; the name and summary share what remains.
	leftBudget := width - metaW
	if leftBudget <= prefixW {
		return statusRow()
	}
	name := toolfmt.Sanitize(tc.name)
	summary := tc.summary
	nameBudget := leftBudget - prefixW
	if nameBudget < 1 {
		return statusRow()
	}
	if ansi.StringWidth(name) > nameBudget {
		// The name only truncates after the summary has yielded entirely.
		name = ansi.Truncate(name, nameBudget, "…")
		summary = ""
	}
	nameW := ansi.StringWidth(name)

	if summary != "" {
		summaryBudget := leftBudget - prefixW - nameW - 1
		if summaryBudget >= 4 {
			summary = toolfmt.Fit(summary, summaryBudget, tc.kind)
		} else {
			summary = ""
		}
	}

	var bld strings.Builder
	bld.WriteString(renderPrefix())
	bld.WriteString(m.pal.tool.Bold(true).Render(name))
	used := prefixW + nameW
	if summary != "" {
		bld.WriteString(" ")
		bld.WriteString(m.pal.muted.Render(summary))
		used += 1 + ansi.StringWidth(summary)
	}
	if meta != "" {
		gap := width - used - ansi.StringWidth(meta)
		if gap < 1 {
			gap = 1
		}
		bld.WriteString(strings.Repeat(" ", gap))
		bld.WriteString(m.pal.faint.Render(meta))
	}
	return bld.String()
}

// toolBodyLines renders the expanded argument fields and the captured output.
func (m *Model) toolBodyLines(b *block) []string {
	tc := b.tool
	width := m.contentWidth()
	inner := width - 4
	if inner < 8 {
		inner = 8
	}
	labelW := 0
	for _, f := range tc.fields {
		if w := ansi.StringWidth(f.Label); w > labelW {
			labelW = w
		}
	}
	if labelW > 12 {
		labelW = 12
	}
	if limit := inner - 2 - 8; labelW > limit {
		labelW = limit
	}
	if labelW < 0 {
		labelW = 0
	}

	var lines []string
	addRows := func(label, value string, kind toolfmt.Kind) {
		labelText := ansi.Truncate(label, labelW, "…")
		labelText += strings.Repeat(" ", max(0, labelW-ansi.StringWidth(labelText)))
		valBudget := inner - labelW - 2
		if valBudget < 8 {
			valBudget = 8
		}
		lines = append(lines, "    "+m.pal.faint.Render(labelText)+"  "+
			m.pal.muted.Render(toolfmt.Fit(value, valBudget, kind)))
	}
	for _, f := range tc.fields {
		if f.Label == "raw" {
			addRows("raw", "", toolfmt.Text)
			for _, ln := range outputLines(f.Content, f.Value, inner) {
				lines = append(lines, "    "+m.pal.muted.Render(ln))
			}
			continue
		}
		addRows(f.Label, f.Value, f.Kind)
	}
	// A cancelled call returns both an error and its own "status: canceled"
	// line; the status is authoritative, so the redundant error row is
	// suppressed and the cancelled grammar stays the same everywhere.
	if tc.err != nil && tc.status != toolfmt.Cancelled {
		msg := toolfmt.Fit(toolfmt.Sanitize(tc.err.Error()), max(8, inner-7), toolfmt.Text)
		lines = append(lines, "    "+m.pal.errStyle.Render("error")+": "+m.pal.errStyle.Render(msg))
	}
	if tc.status == toolfmt.Cancelled && strings.TrimSpace(tc.output) == "" {
		lines = append(lines, "    "+m.pal.faint.Render("cancelled"))
		return lines
	}
	out := toolfmt.SanitizeBlock(strings.TrimRight(tc.output, "\n"))
	if strings.TrimSpace(out) == "" {
		if tc.err == nil {
			lines = append(lines, "    "+m.pal.faint.Render("(no output)"))
		}
		return lines
	}
	for _, ln := range outputLines(out, "", inner) {
		lines = append(lines, "    "+m.pal.muted.Render(ln))
	}
	return lines
}

// outputLines splits s into display rows of at most inner cells: up to 15
// logical lines are shown whole, longer output keeps the first 9 and last 6
// with a marker between them. A lone '\r' counts as a line break.
func outputLines(s, fallback string, inner int) []string {
	if strings.TrimSpace(s) == "" {
		s = fallback
	}
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	norm = strings.TrimRight(norm, "\n")
	if norm == "" {
		return nil
	}
	raw := strings.Split(norm, "\n")
	for i, ln := range raw {
		raw[i] = toolfmt.Fit(toolfmt.Sanitize(ln), inner, toolfmt.Text)
	}
	const showAll, headN, tailN = 15, 9, 6
	if len(raw) <= showAll {
		return raw
	}
	out := make([]string, 0, headN+tailN+1)
	out = append(out, raw[:headN]...)
	out = append(out, fmt.Sprintf("… +%d lines", len(raw)-headN-tailN))
	out = append(out, raw[len(raw)-tailN:]...)
	return out
}

// noticeBlockLines renders system notices and errors.
func (m *Model) noticeBlockLines(b *block) []string {
	style := m.pal.muted
	glyph := "· "
	if b.kind == blockError {
		style = m.pal.errStyle
		glyph = "✗ "
	}
	width := max(8, m.contentWidth()-2)
	wrapped := wrapText(strings.TrimRight(b.text, "\n"), width)
	lines := make([]string, 0, len(wrapped))
	for i, ln := range wrapped {
		if i == 0 {
			lines = append(lines, style.Render(glyph)+style.Render(ln))
		} else if ln == "" {
			lines = append(lines, "")
		} else {
			lines = append(lines, "  "+style.Render(ln))
		}
	}
	return lines
}

// fullscreenLines renders the selected block alone, at full width.
func (m *Model) fullscreenLines() []string {
	b := m.items[m.selected]
	width := m.contentWidth()
	var body []string
	header := m.blockLabel(b)
	switch b.kind {
	case blockAssistant:
		if m.raw {
			body = wrapText(strings.TrimRight(b.text, "\n"), width)
		} else {
			body = strings.Split(RenderMarkdown(b.text, width, DefaultMarkdownStyles(m.pal)), "\n")
		}
	case blockThinking:
		body = wrapText(strings.TrimRight(b.text, "\n"), width)
	case blockTool:
		if b.tool != nil {
			body = m.toolFullLines(b)
		}
	case blockUser, blockNotice, blockError:
		body = wrapText(strings.TrimRight(b.text, "\n"), width)
	}
	lines := []string{m.pal.faint.Render(header)}
	lines = append(lines, "")
	lines = append(lines, body...)
	// Raw mode is a text view; tool blocks always show their full output.
	if m.raw && b.kind != blockTool {
		lines = append(lines, "", m.pal.faint.Render("(raw)"))
	}
	return lines
}

func (m *Model) toolFullLines(b *block) []string {
	tc := b.tool
	if tc == nil {
		return nil
	}
	width := m.contentWidth()
	lines := []string{m.toolHeaderLine(b, width), ""}
	labelW := 0
	for _, f := range tc.fields {
		if w := ansi.StringWidth(f.Label); w > labelW {
			labelW = w
		}
	}
	if labelW > 16 {
		labelW = 16
	}
	for _, f := range tc.fields {
		labelText := ansi.Truncate(f.Label, labelW, "…")
		labelText += strings.Repeat(" ", max(0, labelW-ansi.StringWidth(labelText)))
		if !f.Blob {
			valBudget := width - 4 - labelW - 2
			if valBudget < 8 {
				valBudget = 8
			}
			lines = append(lines, "    "+m.pal.faint.Render(labelText)+"  "+
				m.pal.muted.Render(toolfmt.Fit(f.Value, valBudget, f.Kind)))
			continue
		}
		lines = append(lines, "    "+m.pal.faint.Render(labelText)+"  "+m.pal.faint.Render(f.Value))
		for _, ln := range headTailLines(toolfmt.SanitizeBlock(f.Content), 24<<10, 8<<10) {
			lines = append(lines, "    "+m.pal.muted.Render(toolfmt.Fit(ln, max(8, width-4), toolfmt.Text)))
		}
	}
	if tc.err != nil && tc.status != toolfmt.Cancelled {
		errText := toolfmt.Fit(toolfmt.Sanitize(tc.err.Error()), max(8, width-11), toolfmt.Text)
		lines = append(lines, "    "+m.pal.errStyle.Render("error")+": "+m.pal.errStyle.Render(errText))
	}
	if tc.status == toolfmt.Cancelled && strings.TrimSpace(tc.output) == "" {
		lines = append(lines, "", "    "+m.pal.faint.Render("cancelled"))
		return lines
	}
	out := toolfmt.SanitizeBlock(strings.TrimRight(tc.output, "\n"))
	if strings.TrimSpace(out) != "" {
		lines = append(lines, "")
		for _, ln := range headTailLines(out, 24<<10, 8<<10) {
			lines = append(lines, m.pal.muted.Render(toolfmt.Fit(ln, width, toolfmt.Text)))
		}
	}
	return lines
}

// headTailLines splits s into lines, keeping head bytes from the start and tail
// bytes from the end when the value exceeds both budgets (a 2 MB file content
// must not be laid out in the fullscreen view).
func headTailLines(s string, headBytes, tailBytes int) []string {
	if len(s) > headBytes+tailBytes {
		for headBytes > 0 && headBytes < len(s) && !utf8.RuneStart(s[headBytes]) {
			headBytes--
		}
		tail := s[len(s)-tailBytes:]
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
		omitted := len(s) - headBytes - len(tail)
		s = s[:headBytes] + fmt.Sprintf("\n… (%d bytes truncated) …\n", omitted) + tail
	}
	return strings.Split(strings.TrimRight(s, "\n"), "\n")
}

func (m *Model) blockLabel(b *block) string {
	switch b.kind {
	case blockUser:
		return "user · " + b.at.Format("3:04 PM")
	case blockAssistant:
		return "assistant · " + b.at.Format("3:04 PM")
	case blockThinking:
		if b.duration > 0 {
			return "thinking · " + thoughtDuration(b.duration)
		}
		return "thinking"
	case blockTool:
		if b.tool != nil {
			return "tool · " + b.tool.name
		}
		return "tool"
	case blockError:
		return "error"
	default:
		return "system"
	}
}

// selectedText is the copy payload for the selected block.
func (m *Model) selectedText() string {
	if m.selected < 0 || m.selected >= len(m.items) {
		return ""
	}
	b := m.items[m.selected]
	if b.kind == blockTool && b.tool != nil {
		var sb strings.Builder
		sb.WriteString(b.tool.name)
		if strings.TrimSpace(b.tool.args) != "" {
			sb.WriteString(" ")
			sb.WriteString(strings.TrimSpace(b.tool.args))
		}
		if b.tool.err != nil {
			sb.WriteString("\nerror: ")
			sb.WriteString(b.tool.err.Error())
		}
		if out := strings.TrimRight(b.tool.output, "\n"); out != "" {
			sb.WriteString("\n")
			sb.WriteString(out)
		}
		return sb.String()
	}
	return b.text
}

// ---------------------------------------------------------------------------
// chrome
// ---------------------------------------------------------------------------

// headerView is the top bar: the workspace path on the left, context usage on
// the right.
func (m *Model) headerView() string {
	left := " " + m.pal.muted.Render(abbreviatePath(m.workDir()))
	used := shortTokens(m.contextTokens)
	window := shortTokens(m.contextWindow())
	right := m.pal.brand.Render(used) + m.pal.faint.Render(" / "+window) + " "
	gap := m.width - ansi.StringWidth(left) - ansi.StringWidth(right)
	if gap < 1 {
		gap = 1
	}
	return clipAnsi(left+strings.Repeat(" ", gap)+right, m.width)
}

func (m *Model) contextWindow() int {
	// RefreshStats caches the per-model window; View must not call runner
	// methods (the turn holds the runner mutex).
	if m.windowTokens > 0 {
		return m.windowTokens
	}
	if m.sess != nil && m.sess.Opts.Config != nil && m.sess.Opts.Config.ContextWindow > 0 {
		return m.sess.Opts.Config.ContextWindow
	}
	return config.DefaultContextWindow
}

// statusView is the one-line turn status (or a transient toast) above the
// composer.
func (m *Model) statusView() string {
	if m.toast != "" && !m.busy {
		return clipAnsi(" "+m.pal.ok.Render(m.toast), m.width)
	}
	if !m.busy {
		return ""
	}
	label := "Responding"
	switch m.phase {
	case phaseThinking:
		label = "Thinking"
	case phaseTool:
		if m.phaseTool != "" {
			label = "Running " + m.phaseTool
		}
	}
	elapsed := time.Since(m.phaseStart)
	if elapsed < 0 {
		elapsed = 0
	}
	left := " " + m.spin.View() + m.pal.muted.Render(" "+label+"… ") + m.pal.faint.Render(formatElapsed(elapsed))
	right := m.pal.faint.Render(formatElapsed(time.Since(m.turnStart)) + " · ")
	if m.turnTokens > 0 {
		right += m.pal.faint.Render(shortTokens(m.turnTokens) + " ")
	}
	right += m.pal.accent.Render("[stop]") + " "
	gap := m.width - ansi.StringWidth(left) - ansi.StringWidth(right)
	if gap < 1 {
		gap = 1
	}
	return clipAnsi(left+strings.Repeat(" ", gap)+right, m.width)
}

// jumpView is the centered jump-to-latest arrow shown while scrolled up or
// while a turn streams.
func (m *Model) jumpView() string {
	if m.follow && !m.busy {
		return ""
	}
	if m.fullscreen && m.viewport.AtBottom() {
		return ""
	}
	pad := (m.width - 1) / 2
	if pad < 0 {
		pad = 0
	}
	return strings.Repeat(" ", pad) + m.pal.faint.Render("▼")
}

// slashMatches returns the commands matching the current composer input, or
// nil when the input is not a bare slash token. Matching is fuzzy: prefix
// matches rank first, then subsequence matches (/stus → /status), like the
// reference's nucleo matcher. A trailing space ends the token, so a completed
// command stops matching. Installed skills follow the builtins, each group
// ranked on its own, so a builtin always outranks a skill.
func (m *Model) slashMatches() []slashSpec {
	value := m.input.Value()
	if !strings.HasPrefix(value, "/") || strings.ContainsAny(value, " \t\n") {
		return nil
	}
	query := strings.ToLower(strings.TrimPrefix(value, "/"))
	rank := func(specs []slashSpec) []slashSpec {
		type hit struct {
			spec  slashSpec
			score int
		}
		var hits []hit
		for _, spec := range specs {
			if score, ok := fuzzyScore(strings.ToLower(spec.name), query); ok {
				hits = append(hits, hit{spec: spec, score: score})
			}
		}
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].score != hits[j].score {
				return hits[i].score > hits[j].score
			}
			return hits[i].spec.name < hits[j].spec.name
		})
		out := make([]slashSpec, 0, len(hits))
		for _, h := range hits {
			out = append(out, h.spec)
		}
		return out
	}
	out := rank(slashRegistry())
	return append(out, rank(skillSpecs(m.skillCommandList()))...)
}

// composerStatus is the model/effort/approval text embedded in the bottom
// border of the composer.
func (m *Model) composerStatus() string {
	model := "no session"
	if m.sess.Runner != nil {
		// Never call runner methods here: View runs while a turn holds the
		// runner mutex, and any call would freeze the UI until the turn ends.
		model = m.modelLabel
		if model == "" {
			model = "…"
		}
	}
	mode := composerModeLabel(guardMode(m.sess.Opts.Guard))
	return " " + m.pal.muted.Render(model) + m.pal.faint.Render(" · ") + m.pal.muted.Render(mode) + " "
}

// composerView draws the boxed input with the status embedded in its bottom
// border. Pending clipboard images show as a chip in the top border.
func (m *Model) composerView() []string {
	width := max(24, m.width)
	inner := width - 2
	b := m.pal.border
	top := b.Render("╭" + strings.Repeat("─", inner) + "╮")
	if n := len(m.pendingImages); n > 0 {
		label := fmt.Sprintf(" %d image", n)
		if n != 1 {
			label += "s"
		}
		label += " · alt+x clear "
		if w := ansi.StringWidth(label); w <= inner-2 {
			top = b.Render("╭──") + m.pal.accent.Render(label) +
				b.Render(strings.Repeat("─", inner-2-w)+"╮")
		}
	}
	lines := []string{top}
	body := m.input.View()
	for _, ln := range strings.Split(body, "\n") {
		lines = append(lines, b.Render("│")+" "+padRight(ln, width-4)+" "+b.Render("│"))
	}
	status := m.composerStatus()
	if sw := ansi.StringWidth(status); sw > inner-8 {
		status = ansi.Truncate(status, inner-8, "…")
	}
	balance := inner - ansi.StringWidth(status)
	if balance < 1 {
		balance = 1
	}
	lines = append(lines, b.Render("╰"+strings.Repeat("─", balance))+status+b.Render("╯"))
	return lines
}

type keyHint struct{ key, label string }

// footerView renders the context-sensitive key hints, dropping the
// lowest-priority hints when the terminal is too narrow.
func (m *Model) footerView() string {
	hints := m.footerHints()
	render := func(h []keyHint) string {
		parts := make([]string, 0, len(h))
		for _, kh := range h {
			parts = append(parts, m.pal.key.Render(kh.key)+m.pal.faint.Render(":")+m.pal.label.Render(kh.label))
		}
		return clipAnsi(" "+strings.Join(parts, m.pal.faint.Render("  │  ")), m.width)
	}
	line := render(hints)
	for len(hints) > 1 && ansi.StringWidth(line) > m.width {
		hints = hints[:len(hints)-1]
		line = render(hints)
	}
	return line
}

func (m *Model) footerHints() []keyHint {
	switch {
	case m.showKeys:
		return []keyHint{{"Esc", "close"}}
	case m.pendingApproval != nil:
		return []keyHint{{"y", "allow once"}, {"a", "allow session"}, {"Y", "always approve"}, {"n", "deny"}}
	case m.fullscreen:
		return []keyHint{{"j/k", "scroll"}, {"y", "copy"}, {"r", "raw"}, {"Tab", "prompt"}, {"Esc", "close"}}
	case m.focus == focusScrollback:
		return []keyHint{
			{"j/k", "select"}, {"Enter", "fold"}, {"y", "copy"},
			{"f", "fullscreen"}, {"r", "raw"}, {"Tab", "prompt"},
		}
	case m.menu != nil:
		// Completion is open: completing is the primary action even while a
		// turn runs (the composer stays usable for steering).
		hints := []keyHint{{"↑/↓", "navigate"}, {"Enter", "select"}, {"Tab", "complete"}, {"Esc", "close"}}
		if m.menu.kind == menuModel {
			hints[2] = keyHint{"Ctrl+N", "next"}
		}
		return hints
	case m.busy:
		return []keyHint{
			{"Enter", "redirect"}, {"Esc", "interrupt"}, {"Tab", "scrollback"},
			{"Shift+Tab", "mode"}, {"Ctrl+.", "shortcuts"}, {"Ctrl+O", "tools"},
		}
	case strings.TrimSpace(m.input.Value()) == "" && len(m.pendingImages) == 0:
		// Idle empty composer: advertise the entry points rather than keys
		// that have nothing to act on.
		return []keyHint{
			{"Enter", "send"}, {"↑/↓", "history"}, {"/", "commands"}, {"@", "files"},
			{"Shift+Tab", "mode"}, {"Ctrl+.", "shortcuts"},
		}
	default:
		return []keyHint{
			{"Enter", "send"}, {"Shift+Enter", "newline"}, {"Tab", "scrollback"},
			{"Shift+Tab", "mode"}, {"Ctrl+.", "shortcuts"}, {"Ctrl+O", "tools"},
		}
	}
}

// approvalView renders the blocking approval card.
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
	if detail := strings.TrimSpace(req.Detail); detail != "" {
		// The full script behind the summary. The card cannot scroll, so cap
		// the rendered rows and say how many were left out.
		lines = append(lines, "", m.pal.faint.Render("detail"))
		var detailLines []string
		for _, sourceLine := range strings.Split(detail, "\n") {
			if sourceLine == "" {
				detailLines = append(detailLines, "")
				continue
			}
			detailLines = append(detailLines, wrapText(sourceLine, width-4)...)
		}
		const maxDetailLines = 14
		extra := 0
		if len(detailLines) > maxDetailLines {
			extra = len(detailLines) - maxDetailLines
			detailLines = detailLines[:maxDetailLines]
		}
		for _, detailLine := range detailLines {
			lines = append(lines, "  "+detailLine)
		}
		if extra > 0 {
			lines = append(lines, "  "+m.pal.faint.Render(fmt.Sprintf("… (+%d lines)", extra)))
		}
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
			m.pal.errStyle.Render("n / esc")+m.pal.muted.Render(" deny"),
		m.pal.warn.Render("Y")+m.pal.muted.Render(" always approve (yolo — no more prompts)"))
	return m.pal.box.Width(width).Render(strings.Join(lines, "\n"))
}

// shortcutsView is the Ctrl+. cheatsheet.
func (m *Model) shortcutsView() string {
	heading := m.pal.brand.Bold(true).Render("keyboard shortcuts")
	rows := [][2]string{
		{"", ""},
		{"prompt", ""},
		{"Enter", "send the prompt"},
		{"Shift+Enter", "insert a newline"},
		{"Tab", "complete, or focus the scrollback"},
		{"Shift+Tab", "cycle approval mode"},
		{"Alt+V", "attach a clipboard image"},
		{"Alt+X", "clear pending attachments"},
		{"Ctrl+O", "expand or collapse tool output"},
		{"Esc", "stop the running turn"},
		{"Ctrl+C", "quit (twice)"},
		{"", ""},
		{"scrollback", ""},
		{"j / k", "move the selection"},
		{"Enter", "fold or unfold the block"},
		{"y", "copy the block"},
		{"f", "open the block fullscreen"},
		{"r", "view the raw text"},
		{"g / G", "first / last block"},
		{"Tab / Esc", "back to the prompt"},
		{"", ""},
		{"Ctrl+.", "close this cheatsheet"},
	}
	var lines []string
	lines = append(lines, heading, "")
	for _, row := range rows {
		switch {
		case row[0] == "" && row[1] == "":
			lines = append(lines, "")
		case row[1] == "":
			lines = append(lines, m.pal.accent.Bold(true).Render(row[0]))
		default:
			lines = append(lines, "  "+m.pal.key.Render(fmt.Sprintf("%-14s", row[0]))+m.pal.label.Render(row[1]))
		}
	}
	return m.pal.box.Render(strings.Join(lines, "\n"))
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
		if ansi.StringWidth(raw) <= width {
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
			if ansi.StringWidth(candidate) <= width {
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

// wrapRagged wraps text with a different width for the first line and the
// remaining (continuation) lines. Explicit newlines reset to the
// continuation width.
func wrapRagged(s string, first, rest int) []string {
	if rest < 8 {
		rest = 8
	}
	if first < 8 {
		first = 8
	}
	var out []string
	for _, para := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		limit := first
		if len(out) > 0 {
			limit = rest
		}
		words := strings.Fields(para)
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
			if ansi.StringWidth(candidate) <= limit || line == "" {
				if line == "" && ansi.StringWidth(candidate) > limit {
					// Keep an overlong unbroken word intact; it is clipped later.
					line = candidate
					continue
				}
				line = candidate
				continue
			}
			out = append(out, line)
			line = word
			limit = rest
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		out = append(out, "")
	}
	return out
}

// fitLines hard-wraps every line to width so the viewport stays line-addressable
// and the block line spans used for hit testing remain exact.
func fitLines(lines []string, width int) []string {
	if width < 8 {
		width = 8
	}
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		w := ansi.StringWidth(ln)
		if w <= width {
			out = append(out, ln)
			continue
		}
		for start := 0; start < w; start += width {
			out = append(out, ansi.Cut(ln, start, start+width))
		}
	}
	return out
}

// padRight pads s with spaces to width display columns, truncating when too
// long.
func padRight(s string, width int) string {
	if width <= 0 {
		return ""
	}
	w := ansi.StringWidth(s)
	if w > width {
		return ansi.Truncate(s, width, "…")
	}
	return s + strings.Repeat(" ", width-w)
}

func clipAnsi(s string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(s, width, "")
}

// abbreviatePath shortens the home directory to ~ and uses forward slashes.
func abbreviatePath(path string) string {
	if strings.TrimSpace(path) == "" {
		return "."
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		clean := filepath.Clean(path)
		if clean == home {
			return "~"
		}
		if strings.HasPrefix(clean, home+string(os.PathSeparator)) {
			path = "~" + clean[len(home):]
		}
	}
	return filepath.ToSlash(path)
}

// shortTokens renders a token count in the header's 9.5K / 500K style.
func shortTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return strings.TrimSuffix(strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), "0"), ".") + "M"
	case n >= 100_000:
		return fmt.Sprintf("%.0fK", float64(n)/1e3)
	case n >= 1_000:
		return strings.TrimSuffix(strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e3), "0"), ".") + "K"
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatElapsed(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.0fs", d.Seconds())
	}
	return formatDuration(d)
}

// composerModeLabel is the lower-case approval-mode name shown in the composer
// border (the uppercase form is reserved for /status and /yolo output).
func composerModeLabel(mode tools.ApprovalMode) string {
	switch mode {
	case tools.ApprovalYOLO:
		return "always-approve"
	case tools.ApprovalAskAll:
		return "ask-all"
	case tools.ApprovalAsk:
		return "ask"
	case tools.ApprovalPlan:
		return "plan"
	default:
		return "deny-dangerous"
	}
}
