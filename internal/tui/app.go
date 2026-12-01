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
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// ---------------------------------------------------------------------------
// messages
// ---------------------------------------------------------------------------

// agentEventMsg carries one streaming event from a turn goroutine.
type agentEventMsg struct{ ev agent.Event }

// turnDoneMsg reports the end of a turn.
type turnDoneMsg struct {
	result *agent.TurnResult
	err    error
}

// approvalMsg hands one approval request from the approval bridge to Update.
type approvalMsg struct{ req approvalRequest }

// slashResultMsg carries the outcome of an asynchronous slash command.
type slashResultMsg struct {
	output string
	quit   bool
	err    error
}

// refIndexMsg delivers the asynchronously built @ completion index.
type refIndexMsg struct{ idx *refIndex }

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
// layout
// ---------------------------------------------------------------------------

type layout struct {
	viewportHeight int
	composerY      int
	composerHeight int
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

	items           []*convItem
	activeAssistant *convItem
	activeThinking  *convItem
	// turnStarts is a stack of items indices where each turn began; consecutive
	// /undo and /retry commands pop back cleanly.
	turnStarts []int

	busy        bool
	cancelTurn  context.CancelFunc
	interrupted bool
	sawError    bool
	wg          sync.WaitGroup

	events    chan tea.Msg
	approvals chan approvalRequest

	pendingApproval *approvalRequest
	approvalQueue   []approvalRequest
	slashPending    bool

	history   []string
	histIndex int

	expandTools bool
	follow      bool

	refIdx      *refIndex
	refHints    []refCandidate
	refActive   bool
	refIndexing bool

	lastCtrlC time.Time

	usage    llm.Usage
	stats    agent.SessionStats
	hasStats bool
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
	}
	m.pal = newPalette(true)
	m.spin = spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(m.pal.accent))

	m.viewport = viewport.New(viewport.WithWidth(80), viewport.WithHeight(20))
	m.viewport.SoftWrap = true
	m.viewport.FillHeight = true
	m.viewport.MouseWheelEnabled = true

	m.input = textarea.New()
	m.input.Prompt = "❯ "
	m.input.Placeholder = "Ask anything — Enter sends, Shift+Enter adds a line"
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
	_ = m.input.Focus()

	m.refreshStats()
	m.rerender()
	return m
}

// Init implements tea.Model.
func (m *Model) Init() tea.Cmd {
	return tea.Batch(m.waitApproval(), func() tea.Msg { return tea.RequestBackgroundColor() })
}

// View implements tea.Model.
func (m *Model) View() tea.View {
	body := m.viewport.View()
	modal := m.pendingApproval != nil
	if modal {
		height := m.layout.viewportHeight
		if height < 1 {
			height = 1
		}
		body = lipgloss.Place(max(20, m.width), height, lipgloss.Center, lipgloss.Center, m.approvalView())
	}
	content := strings.Join([]string{m.headerView(), body, m.hintView(), m.input.View()}, "\n")

	view := tea.NewView(content)
	view.AltScreen = true
	view.WindowTitle = "go-agent"
	view.MouseMode = tea.MouseModeCellMotion
	if !modal {
		if cursor := m.input.Cursor(); cursor != nil {
			cursor.Position.Y += m.layout.composerY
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
		m.rerender()
		return m, nil

	case spinner.TickMsg:
		if !m.busy {
			return m, nil
		}
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		m.rerender()
		return m, cmd

	case agentEventMsg:
		m.handleAgentEvent(msg.ev)
		m.rerender()
		return m, m.waitEvent()

	case turnDoneMsg:
		m.finishTurn(msg)
		m.rerender()
		return m, nil

	case approvalMsg:
		m.approvalQueue = append(m.approvalQueue, msg.req)
		if m.pendingApproval == nil && len(m.approvalQueue) > 0 {
			next := m.approvalQueue[0]
			m.approvalQueue = m.approvalQueue[1:]
			m.pendingApproval = &next
		}
		m.rerender()
		return m, m.waitApproval()

	case slashResultMsg:
		m.slashPending = false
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
		return m, nil

	case tea.MouseWheelMsg:
		m.viewport, _ = m.viewport.Update(msg)
		m.follow = m.viewport.AtBottom()
		return m, nil

	case tea.PasteMsg:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.rerender()
		return m, tea.Batch(cmd, m.refreshContextCompletion())

	case refIndexMsg:
		m.refIndexing = false
		m.refIdx = msg.idx
		if _, query, _, ok := completionToken(m.input.Value()); ok {
			m.refHints = m.refIdx.match(query, maxRefCandidates)
		} else {
			m.refHints = nil
		}
		m.rerender()
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

// handleKey processes one key press.
func (m *Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	stroke := msg.String()

	if m.pendingApproval != nil {
		switch stroke {
		case "y", "Y":
			m.resolveApproval(tools.DecisionAllowOnce)
		case "a", "A":
			m.resolveApproval(tools.DecisionAllowSession)
		case "n", "N", "esc", "ctrl+c":
			m.resolveApproval(tools.DecisionDeny)
		}
		return m, nil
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

	case "esc":
		if m.busy {
			m.interrupt()
		}
		return m, nil

	case "ctrl+o":
		m.expandTools = !m.expandTools
		m.rerender()
		return m, nil

	case "tab":
		if m.completeSlash() {
			m.rerender()
			return m, m.refreshContextCompletion()
		}
		if m.completeContextRef() {
			m.rerender()
			return m, m.refreshContextCompletion()
		}
		return m, nil

	case "enter":
		if cmd := m.submit(); cmd != nil {
			return m, cmd
		}
		m.rerender()
		return m, nil

	case "shift+enter", "alt+enter", "ctrl+j":
		m.input.InsertString("\n")
		cmd := m.refreshContextCompletion()
		m.rerender()
		return m, cmd

	case "pgup", "pgdown":
		m.viewport, _ = m.viewport.Update(msg)
		m.follow = m.viewport.AtBottom()
		return m, nil

	case "up":
		if m.historyUp() {
			cmd := m.refreshContextCompletion()
			m.rerender()
			return m, cmd
		}

	case "down":
		if m.historyDown() {
			cmd := m.refreshContextCompletion()
			m.rerender()
			return m, cmd
		}
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	refCmd := m.refreshContextCompletion()
	m.rerender()
	return m, tea.Batch(cmd, refCmd)
}

// ---------------------------------------------------------------------------
// turn lifecycle
// ---------------------------------------------------------------------------

// submit sends the composer contents: slash commands are dispatched locally,
// anything else starts an agent turn.
func (m *Model) submit() tea.Cmd {
	value := strings.TrimSpace(m.input.Value())
	if value == "" {
		return nil
	}
	if m.slashPending {
		m.appendNotice("still working — wait for the current operation to finish")
		m.rerender()
		return nil
	}
	if m.busy {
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
		} else {
			return m.executeSlash(value)
		}
	}
	if m.sess.Runner == nil {
		m.appendNotice("no active session — use /new or /resume first")
		m.rerender()
		return nil
	}

	m.history = append(m.history, value)
	m.histIndex = len(m.history)
	m.follow = true
	m.turnStarts = append(m.turnStarts, len(m.items))
	m.items = append(m.items, &convItem{kind: itemUser, text: value})
	m.activeAssistant = nil
	m.activeThinking = nil
	m.resetRefCompletion()
	m.rerender() // clear the composer and show the message immediately
	return m.startTurn(value, true)
}

// submitWhileBusy turns composer input into steering for the running turn
// instead of rejecting it. A plain message steers; /steer works too; other
// slash commands need the turn to finish first.
func (m *Model) submitWhileBusy(value string) tea.Cmd {
	if strings.HasPrefix(value, "/") {
		if slashName(value) != "steer" {
			m.appendNotice("a turn is running — use /steer <guidance> or wait for it to finish")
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
	// Steering guidance reaches the model as a user message, so @ references
	// expand here too. This path is synchronous, so @diff may block the UI for
	// up to the diff timeout.
	expanded := newRefExpander(m.workDir()).expand(m.baseCtx, value)
	for _, notice := range expanded.Notices {
		m.appendNotice(notice)
	}
	if m.sess.Runner == nil || !m.sess.Runner.Steer(expanded.Prompt) {
		m.appendNotice("could not steer — the turn already finished or is shutting down")
		m.rerender()
		return nil
	}
	m.input.Reset()
	m.resetRefCompletion()
	m.history = append(m.history, value)
	m.histIndex = len(m.history)
	m.appendNotice("↳ steering the active turn: " + clipLine(value, 100))
	m.follow = true
	m.rerender()
	return nil
}

// startTurn launches one agent turn in a goroutine, streaming events into the
// model's message queue. expand controls whether @ references in prompt are
// expanded first; /retry replays an already-expanded prompt and must not
// expand again.
func (m *Model) startTurn(prompt string, expand bool) tea.Cmd {
	runner := m.sess.Runner
	ctx, cancel := context.WithCancel(m.baseCtx)
	m.busy = true
	m.interrupted = false
	m.sawError = false
	m.cancelTurn = cancel
	events := m.events
	done := m.baseCtx.Done()
	workDir := ""
	if expand {
		workDir = m.workDir()
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancel()
		emit := func(ev agent.Event) {
			select {
			case events <- agentEventMsg{ev: ev}:
			case <-done:
			case <-ctx.Done():
				// The turn is winding down; intermediate events may be
				// dropped, but turnDoneMsg below still lands.
			}
		}
		if expand {
			expanded := newRefExpander(workDir).expand(ctx, prompt)
			for _, notice := range expanded.Notices {
				emit(agent.Event{Type: agent.EventNotice, Text: notice})
			}
			prompt = expanded.Prompt
		}
		_, err := runner.RunTurn(ctx, prompt, emit)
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
	if m.cancelTurn != nil {
		m.cancelTurn()
		m.cancelTurn = nil
	}
	m.activeAssistant = nil
	m.activeThinking = nil
	m.follow = true
	m.resetRefCompletion()

	switch {
	case msg.err == nil:
	case errors.Is(msg.err, context.Canceled) || errors.Is(msg.err, context.DeadlineExceeded):
		if !m.interrupted {
			m.appendNotice("interrupted")
		}
	default:
		if !m.sawError {
			m.appendNotice("✗ " + msg.err.Error())
		}
	}
	m.refreshStats()
}

// interrupt cancels the in-flight turn without quitting.
func (m *Model) interrupt() {
	if m.cancelTurn != nil {
		m.cancelTurn()
	}
	if m.pendingApproval != nil {
		m.resolveApproval(tools.DecisionDeny)
	}
	m.interrupted = true
	m.appendNotice("interrupted — cancelling the turn")
	m.rerender()
}

// handleAgentEvent folds one streaming event into the transcript.
func (m *Model) handleAgentEvent(ev agent.Event) {
	switch ev.Type {
	case agent.EventTextDelta:
		if ev.Text == "" {
			return
		}
		if m.activeAssistant == nil {
			item := &convItem{kind: itemAssistant}
			m.items = append(m.items, item)
			m.activeAssistant = item
		}
		m.activeAssistant.text += ev.Text

	case agent.EventThinkingDelta:
		if ev.Text == "" {
			return
		}
		if m.activeThinking == nil {
			item := &convItem{kind: itemThinking}
			m.items = append(m.items, item)
			m.activeThinking = item
		}
		m.activeThinking.text += ev.Text

	case agent.EventToolStart:
		m.activeAssistant = nil
		m.activeThinking = nil
		card := &toolCard{
			id:      ev.ToolCallID,
			name:    ev.ToolName,
			args:    ev.ToolArgs,
			running: true,
			started: time.Now(),
		}
		m.items = append(m.items, &convItem{kind: itemTool, tool: card})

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
		}
		m.activeAssistant = nil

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
		}

	case agent.EventError:
		if ev.Err != nil {
			m.sawError = true
			if !errors.Is(ev.Err, context.Canceled) {
				m.items = append(m.items, &convItem{kind: itemError, text: ev.Err.Error()})
			}
		}

	case agent.EventDone:
		m.activeAssistant = nil
		m.activeThinking = nil
	}
}

func (m *Model) findToolItem(id, name string) *convItem {
	for i := len(m.items) - 1; i >= 0; i-- {
		item := m.items[i]
		if item.kind != itemTool || item.tool == nil {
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
	m.items = append(m.items, &convItem{kind: itemNotice, text: text})
}

// refreshStats samples the session counters. It must not run while a turn
// holds the runner's lock.
func (m *Model) refreshStats() {
	runner := m.sess.Runner
	if runner == nil || m.busy {
		return
	}
	ctx, cancel := context.WithTimeout(m.baseCtx, 3*time.Second)
	defer cancel()
	if stats, err := runner.Stats(ctx); err == nil {
		m.stats = stats
		m.hasStats = true
	}
}

// ---------------------------------------------------------------------------
// slash commands
// ---------------------------------------------------------------------------

// executeSlash dispatches a slash command. Everything runs synchronously
// except /compress and /goal, which run off the UI thread because they take
// long. /undo and /retry are special-cased because they change what the
// transcript shows and /retry immediately starts a new turn.
func (m *Model) executeSlash(line string) tea.Cmd {
	if name := slashName(line); name == "compress" || name == "goal" {
		session := m.sess
		ctx := m.baseCtx
		m.slashPending = true
		if name == "compress" {
			m.appendNotice("compressing context…")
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
		m.items = nil
		m.turnStarts = nil
		m.activeAssistant = nil
		m.activeThinking = nil
		m.usage = llm.Usage{}
		m.stats = agent.SessionStats{}
		m.hasStats = false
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
	return m.startTurn(prompt, false)
}

// pruneLastTurnItems drops the conversation items belonging to the most recent
// turn by popping the turnStarts stack (supporting repeated /undo calls).
func (m *Model) pruneLastTurnItems() {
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
	}
	m.appendNotice("approval: " + label)
	if len(m.approvalQueue) > 0 {
		next := m.approvalQueue[0]
		m.approvalQueue = m.approvalQueue[1:]
		m.pendingApproval = &next
	}
	m.rerender()
}

// ApprovalHandler returns the handler the TUI installs on the command guard.
func (m *Model) ApprovalHandler() tools.ApprovalHandler {
	return &approvalBridge{requests: m.approvals, done: m.baseCtx.Done()}
}

// ---------------------------------------------------------------------------
// commands & layout
// ---------------------------------------------------------------------------

func (m *Model) waitEvent() tea.Cmd {
	ch := m.events
	done := m.baseCtx.Done()
	return func() tea.Msg {
		select {
		case msg := <-ch:
			return msg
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
	available := m.height - 1 - 1 - composerHeight // header + hint + composer
	if available < 3 {
		available = 3
	}
	return layout{
		viewportHeight: available,
		composerY:      1 + available + 1,
		composerHeight: composerHeight,
	}
}

func (m *Model) rerender() {
	width := max(20, m.width)
	m.layout = m.computeLayout()
	m.viewport.SetWidth(width)
	m.viewport.SetHeight(m.layout.viewportHeight)
	m.input.SetWidth(width)
	m.viewport.SetContent(m.renderContent())
	if m.follow {
		m.viewport.GotoBottom()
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
