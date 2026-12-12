package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/cron"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Compile-time contract checks.
var (
	_ Adapter           = (*mockAdapter)(nil)
	_ EditableAdapter   = (*editableMockAdapter)(nil)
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
	// failSends makes the next N SendText calls fail after recording them
	// (outbox retry tests); sendErr, when set, is the error they return.
	failSends int
	sendErr   error
	// succeedFirst swallows that many calls before failSends counts down, so a
	// test can make an early chunk succeed and a later one fail.
	succeedFirst int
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
	if a.succeedFirst > 0 {
		a.succeedFirst--
		return nil
	}
	if a.failSends > 0 {
		a.failSends--
		if a.sendErr != nil {
			return a.sendErr
		}
		return errors.New("mock adapter: send failed")
	}
	return nil
}

// setFailSends makes the next n SendText calls fail.
func (a *mockAdapter) setFailSends(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failSends = n
}

// setSucceedFirst lets the next n SendText calls succeed before failSends
// starts counting down.
func (a *mockAdapter) setSucceedFirst(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.succeedFirst = n
}

// setSendErr sets the error a failing SendText returns.
func (a *mockAdapter) setSendErr(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sendErr = err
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

// selfStop ends the adapter's Start loop as a platform-side disconnect would,
// without going through Router.Stop.
func (a *mockAdapter) selfStop() {
	a.stopOnce.Do(func() { close(a.stopCh) })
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

// editCall records one EditText call on the editable mock.
type editCall struct {
	MessageID string
	Text      string
}

// replyCall records one SendTextReply call on the editable mock.
type replyCall struct {
	ReplyTo string
	Text    string
}

// ackCall records one AckMessage call on the editable mock.
type ackCall struct {
	MessageID string
	Emoji     string
}

// editableMockAdapter adds live-edit support to mockAdapter.
type editableMockAdapter struct {
	*mockAdapter

	editMu      sync.Mutex
	created     []sentMessage
	edits       []editCall
	replies     []replyCall
	acks        []ackCall
	deletes     []editCall
	nextID      int
	failCreate  bool
	failDeletes bool
	// failEdits makes the next N EditText calls fail, simulating a platform
	// rate limit.
	failEdits int
}

func newEditableMockAdapter(name string) *editableMockAdapter {
	return &editableMockAdapter{mockAdapter: newMockAdapter(name)}
}

func (a *editableMockAdapter) SendTextReturningID(_ context.Context, target Target, text string) (string, error) {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	if a.failCreate {
		return "", errors.New("editable mock: create failed")
	}
	a.nextID++
	id := fmt.Sprintf("live-%d", a.nextID)
	a.created = append(a.created, sentMessage{Target: target, Text: text})
	return id, nil
}

func (a *editableMockAdapter) EditText(_ context.Context, target Target, messageID, text string) error {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	a.edits = append(a.edits, editCall{MessageID: messageID, Text: text})
	if a.failEdits > 0 {
		a.failEdits--
		return errors.New("editable mock: edit rate limited")
	}
	return nil
}

// SendTextReply implements ReplyAdapter for the router's final-answer path.
func (a *editableMockAdapter) SendTextReply(_ context.Context, _ Target, replyTo, text string) error {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	a.replies = append(a.replies, replyCall{ReplyTo: replyTo, Text: text})
	return nil
}

// DeleteText implements DeleteAdapter for progress-message cleanup.
func (a *editableMockAdapter) DeleteText(_ context.Context, _ Target, messageID string) error {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	a.deletes = append(a.deletes, editCall{MessageID: messageID})
	if a.failDeletes {
		return errors.New("editable mock: delete failed")
	}
	return nil
}

// AckMessage implements AckAdapter: the bot's reaction receipt on a steer.
func (a *editableMockAdapter) AckMessage(_ context.Context, _ Target, messageID, emoji string) error {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	a.acks = append(a.acks, ackCall{MessageID: messageID, Emoji: emoji})
	return nil
}

func (a *editableMockAdapter) ackCalls() []ackCall {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	return append([]ackCall(nil), a.acks...)
}

func (a *editableMockAdapter) setFailEdits(n int) {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	a.failEdits = n
}

func (a *editableMockAdapter) setFailDeletes(fail bool) {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	a.failDeletes = fail
}

func (a *editableMockAdapter) replyCalls() []replyCall {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	return append([]replyCall(nil), a.replies...)
}

func (a *editableMockAdapter) deleteCalls() []editCall {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	return append([]editCall(nil), a.deletes...)
}

func (a *editableMockAdapter) setFailCreate(fail bool) {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	a.failCreate = fail
}

func (a *editableMockAdapter) createdMessages() []sentMessage {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	return append([]sentMessage(nil), a.created...)
}

func (a *editableMockAdapter) editCalls() []editCall {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	return append([]editCall(nil), a.edits...)
}

func (a *editableMockAdapter) lastEditText() string {
	edits := a.editCalls()
	if len(edits) == 0 {
		return ""
	}
	return edits[len(edits)-1].Text
}

// waitForEdit waits until an EditText call contains substr.
func waitForEdit(t *testing.T, a *editableMockAdapter, substr string) editCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, call := range a.editCalls() {
			if strings.Contains(call.Text, substr) {
				return call
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for an edit containing %q; edits: %+v", substr, a.editCalls())
	return editCall{}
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
// When release is non-nil, Execute blocks until it is closed (or ctx is
// cancelled), which lets tests observe the in-progress tool state. The zero
// value stays instant.
type echoTool struct{ release <-chan struct{} }

func (echoTool) Name() string        { return "echo_extra" }
func (echoTool) Description() string { return "Returns a fixed marker." }
func (echoTool) ParametersSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t echoTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	if t.release != nil {
		select {
		case <-t.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "extra-ok", nil
}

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
	return f.makeRouterWith(adapter, 0)
}

// makeRouterWith builds a router over the fixture's store with the given
// adapter and live-edit throttle.
func (f *routerFixture) makeRouterWith(adapter Adapter, streamInterval time.Duration) *Router {
	r := NewRouter(RouterConfig{
		Resources: Resources{
			Config:             f.cfg,
			Paths:              f.paths,
			Store:              f.store,
			Memory:             f.memoryStore,
			SkillsLoader:       f.skills,
			WorkingDir:         f.workingDir,
			ExtraTools:         f.extraTools,
			ProviderFactory:    f.factory,
			TypingInterval:     time.Hour,
			StreamEditInterval: streamInterval,
		},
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
func sendMessage(t *testing.T, r *Router, adapter Adapter, chatID, userID, text string) {
	t.Helper()
	r.HandleMessage(context.Background(), adapter, IncomingMessage{
		ID:        "msg-" + text,
		Target:    Target{Platform: adapter.Name(), ChatID: chatID, UserID: userID, DisplayName: "Tester"},
		Text:      text,
		IsDM:      true,
		Timestamp: time.Now(),
	})
}

// sendWithImages drives the router with an attachment-carrying message.
func sendWithImages(t *testing.T, r *Router, adapter Adapter, chatID, text string, images []ImageAttachment) {
	t.Helper()
	r.HandleMessage(context.Background(), adapter, IncomingMessage{
		ID:        "msg-images",
		Target:    Target{Platform: adapter.Name(), ChatID: chatID, UserID: "user-1", DisplayName: "Tester"},
		Text:      text,
		IsDM:      true,
		Timestamp: time.Now(),
		Images:    images,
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

// lastUserText returns the newest user message's content with the ephemeral
// date note stripped, so assertions compare the prompt itself rather than a
// per-request wire decoration.
func lastUserText(req llm.ChatRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == llm.RoleUser {
			content := req.Messages[i].Content
			if j := strings.Index(content, "\n\n[current date: "); j >= 0 {
				content = content[:j]
			}
			return content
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
	// Serialization is the queue-mode contract; the default steer mode is
	// covered by TestRouterMidTurnSteerByMessage.
	f.cfg.Gateway.MidTurn = "queue"
	f.router = f.makeRouter(f.adapter)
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

// purgerAdapter is a mockAdapter that also implements HistoryPurger, so
// /clear can be tested end to end without a Discord connection.
type purgerAdapter struct {
	*mockAdapter

	mu      sync.Mutex
	purges  []purgeCall
	deleted int
	capped  bool
	err     error
}

type purgeCall struct {
	Target   Target
	BeforeID string
	Limit    int
}

func newPurgerAdapter(name string) *purgerAdapter {
	return &purgerAdapter{mockAdapter: newMockAdapter(name)}
}

func (a *purgerAdapter) PurgeHistory(_ context.Context, target Target, beforeID string, limit int) (int, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.purges = append(a.purges, purgeCall{Target: target, BeforeID: beforeID, Limit: limit})
	return a.deleted, a.capped, a.err
}

func (a *purgerAdapter) purgeCalls() []purgeCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]purgeCall(nil), a.purges...)
}

// TestCommandClearConfirmsAndDeletes pins the destructive /clear flow: the
// first message only arms it, another user cannot confirm, and the requester's
// confirm purges the channel and every stored session of that chat.
func TestCommandClearConfirmsAndDeletes(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newPurgerAdapter("discord")
	adapter.deleted = 7
	r := f.makeRouterWith(adapter, 0)

	sendMessage(t, r, adapter, "chat-clear", "user-1", "hello there")
	sendMessage(t, r, adapter, "chat-other", "user-1", "hello there")
	doomed := f.sessionFor("chat-clear")
	kept := f.sessionFor("chat-other")

	sendMessage(t, r, adapter, "chat-clear", "user-1", "/clear")
	if got := adapter.lastText(); !strings.Contains(got, "/clear confirm") {
		t.Fatalf("/clear reply = %q", got)
	}
	if calls := adapter.purgeCalls(); len(calls) != 0 {
		t.Fatalf("armed /clear purged already: %v", calls)
	}
	if _, err := f.store.GetSession(context.Background(), doomed.ID); err != nil {
		t.Fatalf("armed /clear deleted the session: %v", err)
	}

	// A user without their own armed request cannot confirm anything.
	sendMessage(t, r, adapter, "chat-clear", "user-2", "/clear confirm")
	if got := adapter.lastText(); !strings.Contains(got, "Nothing to clear") {
		t.Fatalf("other-user confirm reply = %q", got)
	}
	if calls := adapter.purgeCalls(); len(calls) != 0 {
		t.Fatalf("other-user confirm purged: %v", calls)
	}
	if _, err := f.store.GetSession(context.Background(), doomed.ID); err != nil {
		t.Fatalf("other-user confirm deleted the session: %v", err)
	}

	// Another user's arm must not cancel the requester's pending confirmation.
	sendMessage(t, r, adapter, "chat-clear", "user-2", "/clear")

	// The requester confirms; the pending request survived both refusals.
	sendMessage(t, r, adapter, "chat-clear", "user-1", "/clear confirm")
	calls := adapter.purgeCalls()
	if len(calls) != 1 {
		t.Fatalf("purge calls = %v, want one", calls)
	}
	if calls[0].Target.ChatID != "chat-clear" || calls[0].Limit != clearHistoryCap {
		t.Fatalf("purge call = %+v", calls[0])
	}
	// The confirm message itself is the newest message and must survive.
	if want := "msg-/clear confirm"; calls[0].BeforeID != want {
		t.Fatalf("purge beforeID = %q, want %q", calls[0].BeforeID, want)
	}
	if _, err := f.store.GetSession(context.Background(), doomed.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("session survived /clear confirm: %v", err)
	}
	if _, err := f.store.GetSession(context.Background(), kept.ID); err != nil {
		t.Fatalf("other chat lost its session: %v", err)
	}
	got := adapter.lastText()
	for _, want := range []string{"deleted 7", "deleted 1 session(s)", "fresh session"} {
		if !strings.Contains(got, want) {
			t.Fatalf("/clear confirm reply %q missing %q", got, want)
		}
	}
	ch := r.chatFor(Target{Platform: "discord", ChatID: "chat-clear"})
	ch.mu.Lock()
	runner := ch.runner
	ch.mu.Unlock()
	if runner != nil {
		t.Fatal("/clear kept the chat's runner")
	}
}

// TestCommandClearConfirmStates pins the non-destructive refusals: nothing
// pending, an expired request, and an adapter that cannot delete messages but
// still clears stored history.
func TestCommandClearConfirmStates(t *testing.T) {
	f := newRouterFixture(t)

	t.Run("nothing pending", func(t *testing.T) {
		f.send("chat-none", "/clear confirm")
		if got := f.lastText(); !strings.Contains(got, "Nothing to clear") {
			t.Fatalf("reply = %q", got)
		}
	})

	t.Run("expired", func(t *testing.T) {
		adapter := newPurgerAdapter("discord")
		r := f.makeRouterWith(adapter, 0)
		sendMessage(t, r, adapter, "chat-exp", "user-1", "/clear")
		ch := r.chatFor(Target{Platform: "discord", ChatID: "chat-exp"})
		ch.clearMu.Lock()
		ch.clearPending = map[string]time.Time{"user-1": time.Now().Add(-time.Second)}
		ch.clearMu.Unlock()
		sendMessage(t, r, adapter, "chat-exp", "user-1", "/clear confirm")
		if got := adapter.lastText(); !strings.Contains(got, "expired") {
			t.Fatalf("reply = %q", got)
		}
		if calls := adapter.purgeCalls(); len(calls) != 0 {
			t.Fatalf("expired confirm purged: %v", calls)
		}
	})

	t.Run("platform without purge", func(t *testing.T) {
		// The fixture's mockAdapter does not implement HistoryPurger.
		f.send("chat-nopurger", "hello")
		doomed := f.sessionFor("chat-nopurger")
		f.send("chat-nopurger", "/clear")
		f.send("chat-nopurger", "/clear confirm")
		got := f.lastText()
		if !strings.Contains(got, "cannot delete messages") {
			t.Fatalf("reply = %q", got)
		}
		if !strings.Contains(got, "deleted 1 session(s)") {
			t.Fatalf("reply = %q", got)
		}
		if _, err := f.store.GetSession(context.Background(), doomed.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("stored history survived: %v", err)
		}
	})

	t.Run("store delete failure", func(t *testing.T) {
		// Its own fixture: the store is closed to force the delete to fail.
		ff := newRouterFixture(t)
		adapter := newPurgerAdapter("discord")
		r := ff.makeRouterWith(adapter, 0)
		sendMessage(t, r, adapter, "chat-fail", "user-1", "hello")
		if err := ff.store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		sendMessage(t, r, adapter, "chat-fail", "user-1", "/clear")
		sendMessage(t, r, adapter, "chat-fail", "user-1", "/clear confirm")
		got := adapter.lastText()
		if !strings.Contains(got, "delete failed") {
			t.Fatalf("reply = %q", got)
		}
		if !strings.Contains(got, "NOT cleared") {
			t.Fatalf("reply does not admit the failure: %q", got)
		}
		if strings.Contains(got, "A fresh session") {
			t.Fatalf("reply promised a fresh session: %q", got)
		}
		ch := r.chatFor(Target{Platform: "discord", ChatID: "chat-fail"})
		ch.mu.Lock()
		runner := ch.runner
		ch.mu.Unlock()
		if runner == nil {
			t.Fatal("failed delete did not restore the chat's runner")
		}
	})
}

// TestCommandClearRefusesActiveTurn pins the safety check: confirming while a
// turn holds the chat answers immediately, clears nothing, and the pending
// request survives so it can be confirmed after /stop.
func TestCommandClearRefusesActiveTurn(t *testing.T) {
	f := newRouterFixture(t)
	started := make(chan struct{}, 1)
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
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
		f.send("chat-busy", "long task")
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("turn never reached the model")
	}

	f.send("chat-busy", "/clear")
	f.send("chat-busy", "/clear confirm")
	if got := f.lastText(); !strings.Contains(got, "turn is still running") {
		t.Fatalf("busy confirm reply = %q", got)
	}
	f.send("chat-busy", "/stop")
	select {
	case <-turnDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled turn did not finish")
	}
	if _, err := f.store.FindLatestSessionByExternalChat(context.Background(), "discord", "chat-busy"); err != nil {
		t.Fatalf("busy confirm deleted the session: %v", err)
	}

	// The pending request survived the refusal and now executes.
	f.send("chat-busy", "/clear confirm")
	if got := f.lastText(); !strings.Contains(got, "deleted 1 session(s)") {
		t.Fatalf("post-stop confirm reply = %q", got)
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
		for _, want := range []string{"/stop", "/new", "/reset", "/status", "/compress", "/model", "/skills", "/memory", "/yolo", "/clear"} {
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

// An adapter that stops on its own while the router is running (a logged-out
// session, an unrecoverable reconnect failure) must surface as a fatal error,
// not leave the process alive with that platform silently dead forever.
func TestRouterStartFailsWhenAdapterSelfStops(t *testing.T) {
	f := newRouterFixture(t)
	done := make(chan error, 1)
	go func() { done <- f.router.Start(context.Background()) }()

	deadline := time.Now().Add(3 * time.Second)
	for !f.adapter.isStarted() {
		if time.Now().After(deadline) {
			t.Fatal("adapter did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.adapter.selfStop()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "stopped unexpectedly") {
			t.Fatalf("Start error = %v, want an unexpected-stop error", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start kept blocking after the adapter stopped on its own")
	}
	if !f.adapter.isStopped() {
		t.Fatal("self-stopped adapter was not shut down")
	}
}

func TestRouterStartWithoutAdapters(t *testing.T) {
	r := NewRouter(RouterConfig{Resources: Resources{Config: config.DefaultConfig()}})
	if err := r.Start(context.Background()); err == nil {
		t.Fatal("Start without adapters must fail")
	}
}

func TestRouterTypingIndicatorLoops(t *testing.T) {
	f := newRouterFixture(t)
	f.router.primary.TypingInterval = 10 * time.Millisecond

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

// ---------------------------------------------------------------------------
// live streaming edits
// ---------------------------------------------------------------------------

func TestLiveTurnThrottlesEdits(t *testing.T) {
	adapter := newEditableMockAdapter("discord")
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat-1"}, 40*time.Millisecond)
	live.begin(context.Background())

	created := adapter.createdMessages()
	if len(created) != 1 || !strings.HasPrefix(strings.TrimSpace(created[0].Text), "🧠 thinking · ") {
		t.Fatalf("initial live message = %+v", created)
	}

	// A burst of deltas must not produce one edit per delta.
	for i := 0; i < 40; i++ {
		live.handle(agent.Event{Type: agent.EventTextDelta, Text: fmt.Sprintf("tok%d ", i)})
	}
	live.finish(context.Background(), "final answer", "msg-1", false, "")

	edits := adapter.editCalls()
	if len(edits) == 0 {
		t.Fatal("finish did not edit the live message")
	}
	final := edits[len(edits)-1].Text
	if !strings.HasPrefix(final, "✅ done") {
		t.Fatalf("final edit = %q, want a done process record", final)
	}
	if strings.Contains(final, "final answer") {
		t.Fatalf("answer leaked into the process record: %q", final)
	}
	if len(edits) > 4 {
		t.Fatalf("edit throttle failed: %d edits for one burst", len(edits))
	}
	replies := adapter.replyCalls()
	if len(replies) != 1 || replies[0].Text != "final answer" || replies[0].ReplyTo != "msg-1" {
		t.Fatalf("final answer replies = %+v", replies)
	}
}

func TestRouterLiveProgressStreamsToolStatus(t *testing.T) {
	// The tool stays in flight until the test has observed its start state, so
	// the throttled live-edit worker cannot coalesce ToolStart and ToolEnd into
	// a single "finished" edit.
	gate := make(chan struct{})
	f := newRouterFixture(t, echoTool{release: gate})
	adapter := newEditableMockAdapter("discord")
	router := f.makeRouterWith(adapter, time.Millisecond)

	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return &llm.CompletionResponse{ToolCalls: []llm.ToolCall{{
				ID: "call-1", Name: "echo_extra", Arguments: "{}",
			}}}, nil
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &llm.CompletionResponse{Content: "final answer"}, nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		router.HandleMessage(context.Background(), adapter, IncomingMessage{
			ID:     "msg-live",
			Target: Target{Platform: "discord", ChatID: "chat-live", UserID: "user-1"},
			Text:   "use the tool",
			IsDM:   true,
		})
	}()

	// While the tool is still blocked inside Execute, the live message must
	// show the running tool.
	if got := waitForEdit(t, adapter, "🔧 echo_extra"); !strings.Contains(got.Text, "echo_extra") {
		t.Fatalf("tool start was not streamed: %+v", got)
	}

	// Release the tool; its finished status must be streamed too.
	close(gate)
	waitForEdit(t, adapter, "✓ echo_extra")

	// Now let the model's follow-up call finish the turn.
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish")
	}

	final := adapter.lastEditText()
	if !strings.HasPrefix(final, "✅ done") || strings.Contains(final, "final answer") {
		t.Fatalf("final live edit = %q, want a done process record", final)
	}
	replies := adapter.replyCalls()
	if len(replies) != 1 || replies[0].Text != "final answer" || replies[0].ReplyTo != "msg-live" {
		t.Fatalf("final replies = %+v", replies)
	}
	// The answer is a new reply, not a second plain send.
	for _, text := range adapter.sentTexts() {
		if strings.Contains(text, "final answer") {
			t.Fatalf("final answer was also sent as a plain message: %q", text)
		}
	}
}

func TestRouterSteerCommandRedirectsActiveTurn(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newMockAdapter("discord")
	router := f.makeRouter(adapter)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var calls atomic.Int32
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		if calls.Add(1) == 1 {
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &llm.CompletionResponse{Content: "first answer"}, nil
		}
		return &llm.CompletionResponse{Content: "steered answer"}, nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sendMessage(t, router, adapter, "chat-steer", "user-1", "start working")
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first model call never started")
	}

	// /steer must be handled while the turn holds the chat mutex.
	router.HandleMessage(context.Background(), adapter, IncomingMessage{
		ID:     "msg-steer",
		Target: Target{Platform: "discord", ChatID: "chat-steer", UserID: "user-1"},
		Text:   "/steer focus on tests",
		IsDM:   true,
	})
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish after steering")
	}

	requests := f.provider.snapshotRequests()
	if len(requests) < 2 {
		t.Fatalf("model calls = %d, want at least 2", len(requests))
	}
	msgs := requests[1].Messages
	last := msgs[len(msgs)-1]
	if last.Role != llm.RoleUser || !strings.Contains(last.Content, "focus on tests") {
		t.Fatalf("second request did not carry the steering message: %+v", last)
	}
	texts := adapter.sentTexts()
	joined := strings.Join(texts, "\n")
	if !strings.Contains(joined, "Steering the active turn.") {
		t.Fatalf("steer acknowledgement missing: %q", texts)
	}
	if !strings.Contains(joined, "steered answer") {
		t.Fatalf("final steered answer missing: %q", texts)
	}
}

// TestRouterSteerAckOnPlainMessage covers the mid-turn steer users hit by just
// sending another message: the running turn adopts the text, the sender's
// message gets the 👀 receipt, and the live view carries the steer line.
func TestRouterSteerAckOnPlainMessage(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newEditableMockAdapter("discord")
	router := f.makeRouterWith(adapter, time.Millisecond)

	started := make(chan struct{})
	var startOnce sync.Once
	var calls atomic.Int32
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		if calls.Add(1) == 1 {
			startOnce.Do(func() { close(started) })
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &llm.CompletionResponse{Content: "steered answer"}, nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sendMessage(t, router, adapter, "chat-steer-ack", "user-1", "先看這關")
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first model call never started")
	}

	// A second message from the same user arrives mid-turn: it must steer the
	// running turn rather than queue, and it must be visibly acknowledged.
	const correction = "不對，應該是為歌姬獻上喝采"
	sendMessage(t, router, adapter, "chat-steer-ack", "user-1", correction)

	acks := adapter.ackCalls()
	if len(acks) != 1 || acks[0].MessageID != "msg-"+correction || acks[0].Emoji != steerAckEmoji {
		t.Fatalf("steer acknowledgements = %+v, want one %q on the correction", acks, steerAckEmoji)
	}
	waitForEdit(t, adapter, "↪ steer · "+correction)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish after steering")
	}
	requests := f.provider.snapshotRequests()
	if len(requests) < 2 {
		t.Fatalf("model calls = %d, want at least 2", len(requests))
	}
	if !strings.Contains(messagesText(requests[len(requests)-1]), "獻上喝采") {
		t.Fatal("steered request did not carry the correction")
	}
}

// TestRouterSteerCommandAckOnEditable pins the /steer command's receipt: an
// AckAdapter receives exactly one reaction on the command message.
func TestRouterSteerCommandAckOnEditable(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newEditableMockAdapter("discord")
	router := f.makeRouterWith(adapter, time.Millisecond)

	started := make(chan struct{})
	var startOnce sync.Once
	var calls atomic.Int32
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		if calls.Add(1) == 1 {
			startOnce.Do(func() { close(started) })
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &llm.CompletionResponse{Content: "steered answer"}, nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sendMessage(t, router, adapter, "chat-steer-cmd-ack", "user-1", "start working")
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first model call never started")
	}

	router.HandleMessage(context.Background(), adapter, IncomingMessage{
		ID:     "msg-steer-cmd",
		Target: Target{Platform: "discord", ChatID: "chat-steer-cmd-ack", UserID: "user-1"},
		Text:   "/steer focus on tests",
		IsDM:   true,
	})

	acks := adapter.ackCalls()
	if len(acks) != 1 || acks[0].MessageID != "msg-steer-cmd" || acks[0].Emoji != steerAckEmoji {
		t.Fatalf("steer command acknowledgements = %+v", acks)
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish after steering")
	}
}

// TestTrySteerRefusedAfterLiveClosed pins the finalization-window guard: once
// the live view is closed (the turn's answer is built), a late message must
// not be swallowed as a steer for an answer that ignores it — and it must not
// be receipted as if it had been folded in.
func TestTrySteerRefusedAfterLiveClosed(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newEditableMockAdapter("discord")
	router := f.makeRouterWith(adapter, time.Millisecond)

	target := Target{Platform: "discord", ChatID: "chat-finalizing", UserID: "user-1", DisplayName: "Tester"}
	ch := router.chatFor(target)
	ch.setTarget(target)

	live := newLiveTurn(adapter, adapter, target, time.Millisecond)
	live.begin(context.Background())
	live.finish(context.Background(), "answer", "msg-0", false, "")

	ch.cancelMu.Lock()
	ch.activeRunner = &agent.SessionRunner{}
	ch.activeLive = live
	ch.cancelMu.Unlock()

	msg := IncomingMessage{ID: "msg-late", Target: target, Text: "還有 X", IsDM: true}
	if router.trySteerActiveTurn(context.Background(), adapter, msg, ch, msg.Text) {
		t.Fatal("steer accepted after the turn's answer was built")
	}
	if acks := adapter.ackCalls(); len(acks) != 0 {
		t.Fatalf("acked a steer the answer ignores: %+v", acks)
	}
}

// TestLiveTurnSteerBypassesEditThrottle proves the steering receipt skips the
// normal edit interval once: with a one-hour throttle, only the steer can make
// the live message update.
func TestLiveTurnSteerBypassesEditThrottle(t *testing.T) {
	adapter := newEditableMockAdapter("discord")
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat-1"}, time.Hour)
	live.begin(context.Background())
	defer live.stopWorker()

	// Put the edit worker to sleep inside its throttle timer first: a steer
	// arriving mid-wait must interrupt it, not sit out the interval.
	live.handle(agent.Event{Type: agent.EventTextDelta, Text: "token"})
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	live.noteSteer("換個角度")
	waitForEdit(t, adapter, "↪ steer · 換個角度")
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("steer receipt took %s despite a one-hour edit interval", elapsed)
	}
}

// TestLiveTurnSteerRespectsEditBackoff pins the other half of the throttle
// rule: after a failed edit put the worker in rate-limit backoff, a steer must
// NOT force an immediate edit into the same bucket.
func TestLiveTurnSteerRespectsEditBackoff(t *testing.T) {
	adapter := newEditableMockAdapter("discord")
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat-backoff"}, time.Millisecond)
	live.begin(context.Background())
	defer live.stopWorker()

	adapter.setFailEdits(1)
	live.handle(agent.Event{Type: agent.EventTextDelta, Text: "token"})
	deadline := time.Now().Add(2 * time.Second)
	for len(adapter.editCalls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if edits := adapter.editCalls(); len(edits) != 1 {
		t.Fatalf("edits before the steer = %d, want the one failed attempt", len(edits))
	}

	live.noteSteer("換個角度")
	time.Sleep(250 * time.Millisecond)
	if edits := adapter.editCalls(); len(edits) != 1 {
		t.Fatalf("steer forced an edit during failure backoff: %+v", edits)
	}
}

func TestLiveTurnEditFailureBacksOff(t *testing.T) {
	adapter := newEditableMockAdapter("discord")
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat"}, time.Millisecond)
	live.begin(context.Background())
	adapter.setFailEdits(100)

	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		live.handle(agent.Event{Type: agent.EventTextDelta, Text: "token "})
		time.Sleep(2 * time.Millisecond)
	}
	edits := adapter.editCalls()
	live.stopWorker()
	if len(edits) != 1 {
		t.Fatalf("edit attempts = %d, want 1 (backoff must stop hammering)", len(edits))
	}
	live.mu.Lock()
	backoff := live.backoff
	live.mu.Unlock()
	if backoff < 3*time.Second {
		t.Fatalf("backoff = %v, want at least 3s after a failed edit", backoff)
	}

	// A successful edit clears the backoff again.
	adapter.setFailEdits(0)
	live.mu.Lock()
	live.closed = false
	live.lastBody = ""
	live.mu.Unlock()
	live.publish()
	live.mu.Lock()
	backoff = live.backoff
	live.mu.Unlock()
	if backoff != 0 {
		t.Fatalf("backoff after success = %v, want 0", backoff)
	}
}

// TestLiveTurnUsesSharedToolfmt pins that the gateway renders tool lines
// through internal/toolfmt — the same summaries as the TUI cards.
func TestLiveTurnUsesSharedToolfmt(t *testing.T) {
	adapter := newEditableMockAdapter("discord")
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat"}, time.Hour)
	live.begin(context.Background())

	live.handle(agent.Event{
		Type: agent.EventToolStart, ToolCallID: "1", ToolName: "terminal",
		ToolArgs: `{"command":"go test ./..."}`,
	})
	live.handle(agent.Event{
		Type: agent.EventToolEnd, ToolCallID: "1", ToolName: "terminal",
		ToolArgs: `{"command":"go test ./..."}`, ToolOutput: "status: exited with code 1\noutput:\nFAIL",
		ToolDuration: 1200 * time.Millisecond,
	})
	live.handle(agent.Event{
		Type: agent.EventToolStart, ToolCallID: "2", ToolName: "read_file",
		ToolArgs: `{"path":"internal/config/config.go","start_line":117,"end_line":129}`,
	})

	live.mu.Lock()
	body := live.renderLocked()
	live.mu.Unlock()
	for _, want := range []string{
		"⚙️ working · 0s · 2 tools",
		"✗ terminal · `$ go test ./...` — exit 1",
		"🔧 read_file · `internal/config/config.go:117-129` …",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("live view missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "⏳") || strings.Contains(body, "Working") {
		t.Fatalf("legacy live header leaked:\n%s", body)
	}
}

// TestLiveTurnWindowAndClip pins the last-6 window, the earlier counter, the
// per-message cap, and that clipping never drops the header.
func TestLiveTurnWindowAndClip(t *testing.T) {
	adapter := newEditableMockAdapter("discord")
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat"}, time.Hour)
	live.begin(context.Background())
	for i := 0; i < 10; i++ {
		live.handle(agent.Event{
			Type: agent.EventToolStart, ToolCallID: fmt.Sprintf("call-%d", i),
			ToolName: fmt.Sprintf("tool%d", i), ToolArgs: "{}",
		})
	}
	live.handle(agent.Event{Type: agent.EventTextDelta, Text: strings.Repeat("串", 4000)})

	live.mu.Lock()
	body := live.renderLocked()
	live.mu.Unlock()
	if got := runeLen(body); got > liveEditMaxRunes {
		t.Fatalf("live body has %d runes, cap %d", got, liveEditMaxRunes)
	}
	if !strings.HasPrefix(body, "⚙️ working · 0s · 10 tools") {
		t.Fatalf("header was clipped:\n%s", body)
	}
	if !strings.Contains(body, "… +4 earlier") {
		t.Fatalf("earlier counter missing:\n%s", body)
	}
	if !strings.Contains(body, "🔧 tool9") || strings.Contains(body, "🔧 tool3") {
		t.Fatalf("window does not keep exactly the last six tools:\n%s", body)
	}
	if !strings.Contains(body, "──────────────") || !strings.Contains(body, "串") {
		t.Fatalf("stream preview missing:\n%s", body)
	}
}

// TestLiveTurnFinishCleansFailedEdit pins the finish hardening: a failed final
// edit deletes the progress message (or warns in place), and the answer is
// still delivered as a new reply.
func TestLiveTurnFinishCleansFailedEdit(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		adapter := newEditableMockAdapter("discord")
		live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat"}, time.Hour)
		live.begin(context.Background())
		adapter.setFailEdits(1)
		live.finish(context.Background(), "answer", "msg-1", false, "")

		deletes := adapter.deleteCalls()
		if len(deletes) != 1 || deletes[0].MessageID != "live-1" {
			t.Fatalf("cleanup deletes = %+v", deletes)
		}
		replies := adapter.replyCalls()
		if len(replies) != 1 || replies[0].Text != "answer" {
			t.Fatalf("answer after cleanup = %+v", replies)
		}
	})

	t.Run("warning edit", func(t *testing.T) {
		adapter := newEditableMockAdapter("discord")
		live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat"}, time.Hour)
		live.begin(context.Background())
		adapter.setFailEdits(1)
		adapter.setFailDeletes(true)
		live.finish(context.Background(), "answer", "msg-1", true, "boom")

		edits := adapter.editCalls()
		if len(edits) < 2 {
			t.Fatalf("edits = %+v, want a failed record and a warning", edits)
		}
		if got := edits[len(edits)-1].Text; got != "⚠️ 本輪已結束，答案見下" {
			t.Fatalf("warning edit = %q", got)
		}
		replies := adapter.replyCalls()
		if len(replies) != 1 || replies[0].Text != "answer" {
			t.Fatalf("answer after warning = %+v", replies)
		}
	})
}

func TestLiveTurnFinishWithoutMessageIDFallsBackToSendText(t *testing.T) {
	adapter := newEditableMockAdapter("discord")
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat"}, time.Hour)
	live.begin(context.Background())
	live.finish(context.Background(), "cron answer", "", false, "")
	if got := adapter.lastText(); got != "cron answer" {
		t.Fatalf("fallback answer = %q", got)
	}
	if replies := adapter.replyCalls(); len(replies) != 0 {
		t.Fatalf("pushed answer used a reply: %+v", replies)
	}
}

// TestLiveTurnFinalAnswerHasNoProgressWords pins the record/answer split: the
// process record keeps the glyphs, the answer is plain model text.
func TestLiveTurnFinalAnswerHasNoProgressWords(t *testing.T) {
	adapter := newEditableMockAdapter("discord")
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat"}, time.Hour)
	live.begin(context.Background())
	live.handle(agent.Event{Type: agent.EventToolStart, ToolCallID: "1", ToolName: "terminal", ToolArgs: `{"command":"ls"}`})
	live.handle(agent.Event{Type: agent.EventToolEnd, ToolCallID: "1", ToolName: "terminal", ToolArgs: `{"command":"ls"}`, ToolDuration: time.Millisecond})
	live.finish(context.Background(), "Here is the answer.", "msg-1", false, "")

	replies := adapter.replyCalls()
	if len(replies) != 1 || replies[0].Text != "Here is the answer." {
		t.Fatalf("answer = %+v", replies)
	}
	for _, marker := range []string{"🧠", "⚙️", "🔧", "✅", "↪", "thinking", "working"} {
		if strings.Contains(replies[0].Text, marker) {
			t.Fatalf("answer contains progress marker %q: %q", marker, replies[0].Text)
		}
	}
	if !strings.Contains(adapter.lastEditText(), "✅ done · 1 tool") {
		t.Fatalf("process record = %q", adapter.lastEditText())
	}
}

// TestRouterMidTurnSteerByMessage pins steer-on-message: an ordinary message
// from the turn's owner is injected into the running turn and acknowledged.
func TestRouterMidTurnSteerByMessage(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newMockAdapter("discord")
	router := f.makeRouter(adapter)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var calls atomic.Int32
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		if calls.Add(1) == 1 {
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &llm.CompletionResponse{Content: "first answer"}, nil
		}
		return &llm.CompletionResponse{Content: "steered answer"}, nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sendMessage(t, router, adapter, "chat-mid", "user-1", "start working")
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first model call never started")
	}

	router.HandleMessage(context.Background(), adapter, IncomingMessage{
		ID:     "msg-focus",
		Target: Target{Platform: "discord", ChatID: "chat-mid", UserID: "user-1"},
		Text:   "focus on tests",
		IsDM:   true,
	})
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish after mid-turn steer")
	}

	requests := f.provider.snapshotRequests()
	if len(requests) != 2 {
		t.Fatalf("model calls = %d, want 2 (steer must not start a new turn)", len(requests))
	}
	last := requests[1].Messages[len(requests[1].Messages)-1]
	if last.Role != llm.RoleUser || !strings.Contains(last.Content, "focus on tests") {
		t.Fatalf("steer was not injected: %+v", last)
	}
	joined := strings.Join(adapter.sentTexts(), "\n")
	if !strings.Contains(joined, "↪ steer · focus on tests") {
		t.Fatalf("steer acknowledgement missing: %q", joined)
	}
}

// TestRouterMidTurnSteerRejectsOtherUser pins the hijack guard: a message from
// someone who did not start the turn queues instead of steering it.
func TestRouterMidTurnSteerRejectsOtherUser(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newMockAdapter("discord")
	router := f.makeRouter(adapter)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var calls atomic.Int32
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		if calls.Add(1) == 1 {
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &llm.CompletionResponse{Content: "first answer"}, nil
		}
		return &llm.CompletionResponse{Content: "second answer"}, nil
	})

	doneFirst := make(chan struct{})
	go func() {
		defer close(doneFirst)
		sendMessage(t, router, adapter, "chat-guard", "user-1", "start working")
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first model call never started")
	}

	doneSecond := make(chan struct{})
	go func() {
		defer close(doneSecond)
		sendMessage(t, router, adapter, "chat-guard", "user-2", "hijack attempt")
	}()
	close(release)
	for name, done := range map[string]chan struct{}{"first": doneFirst, "second": doneSecond} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s turn did not finish", name)
		}
	}

	requests := f.provider.snapshotRequests()
	if len(requests) != 2 {
		t.Fatalf("model calls = %d, want 2 turns", len(requests))
	}
	if strings.Contains(messagesText(requests[0]), "hijack attempt") {
		t.Fatal("another user's message steered the first turn")
	}
	if !strings.Contains(messagesText(requests[1]), "hijack attempt") {
		t.Fatal("the queued message did not run as its own turn")
	}
	if strings.Contains(strings.Join(adapter.sentTexts(), "\n"), "↪ steer") {
		t.Fatal("a foreign steer was acknowledged")
	}
}

// TestRouterMidTurnQueueMode pins gateway.mid_turn=queue: the message waits
// and the sender learns their position.
func TestRouterMidTurnQueueMode(t *testing.T) {
	f := newRouterFixture(t)
	f.cfg.Gateway.MidTurn = "queue"
	adapter := newMockAdapter("discord")
	router := f.makeRouter(adapter)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var calls atomic.Int32
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		if calls.Add(1) == 1 {
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &llm.CompletionResponse{Content: "first answer"}, nil
		}
		return &llm.CompletionResponse{Content: "second answer"}, nil
	})

	doneFirst := make(chan struct{})
	go func() {
		defer close(doneFirst)
		sendMessage(t, router, adapter, "chat-queue", "user-1", "start working")
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first model call never started")
	}

	doneSecond := make(chan struct{})
	go func() {
		defer close(doneSecond)
		sendMessage(t, router, adapter, "chat-queue", "user-1", "later thing")
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if strings.Contains(strings.Join(adapter.sentTexts(), "\n"), "Queued (#1)") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue acknowledgement missing: %q", adapter.sentTexts())
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	for name, done := range map[string]chan struct{}{"first": doneFirst, "second": doneSecond} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s turn did not finish", name)
		}
	}
	requests := f.provider.snapshotRequests()
	if len(requests) != 2 || strings.Contains(messagesText(requests[0]), "later thing") {
		t.Fatalf("queue mode injected the message: calls=%d", len(requests))
	}
	if !strings.Contains(messagesText(requests[1]), "later thing") {
		t.Fatal("queued message never ran")
	}
}

func messagesText(req llm.ChatRequest) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	return b.String()
}

func TestRouterLiveFinalOverflowChunks(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newEditableMockAdapter("discord")
	router := f.makeRouterWith(adapter, time.Millisecond)

	long := strings.Repeat("x", liveEditMaxRunes) + "\n\n" + strings.Repeat("y", 500)
	f.provider.setFn(textReply(long))
	sendMessage(t, router, adapter, "chat-long", "user-1", "write a lot")

	if got := adapter.lastEditText(); !strings.HasPrefix(got, "✅ done") || runeLen(got) > liveEditMaxRunes {
		t.Fatalf("final edit = %q (%d runes, cap %d)", got, runeLen(got), liveEditMaxRunes)
	}
	replies := adapter.replyCalls()
	if len(replies) != 1 || replies[0].ReplyTo != "msg-write a lot" {
		t.Fatalf("first answer chunk = %+v", replies)
	}
	if runeLen(replies[0].Text) > liveEditMaxRunes {
		t.Fatalf("reply chunk has %d runes, cap %d", runeLen(replies[0].Text), liveEditMaxRunes)
	}
	sent := adapter.sentTexts()
	if len(sent) != 1 || !strings.Contains(sent[0], "yyyy") {
		t.Fatalf("overflow chunks = %q", sent)
	}
}

func TestRouterLiveCreateFailureFallsBackToSendText(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newEditableMockAdapter("discord")
	adapter.setFailCreate(true)
	router := f.makeRouterWith(adapter, time.Millisecond)

	f.provider.setFn(textReply("fallback reply"))
	sendMessage(t, router, adapter, "chat-fallback", "user-1", "hi")

	replies := adapter.replyCalls()
	if len(replies) != 1 || replies[0].Text != "fallback reply" || replies[0].ReplyTo != "msg-hi" {
		t.Fatalf("fallback reply = %+v", replies)
	}
	if got := adapter.lastText(); got != "" {
		t.Fatalf("answer was also sent as a plain message: %q", got)
	}
	if edits := adapter.editCalls(); len(edits) != 0 {
		t.Fatalf("unexpected edits after a failed create: %+v", edits)
	}
}

// ---------------------------------------------------------------------------
// multimodal input
// ---------------------------------------------------------------------------

func TestRouterForwardsImagesToProvider(t *testing.T) {
	f := newRouterFixture(t)
	f.provider.setFn(textReply("seen"))

	image := ImageAttachment{MIMEType: "image/png", Data: []byte{0x89, 0x50}, Filename: "shot.png"}
	sendWithImages(t, f.router, f.adapter, "chat-img", "what is this?", []ImageAttachment{image})
	sendWithImages(t, f.router, f.adapter, "chat-img", "", []ImageAttachment{image})

	reqs := f.provider.snapshotRequests()
	if len(reqs) != 2 {
		t.Fatalf("provider calls = %d, want 2 (text+image and image-only)", len(reqs))
	}
	for i, req := range reqs {
		var last llm.Message
		for j := len(req.Messages) - 1; j >= 0; j-- {
			if req.Messages[j].Role == llm.RoleUser {
				last = req.Messages[j]
				break
			}
		}
		if len(last.Images) != 1 {
			t.Fatalf("request %d carried %d images, want 1", i, len(last.Images))
		}
		if last.Images[0].MIMEType != "image/png" || last.Images[0].Filename != "shot.png" {
			t.Fatalf("request %d image = %+v", i, last.Images[0])
		}
		if !bytes.Equal(last.Images[0].Data, image.Data) {
			t.Fatalf("request %d image data was not preserved", i)
		}
	}
	if got := f.lastText(); got != "seen" {
		t.Fatalf("image-only reply = %q", got)
	}
}

// ---------------------------------------------------------------------------
// outbound redaction
// ---------------------------------------------------------------------------

func TestRouterRedactsOutboundSecrets(t *testing.T) {
	const secret = "router-secret-value-9876"
	redact.RegisterSecret(secret)

	t.Run("plain send", func(t *testing.T) {
		f := newRouterFixture(t)
		f.provider.setFn(textReply("the key is " + secret))
		f.send("chat-redact", "show the key")
		got := f.lastText()
		if strings.Contains(got, secret) {
			t.Fatalf("secret leaked to SendText: %q", got)
		}
		if !strings.Contains(got, redact.Placeholder) {
			t.Fatalf("secret was not replaced: %q", got)
		}
	})

	t.Run("live edit", func(t *testing.T) {
		f := newRouterFixture(t)
		adapter := newEditableMockAdapter("discord")
		router := f.makeRouterWith(adapter, time.Millisecond)
		f.provider.setFn(textReply("the key is " + secret))
		sendMessage(t, router, adapter, "chat-redact-live", "user-1", "show the key")
		replies := adapter.replyCalls()
		if len(replies) != 1 {
			t.Fatalf("final replies = %+v, want one answer", replies)
		}
		got := replies[0].Text
		if strings.Contains(got, secret) {
			t.Fatalf("secret leaked to the reply: %q", got)
		}
		if !strings.Contains(got, redact.Placeholder) {
			t.Fatalf("secret was not replaced in the reply: %q", got)
		}
		if edit := adapter.lastEditText(); strings.Contains(edit, secret) {
			t.Fatalf("secret leaked to EditText: %q", edit)
		}
	})
}

// ---------------------------------------------------------------------------
// undo / retry / export / effort / yolo modes
// ---------------------------------------------------------------------------

func TestRouterUndo(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-undo", "hello")
	f.send("chat-undo", "/undo")
	if got := f.lastText(); !strings.Contains(got, "removed 2 message(s)") {
		t.Fatalf("/undo reply = %q", got)
	}

	sess := f.sessionFor("chat-undo")
	msgs, err := f.store.GetActiveMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("active messages after /undo = %d, want 0", len(msgs))
	}

	f.send("chat-undo", "/undo")
	if got := f.lastText(); got != "Nothing to undo." {
		t.Fatalf("empty /undo reply = %q", got)
	}
}

func TestRouterRetryRunsPreviousPrompt(t *testing.T) {
	f := newRouterFixture(t)
	f.provider.setFn(textReply("first reply"))
	f.send("chat-retry", "hello")
	if got := f.lastText(); got != "first reply" {
		t.Fatalf("first reply = %q", got)
	}

	f.provider.setFn(textReply("second reply"))
	f.send("chat-retry", "/retry")
	if got := f.lastText(); got != "second reply" {
		t.Fatalf("/retry reply = %q", got)
	}
	reqs := f.provider.snapshotRequests()
	if len(reqs) < 2 {
		t.Fatalf("provider requests = %d, want at least 2", len(reqs))
	}
	if got := lastUserText(reqs[len(reqs)-1]); got != "hello" {
		t.Fatalf("/retry re-ran %q, want the previous prompt", got)
	}

	// The retried turn replaced the undone one: history holds one turn.
	sess := f.sessionFor("chat-retry")
	msgs, err := f.store.GetActiveMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("active messages after /retry = %d, want 2", len(msgs))
	}

	// A chat with no history has nothing to retry.
	f.send("chat-empty", "/retry")
	if got := f.lastText(); got != "Nothing to retry." {
		t.Fatalf("empty /retry reply = %q", got)
	}
}

func TestRouterExportMarkdown(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-export", "hello export")
	f.send("chat-export", "/export")

	got := f.lastText()
	for _, want := range []string{"# ", "hello export", "mock reply", "Session ID"} {
		if !strings.Contains(got, want) {
			t.Fatalf("/export missing %q:\n%s", want, got)
		}
	}
}

func TestRouterEffort(t *testing.T) {
	f := newRouterFixture(t)

	f.send("chat-effort", "/effort")
	if got := f.lastText(); got != "Reasoning effort: default" {
		t.Fatalf("/effort reply = %q", got)
	}

	f.send("chat-effort", "/effort high")
	if got := f.lastText(); !strings.Contains(got, "set to high") {
		t.Fatalf("/effort high reply = %q", got)
	}

	f.send("chat-effort", "hello")
	reqs := f.provider.snapshotRequests()
	if len(reqs) == 0 || reqs[len(reqs)-1].ReasoningEffort != "high" {
		t.Fatalf("reasoning effort forwarded = %q", reqs[len(reqs)-1].ReasoningEffort)
	}

	f.send("chat-effort", "/status")
	if got := f.lastText(); !strings.Contains(got, "Reasoning effort: high") {
		t.Fatalf("/status missing effort:\n%s", got)
	}

	f.send("chat-effort", "/effort insane")
	if got := f.lastText(); !strings.Contains(got, "Usage: /effort") {
		t.Fatalf("/effort invalid reply = %q", got)
	}
}

func TestRouterYoloModes(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-modes", "hi")
	ch := f.chatState("chat-modes")

	f.send("chat-modes", "/yolo ask-all")
	if mode := ch.guard.Mode(); mode != tools.ApprovalAskAll {
		t.Fatalf("after /yolo ask-all mode = %q", mode)
	}
	if got := f.lastText(); !strings.Contains(got, "ask-all") {
		t.Fatalf("/yolo ask-all reply = %q", got)
	}

	f.send("chat-modes", "/yolo deny")
	if mode := ch.guard.Mode(); mode != tools.ApprovalDenyDangerous {
		t.Fatalf("after /yolo deny mode = %q", mode)
	}

	f.send("chat-modes", "/yolo bogus")
	if got := f.lastText(); !strings.Contains(got, "Usage: /yolo") {
		t.Fatalf("invalid /yolo reply = %q", got)
	}
}

func TestRouterStartDrainsInFlightTurnOnCancel(t *testing.T) {
	f := newRouterFixture(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return &llm.CompletionResponse{Content: "drained reply"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.router.Start(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for !f.adapter.isStarted() {
		if time.Now().After(deadline) {
			t.Fatal("adapter did not start")
		}
		time.Sleep(2 * time.Millisecond)
	}
	callback := f.adapter.callback()
	if callback == nil {
		t.Fatal("adapter received no message callback")
	}
	callback(context.Background(), IncomingMessage{
		ID:        "msg-drain",
		Target:    Target{Platform: "discord", ChatID: "chat-drain", UserID: "user-1"},
		Text:      "slow turn",
		IsDM:      true,
		Timestamp: time.Now(),
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("turn never reached the model")
	}

	// Cancelling the Start context must not abort the in-flight turn: the
	// router drains it before stopping the adapters.
	cancel()
	select {
	case err := <-done:
		t.Fatalf("Start returned before the in-flight turn finished: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after the turn was released")
	}
	if got := f.adapter.lastText(); !strings.Contains(got, "drained reply") {
		t.Fatalf("reply not delivered after drain: %q", f.adapter.sentTexts())
	}
	if !f.adapter.isStopped() {
		t.Fatal("adapter was not stopped")
	}
}

func TestRouterStopRefusesNewMessages(t *testing.T) {
	f := newRouterFixture(t)
	if err := f.router.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	f.send("chat-after-stop", "hello?")
	time.Sleep(50 * time.Millisecond)
	if msgs := f.adapter.sentTexts(); len(msgs) != 0 {
		t.Fatalf("messages handled after Stop: %q", msgs)
	}
	if n := len(f.provider.snapshotRequests()); n != 0 {
		t.Fatalf("provider called %d times after Stop", n)
	}
}

// TestRouterSteerCommandRefusesOtherUser pins the same-user guard on /steer:
// in a multi-user chat, a second user must not be able to steer a turn that
// someone else started, and the refusal must be a reply, not a silent drop.
func TestRouterSteerCommandRefusesOtherUser(t *testing.T) {
	f := newRouterFixture(t)
	adapter := newMockAdapter("discord")
	router := f.makeRouter(adapter)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var calls atomic.Int32
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		if calls.Add(1) == 1 {
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &llm.CompletionResponse{Content: "first answer"}, nil
		}
		return &llm.CompletionResponse{Content: "follow-up"}, nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sendMessage(t, router, adapter, "chat-steer-x", "user-1", "start working")
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first model call never started")
	}

	// A different user's /steer must be refused with a notice.
	router.HandleMessage(context.Background(), adapter, IncomingMessage{
		ID:     "msg-steer-other",
		Target: Target{Platform: "discord", ChatID: "chat-steer-x", UserID: "user-2"},
		Text:   "/steer inject something",
		IsDM:   true,
	})
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish")
	}

	joined := strings.Join(adapter.sentTexts(), "\n")
	if !strings.Contains(joined, "only the user who started the active turn can steer it") {
		t.Fatalf("refusal notice missing: %q", joined)
	}
	if strings.Contains(joined, "Steering the active turn.") {
		t.Fatalf("other user was acknowledged as a steerer: %q", joined)
	}
	// The steering text must never reach the model.
	for _, req := range f.provider.snapshotRequests() {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "inject something") {
				t.Fatalf("refused steer leaked into the model request: %+v", m)
			}
		}
	}
}

// TestLiveTurnEvictedToolEndCountsOnce pins the double-count fix: a tool whose
// start line fell out of the capped window must not be appended (or counted)
// again when its end event arrives.
func TestLiveTurnEvictedToolEndCountsOnce(t *testing.T) {
	adapter := newEditableMockAdapter("discord")
	live := newLiveTurn(adapter, adapter, Target{Platform: "discord", ChatID: "chat"}, time.Hour)
	live.begin(context.Background())

	// Start more calls than the window holds before any end arrives, so the
	// earliest start lines are evicted while still running — the exact state
	// a concurrent tool batch produces.
	const n = liveToolLines + 2
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("call-%d", i)
		live.handle(agent.Event{Type: agent.EventToolStart, ToolCallID: id, ToolName: "read_file", ToolArgs: `{"path":"a.txt"}`})
	}
	live.mu.Lock()
	total := live.toolTotal
	visible := len(live.tools)
	live.mu.Unlock()
	if total != n {
		t.Fatalf("toolTotal after starts = %d, want %d", total, n)
	}
	if visible != liveToolLines {
		t.Fatalf("visible tools after starts = %d, want the cap %d", visible, liveToolLines)
	}

	// Now deliver the ends, including for starts that were evicted: each must
	// match the recorded key instead of appending and counting again.
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("call-%d", i)
		live.handle(agent.Event{Type: agent.EventToolEnd, ToolCallID: id, ToolName: "read_file",
			ToolArgs: `{"path":"a.txt"}`, ToolOutput: "ok"})
	}
	live.mu.Lock()
	total = live.toolTotal
	visible = len(live.tools)
	live.mu.Unlock()
	if total != n {
		t.Fatalf("toolTotal = %d, want %d (evicted ends double-counted)", total, n)
	}
	if visible != liveToolLines {
		t.Fatalf("visible tools = %d, want the cap %d", visible, liveToolLines)
	}

	// An end whose start was never observed still counts.
	live.handle(agent.Event{Type: agent.EventToolEnd, ToolCallID: "orphan", ToolName: "read_file",
		ToolArgs: `{"path":"b.txt"}`, ToolOutput: "ok"})
	live.mu.Lock()
	total = live.toolTotal
	live.mu.Unlock()
	if total != n+1 {
		t.Fatalf("orphan end total = %d, want %d", total, n+1)
	}
}

// TestRouterNonEditableSendsFinalAnswerOnly pins the non-editable platform
// contract: no progress traffic of any kind reaches the platform while the
// turn runs, and the turn produces exactly one message — the final answer.
func TestRouterNonEditableSendsFinalAnswerOnly(t *testing.T) {
	f := newRouterFixture(t, echoTool{})
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	f.provider.setFn(func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		if calls.Add(1) == 1 {
			return &llm.CompletionResponse{ToolCalls: []llm.ToolCall{{
				ID: "call-1", Name: "echo_extra", Arguments: "{}",
			}}}, nil
		}
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &llm.CompletionResponse{Content: "Only the answer."}, nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.send("chat-plain", "do the thing")
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the turn never reached its second model call")
	}
	if got := f.adapter.sentMessages(); len(got) != 0 {
		t.Fatalf("non-editable platform received progress traffic mid-turn: %+v", got)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the turn did not finish")
	}
	texts := f.adapter.sentTexts()
	if len(texts) != 1 || texts[0] != "Only the answer." {
		t.Fatalf("sent texts = %q, want exactly the final answer", texts)
	}
}

// TestChatPinInboundPinsTheTurnTrigger pins the manage-tool default: the
// reference is the message that started the current turn (with its raw
// participant identity), and turn-less activity cannot displace it.
func TestChatPinInboundPinsTheTurnTrigger(t *testing.T) {
	ch := &chatState{platform: "whatsapp", chatID: "120363000000000000@g.us"}
	ch.pinInbound(IncomingMessage{
		ID:             "M1",
		Target:         Target{UserID: "85257309830@s.whatsapp.net"},
		ParticipantJID: "999@lid",
	})
	ref, ok := ch.lastInbound()
	if !ok || ref.MessageID != "M1" || ref.ParticipantJID != "999@lid" ||
		ref.UserID != "85257309830@s.whatsapp.net" || ref.ChatID != ch.chatID || ref.Platform != "whatsapp" {
		t.Fatalf("pinned ref = %+v, %v", ref, ok)
	}
	// A message without an id (cron retries and synthesized prompts) does not
	// touch the pin.
	ch.pinInbound(IncomingMessage{})
	if ref, ok = ch.lastInbound(); !ok || ref.MessageID != "M1" {
		t.Fatalf("pin after an id-less message = %+v, %v", ref, ok)
	}
}
