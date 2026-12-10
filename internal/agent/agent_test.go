package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// ---------------------------------------------------------------------------
// mock provider
// ---------------------------------------------------------------------------

// mockProvider is a scripted llm.Provider. Each Stream call consumes the next
// reply function; requests are recorded verbatim for invariant assertions.
type mockProvider struct {
	mu       sync.Mutex
	replies  []func(req llm.ChatRequest) *llm.CompletionResponse
	requests []llm.ChatRequest
	calls    int
	// errs scripts a terminal provider error for a specific call index,
	// emitted before any content.
	errs map[int]error
	// gate, when non-nil, is waited on before each reply is produced.
	gate func(call int)
}

func (p *mockProvider) Name() string { return "mock" }

func (p *mockProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	call := p.calls
	p.calls++
	var reply func(llm.ChatRequest) *llm.CompletionResponse
	if call < len(p.replies) {
		reply = p.replies[call]
	}
	streamErr := p.errs[call]
	gate := p.gate
	p.mu.Unlock()

	if gate != nil {
		gate(call)
	}

	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		if streamErr != nil {
			ch <- llm.StreamEvent{Type: llm.EventError, Err: streamErr}
			return
		}
		if reply == nil {
			ch <- llm.StreamEvent{Type: llm.EventError, Err: fmt.Errorf("mock: no reply scripted for call %d", call)}
			return
		}
		resp := reply(req)
		if err := ctx.Err(); err != nil {
			ch <- llm.StreamEvent{Type: llm.EventError, Err: err}
			return
		}
		if resp.Thinking != "" {
			ch <- llm.StreamEvent{Type: llm.EventThinkingDelta, Text: resp.Thinking}
		}
		if resp.Content != "" {
			// Split content into two deltas to exercise streaming.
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
		finish := resp.FinishReason
		if finish == "" {
			finish = "stop"
		}
		ch <- llm.StreamEvent{Type: llm.EventDone, FinishReason: finish}
	}()
	return ch, nil
}

func (p *mockProvider) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *mockProvider) lastRequest(t *testing.T) llm.ChatRequest {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		t.Fatal("mock provider received no requests")
	}
	return p.requests[len(p.requests)-1]
}

func (p *mockProvider) requestAt(t *testing.T, i int) llm.ChatRequest {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if i >= len(p.requests) {
		t.Fatalf("mock provider received %d requests, want at least %d", len(p.requests), i+1)
	}
	return p.requests[i]
}

func textReply(content string) func(llm.ChatRequest) *llm.CompletionResponse {
	return func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{
			Content: content,
			Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5},
		}
	}
}

func toolReply(content string, calls ...llm.ToolCall) func(llm.ChatRequest) *llm.CompletionResponse {
	return func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{
			Content:   content,
			ToolCalls: calls,
			Usage:     llm.Usage{InputTokens: 12, OutputTokens: 6, CacheReadTokens: 4},
		}
	}
}

// ---------------------------------------------------------------------------
// test harness
// ---------------------------------------------------------------------------

type harness struct {
	t       *testing.T
	store   *store.Store
	mem     *memory.Store
	skills  *skills.Loader
	manager *skills.Manager
	paths   config.Paths
	workDir string
}

func newHarness(t *testing.T) *harness {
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

	return &harness{
		t:       t,
		store:   st,
		mem:     mem,
		skills:  loader,
		manager: skills.NewManager(paths.SkillsDir, loader),
		paths:   paths,
		workDir: workDir,
	}
}

func (h *harness) cfg(provider llm.Provider, registry *tools.Registry) RunnerConfig {
	cfg := config.DefaultConfig()
	cfg.MaxIterations = 5
	return RunnerConfig{
		Config:        cfg,
		Paths:         h.paths,
		Store:         h.store,
		Memory:        h.mem,
		SkillsLoader:  h.skills,
		SkillsManager: h.manager,
		Provider:      provider,
		Registry:      registry,
		WorkingDir:    h.workDir,
		Source:        "test",
	}
}

func (h *harness) newRunner(provider llm.Provider, registry *tools.Registry) *SessionRunner {
	h.t.Helper()
	runner, err := NewSessionRunner(context.Background(), h.cfg(provider, registry), "")
	if err != nil {
		h.t.Fatalf("NewSessionRunner: %v", err)
	}
	return runner
}

// echoTool is a read-only tool that echoes a marker.
type echoTool struct {
	name string
	saw  *atomic.Int32
}

func (e *echoTool) Name() string        { return e.name }
func (e *echoTool) Description() string { return "echoes" }
func (e *echoTool) ParametersSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}
}
func (e *echoTool) IsReadOnly() bool { return true }
func (e *echoTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	e.saw.Add(1)
	var args struct {
		Value string `json:"value"`
	}
	_ = json.Unmarshal(raw, &args)
	return "echo:" + args.Value, nil
}

// mutTool is a mutating tool that records execution order.
type mutTool struct {
	name string
	log  *[]string
	mu   *sync.Mutex
}

func (m *mutTool) Name() string                     { return m.name }
func (m *mutTool) Description() string              { return "mutates" }
func (m *mutTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (m *mutTool) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	m.mu.Lock()
	*m.log = append(*m.log, m.name)
	m.mu.Unlock()
	return "done:" + m.name, nil
}

func toolCall(id, name, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: name, Arguments: args}
}

// ---------------------------------------------------------------------------
// prompt builder
// ---------------------------------------------------------------------------

func TestBuildSystemPromptSections(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(filepath.Join(h.workDir, "AGENTS.md"), []byte("# Repo rules\nAlways run tests."), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.mem.Add(memory.TargetUser, "Prefers Go over Python"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.manager.Create("demo-skill", "docs", "Demo description", "# Body", nil); err != nil {
		t.Fatal(err)
	}

	prompt, err := BuildSystemPrompt(PromptInputs{
		WorkingDir: h.workDir,
		Memory:     h.mem,
		Skills:     h.skills,
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	for _, want := range []string{
		"You are go-agent",
		"<user_profile>",
		"Prefers Go over Python",
		"<available_skills>",
		"demo-skill [docs]",
		"# Runtime",
		"# Project instructions (AGENTS.md)",
		"Always run tests.",
		// The data-safety line is the prompt-level guard against the 2026-12-11
		// corruption class (agent-driven shell surgery on live state.db files);
		// pin it so a runtimeContext refactor cannot drop it silently.
		"- Data safety: never touch a go-agent state database",
		"state.db-journal",
		"`go-agent db restore <snapshot>` while every go-agent process is stopped",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	// The date must not live in the system prompt: the head is the first thing
	// the provider hashes, so a dated line re-bills the whole cached prefix at
	// every midnight. It rides with the newest user turn instead (dateNote).
	if strings.Contains(prompt, "urrent date") {
		t.Fatalf("system prompt carries a date, which breaks the cached prefix:\n%s", prompt)
	}

	// Custom soul + AGENTS.md cap.
	soul := filepath.Join(h.paths.Home, "SOUL.md")
	if err := os.WriteFile(soul, []byte("  Custom soul here.  \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.workDir, "AGENTS.md"), []byte(strings.Repeat("x", maxAgentsMDBytes+100)), 0o644); err != nil {
		t.Fatal(err)
	}
	prompt, err = BuildSystemPrompt(PromptInputs{SoulPath: soul, WorkingDir: h.workDir})
	if err != nil {
		t.Fatalf("BuildSystemPrompt (soul): %v", err)
	}
	if !strings.HasPrefix(prompt, "Custom soul here.") {
		t.Fatalf("custom soul not first: %.60q", prompt)
	}
	if !strings.Contains(prompt, "truncated at 16KB") {
		t.Fatal("AGENTS.md not capped")
	}
}

// ---------------------------------------------------------------------------
// multi-step loop, persistence, streaming
// ---------------------------------------------------------------------------

func TestRunTurnToolLoopPersistsAndStreams(t *testing.T) {
	h := newHarness(t)
	var echoes atomic.Int32
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: &echoes})

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("Looking it up.", toolCall("call-1", "echo", `{"value":"alpha"}`)),
		textReply("Final answer."),
	}}
	runner := h.newRunner(provider, reg)

	var events []Event
	sink := func(ev Event) { events = append(events, ev) }

	res, err := runner.RunTurn(context.Background(), "Do the thing", sink)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.FinalText != "Final answer." || res.Iterations != 2 || res.ToolCallsExecuted != 1 {
		t.Fatalf("result = %+v", res)
	}
	if echoes.Load() != 1 {
		t.Fatalf("tool ran %d times", echoes.Load())
	}
	if res.Usage.InputTokens != 22 || res.Usage.CacheReadTokens != 4 {
		t.Fatalf("usage = %+v", res.Usage)
	}

	// Streaming events: text deltas, tool start/end, usage, done.
	counts := map[EventType]int{}
	var toolOutput string
	for _, ev := range events {
		counts[ev.Type]++
		if ev.Type == EventToolEnd {
			toolOutput = ev.ToolOutput
		}
	}
	for _, want := range []EventType{EventTextDelta, EventToolStart, EventToolEnd, EventUsage, EventDone} {
		if counts[want] == 0 {
			t.Fatalf("missing event %s in %v", want, counts)
		}
	}
	if toolOutput != "echo:alpha" {
		t.Fatalf("tool output = %q", toolOutput)
	}

	// Persistence: user, assistant(tool calls), tool, assistant(final).
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	roles := make([]string, len(msgs))
	for i, m := range msgs {
		roles[i] = m.Role
	}
	if got, want := strings.Join(roles, ","), "user,assistant,tool,assistant"; got != want {
		t.Fatalf("stored roles = %q, want %q", got, want)
	}
	if msgs[1].ToolCallsJSON == "" || msgs[2].ToolName != "echo" || msgs[2].ToolCallID != "call-1" {
		t.Fatalf("tool linkage not stored: %+v / %+v", msgs[1], msgs[2])
	}

	// Session title auto-set from the first message.
	sess, err := h.store.GetSession(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if sess.Title != "Do the thing" {
		t.Fatalf("title = %q", sess.Title)
	}
	if sess.InputTokens != 22 {
		t.Fatalf("session input tokens = %d", sess.InputTokens)
	}

	// Stats.
	stats, err := runner.Stats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.ActiveMessages != 4 || stats.CacheHitRate <= 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestRunTurnConcurrentReadOnlyDeterministicOrder(t *testing.T) {
	h := newHarness(t)
	var seen atomic.Int32
	reg := tools.NewRegistry()
	// Slow first tool, fast second: concurrent execution must still return
	// results in tool-call order.
	slow := &delayTool{name: "slow_read", delay: 30 * time.Millisecond, seen: &seen}
	fast := &delayTool{name: "fast_read", delay: time.Millisecond, seen: &seen}
	reg.Register(slow)
	reg.Register(fast)

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("a", "slow_read", `{}`), toolCall("b", "fast_read", `{}`)),
		textReply("done"),
	}}
	runner := h.newRunner(provider, reg)
	if _, err := runner.RunTurn(context.Background(), "go", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, m := range msgs {
		if m.Role == "tool" {
			order = append(order, m.ToolName)
		}
	}
	if got, want := strings.Join(order, ","), "slow_read,fast_read"; got != want {
		t.Fatalf("tool result order = %q, want %q", got, want)
	}
}

// delayTool is a read-only tool with a configurable delay.
type delayTool struct {
	name  string
	delay time.Duration
	seen  *atomic.Int32
}

func (d *delayTool) Name() string                     { return d.name }
func (d *delayTool) Description() string              { return "delayed" }
func (d *delayTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (d *delayTool) IsReadOnly() bool                 { return true }
func (d *delayTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	select {
	case <-time.After(d.delay):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	d.seen.Add(1)
	return "ok:" + d.name, nil
}

func TestRunTurnMutatingToolsSequential(t *testing.T) {
	h := newHarness(t)
	var log []string
	var mu sync.Mutex
	reg := tools.NewRegistry()
	reg.Register(&mutTool{name: "mut_a", log: &log, mu: &mu})
	reg.Register(&mutTool{name: "mut_b", log: &log, mu: &mu})

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("1", "mut_a", `{}`), toolCall("2", "mut_b", `{}`)),
		textReply("done"),
	}}
	runner := h.newRunner(provider, reg)
	if _, err := runner.RunTurn(context.Background(), "go", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(log, ","); got != "mut_a,mut_b" {
		t.Fatalf("mutating order = %q", got)
	}
}

// ---------------------------------------------------------------------------
// prompt-cache freeze invariant
// ---------------------------------------------------------------------------

func TestPromptCacheFreezeInvariant(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	reg.Register(tools.NewMemoryTool(h.mem))
	reg.Register(tools.NewSkillManageTool(h.manager))

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("m1", "memory", `{"target":"user","action":"add","content":"Uses Windows 11"}`)),
		toolReply("", toolCall("s1", "skill_manage", `{"action":"create","name":"deploy","description":"Deploy steps","content":"# Deploy\nRun it."}`)),
		textReply("Saved both."),
	}}
	runner := h.newRunner(provider, reg)

	// Capture the frozen values before the tools mutate shared state.
	frozenPrompt := runner.SystemPrompt()
	frozenTools := runner.FrozenTools()

	if _, err := runner.RunTurn(context.Background(), "remember and save", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	// Disk state actually changed.
	userContent, _, err := h.mem.Read(memory.TargetUser)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(userContent, "Uses Windows 11") {
		t.Fatalf("memory file not updated: %q", userContent)
	}
	if _, err := h.skills.View("deploy"); err != nil {
		t.Fatalf("skill file not created: %v", err)
	}

	// Every LLM request in the session saw byte-identical prompt + tools.
	provider.mu.Lock()
	requests := append([]llm.ChatRequest(nil), provider.requests...)
	provider.mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(requests))
	}
	for i, req := range requests {
		if req.SystemPrompt != frozenPrompt {
			t.Fatalf("request %d system prompt changed mid-session", i)
		}
		if !toolDefsEqual(req.Tools, frozenTools) {
			t.Fatalf("request %d tool definitions changed mid-session", i)
		}
	}

	// The frozen prompt must NOT already contain the learned fact.
	if strings.Contains(frozenPrompt, "Uses Windows 11") {
		t.Fatal("frozen prompt mutated by memory tool")
	}

	// A session created after the write loads the fact from disk.
	fresh := h.newRunner(&mockProvider{}, nil)
	if !strings.Contains(fresh.SystemPrompt(), "Uses Windows 11") {
		t.Fatal("new session did not load the memory update")
	}
}

func toolDefsEqual(a, b []llm.ToolDef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Description != b[i].Description {
			return false
		}
		ja, _ := json.Marshal(a[i].Parameters)
		jb, _ := json.Marshal(b[i].Parameters)
		if string(ja) != string(jb) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// compression
// ---------------------------------------------------------------------------

func TestCompressionSummarizesMiddleAndPreservesToolPairs(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// Build history: user, then repeated (assistant w/ tool call, tool result)
	// groups, then a final assistant — long enough that the head/tail window
	// forces the middle span to straddle a tool group.
	sess := &store.Session{Source: "test", Provider: "mock", Model: "mock-1"}
	if err := h.store.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	appendMsg := func(role, content, callsJSON, callID, name string) {
		t.Helper()
		m := &store.Message{SessionID: sess.ID, Role: role, Content: content,
			ToolCallsJSON: callsJSON, ToolCallID: callID, ToolName: name}
		if err := h.store.AppendMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// Each assistant turn issues three parallel tool calls; the span logic must
	// keep every call/result group whole no matter where a boundary lands.
	callsJSON := `[{"id":"c1","name":"read_file","arguments":"{}"},` +
		`{"id":"c2","name":"read_file","arguments":"{}"},` +
		`{"id":"c3","name":"read_file","arguments":"{}"}]`
	appendMsg("user", "start the long migration task with distinctive needle-zeta", "", "", "")
	for i := 0; i < 8; i++ {
		appendMsg("assistant", fmt.Sprintf("step %d reading", i), callsJSON, "", "")
		for j := 1; j <= 3; j++ {
			appendMsg("tool", fmt.Sprintf("file %d-%d contents needle-zeta", i, j), "", fmt.Sprintf("c%d", j), "read_file")
		}
		appendMsg("user", fmt.Sprintf("continue %d", i), "", "", "")
	}
	appendMsg("assistant", "final summary.", "", "", "")

	all, err := h.store.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) < DefaultHeadKeep+DefaultTailKeep+2 {
		t.Fatalf("history too short: %d", len(all))
	}

	ids, middle, summarySeq := SelectCompressionSpan(all, DefaultHeadKeep, DefaultTailKeep)
	if len(ids) == 0 {
		t.Fatal("no compressible span selected")
	}
	if summarySeq != middle[0].Seq {
		t.Fatalf("summarySeq = %d, want %d", summarySeq, middle[0].Seq)
	}
	// Invariant: no assistant-with-tool-calls in the span whose tool results
	// fall outside it, and vice versa.
	inSpan := make(map[int64]bool, len(ids))
	for _, id := range ids {
		inSpan[id] = true
	}
	for i, m := range all {
		if !inSpan[m.ID] {
			continue
		}
		if m.Role == "assistant" && m.ToolCallsJSON != "" {
			// Every following tool message must also be in the span.
			for j := i + 1; j < len(all) && all[j].Role == "tool"; j++ {
				if !inSpan[all[j].ID] {
					t.Fatalf("split tool group: assistant at %d inside span, tool at %d outside", i, j)
				}
			}
		}
		if m.Role == "tool" {
			// Its owning assistant must be in the span.
			for j := i - 1; j >= 0; j-- {
				if all[j].Role == "tool" {
					continue
				}
				if all[j].Role == "assistant" && !inSpan[all[j].ID] {
					t.Fatalf("split tool group: tool at %d inside span, owner at %d outside", i, j)
				}
				break
			}
		}
	}

	// Now run the real compression against a mock summarizer.
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{Content: "## Decisions\n- migrate\n\n## Files Modified\n- None", Usage: llm.Usage{InputTokens: 90, OutputTokens: 30}}
		},
	}}
	res, err := CompressSession(ctx, h.store, provider, "mock-1", sess.ID, CompressionConfig{})
	if err != nil {
		t.Fatalf("CompressSession: %v", err)
	}
	if res.CompressedCount != len(ids) || res.Summary == "" {
		t.Fatalf("result = %+v", res)
	}

	active, err := h.store.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	hasSummary := false
	for _, m := range active {
		if m.Role == "summary" && strings.Contains(m.Content, "## Decisions") {
			hasSummary = true
		}
	}
	if !hasSummary {
		t.Fatal("summary not spliced into active history")
	}
	if len(active) != len(all)-len(ids)+1 {
		t.Fatalf("active count = %d, want %d", len(active), len(all)-len(ids)+1)
	}

	// Compressed originals remain searchable via FTS.
	search := tools.NewSessionSearchTool(h.store, nil)
	out, err := search.Execute(ctx, json.RawMessage(`{"query":"needle-zeta","include_current":true}`))
	if err != nil {
		t.Fatalf("session_search: %v", err)
	}
	if !strings.Contains(out, "needle-zeta") {
		t.Fatalf("compressed history not searchable: %q", out)
	}

	// Usage was recorded on the session.
	sess2, err := h.store.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sess2.InputTokens != 90 {
		t.Fatalf("summary usage not recorded: %+v", sess2)
	}
}

func TestSelectCompressionSpanShortHistory(t *testing.T) {
	short := make([]*store.Message, 5)
	for i := range short {
		short[i] = &store.Message{ID: int64(i + 1), Seq: i + 1, Role: "user"}
	}
	if ids, _, _ := SelectCompressionSpan(short, 2, 6); len(ids) != 0 {
		t.Fatalf("short history produced ids %v", ids)
	}

	msgs := make([]*store.Message, 6)
	for i := range msgs {
		msgs[i] = &store.Message{ID: int64(i + 1), Seq: i + 1, Role: "user"}
	}
	ids, middle, seq := SelectCompressionSpan(msgs, 2, 2)
	if len(ids) != 2 || ids[0] != 3 || ids[1] != 4 {
		t.Fatalf("expected middle ids [3 4], got %v", ids)
	}
	if len(middle) != 2 || seq != 3 {
		t.Fatalf("middle=%d seq=%d", len(middle), seq)
	}
}

func TestEstimateTokensGrowsWithContent(t *testing.T) {
	sys := "You are an agent."
	toolDefs := []llm.ToolDef{{Name: "t", Description: "desc", Parameters: map[string]any{"type": "object"}}}
	small := EstimateTokens(sys, toolDefs, []llm.Message{{Role: "user", Content: "hi"}})
	large := EstimateTokens(sys, toolDefs, []llm.Message{{Role: "user", Content: strings.Repeat("x", 4000)}})
	if large <= small {
		t.Fatalf("estimate did not grow: small=%d large=%d", small, large)
	}
}

func TestAutoCompressionTriggeredByThreshold(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// Seed a long history in the runner's session after creation.
	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.CompressThreshold = 0.01 // force compression for any non-trivial history
	cfg.Config.ContextWindow = 2000
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	// The default tail guard protects the last 12 messages, so seed well past
	// head+tail before expecting a compressible middle.
	for i := 0; i < 24; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if err := h.store.AppendMessage(ctx, &store.Message{
			SessionID: runner.SessionID(), Role: role,
			Content: strings.Repeat("filler text ", 200),
		}); err != nil {
			t.Fatal(err)
		}
	}

	summarizer := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{Content: "## Decisions\n- x", Usage: llm.Usage{InputTokens: 5, OutputTokens: 5}}
		},
	}}
	main := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("ok")}}
	runner.provider = main
	runner.cfg.SummaryProvider = summarizer

	var compressed bool
	res, err := runner.RunTurn(ctx, "continue", func(ev Event) {
		if ev.Type == EventCompressed {
			compressed = true
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !compressed || !res.Compressed {
		t.Fatal("auto-compression did not run")
	}
	if summarizer.requestCount() == 0 {
		t.Fatal("summarizer was not called")
	}

	// The summary is sent to the model as a clean user message.
	req := main.lastRequest(t)
	foundSummary := false
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser && strings.HasPrefix(m.Content, "[Previous conversation summary]") {
			foundSummary = true
		}
		if m.Role == "summary" {
			t.Fatalf("raw summary role leaked to provider: %+v", m)
		}
	}
	if !foundSummary {
		t.Fatal("summary not converted to a user message")
	}
}

// TestCompressionFlushesSpanToReviewer verifies spec 1.2's pre-compression
// memory flush: the span about to be summarized is handed to the background
// reviewer while its messages still exist as distinct history.
func TestCompressionFlushesSpanToReviewer(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	reply := func(llm.ChatRequest) *llm.CompletionResponse {
		return &llm.CompletionResponse{Content: "## Decisions\n- x", Usage: llm.Usage{InputTokens: 5, OutputTokens: 5}}
	}
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{reply, reply, reply, reply}}
	cfg := h.cfg(provider, nil)
	cfg.Config.Memory.BackgroundReview = true
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = runner.ShutdownBackground(shutdownCtx)
	}()

	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		content := fmt.Sprintf("filler %d", i)
		if i == 5 {
			content = "durable fact needle-omega"
		}
		if err := h.store.AppendMessage(ctx, &store.Message{SessionID: runner.SessionID(), Role: role, Content: content}); err != nil {
			t.Fatal(err)
		}
	}

	res, err := runner.Compress(ctx, nil)
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if res == nil || res.CompressedCount == 0 {
		t.Fatalf("compression did not run: %+v", res)
	}
	// Let the scheduled flush review run; ShutdownBackground would cancel it.
	runner.WaitBackground()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = runner.ShutdownBackground(shutdownCtx)
	cancel()

	provider.mu.Lock()
	reqs := append([]llm.ChatRequest(nil), provider.requests...)
	provider.mu.Unlock()
	var sawFlush, sawSummary bool
	for _, req := range reqs {
		if req.SystemPrompt == backgroundReviewPrompt && len(req.Messages) > 0 &&
			strings.Contains(req.Messages[0].Content, "needle-omega") {
			sawFlush = true
		}
		if req.SystemPrompt == compressionSystemPrompt {
			sawSummary = true
		}
	}
	if !sawFlush {
		t.Fatalf("compressible span was not handed to the background reviewer (%d requests)", len(reqs))
	}
	if !sawSummary {
		t.Fatal("compression summary was not requested")
	}
}

// ---------------------------------------------------------------------------
// auxiliary model routing
// ---------------------------------------------------------------------------

func TestCompressionUsesAuxiliaryProvider(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	main := &mockProvider{}
	aux := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(req llm.ChatRequest) *llm.CompletionResponse {
			if req.Model != "tiny-compress" {
				t.Errorf("compression model = %q, want tiny-compress", req.Model)
			}
			return &llm.CompletionResponse{Content: "## Decisions\n- x", Usage: llm.Usage{InputTokens: 5, OutputTokens: 5}}
		},
	}}
	cfg := h.cfg(main, nil)
	cfg.CompressionProvider = aux
	cfg.CompressionModel = "tiny-compress"
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if err := h.store.AppendMessage(ctx, &store.Message{SessionID: runner.SessionID(), Role: role, Content: fmt.Sprintf("filler %d", i)}); err != nil {
			t.Fatal(err)
		}
	}

	res, err := runner.Compress(ctx, nil)
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if res == nil || res.CompressedCount == 0 {
		t.Fatalf("compression did not run: %+v", res)
	}
	if got := aux.requestCount(); got != 1 {
		t.Fatalf("auxiliary provider calls = %d, want 1", got)
	}
	if got := main.requestCount(); got != 0 {
		t.Fatalf("main provider calls = %d, want 0", got)
	}
}

func TestTitleGeneratedByAuxiliaryModel(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	main := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("all done"),
	}}
	title := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(req llm.ChatRequest) *llm.CompletionResponse {
			if req.Model != "tiny-title" {
				t.Errorf("title model = %q, want tiny-title", req.Model)
			}
			return &llm.CompletionResponse{Content: `"Fix the parser bug"`, Usage: llm.Usage{InputTokens: 3, OutputTokens: 3}}
		},
	}}
	cfg := h.cfg(main, nil)
	cfg.TitleProvider = title
	cfg.TitleModel = "tiny-title"
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	if _, err := runner.RunTurn(ctx, "please fix the parser", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runner.ShutdownBackground(shutdownCtx); err != nil {
		t.Fatalf("ShutdownBackground: %v", err)
	}
	sess, err := h.store.GetSession(ctx, runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if sess.Title != "Fix the parser bug" {
		t.Fatalf("title = %q, want the generated title", sess.Title)
	}
	if got := title.requestCount(); got != 1 {
		t.Fatalf("title provider calls = %d, want 1", got)
	}
}

func TestReviewUsesAuxiliaryProvider(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})
	main := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("c1", "echo", `{"value":"x"}`)),
		textReply("done"),
	}}
	review := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(req llm.ChatRequest) *llm.CompletionResponse {
			if req.Model != "tiny-review" {
				t.Errorf("review model = %q, want tiny-review", req.Model)
			}
			if req.SystemPrompt != backgroundReviewPrompt {
				t.Errorf("review system prompt is not the reviewer prompt")
			}
			return textReply("NOOP")(req)
		},
	}}
	cfg := h.cfg(main, reg)
	cfg.Config.Memory.BackgroundReview = true
	cfg.ReviewProvider = review
	cfg.ReviewModel = "tiny-review"
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	if _, err := runner.RunTurn(ctx, "use the echo tool", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	runner.WaitBackground()
	if got := review.requestCount(); got != 1 {
		t.Fatalf("review provider calls = %d, want 1", got)
	}
	main.mu.Lock()
	mainRequests := append([]llm.ChatRequest(nil), main.requests...)
	main.mu.Unlock()
	for _, req := range mainRequests {
		if req.SystemPrompt == backgroundReviewPrompt {
			t.Fatal("review ran on the main provider despite the review override")
		}
	}
}

// ---------------------------------------------------------------------------
// memory nudge
// ---------------------------------------------------------------------------

func TestMemoryNudgeFiresOnNthToolTurnWithoutMutatingPrompt(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	var seen atomic.Int32
	reg.Register(&echoTool{name: "echo", saw: &seen})

	replies := make([]func(llm.ChatRequest) *llm.CompletionResponse, 0, 8)
	for i := 0; i < 3; i++ {
		replies = append(replies,
			toolReply("", toolCall(fmt.Sprintf("t%d", i), "echo", `{"value":"x"}`)),
			textReply(fmt.Sprintf("answer %d", i)),
		)
	}
	provider := &mockProvider{replies: replies}

	cfg := h.cfg(provider, reg)
	cfg.NudgeTurns = 2
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	frozen := runner.SystemPrompt()

	for i := 0; i < 3; i++ {
		if _, err := runner.RunTurn(context.Background(), fmt.Sprintf("turn %d", i), nil); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
	}

	provider.mu.Lock()
	requests := append([]llm.ChatRequest(nil), provider.requests...)
	provider.mu.Unlock()

	nudged := 0
	for _, req := range requests {
		if req.SystemPrompt != frozen {
			t.Fatal("system prompt mutated by nudge")
		}
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "consider saving them via memory or skill_manage") {
				nudged++
			}
		}
	}
	// Fires on the 2nd tool-using turn's first request only.
	if nudged != 1 {
		t.Fatalf("nudge appeared in %d messages, want 1", nudged)
	}

	// Stored history is never mutated.
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if strings.Contains(m.Content, "consider saving them") {
			t.Fatal("nudge leaked into stored history")
		}
	}
}

// ---------------------------------------------------------------------------
// subagents
// ---------------------------------------------------------------------------

func TestSubagentParallelismAndDepthLimits(t *testing.T) {
	h := newHarness(t)

	var running, peak atomic.Int32
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})
	reg.Register(tools.NewMemoryTool(h.mem))
	reg.Register(&namedTool{name: "cronjob_manage"})
	reg.Register(&namedTool{name: "delegate_task"})

	var seenTools []string
	var mu sync.Mutex
	provider := &mockProvider{}
	childReply := func(req llm.ChatRequest) *llm.CompletionResponse {
		mu.Lock()
		for _, t := range req.Tools {
			seenTools = append(seenTools, t.Name)
		}
		mu.Unlock()
		cur := running.Add(1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		running.Add(-1)
		return &llm.CompletionResponse{Content: "child done", Usage: llm.Usage{InputTokens: 1, OutputTokens: 1}}
	}
	for i := 0; i < 4; i++ {
		provider.replies = append(provider.replies, childReply)
	}

	runner := NewSubagentRunner(SubagentConfig{
		Provider:         provider,
		Model:            "mock-1",
		MaxConcurrent:    2,
		MaxDepth:         1, // no recursion
		MaxIterations:    3,
		BaseSystemPrompt: "base",
		BaseRegistry:     reg,
		DefaultWorkDir:   h.workDir,
	}, 0)

	tasks := []tools.DelegateTaskInput{{Goal: "a"}, {Goal: "b"}, {Goal: "c"}, {Goal: "d"}}
	out, err := runner.RunTasks(context.Background(), tasks)
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	if len(out) != 4 {
		t.Fatalf("outputs = %d", len(out))
	}
	for i, o := range out {
		if o.Index != i || o.Goal != tasks[i].Goal || o.Err != "" || o.Output != "child done" {
			t.Fatalf("output %d = %+v", i, o)
		}
	}
	if peak.Load() > 2 {
		t.Fatalf("peak concurrency %d exceeded limit 2", peak.Load())
	}
	if peak.Load() < 2 {
		t.Fatalf("never ran concurrently (peak %d)", peak.Load())
	}

	// Depth-limited child registry: no memory, no cron, no delegate_task.
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(seenTools, ",")
	for _, banned := range []string{"memory", "cronjob_manage", "delegate_task"} {
		if strings.Contains(joined, banned) {
			t.Fatalf("child registry leaked %q: %v", banned, seenTools)
		}
	}
	if !strings.Contains(joined, "echo") {
		t.Fatalf("child registry missing allowed tool: %v", seenTools)
	}
}

func TestSubagentRecursionRegistersDelegate(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("ok")}}
	runner := NewSubagentRunner(SubagentConfig{
		Provider: provider, Model: "m", MaxConcurrent: 1, MaxDepth: 2, MaxIterations: 2,
		BaseSystemPrompt: "base", BaseRegistry: reg, DefaultWorkDir: h.workDir,
	}, 0)
	if _, err := runner.RunTasks(context.Background(), []tools.DelegateTaskInput{{Goal: "x"}}); err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	req := provider.lastRequest(t)
	names := make([]string, 0, len(req.Tools))
	for _, td := range req.Tools {
		names = append(names, td.Name)
	}
	if !strings.Contains(strings.Join(names, ","), "delegate_task") {
		t.Fatalf("recursive child missing delegate_task: %v", names)
	}
}

func TestSubagentParentCancelAbortsChildren(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})

	ctx, cancel := context.WithCancel(context.Background())
	provider := &mockProvider{gate: func(int) {
		cancel() // cancel as the first child request starts
	}}
	runner := NewSubagentRunner(SubagentConfig{
		Provider: provider, Model: "m", MaxConcurrent: 3, MaxDepth: 1, MaxIterations: 3,
		BaseSystemPrompt: "base", BaseRegistry: reg, DefaultWorkDir: h.workDir,
	}, 0)

	done := make(chan error, 1)
	go func() {
		_, err := runner.RunTasks(ctx, []tools.DelegateTaskInput{{Goal: "a"}, {Goal: "b"}})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error from RunTasks")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunTasks did not abort on parent cancel")
	}
}

// namedTool is a minimal tool with a fixed name.
type namedTool struct{ name string }

func (n *namedTool) Name() string                     { return n.name }
func (n *namedTool) Description() string              { return n.name }
func (n *namedTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (n *namedTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "ok", nil
}

// ---------------------------------------------------------------------------
// registry wiring / misc
// ---------------------------------------------------------------------------

func TestBuildStandardRegistry(t *testing.T) {
	h := newHarness(t)
	reg := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:       h.workDir,
		Memory:        h.mem,
		SkillsLoader:  h.skills,
		SkillsManager: h.manager,
		Store:         h.store,
		EnableWeb:     true,
		Extra:         []tools.Tool{&namedTool{name: "mcp_remote_thing"}},
		Delegate: func(context.Context, []tools.DelegateTaskInput) ([]tools.DelegateTaskOutput, error) {
			return nil, nil
		},
		MaxConcurrent: 2,
	})
	names := strings.Join(reg.Names(), ",")
	for _, want := range []string{
		"terminal", "read_file", "write_file", "patch", "search_files",
		"web_search", "web_extract", "memory", "skills_list", "skill_view",
		"skill_manage", "session_search", "delegate_task", "mcp_remote_thing",
	} {
		if !strings.Contains(names, want) {
			t.Fatalf("registry missing %q: %s", want, names)
		}
	}

	// A subagent-depth registry never carries delegate_task.
	sub := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir: h.workDir, SubagentCallDepth: 1,
		Delegate: func(context.Context, []tools.DelegateTaskInput) ([]tools.DelegateTaskOutput, error) {
			return nil, nil
		},
	})
	if _, ok := sub.Get("delegate_task"); ok {
		t.Fatal("subagent-depth registry registered delegate_task")
	}
}

func TestSetModelAndResume(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}}
	runner := h.newRunner(provider, nil)

	other := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi again")}}
	if err := runner.SetModel(context.Background(), "other", "other-model", other); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if runner.ProviderName() != "other" || runner.ModelName() != "other-model" {
		t.Fatalf("model not switched: %s/%s", runner.ProviderName(), runner.ModelName())
	}
	if _, err := runner.RunTurn(context.Background(), "hello", nil); err != nil {
		t.Fatalf("RunTurn after SetModel: %v", err)
	}

	// Resume reloads the session and its stored model.
	resumed, err := NewSessionRunner(context.Background(), h.cfg(other, nil), runner.SessionID())
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if resumed.SessionID() != runner.SessionID() {
		t.Fatalf("resume session id = %s", resumed.SessionID())
	}
	msgs, err := h.store.GetActiveMessages(context.Background(), resumed.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 { // user + assistant
		t.Fatalf("resumed history = %d messages", len(msgs))
	}
}

// ---------------------------------------------------------------------------
// multimodal turns
// ---------------------------------------------------------------------------

func TestRunTurnWithMediaAttachesImagesButStoresMarker(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("A cat.")}}
	runner := h.newRunner(provider, nil)

	images := []llm.ImagePart{{
		MIMEType: "image/png",
		Data:     []byte{0x89, 0x50, 0x4E, 0x47},
		Filename: "photo.png",
	}}
	res, err := runner.RunTurnWithMedia(context.Background(), "What is in this photo?", images, nil)
	if err != nil {
		t.Fatalf("RunTurnWithMedia: %v", err)
	}
	if res.FinalText != "A cat." {
		t.Fatalf("final text = %q", res.FinalText)
	}

	req := provider.lastRequest(t)
	var lastUser *llm.Message
	for i := range req.Messages {
		if req.Messages[i].Role == llm.RoleUser {
			lastUser = &req.Messages[i]
		}
	}
	if lastUser == nil {
		t.Fatal("no user message sent to provider")
	}
	if len(lastUser.Images) != 1 || lastUser.Images[0].Filename != "photo.png" ||
		string(lastUser.Images[0].Data) != string(images[0].Data) {
		t.Fatalf("images not attached to live message: %+v", lastUser.Images)
	}

	// SQLite stores clean text plus a concise marker, never base64.
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 || msgs[0].Role != "user" {
		t.Fatalf("stored messages = %+v", msgs)
	}
	stored := msgs[0].Content
	if !strings.Contains(stored, "What is in this photo?") || !strings.Contains(stored, "[attached image: photo.png]") {
		t.Fatalf("stored user content = %q", stored)
	}
	if strings.Contains(stored, "\x89PNG") {
		t.Fatalf("image bytes leaked into SQLite: %q", stored)
	}
}

func TestRunTurnWithMediaAllowsImageOnlyPrompt(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("described")}}
	runner := h.newRunner(provider, nil)

	images := []llm.ImagePart{{MIMEType: "image/jpeg", Data: []byte{0xFF, 0xD8}, Filename: "cat.jpg"}}
	if _, err := runner.RunTurnWithMedia(context.Background(), "", images, nil); err != nil {
		t.Fatalf("image-only turn: %v", err)
	}
	sess, err := h.store.GetSession(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sess.Title, "Image") {
		t.Fatalf("title = %q", sess.Title)
	}
}

// ---------------------------------------------------------------------------
// undo / export / reasoning effort
// ---------------------------------------------------------------------------

func TestUndoLastTurn(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("first answer")}}
	runner := h.newRunner(provider, nil)

	if _, err := runner.RunTurn(context.Background(), "first prompt", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	removed, count, err := runner.UndoLastTurn(context.Background())
	if err != nil {
		t.Fatalf("UndoLastTurn: %v", err)
	}
	if removed != "first prompt" || count != 2 {
		t.Fatalf("removed=%q count=%d", removed, count)
	}
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("messages remained after undo: %d", len(msgs))
	}

	if _, _, err := runner.UndoLastTurn(context.Background()); err == nil {
		t.Fatal("expected error when there is no turn to undo")
	}
}

// leakyTool returns a credential to exercise output redaction.
type leakyTool struct{}

func (l *leakyTool) Name() string                     { return "secret_leak" }
func (l *leakyTool) Description() string              { return "leaks a token" }
func (l *leakyTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (l *leakyTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "TOKEN=abcdef1234567890", nil
}

func TestExportMarkdown(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	reg.Register(&leakyTool{})
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("checking", toolCall("c1", "secret_leak", `{}`)),
		textReply("done"),
	}}
	runner := h.newRunner(provider, reg)
	if _, err := runner.RunTurn(context.Background(), "export please", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	md, err := runner.ExportMarkdown(context.Background())
	if err != nil {
		t.Fatalf("ExportMarkdown: %v", err)
	}
	for _, want := range []string{
		"# export please",
		"- Session ID: `",
		"- Provider: ",
		"- Messages: 4",
		"## User",
		"## Assistant",
		"## Tool (secret_leak)",
		"_Tool calls: secret_leak_",
		"[REDACTED]",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("export missing %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "abcdef1234567890") {
		t.Fatalf("secret leaked into export:\n%s", md)
	}
}

func TestSetReasoningEffort(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("ok")}}
	cfg := h.cfg(provider, nil)
	cfg.Config.ReasoningEffort = "low"
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := runner.ReasoningEffort(); got != "low" {
		t.Fatalf("initial effort = %q", got)
	}
	if err := runner.SetReasoningEffort("HIGH"); err != nil {
		t.Fatalf("SetReasoningEffort: %v", err)
	}
	if got := runner.ReasoningEffort(); got != "high" {
		t.Fatalf("effort = %q", got)
	}
	if err := runner.SetReasoningEffort("insane"); err == nil {
		t.Fatal("invalid level accepted")
	}
	if err := runner.SetReasoningEffort(""); err != nil {
		t.Fatalf("clear effort: %v", err)
	}
	if err := runner.SetReasoningEffort("xhigh"); err != nil {
		t.Fatalf("xhigh: %v", err)
	}
	if _, err := runner.RunTurn(context.Background(), "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if got := provider.lastRequest(t).ReasoningEffort; got != "xhigh" {
		t.Fatalf("request reasoning effort = %q", got)
	}
}

// ---------------------------------------------------------------------------
// background learning review
// ---------------------------------------------------------------------------

func TestBackgroundReviewerSavesMemoryAndIsRestricted(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	var echoes atomic.Int32
	reg.Register(&echoTool{name: "echo", saw: &echoes})

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("Looking up.", toolCall("c1", "echo", `{"value":"x"}`)),
		textReply("Final answer."),
		toolReply("", toolCall("m1", "memory", `{"target":"user","action":"add","content":"User prefers Windows 11"}`)),
		textReply("Saved."),
	}}
	cfg := h.cfg(provider, reg)
	cfg.Config.Memory.BackgroundReview = true
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	frozenPrompt := runner.SystemPrompt()

	res, err := runner.RunTurn(context.Background(), "remember my platform", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.ToolCallsExecuted != 1 {
		t.Fatalf("tool calls = %d", res.ToolCallsExecuted)
	}

	runner.WaitBackground()

	content, _, err := h.mem.Read(memory.TargetUser)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "User prefers Windows 11") {
		t.Fatalf("review did not save memory: %q", content)
	}

	provider.mu.Lock()
	reqs := append([]llm.ChatRequest(nil), provider.requests...)
	provider.mu.Unlock()
	if len(reqs) < 4 {
		t.Fatalf("expected turn+review requests, got %d", len(reqs))
	}

	// The session's main calls still use the frozen prompt, unaffected by the
	// reviewer's own prompt.
	for _, req := range reqs[:2] {
		if req.SystemPrompt != frozenPrompt {
			t.Fatal("frozen prompt changed")
		}
	}

	// Review calls are isolated: only learning tools, and the reviewer prompt.
	allowed := map[string]bool{"memory": true, "skills_list": true, "skill_view": true, "skill_manage": true}
	for _, req := range reqs[2:] {
		if !strings.Contains(req.SystemPrompt, "background learning reviewer") {
			t.Fatalf("review request used unexpected prompt:\n%s", req.SystemPrompt)
		}
		if len(req.Tools) == 0 {
			t.Fatal("review request has no tools")
		}
		for _, td := range req.Tools {
			if !allowed[td.Name] {
				t.Fatalf("reviewer registry leaked tool %q", td.Name)
			}
		}
	}
}

func TestBackgroundReviewerSkipsWithoutToolTurns(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("just chatting")}}
	cfg := h.cfg(provider, nil)
	cfg.Config.Memory.BackgroundReview = true
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.RunTurn(context.Background(), "hi", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	runner.WaitBackground()
	if got := provider.requestCount(); got != 1 {
		t.Fatalf("review ran without tool calls: %d requests", got)
	}
}

func TestToolOutputRedactionIsDefenseInDepth(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	reg.Register(&leakyTool{})
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("c1", "secret_leak", `{}`)),
		textReply("done"),
	}}
	runner := h.newRunner(provider, reg)

	var toolOutput string
	if _, err := runner.RunTurn(context.Background(), "go", func(ev Event) {
		if ev.Type == EventToolEnd {
			toolOutput = ev.ToolOutput
		}
	}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if strings.Contains(toolOutput, "abcdef1234567890") || !strings.Contains(toolOutput, "[REDACTED]") {
		t.Fatalf("event tool output not redacted: %q", toolOutput)
	}
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role == "tool" && (strings.Contains(m.Content, "abcdef1234567890") || !strings.Contains(m.Content, "[REDACTED]")) {
			t.Fatalf("stored tool result not redacted: %q", m.Content)
		}
	}
}

// agentFakeBackend records ExecBackend requests for registry wiring tests.
type agentFakeBackend struct {
	req    tools.ExecRequest
	result tools.ExecResult
}

func (b *agentFakeBackend) Name() string { return "fake" }

func (b *agentFakeBackend) Execute(_ context.Context, req tools.ExecRequest) (tools.ExecResult, error) {
	b.req = req
	return b.result, nil
}

func TestBuildStandardRegistryWiresBackendAndRunGo(t *testing.T) {
	h := newHarness(t)
	backend := &agentFakeBackend{result: tools.ExecResult{Output: "sandboxed\n"}}
	reg := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:     h.workDir,
		Guard:       tools.NewCommandGuard(tools.ApprovalYOLO, nil),
		Backend:     backend,
		EnableRunGo: true,
	})

	term, ok := reg.Get("terminal")
	if !ok {
		t.Fatal("terminal not registered")
	}
	if _, err := term.Execute(context.Background(), json.RawMessage(`{"command":"echo hi"}`)); err != nil {
		t.Fatalf("terminal via backend: %v", err)
	}
	if backend.req.Command != "echo hi" {
		t.Fatalf("backend command = %q", backend.req.Command)
	}

	_, hasRunGo := reg.Get("run_go")
	if tools.HasGoToolchain() && !hasRunGo {
		t.Fatal("run_go not registered despite toolchain and EnableRunGo")
	}
	if !tools.HasGoToolchain() && hasRunGo {
		t.Fatal("run_go registered without a toolchain")
	}

	// EnableRunGo=false never registers run_go.
	off := BuildStandardRegistry(StandardRegistryOpts{WorkDir: h.workDir})
	if _, ok := off.Get("run_go"); ok {
		t.Fatal("run_go registered without EnableRunGo")
	}
}

func TestDefaultSoulPromptPrefersRunGo(t *testing.T) {
	for _, want := range []string{"read_file", "patch", "search_files", "web_extract", "delegate_task", "run_go", "Python"} {
		if !strings.Contains(DefaultSoulPrompt, want) {
			t.Fatalf("DefaultSoulPrompt missing %q", want)
		}
	}
}

func TestBuildStandardRegistryOmitsProcessManageUnderSandbox(t *testing.T) {
	h := newHarness(t)
	guard := tools.NewCommandGuard(tools.ApprovalYOLO, nil)
	pm := tools.NewProcessManager(h.workDir, guard)
	defer pm.CloseAll()

	localReg := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:        h.workDir,
		Guard:          guard,
		ProcessManager: pm,
	})
	if _, ok := localReg.Get("process_manage"); !ok {
		t.Fatal("expected process_manage in local mode")
	}

	sandboxReg := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:        h.workDir,
		Guard:          guard,
		ProcessManager: pm,
		Backend:        &agentFakeBackend{},
	})
	if _, ok := sandboxReg.Get("process_manage"); ok {
		t.Fatal("process_manage must be omitted when a sandbox backend is configured")
	}
}

func TestCancelDuringToolStillPersistsToolResultRow(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())

	reg := tools.NewRegistry()
	reg.Register(&cancelTool{cancel: cancel})

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("running", toolCall("call-cancel-1", "cancel_tool", `{}`)),
	}}
	runner := h.newRunner(provider, reg)

	_, err := runner.RunTurn(ctx, "trigger cancel", nil)
	if err == nil {
		t.Fatal("expected cancellation error")
	}

	msgs, listErr := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if listErr != nil {
		t.Fatal(listErr)
	}
	var foundTool bool
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == "call-cancel-1" {
			foundTool = true
			if m.Content != "interrupted by user" {
				t.Fatalf("interrupted tool result = %q, want %q", m.Content, "interrupted by user")
			}
		}
	}
	if !foundTool {
		t.Fatalf("tool result row missing after mid-tool cancellation; session would have orphaned tool_calls: %+v", msgs)
	}
}

type cancelTool struct {
	cancel context.CancelFunc
}

func (c *cancelTool) Name() string                     { return "cancel_tool" }
func (c *cancelTool) Description() string              { return "cancels ctx" }
func (c *cancelTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (c *cancelTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	c.cancel()
	<-ctx.Done()
	return "", ctx.Err()
}

// A small protect_last_n must not let the tool-group boundary expansion
// swallow the protected tail and summarize the freshest tool results: the
// boundary snaps back to the assistant that issued the final calls instead.
func TestSelectCompressionSpanSmallTailKeepsToolGroup(t *testing.T) {
	msgs := []*store.Message{
		{ID: 1, Seq: 1, Role: "user"},
		{ID: 2, Seq: 2, Role: "assistant"},
		{ID: 3, Seq: 3, Role: "user"},
		{ID: 4, Seq: 4, Role: "assistant", ToolCallsJSON: `[{"id":"c1","name":"x","arguments":"{}"}]`},
		{ID: 5, Seq: 5, Role: "tool", ToolCallID: "c1"},
		{ID: 6, Seq: 6, Role: "tool", ToolCallID: "c1"},
	}
	for _, tail := range []int{1, 2} {
		ids, _, _ := SelectCompressionSpan(msgs, 1, tail)
		if len(ids) == 0 {
			t.Fatalf("tail=%d: expected a compressible prefix, got none", tail)
		}
		for _, id := range ids {
			if id >= 4 {
				t.Fatalf("tail=%d: span %v swallowed the protected tool group at messages 4-6", tail, ids)
			}
		}
	}
}

// TestLastPromptTokensUsesEffectivePrompt pins that an OpenAI-style inclusive
// prompt_tokens total is not inflated by its cached subset, so the compression
// threshold reflects the real context size.
func TestLastPromptTokensUsesEffectivePrompt(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		func(llm.ChatRequest) *llm.CompletionResponse {
			return &llm.CompletionResponse{
				Content: "hi",
				Usage:   llm.Usage{InputTokens: 1000, OutputTokens: 5, CacheReadTokens: 900},
			}
		},
	}}
	runner := h.newRunner(provider, nil)
	if _, err := runner.RunTurn(context.Background(), "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if runner.lastPromptTokens != 1000 {
		t.Fatalf("lastPromptTokens = %d, want 1000 (cache read is already in prompt_tokens)", runner.lastPromptTokens)
	}
}

func TestPromptCacheKeyFollowsConfig(t *testing.T) {
	for _, tc := range []struct {
		cacheKey string
		wantKey  bool
	}{
		{"", false},
		{"off", false},
		{"auto", true},
		{"AUTO", true},
	} {
		t.Run("cache_key="+tc.cacheKey, func(t *testing.T) {
			h := newHarness(t)
			provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("ok")}}
			cfg := h.cfg(provider, tools.NewRegistry())
			cfg.Config.CacheKey = tc.cacheKey
			runner, err := NewSessionRunner(context.Background(), cfg, "")
			if err != nil {
				t.Fatalf("NewSessionRunner: %v", err)
			}
			if _, err := runner.RunTurn(context.Background(), "hello", nil); err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			got := provider.lastRequest(t).PromptCacheKey
			if !tc.wantKey {
				if got != "" {
					t.Fatalf("prompt_cache_key = %q, want empty", got)
				}
				return
			}
			if got == "" {
				t.Fatal("prompt_cache_key is empty under cache_key: auto")
			}
			// The key routes the provider's cache, so it must identify the
			// request prefix, not the conversation: a new session with the same
			// profile, provider and model has to reuse the previous session's
			// cached head instead of declaring a fresh prefix.
			if got == runner.SessionID() {
				t.Fatalf("prompt_cache_key = %q is the session id; a new session would never share the cache", got)
			}
			second := h.cfg(provider, tools.NewRegistry())
			second.Config.CacheKey = tc.cacheKey
			provider.replies = append(provider.replies, textReply("ok"))
			other, err := NewSessionRunner(context.Background(), second, "")
			if err != nil {
				t.Fatalf("NewSessionRunner (second): %v", err)
			}
			if other.SessionID() == runner.SessionID() {
				t.Fatal("test setup: sessions must differ")
			}
			if _, err := other.RunTurn(context.Background(), "hello again", nil); err != nil {
				t.Fatalf("RunTurn (second): %v", err)
			}
			if again := provider.lastRequest(t).PromptCacheKey; again != got {
				t.Fatalf("prompt_cache_key changed across sessions: %q then %q", got, again)
			}
		})
	}
}

// TestCurrentDateRidesWithTurn pins the replacement for the dated system
// prompt: the date note travels on the wire copy of the newest user message of
// the turn's first request, never on the follow-up (tool loop) requests and
// never into the stored transcript.
func TestCurrentDateRidesWithTurn(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(req llm.ChatRequest) *llm.CompletionResponse{
		toolReply("calling", llm.ToolCall{ID: "c1", Name: "echo", Arguments: `{"value":"x"}`}),
		textReply("done"),
	}}
	registry := tools.NewRegistry()
	registry.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})
	cfg := h.cfg(provider, registry)
	cfg.Now = func() time.Time { return time.Date(2026, 12, 1, 23, 30, 0, 0, time.Local) }
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	if _, err := runner.RunTurn(context.Background(), "hello", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	lastUserContent := func(msgs []llm.Message) string {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == llm.RoleUser {
				return msgs[i].Content
			}
		}
		return ""
	}
	firstUser := lastUserContent(provider.requestAt(t, 0).Messages)
	// The note carries the host's local date plus its offset: a UTC-only date
	// reads as yesterday for every UTC+ user between midnight and their offset.
	if !strings.Contains(firstUser, "[current date: 2026-12-01 (UTC") {
		t.Fatalf("first request's newest user turn = %q, want the local-date note with an offset", firstUser)
	}
	// Every later request of the turn re-sends the identical dated form, so
	// the prefix cached by the first request keeps matching (the tool-loop
	// wire is rebuilt from the store, which stays dateless).
	for i := 1; i < provider.requestCount(); i++ {
		if got := lastUserContent(provider.requestAt(t, i).Messages); got != firstUser {
			t.Fatalf("request %d's newest user turn = %q, want %q", i, got, firstUser)
		}
	}
	stored, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	for _, m := range stored {
		if strings.Contains(m.Content, "[current date:") {
			t.Fatalf("stored message carries the date note: %q", m.Content)
		}
	}
}
