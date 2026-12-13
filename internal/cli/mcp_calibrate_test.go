package cli

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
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
	if req.CacheTTL != "off" {
		t.Fatalf("CacheTTL = %q, want off", req.CacheTTL)
	}
	if len(req.Tools) != 0 || req.ReasoningEffort != "low" {
		t.Fatalf("request must carry no tools and low reasoning effort: %+v", req)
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

func calibrateTestRuntime(t *testing.T, fp *fakeCalibrateProvider) *Runtime {
	t.Helper()
	return &Runtime{
		Cfg:      &config.Config{Provider: "fake-provider", Model: "main-model"},
		Env:      config.NewEnvResolverWithProc(nil, func(string) (string, bool) { return "", false }),
		Provider: fp,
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
	if reqs[0].Model != "main-model" || reqs[0].MaxTokens != 8192 || reqs[0].CacheTTL != "off" || reqs[0].ReasoningEffort != "low" {
		t.Fatalf("provider request = %+v", reqs[0])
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
