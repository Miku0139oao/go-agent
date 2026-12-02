package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/hooks"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// The test binary doubles as the hook command for the integration tests below.
func TestMain(m *testing.M) {
	if os.Getenv("GO_AGENT_HOOK_HELPER") == "1" {
		hookHelperMain()
		return
	}
	os.Exit(m.Run())
}

func hookHelperMain() {
	data, _ := io.ReadAll(os.Stdin)
	if out := os.Getenv("GO_AGENT_HOOK_OUT"); out != "" {
		_ = os.WriteFile(out, data, 0o600)
	}
	if msg := os.Getenv("GO_AGENT_HOOK_STDERR"); msg != "" {
		fmt.Fprintln(os.Stderr, msg)
	}
	if d := os.Getenv("GO_AGENT_HOOK_SLEEP"); d != "" {
		if dur, err := time.ParseDuration(d); err == nil {
			time.Sleep(dur)
		}
	}
	if code := os.Getenv("GO_AGENT_HOOK_EXIT"); code != "" {
		if n, err := strconv.Atoi(code); err == nil {
			os.Exit(n)
		}
	}
	os.Exit(0)
}

// hookProbeTool records that it ran and returns a fixed result.
type hookProbeTool struct {
	name     string
	result   string
	executed *bool
}

func (h *hookProbeTool) Name() string                     { return h.name }
func (h *hookProbeTool) Description() string              { return "hook probe" }
func (h *hookProbeTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (h *hookProbeTool) Execute(context.Context, json.RawMessage) (string, error) {
	if h.executed != nil {
		*h.executed = true
	}
	return h.result, nil
}

func hookTestRunner(t *testing.T, hook hooks.Config, executed *bool) *SessionRunner {
	t.Helper()
	t.Setenv("GO_AGENT_HOOK_HELPER", "1")
	registry := tools.NewRegistry()
	registry.Register(&hookProbeTool{name: "probe", result: "tool output", executed: executed})
	return &SessionRunner{
		cfg:      RunnerConfig{Hooks: hooks.New(hook)},
		session:  &store.Session{ID: "sess-hook"},
		registry: registry,
	}
}

func TestInvokeToolBeforeHookVetoesExecution(t *testing.T) {
	out := filepath.Join(t.TempDir(), "event.json")
	t.Setenv("GO_AGENT_HOOK_OUT", out)
	t.Setenv("GO_AGENT_HOOK_EXIT", "1")
	t.Setenv("GO_AGENT_HOOK_STDERR", "denied by policy")

	executed := false
	runner := hookTestRunner(t, hooks.Config{
		OnToolBefore: hooks.HookConfig{Command: os.Args[0]},
	}, &executed)

	_, err := runner.invokeTool(context.Background(), llm.ToolCall{ID: "call-1", Name: "probe", Arguments: `{}`})
	if err == nil || !strings.Contains(err.Error(), "denied by policy") {
		t.Fatalf("invokeTool error = %v, want the hook veto", err)
	}
	if executed {
		t.Fatal("tool executed despite the on_tool_before veto")
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	var ev hooks.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if ev.Event != hooks.EventToolBefore || ev.Tool != "probe" || ev.SessionID != "sess-hook" {
		t.Fatalf("event = %+v, want the on_tool_before document", ev)
	}
}

func TestInvokeToolAfterHookReceivesResult(t *testing.T) {
	out := filepath.Join(t.TempDir(), "event.json")
	t.Setenv("GO_AGENT_HOOK_OUT", out)

	executed := false
	runner := hookTestRunner(t, hooks.Config{
		OnToolAfter: hooks.HookConfig{Command: os.Args[0]},
	}, &executed)

	text, err := runner.invokeTool(context.Background(), llm.ToolCall{ID: "call-2", Name: "probe", Arguments: `{"x":1}`})
	if err != nil {
		t.Fatalf("invokeTool: %v", err)
	}
	if !executed || text != "tool output" {
		t.Fatalf("tool result = %q (executed=%v), want the probe output", text, executed)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	var ev hooks.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if ev.Event != hooks.EventToolAfter || ev.Tool != "probe" {
		t.Fatalf("event = %+v, want the on_tool_after document", ev)
	}
	if ev.Result != "tool output" {
		t.Fatalf("result = %q, want the tool output", ev.Result)
	}
}

// Delegated children inherit the parent's lifecycle hooks: an
// on_tool_before veto must stop a child tool call too.
func TestSubagentHooksVetoChildTool(t *testing.T) {
	h := newHarness(t)
	t.Setenv("GO_AGENT_HOOK_HELPER", "1")
	t.Setenv("GO_AGENT_HOOK_OUT", filepath.Join(t.TempDir(), "event.json"))
	t.Setenv("GO_AGENT_HOOK_EXIT", "1")
	t.Setenv("GO_AGENT_HOOK_STDERR", "denied by policy")

	executed := false
	registry := tools.NewRegistry()
	registry.Register(&hookProbeTool{name: "probe", result: "tool output", executed: &executed})
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("call-1", "probe", `{}`)),
		textReply("finished"),
	}}
	sub := NewSubagentRunner(SubagentConfig{
		Provider:       provider,
		Model:          "mock-model",
		MaxTokens:      1024,
		MaxDepth:       1,
		MaxIterations:  4,
		BaseRegistry:   registry,
		DefaultWorkDir: h.workDir,
		Store:          h.store,
		SessionID:      func() string { return "sess-sub-hook" },
		Hooks:          hooks.New(hooks.Config{OnToolBefore: hooks.HookConfig{Command: os.Args[0]}}),
	}, 0)

	outputs, err := sub.RunTasks(context.Background(), []tools.DelegateTaskInput{{Goal: "use probe"}})
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	if len(outputs) != 1 || outputs[0].Err != "" {
		t.Fatalf("outputs = %+v", outputs)
	}
	if executed {
		t.Fatal("child tool ran despite the on_tool_before veto")
	}
}

// TestCompressionHookFiresWithTokenEstimates pins the single
// on_session_compress emit point: a successful compression asynchronously
// delivers the summarizer attribution and heuristic token estimates.
func TestCompressionHookFiresWithTokenEstimates(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "compress.json")
	t.Setenv("GO_AGENT_HOOK_HELPER", "1")
	t.Setenv("GO_AGENT_HOOK_OUT", out)

	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Config.SummaryModel = "summary-model"
	cfg.Hooks = hooks.New(hooks.Config{
		OnSessionCompress: hooks.HookConfig{Command: os.Args[0]},
	})
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	seedCompressibleHistory(t, h, runner)
	runner.cfg.SummaryProvider = &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{summaryOK}}

	if _, err := runner.Compress(ctx, func(Event) {}); err != nil {
		t.Fatalf("Compress: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(out); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("on_session_compress hook never fired")
		}
		time.Sleep(20 * time.Millisecond)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	var ev hooks.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if ev.Event != hooks.EventSessionCompress || ev.SessionID != runner.SessionID() {
		t.Fatalf("event = %+v", ev)
	}
	if ev.Provider != "mock" || ev.Model != "summary-model" {
		t.Fatalf("summarizer attribution = %q/%q, want mock/summary-model", ev.Provider, ev.Model)
	}
	if ev.CompressedCount == 0 || ev.KeptCount == 0 {
		t.Fatalf("counts = %d compressed, %d kept", ev.CompressedCount, ev.KeptCount)
	}
	if ev.BeforeTokens <= 0 || ev.AfterTokens <= 0 || ev.AfterTokens >= ev.BeforeTokens {
		t.Fatalf("token estimates = before %d, after %d; want 0 < after < before", ev.BeforeTokens, ev.AfterTokens)
	}
}

// TestCompressionHookSilentWhenNothingCompressed pins that the hook does not
// fire for a no-op compression pass.
func TestCompressionHookSilentWhenNothingCompressed(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "compress.json")
	t.Setenv("GO_AGENT_HOOK_HELPER", "1")
	t.Setenv("GO_AGENT_HOOK_OUT", out)

	cfg := h.cfg(&mockProvider{}, nil)
	cfg.Hooks = hooks.New(hooks.Config{
		OnSessionCompress: hooks.HookConfig{Command: os.Args[0]},
	})
	runner, err := NewSessionRunner(ctx, cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	res, err := runner.Compress(ctx, func(Event) {})
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if res.CompressedCount != 0 {
		t.Fatalf("CompressedCount = %d", res.CompressedCount)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("hook fired for a no-op compression: %v", err)
	}
}
