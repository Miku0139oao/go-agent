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
// suggestions, 6 completion rows, 8 model rows).
func (k menuKind) maxRows() int {
	switch k {
	case menuAt:
		return 6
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
	// noArgs marks slash commands that run without arguments, so accepting
	// them can send immediately.
	noArgs bool
	// noSpace suppresses the trailing space after an @ completion, so
	// accepting a directory keeps drilling into it.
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

// menuTopRule draws the panel's top border with the item count at the right,
// the way the reference chrome does.
func (m *Model) menuTopRule(width, count int) string {
	hint := fmt.Sprintf("%d", count)
	if width > ansi.StringWidth(hint)+2 {
		return m.pal.border.Render(strings.Repeat("─", width-ansi.StringWidth(hint)-1)) +
			m.pal.faint.Render(hint) + " "
	}
	return m.pal.border.Render(strings.Repeat("─", width))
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
	lines = append(lines, m.menuTopRule(width, len(items)))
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

// setMenu reconciles the open menu with a freshly computed item list. The
// selection sticks to the same label across filter changes, mirroring the
// reference dropdown; a different menu kind starts from the top.
func (m *Model) setMenu(kind menuKind, items []menuItem, tokenStart int) {
	if len(items) == 0 {
		m.menu = nil
		return
	}
	sig := menuSignature(kind, items)
	switch {
	case m.menu == nil || m.menu.kind != kind:
		m.menu = &menuState{kind: kind, selected: 0, top: 0, sig: sig, items: items, tokenStart: tokenStart}
	default:
		if m.menu.sig != sig {
			prev := ""
			if m.menu.selected >= 0 && m.menu.selected < len(m.menu.items) {
				prev = m.menu.items[m.menu.selected].label
			}
			selected := 0
			for i := range items {
				if items[i].label == prev {
					selected = i
					break
				}
			}
			m.menu.selected = selected
			m.menu.top = 0
			m.menu.sig = sig
			m.menu.items = items
		}
		m.menu.tokenStart = tokenStart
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
				label:  "/" + spec.name,
				desc:   spec.summary,
				value:  "/" + spec.name + " ",
				noArgs: !strings.Contains(spec.usage, "<"),
			})
		}
		m.setMenu(menuSlash, items, 0)
		return
	}
	if m.refActive {
		start, _, _, ok := completionToken(m.input.Value())
		if ok && len(m.refHints) > 0 {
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
					noSpace: cand.IsDir,
				})
			}
			m.setMenu(menuAt, items, start)
			return
		}
	}
	m.menu = nil
}

// moveMenu walks the selection, clamped at both ends.
func (m *Model) moveMenu(delta int) {
	if m.menu == nil || len(m.menu.items) == 0 {
		return
	}
	selected := m.menu.selected + delta
	if selected < 0 {
		selected = 0
	}
	if selected >= len(m.menu.items) {
		selected = len(m.menu.items) - 1
	}
	m.menu.selected = selected
	m.menu.scrollToSelection(m.menuRows())
	m.rerender()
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
	case "up", "ctrl+p":
		m.moveMenu(-1)
	case "down", "ctrl+n":
		m.moveMenu(1)
	case "pgup":
		m.moveMenu(-rows)
	case "pgdown":
		m.moveMenu(rows)
	case "tab":
		return m.acceptMenu(false)
	case "enter":
		return m.acceptMenu(true)
	case "esc":
		m.menu = nil
		m.rerender()
	}
	return nil
}

// acceptMenu applies the selected item. run distinguishes Enter (true) from
// Tab (false, completion only, never executes).
func (m *Model) acceptMenu(run bool) tea.Cmd {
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
		typed := strings.TrimSpace(m.input.Value())
		m.menu = nil
		if run && typed == it.label {
			m.input.SetValue(it.label)
			return m.submit()
		}
		m.input.SetValue(it.value)
		refCmd := m.refreshContextCompletion()
		if run && it.noArgs {
			return tea.Batch(m.submit(), refCmd)
		}
		// Tab, or a command that takes arguments: complete the text and let
		// the user keep typing.
		m.refreshMenu()
		m.rerender()
		return refCmd

	case menuAt:
		start := m.menu.tokenStart
		value := m.input.Value()
		if start < 0 || start > len(value) {
			start = len(value)
		}
		suffix := " "
		if it.noSpace {
			suffix = ""
		}
		m.input.SetValue(value[:start] + it.value + suffix)
		m.menu = nil
		refCmd := m.refreshContextCompletion()
		m.refreshMenu()
		m.rerender()
		return refCmd

	case menuModel:
		return m.chooseModel(it)
	}
	return nil
}

// openModelMenu shows the /model picker.
func (m *Model) openModelMenu() {
	m.setMenu(menuModel, m.modelMenuItems(), 0)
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
	if runner := m.sess.Runner; runner != nil {
		currentProvider = runner.ProviderName()
		add(currentProvider, runner.ModelName(), "current")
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
		provider = m.sess.Runner.ProviderName()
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
