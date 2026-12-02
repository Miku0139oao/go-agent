package tui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// ---------------------------------------------------------------------------
// fixtures
// ---------------------------------------------------------------------------

// mockProvider is a scripted llm.Provider. Each Stream call consumes the next
// reply function and records the request it received.
type mockProvider struct {
	mu       sync.Mutex
	replies  []func(llm.ChatRequest) *llm.CompletionResponse
	calls    int
	requests []llm.ChatRequest
}

func (p *mockProvider) Name() string { return "mock" }

// lastRequest returns the most recent request the provider received.
func (p *mockProvider) lastRequest(t *testing.T) llm.ChatRequest {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		t.Fatal("provider received no requests")
	}
	return p.requests[len(p.requests)-1]
}

func (p *mockProvider) Stream(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	call := p.calls
	p.calls++
	p.requests = append(p.requests, req)
	var reply func(llm.ChatRequest) *llm.CompletionResponse
	if call < len(p.replies) {
		reply = p.replies[call]
	}
	p.mu.Unlock()

	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		if reply == nil {
			ch <- llm.StreamEvent{Type: llm.EventError, Err: fmt.Errorf("mock: no reply scripted for call %d", call)}
			return
		}
		resp := reply(req)
		if resp.Thinking != "" {
			ch <- llm.StreamEvent{Type: llm.EventThinkingDelta, Text: resp.Thinking}
		}
		if resp.Content != "" {
			half := len(resp.Content) / 2
			if half > 0 {
				ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: resp.Content[:half]}
				ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: resp.Content[half:]}
			} else {
				ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: resp.Content}
			}
		}
		for i := range resp.ToolCalls {
			tc := resp.ToolCalls[i]
			ch <- llm.StreamEvent{Type: llm.EventToolCallDone, ToolCall: &tc}
		}
		usage := resp.Usage
		ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: &usage}
		ch <- llm.StreamEvent{Type: llm.EventDone, FinishReason: "stop"}
	}()
	return ch, nil
}

func textReply(content string) func(llm.ChatRequest) *llm.CompletionResponse {
	return func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{
			Content: content,
			Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5},
		}
	}
}

// slowProvider streams one delta and then blocks until the request context is
// cancelled, which lets tests exercise interruption.
type slowProvider struct {
	once    sync.Once
	started chan struct{}
}

func newSlowProvider() *slowProvider { return &slowProvider{started: make(chan struct{})} }

func (p *slowProvider) Name() string { return "slow" }

func (p *slowProvider) Stream(ctx context.Context, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.once.Do(func() { close(p.started) })
	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		select {
		case ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: "working"}:
		case <-ctx.Done():
			return
		}
		<-ctx.Done()
	}()
	return ch, nil
}

type testEnv struct {
	t       *testing.T
	opts    Options
	store   *store.Store
	mem     *memory.Store
	loader  *skills.Loader
	paths   config.Paths
	workDir string
}

func newTestEnv(t *testing.T, provider llm.Provider) *testEnv {
	t.Helper()
	home := t.TempDir()
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mem := memory.New(paths.MemoriesDir, 0, 0)
	loader := skills.NewLoader(paths.SkillsDir, nil, nil)
	workDir := t.TempDir()

	// One sample skill so /skills has something to list.
	skillDir := filepath.Join(paths.SkillsDir, "demo")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: demo\ndescription: demo skill\n---\nbody\n"), 0o644); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.MaxIterations = 6
	registry := tools.NewRegistry()
	registry.Register(tools.NewReadFileTool(workDir))
	guard := tools.NewCommandGuard(tools.ApprovalAsk, nil)

	newRunner := func(ctx context.Context, resumeID string) (*agent.SessionRunner, error) {
		sub := agent.NewSubagentRunner(agent.SubagentConfig{
			Provider:  provider,
			Store:     st,
			SessionID: func() string { return "tui-test" },
		}, 0)
		return agent.NewSessionRunner(ctx, agent.RunnerConfig{
			Config:       cfg,
			Paths:        paths,
			Store:        st,
			Memory:       mem,
			SkillsLoader: loader,
			Provider:     provider,
			Registry:     registry,
			WorkingDir:   workDir,
			Source:       "test",
			Guard:        guard,
			AgentJobs:    sub.AgentJobs(),
		}, resumeID)
	}
	runner, err := newRunner(context.Background(), "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	return &testEnv{
		t: t,
		opts: Options{
			Runner:       runner,
			Config:       cfg,
			Store:        st,
			Memory:       mem,
			Skills:       loader,
			Guard:        guard,
			NewSessionFn: newRunner,
			WorkDir:      workDir,
		},
		store:   st,
		mem:     mem,
		loader:  loader,
		paths:   paths,
		workDir: workDir,
	}
}

func toolCall(id, name, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: name, Arguments: args}
}

func stripANSI(s string) string { return ansi.Strip(s) }

// keyPress builds the v2 key message for a keystroke string.
func keyPress(stroke string) tea.KeyPressMsg {
	switch stroke {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	case "ctrl+o":
		return tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl}
	case "ctrl+j":
		return tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl}
	case "ctrl+k":
		return tea.KeyPressMsg{Code: 'k', Mod: tea.ModCtrl}
	case "ctrl+u":
		return tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl}
	case "ctrl+d":
		return tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl}
	case "ctrl+l":
		return tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl}
	case "ctrl+n":
		return tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl}
	case "ctrl+p":
		return tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "pgup":
		return tea.KeyPressMsg{Code: tea.KeyPgUp}
	case "pgdown":
		return tea.KeyPressMsg{Code: tea.KeyPgDown}
	default:
		runes := []rune(stroke)
		return tea.KeyPressMsg{Code: runes[0], Text: stroke}
	}
}

// typeKeys feeds each character of s through Update as a key press.
func typeKeys(m *Model, s string) {
	for _, r := range s {
		_, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// drainTurn reads the model's event queue until the turn finishes.
func drainTurn(t *testing.T, m *Model) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-m.events:
			_, _ = m.Update(msg)
			if _, done := msg.(turnDoneMsg); done {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for the turn to finish")
		}
	}
}

// waitPendingSteer polls the runner's steer queue until it reaches want. A
// redirect is consumed by the running turn asynchronously, so tests must wait
// for delivery instead of asserting an immediate count.
func waitPendingSteer(t *testing.T, runner *agent.SessionRunner, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runner.PendingSteer() != want {
		if time.Now().After(deadline) {
			t.Fatalf("PendingSteer = %d, want %d", runner.PendingSteer(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func viewContent(m *Model) string {
	return stripANSI(m.View().Content)
}

// ---------------------------------------------------------------------------
// RunSingleQuery
// ---------------------------------------------------------------------------

func TestRunSingleQueryStreamsTextAndToolActivity(t *testing.T) {
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{
				ToolCalls: []llm.ToolCall{toolCall("c1", "read_file", `{"path":"note.txt"}`)},
				Usage:     llm.Usage{InputTokens: 3, OutputTokens: 1},
			}
		},
		textReply("done reading"),
	}}
	env := newTestEnv(t, provider)
	if err := os.WriteFile(filepath.Join(env.workDir, "note.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatalf("write note: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := RunSingleQuery(context.Background(), env.opts, "read note.txt", &stdout, &stderr); err != nil {
		t.Fatalf("RunSingleQuery: %v", err)
	}

	if got := stdout.String(); !strings.Contains(got, "done reading") {
		t.Errorf("stdout missing assistant text: %q", got)
	}
	if got := stdout.String(); !strings.HasSuffix(got, "\n") {
		t.Errorf("stdout must end with a newline: %q", got)
	}
	if got := stderr.String(); !strings.Contains(got, "read_file") {
		t.Errorf("stderr missing tool activity: %q", got)
	}
	if got := stderr.String(); strings.Contains(got, "done reading") {
		t.Errorf("assistant text leaked to stderr: %q", got)
	}
}

func TestRunSingleQueryReportsFailure(t *testing.T) {
	provider := &mockProvider{} // no replies: the mock errors
	env := newTestEnv(t, provider)

	var stdout, stderr bytes.Buffer
	err := RunSingleQuery(context.Background(), env.opts, "boom", &stdout, &stderr)
	if err == nil {
		t.Fatal("expected an error from a failing turn")
	}
	if !strings.Contains(stderr.String(), "mock") {
		t.Errorf("stderr should carry the failure: %q", stderr.String())
	}
}

// ---------------------------------------------------------------------------
// slash commands
// ---------------------------------------------------------------------------

func TestAgentsSlashCommand(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	session := NewSession(env.opts)
	ctx := context.Background()

	job := &store.SubagentJob{
		ID:        "job-1",
		SessionID: "tui-test",
		Goal:      "index the logs",
		Status:    store.SubagentRunning,
		Branch:    "agent/job-1",
		CreatedAt: time.Now().UTC(),
	}
	if err := env.store.CreateSubagentJob(ctx, job); err != nil {
		t.Fatalf("CreateSubagentJob: %v", err)
	}

	handled, out, _, err := HandleSlashCommand(ctx, session, "/agents")
	if !handled || err != nil {
		t.Fatalf("/agents handled=%v err=%v", handled, err)
	}
	if !strings.Contains(out, "job-1") || !strings.Contains(out, "index the logs") {
		t.Fatalf("/agents output = %q", out)
	}

	_, out, _, err = HandleSlashCommand(ctx, session, "/agents status job-1")
	if err != nil {
		t.Fatalf("/agents status err = %v", err)
	}
	if !strings.Contains(out, "branch: agent/job-1") || !strings.Contains(out, "status: running") {
		t.Fatalf("/agents status output = %q", out)
	}

	_, out, _, _ = HandleSlashCommand(ctx, session, "/agents cancel job-1")
	if !strings.Contains(out, "no running job") {
		t.Fatalf("/agents cancel output = %q", out)
	}
	_, out, _, _ = HandleSlashCommand(ctx, session, "/agents steer job-1 keep going")
	if !strings.Contains(out, "no running job") {
		t.Fatalf("/agents steer output = %q", out)
	}
	_, out, _, _ = HandleSlashCommand(ctx, session, "/agents status nope")
	if !strings.Contains(out, "no subagent job") {
		t.Fatalf("/agents missing status output = %q", out)
	}
}

func TestHandleSlashCommand(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	session := NewSession(env.opts)
	ctx := context.Background()

	if handled, _, _, err := HandleSlashCommand(ctx, session, "just a prompt"); handled || err != nil {
		t.Fatalf("plain prompt: handled=%v err=%v", handled, err)
	}

	cases := []struct {
		line     string
		want     string
		wantQuit bool
	}{
		{"/help", "commands:", false},
		{"/status", "provider  mock", false},
		{"/memory", "memory", false},
		{"/skills", "demo", false},
		{"/yolo", "YOLO", false},
		{"/yolo off", "ASK", false},
		{"/compress", "compress", false},
		{"/new", "started session", false},
		{"/sessions", "recent sessions:", false},
		{"/quit", "bye", true},
	}
	for _, tc := range cases {
		handled, output, quit, err := HandleSlashCommand(ctx, session, tc.line)
		if !handled {
			t.Errorf("%s: not handled", tc.line)
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.line, err)
			continue
		}
		if !strings.Contains(output, tc.want) {
			t.Errorf("%s: output %q does not contain %q", tc.line, output, tc.want)
		}
		if quit != tc.wantQuit {
			t.Errorf("%s: quit=%v want %v", tc.line, quit, tc.wantQuit)
		}
	}

	if handled, output, _, _ := HandleSlashCommand(ctx, session, "/nope"); !handled || !strings.Contains(output, "unknown command") {
		t.Errorf("unknown command handling: handled=%v output=%q", handled, output)
	}
}

// ---------------------------------------------------------------------------
// plain REPL
// ---------------------------------------------------------------------------

func TestRunPlainREPLScript(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("mock reply"),
	}})

	var out, errOut bytes.Buffer
	script := "hello there\n/status\n/quit\n"
	if err := RunPlainREPL(context.Background(), env.opts, strings.NewReader(script), &out, &errOut); err != nil {
		t.Fatalf("RunPlainREPL: %v", err)
	}

	text := out.String()
	for _, want := range []string{"mock reply", "provider  mock", "bye"} {
		if !strings.Contains(text, want) {
			t.Errorf("REPL output missing %q:\n%s", want, text)
		}
	}
	if errOut.Len() != 0 {
		t.Errorf("unexpected stderr output: %q", errOut.String())
	}
}

func TestRunPlainREPLSessionSwitch(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})

	var out, errOut bytes.Buffer
	script := "/new\n/status\n/quit\n"
	if err := RunPlainREPL(context.Background(), env.opts, strings.NewReader(script), &out, &errOut); err != nil {
		t.Fatalf("RunPlainREPL: %v", err)
	}
	if !strings.Contains(out.String(), "started session") {
		t.Errorf("expected /new output, got:\n%s", out.String())
	}
}

// ---------------------------------------------------------------------------
// TUI model
// ---------------------------------------------------------------------------

func TestModelWindowSizeAndSlashAutocomplete(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	m := NewModel(context.Background(), env.opts)

	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if m.width != 100 || m.height != 30 {
		t.Fatalf("window size = %dx%d, want 100x30", m.width, m.height)
	}
	if m.viewport.Width() != 100 || m.viewport.Height() <= 0 {
		t.Fatalf("viewport = %dx%d", m.viewport.Width(), m.viewport.Height())
	}

	// Typing "/ne" must offer a filtered autocomplete bar.
	typeKeys(m, "/ne")
	matches := m.slashMatches()
	if len(matches) != 1 || matches[0].name != "new" {
		t.Fatalf("slash matches = %+v, want [/new]", matches)
	}
	if hint := viewContent(m); !strings.Contains(hint, "/new") {
		t.Errorf("hint bar missing /new:\n%s", hint)
	}

	// Tab completes the top match.
	_, _ = m.Update(keyPress("tab"))
	if got := m.input.Value(); got != "/new " {
		t.Fatalf("after tab composer = %q, want %q", got, "/new ")
	}

	// Enter runs the completed command.
	before := m.sess.Runner.SessionID()
	_, _ = m.Update(keyPress("enter"))
	if m.sess.Runner == nil || m.sess.Runner.SessionID() == before {
		t.Fatalf("/new did not switch sessions (still %s)", before)
	}
	if content := stripANSI(m.viewport.GetContent()); !strings.Contains(content, "started session") {
		t.Errorf("transcript missing /new notice:\n%s", content)
	}
}

func TestModelStreamingEventsAndToolCards(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.Update(agentEventMsg{ev: agent.Event{Type: agent.EventTextDelta, Text: "hello "}})
	m.Update(agentEventMsg{ev: agent.Event{Type: agent.EventTextDelta, Text: "world"}})
	m.Update(agentEventMsg{ev: agent.Event{Type: agent.EventThinkingDelta, Text: "weighing options"}})

	content := stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "hello world") {
		t.Errorf("assistant text missing:\n%s", content)
	}
	if !strings.Contains(content, "weighing options") {
		t.Errorf("active thinking text missing:\n%s", content)
	}

	m.Update(agentEventMsg{ev: agent.Event{Type: agent.EventToolStart, ToolCallID: "t1", ToolName: "read_file", ToolArgs: `{"path":"a.txt"}`}})

	content = stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "read_file") {
		t.Errorf("tool card missing:\n%s", content)
	}
	// The completed thinking block folds to its summary line.
	if strings.Contains(content, "weighing options") {
		t.Errorf("completed thinking should start folded:\n%s", content)
	}
	if !strings.Contains(content, "Thought") {
		t.Errorf("thinking summary missing:\n%s", content)
	}

	// Tab focuses the scrollback (last block selected), k moves up to the
	// thinking block, and Enter unfolds it.
	_, _ = m.Update(keyPress("tab"))
	if m.focus != focusScrollback {
		t.Fatalf("tab did not focus the scrollback")
	}
	_, _ = m.Update(keyPress("up"))
	_, _ = m.Update(keyPress("enter"))
	content = stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "weighing options") {
		t.Errorf("unfolded thinking text missing:\n%s", content)
	}
	// Fold it again and return to the prompt.
	_, _ = m.Update(keyPress("enter"))
	_, _ = m.Update(keyPress("tab"))
	if m.focus != focusPrompt {
		t.Fatalf("tab did not return focus to the prompt")
	}
	content = stripANSI(m.viewport.GetContent())
	if strings.Contains(content, "weighing options") {
		t.Errorf("thinking text still visible after folding:\n%s", content)
	}

	m.Update(agentEventMsg{ev: agent.Event{
		Type: agent.EventToolEnd, ToolCallID: "t1", ToolName: "read_file",
		ToolOutput: "secret-output", ToolDuration: 12 * time.Millisecond,
	}})

	content = stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "12ms") {
		t.Errorf("tool duration missing:\n%s", content)
	}
	if strings.Contains(content, "secret-output") {
		t.Errorf("collapsed tool output must be hidden:\n%s", content)
	}

	// Ctrl+O expands tool output.
	_, _ = m.Update(keyPress("ctrl+o"))
	content = stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "secret-output") {
		t.Errorf("expanded tool output missing:\n%s", content)
	}

	// ... and collapses it again.
	_, _ = m.Update(keyPress("ctrl+o"))
	content = stripANSI(m.viewport.GetContent())
	if strings.Contains(content, "secret-output") {
		t.Errorf("tool output still visible after collapsing:\n%s", content)
	}
}

func TestModelHistoryNavigation(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	m := NewModel(context.Background(), env.opts)
	m.history = []string{"first", "second"}
	m.histIndex = len(m.history)

	_, _ = m.Update(keyPress("up"))
	if got := m.input.Value(); got != "second" {
		t.Fatalf("history up = %q, want second", got)
	}
	_, _ = m.Update(keyPress("up"))
	if got := m.input.Value(); got != "first" {
		t.Fatalf("history up = %q, want first", got)
	}
	_, _ = m.Update(keyPress("down"))
	if got := m.input.Value(); got != "second" {
		t.Fatalf("history down = %q, want second", got)
	}
	_, _ = m.Update(keyPress("down"))
	if got := m.input.Value(); got != "" {
		t.Fatalf("history down at draft = %q, want empty", got)
	}
}

func TestModelApprovalModalResolvesHandler(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	m := NewModel(context.Background(), env.opts)

	request := func() (approvalRequest, <-chan tools.ApprovalDecision) {
		t.Helper()
		bridge := m.ApprovalHandler()
		decisions := make(chan tools.ApprovalDecision, 1)
		go func() {
			decision, _ := bridge.RequestApproval(context.Background(), tools.ApprovalRequest{
				ID: "req-1", Command: "rm -rf /tmp/x", Reason: "recursive forced delete",
			})
			decisions <- decision
		}()
		select {
		case req := <-m.approvals:
			return req, decisions
		case <-time.After(2 * time.Second):
			t.Fatal("approval request never reached the TUI")
			return approvalRequest{}, nil
		}
	}

	// y → allow once
	req, decisions := request()
	m.Update(approvalMsg{req: req})
	if m.pendingApproval == nil {
		t.Fatal("approval modal not shown")
	}
	view := viewContent(m)
	for _, want := range []string{"approval required", "rm -rf /tmp/x", "recursive forced delete"} {
		if !strings.Contains(view, want) {
			t.Errorf("modal missing %q:\n%s", want, view)
		}
	}
	m.Update(keyPress("y"))
	if got := <-decisions; got != tools.DecisionAllowOnce {
		t.Fatalf("decision = %q, want allow-once", got)
	}
	if m.pendingApproval != nil {
		t.Fatal("modal still open after y")
	}

	// a → allow session
	req, decisions = request()
	m.Update(approvalMsg{req: req})
	m.Update(keyPress("a"))
	if got := <-decisions; got != tools.DecisionAllowSession {
		t.Fatalf("decision = %q, want allow-session", got)
	}

	// n → deny
	req, decisions = request()
	m.Update(approvalMsg{req: req})
	m.Update(keyPress("n"))
	if got := <-decisions; got != tools.DecisionDeny {
		t.Fatalf("decision = %q, want deny", got)
	}

	// esc → deny
	req, decisions = request()
	m.Update(approvalMsg{req: req})
	m.Update(keyPress("esc"))
	if got := <-decisions; got != tools.DecisionDeny {
		t.Fatalf("esc decision = %q, want deny", got)
	}
}

func TestModelEscCancelsInFlightTurn(t *testing.T) {
	provider := newSlowProvider()
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.input.SetValue("do something slow")
	_, cmd := m.Update(keyPress("enter"))
	if cmd == nil {
		t.Fatal("submit did not return a command")
	}
	select {
	case <-provider.started:
	case <-time.After(3 * time.Second):
		t.Fatal("turn never started")
	}
	if !m.busy {
		t.Fatal("model should be busy while the turn runs")
	}

	// Esc cancels without quitting.
	_, _ = m.Update(keyPress("esc"))
	drainTurn(t, m)

	if m.busy {
		t.Fatal("model still busy after interrupt")
	}
	content := stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "interrupted") {
		t.Errorf("transcript missing interrupt notice:\n%s", content)
	}
}

func TestModelCtrlCRequiresTwoPresses(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	m := NewModel(context.Background(), env.opts)

	_, first := m.Update(keyPress("ctrl+c"))
	if first != nil {
		t.Fatal("first ctrl+c must not quit")
	}
	if content := stripANSI(m.viewport.GetContent()); !strings.Contains(content, "ctrl+c again") {
		t.Errorf("missing quit hint:\n%s", content)
	}
	_, second := m.Update(keyPress("ctrl+c"))
	if second == nil {
		t.Fatal("second ctrl+c should return the quit command")
	}
}

func TestModelToolCardKeepsArgsOneLine(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	m := NewModel(context.Background(), env.opts)
	m.Update(agentEventMsg{ev: agent.Event{
		Type: agent.EventToolStart, ToolCallID: "t9", ToolName: "terminal",
		ToolArgs: "{\n  \"command\": \"ls -la\"\n}",
	}})
	content := stripANSI(m.viewport.GetContent())
	if strings.Contains(content, "\n\n  \"command\"") {
		t.Errorf("tool args should render on one line:\n%s", content)
	}
	if !strings.Contains(content, "terminal") {
		t.Errorf("tool name missing:\n%s", content)
	}
}

// ---------------------------------------------------------------------------
// undo / retry / export / effort
// ---------------------------------------------------------------------------

func TestSlashUndoRemovesLastTurn(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("first answer")}})
	ctx := context.Background()
	session := NewSession(env.opts)

	if _, err := env.opts.Runner.RunTurn(ctx, "hello undo", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	handled, output, quit, err := HandleSlashCommand(ctx, session, "/undo")
	if !handled || err != nil || quit {
		t.Fatalf("/undo: handled=%v quit=%v err=%v", handled, quit, err)
	}
	if !strings.Contains(output, "removed the last turn") || !strings.Contains(output, "hello undo") {
		t.Fatalf("/undo output = %q", output)
	}
	msgs, err := env.store.GetAllMessages(ctx, env.opts.Runner.SessionID())
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("after /undo %d message(s) remain, want 0", len(msgs))
	}

	_, output, _, err = HandleSlashCommand(ctx, session, "/undo")
	if err != nil || !strings.Contains(output, "nothing to undo") {
		t.Fatalf("second /undo output = %q err=%v", output, err)
	}
	if !containsString(SlashCommands(), "undo") || !containsString(SlashCommands(), "retry") {
		t.Fatalf("slash command list missing undo/retry: %v", SlashCommands())
	}

	// Direct dispatch recognizes /retry (the front ends intercept it first).
	handled, retryOut, quit, err := HandleSlashCommand(ctx, session, "/retry")
	if !handled || quit || err != nil || !strings.Contains(retryOut, "retry") {
		t.Fatalf("/retry dispatch: handled=%v quit=%v err=%v output=%q", handled, quit, err, retryOut)
	}
}

func TestPlainREPLRetryRerunsPrompt(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("first answer"),
		textReply("second answer"),
	}})

	var out, errOut bytes.Buffer
	script := "hello retry\n/retry\n/quit\n"
	if err := RunPlainREPL(context.Background(), env.opts, strings.NewReader(script), &out, &errOut); err != nil {
		t.Fatalf("RunPlainREPL: %v", err)
	}
	text := out.String()
	for _, want := range []string{"first answer", "second answer"} {
		if !strings.Contains(text, want) {
			t.Errorf("REPL output missing %q:\n%s", want, text)
		}
	}
	if !strings.Contains(errOut.String(), "retrying") {
		t.Errorf("stderr missing retry notice: %q", errOut.String())
	}

	msgs, err := env.store.GetAllMessages(context.Background(), env.opts.Runner.SessionID())
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("history has %d messages after retry, want 2", len(msgs))
	}
	if msgs[0].Role != "user" || !strings.Contains(msgs[0].Content, "hello retry") {
		t.Fatalf("first message = %+v", msgs[0])
	}
	if msgs[1].Role != "assistant" || !strings.Contains(msgs[1].Content, "second answer") {
		t.Fatalf("second message = %+v", msgs[1])
	}

	// /retry with an empty history reports cleanly instead of erroring.
	fresh := newTestEnv(t, &mockProvider{})
	var out2, errOut2 bytes.Buffer
	if err := RunPlainREPL(context.Background(), fresh.opts, strings.NewReader("/retry\n/quit\n"), &out2, &errOut2); err != nil {
		t.Fatalf("RunPlainREPL retry-empty: %v", err)
	}
	if !strings.Contains(out2.String(), "nothing to retry") {
		t.Errorf("empty retry output:\n%s", out2.String())
	}
}

func TestSlashExportInlineAndToFile(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("exported reply")}})
	ctx := context.Background()
	session := NewSession(env.opts)
	if _, err := env.opts.Runner.RunTurn(ctx, "summarize me", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	_, inline, _, err := HandleSlashCommand(ctx, session, "/export")
	if err != nil {
		t.Fatalf("/export: %v", err)
	}
	for _, want := range []string{"## User", "summarize me", "## Assistant", "exported reply"} {
		if !strings.Contains(inline, want) {
			t.Errorf("/export output missing %q:\n%s", want, inline)
		}
	}

	path := filepath.Join(t.TempDir(), "transcript.md")
	_, output, _, err := HandleSlashCommand(ctx, session, "/export "+path)
	if err != nil {
		t.Fatalf("/export file: %v", err)
	}
	if !strings.Contains(output, "exported") || !strings.Contains(output, path) {
		t.Fatalf("/export file output = %q", output)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read exported file: %v", err)
	}
	if !strings.Contains(string(data), "exported reply") {
		t.Fatalf("exported file missing assistant text:\n%s", data)
	}
}

func TestSlashEffort(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	ctx := context.Background()
	session := NewSession(env.opts)

	_, output, _, err := HandleSlashCommand(ctx, session, "/effort")
	if err != nil || !strings.Contains(output, "default") {
		t.Fatalf("/effort output = %q err=%v", output, err)
	}

	_, output, _, err = HandleSlashCommand(ctx, session, "/effort HIGH")
	if err != nil || !strings.Contains(output, "high") {
		t.Fatalf("/effort high output = %q err=%v", output, err)
	}
	if got := env.opts.Runner.ReasoningEffort(); got != "high" {
		t.Fatalf("runner effort = %q, want high", got)
	}

	if _, _, _, err := HandleSlashCommand(ctx, session, "/effort insane"); err == nil {
		t.Fatal("/effort insane succeeded, want error")
	}
	_, output, _, err = HandleSlashCommand(ctx, session, "/effort default")
	if err != nil || !strings.Contains(output, "default") {
		t.Fatalf("/effort default output = %q err=%v", output, err)
	}
	if got := env.opts.Runner.ReasoningEffort(); got != "" {
		t.Fatalf("runner effort after default = %q, want empty", got)
	}
}

func TestModelUndoAndRetry(t *testing.T) {
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("first answer"),
		textReply("second answer"),
	}}
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.input.SetValue("hello model")
	if _, cmd := m.Update(keyPress("enter")); cmd == nil {
		t.Fatal("submit did not return a command")
	}
	drainTurn(t, m)
	if content := stripANSI(m.viewport.GetContent()); !strings.Contains(content, "first answer") {
		t.Fatalf("transcript missing first answer:\n%s", content)
	}

	// /retry prunes the previous turn and starts the re-run immediately.
	m.input.SetValue("/retry")
	_, cmd := m.Update(keyPress("enter"))
	if cmd == nil {
		t.Fatal("/retry did not start a new turn")
	}
	drainTurn(t, m)
	content := stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "second answer") {
		t.Fatalf("transcript missing retried answer:\n%s", content)
	}
	if !strings.Contains(content, "retrying") {
		t.Fatalf("transcript missing retry notice:\n%s", content)
	}

	msgs, err := env.store.GetAllMessages(context.Background(), env.opts.Runner.SessionID())
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("history has %d messages after TUI retry, want 2", len(msgs))
	}

	// /undo prunes the rendered turn and the stored rows.
	m.input.SetValue("/undo")
	if _, cmd := m.Update(keyPress("enter")); cmd != nil {
		t.Fatal("/undo should not launch a turn")
	}
	content = stripANSI(m.viewport.GetContent())
	if strings.Contains(content, "second answer") {
		t.Fatalf("transcript still shows the undone answer:\n%s", content)
	}
	if !strings.Contains(content, "removed the last turn") {
		t.Fatalf("transcript missing /undo notice:\n%s", content)
	}
	msgs, err = env.store.GetAllMessages(context.Background(), env.opts.Runner.SessionID())
	if err != nil {
		t.Fatalf("GetAllMessages after undo: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("after TUI /undo %d message(s) remain, want 0", len(msgs))
	}
}

func TestModelHeaderShowsEffort(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})

	if content := viewContent(m); strings.Contains(content, "(off)") {
		t.Fatalf("composer shows effort off:\n%s", content)
	}
	if err := env.opts.Runner.SetReasoningEffort("xhigh"); err != nil {
		t.Fatalf("SetReasoningEffort: %v", err)
	}
	// The composer label is cached outside the View path; slash commands
	// refresh it after execution, so mirror that here.
	m.refreshStats()
	m.rerender()
	content := viewContent(m)
	if !strings.Contains(content, "gpt-4o (xhigh)") {
		t.Fatalf("composer border missing model and effort:\n%s", content)
	}
	if err := env.opts.Runner.SetReasoningEffort("off"); err != nil {
		t.Fatalf("SetReasoningEffort(off): %v", err)
	}
	m.refreshStats()
	m.rerender()
	content = viewContent(m)
	if strings.Contains(content, "(off)") {
		t.Fatalf("composer shows effort off:\n%s", content)
	}
}

func TestRunSingleQueryWithMediaAttachesImages(t *testing.T) {
	var captured llm.ChatRequest
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(req llm.ChatRequest) *llm.CompletionResponse {
			captured = req
			return &llm.CompletionResponse{Content: "image seen", Usage: llm.Usage{InputTokens: 2, OutputTokens: 1}}
		},
		textReply("image only"),
	}}
	env := newTestEnv(t, provider)

	images := []llm.ImagePart{{
		MIMEType: "image/png",
		Data:     []byte("\x89PNG\r\n\x1a\nfake"),
		Filename: "shot.png",
	}}
	var stdout, stderr bytes.Buffer
	if err := RunSingleQueryWithMedia(context.Background(), env.opts, "describe this", images, &stdout, &stderr); err != nil {
		t.Fatalf("RunSingleQueryWithMedia: %v", err)
	}
	if !strings.Contains(stdout.String(), "image seen") {
		t.Fatalf("stdout missing reply: %q", stdout.String())
	}

	var userMsg *llm.Message
	for i := range captured.Messages {
		if captured.Messages[i].Role == llm.RoleUser {
			userMsg = &captured.Messages[i]
		}
	}
	if userMsg == nil || len(userMsg.Images) != 1 {
		t.Fatalf("request user message images = %+v", userMsg)
	}
	if userMsg.Images[0].MIMEType != "image/png" || userMsg.Images[0].Filename != "shot.png" {
		t.Fatalf("attached image = %+v", userMsg.Images[0])
	}
	if !strings.Contains(userMsg.Content, "describe this") {
		t.Fatalf("user content = %q", userMsg.Content)
	}

	// An image-only prompt (no text) is accepted.
	var stdout2, stderr2 bytes.Buffer
	if err := RunSingleQueryWithMedia(context.Background(), env.opts, "", images, &stdout2, &stderr2); err != nil {
		t.Fatalf("image-only prompt: %v", err)
	}
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
