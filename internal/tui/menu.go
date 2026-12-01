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

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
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

	// model menu payload
	provider string
	model    string
	custom   bool
}

type menuState struct {
	kind       menuKind
	items      []menuItem
	selected   int
	top        int
	sig        string
	tokenStart int
	// tokenEnd is the byte offset just past the token being completed.
	tokenEnd int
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
// background fill and the scrollbar cell.
func (m *Model) menuRow(it menuItem, selected bool, labelCol, rowWidth int, scrollbar, thumb bool) string {
	bg := m.pal.bandBg
	if selected {
		bg = m.pal.menuSelBg
	}
	bgStyle := lipgloss.NewStyle().Background(bg)

	prefix := "  "
	prefixStyle := bgStyle
	if selected {
		prefix = "❯ "
		prefixStyle = m.pal.accent.Bold(true).Background(bg)
	}
	label := ansi.Truncate(it.label, labelCol, "…")
	labelStyle := lipgloss.NewStyle().Background(bg)
	if selected {
		labelStyle = labelStyle.Bold(true)
	}

	var b strings.Builder
	b.WriteString(prefixStyle.Render(prefix))
	b.WriteString(labelStyle.Render(label))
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

// menuLines renders the full panel (top rule, items, bottom rule), or nil when
// there is nothing to show.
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
	labelCol := 1
	for _, it := range items {
		if w := ansi.StringWidth(it.label); w <= 40 && w > labelCol {
			labelCol = w
		}
	}
	if cap := rowWidth * 3 / 5; labelCol > cap {
		labelCol = cap
	}

	lines := make([]string, 0, rows+2)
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
	lines = append(lines, m.pal.border.Render(strings.Repeat("─", width)))
	return lines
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
	if len(items) == 0 {
		m.menu = nil
		return
	}
	sig := menuSignature(kind, items)
	switch {
	case m.menu == nil || m.menu.kind != kind:
		m.menu = &menuState{kind: kind, selected: 0, top: 0, sig: sig, items: items, tokenStart: tokenStart, tokenEnd: tokenEnd}
	default:
		if m.menu.sig != sig {
			m.menu.selected = 0
			m.menu.top = 0
			m.menu.sig = sig
			m.menu.items = items
		}
		m.menu.tokenStart = tokenStart
		m.menu.tokenEnd = tokenEnd
	}
	if m.menu.selected >= len(items) {
		m.menu.selected = len(items) - 1
	}
	if m.menu.selected < 0 {
		m.menu.selected = 0
	}
	m.menu.scrollToSelection(m.menuRows())
}

func menuSignature(kind menuKind, items []menuItem) string {
	var b strings.Builder
	b.WriteByte(byte('a' + kind))
	for _, it := range items {
		b.WriteString(it.label)
		b.WriteByte(0)
	}
	return b.String()
}

// refreshMenu derives the completion menu from the composer text. Model
// pickers are modal and stay open until Esc or a selection.
func (m *Model) refreshMenu() {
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
				takesArgs: slashTakesArgs(spec),
			})
		}
		m.setMenu(menuSlash, items, 0, 0)
		return
	}
	if items, start, end, ok := m.slashArgMenu(); ok {
		m.setMenu(menuSlash, items, start, end)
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
// argument phase instead of running it. Commands with enumerated choices
// (/effort, /yolo, ...) always enter the phase; commands whose required
// arguments have no suggestions (/resume, /steer) complete to "/name " and
// leave the dropdown closed.
func slashTakesArgs(spec slashSpec) bool {
	return len(slashArgChoices(spec)) > 0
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

// slashArgMenu derives the argument-completion menu for the command being
// typed: the token under the cursor is fuzzy-matched against the command's
// advertised choices.
func (m *Model) slashArgMenu() (items []menuItem, tokenStart, tokenEnd int, ok bool) {
	value := m.input.Value()
	if !strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\n") {
		return nil, 0, 0, false
	}
	space := strings.IndexAny(value, " \t")
	if space < 0 {
		return nil, 0, 0, false
	}
	name := strings.ToLower(value[1:space])
	var spec slashSpec
	found := false
	for _, candidate := range slashRegistry() {
		if candidate.name == name {
			spec, found = candidate, true
			break
		}
	}
	if !found {
		return nil, 0, 0, false
	}
	choices := slashArgChoices(spec)
	if len(choices) == 0 {
		return nil, 0, 0, false
	}

	cursor := m.composerCursor()
	start := space + 1
	for i := space + 1; i < cursor; i++ {
		if value[i] == ' ' || value[i] == '\t' {
			start = i + 1
		}
	}
	end := cursor
	for end < len(value) && value[end] != ' ' && value[end] != '\t' && value[end] != '\n' {
		end++
	}
	cur := strings.ToLower(value[start:cursor])
	for _, choice := range choices {
		if _, match := fuzzyScore(strings.ToLower(choice), cur); !match {
			continue
		}
		items = append(items, menuItem{label: choice, desc: "", value: choice + " ", argChoice: true})
	}
	if len(items) == 0 {
		return nil, 0, 0, false
	}
	return items, start, end, true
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
// reference arrow keys; paging clamps at the ends.
func (m *Model) moveMenu(delta int) {
	if m.menu == nil || len(m.menu.items) == 0 {
		return
	}
	n := len(m.menu.items)
	selected := m.menu.selected + delta
	if delta == 1 || delta == -1 {
		selected = ((selected % n) + n) % n
	} else {
		if selected < 0 {
			selected = 0
		}
		if selected >= n {
			selected = n - 1
		}
	}
	m.menu.selected = selected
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

	switch m.menu.kind {
	case menuSlash:
		if it.argChoice {
			value := m.input.Value()
			start, end := m.menu.tokenStart, m.menu.tokenEnd
			if start < 0 || start > len(value) {
				start = len(value)
			}
			if end < start || end > len(value) {
				end = len(value)
			}
			m.input.SetValue(value[:start] + it.value + value[end:])
			m.menu = nil
			m.refreshMenu()
			m.rerender()
			return nil
		}
		typed := strings.TrimSpace(m.input.Value())
		// Enter executes only an exactly typed command that needs no
		// arguments; anything else is just completed into the composer.
		if run && typed == it.label && !it.takesArgs {
			m.input.SetValue(it.label)
			m.menu = nil
			return m.submit()
		}
		m.input.SetValue(it.value)
		refCmd := m.refreshContextCompletion()
		m.menu = nil
		m.refreshMenu() // opens the argument phase when the command has choices
		m.rerender()
		return refCmd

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
		return m.chooseModel(it)
	}
	return nil
}

// openModelMenu shows the /model picker.
func (m *Model) openModelMenu() {
	m.setMenu(menuModel, m.modelMenuItems(), 0, 0)
}

// modelMenuItems lists the current model, the configured fallback and
// auxiliary models, recently used choices, and a custom-entry escape hatch.
func (m *Model) modelMenuItems() []menuItem {
	var items []menuItem
	seen := make(map[string]bool)
	add := func(provider, model, role string) {
		model = strings.TrimSpace(model)
		if model == "" {
			return
		}
		provider = strings.TrimSpace(provider)
		key := provider + "\x00" + model
		if seen[key] {
			return
		}
		seen[key] = true
		desc := role
		if provider != "" {
			desc = role + " · " + provider
		}
		items = append(items, menuItem{label: model, desc: desc, provider: provider, model: model})
	}

	currentProvider := ""
	if m.sess.Runner != nil {
		// Read the cached identity: refreshMenu can run while a turn holds the
		// runner mutex, and calling the runner here would freeze the UI.
		currentProvider = m.curProvider
		add(currentProvider, m.curModel, "current")
	}
	if cfg := m.sess.Opts.Config; cfg != nil {
		if cfg.Fallback.Enabled() {
			provider := cfg.Fallback.Provider
			if provider == "" {
				provider = currentProvider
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
	items = append(items, menuItem{label: "Custom model…", desc: "type /model <provider>:<model>", custom: true})
	return items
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
	m.rememberModel(provider, it.model)
	m.rerender()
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
