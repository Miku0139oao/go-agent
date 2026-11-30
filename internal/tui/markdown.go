package tui

// A small, dependency-free terminal Markdown renderer for the Bubble Tea
// transcript. It is designed for streaming assistant output: rendering is a
// pure function of the accumulated text, so every partial frame is stable and
// an unterminated code fence simply renders as an open code block until the
// closing fence arrives.
//
// Supported blocks: ATX headings (#..######), fenced code (``` and ~~~),
// blockquotes (>), bullet and ordered lists with hanging indents, horizontal
// rules, and paragraphs. Supported inline spans: code, bold, italic and
// [label](url) links. Inline parsing is never applied inside code.

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
)

// ---------------------------------------------------------------------------
// styles
// ---------------------------------------------------------------------------

// MarkdownStyles is the resolved style set for one markdown render. Build it
// with DefaultMarkdownStyles so it tracks the adaptive palette.
type MarkdownStyles struct {
	Text       lipgloss.Style // paragraph body
	H1         lipgloss.Style
	H2         lipgloss.Style
	H3         lipgloss.Style
	H4         lipgloss.Style // also used for H5/H6
	CodeBlock  lipgloss.Style // code block body (foreground + background)
	CodeLabel  lipgloss.Style // language pill
	CodeBar    lipgloss.Style // left accent on code lines
	InlineCode lipgloss.Style // inline `code` highlight
	QuoteText  lipgloss.Style
	QuoteBar   lipgloss.Style
	Bullet     lipgloss.Style
	Rule       lipgloss.Style
	Link       lipgloss.Style
	Muted      lipgloss.Style // secondary text, e.g. link URLs
}

// DefaultMarkdownStyles derives markdown styles from the TUI palette. Code
// surfaces get a subtle adaptive background so blocks read as distinct panes
// without introducing colors outside the palette.
func DefaultMarkdownStyles(p *palette) MarkdownStyles {
	if p == nil {
		p = newPalette(true)
	}
	lightDark := lipgloss.LightDark(p.dark)
	codeBg := lightDark(lipgloss.Color("#f1f5f9"), lipgloss.Color("#1e293b"))
	codeFg := lightDark(lipgloss.Color("#334155"), lipgloss.Color("#cbd5e1"))
	labelBg := lightDark(lipgloss.Color("#155e75"), lipgloss.Color("#22d3ee"))
	labelFg := lightDark(lipgloss.Color("#f8fafc"), lipgloss.Color("#0f172a"))

	return MarkdownStyles{
		Text:       lipgloss.NewStyle(),
		H1:         p.accent.Bold(true),
		H2:         p.brand,
		H3:         p.assistant.Bold(true),
		H4:         p.muted.Bold(true),
		CodeBlock:  lipgloss.NewStyle().Foreground(codeFg).Background(codeBg),
		CodeLabel:  lipgloss.NewStyle().Bold(true).Foreground(labelFg).Background(labelBg),
		CodeBar:    p.accent,
		InlineCode: p.tool.Background(codeBg),
		QuoteText:  p.muted,
		QuoteBar:   p.faint,
		Bullet:     p.accent.Bold(true),
		Rule:       p.faint,
		Link:       p.accent.Underline(true),
		Muted:      p.faint,
	}
}

func (ms MarkdownStyles) headingStyle(level int) lipgloss.Style {
	switch level {
	case 1:
		return ms.H1
	case 2:
		return ms.H2
	case 3:
		return ms.H3
	default:
		return ms.H4
	}
}

// ---------------------------------------------------------------------------
// inline model
// ---------------------------------------------------------------------------

type inlineAttrs uint8

const (
	attrBold inlineAttrs = 1 << iota
	attrItalic
	attrCode
	attrLink
	attrMuted
)

// inlineSeg is one run of text sharing a set of inline attributes.
type inlineSeg struct {
	text  string
	attrs inlineAttrs
}

// styleFor composes the block style with the segment's attributes.
func (ms MarkdownStyles) styleFor(base lipgloss.Style, attrs inlineAttrs) lipgloss.Style {
	switch {
	case attrs&attrCode != 0:
		return ms.InlineCode
	case attrs&attrLink != 0:
		return ms.Link
	case attrs&attrMuted != 0:
		return ms.Muted
	}
	if attrs&attrBold != 0 {
		base = base.Bold(true)
	}
	if attrs&attrItalic != 0 {
		base = base.Italic(true)
	}
	return base
}

// renderLine renders one wrapped line of segments with the given base style.
func (ms MarkdownStyles) renderLine(segs []inlineSeg, base lipgloss.Style) string {
	if len(segs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, seg := range segs {
		if seg.text == "" {
			continue
		}
		b.WriteString(ms.styleFor(base, seg.attrs).Render(seg.text))
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// inline parser
// ---------------------------------------------------------------------------

func isASCIIPunct(c byte) bool {
	switch {
	case c >= '!' && c <= '/':
		return true
	case c >= ':' && c <= '@':
		return true
	case c >= '[' && c <= '`':
		return true
	case c >= '{' && c <= '~':
		return true
	}
	return false
}

func isWordByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}

func runLength(s string, i int, c byte) int {
	n := 0
	for i+n < len(s) && s[i+n] == c {
		n++
	}
	return n
}

// parseInline converts a plain-text span into styled segments. Code spans are
// literal: no emphasis or link parsing happens inside them.
func parseInline(s string, attrs inlineAttrs) []inlineSeg {
	var segs []inlineSeg
	var buf strings.Builder
	flush := func() {
		if buf.Len() > 0 {
			segs = append(segs, inlineSeg{text: buf.String(), attrs: attrs})
			buf.Reset()
		}
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			buf.WriteByte(s[i+1])
			i += 2

		case c == '`':
			n := runLength(s, i, '`')
			if content, next, ok := codeSpan(s, i+n, n); ok {
				flush()
				segs = append(segs, inlineSeg{text: normalizeCodeSpan(content), attrs: attrs | attrCode})
				i = next
			} else {
				buf.WriteString(s[i : i+n])
				i += n
			}

		case c == '*' || c == '_':
			run := runLength(s, i, c)
			n := 1
			if run >= 2 {
				n = 2
			}
			if contentEnd, ok := emphasisSpan(s, i, c, n); ok {
				flush()
				inner := parseInline(s[i+n:contentEnd], attrs|emphasisAttr(n))
				segs = append(segs, inner...)
				i = contentEnd + n
			} else {
				buf.WriteString(s[i : i+run])
				i += run
			}

		case c == '[':
			if label, url, next, ok := linkSpan(s, i); ok {
				flush()
				switch {
				case label == "" || label == url:
					segs = append(segs, inlineSeg{text: url, attrs: attrs | attrLink})
				default:
					segs = append(segs, parseInline(label, attrs|attrLink)...)
					segs = append(segs, inlineSeg{text: " (" + url + ")", attrs: attrs | attrMuted})
				}
				i = next
			} else {
				buf.WriteByte(c)
				i++
			}

		default:
			buf.WriteByte(c)
			i++
		}
	}
	flush()
	return segs
}

func emphasisAttr(n int) inlineAttrs {
	if n >= 2 {
		return attrBold
	}
	return attrItalic
}

// codeSpan finds a backtick run of exactly n backticks at or after start.
func codeSpan(s string, start, n int) (content string, next int, ok bool) {
	j := start
	for j < len(s) {
		if s[j] != '`' {
			j++
			continue
		}
		k := runLength(s, j, '`')
		if k == n {
			return s[start:j], j + k, true
		}
		j += k
	}
	return "", 0, false
}

// normalizeCodeSpan applies the CommonMark rule that a code span's content
// loses one leading and trailing space when both are present and it is not
// entirely spaces.
func normalizeCodeSpan(s string) string {
	if len(s) >= 2 && s[0] == ' ' && s[len(s)-1] == ' ' && strings.TrimSpace(s) != "" {
		return s[1 : len(s)-1]
	}
	return s
}

// emphasisSpan locates the closing delimiter for **bold**, __bold__, *italic*
// or _italic_. Underscore emphasis requires word boundaries at both ends so
// identifiers like snake_case_var are left untouched.
func emphasisSpan(s string, i int, c byte, n int) (contentEnd int, ok bool) {
	if c == '_' && i > 0 && isWordByte(s[i-1]) {
		return 0, false
	}
	start := i + n
	if start >= len(s) {
		return 0, false
	}
	for j := start + 1; j < len(s); j++ {
		if s[j] != c {
			continue
		}
		run := runLength(s, j, c)
		if n == 2 && run < 2 {
			j += run - 1
			continue
		}
		if n == 1 && run != 1 {
			// A wider run belongs to strong emphasis, not this italic span.
			j += run - 1
			continue
		}
		content := s[start:j]
		if content == "" || content[0] == ' ' || content[len(content)-1] == ' ' {
			j += run - 1
			continue
		}
		if c == '_' && j+n < len(s) && isWordByte(s[j+n]) {
			j += run - 1
			continue
		}
		return j, true
	}
	return 0, false
}

// linkSpan parses [label](url), allowing nested brackets in the label and
// balanced parentheses in the URL.
func linkSpan(s string, i int) (label, url string, next int, ok bool) {
	closeBracket := findLabelEnd(s, i+1)
	if closeBracket < 0 || closeBracket+1 >= len(s) || s[closeBracket+1] != '(' {
		return "", "", 0, false
	}
	depth := 0
	for j := closeBracket + 2; j < len(s); j++ {
		switch s[j] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				label = s[i+1 : closeBracket]
				url = strings.TrimSpace(s[closeBracket+2 : j])
				return label, url, j + 1, true
			}
			depth--
		}
	}
	return "", "", 0, false
}

func findLabelEnd(s string, start int) int {
	depth := 0
	for j := start; j < len(s); j++ {
		switch s[j] {
		case '[':
			depth++
		case ']':
			if depth == 0 {
				return j
			}
			depth--
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// wrapping
// ---------------------------------------------------------------------------

// partsWidth is the display width of a segment list (plain text only).
func partsWidth(parts []inlineSeg) int {
	w := 0
	for _, p := range parts {
		w += lipgloss.Width(p.text)
	}
	return w
}

// splitWords groups the segment stream into words. Characters touching across
// segment boundaries (e.g. **bo**ld) stay in one word.
func splitWords(segs []inlineSeg) [][]inlineSeg {
	var words [][]inlineSeg
	var cur []inlineSeg
	var b strings.Builder
	var attrs inlineAttrs

	flushPart := func() {
		if b.Len() > 0 {
			cur = append(cur, inlineSeg{text: b.String(), attrs: attrs})
			b.Reset()
		}
	}
	flushWord := func() {
		flushPart()
		if len(cur) > 0 {
			words = append(words, cur)
			cur = nil
		}
	}

	for _, seg := range segs {
		for _, r := range seg.text {
			if r == ' ' || r == '\t' || r == '\n' {
				flushWord()
				continue
			}
			if b.Len() > 0 && attrs != seg.attrs {
				flushPart()
			}
			attrs = seg.attrs
			b.WriteRune(r)
		}
		flushPart()
	}
	flushWord()
	return words
}

// cutParts splits a segment list after about limit display columns. The head
// always contains at least one rune when parts is non-empty, so callers can
// rely on progress even for widths smaller than a single wide rune.
func cutParts(parts []inlineSeg, limit int) (head, tail []inlineSeg) {
	used := 0
	for idx, p := range parts {
		var hb strings.Builder
		rest := p.text
		for len(rest) > 0 {
			r, size := utf8.DecodeRuneInString(rest)
			rw := lipgloss.Width(string(r))
			if used+rw > limit && used > 0 {
				if hb.Len() > 0 {
					head = append(head, inlineSeg{text: hb.String(), attrs: p.attrs})
				}
				tail = append(tail, inlineSeg{text: rest, attrs: p.attrs})
				tail = append(tail, parts[idx+1:]...)
				return head, tail
			}
			hb.WriteRune(r)
			used += rw
			rest = rest[size:]
			if used >= limit && rest != "" {
				head = append(head, inlineSeg{text: hb.String(), attrs: p.attrs})
				tail = append(tail, inlineSeg{text: rest, attrs: p.attrs})
				tail = append(tail, parts[idx+1:]...)
				return head, tail
			}
		}
		if hb.Len() > 0 {
			head = append(head, inlineSeg{text: hb.String(), attrs: p.attrs})
		}
	}
	return head, nil
}

// wrapInline greedily wraps words to width display columns. Words wider than
// the available width are hard-split by rune so CJK text (which has no spaces)
// and long identifiers wrap cleanly.
func wrapInline(segs []inlineSeg, width int) [][]inlineSeg {
	if width < 1 {
		width = 1
	}
	words := splitWords(segs)
	if len(words) == 0 {
		return nil
	}

	var lines [][]inlineSeg
	var cur []inlineSeg
	curWidth := 0

	pushWord := func(parts []inlineSeg) {
		w := partsWidth(parts)
		if w == 0 {
			return
		}
		if curWidth > 0 && curWidth+1+w <= width {
			cur = append(cur, inlineSeg{text: " "})
			cur = append(cur, parts...)
			curWidth += 1 + w
			return
		}
		if curWidth > 0 {
			lines = append(lines, cur)
		}
		cur = append([]inlineSeg(nil), parts...)
		curWidth = w
	}

	for _, parts := range words {
		for partsWidth(parts) > width {
			if curWidth > 0 {
				if room := width - curWidth - 1; room >= 1 {
					head, tail := cutParts(parts, room)
					if len(head) > 0 {
						cur = append(cur, inlineSeg{text: " "})
						cur = append(cur, head...)
					}
					parts = tail
				}
				lines = append(lines, cur)
				cur = nil
				curWidth = 0
				continue
			}
			head, tail := cutParts(parts, width)
			if len(head) > 0 {
				lines = append(lines, head)
			}
			if len(tail) == 0 || len(head) == 0 {
				parts = tail
				break
			}
			parts = tail
		}
		if len(parts) > 0 {
			pushWord(parts)
		}
	}
	if len(cur) > 0 {
		lines = append(lines, cur)
	}
	return lines
}

// hardSplit breaks an unwrapped line (code) into chunks no wider than width.
func hardSplit(s string, width int) []string {
	if lipgloss.Width(s) <= width {
		return []string{s}
	}
	var out []string
	var b strings.Builder
	used := 0
	for _, r := range s {
		rw := lipgloss.Width(string(r))
		if used+rw > width && used > 0 {
			out = append(out, b.String())
			b.Reset()
			used = 0
		}
		b.WriteRune(r)
		used += rw
	}
	out = append(out, b.String())
	return out
}

// expandTabs converts tabs to four-column tab stops so indentation survives
// inside styled code blocks.
func expandTabs(s string) string {
	if !strings.ContainsRune(s, '\t') {
		return s
	}
	var b strings.Builder
	col := 0
	for _, r := range s {
		if r == '\t' {
			n := 4 - col%4
			b.WriteString(strings.Repeat(" ", n))
			col += n
			continue
		}
		b.WriteRune(r)
		col += lipgloss.Width(string(r))
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// block parser
// ---------------------------------------------------------------------------

var (
	mdHeadingRe = regexp.MustCompile(`^(#{1,6})[ \t]+(.*)$`)
	mdHRRe      = regexp.MustCompile(`^ {0,3}(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	mdBulletRe  = regexp.MustCompile(`^([ \t]*)([-*+])[ \t]+(.*)$`)
	mdOrderedRe = regexp.MustCompile(`^([ \t]*)(\d{1,9})([.)])[ \t]+(.*)$`)
)

type mdListItem struct {
	level   int
	marker  string
	content string
}

type mdRenderer struct {
	width  int
	styles MarkdownStyles
	out    []string
}

// RenderMarkdown renders text as terminal Markdown no wider than width display
// columns. The result contains no trailing newline. It is streaming-safe: an
// unterminated fence renders as an open code block until it closes.
func RenderMarkdown(text string, width int, styles MarkdownStyles) string {
	if width < 8 {
		width = 8
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if strings.TrimSpace(text) == "" {
		return ""
	}

	r := &mdRenderer{width: width, styles: styles}
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			i++
			continue
		}
		if char, n, info, ok := mdFenceOpen(line); ok {
			i = r.codeBlock(lines, i, char, n, info)
			continue
		}
		if m := mdHeadingRe.FindStringSubmatch(line); m != nil {
			r.heading(len(m[1]), m[2])
			i++
			continue
		}
		if mdHRRe.MatchString(line) {
			r.rule()
			i++
			continue
		}
		if _, ok := mdQuoteLine(line); ok {
			i = r.quote(lines, i)
			continue
		}
		if _, ok := parseListMarker(line); ok {
			i = r.list(lines, i)
			continue
		}
		i = r.paragraph(lines, i)
	}
	return strings.Join(r.out, "\n")
}

func (r *mdRenderer) addBlank() {
	if len(r.out) > 0 && r.out[len(r.out)-1] != "" {
		r.out = append(r.out, "")
	}
}

func (r *mdRenderer) addLine(line string) {
	r.out = append(r.out, line)
}

// wrap renders inline content to one or more styled lines bounded by width.
func (r *mdRenderer) wrap(segs []inlineSeg, base lipgloss.Style, width int) []string {
	lines := wrapInline(segs, width)
	if len(lines) == 0 {
		return []string{""}
	}
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		out = append(out, r.styles.renderLine(ln, base))
	}
	return out
}

func (r *mdRenderer) paragraph(lines []string, i int) int {
	r.addBlank()
	var parts []string
	for i < len(lines) {
		ln := lines[i]
		if strings.TrimSpace(ln) == "" || isBlockStart(ln) {
			break
		}
		parts = append(parts, strings.TrimSpace(ln))
		i++
	}
	if len(parts) == 0 {
		// Defensive: never stall on an unexpected line.
		parts = append(parts, strings.TrimSpace(lines[i]))
		i++
	}
	segs := parseInline(strings.Join(parts, " "), 0)
	for _, ln := range r.wrap(segs, r.styles.Text, r.width) {
		r.addLine(ln)
	}
	return i
}

func (r *mdRenderer) heading(level int, text string) {
	r.addBlank()
	base := r.styles.headingStyle(level)
	for _, ln := range r.wrap(parseInline(text, 0), base, r.width) {
		r.addLine(ln)
	}
}

func (r *mdRenderer) rule() {
	r.addBlank()
	n := r.width
	if n < 3 {
		n = 3
	}
	r.addLine(r.styles.Rule.Render(strings.Repeat("─", n)))
}

func (r *mdRenderer) codeBlock(lines []string, i int, char byte, fenceLen int, info string) int {
	r.addBlank()
	lang := ""
	if fields := strings.Fields(info); len(fields) > 0 {
		lang = fields[0]
	}
	if lang != "" {
		r.addLine(r.styles.CodeLabel.Render(" " + lang + " "))
	}

	i++ // opening fence
	var code []string
	for i < len(lines) {
		if mdFenceClose(lines[i], char, fenceLen) {
			i++
			break
		}
		code = append(code, lines[i])
		i++
	}
	if len(code) == 0 {
		code = []string{""}
	}

	avail := r.width - 2
	if avail < 1 {
		avail = 1
	}
	bar := r.styles.CodeBar.Render("▎")
	for _, raw := range code {
		for _, chunk := range hardSplit(expandTabs(raw), avail) {
			pad := avail - lipgloss.Width(chunk)
			if pad < 0 {
				pad = 0
			}
			r.addLine(bar + " " + r.styles.CodeBlock.Render(chunk+strings.Repeat(" ", pad)))
		}
	}
	return i
}

func (r *mdRenderer) quote(lines []string, i int) int {
	r.addBlank()
	width := r.width - 2 // bar + space
	if width < 4 {
		width = 4
	}
	bar := r.styles.QuoteBar.Render("│")
	for i < len(lines) {
		content, ok := mdQuoteLine(lines[i])
		if !ok {
			break
		}
		i++
		if strings.TrimSpace(content) == "" {
			r.addLine(bar)
			continue
		}
		for _, ln := range r.wrap(parseInline(content, 0), r.styles.QuoteText, width) {
			r.addLine(bar + " " + ln)
		}
	}
	return i
}

func (r *mdRenderer) list(lines []string, i int) int {
	r.addBlank()
	var items []mdListItem
	for i < len(lines) {
		ln := lines[i]
		if strings.TrimSpace(ln) == "" {
			break
		}
		if item, ok := parseListMarker(ln); ok {
			items = append(items, item)
			i++
			continue
		}
		if isBlockStart(ln) {
			break
		}
		// Lazy continuation of the previous item.
		if len(items) == 0 {
			break
		}
		last := &items[len(items)-1]
		if last.content == "" {
			last.content = strings.TrimSpace(ln)
		} else {
			last.content += " " + strings.TrimSpace(ln)
		}
		i++
	}
	r.renderList(items)
	return i
}

func (r *mdRenderer) renderList(items []mdListItem) {
	for _, item := range items {
		indent := item.level * 2
		if indent > 8 {
			indent = 8
		}
		marker := item.marker
		markerWidth := lipgloss.Width(marker) + 1
		avail := r.width - indent - markerWidth
		if avail < 4 {
			avail = 4
		}
		pad := strings.Repeat(" ", indent)

		lines := r.wrap(parseInline(item.content, 0), r.styles.Text, avail)
		if len(lines) == 1 && lines[0] == "" {
			r.addLine(pad + r.styles.Bullet.Render(marker))
			continue
		}
		for j, ln := range lines {
			if j == 0 {
				r.addLine(pad + r.styles.Bullet.Render(marker) + " " + ln)
			} else {
				r.addLine(pad + strings.Repeat(" ", markerWidth) + ln)
			}
		}
	}
}

func isBlockStart(line string) bool {
	if _, _, _, ok := mdFenceOpen(line); ok {
		return true
	}
	if mdHeadingRe.MatchString(line) || mdHRRe.MatchString(line) {
		return true
	}
	if _, ok := mdQuoteLine(line); ok {
		return true
	}
	if _, ok := parseListMarker(line); ok {
		return true
	}
	return false
}

// mdFenceOpen reports a fenced code opening line and its info string.
func mdFenceOpen(line string) (char byte, n int, info string, ok bool) {
	s := strings.TrimLeft(line, " ")
	if len(line)-len(s) > 3 || len(s) < 3 {
		return 0, 0, "", false
	}
	c := s[0]
	if c != '`' && c != '~' {
		return 0, 0, "", false
	}
	run := 0
	for run < len(s) && s[run] == c {
		run++
	}
	if run < 3 {
		return 0, 0, "", false
	}
	rest := strings.TrimSpace(s[run:])
	if c == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, "", false
	}
	return c, run, rest, true
}

func mdFenceClose(line string, char byte, fenceLen int) bool {
	char2, n, info, ok := mdFenceOpen(line)
	return ok && char2 == char && n >= fenceLen && info == ""
}

// mdQuoteLine strips one blockquote marker; nesting leaves the inner marker
// in the content.
func mdQuoteLine(line string) (string, bool) {
	s := strings.TrimLeft(line, " ")
	if len(line)-len(s) > 3 || len(s) == 0 || s[0] != '>' {
		return "", false
	}
	s = s[1:]
	if strings.HasPrefix(s, " ") {
		s = s[1:]
	}
	return s, true
}

func parseListMarker(line string) (mdListItem, bool) {
	if m := mdBulletRe.FindStringSubmatch(line); m != nil {
		level := indentColumns(m[1]) / 2
		if level > 3 {
			level = 3
		}
		glyphs := []string{"•", "◦", "▪", "▪"}
		return mdListItem{level: level, marker: glyphs[level], content: m[3]}, true
	}
	if m := mdOrderedRe.FindStringSubmatch(line); m != nil {
		level := indentColumns(m[1]) / 2
		if level > 3 {
			level = 3
		}
		return mdListItem{level: level, marker: m[2] + m[3], content: m[4]}, true
	}
	return mdListItem{}, false
}

func indentColumns(s string) int {
	col := 0
	for _, r := range s {
		switch r {
		case ' ':
			col++
		case '\t':
			col += 4 - col%4
		default:
			return col
		}
	}
	return col
}
