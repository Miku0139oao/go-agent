package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/clipboard"
	"github.com/Miku0139oao/go-agent/internal/curator"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/toolfmt"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// ---------------------------------------------------------------------------
// messages
// ---------------------------------------------------------------------------

// agentEventMsg carries one streaming event from a turn goroutine.
type agentEventMsg struct{ ev agent.Event }

// agentBatchMsg carries a drained batch of streaming events. tail holds a
// non-event message (turnDoneMsg) that was consumed while draining, so channel
// ordering is preserved.
type agentBatchMsg struct {
	events []agent.Event
	tail   tea.Msg
}

// streamFlushMsg is the throttled render tick for streaming deltas.
type streamFlushMsg struct{}

// turnDoneMsg reports the end of a turn.
type turnDoneMsg struct {
	result *agent.TurnResult
	err    error
}

// approvalMsg hands one approval request from the approval bridge to Update.
type approvalMsg struct{ req approvalRequest }

// curatorTickMsg fires the idle-curation check.
type curatorTickMsg struct{}

// curatorDoneMsg reports the outcome of an idle curation pass.
type curatorDoneMsg struct {
	result curator.Result
	err    error
}

// steerExpandedMsg reports the outcome of an async @url redirect expansion.
type steerExpandedMsg struct {
	notices  []string
	ok       bool
	guidance string
}

// slashResultMsg carries the outcome of an asynchronous slash command.
type slashResultMsg struct {
	output string
	quit   bool
	err    error
}

// refIndexMsg delivers the asynchronously built @ completion index.
type refIndexMsg struct{ idx *refIndex }

// toastExpireMsg clears a transient footer message.
type toastExpireMsg struct{ seq int }

// pasteImageMsg carries the outcome of an asynchronous clipboard read.
type pasteImageMsg struct {
	part llm.ImagePart
	err  error
}

// attachmentName is the display name for a pasted image in markers and toasts.
func attachmentName(part llm.ImagePart) string {
	if name := strings.TrimSpace(part.Filename); name != "" {
		return name
	}
	return "image"
}

// shortBytes renders a byte count compactly for status toasts.
func shortBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

// pasteClipboardImage reads the clipboard on a goroutine so the UI keeps
// painting; the result arrives as pasteImageMsg.
func (m *Model) pasteClipboardImage() tea.Cmd {
	read := m.readClipboardImage
	if read == nil {
		return m.setToast("✗ clipboard images are not supported here")
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.baseCtx, 5*time.Second)
		defer cancel()
		part, err := read(ctx)
		if err != nil {
			return pasteImageMsg{err: err}
		}
		return pasteImageMsg{part: part}
	}
}

// approvalRequest is one pending decision. The tool goroutine blocks on reply.
type approvalRequest struct {
	req   tools.ApprovalRequest
	reply chan tools.ApprovalDecision
}

// ---------------------------------------------------------------------------
// approval bridge
// ---------------------------------------------------------------------------

// approvalBridge adapts the TUI's message loop to tools.ApprovalHandler. The
// tool goroutine posts a request and waits; Update resolves it from the modal.
type approvalBridge struct {
	requests chan approvalRequest
	done     <-chan struct{}
}

func (b *approvalBridge) RequestApproval(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	reply := make(chan tools.ApprovalDecision, 1)
	select {
	case b.requests <- approvalRequest{req: req, reply: reply}:
	case <-ctx.Done():
		return tools.DecisionDeny, ctx.Err()
	case <-b.done:
		return tools.DecisionDeny, errors.New("tui: approval bridge closed")
	}
	select {
	case decision := <-reply:
		return decision, nil
	case <-ctx.Done():
		return tools.DecisionDeny, ctx.Err()
	case <-b.done:
		return tools.DecisionDeny, errors.New("tui: approval bridge closed")
	}
}

// ---------------------------------------------------------------------------
// focus and activity
// ---------------------------------------------------------------------------

// focusArea says whether the keyboard drives the composer or the scrollback.
type focusArea int

const (
	focusPrompt focusArea = iota
	focusScrollback
)

// activityPhase drives the streaming status label.
type activityPhase int

const (
	phaseIdle activityPhase = iota
	phaseThinking
	phaseTool
	phaseResponding
)

// ---------------------------------------------------------------------------
// layout
// ---------------------------------------------------------------------------

type layout struct {
	viewportY      int
	viewportHeight int

	statusY      int
	statusHeight int

	jumpY      int
	jumpHeight int

	composerY      int
	composerHeight int

	footerY int
}

// ---------------------------------------------------------------------------
// Model
// ---------------------------------------------------------------------------

// Model is the Bubble Tea v2 model for the interactive interface. It is
// exported (with NewModel) so tests can drive Update/View without a terminal.
type Model struct {
	baseCtx context.Context
	sess    *Session
	pal     *palette

	width, height int
	layout        layout

	viewport viewport.Model
	input    textarea.Model
	spin     spinner.Model

	items           []*block
	activeAssistant *block
	activeThinking  *block
	// turnStarts is a stack of items indices where each turn began; consecutive
	// /undo and /retry commands pop back cleanly.
	turnStarts []int

	busy        bool
	cancelTurn  context.CancelFunc
	interrupted bool
	sawError    bool
	wg          sync.WaitGroup

	// Idle curator: active only when Options.Curator is set and
	// skills.curate.idle_minutes > 0. lastActivity/lastCuratorAt throttle the
	// trigger so a pass runs at most once per idle window.
	curator       *curator.Curator
	curatorIdle   time.Duration
	lastActivity  time.Time
	lastCuratorAt time.Time

	events    chan tea.Msg
	approvals chan approvalRequest

	pendingApproval *approvalRequest
	approvalQueue   []approvalRequest
	slashPending    bool
	// queuedSlashes holds slash commands submitted while a turn was in
	// flight; the turn's completion runs them in order once the runner is
	// free, so a single Enter is enough. interrupt clears it.
	queuedSlashes []string

	// skillCmds caches the installed skills as slash commands; the loader
	// scans the disk, so the completion menu cannot re-list per keystroke.
	// Invalidated whenever a turn or slash command may have changed the set,
	// and refreshed after skillCmdsTTL to catch external installs.
	skillCmds      []skills.Command
	skillCmdsValid bool
	skillCmdsAt    time.Time

	history   []string
	histIndex int

	// scrollback focus, selection and block actions
	focus       focusArea
	selected    int
	fullscreen  bool
	raw         bool
	showKeys    bool
	expandTools bool
	follow      bool

	// per-block line spans recorded by renderContent, for mouse hits
	blockTops    []int
	blockHeights []int

	// streaming status
	phase      activityPhase
	phaseStart time.Time
	phaseTool  string
	turnStart  time.Time
	turnTokens int

	// transient toast shown in the status row
	toast    string
	toastSeq int

	refIdx      *refIndex
	refHints    []refCandidate
	refActive   bool
	refIndexing bool
	// urlFetch fetches @url: pages through the TUI-owned web_extract
	// instance; nil disables @url (web access off).
	urlFetch func(context.Context, string) (string, error)
	// suppressRefAt holds the composer value for which Esc dismissed the @
	// popup; Tab must not complete until the text changes.
	suppressRefAt string

	// completion menu (slash commands, @ references, model picker)
	menu         *menuState
	recentModels []modelChoice
	// argDismissed holds the composer text for which an argument completion
	// was just accepted or dismissed; the panel stays closed until it changes.
	argDismissed string

	// /resume completion cache: the session table is read asynchronously and
	// the last 100 rows are reused for a few seconds of typing. sessionCacheGen
	// is bumped by invalidateSessionCache so an in-flight read started before
	// a change cannot repopulate the cache with pre-change rows.
	sessionCache    []*store.Session
	sessionCacheAt  time.Time
	sessionCacheGen int
	sessionLoading  bool
	sessionErr      error
	curSessionID    string

	// images attached to the next turn (Alt+V pastes from the clipboard)
	pendingImages []llm.ImagePart
	// readClipboardImage is injectable so tests never touch the real clipboard.
	readClipboardImage func(context.Context) (llm.ImagePart, error)

	// render bookkeeping: contentSig keys the last transcript written to the
	// viewport, and the stream fields throttle rerenders while deltas arrive.
	contentSig         uint64
	transcriptGen      uint64
	paletteGen         uint64
	streamDirty        bool
	streamFlushPending bool

	lastCtrlC time.Time

	usage    llm.Usage
	stats    agent.SessionStats
	hasStats bool
	// modelLabel is the composer's cached "model (effort)" text. View must
	// never call runner methods: RunTurnWithMedia holds the runner mutex for
	// the whole turn, so reading it from the render path freezes the UI.
	modelLabel string
	// curProvider/curModel/effortLevel cache the active model identity for the
	// composer and slash completion, for the same reason as modelLabel.
	// effortRaw keeps the runner's explicit value ("off" included) so the
	// effort menu can tell "provider default" apart from an explicit "off".
	curProvider string
	curModel    string
	effortLevel string
	effortRaw   string
	// windowTokens is the context window for the session's provider/model and
	// compressThreshold the effective compression trigger, both resolved in
	// refreshStats for the same reason.
	windowTokens      int
	compressThreshold float64
	// contextTokens is the provider-reported prompt size of the most recent
	// model call (live context occupancy), unlike the cumulative session
	// totals.
	contextTokens int
}

// NewModel builds the interactive model. ctx bounds background work (turn
// goroutines, approval waits).
func NewModel(ctx context.Context, opts Options) *Model {
	if ctx == nil {
		ctx = context.Background()
	}
	m := &Model{
		baseCtx:   ctx,
		sess:      NewSession(opts),
		events:    make(chan tea.Msg, 1024),
		approvals: make(chan approvalRequest, 32),
		width:     80,
		height:    24,
		follow:    true,
		selected:  -1,
	}
	m.pal = newPalette(true)
	m.spin = spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(m.pal.accent))
	m.readClipboardImage = func(ctx context.Context) (llm.ImagePart, error) {
		img, err := clipboard.ReadImage(ctx)
		if err != nil {
			return llm.ImagePart{}, err
		}
		return llm.ImagePart{MIMEType: img.MIMEType, Filename: img.Filename, Data: img.Data}, nil
	}

	m.viewport = viewport.New(viewport.WithWidth(80), viewport.WithHeight(20))
	m.viewport.SoftWrap = false // lines are pre-wrapped, so block spans stay exact
	m.viewport.FillHeight = true
	m.viewport.MouseWheelEnabled = true

	m.input = textarea.New()
	m.input.Prompt = "❯ "
	m.input.Placeholder = "Ask anything — Enter sends, Shift+Enter adds a line"
	m.input.ShowLineNumbers = false
	m.input.DynamicHeight = true
	m.input.MinHeight = 1
	m.input.MaxHeight = 6
	keyMap := textarea.DefaultKeyMap()
	keyMap.InsertNewline = key.NewBinding(
		key.WithKeys("shift+enter", "alt+enter", "ctrl+j"),
		key.WithHelp("shift+enter", "newline"),
	)
	m.input.KeyMap = keyMap
	m.applyComposerStyles()
	m.syncComposerPlaceholder()
	m.syncComposerFocus()

	m.curator = opts.Curator
	if m.curator != nil && opts.Config != nil && opts.Config.Skills.Curate.IdleMinutes > 0 {
		m.curatorIdle = time.Duration(opts.Config.Skills.Curate.IdleMinutes) * time.Minute
		now := time.Now()
		m.lastActivity = now
		m.lastCuratorAt = now
	}
	m.urlFetch = newURLExtract(opts.Config)

	m.refreshStats()
	m.rerender()
	return m
}

// Init implements tea.Model.
func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.waitApproval(), func() tea.Msg { return tea.RequestBackgroundColor() }}
	if m.curatorIdle > 0 && m.curator != nil {
		cmds = append(cmds, m.curatorTick())
	}
	return tea.Batch(cmds...)
}

// curatorTick re-arms the 30-second idle check.
func (m *Model) curatorTick() tea.Cmd {
	return tea.Tick(30*time.Second, func(time.Time) tea.Msg { return curatorTickMsg{} })
}

// runCurator starts one idle curation pass off the UI thread.
func (m *Model) runCurator() tea.Cmd {
	cur := m.curator
	ctx := m.baseCtx
	return func() tea.Msg {
		result, err := cur.Run(ctx, curator.RunOptions{Trigger: curator.TriggerIdle})
		return curatorDoneMsg{result: result, err: err}
	}
}

// View implements tea.Model.
func (m *Model) View() tea.View {
	body := m.viewport.View()
	if m.pendingApproval != nil {
		height := m.layout.viewportHeight
		if height < 1 {
			height = 1
		}
		body = lipgloss.Place(max(20, m.width), height, lipgloss.Center, lipgloss.Center, m.approvalView())
	} else if m.showKeys {
		height := m.layout.viewportHeight
		if height < 1 {
			height = 1
		}
		body = lipgloss.Place(max(20, m.width), height, lipgloss.Center, lipgloss.Center, m.shortcutsView())
	}

	status := m.statusView()
	jump := m.jumpView()
	if overlay := m.overlayLines(); len(overlay) > 0 {
		// The panel floats directly above the composer: its bottom rows take
		// over the status and jump rows, and anything taller overlays the
		// bottom of the transcript. The viewport height is untouched, so
		// opening a menu never reflows the conversation.
		below := min(2, len(overlay))
		switch below {
		case 2:
			status = overlay[len(overlay)-2]
			jump = overlay[len(overlay)-1]
		case 1:
			jump = overlay[len(overlay)-1]
		}
		if spill := overlay[:len(overlay)-below]; len(spill) > 0 {
			if lines := strings.Split(body, "\n"); len(lines) > 0 {
				if len(spill) > len(lines) {
					spill = spill[len(spill)-len(lines):]
				}
				copy(lines[len(lines)-len(spill):], spill)
				body = strings.Join(lines, "\n")
			}
		}
	}

	sections := []string{m.headerView(), body, status, jump}
	sections = append(sections, m.composerView()...)
	sections = append(sections, m.footerView())
	content := strings.Join(sections, "\n")

	view := tea.NewView(content)
	view.AltScreen = true
	view.WindowTitle = "go-agent"
	view.MouseMode = tea.MouseModeCellMotion
	if m.pendingApproval == nil && !m.showKeys && m.focus == focusPrompt {
		if cursor := m.input.Cursor(); cursor != nil {
			cursor.Position.Y += m.layout.composerY + 1
			cursor.Position.X += 2
			view.Cursor = cursor
		}
	}
	return view
}

// Update implements tea.Model.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.rerender()
		return m, nil

	case tea.BackgroundColorMsg:
		m.pal = newPalette(msg.IsDark())
		m.applyComposerStyles()
		m.spin.Style = m.pal.accent
		m.paletteGen++
		m.invalidateBlockCaches()
		m.contentSig = 0
		m.rerender()
		return m, nil

	case spinner.TickMsg:
		if !m.busy {
			return m, nil
		}
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		// Running tool cards show coarse elapsed labels. Only a bucket change
		// touches the transcript; the spinner frame alone never re-renders it.
		if m.updateRunningElapsed(time.Now()) {
			m.rerender()
		}
		return m, cmd

	case agentEventMsg:
		cmd := m.applyEvents([]agent.Event{msg.ev})
		return m, tea.Batch(m.waitEvent(), cmd)

	case agentBatchMsg:
		cmd := m.applyEvents(msg.events)
		if msg.tail != nil {
			_, tailCmd := m.Update(msg.tail)
			return m, tea.Batch(cmd, tailCmd)
		}
		return m, tea.Batch(m.waitEvent(), cmd)

	case streamFlushMsg:
		m.streamFlushPending = false
		if m.streamDirty {
			m.streamDirty = false
			m.rerender()
		}
		return m, nil

	case turnDoneMsg:
		m.finishTurn(msg)
		m.rerender()
		return m, m.drainQueuedSlashes()

	case approvalMsg:
		m.approvalQueue = append(m.approvalQueue, msg.req)
		if m.pendingApproval == nil && len(m.approvalQueue) > 0 {
			next := m.approvalQueue[0]
			m.approvalQueue = m.approvalQueue[1:]
			m.pendingApproval = &next
		}
		m.syncComposerFocus()
		m.rerender()
		return m, m.waitApproval()

	case slashResultMsg:
		m.slashPending = false
		// /compress and /goal ran off the UI thread and may have rotated the
		// session; the cached /resume list cannot be trusted afterwards.
		m.invalidateSessionCache()
		if msg.output != "" {
			m.appendNotice(msg.output)
		}
		if msg.err != nil {
			m.appendNotice("✗ " + msg.err.Error())
		}
		m.refreshStats()
		m.rerender()
		if msg.quit {
			return m, tea.Quit
		}
		return m, m.drainQueuedSlashes()

	case toastExpireMsg:
		if msg.seq == m.toastSeq {
			m.toast = ""
			m.rerender()
		}
		return m, nil

	case curatorTickMsg:
		if m.curator == nil || m.curatorIdle <= 0 {
			return m, nil
		}
		now := time.Now()
		cmd := m.curatorTick()
		if !m.busy &&
			now.Sub(m.lastActivity) >= m.curatorIdle &&
			now.Sub(m.lastCuratorAt) >= m.curatorIdle {
			m.lastCuratorAt = now
			return m, tea.Batch(cmd, m.runCurator())
		}
		return m, cmd

	case curatorDoneMsg:
		if msg.err != nil {
			if !errors.Is(msg.err, curator.ErrBusy) && !errors.Is(msg.err, curator.ErrClosed) &&
				!errors.Is(msg.err, context.Canceled) {
				m.appendNotice("⊘ curator: " + msg.err.Error())
				m.rerender()
			}
			return m, nil
		}
		if changed := msg.result.Archived + msg.result.MarkedStale + msg.result.ClearedStale + msg.result.ArchiveFailed; changed > 0 {
			m.appendNotice(fmt.Sprintf("⊕ curator: archived %d, marked stale %d",
				msg.result.Archived, msg.result.MarkedStale))
			m.rerender()
		}
		return m, nil

	case steerExpandedMsg:
		for _, notice := range msg.notices {
			m.appendNotice(notice)
		}
		if !msg.ok {
			m.appendNotice("could not redirect — the turn already finished or is shutting down")
		} else {
			m.appendNotice("↳ redirecting the active turn: " + clipLine(msg.guidance, 100))
		}
		m.follow = true
		m.rerender()
		return m, nil

	case sessionsMsg:
		if msg.gen != m.sessionCacheGen {
			// The read started before a session-changing command; its rows are
			// stale by construction. Release the latch, drop the rows, and
			// start a fresh read if the /resume panel is still open.
			m.sessionLoading = false
			return m, m.maybeLoadSessions()
		}
		m.sessionLoading = false
		m.sessionCacheAt = msg.at
		m.sessionErr = msg.err
		if msg.err == nil {
			m.sessionCache = msg.sessions
		}
		m.refreshMenu()
		m.rerender()
		return m, nil

	case pasteImageMsg:
		if msg.err != nil {
			return m, m.setToast("✗ clipboard: " + msg.err.Error())
		}
		if len(msg.part.Data) == 0 {
			return m, m.setToast("✗ clipboard: the image is empty")
		}
		m.pendingImages = append(m.pendingImages, msg.part)
		m.rerender()
		return m, m.setToast("attached " + attachmentName(msg.part) + " (" + shortBytes(len(msg.part.Data)) + ")")

	case tea.MouseWheelMsg:
		if idx := m.menuRowAt(msg.X, msg.Y); idx >= 0 {
			delta := 1
			if msg.Button == tea.MouseWheelUp {
				delta = -1
			}
			m.moveMenu(delta)
			return m, nil
		}
		m.viewport, _ = m.viewport.Update(msg)
		m.follow = m.viewport.AtBottom()
		return m, nil

	case tea.MouseClickMsg:
		return m.handleClick(msg)

	case tea.PasteMsg:
		m.lastActivity = time.Now()
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		refCmd := m.refreshContextCompletion()
		m.refreshMenu()
		m.rerender()
		return m, tea.Batch(cmd, refCmd, m.maybeLoadSessions())

	case refIndexMsg:
		m.refIndexing = false
		m.refIdx = msg.idx
		if tok, ok := completionTokenAt(m.input.Value(), m.composerCursor()); ok {
			m.refHints = m.refIdx.match(tok.Query, maxRefCandidates)
		} else {
			m.refHints = nil
		}
		m.refreshMenu()
		m.rerender()
		return m, nil

	case tea.KeyPressMsg:
		m.lastActivity = time.Now()
		return m.handleKey(msg)
	}
	return m, nil
}

// handleClick selects a block under the pointer, focuses the composer when
// its box is clicked, and jumps to the latest output from the arrow row.
func (m *Model) handleClick(msg tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	if m.pendingApproval != nil {
		return m, nil
	}
	if m.showKeys {
		m.showKeys = false
		m.syncComposerFocus()
		m.rerender()
		return m, nil
	}
	if m.menu != nil {
		// The panel floats over the transcript; clicks land on its rows and
		// never select the block hidden underneath it.
		if idx := m.menuRowAt(msg.X, msg.Y); idx >= 0 && msg.Button == tea.MouseLeft {
			m.menu.selected = idx
			m.menu.scrollToSelection(m.menuRows())
			return m, m.acceptMenu(false)
		}
		m.rerender()
		return m, nil
	}
	x, y := msg.X, msg.Y
	_ = x
	if m.layout.composerHeight > 0 && y >= m.layout.composerY && y < m.layout.composerY+m.layout.composerHeight {
		m.focus = focusPrompt
		m.rerender()
		return m, nil
	}
	if y == m.layout.jumpY {
		m.follow = true
		m.viewport.GotoBottom()
		m.rerender()
		return m, nil
	}
	if m.fullscreen {
		return m, nil
	}
	if y >= m.layout.viewportY && y < m.layout.viewportY+m.layout.viewportHeight {
		line := m.viewport.YOffset() + (y - m.layout.viewportY)
		if idx := m.blockAtLine(line); idx >= 0 {
			m.focus = focusScrollback
			m.selected = idx
			m.follow = false
			m.rerender()
			m.ensureSelectionVisible()
		}
	}
	return m, nil
}

// blockAtLine maps a rendered content line to the block covering it.
func (m *Model) blockAtLine(line int) int {
	for i := len(m.blockTops) - 1; i >= 0; i-- {
		if i >= len(m.blockHeights) {
			continue
		}
		if line >= m.blockTops[i] && line < m.blockTops[i]+m.blockHeights[i] {
			return i
		}
	}
	return -1
}

// handleKey processes one key press.
func (m *Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	stroke := msg.String()

	if isCtrlDot(msg) {
		if m.pendingApproval == nil {
			m.showKeys = !m.showKeys
			if m.showKeys {
				m.menu = nil
			}
			m.syncComposerFocus()
			m.rerender()
		}
		return m, nil
	}
	if m.showKeys {
		if stroke == "esc" || stroke == "q" || stroke == "enter" {
			m.showKeys = false
			m.syncComposerFocus()
			m.rerender()
		}
		return m, nil
	}

	if m.pendingApproval != nil {
		switch stroke {
		case "y":
			m.resolveApproval(tools.DecisionAllowOnce)
		case "a", "A":
			m.resolveApproval(tools.DecisionAllowSession)
		case "Y":
			// Shift+Y is the button form of /yolo: every future command runs
			// without asking (the guard is this chat's guard).
			m.resolveApproval(tools.DecisionAllowAlways)
		case "n", "N", "esc", "ctrl+c":
			m.resolveApproval(tools.DecisionDeny)
		}
		return m, nil
	}

	if isShiftTab(msg) {
		return m, m.cycleApprovalMode()
	}

	switch stroke {
	case "ctrl+c":
		if m.busy {
			m.interrupt()
			return m, nil
		}
		if time.Since(m.lastCtrlC) < 1500*time.Millisecond {
			return m, tea.Quit
		}
		m.lastCtrlC = time.Now()
		m.appendNotice("press ctrl+c again to quit")
		m.rerender()
		return m, nil
	}

	// An open menu owns the navigation keys and, for the model picker, the
	// whole keyboard (it is modal until Esc or a selection).
	if m.menu != nil && m.focus == focusPrompt && m.menuRows() > 0 {
		if m.menu.kind == menuModel {
			return m, m.menuKey(stroke)
		}
		switch stroke {
		case "up", "down", "ctrl+p", "ctrl+n", "pgup", "pgdown", "tab", "enter", "esc":
			return m, m.menuKey(stroke)
		}
		// The @ file-search dropdown also owns the reference key set: paging,
		// accept-without-space and the viewer keys.
		if m.menu.kind == menuAt {
			switch stroke {
			case "ctrl+k", "ctrl+j", "ctrl+u", "ctrl+d", "right", ":", "shift+;", "ctrl+l":
				return m, m.menuKey(stroke)
			}
		}
	}

	if m.focus == focusScrollback || m.fullscreen {
		return m.handleScrollbackKey(msg, stroke)
	}

	switch stroke {
	case "esc":
		if m.busy {
			m.interrupt()
		} else if !m.follow {
			m.follow = true
			m.viewport.GotoBottom()
			m.rerender()
		}
		return m, nil

	case "ctrl+o":
		m.toggleToolExpansion()
		return m, nil

	case "alt+v":
		return m, m.pasteClipboardImage()

	case "alt+x":
		if len(m.pendingImages) > 0 {
			m.pendingImages = nil
			m.rerender()
			return m, m.setToast("attachments cleared")
		}
		return m, nil

	case "tab":
		if m.completionSuppressed() {
			// Esc cancelled the @ completion for this text; Tab keeps its
			// normal scrollback meaning until the composer changes.
			m.enterScrollback()
			return m, nil
		}
		if m.completeSlash() {
			m.rerender()
			return m, m.refreshContextCompletion()
		}
		if m.completeContextRef() {
			m.rerender()
			return m, m.refreshContextCompletion()
		}
		m.enterScrollback()
		return m, nil

	case "enter":
		if cmd := m.submit(); cmd != nil {
			return m, cmd
		}
		m.rerender()
		return m, nil

	case "shift+enter", "alt+enter", "ctrl+j":
		m.input.InsertString("\n")
		refCmd := m.refreshContextCompletion()
		m.refreshMenu()
		m.rerender()
		return m, tea.Batch(refCmd, m.maybeLoadSessions())

	case "pgup", "pgdown":
		m.viewport, _ = m.viewport.Update(msg)
		m.follow = m.viewport.AtBottom()
		return m, nil

	case "up":
		if m.historyUp() {
			refCmd := m.refreshContextCompletion()
			m.refreshMenu()
			m.rerender()
			return m, tea.Batch(refCmd, m.maybeLoadSessions())
		}

	case "down":
		if m.historyDown() {
			refCmd := m.refreshContextCompletion()
			m.refreshMenu()
			m.rerender()
			return m, tea.Batch(refCmd, m.maybeLoadSessions())
		}
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	refCmd := m.refreshContextCompletion()
	m.refreshMenu()
	m.rerender()
	return m, tea.Batch(cmd, refCmd, m.maybeLoadSessions())
}

// handleScrollbackKey drives the block selection, block actions and, while a
// block is fullscreen, plain scrolling.
func (m *Model) handleScrollbackKey(msg tea.KeyPressMsg, stroke string) (tea.Model, tea.Cmd) {
	if m.fullscreen {
		switch stroke {
		case "esc", "tab":
			m.exitFullscreen()
		case "r":
			m.raw = !m.raw
			m.rerender()
		case "y":
			return m, m.copySelected()
		case "j", "down":
			m.viewport.ScrollDown(1)
		case "k", "up":
			m.viewport.ScrollUp(1)
		case "pgup":
			m.viewport.PageUp()
		case "pgdown":
			m.viewport.PageDown()
		case "g", "home":
			m.viewport.SetYOffset(0)
		case "G", "shift+g", "end":
			m.viewport.GotoBottom()
		case "ctrl+o":
			m.toggleToolExpansion()
		}
		return m, nil
	}

	switch stroke {
	case "esc", "tab", "q":
		m.focus = focusPrompt
		m.fullscreen = false
		m.raw = false
		m.rerender()
	case "j", "down":
		m.moveSelection(1)
	case "k", "up":
		m.moveSelection(-1)
	case "g", "home":
		m.selectBlockIndex(0)
	case "G", "shift+g", "end":
		m.selectBlockIndex(len(m.items) - 1)
	case "enter", "space":
		m.toggleSelectedFold()
	case "y":
		return m, m.copySelected()
	case "f":
		m.openFullscreen(false)
	case "r":
		m.openFullscreen(true)
	case "pgup":
		m.viewport.PageUp()
		m.follow = m.viewport.AtBottom()
	case "pgdown":
		m.viewport.PageDown()
		m.follow = m.viewport.AtBottom()
	case "ctrl+o":
		m.toggleToolExpansion()
	}
	return m, nil
}

// isShiftTab reports whether the key press is Shift+Tab (the approval-mode
// cycle), tolerating terminals that report it as a bare tab with the modifier.
func isShiftTab(msg tea.KeyPressMsg) bool {
	return msg.Code == tea.KeyTab && msg.Mod.Contains(tea.ModShift)
}

// isCtrlDot reports whether the key press is Ctrl+. (the shortcuts cheatsheet).
func isCtrlDot(msg tea.KeyPressMsg) bool {
	return msg.Code == '.' && msg.Mod.Contains(tea.ModCtrl)
}

// cycleApprovalMode steps the command guard through its approval modes and
// reflects the new mode in the composer border.
func (m *Model) cycleApprovalMode() tea.Cmd {
	guard := m.sess.Opts.Guard
	if guard == nil {
		return m.setToast("no approval guard attached")
	}
	next, ok := map[tools.ApprovalMode]tools.ApprovalMode{
		tools.ApprovalAsk:           tools.ApprovalAskAll,
		tools.ApprovalAskAll:        tools.ApprovalYOLO,
		tools.ApprovalYOLO:          tools.ApprovalDenyDangerous,
		tools.ApprovalDenyDangerous: tools.ApprovalPlan,
		tools.ApprovalPlan:          tools.ApprovalAsk,
	}[guard.Mode()]
	if !ok {
		next = tools.ApprovalAsk
	}
	guard.SetMode(next)
	m.rerender()
	return m.setToast("approval mode: " + composerModeLabel(next))
}

// setToast shows a transient status message and returns its expiry command.
func (m *Model) setToast(text string) tea.Cmd {
	m.toast = text
	m.toastSeq++
	seq := m.toastSeq
	m.rerender()
	return tea.Tick(2500*time.Millisecond, func(time.Time) tea.Msg {
		return toastExpireMsg{seq: seq}
	})
}

// ---------------------------------------------------------------------------
// scrollback actions
// ---------------------------------------------------------------------------

func (m *Model) enterScrollback() {
	if len(m.items) == 0 {
		return
	}
	m.menu = nil
	m.focus = focusScrollback
	m.fullscreen = false
	if m.selected < 0 || m.selected >= len(m.items) {
		m.selected = len(m.items) - 1
	}
	m.follow = false
	m.rerender()
	m.ensureSelectionVisible()
}

func (m *Model) moveSelection(delta int) {
	if len(m.items) == 0 {
		return
	}
	if m.selected < 0 || m.selected >= len(m.items) {
		m.selected = len(m.items) - 1
		if delta > 0 {
			m.selected = 0
		}
	} else {
		m.selected += delta
	}
	if m.selected < 0 {
		m.selected = 0
	}
	if m.selected >= len(m.items) {
		m.selected = len(m.items) - 1
	}
	m.follow = false
	m.rerender()
	m.ensureSelectionVisible()
}

func (m *Model) selectBlockIndex(i int) {
	if len(m.items) == 0 {
		return
	}
	if i < 0 {
		i = 0
	}
	if i >= len(m.items) {
		i = len(m.items) - 1
	}
	m.selected = i
	m.follow = false
	m.rerender()
	m.ensureSelectionVisible()
}

// ensureSelectionVisible scrolls the viewport so the selected block span is
// on screen.
func (m *Model) ensureSelectionVisible() {
	if m.fullscreen || m.selected < 0 || m.selected >= len(m.blockTops) || m.selected >= len(m.blockHeights) {
		return
	}
	top := m.blockTops[m.selected]
	bottom := top + m.blockHeights[m.selected]
	if bottom <= top {
		bottom = top + 1
	}
	height := m.layout.viewportHeight
	offset := m.viewport.YOffset()
	if top < offset {
		m.viewport.SetYOffset(top)
	} else if bottom > offset+height {
		m.viewport.SetYOffset(bottom - height)
	}
}

func (m *Model) toggleSelectedFold() {
	if m.selected < 0 || m.selected >= len(m.items) {
		return
	}
	b := m.items[m.selected]
	switch b.kind {
	case blockThinking, blockTool, blockAssistant:
	default:
		return
	}
	b.folded = !b.folded
	b.touch()
	m.rerender()
	m.ensureSelectionVisible()
}

func (m *Model) openFullscreen(raw bool) {
	if len(m.items) == 0 {
		return
	}
	if m.selected < 0 || m.selected >= len(m.items) {
		m.selected = len(m.items) - 1
	}
	m.fullscreen = true
	m.raw = raw
	m.follow = false
	m.syncComposerFocus()
	m.rerender()
}

func (m *Model) exitFullscreen() {
	m.fullscreen = false
	m.raw = false
	m.syncComposerFocus()
	m.rerender()
	m.ensureSelectionVisible()
}

// syncComposerFocus blurs the composer while a modal owns the keyboard and
// restores it when the modal closes, so a textarea caret never blinks behind
// an approval card, the shortcuts sheet or a fullscreen block.
func (m *Model) syncComposerFocus() {
	if m.showKeys || m.pendingApproval != nil || m.fullscreen {
		m.input.Blur()
		return
	}
	_ = m.input.Focus()
}

// syncComposerPlaceholder tells the composer what Enter will do right now.
func (m *Model) syncComposerPlaceholder() {
	if m.busy {
		m.input.Placeholder = "Type to redirect the running turn — Esc stops it"
		return
	}
	m.input.Placeholder = "Ask anything — Enter sends, Shift+Enter adds a line"
}

func (m *Model) copySelected() tea.Cmd {
	text := m.selectedText()
	if text == "" {
		return nil
	}
	count := len([]rune(text))
	cmd := m.setToast(fmt.Sprintf("copied %d characters", count))
	return tea.Batch(tea.SetClipboard(text), cmd)
}

// toggleToolExpansion flips every tool block between summary and output.
func (m *Model) toggleToolExpansion() {
	m.expandTools = !m.expandTools
	for _, b := range m.items {
		if b.kind == blockTool {
			b.folded = !m.expandTools
			b.touch()
		}
	}
	m.rerender()
	if m.focus == focusScrollback {
		m.ensureSelectionVisible()
	}
}

// ---------------------------------------------------------------------------
// turn lifecycle
// ---------------------------------------------------------------------------

// submit sends the composer contents: slash commands are dispatched locally,
// anything else starts an agent turn. Pending clipboard images ride along with
// a normal prompt; slash commands and steering are text-only.
func (m *Model) submit() tea.Cmd {
	value := strings.TrimSpace(m.input.Value())
	images := m.pendingImages
	if value == "" && len(images) == 0 {
		return nil
	}
	m.menu = nil
	if m.slashPending {
		m.appendNotice("still working — wait for the current operation to finish")
		m.rerender()
		return nil
	}
	if len(images) > 0 && strings.HasPrefix(value, "/") {
		m.appendNotice("slash commands can't carry image attachments — alt+x clears them")
		m.rerender()
		return nil
	}
	if m.busy {
		if len(images) > 0 {
			m.appendNotice("a turn is running — image attachments need it to finish (alt+x clears)")
			m.rerender()
			return nil
		}
		return m.submitWhileBusy(value)
	}

	m.input.Reset()

	if strings.HasPrefix(value, "/") {
		// /steer with no active turn is simply the next prompt.
		if slashName(value) == "steer" {
			value = strings.TrimSpace(strings.TrimPrefix(value, strings.Fields(value)[0]))
			if value == "" {
				m.appendNotice("usage: /steer <guidance for the active turn>")
				m.rerender()
				return nil
			}
		} else if cmd, ok := m.skillCommandFor(value); ok {
			// /<skill> [args] loads the skill and starts a turn; it cannot go
			// through the synchronous slash dispatcher.
			return m.runSkillCommand(value, cmd)
		} else {
			return m.executeSlash(value)
		}
	}
	if m.sess.Runner == nil {
		m.appendNotice("no active session — use /new or /resume first")
		m.rerender()
		return nil
	}

	// Keep the transcript readable: show attachment names, not image bytes.
	display := value
	for _, part := range images {
		if display != "" && !strings.HasSuffix(display, "\n") {
			display += "\n"
		}
		display += "[attached image: " + attachmentName(part) + "]"
	}
	if value != "" {
		m.history = append(m.history, value)
		m.histIndex = len(m.history)
	}
	m.follow = true
	m.focus = focusPrompt
	m.fullscreen = false
	m.turnStarts = append(m.turnStarts, len(m.items))
	m.items = append(m.items, &block{kind: blockUser, text: display, at: time.Now()})
	m.pendingImages = nil
	m.selected = -1
	m.activeAssistant = nil
	m.activeThinking = nil
	m.resetRefCompletion()
	m.rerender() // clear the composer and show the message immediately
	return m.startTurn(value, true, images)
}

// submitWhileBusy turns composer input into redirection for the running turn
// instead of rejecting it: a plain message redirects the turn (cancelling only
// the in-flight model request so the new guidance is applied immediately);
// /steer and the read-only listings run now; every other slash command is
// queued and runs as soon as the turn finishes, so one Enter is enough.
func (m *Model) submitWhileBusy(value string) tea.Cmd {
	if strings.HasPrefix(value, "/") {
		name := slashName(value)
		if name != "steer" {
			if SlashAllowsMidTurn(name) {
				// The listings are lock-free, but their approve/discard
				// subcommands apply staged file writes that can race the
				// running turn's skill_manage/memory tools; those wait.
				if reviewCommandApplies(value) {
					m.appendNotice("a turn is running — approving or discarding staged writes waits for it to finish")
					m.rerender()
					return nil
				}
				m.input.Reset()
				m.resetRefCompletion()
				return m.executeSlash(value)
			}
			// Defer instead of rejecting: the command cannot touch the
			// runner while the turn holds it, so park it and run it from
			// finishTurn. Without this the user had to press Enter a second
			// time after the turn ended for the command to execute.
			m.queuedSlashes = append(m.queuedSlashes, value)
			m.input.Reset()
			m.resetRefCompletion()
			m.appendNotice(strings.Fields(value)[0] + " is queued — it runs when the turn finishes (esc cancels)")
			m.rerender()
			return nil
		}
		value = strings.TrimSpace(strings.TrimPrefix(value, strings.Fields(value)[0]))
		if value == "" {
			m.appendNotice("usage: /steer <guidance for the active turn>")
			m.rerender()
			return nil
		}
	}
	// @url: fetches can take up to the fetch timeout, so expansion and the
	// Redirect call run in a tea.Cmd instead of blocking the UI thread. The
	// composer resets immediately; notices and the redirecting line land in
	// steerExpandedMsg.
	if containsURLRef(value) {
		expander := m.newRefExpander(nil)
		runner := m.sess.Runner
		baseCtx := m.baseCtx
		m.input.Reset()
		m.resetRefCompletion()
		m.history = append(m.history, value)
		m.histIndex = len(m.history)
		m.appendNotice("⌛ fetching @url…")
		m.follow = true
		m.rerender()
		return func() tea.Msg {
			expanded := expander.expand(baseCtx, value)
			ok := runner != nil && runner.Redirect(expanded.Prompt)
			return steerExpandedMsg{notices: expanded.Notices, ok: ok, guidance: value}
		}
	}
	// Redirect guidance reaches the model as a user message, so @ references
	// expand here too. This path is synchronous, so @diff may block the UI for
	// up to the diff timeout.
	expanded := newRefExpander(m.workDir()).expand(m.baseCtx, value)
	for _, notice := range expanded.Notices {
		m.appendNotice(notice)
	}
	if m.sess.Runner == nil || !m.sess.Runner.Redirect(expanded.Prompt) {
		m.appendNotice("could not redirect — the turn already finished or is shutting down")
		m.rerender()
		return nil
	}
	m.input.Reset()
	m.resetRefCompletion()
	m.history = append(m.history, value)
	m.histIndex = len(m.history)
	m.appendNotice("↳ redirecting the active turn: " + clipLine(value, 100))
	m.follow = true
	m.rerender()
	return nil
}

// startTurn launches one agent turn in a goroutine, streaming events into the
// model's message queue. expand controls whether @ references in prompt are
// expanded first; /retry replays an already-expanded prompt and must not
// expand again. images carries the turn's inline image attachments.
func (m *Model) startTurn(prompt string, expand bool, images []llm.ImagePart) tea.Cmd {
	runner := m.sess.Runner
	ctx, cancel := context.WithCancel(m.baseCtx)
	m.busy = true
	m.syncComposerPlaceholder()
	m.interrupted = false
	m.sawError = false
	m.cancelTurn = cancel
	m.turnStart = time.Now()
	m.phase = phaseResponding
	m.phaseStart = m.turnStart
	m.phaseTool = ""
	m.turnTokens = 0
	events := m.events
	done := m.baseCtx.Done()
	emit := func(ev agent.Event) {
		select {
		case events <- agentEventMsg{ev: ev}:
		case <-done:
		case <-ctx.Done():
			// The turn is winding down; intermediate events may be
			// dropped, but turnDoneMsg below still lands.
		}
	}
	var expander *refExpander
	if expand {
		expander = m.newRefExpander(func(raw string) {
			emit(agent.Event{Type: agent.EventNotice, Text: "⌛ fetching " + raw + "…"})
		})
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancel()
		if expand {
			expanded := expander.expand(ctx, prompt)
			for _, notice := range expanded.Notices {
				emit(agent.Event{Type: agent.EventNotice, Text: notice})
			}
			prompt = expanded.Prompt
		}
		_, err := runner.RunTurnWithMedia(ctx, prompt, images, emit)
		select {
		case events <- turnDoneMsg{err: err}:
		case <-done:
		}
	}()

	return tea.Batch(m.waitEvent(), m.spinTick())
}

// finishTurn settles the UI state after a turn.
func (m *Model) finishTurn(msg turnDoneMsg) {
	m.busy = false
	m.syncComposerPlaceholder()
	m.phase = phaseIdle
	m.streamDirty = false
	m.streamFlushPending = false
	if m.cancelTurn != nil {
		m.cancelTurn()
		m.cancelTurn = nil
	}
	m.settleRunningTools()
	m.finalizeThinking()
	m.deactivateAssistant()
	m.follow = true
	m.resetRefCompletion()

	// A stored session deleted by another process cannot persist again; swap
	// in a fresh one so the next turn is not doomed to the foreign key.
	reset := false
	if msg.err != nil && m.sess != nil &&
		!errors.Is(msg.err, context.Canceled) && !errors.Is(msg.err, context.DeadlineExceeded) {
		reset, _ = m.sess.ResetDeleted(m.baseCtx)
	}
	if reset {
		m.appendNotice("the stored session was deleted; started a new session — resend your message")
	}

	switch {
	case msg.err == nil:
	case errors.Is(msg.err, context.Canceled) || errors.Is(msg.err, context.DeadlineExceeded):
		if !m.interrupted {
			m.appendNotice("interrupted")
		}
	default:
		if !reset && !m.sawError {
			m.appendNotice("✗ " + msg.err.Error())
		}
	}
	m.refreshStats()
	m.invalidateSessionCache()  // the finished turn just updated this session's row
	m.invalidateSkillCommands() // a turn may have installed or removed skills
	m.menu = nil                // the ref index was just dropped; the menu is stale
}

// drainQueuedSlashes runs slash commands the user submitted while a turn was
// in flight, now that the runner is free. Commands that finish synchronously
// are followed by the next queued one in the same pass; asynchronous ones
// (/compress, /goal) or a new turn leave the rest of the queue for their
// completion handlers (slashResultMsg / turnDoneMsg) to drain.
func (m *Model) drainQueuedSlashes() tea.Cmd {
	var cmds []tea.Cmd
	for len(m.queuedSlashes) > 0 && !m.busy && !m.slashPending {
		line := m.queuedSlashes[0]
		m.queuedSlashes = m.queuedSlashes[1:]
		m.appendNotice("running queued " + line)
		m.menu = nil
		if cmd := m.executeSlash(line); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return tea.Batch(cmds...)
}

// settleRunningTools marks cards whose ToolEnd never arrived (for example a
// canceled turn) as cancelled so no card is left spinning.
func (m *Model) settleRunningTools() {
	for _, b := range m.items {
		if b.kind != blockTool || b.tool == nil || !b.tool.running {
			continue
		}
		b.tool.running = false
		b.tool.status = toolfmt.Cancelled
		if b.tool.duration <= 0 {
			b.tool.duration = time.Since(b.tool.started)
		}
		b.touch()
	}
}

// updateRunningElapsed refreshes running cards' coarse elapsed labels. It
// returns true when at least one label changed; the caller re-renders only
// then, so a long tool costs one transcript pass per bucket change, not one
// per spinner frame.
func (m *Model) updateRunningElapsed(now time.Time) bool {
	changed := false
	for _, b := range m.items {
		if b.kind != blockTool || b.tool == nil || !b.tool.running {
			continue
		}
		label := toolfmt.LiveDuration(now.Sub(b.tool.started))
		if label != b.tool.liveElapsed {
			b.tool.liveElapsed = label
			b.touch()
			changed = true
		}
	}
	return changed
}

// interrupt cancels the in-flight turn without quitting.
func (m *Model) interrupt() {
	if m.cancelTurn != nil {
		m.cancelTurn()
	}
	if m.pendingApproval != nil {
		m.resolveApproval(tools.DecisionDeny)
	}
	if len(m.queuedSlashes) > 0 {
		m.queuedSlashes = nil
		m.appendNotice("queued commands cleared")
	}
	m.interrupted = true
	m.appendNotice("interrupted — cancelling the turn")
	m.rerender()
}

// finalizeThinking closes the open thinking block and folds it.
func (m *Model) finalizeThinking() {
	b := m.activeThinking
	if b == nil {
		return
	}
	b.active = false
	b.duration = time.Since(b.started)
	if b.duration <= 0 {
		b.duration = 0
	}
	b.folded = true
	b.touch()
	m.activeThinking = nil
}

// deactivateAssistant closes the open assistant block.
func (m *Model) deactivateAssistant() {
	if b := m.activeAssistant; b != nil {
		b.active = false
		b.touch()
		m.activeAssistant = nil
	}
}

// handleAgentEvent folds one streaming event into the transcript.
func (m *Model) handleAgentEvent(ev agent.Event) {
	switch ev.Type {
	case agent.EventTextDelta:
		if ev.Text == "" {
			return
		}
		m.finalizeThinking()
		if m.activeAssistant == nil {
			b := &block{kind: blockAssistant, at: time.Now(), active: true}
			m.items = append(m.items, b)
			m.activeAssistant = b
		}
		m.activeAssistant.text += ev.Text
		m.activeAssistant.touch()
		if m.phase != phaseResponding {
			m.phase = phaseResponding
			m.phaseStart = time.Now()
			m.phaseTool = ""
		}

	case agent.EventThinkingDelta:
		if ev.Text == "" {
			return
		}
		if m.activeThinking == nil {
			m.deactivateAssistant()
			b := &block{kind: blockThinking, at: time.Now(), started: time.Now(), active: true}
			m.items = append(m.items, b)
			m.activeThinking = b
		}
		m.activeThinking.text += ev.Text
		m.activeThinking.touch()
		if m.phase != phaseThinking {
			m.phase = phaseThinking
			m.phaseStart = time.Now()
			m.phaseTool = ""
		}

	case agent.EventToolStart:
		m.finalizeThinking()
		m.deactivateAssistant()
		analysis := toolfmt.Analyze(ev.ToolName, ev.ToolArgs)
		card := &toolCard{
			id:          ev.ToolCallID,
			name:        ev.ToolName,
			args:        ev.ToolArgs,
			summary:     analysis.Summary,
			kind:        analysis.Kind,
			fields:      analysis.Fields,
			status:      toolfmt.Running,
			running:     true,
			started:     time.Now(),
			liveElapsed: "0s",
		}
		m.items = append(m.items, &block{kind: blockTool, tool: card, at: time.Now(), folded: !m.expandTools})
		m.phase = phaseTool
		m.phaseStart = time.Now()
		m.phaseTool = ev.ToolName

	case agent.EventToolEnd:
		if item := m.findToolItem(ev.ToolCallID, ev.ToolName); item != nil {
			card := item.tool
			card.running = false
			card.output = ev.ToolOutput
			card.err = ev.ToolErr
			card.duration = ev.ToolDuration
			if card.duration <= 0 {
				card.duration = time.Since(card.started)
			}
			card.status = toolfmt.EndStatus(card.name, ev.ToolOutput, ev.ToolErr)
			if card.status == toolfmt.Failed && item.folded {
				// A failed tool with only a one-line card hides the reason;
				// unfold it like the reference pager does for user commands.
				item.folded = false
			}
			item.touch()
		}
		m.deactivateAssistant()
		m.phase = phaseResponding
		m.phaseStart = time.Now()
		m.phaseTool = ""

	case agent.EventNotice:
		m.appendNotice(ev.Text)

	case agent.EventCompressed:
		m.appendNotice("⇣ " + ev.Text)

	case agent.EventUsage:
		if ev.Usage != nil {
			m.usage.InputTokens += ev.Usage.InputTokens
			m.usage.OutputTokens += ev.Usage.OutputTokens
			m.usage.CacheReadTokens += ev.Usage.CacheReadTokens
			m.usage.CacheCreationTokens += ev.Usage.CacheCreationTokens
			if m.busy {
				m.turnTokens += ev.Usage.OutputTokens
			}
		}
		if ev.PromptTokens > 0 {
			m.contextTokens = ev.PromptTokens
		}

	case agent.EventError:
		if ev.Err != nil {
			m.sawError = true
			if !errors.Is(ev.Err, context.Canceled) {
				m.items = append(m.items, &block{kind: blockError, text: ev.Err.Error(), at: time.Now()})
			}
		}

	case agent.EventDone:
		m.finalizeThinking()
		m.deactivateAssistant()
		m.phase = phaseIdle
	}
}

func (m *Model) findToolItem(id, name string) *block {
	for i := len(m.items) - 1; i >= 0; i-- {
		item := m.items[i]
		if item.kind != blockTool || item.tool == nil {
			continue
		}
		if id != "" && item.tool.id == id {
			return item
		}
		if id == "" && item.tool.running && item.tool.name == name {
			return item
		}
	}
	return nil
}

func (m *Model) appendNotice(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	m.items = append(m.items, &block{kind: blockNotice, text: text, at: time.Now()})
}

// refreshStats samples the session counters. It must not run while a turn
// holds the runner's lock.
func (m *Model) refreshStats() {
	runner := m.sess.Runner
	if runner == nil || m.busy {
		return
	}
	// Cache everything View or refreshMenu may need; runner access from those
	// paths would block on the turn-held mutex.
	provider := runner.ProviderName()
	modelName := runner.ModelName()
	rawLevel := strings.ToLower(strings.TrimSpace(runner.ReasoningEffort()))
	level := rawLevel
	if level == "off" {
		level = ""
	}
	model := modelName
	if level != "" {
		model += " (" + level + ")"
	}
	m.modelLabel = model
	m.curProvider = provider
	m.curModel = modelName
	m.effortLevel = level
	m.effortRaw = rawLevel
	m.curSessionID = runner.SessionID()
	m.windowTokens = runner.ContextWindow()
	m.compressThreshold = runner.CompressThreshold()
	ctx, cancel := context.WithTimeout(m.baseCtx, 3*time.Second)
	defer cancel()
	if stats, err := runner.Stats(ctx); err == nil {
		m.stats = stats
		m.hasStats = true
		if stats.PromptTokens > 0 {
			m.contextTokens = stats.PromptTokens
		}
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

// ---------------------------------------------------------------------------
// slash commands
// ---------------------------------------------------------------------------

// executeSlash dispatches a slash command. Everything runs synchronously
// except /compress and /goal, which run off the UI thread because they take
// long. /undo and /retry are special-cased because they change what the
// transcript shows and /retry immediately starts a new turn.
func (m *Model) executeSlash(line string) tea.Cmd {
	// Any slash may create, switch or delete sessions (/new /resume /fork
	// /undo /retry /compress /goal), so the cached /resume list is stale.
	m.invalidateSessionCache()
	// /skills approve can stage new skills into the library, so the skill
	// command table is refreshed after every slash command.
	m.invalidateSkillCommands()
	if name := slashName(line); name == "model" && len(strings.Fields(line)) == 1 {
		// Bare /model opens the picker; /model <name> takes the usual path.
		if m.busy {
			m.appendNotice("a turn is running — wait for it to finish before switching models")
			m.rerender()
			return nil
		}
		m.openModelMenu()
		m.rerender()
		return nil
	}
	if name := slashName(line); name == "compress" || name == "goal" {
		session := m.sess
		ctx := m.baseCtx
		m.slashPending = true
		if name == "compress" {
			if len(strings.Fields(line)) == 1 {
				m.appendNotice("compressing context…")
			}
		} else {
			m.appendNotice("running goal loop…")
		}
		m.wg.Add(1)
		return func() tea.Msg {
			defer m.wg.Done()
			_, output, quit, err := HandleSlashCommand(ctx, session, line)
			return slashResultMsg{output: output, quit: quit, err: err}
		}
	}
	if isUndoCommand(line) {
		return m.undoLastTurn()
	}
	if isRetryCommand(line) {
		return m.retryLastTurn()
	}

	oldRunner := m.sess.Runner
	_, output, quit, err := HandleSlashCommand(m.baseCtx, m.sess, line)
	if m.sess.Runner != oldRunner {
		// A session switch starts a clean transcript and counters.
		m.resetTranscript()
	}
	if output != "" {
		m.appendNotice(output)
	}
	if err != nil {
		m.appendNotice("✗ " + err.Error())
	}
	m.resetRefCompletion()
	m.refreshStats()
	m.rerender()
	if quit {
		return tea.Quit
	}
	return nil
}

// resetTranscript clears the rendered conversation and block state.
func (m *Model) resetTranscript() {
	m.transcriptGen++
	m.items = nil
	m.turnStarts = nil
	m.activeAssistant = nil
	m.activeThinking = nil
	m.selected = -1
	m.focus = focusPrompt
	m.fullscreen = false
	m.raw = false
	m.blockTops = nil
	m.blockHeights = nil
	m.usage = llm.Usage{}
	m.stats = agent.SessionStats{}
	m.hasStats = false
	m.contextTokens = 0
	m.pendingImages = nil
}

// undoLastTurn removes the newest turn from the session and prunes its
// rendered items, so the transcript matches the stored history again.
func (m *Model) undoLastTurn() tea.Cmd {
	if m.sess.Runner == nil {
		m.appendNotice("no active session — use /new or /resume first")
		m.rerender()
		return nil
	}
	prompt, removed, err := m.sess.Runner.UndoLastTurn(m.baseCtx)
	if errors.Is(err, store.ErrNotFound) {
		m.appendNotice("nothing to undo")
		m.rerender()
		return nil
	}
	if err != nil {
		m.appendNotice("✗ " + err.Error())
		m.rerender()
		return nil
	}
	m.pruneLastTurnItems()
	msg := fmt.Sprintf("removed the last turn (%d message(s))", removed)
	if p := strings.TrimSpace(prompt); p != "" {
		msg += ": " + clipLine(p, 80)
	}
	m.appendNotice(msg)
	m.refreshStats()
	m.rerender()
	return nil
}

// retryLastTurn undoes the newest turn and immediately runs its prompt again.
func (m *Model) retryLastTurn() tea.Cmd {
	if m.sess.Runner == nil {
		m.appendNotice("no active session — use /new or /resume first")
		m.rerender()
		return nil
	}
	prompt, err := UndoForRetry(m.baseCtx, m.sess)
	if errors.Is(err, store.ErrNotFound) {
		m.appendNotice("nothing to retry")
		m.rerender()
		return nil
	}
	if err != nil {
		m.appendNotice("✗ " + err.Error())
		m.rerender()
		return nil
	}
	if strings.TrimSpace(prompt) == "" {
		m.appendNotice("nothing to retry")
		m.rerender()
		return nil
	}
	m.pruneLastTurnItems()
	m.turnStarts = append(m.turnStarts, len(m.items))
	m.appendNotice("↻ retrying: " + clipLine(prompt, 80))
	m.follow = true
	m.rerender()
	return m.startTurn(prompt, false, nil)
}

// pruneLastTurnItems drops the conversation items belonging to the most recent
// turn by popping the turnStarts stack (supporting repeated /undo calls).
func (m *Model) pruneLastTurnItems() {
	m.transcriptGen++
	if n := len(m.turnStarts); n > 0 {
		start := m.turnStarts[n-1]
		m.turnStarts = m.turnStarts[:n-1]
		if start >= 0 && start <= len(m.items) {
			m.items = m.items[:start]
		}
	} else {
		m.items = nil
	}
	m.activeAssistant = nil
	m.activeThinking = nil
	m.follow = true
	if m.selected >= len(m.items) {
		m.selected = -1
	}
	if m.selected < 0 {
		m.fullscreen = false
	}
}

// completeSlash replaces the composer with the top matching command.
func (m *Model) completeSlash() bool {
	matches := m.slashMatches()
	if len(matches) == 0 {
		return false
	}
	m.input.SetValue("/" + matches[0].name + " ")
	return true
}

// composerCursor returns the byte offset of the input cursor within
// Value().
func (m *Model) composerCursor() int {
	value := m.input.Value()
	line, col := m.input.Line(), m.input.Column()
	lines := strings.Split(value, "\n")
	if line < 0 {
		line = 0
	}
	if line >= len(lines) {
		return len(value)
	}
	offset := 0
	for i := 0; i < line; i++ {
		offset += len(lines[i]) + 1
	}
	runes := []rune(lines[line])
	if col < 0 {
		col = 0
	}
	if col > len(runes) {
		col = len(runes)
	}
	return offset + len(string(runes[:col]))
}

// completionSuppressed reports that Esc dismissed the @ popup for exactly the
// current composer text, so completion stays off until the user edits.
func (m *Model) completionSuppressed() bool {
	return m.suppressRefAt != "" && m.input.Value() == m.suppressRefAt
}

// ---------------------------------------------------------------------------
// history
// ---------------------------------------------------------------------------

func (m *Model) historyUsable() bool {
	return !strings.Contains(m.input.Value(), "\n")
}

func (m *Model) historyUp() bool {
	if !m.historyUsable() || len(m.history) == 0 {
		return false
	}
	if m.histIndex > len(m.history) {
		m.histIndex = len(m.history)
	}
	if m.histIndex <= 0 {
		return false
	}
	m.histIndex--
	m.input.SetValue(m.history[m.histIndex])
	return true
}

func (m *Model) historyDown() bool {
	if !m.historyUsable() || len(m.history) == 0 {
		return false
	}
	if m.histIndex >= len(m.history) {
		return false
	}
	m.histIndex++
	if m.histIndex == len(m.history) {
		m.input.SetValue("")
		return true
	}
	m.input.SetValue(m.history[m.histIndex])
	return true
}

// ---------------------------------------------------------------------------
// approvals
// ---------------------------------------------------------------------------

// resolveApproval answers the pending request, then surfaces any queued
// request (approval requests are serialized by the terminal tool anyway, but
// the queue keeps the bridge deadlock-free if that changes).
func (m *Model) resolveApproval(decision tools.ApprovalDecision) {
	if m.pendingApproval == nil {
		return
	}
	req := m.pendingApproval
	m.pendingApproval = nil
	select {
	case req.reply <- decision:
	default:
	}
	label := "denied"
	switch decision {
	case tools.DecisionAllowOnce:
		label = "allowed once"
	case tools.DecisionAllowSession:
		label = "allowed for this session"
	case tools.DecisionAllowAlways:
		label = "yolo enabled — future commands run without asking"
	}
	m.appendNotice("approval: " + label)
	if len(m.approvalQueue) > 0 {
		next := m.approvalQueue[0]
		m.approvalQueue = m.approvalQueue[1:]
		m.pendingApproval = &next
	}
	m.syncComposerFocus()
	m.rerender()
}

// ApprovalHandler returns the handler the TUI installs on the command guard.
func (m *Model) ApprovalHandler() tools.ApprovalHandler {
	return &approvalBridge{requests: m.approvals, done: m.baseCtx.Done()}
}

// ---------------------------------------------------------------------------
// commands & layout
// ---------------------------------------------------------------------------

// Streaming cadence: deltas are drained from the event channel in batches and
// the transcript is re-rendered at most once per streamFlushInterval, so a
// fast model cannot starve the keyboard with one render per token.
const (
	streamFlushInterval = 33 * time.Millisecond
	maxEventBatch       = 512
)

// applyEvents folds a batch of agent events into the transcript. Tool,
// notice and error events render immediately; text/thinking deltas schedule
// one throttled flush instead.
func (m *Model) applyEvents(events []agent.Event) tea.Cmd {
	urgent := false
	for _, ev := range events {
		m.handleAgentEvent(ev)
		switch ev.Type {
		case agent.EventTextDelta, agent.EventThinkingDelta, agent.EventUsage:
		default:
			urgent = true
		}
	}
	if !m.busy {
		m.rerender()
		return nil
	}
	if urgent {
		m.streamDirty = false
		m.rerender()
		return nil
	}
	m.streamDirty = true
	if m.streamFlushPending {
		return nil
	}
	m.streamFlushPending = true
	return tea.Tick(streamFlushInterval, func(time.Time) tea.Msg { return streamFlushMsg{} })
}

// waitEvent blocks for the next message, then drains and coalesces everything
// already queued behind it (up to maxEventBatch). A non-event message ends the
// batch and is carried in tail so ordering is preserved.
func (m *Model) waitEvent() tea.Cmd {
	ch := m.events
	done := m.baseCtx.Done()
	return func() tea.Msg {
		select {
		case msg := <-ch:
			ev, ok := msg.(agentEventMsg)
			if !ok {
				return msg
			}
			batch := agentBatchMsg{events: []agent.Event{ev.ev}}
			for len(batch.events) < maxEventBatch {
				select {
				case next := <-ch:
					if nev, ok := next.(agentEventMsg); ok {
						batch.events = append(batch.events, nev.ev)
						continue
					}
					batch.tail = next
					return batch
				default:
					return batch
				}
			}
			return batch
		case <-done:
			return nil
		}
	}
}

func (m *Model) waitApproval() tea.Cmd {
	ch := m.approvals
	done := m.baseCtx.Done()
	return func() tea.Msg {
		select {
		case req := <-ch:
			return approvalMsg{req: req}
		case <-done:
			return nil
		}
	}
}

func (m *Model) spinTick() tea.Cmd {
	return func() tea.Msg { return m.spin.Tick() }
}

func (m *Model) applyComposerStyles() {
	styles := textarea.DefaultStyles(m.pal.dark)
	styles.Focused.Base = lipgloss.NewStyle()
	styles.Focused.CursorLine = lipgloss.NewStyle()
	styles.Focused.Text = lipgloss.NewStyle()
	styles.Focused.Prompt = m.pal.accent.Bold(true)
	styles.Focused.Placeholder = m.pal.faint
	styles.Cursor.Shape = tea.CursorBar
	styles.Cursor.Blink = true
	m.input.SetStyles(styles)
}

func (m *Model) computeLayout() layout {
	composerHeight := m.input.Height()
	if composerHeight < 1 {
		composerHeight = 1
	}
	if composerHeight > 8 {
		composerHeight = 8
	}
	// header(1) + status(1) + jump(1) + composer(+borders) + footer(1); the
	// completion menu floats over these rows instead of reserving space.
	available := m.height - 4 - (composerHeight + 2)
	if available < 1 {
		available = 1
	}
	statusY := 1 + available
	jumpY := statusY + 1
	composerY := jumpY + 1
	return layout{
		viewportY:      1,
		viewportHeight: available,
		statusY:        statusY,
		statusHeight:   1,
		jumpY:          jumpY,
		jumpHeight:     1,
		composerY:      composerY,
		composerHeight: composerHeight + 2,
		footerY:        composerY + composerHeight + 2,
	}
}

// invalidateBlockCaches drops every rendered block (palette changes alter the
// cached ANSI, and the revision counter does not track that).
func (m *Model) invalidateBlockCaches() {
	for _, b := range m.items {
		b.cacheValid = false
	}
}

// contentSignature hashes everything that changes the transcript rendering.
// When it matches the last write, rerender skips renderContent and the O(n)
// SetContent rewrap entirely.
func (m *Model) contentSignature() uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	mix := func(v int64) {
		h ^= uint64(v)
		h *= prime64
	}
	mix(int64(m.paletteGen))
	mix(int64(m.transcriptGen))
	mix(int64(m.width))
	mix(int64(m.focus))
	if m.focus == focusScrollback {
		mix(int64(m.selected))
	} else {
		mix(-1)
	}
	if m.fullscreen {
		mix(1)
	} else {
		mix(0)
	}
	if m.raw {
		mix(1)
	} else {
		mix(0)
	}
	mix(int64(len(m.items)))
	for _, b := range m.items {
		mix(int64(b.kind))
		mix(int64(b.rev))
		mix(b.at.Unix())
	}
	return h
}

func (m *Model) rerender() {
	width := max(20, m.width)
	m.layout = m.computeLayout()
	m.viewport.SetWidth(width)
	m.viewport.SetHeight(m.layout.viewportHeight)
	m.input.SetWidth(max(10, width-4))
	if sig := m.contentSignature(); sig != m.contentSig {
		m.contentSig = sig
		m.viewport.SetContent(m.renderContent())
	}
	if m.follow {
		m.viewport.GotoBottom()
	}
	if m.focus == focusScrollback && !m.fullscreen {
		m.ensureSelectionVisible()
	}
}

// ---------------------------------------------------------------------------
// RunTUI
// ---------------------------------------------------------------------------

// Wait blocks until any in-flight turn or slash goroutine started by m exits.
func (m *Model) Wait() {
	m.wg.Wait()
}

// RunTUI runs the interactive interface until the user quits or ctx is
// cancelled. The command guard's approval handler is pointed at the modal for
// the duration of the run.
func RunTUI(ctx context.Context, opts Options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	model := NewModel(runCtx, opts)
	defer func() {
		cancel()
		waitDone := make(chan struct{})
		go func() {
			model.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
		}
	}()
	if opts.Guard != nil {
		opts.Guard.SetHandler(model.ApprovalHandler())
		// CommandGuard exposes no handler getter, so the safest restoration is
		// the fail-closed nil handler.
		defer opts.Guard.SetHandler(nil)
	}

	program := tea.NewProgram(model, tea.WithContext(runCtx))
	if _, err := program.Run(); err != nil {
		if errors.Is(err, tea.ErrProgramKilled) || errors.Is(err, tea.ErrInterrupted) {
			return nil
		}
		return err
	}
	return nil
}
