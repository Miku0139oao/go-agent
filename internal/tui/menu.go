package tui

// This file ports xai-org/grok-build's pager completion surfaces (Apache-2.0):
// views/completion_dropdown.rs, views/slash_dropdown.rs, the dropdown chrome
// from app/agent_view/mod.rs (render_dropdown_chrome), and the slash/@ key
// semantics from app/agent_view/prompt.rs. Layout follows the original: a flat
// panel anchored above the composer, a dim count on the top rule, an accented
// "❯ " selection marker, a label column with dim descriptions and a scrollbar
// when the list overflows. Branding and copy are go-agent's own.

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

type menuKind int

const (
	menuSlash menuKind = iota
	menuAt
	menuModel
)

// maxRows is the item window per menu, matching the reference (8 slash
// suggestions, 8 @ file-search rows, 8 model rows).
func (k menuKind) maxRows() int {
	switch k {
	case menuAt:
		return 8
	case menuModel:
		return 8
	default:
		return 8
	}
}

type menuItem struct {
	label string
	desc  string

	// value replaces the composer token when the item is accepted (slash and
	// @-reference menus).
	value string
	// takesArgs marks slash commands that declare arguments (required or with
	// suggested values), so accepting them moves to the argument phase instead
	// of executing immediately.
	takesArgs bool
	// argChoice marks a slash argument suggestion rather than a command.
	argChoice bool
	// noSpace suppresses the trailing space after an @ completion, used when
	// accepting a directory in dir mode (the query ends with '/') so the menu
	// keeps drilling into it.
	noSpace bool

	// header marks a non-selectable group row (provider group headers).
	header bool
	// disabled marks a visible but non-selectable row: effort levels the
	// provider ignores, loading rows and empty-result hints.
	disabled bool
	// hint marks an informational row (loading, no match). Enter on such a row
	// is a no-op except for the resume escape hatch.
	hint bool
	// current marks the row holding the active value; the menu opens on it.
	current bool

	// model menu payload
	provider string
	model    string
	custom   bool
}

// selectable reports whether the arrow keys may land on the row.
func (it menuItem) selectable() bool { return !it.header && !it.disabled }

type menuState struct {
	kind       menuKind
	items      []menuItem
	selected   int
	top        int
	sig        string
	tokenStart int
	// tokenEnd is the byte offset just past the token being completed.
	tokenEnd int
	// sigName/sigSlots/sigActive drive the signature-help line pinned to the
	// bottom of an argument panel: the command word and its slots, with the
	// slot the cursor is editing highlighted.
	sigName   string
	sigSlots  []string
	sigActive int
	// query is the filter text used for label highlighting; matches that were
	// found only in secondary columns leave labels plain.
	query string
}

type modelChoice struct{ provider, model string }

// scrollToSelection keeps the selected row inside the visible window.
func (s *menuState) scrollToSelection(rows int) {
	if rows <= 0 {
		s.top = 0
		return
	}
	if s.selected < s.top {
		s.top = s.selected
	}
	if s.selected >= s.top+rows {
		s.top = s.selected - rows + 1
	}
	if maxTop := len(s.items) - rows; s.top > maxTop {
		s.top = maxTop
	}
	if s.top < 0 {
		s.top = 0
	}
}

// menuRows is the number of item rows the panel can show right now. The panel
// overlays the bottom of the transcript, so it is bounded by the viewport
// height rather than shrinking it.
func (m *Model) menuRows() int {
	if m.menu == nil || len(m.menu.items) == 0 {
		return 0
	}
	rows := min(len(m.menu.items), m.menu.kind.maxRows())
	viewportHeight := m.layout.viewportHeight
	if viewportHeight <= 0 {
		viewportHeight = m.height - 6
	}
	// Two chrome rows (status, jump) sit between the transcript and the
	// composer; the panel consumes them too, so leave one transcript row.
	if maxRows := viewportHeight - 1; rows > maxRows {
		rows = maxRows
	}
	if rows < 1 {
		return 0
	}
	return rows
}

// menuTopRule draws the panel's top border with a right-aligned count hint,
// the way the reference chrome does: one total for slash commands, matched/
// total for the @ file search.
func (m *Model) menuTopRule(width int, hint string) string {
	if width > ansi.StringWidth(hint)+2 {
		return m.pal.border.Render(strings.Repeat("─", width-ansi.StringWidth(hint)-1)) +
			m.pal.faint.Render(hint) + " "
	}
	return m.pal.border.Render(strings.Repeat("─", width))
}

// menuCountHint renders the top-rule count: "k" for slash, "k/n" (or "1k+/n")
// for the @ file search.
func (m *Model) menuCountHint() string {
	if m.menu == nil {
		return ""
	}
	count := len(m.menu.items)
	if m.menu.kind == menuAt && m.refIdx != nil {
		total := len(m.refIdx.candidates)
		if count >= 1000 {
			return fmt.Sprintf("1k+/%d", total)
		}
		return fmt.Sprintf("%d/%d", count, total)
	}
	return fmt.Sprintf("%d", count)
}

// menuRow renders one item: selection marker, label column, dim description,
// background fill and the scrollbar cell. Group headers and disabled rows are
// dim and never carry the selection marker.
func (m *Model) menuRow(it menuItem, selected bool, labelCol, rowWidth int, scrollbar, thumb bool) string {
	bg := m.pal.bandBg
	if selected && it.selectable() {
		bg = m.pal.menuSelBg
	}
	bgStyle := lipgloss.NewStyle().Background(bg)

	if it.header {
		label := ansi.Truncate(it.label, rowWidth-2, "…")
		used := 2 + ansi.StringWidth(label)
		row := bgStyle.Render("  ") + m.pal.faint.Background(bg).Render(label)
		if used < rowWidth {
			row += bgStyle.Render(strings.Repeat(" ", rowWidth-used))
		}
		return row
	}

	prefix := "  "
	prefixStyle := bgStyle
	if selected && it.selectable() {
		prefix = "❯ "
		prefixStyle = m.pal.accent.Bold(true).Background(bg)
	}
	label := ansi.Truncate(it.label, labelCol, "…")
	labelStyle := lipgloss.NewStyle().Background(bg)
	matchStyle := m.pal.accent.Background(bg)
	switch {
	case it.disabled:
		labelStyle = m.pal.faint.Background(bg)
		matchStyle = labelStyle
	case selected:
		labelStyle = labelStyle.Bold(true)
		matchStyle = matchStyle.Bold(true)
	}
	query := ""
	if m.menu != nil {
		query = m.menu.query
	}

	var b strings.Builder
	b.WriteString(prefixStyle.Render(prefix))
	b.WriteString(highlightLabel(label, query, labelStyle, matchStyle))
	used := 2 + ansi.StringWidth(label)
	if pad := labelCol - ansi.StringWidth(label); pad > 0 {
		b.WriteString(bgStyle.Render(strings.Repeat(" ", pad)))
		used += pad
	}
	if it.desc != "" && rowWidth-used > 3 {
		desc := ansi.Truncate(it.desc, rowWidth-used-2, "…")
		b.WriteString(bgStyle.Render("  "))
		b.WriteString(m.pal.faint.Background(bg).Render(desc))
		used += 2 + ansi.StringWidth(desc)
	}
	if used < rowWidth {
		b.WriteString(bgStyle.Render(strings.Repeat(" ", rowWidth-used)))
	}
	row := b.String()
	if scrollbar {
		cell, style := "│", m.pal.faint
		if thumb {
			cell, style = "█", m.pal.accent
		}
		row += bgStyle.Render(" ") + style.Render(cell)
	}
	return row
}

// highlightLabel paints the runes of label that the fuzzy query matched. It
// only highlights when the query is a subsequence of the label itself: a row
// that matched through its description (a session matched by title while the
// label is its short id) keeps a plain label. Segments are rendered once each
// with the band background, never nested inside another styled string.
func highlightLabel(label, query string, base, match lipgloss.Style) string {
	if query == "" || label == "" {
		return base.Render(label)
	}
	runes := []rune(label)
	lower := []rune(strings.ToLower(label))
	q := []rune(strings.ToLower(query))
	if len(lower) != len(runes) {
		return base.Render(label)
	}
	positions := make([]bool, len(runes))
	ci := 0
	for _, qr := range q {
		found := false
		for ; ci < len(runes); ci++ {
			if lower[ci] == qr {
				positions[ci] = true
				ci++
				found = true
				break
			}
		}
		if !found {
			return base.Render(label)
		}
	}
	var b strings.Builder
	for i := 0; i < len(runes); {
		j := i + 1
		for j < len(runes) && positions[j] == positions[i] {
			j++
		}
		seg := string(runes[i:j])
		if positions[i] {
			b.WriteString(match.Render(seg))
		} else {
			b.WriteString(base.Render(seg))
		}
		i = j
	}
	return b.String()
}

// dedupeMenuItems keeps the first row for each non-empty value, matching the
// acceptance rule that identity is the value, not the label.
func dedupeMenuItems(items []menuItem) []menuItem {
	seen := make(map[string]bool, len(items))
	out := make([]menuItem, 0, len(items))
	for _, it := range items {
		if it.value != "" {
			if seen[it.value] {
				continue
			}
			seen[it.value] = true
		}
		out = append(out, it)
	}
	return out
}

// menuLines renders the full panel (top rule, items, signature, bottom rule),
// or nil when there is nothing to show.
func (m *Model) menuLines() []string {
	rows := m.menuRows()
	if m.menu == nil || rows <= 0 || len(m.menu.items) == 0 {
		return nil
	}
	width := max(20, m.width)
	items := m.menu.items
	scrollbar := len(items) > rows
	rowWidth := width
	if scrollbar {
		rowWidth -= 2
	}
	if maxTop := len(items) - rows; m.menu.top > maxTop {
		m.menu.top = maxTop
	}
	if m.menu.top < 0 {
		m.menu.top = 0
	}

	// Label column: widest label, capped at 40 columns and 60% of the row.
	// Group headers span the row and do not widen the label column. Labels
	// longer than the cap still inform the cap so wide CJK titles are not
	// squeezed to an ellipsis by narrower siblings.
	labelCol := 1
	for _, it := range items {
		if it.header {
			continue
		}
		if w := ansi.StringWidth(it.label); w > labelCol {
			labelCol = w
		}
	}
	if labelCol > 40 {
		labelCol = 40
	}
	if cap := rowWidth * 3 / 5; labelCol > cap {
		labelCol = cap
	}

	lines := make([]string, 0, rows+3)
	lines = append(lines, m.menuTopRule(width, m.menuCountHint()))
	thumb := 0
	if scrollbar {
		thumb = m.menu.top * (rows - 1) / (len(items) - rows)
	}
	for r := 0; r < rows; r++ {
		idx := m.menu.top + r
		if idx >= len(items) {
			break
		}
		lines = append(lines, m.menuRow(items[idx], idx == m.menu.selected, labelCol, rowWidth, scrollbar, r == thumb))
	}
	if line := m.argSignatureLine(width); line != "" {
		lines = append(lines, line)
	}
	lines = append(lines, m.pal.border.Render(strings.Repeat("─", width)))
	return lines
}

// argSignatureLine renders the dim signature help for an argument panel with
// the slot under edit accented: "/model <model> [window] [effort]".
func (m *Model) argSignatureLine(width int) string {
	if m.menu == nil || m.menu.sigName == "" || len(m.menu.sigSlots) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(m.pal.faint.Render("/" + m.menu.sigName + " "))
	for i, slot := range m.menu.sigSlots {
		if i > 0 {
			b.WriteString(m.pal.faint.Render(" "))
		}
		if i == m.menu.sigActive {
			b.WriteString(m.pal.accent.Bold(true).Render(slot))
		} else {
			b.WriteString(m.pal.faint.Render(slot))
		}
	}
	line := " " + b.String()
	if ansi.StringWidth(line) > width {
		line = ansi.Truncate(line, width, "…")
	}
	return line
}

// overlayLines is what View paints directly above the composer: the menu
// panel, or the one-line "indexing" hint while the @ file index is building.
// Modals (approval, shortcuts, fullscreen) own the screen and suppress it.
func (m *Model) overlayLines() []string {
	if m.showKeys || m.pendingApproval != nil || m.fullscreen {
		return nil
	}
	if lines := m.menuLines(); len(lines) > 0 {
		return lines
	}
	if m.menu == nil && m.refActive && m.refIndexing && m.focus == focusPrompt {
		return []string{" " + m.pal.faint.Render("(indexing files…)")}
	}
	return nil
}

// setMenu reconciles the open menu with a freshly computed item list. A change
// in the item set means the query changed, and like both reference dropdowns
// the selection resets to the first row; a stable set keeps it.
func (m *Model) setMenu(kind menuKind, items []menuItem, tokenStart, tokenEnd int) {
	items = dedupeMenuItems(items)
	if len(items) == 0 {
		m.menu = nil
		return
	}
	sig := menuSignature(kind, items)
	prevValue := ""
	if m.menu != nil && m.menu.kind == kind && m.menu.selected >= 0 && m.menu.selected < len(m.menu.items) {
		prevValue = m.menu.items[m.menu.selected].value
	}
	switch {
	case m.menu == nil || m.menu.kind != kind:
		m.menu = &menuState{kind: kind, sig: sig, items: items, tokenStart: tokenStart, tokenEnd: tokenEnd}
		m.menu.selected = menuSelection(items, prevValue)
		m.menu.top = 0
	default:
		if m.menu.sig != sig {
			m.menu.selected = menuSelection(items, prevValue)
			m.menu.top = 0
			m.menu.sig = sig
			m.menu.items = items
		}
		m.menu.tokenStart = tokenStart
		m.menu.tokenEnd = tokenEnd
	}
	if m.menu.selected >= len(items) || !items[m.menu.selected].selectable() {
		m.menu.selected = menuSelection(items, prevValue)
	}
	m.menu.scrollToSelection(m.menuRows())
}

// menuSelection keeps the previously selected value when it survives the item
// update (identity is the value, not the label), falling back to the current
// row and then the first selectable row.
func menuSelection(items []menuItem, prevValue string) int {
	if prevValue != "" {
		for i := range items {
			if items[i].value == prevValue && items[i].selectable() {
				return i
			}
		}
	}
	return initialMenuSelection(items)
}

// initialMenuSelection prefers the row marked current (the active model,
// effort level or threshold), then the first selectable row.
func initialMenuSelection(items []menuItem) int {
	for i, it := range items {
		if it.current && it.selectable() {
			return i
		}
	}
	for i, it := range items {
		if it.selectable() {
			return i
		}
	}
	return 0
}

// menuSignature keys the item set by value, not by label: two rows may share a
// label under different providers, and a role/capability change (current,
// disabled) must refresh the panel even when the text looks identical.
func menuSignature(kind menuKind, items []menuItem) string {
	var b strings.Builder
	b.WriteByte(byte('a' + kind))
	for _, it := range items {
		b.WriteString(it.label)
		b.WriteByte(0)
		b.WriteString(it.value)
		b.WriteByte(0)
		b.WriteString(it.desc)
		b.WriteByte(0)
		if it.header {
			b.WriteByte('h')
		}
		if it.disabled {
			b.WriteByte('d')
		}
		if it.current {
			b.WriteByte('c')
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// refreshMenu derives the completion menu from the composer text. Model
// pickers are modal and stay open until Esc or a selection.
func (m *Model) refreshMenu() {
	if m.argDismissed != "" && m.input.Value() != m.argDismissed {
		m.argDismissed = ""
	}
	if m.showKeys || m.pendingApproval != nil || m.fullscreen || m.focus != focusPrompt {
		m.menu = nil
		return
	}
	if m.menu != nil && m.menu.kind == menuModel {
		return
	}
	if specs := m.slashMatches(); len(specs) > 0 {
		items := make([]menuItem, 0, len(specs))
		for _, spec := range specs {
			items = append(items, menuItem{
				label:     "/" + spec.name,
				desc:      spec.summary,
				value:     "/" + spec.name + " ",
				takesArgs: !spec.noArgs,
			})
		}
		m.setMenu(menuSlash, items, 0, 0)
		if m.menu != nil {
			m.menu.sigName, m.menu.sigSlots, m.menu.sigActive = "", nil, 0
			m.menu.query = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(m.input.Value()), "/"))
		}
		return
	}
	if items, start, end, sig, query, ok := m.slashArgMenu(); ok {
		m.setMenu(menuSlash, items, start, end)
		if m.menu != nil {
			m.menu.query = strings.ToLower(query)
			if sig != nil {
				m.menu.sigName, m.menu.sigSlots, m.menu.sigActive = sig.name, sig.slots, sig.active
			} else {
				m.menu.sigName, m.menu.sigSlots, m.menu.sigActive = "", nil, 0
			}
		}
		return
	}
	if m.refActive && !m.completionSuppressed() {
		tok, ok := completionTokenAt(m.input.Value(), m.composerCursor())
		if ok && len(m.refHints) > 0 {
			// Dir mode: the reference drills into a directory only when the
			// typed query already ends with '/'; otherwise accepting a dir
			// inserts the path plus a space and dismisses the dropdown.
			drill := !tok.Quoted && strings.HasSuffix(tok.Query, "/")
			items := make([]menuItem, 0, len(m.refHints))
			for _, cand := range m.refHints {
				desc := ""
				if cand.IsDir {
					desc = "dir"
				}
				items = append(items, menuItem{
					label:   "@" + cand.Path,
					desc:    desc,
					value:   formatRefToken(cand),
					noSpace: cand.IsDir && drill,
				})
			}
			m.setMenu(menuAt, items, tok.Start, tok.End)
			return
		}
	}
	m.menu = nil
}

// slashTakesArgs reports whether accepting the command must move to the
// argument phase instead of running it. The spec states it explicitly through
// noArgs; optional arguments never delay an execution.
func slashTakesArgs(spec slashSpec) bool {
	return !spec.noArgs
}

// slashArgChoices returns the literal argument values a command advertises in
// its usage string: the alternatives of the first bracketed group that
// contains '|' and no placeholders.
func slashArgChoices(spec slashSpec) []string {
	open := strings.Index(spec.usage, "[")
	close := strings.LastIndex(spec.usage, "]")
	if open < 0 || close <= open {
		return nil
	}
	group := spec.usage[open+1 : close]
	if !strings.Contains(group, "|") {
		return nil
	}
	var out []string
	for _, alt := range strings.Split(group, "|") {
		alt = strings.TrimSpace(alt)
		if alt == "" || strings.ContainsAny(alt, "<>") || strings.ContainsAny(alt, " \t") {
			continue
		}
		out = append(out, alt)
	}
	return out
}

// slashSpecByName finds a registered command.
func slashSpecByName(name string) (slashSpec, bool) {
	for _, candidate := range slashRegistry() {
		if candidate.name == name {
			return candidate, true
		}
	}
	return slashSpec{}, false
}

// argSigInfo is the signature-help payload for an open argument menu.
type argSigInfo struct {
	name   string
	slots  []string
	active int
}

var slashArgSlots = map[slashArgSource][]string{
	slashArgModel:    {"<model>", "[window]", "[effort]"},
	slashArgResume:   {"<id>"},
	slashArgEffort:   {"<level>"},
	slashArgCompress: {"[ratio]"},
}

// argTokenAt locates the argument value the cursor is editing. Rest-valued
// arguments own the whole remainder after the command word; positional
// arguments own the whitespace-delimited token around the cursor, and the
// returned slot is its zero-based position among the arguments.
func argTokenAt(value string, commandEnd, cursor int, arity slashArity) (start, end, slot int) {
	argStart := commandEnd + 1
	if arity == slashArityRest {
		start = argStart
		for start < cursor && (value[start] == ' ' || value[start] == '\t') {
			start++
		}
		return start, len(value), 0
	}
	slot = 0
	start = cursor
	i := argStart
	for i < cursor {
		for i < cursor && (value[i] == ' ' || value[i] == '\t') {
			i++
		}
		if i >= cursor {
			start = cursor
			break
		}
		start = i
		for i < cursor && value[i] != ' ' && value[i] != '\t' {
			i++
		}
		if i >= cursor {
			break
		}
		slot++
		i++
		start = i
	}
	end = cursor
	for end < len(value) && value[end] != ' ' && value[end] != '\t' && value[end] != '\n' {
		end++
	}
	return start, end, slot
}

// slashArgMenu derives the argument-completion menu for the command being
// typed. Literal commands use the alternatives in their usage string; dynamic
// sources read cached state (sessions, models, provider capabilities) and
// never touch the store or the runner from this render path. query is the
// filter text (quotes stripped) for highlighting.
func (m *Model) slashArgMenu() (items []menuItem, tokenStart, tokenEnd int, sig *argSigInfo, query string, ok bool) {
	value := m.input.Value()
	if !strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\n") {
		return nil, 0, 0, nil, "", false
	}
	space := strings.IndexAny(value, " \t")
	if space < 0 {
		return nil, 0, 0, nil, "", false
	}
	name := strings.ToLower(value[1:space])
	spec, found := slashSpecByName(name)
	if !found {
		return nil, 0, 0, nil, "", false
	}
	if spec.argSource == slashArgNone && len(slashArgChoices(spec)) == 0 {
		return nil, 0, 0, nil, "", false
	}
	if m.argDismissed != "" && value == m.argDismissed {
		return nil, 0, 0, nil, "", false
	}

	cursor := m.composerCursor()
	// Rest-valued arguments complete the whole remainder and only while the
	// cursor sits at the end of the line.
	if spec.argArity == slashArityRest && cursor != len(value) {
		return nil, 0, 0, nil, "", false
	}
	start, end, slot := argTokenAt(value, space, cursor, spec.argArity)
	query = trimSymmetricQuotes(strings.TrimSpace(value[start:cursor]))

	if spec.argSource != slashArgNone {
		items = m.dynamicArgItems(spec, slot, query)
		if len(items) == 0 {
			return nil, 0, 0, nil, "", false
		}
		return items, start, end, &argSigInfo{name: spec.name, slots: slashArgSlots[spec.argSource], active: slot}, query, true
	}

	for _, choice := range slashArgChoices(spec) {
		if _, match := fuzzyScore(strings.ToLower(choice), strings.ToLower(query)); !match {
			continue
		}
		items = append(items, menuItem{label: choice, value: choice, argChoice: true})
	}
	if len(items) == 0 {
		return nil, 0, 0, nil, "", false
	}
	return items, start, end, nil, query, true
}

// trimSymmetricQuotes removes one pair of matching surrounding quotes, so a
// quoted query matches the raw title it was quoted from.
func trimSymmetricQuotes(q string) string {
	if len(q) < 2 {
		return q
	}
	first, last := q[0], q[len(q)-1]
	if (first == '"' || first == '\'') && first == last {
		return strings.TrimSpace(q[1 : len(q)-1])
	}
	return q
}

// dynamicArgItems builds the suggestion rows for one dynamic source slot.
func (m *Model) dynamicArgItems(spec slashSpec, slot int, query string) []menuItem {
	switch spec.argSource {
	case slashArgResume:
		return m.resumeArgItems(query)
	case slashArgModel:
		return m.modelArgItems(slot, query)
	case slashArgEffort:
		return m.effortArgItems(m.curProvider, m.curModel, query)
	case slashArgCompress:
		return m.compressArgItems(query)
	}
	return nil
}

// filterMenuItems fuzzy-filters rows by their label/value, preserving any
// group header for a group that still has matches.
func filterMenuItems(items []menuItem, query string) []menuItem {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return items
	}
	var out []menuItem
	var pending *menuItem
	for i := range items {
		it := items[i]
		if it.header {
			header := it
			pending = &header
			continue
		}
		if it.custom {
			// The custom row belongs to no provider group.
			pending = nil
		}
		hay := strings.ToLower(it.label + " " + it.value + " " + it.provider)
		if _, ok := fuzzyScore(hay, q); !ok {
			continue
		}
		if pending != nil {
			out = append(out, *pending)
			pending = nil
		}
		out = append(out, it)
	}
	return out
}

// windowArgItems offers the context-window slot of /model <model> <window>.
func (m *Model) windowArgItems(query string) []menuItem {
	presets := []struct {
		label  string
		tokens int
	}{
		{"auto", 0},
		{"64k", 64_000},
		{"128k", 128_000},
		{"200k", 200_000},
		{"256k", 256_000},
		{"1m", 1_000_000},
	}
	items := make([]menuItem, 0, len(presets))
	for _, preset := range presets {
		desc := "model default"
		if preset.tokens > 0 {
			desc = shortTokens(preset.tokens) + " tokens"
		}
		items = append(items, menuItem{
			label:     preset.label,
			desc:      desc,
			value:     preset.label,
			argChoice: true,
		})
	}
	return filterMenuItems(items, query)
}

// effortArgItems lists the effort vocabulary with unsupported levels dimmed
// and unselectable for the given provider/model. The leading "default" row
// clears the override, matching what /effort and /model accept.
func (m *Model) effortArgItems(provider, model, query string) []menuItem {
	items := make([]menuItem, 0, len(llm.EffortLevels)+1)
	defaultDesc := "provider default"
	defaultCurrent := m.effortRaw == ""
	if defaultCurrent {
		defaultDesc = "current · " + defaultDesc
	}
	items = append(items, menuItem{
		label:     "default",
		desc:      defaultDesc,
		value:     "default",
		argChoice: true,
		current:   defaultCurrent,
	})
	for _, level := range llm.EffortLevels {
		desc := ""
		if level == "off" {
			desc = "disable reasoning where supported"
		}
		supported := llm.SupportsEffort(provider, model, level)
		if !supported {
			desc = "ignored by " + providerNameLabel(provider)
		}
		current := level == m.effortRaw
		if current {
			if desc != "" {
				desc = "current · " + desc
			} else {
				desc = "current"
			}
		}
		items = append(items, menuItem{
			label:     level,
			desc:      desc,
			value:     level,
			argChoice: true,
			disabled:  !supported,
			current:   current,
		})
	}
	return filterMenuItems(items, query)
}

// providerNameLabel renders a provider for descriptions; empty means the
// active provider.
func providerNameLabel(provider string) string {
	if strings.TrimSpace(provider) == "" {
		return "the provider"
	}
	return provider
}

// compressArgItems offers the /compress ratio presets with the token estimate
// for the active context window.
func (m *Model) compressArgItems(query string) []menuItem {
	presets := []float64{0.50, 0.65, 0.80, 0.90}
	window := m.windowTokens
	items := make([]menuItem, 0, len(presets))
	for _, ratio := range presets {
		label := fmt.Sprintf("%.2f", ratio)
		desc := fmt.Sprintf("%d%% of the context window", int(ratio*100))
		if window > 0 {
			desc = fmt.Sprintf("%d%% of %s (≈%s tokens)", int(ratio*100), shortTokens(window), shortTokens(int(float64(window)*ratio)))
		}
		current := m.compressThreshold > 0 && absFloat(m.compressThreshold-ratio) < 0.005
		if current {
			desc = "current · " + desc
		}
		items = append(items, menuItem{
			label:     label,
			desc:      desc,
			value:     label,
			argChoice: true,
			current:   current,
		})
	}
	return filterMenuItems(items, query)
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// modelArgModel extracts the provider/model from the model slot of /model.
// An empty provider inherits the active one.
func (m *Model) modelArgModel() (provider, model string) {
	value := m.input.Value()
	space := strings.IndexAny(value, " \t")
	if space < 0 {
		return m.curProvider, ""
	}
	rest := strings.TrimLeft(value[space+1:], " \t")
	if i := strings.IndexAny(rest, " \t"); i >= 0 {
		rest = rest[:i]
	}
	provider, model = m.curProvider, rest
	if head, tail, ok := strings.Cut(rest, ":"); ok && strings.TrimSpace(head) != "" {
		provider, model = strings.TrimSpace(head), strings.TrimSpace(tail)
	}
	return provider, model
}

// modelArgItems completes the positional slots of /model: slot 0 is the model
// itself, slot 1 the context window and slot 2 the effort. Later slots are
// rejected by the command, so the menu offers nothing there.
func (m *Model) modelArgItems(slot int, query string) []menuItem {
	switch slot {
	case 1:
		return m.windowArgItems(query)
	case 2:
		provider, model := m.modelArgModel()
		return m.effortArgItems(provider, model, query)
	case 0:
		items := filterMenuItems(m.modelMenuItems(), query)
		for i := range items {
			if items[i].header {
				continue
			}
			items[i].argChoice = true
		}
		return items
	}
	return nil
}

// sessionsMsg delivers the asynchronously loaded /resume session list. gen
// identifies the load; a message whose generation no longer matches was
// started before a cache invalidation and must be dropped.
type sessionsMsg struct {
	sessions []*store.Session
	err      error
	at       time.Time
	gen      int
}

// sessionCacheTTL bounds how often typing in the /resume argument re-reads the
// session table.
const sessionCacheTTL = 5 * time.Second

// resumeArgItems renders the cached session list. It never reads the store:
// maybeLoadSessions starts the read from Update paths that can return a
// command, keeping the render path non-blocking.
func (m *Model) resumeArgItems(query string) []menuItem {
	if m.sess == nil || m.sess.Opts.Store == nil {
		return []menuItem{{label: "session store not configured", disabled: true, hint: true}}
	}
	if len(m.sessionCache) == 0 {
		switch {
		case m.sessionErr != nil:
			return []menuItem{{
				label: "session store unavailable", desc: clipLine(m.sessionErr.Error(), 60),
				disabled: true, hint: true,
			}}
		case m.sessionCacheAt.IsZero() || m.sessionLoading:
			return []menuItem{{label: "loading sessions…", disabled: true, hint: true}}
		default:
			return []menuItem{{label: "no recent sessions", disabled: true, hint: true}}
		}
	}
	q := strings.ToLower(strings.TrimSpace(query))
	items := make([]menuItem, 0, len(m.sessionCache))
	for _, sess := range m.sessionCache {
		// The session already on screen is never a target, so an empty query
		// lists only the alternatives.
		if q == "" && sess.ID == m.curSessionID {
			continue
		}
		title := strings.TrimSpace(sess.Title)
		if title == "" {
			title = "(untitled)"
		}
		if _, match := fuzzyScore(strings.ToLower(sess.ID+" "+title), q); !match {
			continue
		}
		// Label the row by title so the picker reads like a transcript list;
		// the short id, model, relative age and a current-session badge fill
		// the description column.
		parts := make([]string, 0, 4)
		if sess.ID == m.curSessionID {
			parts = append(parts, "current")
		}
		parts = append(parts, shortID(sess.ID))
		if sess.Model != "" {
			parts = append(parts, sess.Model)
		}
		if !sess.UpdatedAt.IsZero() {
			parts = append(parts, relativeAge(sess.UpdatedAt, time.Now()))
		}
		items = append(items, menuItem{
			label:     title,
			desc:      strings.Join(parts, " · "),
			value:     sess.ID,
			argChoice: true,
			current:   sess.ID == m.curSessionID,
		})
	}
	if len(items) == 0 {
		return []menuItem{{
			label: "no matching session", desc: "type the full id to resume",
			disabled: true, hint: true,
		}}
	}
	return items
}

// relativeAge renders how long ago t was, for compact list descriptions.
func relativeAge(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	default:
		return t.Local().Format("2006-01-02")
	}
}

// invalidateSessionCache marks the /resume list stale so the next completion
// re-reads the session table. Cached rows stay rendered (stale-while-
// revalidate) until the fresh read lands. The generation bump makes any load
// already in flight discard its pre-change rows when it completes.
func (m *Model) invalidateSessionCache() {
	m.sessionCacheAt = time.Time{}
	m.sessionCacheGen++
}

// maybeLoadSessions starts one background store read for /resume completion
// when the cache is stale. The five-second TTL keeps typing off the database.
func (m *Model) maybeLoadSessions() tea.Cmd {
	if m.sessionLoading || m.sess == nil || m.sess.Opts.Store == nil {
		return nil
	}
	if !strings.HasPrefix(strings.ToLower(m.input.Value()), "/resume ") {
		return nil
	}
	if !m.sessionCacheAt.IsZero() && m.sessionErr == nil && time.Since(m.sessionCacheAt) < sessionCacheTTL {
		return nil
	}
	m.sessionLoading = true
	gen := m.sessionCacheGen
	storeRef := m.sess.Opts.Store
	ctx := m.baseCtx
	return func() tea.Msg {
		// Archived sessions are hidden from /resume; they stay in the
		// database (and FTS search) until the retention prune removes them.
		sessions, err := storeRef.ListVisibleSessions(ctx, 100, 0)
		return sessionsMsg{sessions: sessions, err: err, at: time.Now(), gen: gen}
	}
}

// looksLikeSessionID reports whether s is a canonical 36-character UUID, the
// only form /resume accepts on Enter without a picked candidate.
func looksLikeSessionID(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			hex := c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
			if !hex {
				return false
			}
		}
	}
	return true
}

// fuzzyScore matches query against candidate (both pre-lowered) as a
// subsequence, the way the reference's nucleo matcher does. Prefix matches
// score highest; among subsequences, earlier and more contiguous matches rank
// higher. ok is false when query is not a subsequence of candidate.
func fuzzyScore(candidate, query string) (int, bool) {
	if query == "" {
		return 0, true
	}
	if strings.HasPrefix(candidate, query) {
		return 10000 - len(candidate), true
	}
	q := []rune(query)
	c := []rune(candidate)
	score := 0
	ci := 0
	prev := -2
	for _, qr := range q {
		found := false
		for ; ci < len(c); ci++ {
			if c[ci] != qr {
				continue
			}
			if ci == prev+1 {
				score += 10
			} else {
				score -= ci - prev - 3
			}
			prev = ci
			ci++
			found = true
			break
		}
		if !found {
			return 0, false
		}
	}
	return score - len(c), true
}

// moveMenu walks the selection. Single-step moves wrap around like the
// reference arrow keys; paging clamps at the ends. Group headers and disabled
// rows are skipped.
func (m *Model) moveMenu(delta int) {
	if m.menu == nil || len(m.menu.items) == 0 || delta == 0 {
		return
	}
	items := m.menu.items
	n := len(items)
	step := 1
	if delta < 0 {
		step = -1
	}
	count := delta
	if count < 0 {
		count = -count
	}
	selected := m.menu.selected

	if count == 1 {
		for i := 1; i <= n; i++ {
			cand := ((selected+step*i)%n + n) % n
			if items[cand].selectable() {
				m.menu.selected = cand
				m.menu.scrollToSelection(m.menuRows())
				m.rerender()
				return
			}
		}
		return
	}

	target := selected + delta
	if target < 0 {
		target = 0
	}
	if target >= n {
		target = n - 1
	}
	for i := target; i >= 0 && i < n; i += step {
		if items[i].selectable() {
			target = i
			break
		}
	}
	if !items[target].selectable() {
		return
	}
	m.menu.selected = target
	m.menu.scrollToSelection(m.menuRows())
	m.rerender()
}

// menuRowAt maps a terminal cell to the menu item row drawn there, or -1 when
// the point is outside the open menu's item area.
func (m *Model) menuRowAt(x, y int) int {
	rows := m.menuRows()
	if m.menu == nil || rows <= 0 || x < 0 || x >= m.width {
		return -1
	}
	top := m.layout.jumpY - rows
	if y < top || y >= top+rows {
		return -1
	}
	idx := m.menu.top + (y - top)
	if idx < 0 || idx >= len(m.menu.items) {
		return -1
	}
	return idx
}

// menuKey consumes a key that belongs to an open menu. It returns a command
// only for accept actions (which may send the prompt or switch the model).
func (m *Model) menuKey(stroke string) tea.Cmd {
	rows := m.menuRows()
	if m.menu == nil || rows <= 0 {
		m.menu = nil
		m.rerender()
		return nil
	}
	switch stroke {
	case "up", "ctrl+p", "ctrl+k":
		m.moveMenu(-1)
	case "down", "ctrl+n", "ctrl+j":
		m.moveMenu(1)
	case "pgup", "ctrl+u":
		m.moveMenu(-rows)
	case "pgdown", "ctrl+d":
		m.moveMenu(rows)
	case "tab":
		return m.acceptMenu(false)
	case "enter":
		return m.acceptMenu(true)
	case "right":
		return m.acceptAt(false)
	case ":", "shift+;", "ctrl+l":
		return m.acceptMenu(false)
	case "esc":
		if m.menu.kind == menuAt {
			// Esc cancels the @ completion context: Tab immediately after it
			// must not complete the token it dismissed.
			m.suppressRefAt = m.input.Value()
		}
		if m.menu.kind == menuSlash {
			// Keep the argument panel closed until the text changes again.
			m.argDismissed = m.input.Value()
		}
		m.menu = nil
		m.rerender()
	}
	return nil
}

// acceptMenu applies the selected item. run distinguishes Enter (true) from
// Tab (false, completion only, never executes).
func (m *Model) acceptMenu(run bool) tea.Cmd {
	return m.acceptSelected(run, false, true)
}

// acceptAt accepts the selected @ result without a trailing space and without
// re-opening the menu (the reference's Right key).
func (m *Model) acceptAt(run bool) tea.Cmd {
	return m.acceptSelected(run, true, false)
}

// acceptSelected applies the highlighted row. suppressSpace forces the @
// acceptance to omit its trailing space; reopen re-derives the menu after an
// @ acceptance.
func (m *Model) acceptSelected(run, suppressSpace, reopen bool) tea.Cmd {
	if m.menu == nil || len(m.menu.items) == 0 {
		return nil
	}
	selected := m.menu.selected
	if selected < 0 || selected >= len(m.menu.items) {
		selected = 0
	}
	it := m.menu.items[selected]
	if it.header {
		return nil
	}

	switch m.menu.kind {
	case menuSlash:
		if it.disabled {
			return m.acceptDisabledArg(it, run)
		}
		if it.argChoice {
			return m.acceptArgChoice(it)
		}
		typed := strings.TrimSpace(m.input.Value())
		// Enter executes an exactly typed command that needs no arguments. A
		// unique fuzzy prefix of a command with a dynamic argument source also
		// executes, so "/comp"+Enter runs compress instead of parking the
		// composer in the argument phase; every other partial only completes.
		execute := run && !it.takesArgs && typed == it.label
		if !execute && run && !it.takesArgs && len(m.menu.items) == 1 && strings.HasPrefix(it.label, typed) {
			if spec, ok := slashSpecByName(strings.TrimPrefix(it.label, "/")); ok && spec.argSource != slashArgNone {
				execute = true
			}
		}
		if execute {
			m.input.SetValue(it.label)
			m.menu = nil
			return m.submit()
		}
		m.input.SetValue(it.value)
		refCmd := m.refreshContextCompletion()
		m.menu = nil
		if !run {
			// Tab only completes: do not immediately reopen an argument panel
			// over the command word it just finished.
			m.argDismissed = it.value
		}
		m.refreshMenu() // Enter opens the argument phase when the command has choices
		m.rerender()
		// Enter on /resume must start the session-list read now; the panel
		// otherwise sits on "loading sessions…" until the next keystroke.
		loadCmd := m.maybeLoadSessions()
		switch {
		case refCmd == nil:
			return loadCmd
		case loadCmd == nil:
			return refCmd
		default:
			return tea.Batch(refCmd, loadCmd)
		}

	case menuAt:
		start, end := m.menu.tokenStart, m.menu.tokenEnd
		value := m.input.Value()
		if start < 0 || start > len(value) {
			start = len(value)
		}
		if end < start || end > len(value) {
			end = len(value)
		}
		suffix := " "
		if it.noSpace || suppressSpace {
			suffix = ""
		}
		m.input.SetValue(value[:start] + it.value + suffix + value[end:])
		m.menu = nil
		refCmd := m.refreshContextCompletion()
		if reopen {
			m.refreshMenu()
		}
		m.rerender()
		return refCmd

	case menuModel:
		if !it.selectable() {
			return nil
		}
		return m.chooseModel(it)
	}
	return nil
}

// acceptDisabledArg answers Enter on an informational (disabled) argument row.
// Only the resume source has an escape hatch: an exactly typed UUID resumes
// even when it is not among the cached sessions; everything else is a no-op
// with an explanation.
func (m *Model) acceptDisabledArg(it menuItem, run bool) tea.Cmd {
	if !run || !it.hint {
		return nil
	}
	spec, ok := slashSpecByName(slashName(m.input.Value()))
	if !ok || spec.argSource != slashArgResume {
		return nil
	}
	value := m.input.Value()
	space := strings.IndexAny(value, " \t")
	query := ""
	if space >= 0 {
		query = strings.TrimSpace(value[space+1:])
	}
	if looksLikeSessionID(query) {
		m.input.SetValue("/resume " + query)
		m.argDismissed = ""
		m.menu = nil
		return m.submit()
	}
	m.menu = nil
	m.rerender()
	return m.setToast("not a session id — pick a session (Tab completes), or type the full id")
}

// acceptArgChoice fills one argument suggestion into the composer. Accepting
// never executes the command: Enter and Tab both insert, so a picked session
// cannot wipe the transcript on a stray Enter; a second Enter runs the now
// complete line. The panel stays dismissed for the resulting text so it does
// not reopen over the value that was just accepted.
func (m *Model) acceptArgChoice(it menuItem) tea.Cmd {
	if it.custom {
		m.menu = nil
		m.input.SetValue("/model ")
		m.rerender()
		return nil
	}
	value := m.input.Value()
	start, end := m.menu.tokenStart, m.menu.tokenEnd
	if start < 0 || start > len(value) {
		start = len(value)
	}
	if end < start || end > len(value) {
		end = len(value)
	}
	insert := it.value
	// Completing at the end of the line moves to the next slot; a token
	// replaced mid-line keeps the following text tight.
	if end == len(value) {
		insert += " "
	}
	newValue := value[:start] + insert + value[end:]
	m.input.SetValue(newValue)
	m.argDismissed = newValue
	m.menu = nil
	m.rerender()
	return m.maybeLoadSessions()
}

// openModelMenu shows the /model picker.
func (m *Model) openModelMenu() {
	m.setMenu(menuModel, m.modelMenuItems(), 0, 0)
}

// modelMenuItems lists the current model, the configured fallback and
// auxiliary models, recently used choices, and a custom-entry escape hatch,
// grouped by provider with role badges, the context window and the strongest
// effort level the provider honors. It reads only cached identity and the
// immutable options; the runner is never touched from a render path.
func (m *Model) modelMenuItems() []menuItem {
	type entry struct{ role, provider, model string }
	var entries []entry
	seen := make(map[string]bool)
	add := func(provider, model, role string) {
		model = strings.TrimSpace(model)
		if model == "" {
			return
		}
		provider = strings.TrimSpace(provider)
		if provider == "" {
			provider = m.curProvider
		}
		key := strings.ToLower(provider + "\x00" + model)
		if seen[key] {
			return
		}
		seen[key] = true
		entries = append(entries, entry{role: role, provider: provider, model: model})
	}

	if m.sess != nil && m.sess.Runner != nil {
		add(m.curProvider, m.curModel, "current")
	}
	var cfg *config.Config
	if m.sess != nil {
		cfg = m.sess.Opts.Config
	}
	if cfg != nil {
		if cfg.Fallback.Enabled() {
			provider := cfg.Fallback.Provider
			if provider == "" {
				provider = m.curProvider
			}
			add(provider, cfg.Fallback.Model, "fallback")
		}
		aux := cfg.Auxiliary
		add(aux.Compression.Provider, aux.Compression.Model, "compression")
		add(aux.Title.Provider, aux.Title.Model, "title")
		add(aux.Review.Provider, aux.Review.Model, "review")
	}
	for _, choice := range m.recentModels {
		add(choice.provider, choice.model, "recent")
	}

	var items []menuItem
	lastProvider := "\x00"
	for _, e := range entries {
		if !strings.EqualFold(e.provider, lastProvider) {
			label := e.provider
			if label == "" {
				label = "default provider"
			}
			items = append(items, menuItem{header: true, label: label})
			lastProvider = e.provider
		}
		desc := []string{e.role}
		if cfg != nil {
			if window := cfg.ContextWindowFor(e.provider, e.model); window > 0 {
				desc = append(desc, shortTokens(window)+" ctx")
			}
		}
		desc = append(desc, "effort "+llm.MaxEffort(e.provider, e.model))
		items = append(items, menuItem{
			label:    e.model,
			desc:     strings.Join(desc, " · "),
			value:    modelInsertValue(e.provider, e.model, m.curProvider),
			provider: e.provider,
			model:    e.model,
			current:  e.role == "current",
		})
	}
	items = append(items, menuItem{label: "Custom model…", desc: "type /model <provider>:<model>", value: "/model ", custom: true})
	return items
}

// modelInsertValue renders the composer insertion for a model: qualified with
// the provider when it differs from the active one or the model name itself
// contains a colon.
func modelInsertValue(provider, model, currentProvider string) string {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return model
	}
	if strings.Contains(model, ":") || !strings.EqualFold(provider, strings.TrimSpace(currentProvider)) {
		return provider + ":" + model
	}
	return model
}

// chooseModel applies a model-menu selection through the session's switch
// callback, the same path /model uses.
func (m *Model) chooseModel(it menuItem) tea.Cmd {
	m.menu = nil
	if it.custom {
		m.input.SetValue("/model ")
		m.rerender()
		return nil
	}
	provider := it.provider
	if provider == "" && m.sess.Runner != nil {
		provider = m.curProvider
	}
	switchFn := m.sess.Opts.SwitchModelFn
	if switchFn == nil {
		m.rerender()
		return m.setToast("model switching is not configured")
	}
	if err := switchFn(m.baseCtx, provider, it.model); err != nil {
		m.rerender()
		return m.setToast("✗ " + err.Error())
	}
	// A window override belongs to the model it was set for: picking a model
	// from the list must clear it and refresh the cached provider/model/effort
	// labels, exactly like the /model command handler does.
	var clearErr error
	if m.sess.Runner != nil {
		clearErr = m.sess.Runner.SetContextWindowOverride(0)
	}
	m.rememberModel(provider, it.model)
	m.refreshStats()
	m.rerender()
	if clearErr != nil {
		return m.setToast("model → " + it.label + " (could not clear window override: " + clearErr.Error() + ")")
	}
	return m.setToast("model → " + it.label)
}

// rememberModel keeps a small most-recently-used list for the picker.
func (m *Model) rememberModel(provider, model string) {
	kept := make([]modelChoice, 0, len(m.recentModels)+1)
	kept = append(kept, modelChoice{provider: provider, model: model})
	for _, choice := range m.recentModels {
		if choice.provider == provider && choice.model == model {
			continue
		}
		kept = append(kept, choice)
	}
	if len(kept) > 5 {
		kept = kept[:5]
	}
	m.recentModels = kept
}
