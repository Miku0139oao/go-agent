package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

func TestExpertCalibrateModel(t *testing.T) {
	cases := []struct {
		provider string
		main     string
		want     string
	}{
		{llm.KindAnthropic, "claude-sonnet-4-5", "claude-haiku-4-5"},
		{"claude", "claude-sonnet-4-5", "claude-haiku-4-5"},
		{llm.KindOpenAI, "gpt-4o", "gpt-4.1-nano"},
		{llm.KindOpenAIResponses, "gpt-4o", "gpt-4.1-nano"},
		{llm.KindGemini, "gemini-3-pro", "gemini-3-flash"},
		{llm.KindAntigravity, "gemini-3-pro", "gemini-3-flash"},
		// Unknown wire formats keep the configured main model: a cheap model
		// id from another vendor would not be routable there.
		{llm.KindOpenRouter, "anthropic/claude-sonnet-4", "anthropic/claude-sonnet-4"},
		{llm.KindOllama, "llama3", "llama3"},
		{llm.KindCustom, "  custom-model  ", "custom-model"},
		{"", "", ""},
	}
	for _, tc := range cases {
		if got := expertCalibrateModel(tc.provider, tc.main); got != tc.want {
			t.Fatalf("expertCalibrateModel(%q, %q) = %q, want %q", tc.provider, tc.main, got, tc.want)
		}
	}
}

func TestResolveExpertCalibrateModel(t *testing.T) {
	getenv := func(v string) func(string) string {
		return func(string) string { return v }
	}
	if got := resolveExpertCalibrateModel(getenv("  custom-cheap  "), llm.KindAnthropic, "claude-sonnet-4-5"); got != "custom-cheap" {
		t.Fatalf("override = %q, want custom-cheap", got)
	}
	if got := resolveExpertCalibrateModel(getenv(""), llm.KindAnthropic, "claude-sonnet-4-5"); got != "claude-haiku-4-5" {
		t.Fatalf("default = %q, want claude-haiku-4-5", got)
	}
}

func TestExpertCalibrateChatRequest(t *testing.T) {
	req := expertCalibrateChatRequest("some-model", "sys", "user")
	if req.Model != "some-model" || req.SystemPrompt != "sys" {
		t.Fatalf("request = %+v", req)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != llm.RoleUser || req.Messages[0].Content != "user" {
		t.Fatalf("messages = %+v", req.Messages)
	}
	if req.MaxTokens != 8192 {
		t.Fatalf("MaxTokens = %d, want 8192", req.MaxTokens)
	}
	if req.Temperature == nil || *req.Temperature != 0.2 {
		t.Fatalf("Temperature = %v, want 0.2", req.Temperature)
	}
	if req.CacheTTL != "" {
		t.Fatalf("CacheTTL = %q, want provider default (multi-round loop reuses the prefix)", req.CacheTTL)
	}
	if len(req.Tools) != 0 || req.ReasoningEffort != "off" {
		t.Fatalf("request must carry no tools and reasoning effort off: %+v", req)
	}
}

func TestExpertCalibrateLLMNilWithoutProvider(t *testing.T) {
	rt := &Runtime{
		Cfg: &config.Config{Provider: llm.KindAnthropic, Model: "claude-sonnet-4-5"},
		Env: config.NewEnvResolverWithProc(nil, func(string) (string, bool) { return "", false }),
	}
	if fn := expertCalibrateLLM(rt); fn != nil {
		t.Fatal("expertCalibrateLLM must return nil when the runtime has no provider")
	}
}

// fakeCalibrateProvider is a minimal llm.Provider for exercising the adapter
// without a network: it answers with one text delta, one usage event, done.
type fakeCalibrateProvider struct {
	mu      sync.Mutex
	calls   int
	reqs    []llm.ChatRequest
	content string
	usage   llm.Usage
}

func (f *fakeCalibrateProvider) Name() string { return "fake" }

func (f *fakeCalibrateProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	f.mu.Lock()
	f.calls++
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	ch := make(chan llm.StreamEvent, 3)
	ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: f.content}
	usage := f.usage
	ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: &usage}
	ch <- llm.StreamEvent{Type: llm.EventDone}
	close(ch)
	return ch, nil
}

func (f *fakeCalibrateProvider) snapshot() (calls int, reqs []llm.ChatRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, append([]llm.ChatRequest(nil), f.reqs...)
}

func calibrateTestRuntime(t *testing.T, p llm.Provider) *Runtime {
	t.Helper()
	return &Runtime{
		Cfg:      &config.Config{Provider: "fake-provider", Model: "main-model"},
		Env:      config.NewEnvResolverWithProc(nil, func(string) (string, bool) { return "", false }),
		Provider: p,
	}
}

// TestExpertCalibrateLLMReportsServedModel pins that the model id returned to
// the caller is the one that actually answered, not the requested one.
func TestExpertCalibrateLLMReportsServedModel(t *testing.T) {
	fp := &fakeCalibrateProvider{
		content: `{"summary":"ok","suggestions":[]}`,
		usage:   llm.Usage{InputTokens: 100, OutputTokens: 50, Provider: "fallback-provider", Model: "fallback-model"},
	}
	rt := calibrateTestRuntime(t, fp)

	fn := expertCalibrateLLM(rt)
	if fn == nil {
		t.Fatal("expertCalibrateLLM returned nil with a provider configured")
	}
	content, model, _, err := fn(context.Background(), "sys", "user")
	if err != nil {
		t.Fatalf("calibrate: %v", err)
	}
	if content != fp.content {
		t.Fatalf("content = %q", content)
	}
	if model != "fallback-model" {
		t.Fatalf("model = %q, want the served fallback-model", model)
	}
	calls, reqs := fp.snapshot()
	if calls != 1 || len(reqs) != 1 {
		t.Fatalf("provider calls = %d", calls)
	}
	if reqs[0].Model != "main-model" || reqs[0].MaxTokens != 8192 || reqs[0].CacheTTL != "" || reqs[0].ReasoningEffort != "off" {
		t.Fatalf("provider request = %+v", reqs[0])
	}
	if reqs[0].PromptCacheKey == "" {
		t.Fatal("calibration request must carry a stable prompt_cache_key so relay routing sticks to one cache")
	}
}

// TestExpertCalibrateCacheKey pins the routing key: a short opaque token that
// depends on the model (and provider/profile) but never on the article, so
// every round of one calibration and repeated calibrations stick to the same
// cache and reuse the shared system-prompt + tool-defs prefix.
func TestExpertCalibrateCacheKey(t *testing.T) {
	rt := calibrateTestRuntime(t, &fakeCalibrateProvider{})
	rt.Paths.Home = "/home/demo/profiles/sample"
	got := expertCalibrateCacheKey(rt, "openai", "deepseek-v4.1-flash-cc")
	again := expertCalibrateCacheKey(rt, "openai", "deepseek-v4.1-flash-cc")
	if len(got) != 16 || got != again {
		t.Fatalf("key = %q / %q, want stable 16-hex-char key", got, again)
	}
	if other := expertCalibrateCacheKey(rt, "openai", "other-model"); other == got {
		t.Fatalf("key must change with the model: %q", other)
	}
	if strings.Contains(got, "sample") || got == "expert-calibrate" {
		t.Fatalf("key leaked raw input: %q", got)
	}
}

// TestExpertCalibrateLLMRespectsSpendBudget pins that calibrations observe the
// profile's spend cap in pause mode, and that warn mode still proceeds.
func TestExpertCalibrateLLMRespectsSpendBudget(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.RecordUsage(context.Background(), store.UsageEntry{
		Profile: "test", Source: "test", Provider: "fake", Model: "m", EstimatedUSD: 5,
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	fp := &fakeCalibrateProvider{content: `{"summary":"ok","suggestions":[]}`}
	rt := calibrateTestRuntime(t, fp)
	rt.Store = st
	rt.Cfg.Budget = config.BudgetConfig{DailyUSDLimit: 1, OnExceed: config.BudgetPause}

	fn := expertCalibrateLLM(rt)
	if _, _, _, err := fn(context.Background(), "sys", "user"); !errors.Is(err, agent.ErrBudgetExceeded) {
		t.Fatalf("err = %v, want ErrBudgetExceeded", err)
	}
	if calls, _ := fp.snapshot(); calls != 0 {
		t.Fatalf("provider called %d times despite the paused budget", calls)
	}

	rt.Cfg.Budget.OnExceed = config.BudgetWarn
	if _, _, _, err := fn(context.Background(), "sys", "user"); err != nil {
		t.Fatalf("warn mode must still run: %v", err)
	}
	if calls, _ := fp.snapshot(); calls != 1 {
		t.Fatalf("provider calls = %d, want 1 in warn mode", calls)
	}
}

// fakeCalibrateTool is a scripted read-only lookup tool for the calibration
// tool loop tests. It is safe for the loop's parallel tool execution: calls
// are recorded under a mutex and onExec (when set) runs outside it.
type fakeCalibrateTool struct {
	name     string
	readOnly bool
	out      string
	err      error
	onExec   func(ctx context.Context, args json.RawMessage)
	mu       sync.Mutex
	calls    []string
}

func (f *fakeCalibrateTool) Name() string        { return f.name }
func (f *fakeCalibrateTool) Description() string { return "lookup " + f.name }
func (f *fakeCalibrateTool) ParametersSchema() map[string]any {
	return map[string]any{"type": "object"}
}
func (f *fakeCalibrateTool) IsReadOnly() bool { return f.readOnly }
func (f *fakeCalibrateTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, string(args))
	f.mu.Unlock()
	if f.onExec != nil {
		f.onExec(ctx, args)
	}
	return f.out, f.err
}
func (f *fakeCalibrateTool) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func TestSelectCalibrateTools(t *testing.T) {
	all := []tools.Tool{
		&fakeCalibrateTool{name: "mcp_shop_tos_get_card", readOnly: true},
		&fakeCalibrateTool{name: "mcp_shop_tos_enemy_skills", readOnly: true},
		&fakeCalibrateTool{name: "mcp_shop_tos_render_image", readOnly: true}, // allow-listed? no
		&fakeCalibrateTool{name: "mcp_shop_tos_get_card_mutating", readOnly: false},
		&fakeCalibrateTool{name: "mcp_shop_tos_search", readOnly: false}, // unannotated counts as mutating
	}
	got := selectCalibrateTools(all, nil)
	if len(got) != 2 || got[0].Name() != "mcp_shop_tos_enemy_skills" || got[1].Name() != "mcp_shop_tos_get_card" {
		t.Fatalf("selected = %v", toolNames(got))
	}
	// tools.enabled narrows the set further when configured.
	got = selectCalibrateTools(all, []string{"mcp_shop_tos_get_card", "mcp_shop_tos_render_image"})
	if len(got) != 1 || got[0].Name() != "mcp_shop_tos_get_card" {
		t.Fatalf("enabled-filtered = %v", toolNames(got))
	}
}

func toolNames(ts []tools.Tool) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Name())
	}
	return out
}

// scriptedCalibrateProvider answers each Stream call with the next step in its
// script: optional text, tool calls, usage and an optional error.
type scriptedCalibrateProvider struct {
	mu    sync.Mutex
	steps []calibrateStep
	reqs  []llm.ChatRequest
}

type calibrateStep struct {
	content   string
	thinking  string
	toolCalls []llm.ToolCall
	usage     llm.Usage
	err       error
}

func (s *scriptedCalibrateProvider) Name() string { return "fake" }

func (s *scriptedCalibrateProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	s.mu.Lock()
	idx := len(s.reqs)
	s.reqs = append(s.reqs, req)
	s.mu.Unlock()
	if idx >= len(s.steps) {
		return nil, errors.New("script exhausted")
	}
	step := s.steps[idx]
	if step.err != nil {
		return nil, step.err
	}
	ch := make(chan llm.StreamEvent, 4+len(step.toolCalls))
	if step.thinking != "" {
		ch <- llm.StreamEvent{Type: llm.EventThinkingDelta, Text: step.thinking}
	}
	if step.content != "" {
		ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: step.content}
	}
	for i := range step.toolCalls {
		tc := step.toolCalls[i]
		ch <- llm.StreamEvent{Type: llm.EventToolCallDone, ToolCall: &tc}
	}
	usage := step.usage
	ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: &usage}
	ch <- llm.StreamEvent{Type: llm.EventDone}
	close(ch)
	return ch, nil
}

// TestExpertCalibrateLoopRunsLookupTools pins the tool-using calibration
// loop: the model's tool call reaches the allow-listed lookup tool, the result
// is fed back as a tool message, the next round answers, usage is summed and
// tools not on the list are never executed.
func TestExpertCalibrateLoopRunsLookupTools(t *testing.T) {
	cardTool := &fakeCalibrateTool{name: "mcp_shop_tos_get_card", readOnly: true, out: "司波深雪：主動技…"}
	imgTool := &fakeCalibrateTool{name: "mcp_shop_tos_render_image", readOnly: true, out: "nope"}
	sp := &scriptedCalibrateProvider{steps: []calibrateStep{
		{
			thinking:  "先查卡片",
			toolCalls: []llm.ToolCall{{ID: "c1", Name: "mcp_shop_tos_get_card", Arguments: `{"query":"司波深雪"}`}},
			usage:     llm.Usage{InputTokens: 100, OutputTokens: 20},
		},
		{
			content: `{"summary":"ok","suggestions":[]}`,
			usage:   llm.Usage{InputTokens: 150, OutputTokens: 30},
		},
	}}
	rt := calibrateTestRuntime(t, sp)
	base := expertCalibrateChatRequest("m", "sys", "user")
	base.Tools = []llm.ToolDef{{Name: cardTool.Name()}, {Name: imgTool.Name()}}
	byName := map[string]tools.Tool{cardTool.Name(): cardTool, imgTool.Name(): imgTool}

	content, model, usage, err := runExpertCalibrateLoop(context.Background(), rt, sp, "m", base, byName)
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	if content != `{"summary":"ok","suggestions":[]}` || model != "m" {
		t.Fatalf("content = %q, model = %q", content, model)
	}
	if usage.InputTokens != 250 || usage.OutputTokens != 50 {
		t.Fatalf("usage = %+v, want summed 250/50", usage)
	}
	if calls := cardTool.callList(); len(calls) != 1 || calls[0] != `{"query":"司波深雪"}` {
		t.Fatalf("cardTool calls = %v", calls)
	}
	if calls := imgTool.callList(); len(calls) != 0 {
		t.Fatalf("tool outside the request's defs was called: %v", calls)
	}
	if len(sp.reqs) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(sp.reqs))
	}
	if len(sp.reqs[0].Tools) != 2 || len(sp.reqs[1].Tools) != 2 {
		t.Fatalf("tools must stay attached across tool rounds: %+v / %+v", sp.reqs[0].Tools, sp.reqs[1].Tools)
	}
	msgs := sp.reqs[1].Messages
	if len(msgs) != 3 {
		t.Fatalf("second request messages = %d, want 3: %+v", len(msgs), msgs)
	}
	if msgs[1].Role != llm.RoleAssistant || len(msgs[1].ToolCalls) != 1 || msgs[1].ToolCalls[0].ID != "c1" || msgs[1].Reasoning != "先查卡片" {
		t.Fatalf("assistant tool-call message = %+v", msgs[1])
	}
	if msgs[2].Role != llm.RoleTool || msgs[2].ToolCallID != "c1" || msgs[2].ToolName != "mcp_shop_tos_get_card" || msgs[2].Content != "司波深雪：主動技…" {
		t.Fatalf("tool result message = %+v", msgs[2])
	}
}

// TestExpertCalibrateLoopFallsBackWithoutTools pins that a relay rejecting the
// tools field (HTTP 400) triggers one plain no-tool retry instead of a failed
// calibration, and that a model still calling tools after the final round is
// an error rather than a bogus answer.
func TestExpertCalibrateLoopFallsBackWithoutTools(t *testing.T) {
	tool := &fakeCalibrateTool{name: "mcp_shop_tos_get_card", readOnly: true, out: "x"}
	sp := &scriptedCalibrateProvider{steps: []calibrateStep{
		{err: &llm.HTTPStatusError{StatusCode: 400, Status: "400 Bad Request"}},
		{content: `{"summary":"ok","suggestions":[]}`, usage: llm.Usage{InputTokens: 10, OutputTokens: 5}},
	}}
	rt := calibrateTestRuntime(t, sp)
	base := expertCalibrateChatRequest("m", "sys", "user")
	base.Tools = []llm.ToolDef{{Name: tool.Name()}}
	byName := map[string]tools.Tool{tool.Name(): tool}

	content, _, _, err := runExpertCalibrateLoop(context.Background(), rt, sp, "m", base, byName)
	if err != nil {
		t.Fatalf("fallback loop: %v", err)
	}
	if content != `{"summary":"ok","suggestions":[]}` {
		t.Fatalf("content = %q", content)
	}
	if len(sp.reqs) != 2 || len(sp.reqs[0].Tools) != 1 || len(sp.reqs[1].Tools) != 0 {
		t.Fatalf("requests = %d, tools = %d then %d (want 1 then 0)", len(sp.reqs), len(sp.reqs[0].Tools), len(sp.reqs[1].Tools))
	}
	if calls := tool.callList(); len(calls) != 0 {
		t.Fatalf("tool called after fallback: %v", calls)
	}

	// The final no-tool round answering with a tool call is a failure.
	sp2 := &scriptedCalibrateProvider{steps: []calibrateStep{{err: &llm.HTTPStatusError{StatusCode: 422}}, {toolCalls: []llm.ToolCall{{ID: "c9", Name: tool.Name()}}}}}
	sp2.steps[1].err = nil
	if _, _, _, err := runExpertCalibrateLoop(context.Background(), rt, sp2, "m", base, byName); err == nil {
		t.Fatal("tool call in the final no-tool round must error")
	}
}

// TestExpertCalibrateLoopCapsToolCalls pins the total tool-call budget: a
// round asking for more calls than remain only executes the rest of the
// budget, tells the model the overflow was refused, and the loop then goes
// straight to the final tool-free answer instead of opening another round.
func TestExpertCalibrateLoopCapsToolCalls(t *testing.T) {
	tool := &fakeCalibrateTool{name: "mcp_shop_tos_get_card", readOnly: true, out: "卡"}
	calls := make([]llm.ToolCall, 0, expertCalibrateMaxToolCalls+2)
	for i := 0; i < expertCalibrateMaxToolCalls+2; i++ {
		calls = append(calls, llm.ToolCall{
			ID:        fmt.Sprintf("c%d", i),
			Name:      tool.Name(),
			Arguments: fmt.Sprintf(`{"i":%d}`, i),
		})
	}
	sp := &scriptedCalibrateProvider{steps: []calibrateStep{
		{toolCalls: calls, usage: llm.Usage{InputTokens: 10, OutputTokens: 5}},
		{content: `{"summary":"ok","suggestions":[]}`, usage: llm.Usage{InputTokens: 20, OutputTokens: 5}},
	}}
	rt := calibrateTestRuntime(t, sp)
	base := expertCalibrateChatRequest("m", "sys", "user")
	base.Tools = []llm.ToolDef{{Name: tool.Name()}}
	byName := map[string]tools.Tool{tool.Name(): tool}

	content, _, _, err := runExpertCalibrateLoop(context.Background(), rt, sp, "m", base, byName)
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	if content != `{"summary":"ok","suggestions":[]}` {
		t.Fatalf("content = %q", content)
	}
	if got := len(tool.callList()); got != expertCalibrateMaxToolCalls {
		t.Fatalf("tool executed %d times, want cap %d", got, expertCalibrateMaxToolCalls)
	}
	if len(sp.reqs) != 2 {
		t.Fatalf("provider calls = %d, want 2 (one tool round + final)", len(sp.reqs))
	}
	if len(sp.reqs[1].Tools) != 0 {
		t.Fatalf("final request must carry no tools: %d", len(sp.reqs[1].Tools))
	}
	// messages: user + assistant + one tool result per call, in call order.
	msgs := sp.reqs[1].Messages
	if len(msgs) != 2+len(calls) {
		t.Fatalf("final request messages = %d, want %d", len(msgs), 2+len(calls))
	}
	for i, tc := range calls {
		m := msgs[2+i]
		if m.Role != llm.RoleTool || m.ToolCallID != tc.ID {
			t.Fatalf("tool message %d = %+v, want ToolCallID %s", i, m, tc.ID)
		}
		refused := i >= expertCalibrateMaxToolCalls
		if refused == (m.Content == "卡") {
			t.Fatalf("tool message %d content = %q, refused=%v", i, m.Content, refused)
		}
	}
}

// TestExpertCalibrateLoopRunsRoundToolsInParallel pins that tool calls of one
// round execute concurrently (two tools that wait for each other only finish
// if they overlap) while results still line up with the original call order
// regardless of completion order.
func TestExpertCalibrateLoopRunsRoundToolsInParallel(t *testing.T) {
	aStarted := make(chan struct{})
	bStarted := make(chan struct{})
	var aErr, bErr error
	toolA := &fakeCalibrateTool{
		name: "mcp_shop_tos_get_card", readOnly: true, out: "A-result",
		onExec: func(context.Context, json.RawMessage) {
			close(aStarted)
			select {
			case <-bStarted:
			case <-time.After(2 * time.Second):
				aErr = errors.New("A timed out waiting for B")
			}
			time.Sleep(30 * time.Millisecond) // finish after B to test ordering
		},
	}
	toolB := &fakeCalibrateTool{
		name: "mcp_shop_tos_get_skill", readOnly: true, out: "B-result",
		onExec: func(context.Context, json.RawMessage) {
			close(bStarted)
			select {
			case <-aStarted:
			case <-time.After(2 * time.Second):
				bErr = errors.New("B timed out waiting for A")
			}
		},
	}
	sp := &scriptedCalibrateProvider{steps: []calibrateStep{
		{toolCalls: []llm.ToolCall{
			{ID: "c1", Name: toolA.Name(), Arguments: `{"q":"a"}`},
			{ID: "c2", Name: toolB.Name(), Arguments: `{"q":"b"}`},
		}},
		{content: `{"summary":"ok","suggestions":[]}`},
	}}
	rt := calibrateTestRuntime(t, sp)
	base := expertCalibrateChatRequest("m", "sys", "user")
	base.Tools = []llm.ToolDef{{Name: toolA.Name()}, {Name: toolB.Name()}}
	byName := map[string]tools.Tool{toolA.Name(): toolA, toolB.Name(): toolB}

	if _, _, _, err := runExpertCalibrateLoop(context.Background(), rt, sp, "m", base, byName); err != nil {
		t.Fatalf("loop: %v", err)
	}
	if aErr != nil || bErr != nil {
		t.Fatalf("tools did not overlap (aErr=%v, bErr=%v)", aErr, bErr)
	}
	msgs := sp.reqs[1].Messages
	if len(msgs) != 4 {
		t.Fatalf("second request messages = %d, want 4", len(msgs))
	}
	if msgs[2].ToolCallID != "c1" || msgs[2].Content != "A-result" || msgs[3].ToolCallID != "c2" || msgs[3].Content != "B-result" {
		t.Fatalf("tool results out of order: %+v / %+v", msgs[2], msgs[3])
	}
}

// TestExpertCalibrateLoopSkipsToolRoundsNearDeadline pins that once less than
// the final-answer reserve remains before the context deadline, the loop skips
// further tool rounds and makes a single tool-free final call.
func TestExpertCalibrateLoopSkipsToolRoundsNearDeadline(t *testing.T) {
	tool := &fakeCalibrateTool{name: "mcp_shop_tos_get_card", readOnly: true, out: "x"}
	sp := &scriptedCalibrateProvider{steps: []calibrateStep{
		{content: `{"summary":"ok","suggestions":[]}`, usage: llm.Usage{InputTokens: 10, OutputTokens: 5}},
	}}
	rt := calibrateTestRuntime(t, sp)
	base := expertCalibrateChatRequest("m", "sys", "user")
	base.Tools = []llm.ToolDef{{Name: tool.Name()}}
	byName := map[string]tools.Tool{tool.Name(): tool}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second) // < expertCalibrateFinalReserve
	defer cancel()
	content, _, _, err := runExpertCalibrateLoop(ctx, rt, sp, "m", base, byName)
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	if content != `{"summary":"ok","suggestions":[]}` {
		t.Fatalf("content = %q", content)
	}
	if len(sp.reqs) != 1 || len(sp.reqs[0].Tools) != 0 {
		t.Fatalf("requests = %d, tools = %d; want one tool-free final call", len(sp.reqs), len(sp.reqs[0].Tools))
	}
	if calls := tool.callList(); len(calls) != 0 {
		t.Fatalf("tool called near deadline: %v", calls)
	}
}
