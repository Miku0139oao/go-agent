package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go-agent/internal/config"
	"go-agent/internal/cron"
	"go-agent/internal/llm"
	"go-agent/internal/memory"
	"go-agent/internal/skills"
	"go-agent/internal/store"
	"go-agent/internal/tools"
)

// Compile-time contract checks.
var (
	_ Adapter           = (*mockAdapter)(nil)
	_ llm.Provider      = (*mockProvider)(nil)
	_ cron.DeliveryFunc = (*Router)(nil).Deliver
	_ tools.Tool        = echoTool{}
)

// ---------------------------------------------------------------------------
// mocks
// ---------------------------------------------------------------------------

type sentMessage struct {
	Target Target
	Text   string
}

type approvalCall struct {
	Target Target
	Req    tools.ApprovalRequest
}

// mockAdapter is an Adapter that records everything and never talks to a
// network.
type mockAdapter struct {
	name string

	mu        sync.Mutex
	sent      []sentMessage
	typing    []Target
	approvals []approvalCall
	decision  tools.ApprovalDecision
	startErr  error
	onMessage func(context.Context, IncomingMessage)
	started   bool
	stopped   bool
	stopCh    chan struct{}
	stopOnce  sync.Once
}

func newMockAdapter(name string) *mockAdapter {
	return &mockAdapter{
		name:     name,
		decision: tools.DecisionDeny,
		stopCh:   make(chan struct{}),
	}
}

func (a *mockAdapter) Name() string { return a.name }

func (a *mockAdapter) Start(ctx context.Context, onMessage func(context.Context, IncomingMessage)) error {
	a.mu.Lock()
	a.started = true
	a.onMessage = onMessage
	startErr := a.startErr
	a.mu.Unlock()
	if startErr != nil {
		return startErr
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-a.stopCh:
		return nil
	}
}

func (a *mockAdapter) SendText(_ context.Context, target Target, text string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, sentMessage{Target: target, Text: text})
	return nil
}

func (a *mockAdapter) SendTyping(_ context.Context, target Target) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.typing = append(a.typing, target)
	return nil
}

func (a *mockAdapter) RequestApproval(_ context.Context, target Target, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.approvals = append(a.approvals, approvalCall{Target: target, Req: req})
	return a.decision, nil
}

func (a *mockAdapter) Stop(_ context.Context) error {
	a.mu.Lock()
	a.stopped = true
	a.mu.Unlock()
	a.stopOnce.Do(func() { close(a.stopCh) })
	return nil
}

func (a *mockAdapter) setDecision(d tools.ApprovalDecision) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.decision = d
}

func (a *mockAdapter) sentMessages() []sentMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]sentMessage(nil), a.sent...)
}

func (a *mockAdapter) sentTexts() []string {
	msgs := a.sentMessages()
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Text
	}
	return out
}

func (a *mockAdapter) lastText() string {
	msgs := a.sentMessages()
	if len(msgs) == 0 {
		return ""
	}
	return msgs[len(msgs)-1].Text
}

func (a *mockAdapter) approvalCalls() []approvalCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]approvalCall(nil), a.approvals...)
}

func (a *mockAdapter) typingCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.typing)
}

func (a *mockAdapter) callback() func(context.Context, IncomingMessage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.onMessage
}

func (a *mockAdapter) isStarted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.started
}

func (a *mockAdapter) isStopped() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopped
}

// mockProvider is an llm.Provider driven by a test-supplied function.
type mockProvider struct {
	name string

	mu       sync.Mutex
	fn       func(ctx context.Context, req llm.ChatRequest) (*llm.CompletionResponse, error)
	requests []llm.ChatRequest
}

func (p *mockProvider) Name() string { return p.name }

func (p *mockProvider) setFn(fn func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fn = fn
}

func (p *mockProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	fn := p.fn
	p.mu.Unlock()
	if fn == nil {
		return nil, errors.New("mock provider has no function")
	}

	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		resp, err := fn(ctx, req)
		if err != nil {
			ch <- llm.StreamEvent{Type: llm.EventError, Err: err}
			return
		}
		if resp == nil {
			resp = &llm.CompletionResponse{}
		}
		if resp.Content != "" {
			ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: resp.Content}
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

func (p *mockProvider) snapshotRequests() []llm.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.ChatRequest(nil), p.requests...)
}

// echoTool is a tiny extra tool used to verify RouterConfig.ExtraTools wiring.
type echoTool struct{}

func (echoTool) Name() string        { return "echo_extra" }
func (echoTool) Description() string { return "Returns a fixed marker." }
func (echoTool) ParametersSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (echoTool) Execute(context.Context, json.RawMessage) (string, error) { return "extra-ok", nil }

// ---------------------------------------------------------------------------
// fixture
// ---------------------------------------------------------------------------

type routerFixture struct {
	t   *testing.T
	cfg *config.Config
	// paths is the sole temporary directory root; every file lands under it.
	paths       config.Paths
	workingDir  string
	store       *store.Store
	memoryStore *memory.Store
	skillsDir   string
	skills      *skills.Loader
	provider    *mockProvider
	extraTools  []tools.Tool
	factory     func(providerKind, model string) (llm.Provider, error)

	factoryMu    sync.Mutex
	factoryCalls [][2]string

	router  *Router
	adapter *mockAdapter
}

func newRouterFixture(t *testing.T, extra ...tools.Tool) *routerFixture {
	t.Helper()
	dir := t.TempDir()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	skillsDir := filepath.Join(dir, "skills")
	skillDir := filepath.Join(skillsDir, "demo")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("create skill dir: %v", err)
	}
	skillFile := "---\nname: demo-skill\ndescription: Demo skill for router tests\n---\n\nDo the demo.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillFile), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	memStore := memory.New(filepath.Join(dir, "memories"), 0, 0)
	if _, err := memStore.Add(memory.TargetMemory, "prefers direct answers"); err != nil {
		t.Fatalf("memory add: %v", err)
	}
	if _, err := memStore.Add(memory.TargetUser, "name is Ada"); err != nil {
		t.Fatalf("memory add: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.Model = "test-model"
	cfg.MaxIterations = 6

	prov := &mockProvider{name: "mock", fn: textReply("mock reply")}

	f := &routerFixture{
		t:           t,
		cfg:         cfg,
		paths:       config.NewPaths(dir),
		workingDir:  dir,
		store:       st,
		memoryStore: memStore,
		skillsDir:   skillsDir,
		skills:      skills.NewLoader(skillsDir, nil, nil),
		provider:    prov,
		extraTools:  extra,
	}
	f.factory = func(providerKind, model string) (llm.Provider, error) {
		f.factoryMu.Lock()
		f.factoryCalls = append(f.factoryCalls, [2]string{providerKind, model})
		f.factoryMu.Unlock()
		return prov, nil
	}

	f.adapter = newMockAdapter("discord")
	f.router = f.makeRouter(f.adapter)
	return f
}

// makeRouter builds an additional router over the same store, simulating a
// process restart.
func (f *routerFixture) makeRouter(adapter *mockAdapter) *Router {
	r := NewRouter(RouterConfig{
		Config:          f.cfg,
		Paths:           f.paths,
		Store:           f.store,
		Memory:          f.memoryStore,
		SkillsLoader:    f.skills,
		WorkingDir:      f.workingDir,
		ExtraTools:      f.extraTools,
		ProviderFactory: f.factory,
		TypingInterval:  time.Hour,
	})
	if adapter != nil {
		r.RegisterAdapter(adapter)
	}
	return r
}

func (f *routerFixture) resetFactoryCalls() {
	f.factoryMu.Lock()
	defer f.factoryMu.Unlock()
	f.factoryCalls = nil
}

func (f *routerFixture) factorySnapshot() [][2]string {
	f.factoryMu.Lock()
	defer f.factoryMu.Unlock()
	return append([][2]string(nil), f.factoryCalls...)
}

func (f *routerFixture) send(chatID, text string) {
	sendMessage(f.t, f.router, f.adapter, chatID, "user-1", text)
}

func (f *routerFixture) lastText() string { return f.adapter.lastText() }

func (f *routerFixture) sessionFor(chatID string) *store.Session {
	f.t.Helper()
	sess, err := f.store.FindLatestSessionByExternalChat(context.Background(), "discord", chatID)
	if err != nil {
		f.t.Fatalf("FindLatestSessionByExternalChat(%q): %v", chatID, err)
	}
	return sess
}

func (f *routerFixture) chatState(chatID string) *chatState {
	f.t.Helper()
	f.router.mu.RLock()
	ch := f.router.chats[chatKey("discord", chatID)]
	f.router.mu.RUnlock()
	if ch == nil {
		f.t.Fatalf("no chat state for %q", chatID)
	}
	return ch
}

// sendMessage drives the router exactly like an adapter callback would.
func sendMessage(t *testing.T, r *Router, adapter *mockAdapter, chatID, userID, text string) {
	t.Helper()
	r.HandleMessage(context.Background(), adapter, IncomingMessage{
		ID:        "msg-" + text,
		Target:    Target{Platform: adapter.Name(), ChatID: chatID, UserID: userID, DisplayName: "Tester"},
		Text:      text,
		IsDM:      true,
		Timestamp: time.Now(),
	})
}

func textReply(text string) func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
	return func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
		return &llm.CompletionResponse{
			Content: text,
			Usage:   llm.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 50},
		}, nil
	}
}

func lastUserText(req llm.ChatRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == llm.RoleUser {
			return req.Messages[i].Content
		}
	}
	return ""
}

// waitForSent waits until the adapter has sent a message containing substr.
func waitForSent(t *testing.T, a *mockAdapter, substr string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, text := range a.sentTexts() {
			if strings.Contains(text, substr) {
				return text
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for a message containing %q; sent: %q", substr, a.sentTexts())
	return ""
}

func toolMessages(t *testing.T, st *store.Store, sessionID string) []string {
	t.Helper()
	msgs, err := st.GetActiveMessages(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	var out []string
	for _, m := range msgs {
		if m.Role == "tool" {
			out = append(out, m.Content)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// session lifecycle
// ---------------------------------------------------------------------------

func TestRouterSessionCreatedAndReusedAcrossRestart(t *testing.T) {
	f := newRouterFixture(t)
	f.provider.setFn(textReply("first reply"))

	f.send("chat-1", "hello")
	if got := f.lastText(); got != "first reply" {
		t.Fatalf("first reply = %q", got)
	}

	sess1 := f.sessionFor("chat-1")
	if sess1.Source != "discord" {
		t.Fatalf("session source = %q, want discord", sess1.Source)
	}
	if sess1.ExternalChatID != "chat-1" {
		t.Fatalf("external chat id = %q", sess1.ExternalChatID)
	}

	f.provider.setFn(textReply("second reply"))
	f.send("chat-1", "again")

	sess2 := f.sessionFor("chat-1")
	if sess2.ID != sess1.ID {
		t.Fatalf("second message created a new session: %s -> %s", sess1.ID, sess2.ID)
	}

	ctx := context.Background()
	msgs, err := f.store.GetActiveMessages(ctx, sess1.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("active messages = %d, want 4", len(msgs))
	}

	// A fresh router over the same store must resume the persisted session.
	adapter2 := newMockAdapter("discord")
	router2 := f.makeRouter(adapter2)
	f.provider.setFn(textReply("third reply"))
	sendMessage(t, router2, adapter2, "chat-1", "user-1", "after restart")

	if got := adapter2.lastText(); got != "third reply" {
		t.Fatalf("reply after restart = %q", got)
	}
	sess3 := f.sessionFor("chat-1")
	if sess3.ID != sess1.ID {
		t.Fatalf("restart did not resume session: %s -> %s", sess1.ID, sess3.ID)
	}
	msgs, err = f.store.GetActiveMessages(ctx, sess1.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(msgs) != 6 {
		t.Fatalf("active messages after restart = %d, want 6", len(msgs))
	}

	// The resumed runner sent the stored history back to the provider.
	reqs := f.provider.snapshotRequests()
	if len(reqs) == 0 {
		t.Fatal("provider received no requests")
	}
	if got := len(reqs[len(reqs)-1].Messages); got < 5 {
		t.Fatalf("resumed turn sent %d messages, want at least 5 (4 history + 1 new)", got)
	}
}

func TestRouterResumeUsesStoredModel(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-model", "hi")
	f.send("chat-model", "/model anthropic:claude-sonnet-5-5")
	if got := f.lastText(); !strings.Contains(got, "anthropic / claude-sonnet-5-5") {
		t.Fatalf("/model reply = %q", got)
	}

	f.resetFactoryCalls()
	adapter2 := newMockAdapter("discord")
	router2 := f.makeRouter(adapter2)
	sendMessage(t, router2, adapter2, "chat-model", "user-1", "again")

	found := false
	for _, call := range f.factorySnapshot() {
		if call[0] == "anthropic" && call[1] == "claude-sonnet-5-5" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("resumed router did not build the stored model; factory calls: %v", f.factorySnapshot())
	}
}

// ---------------------------------------------------------------------------
// concurrency
// ---------------------------------------------------------------------------

func TestRouterRunsDifferentChatsConcurrently(t *testing.T) {
	f := newRouterFixture(t)
	started := make(chan string, 4)
	release := make(chan struct{})

	f.provider.setFn(func(ctx context.Context, req llm.ChatRequest) (*llm.CompletionResponse, error) {
		msg := lastUserText(req)
		started <- msg
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &llm.CompletionResponse{Content: "reply: " + msg}, nil
	})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		f.send("chat-a", "alpha")
	}()
	go func() {
		defer wg.Done()
		f.send("chat-b", "beta")
	}()

	seen := make(map[string]bool)
	for len(seen) < 2 {
		select {
		case msg := <-started:
			seen[msg] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("chats did not run concurrently; only %v started", seen)
		}
	}
	close(release)
	wg.Wait()

	waitForSent(t, f.adapter, "reply: alpha")
	waitForSent(t, f.adapter, "reply: beta")
}

func TestRouterSerializesTurnsWithinOneChat(t *testing.T) {
	f := newRouterFixture(t)
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{}, 1)
	release := make(chan struct{})

	f.provider.setFn(func(ctx context.Context, req llm.ChatRequest) (*llm.CompletionResponse, error) {
		msg := lastUserText(req)
		switch msg {
		case "first":
			close(firstStarted)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case "second":
			secondStarted <- struct{}{}
		}
		return &llm.CompletionResponse{Content: "reply: " + msg}, nil
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.send("chat-1", "first")
	}()

	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first turn never reached the model")
	}

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		f.send("chat-1", "second")
	}()

	select {
	case <-secondStarted:
		t.Fatal("second turn started while the first was still running")
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	select {
	case <-secondDone:
	case <-time.After(3 * time.Second):
		t.Fatal("second turn did not finish after the first was released")
	}
	wg.Wait()

	waitForSent(t, f.adapter, "reply: first")
	waitForSent(t, f.adapter, "reply: second")
}

func TestStopCancelsInflightTurnImmediately(t *testing.T) {
	f := newRouterFixture(t)
	started := make(chan struct{}, 1)

	f.provider.setFn(func(ctx context.Context, req llm.ChatRequest) (*llm.CompletionResponse, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})

	turnDone := make(chan struct{})
	go func() {
		defer close(turnDone)
		f.send("chat-1", "long task")
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("turn never reached the model")
	}

	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		f.send("chat-1", "/stop")
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("/stop blocked behind the in-flight turn")
	}

	select {
	case <-turnDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled turn did not finish")
	}

	waitForSent(t, f.adapter, "Stopping the active turn.")
	waitForSent(t, f.adapter, "Turn stopped.")

	f.send("chat-1", "/stop")
	if got := f.lastText(); got != "No active turn to stop." {
		t.Fatalf("idle /stop reply = %q", got)
	}
}

// ---------------------------------------------------------------------------
// slash commands
// ---------------------------------------------------------------------------

func TestRouterSlashCommands(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-1", "hi")
	if got := f.lastText(); got != "mock reply" {
		t.Fatalf("turn reply = %q", got)
	}
	sessionBeforeNew := f.sessionFor("chat-1")

	t.Run("help", func(t *testing.T) {
		f.send("chat-1", "/help")
		got := f.lastText()
		for _, want := range []string{"/stop", "/new", "/reset", "/status", "/compress", "/model", "/skills", "/memory", "/yolo"} {
			if !strings.Contains(got, want) {
				t.Fatalf("/help missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("status", func(t *testing.T) {
		f.send("chat-1", "/status")
		got := f.lastText()
		for _, want := range []string{
			"Session:",
			"mock / test-model",
			"Tokens: in 100, out 20, cache read 50 (33% cached)",
			"Active messages: 2",
			"Approval mode: ask",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("/status missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("skills", func(t *testing.T) {
		f.send("chat-1", "/skills")
		got := f.lastText()
		if !strings.Contains(got, "demo-skill") || !strings.Contains(got, "Demo skill for router tests") {
			t.Fatalf("/skills reply = %q", got)
		}
	})

	t.Run("memory", func(t *testing.T) {
		f.send("chat-1", "/memory")
		got := f.lastText()
		for _, want := range []string{"MEMORY.md", "prefers direct answers", "USER.md", "name is Ada", "chars"} {
			if !strings.Contains(got, want) {
				t.Fatalf("/memory missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("yolo toggle and chat isolation", func(t *testing.T) {
		f.send("chat-2", "hi") // create the second chat's guard
		if mode := f.chatState("chat-2").guard.Mode(); mode != tools.ApprovalAsk {
			t.Fatalf("chat-2 guard = %q, want ask", mode)
		}

		f.send("chat-1", "/yolo")
		if !strings.Contains(f.lastText(), "yolo") {
			t.Fatalf("/yolo toggle reply = %q", f.lastText())
		}
		if mode := f.chatState("chat-1").guard.Mode(); mode != tools.ApprovalYOLO {
			t.Fatalf("chat-1 guard = %q, want yolo", mode)
		}
		if mode := f.chatState("chat-2").guard.Mode(); mode != tools.ApprovalAsk {
			t.Fatalf("chat-2 guard leaked chat-1's yolo: %q", mode)
		}

		f.send("chat-1", "/yolo off")
		if mode := f.chatState("chat-1").guard.Mode(); mode != tools.ApprovalAsk {
			t.Fatalf("after /yolo off guard = %q, want ask", mode)
		}
		f.send("chat-1", "/yolo on")
		if mode := f.chatState("chat-1").guard.Mode(); mode != tools.ApprovalYOLO {
			t.Fatalf("after /yolo on guard = %q, want yolo", mode)
		}
		f.send("chat-1", "/yolo off") // restore for later subtests
	})

	t.Run("new starts a fresh session", func(t *testing.T) {
		f.send("chat-1", "/new")
		if got := f.lastText(); !strings.Contains(got, "Started a new session") {
			t.Fatalf("/new reply = %q", got)
		}
		afterNew := f.sessionFor("chat-1")
		if afterNew.ID == sessionBeforeNew.ID {
			t.Fatal("/new reused the previous session")
		}

		f.send("chat-1", "after new")
		latest := f.sessionFor("chat-1")
		if latest.ID != afterNew.ID {
			t.Fatalf("message after /new landed in %s, want %s", latest.ID, afterNew.ID)
		}
	})

	t.Run("compress", func(t *testing.T) {
		f.send("chat-1", "/compress")
		if got := f.lastText(); !strings.Contains(got, "Nothing to compress") {
			t.Fatalf("/compress reply = %q", got)
		}
	})

	t.Run("model", func(t *testing.T) {
		f.send("chat-1", "/model")
		if got := f.lastText(); got != "Current model: mock / test-model" {
			t.Fatalf("/model reply = %q", got)
		}

		f.send("chat-1", "/model anthropic:claude-sonnet-5-5")
		if got := f.lastText(); !strings.Contains(got, "anthropic / claude-sonnet-5-5") {
			t.Fatalf("/model switch reply = %q", got)
		}

		f.send("chat-1", "/status")
		if got := f.lastText(); !strings.Contains(got, "anthropic / claude-sonnet-5-5") {
			t.Fatalf("/status after /model = %q", got)
		}

		// A model-only argument keeps the current provider.
		f.send("chat-1", "/model gpt-4o")
		if got := f.lastText(); !strings.Contains(got, "anthropic / gpt-4o") {
			t.Fatalf("/model with model only = %q", got)
		}
	})

	t.Run("unknown command", func(t *testing.T) {
		f.send("chat-1", "/bogus")
		if got := f.lastText(); !strings.Contains(got, "Unknown command") {
			t.Fatalf("unknown command reply = %q", got)
		}
	})
}

// ---------------------------------------------------------------------------
// approvals
// ---------------------------------------------------------------------------

func TestDangerousCommandUsesChatApproval(t *testing.T) {
	cases := []struct {
		name     string
		decision tools.ApprovalDecision
		denied   bool
	}{
		{"approve once", tools.DecisionAllowOnce, false},
		{"deny", tools.DecisionDeny, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t)
			f.adapter.setDecision(tc.decision)

			var mu sync.Mutex
			calls := 0
			f.provider.setFn(func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
				mu.Lock()
				calls++
				n := calls
				mu.Unlock()
				if n == 1 {
					return &llm.CompletionResponse{ToolCalls: []llm.ToolCall{{
						ID:        "call-1",
						Name:      "terminal",
						Arguments: `{"command":"rm -rf ./router-test-nonexistent-dir"}`,
					}}}, nil
				}
				return &llm.CompletionResponse{Content: "all done"}, nil
			})

			f.send("chat-approval", "delete it")

			if got := f.lastText(); got != "all done" {
				t.Fatalf("final reply = %q", got)
			}

			approvals := f.adapter.approvalCalls()
			if len(approvals) != 1 {
				t.Fatalf("approval calls = %d, want 1", len(approvals))
			}
			if approvals[0].Target.ChatID != "chat-approval" || approvals[0].Target.UserID != "user-1" {
				t.Fatalf("approval routed to %+v", approvals[0].Target)
			}
			if !strings.Contains(approvals[0].Req.Command, "rm -rf") {
				t.Fatalf("approval command = %q", approvals[0].Req.Command)
			}

			sess := f.sessionFor("chat-approval")
			toolOutput := strings.Join(toolMessages(t, f.store, sess.ID), "\n")
			if tc.denied {
				if !strings.Contains(strings.ToLower(toolOutput), "denied") {
					t.Fatalf("denied command tool output = %q", toolOutput)
				}
			} else if strings.Contains(strings.ToLower(toolOutput), "denied") {
				t.Fatalf("approved command was reported as denied: %q", toolOutput)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// cron delivery
// ---------------------------------------------------------------------------

func TestDeliverRoutesToAdapter(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()

	if err := f.router.Deliver(ctx, "discord", "cron-chat", "scheduled update"); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	msgs := f.adapter.sentMessages()
	if len(msgs) != 1 {
		t.Fatalf("sent messages = %d, want 1", len(msgs))
	}
	if msgs[0].Text != "scheduled update" || msgs[0].Target.ChatID != "cron-chat" || msgs[0].Target.Platform != "discord" {
		t.Fatalf("unexpected delivery: %+v", msgs[0])
	}

	err := f.router.Deliver(ctx, "slack", "cron-chat", "hi")
	if err == nil || !strings.Contains(err.Error(), "slack") {
		t.Fatalf("unknown platform error = %v", err)
	}
	if err := f.router.Deliver(ctx, "", "cron-chat", "hi"); err == nil {
		t.Fatal("empty platform must be rejected")
	}
}

// ---------------------------------------------------------------------------
// extra tools
// ---------------------------------------------------------------------------

func TestRouterExtraToolsAreAvailable(t *testing.T) {
	f := newRouterFixture(t, echoTool{})

	var mu sync.Mutex
	calls := 0
	f.provider.setFn(func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return &llm.CompletionResponse{ToolCalls: []llm.ToolCall{{
				ID:        "call-1",
				Name:      "echo_extra",
				Arguments: `{}`,
			}}}, nil
		}
		return &llm.CompletionResponse{Content: "got the extra"}, nil
	})

	f.send("chat-extra", "use the extra tool")
	if got := f.lastText(); got != "got the extra" {
		t.Fatalf("final reply = %q", got)
	}

	sess := f.sessionFor("chat-extra")
	outs := toolMessages(t, f.store, sess.ID)
	if len(outs) != 1 || outs[0] != "extra-ok" {
		t.Fatalf("tool outputs = %q", outs)
	}
}

// ---------------------------------------------------------------------------
// lifecycle
// ---------------------------------------------------------------------------

func TestRouterStartAndStop(t *testing.T) {
	f := newRouterFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- f.router.Start(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for !f.adapter.isStarted() {
		if time.Now().After(deadline) {
			t.Fatal("adapter did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}

	cb := f.adapter.callback()
	if cb == nil {
		t.Fatal("Start did not wire the adapter callback")
	}
	cb(context.Background(), IncomingMessage{
		Target: Target{ChatID: "chat-live", UserID: "user-1"},
		Text:   "hello live",
	})
	if got := waitForSent(t, f.adapter, "mock reply"); got != "mock reply" {
		t.Fatalf("wired reply = %q", got)
	}

	if err := f.router.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start returned %v after a normal Stop", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after Stop")
	}
	if !f.adapter.isStopped() {
		t.Fatal("adapter Stop was not called")
	}
}

func TestRouterStartFailsOnAdapterError(t *testing.T) {
	f := newRouterFixture(t)
	f.adapter.mu.Lock()
	f.adapter.startErr = errors.New("boom")
	f.adapter.mu.Unlock()

	err := f.router.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Start error = %v", err)
	}
	if !f.adapter.isStopped() {
		t.Fatal("failing adapter was not stopped")
	}
}

func TestRouterStartWithoutAdapters(t *testing.T) {
	r := NewRouter(RouterConfig{Config: config.DefaultConfig()})
	if err := r.Start(context.Background()); err == nil {
		t.Fatal("Start without adapters must fail")
	}
}

func TestRouterTypingIndicatorLoops(t *testing.T) {
	f := newRouterFixture(t)
	f.router.cfg.TypingInterval = 10 * time.Millisecond

	started := make(chan struct{}, 1)
	f.provider.setFn(func(ctx context.Context, req llm.ChatRequest) (*llm.CompletionResponse, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})

	turnDone := make(chan struct{})
	go func() {
		defer close(turnDone)
		f.send("chat-typing", "hold on")
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("turn never reached the model")
	}

	deadline := time.Now().Add(3 * time.Second)
	for f.adapter.typingCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("typing indicator sent %d times, want at least 2", f.adapter.typingCount())
		}
		time.Sleep(5 * time.Millisecond)
	}

	f.send("chat-typing", "/stop")
	select {
	case <-turnDone:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not stop")
	}
}

func TestRouterStopBeforeStartIsSafe(t *testing.T) {
	f := newRouterFixture(t)
	if err := f.router.Stop(context.Background()); err != nil {
		t.Fatalf("Stop before Start: %v", err)
	}
	if err := f.router.Stop(context.Background()); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

// TestRouterDeliverMatchesCronSignature pins the DeliveryFunc contract at
// runtime as well as at compile time.
func TestRouterDeliverMatchesCronSignature(t *testing.T) {
	f := newRouterFixture(t)
	var deliver cron.DeliveryFunc = f.router.Deliver
	if err := deliver(context.Background(), "discord", "chat-cron", "job result"); err != nil {
		t.Fatalf("DeliveryFunc: %v", err)
	}
	if got := f.lastText(); got != "job result" {
		t.Fatalf("delivered text = %q", got)
	}
}
