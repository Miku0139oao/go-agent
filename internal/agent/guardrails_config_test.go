package agent

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

func TestGuardrailLimitsDefaults(t *testing.T) {
	want := guardrailLimits{
		exactWarn:              guardrailExactWarn,
		exactBlock:             guardrailExactBlock,
		sameToolWarn:           guardrailSameToolWarn,
		sameToolHalt:           guardrailSameToolHalt,
		noProgressWarn:         guardrailNoProgressWarn,
		noProgressBlock:        guardrailNoProgressBlock,
		maxWebSearchPerTurn:    defaultMaxWebSearchPerTurn,
		maxDelegateTaskPerTurn: defaultMaxDelegateTaskPerTurn,
	}
	if got := defaultGuardrailLimits(); got != want {
		t.Fatalf("defaultGuardrailLimits() = %+v, want %+v", got, want)
	}
	// An absent guardrails section must be exactly the historical behavior.
	if got := guardrailLimitsFrom(config.GuardrailsConfig{}); got != want {
		t.Fatalf("guardrailLimitsFrom(zero) = %+v, want the defaults %+v", got, want)
	}
	// The config defaults shown by `config show` must map to the same numbers,
	// or the displayed configuration would lie about the effective limits.
	if got := guardrailLimitsFrom(config.DefaultConfig().Guardrails); got != want {
		t.Fatalf("guardrailLimitsFrom(DefaultConfig) = %+v, want %+v", got, want)
	}
}

func TestGuardrailLimitsFromConfig(t *testing.T) {
	got := guardrailLimitsFrom(config.GuardrailsConfig{
		ExactWarn: 1, ExactBlock: 2,
		SameToolWarn: 2, SameToolHalt: 4,
		NoProgressWarn: 1, NoProgressBlock: 3,
		MaxWebSearchPerTurn: 7, MaxDelegateTaskPerTurn: 9,
	})
	want := guardrailLimits{
		exactWarn: 1, exactBlock: 2,
		sameToolWarn: 2, sameToolHalt: 4,
		noProgressWarn: 1, noProgressBlock: 3,
		maxWebSearchPerTurn: 7, maxDelegateTaskPerTurn: 9,
	}
	if got != want {
		t.Fatalf("guardrailLimitsFrom = %+v, want %+v", got, want)
	}
	// A partial section keeps the defaults for the fields it omits.
	partial := guardrailLimitsFrom(config.GuardrailsConfig{ExactBlock: 4})
	if partial.exactBlock != 4 || partial.exactWarn != guardrailExactWarn || partial.maxWebSearchPerTurn != defaultMaxWebSearchPerTurn {
		t.Fatalf("partial guardrailLimitsFrom = %+v", partial)
	}
}

// runGuardrailBatch plans and observes one batch the way the loops do, so the
// cap counters advance exactly as in production.
func runGuardrailBatch(g *turnGuardrails, calls []guardrailCall) map[int]string {
	blocked := g.blockedCalls(calls)
	outs := make([]toolOutcome, len(calls))
	flags := make([]bool, len(calls))
	for i := range calls {
		if _, ok := blocked[i]; ok {
			flags[i] = true
			outs[i] = toolOutcome{text: "blocked", err: fmt.Errorf("blocked")}
		} else {
			outs[i] = toolOutcome{text: "result for " + calls[i].Args}
		}
	}
	g.observe(calls, outs, flags)
	return blocked
}

func TestGuardrailPerTurnCapWebSearch(t *testing.T) {
	limits := defaultGuardrailLimits()
	limits.maxWebSearchPerTurn = 3
	g := newTurnGuardrails(limits)
	search := func(args string) guardrailCall { return guardrailCall{Name: "web_search", Args: args} }

	if blocked := runGuardrailBatch(g, []guardrailCall{search(`"a1"`), search(`"a2"`)}); len(blocked) != 0 {
		t.Fatalf("first batch blocked %v, want none", blocked)
	}
	// The second batch straddles the cap: only the overflow is blocked.
	blocked := runGuardrailBatch(g, []guardrailCall{search(`"b1"`), search(`"b2"`)})
	if _, ok := blocked[0]; ok {
		t.Fatalf("batch head blocked although the cap had room: %v", blocked)
	}
	reason, ok := blocked[1]
	if !ok || !strings.Contains(reason, "per-turn limit of 3 web_search calls reached") {
		t.Fatalf("overflow reason = %q, want the per-turn limit text", reason)
	}
	// The first cap block produces one human-facing notice, not one per batch.
	if notices := g.takeCapNotices(); len(notices) != 1 || !strings.Contains(notices[0], "web_search") {
		t.Fatalf("cap notices = %v, want exactly one", notices)
	}
	if blocked := runGuardrailBatch(g, []guardrailCall{search(`"c1"`)}); len(blocked) != 1 {
		t.Fatalf("post-cap batch blocked %v, want the single call", blocked)
	}
	if notices := g.takeCapNotices(); len(notices) != 0 {
		t.Fatalf("duplicate cap notice: %v", notices)
	}
	// Other tools are not affected by the web_search cap.
	if blocked := runGuardrailBatch(g, []guardrailCall{{Name: "terminal", Args: `{"command":"ls"}`}}); len(blocked) != 0 {
		t.Fatalf("unrelated tool blocked: %v", blocked)
	}
}

func TestGuardrailPerTurnCapDelegateTask(t *testing.T) {
	limits := defaultGuardrailLimits()
	limits.maxDelegateTaskPerTurn = 1
	g := newTurnGuardrails(limits)
	task := func(args string) guardrailCall { return guardrailCall{Name: "delegate_task", Args: args} }

	blocked := runGuardrailBatch(g, []guardrailCall{task(`{"goal":"one"}`), task(`{"goal":"two"}`)})
	if _, ok := blocked[0]; ok {
		t.Fatalf("first delegate_task blocked: %v", blocked)
	}
	if reason, ok := blocked[1]; !ok || !strings.Contains(reason, "per-turn limit of 1 delegate_task calls reached") {
		t.Fatalf("second delegate_task reason = %q, want the cap text", reason)
	}
}

func TestGuardrailConfiguredThresholds(t *testing.T) {
	limits := defaultGuardrailLimits()
	limits.exactWarn = 1
	limits.exactBlock = 3
	g := newTurnGuardrails(limits)
	call := guardrailCall{Name: "terminal", Args: `{"command":"false"}`}
	out := toolOutcome{text: "status: exited with code 1"}

	notes, _ := g.observe([]guardrailCall{call}, []toolOutcome{out}, nil)
	if len(notes) == 0 {
		t.Fatal("configured exact_warn=1 did not warn on the first failure")
	}
	for i := 0; i < 2; i++ {
		g.observe([]guardrailCall{call}, []toolOutcome{out}, nil)
	}
	if reason := g.blockReason(call); !strings.Contains(reason, "failed 3 times") {
		t.Fatalf("blockReason = %q, want a block after the configured 3 failures", reason)
	}

	// A zero-value limits struct must not collapse to "block everything".
	zero := newTurnGuardrails(guardrailLimits{})
	if reason := zero.blockReason(call); reason != "" {
		t.Fatalf("zero-value limits blocked a fresh call: %q", reason)
	}
}

// TestGuardrailPerTurnCapIntegration drives a whole turn where the model asks
// for web_search once per batch; the configured cap must stop execution after
// the allowed count and surface the cap in the persisted tool result.
func TestGuardrailPerTurnCapIntegration(t *testing.T) {
	h := newHarness(t)
	var searches atomic.Int32
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "web_search", saw: &searches})
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("s1", toolCall("c1", "web_search", `{"value":"one"}`)),
		toolReply("s2", toolCall("c2", "web_search", `{"value":"two"}`)),
		toolReply("s3", toolCall("c3", "web_search", `{"value":"three"}`)),
		textReply("done"),
	}}
	cfg := h.cfg(provider, reg)
	cfg.Config.MaxIterations = 10
	cfg.Config.Guardrails.MaxWebSearchPerTurn = 2
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	var notices []string
	sink := func(ev Event) {
		if ev.Type == EventNotice && strings.Contains(ev.Text, "per-turn limit") {
			notices = append(notices, ev.Text)
		}
	}
	result, err := runner.RunTurn(context.Background(), "search away", sink)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if result.FinalText != "done" {
		t.Fatalf("final text = %q", result.FinalText)
	}
	if got := searches.Load(); got != 2 {
		t.Fatalf("web_search executions = %d, want 2 (cap)", got)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "per-turn limit of 2 web_search calls") {
		t.Fatalf("cap notices = %v, want exactly one", notices)
	}

	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	capped := false
	for _, m := range msgs {
		if m.Role == "tool" && strings.Contains(m.Content, "per-turn limit of 2 web_search calls reached") {
			capped = true
		}
	}
	if !capped {
		t.Fatal("the capped call's persisted tool result does not explain the per-turn limit")
	}
}

func TestSubagentUsesConfiguredGuardrails(t *testing.T) {
	h := newHarness(t)
	failTool := &guardFailTool{}
	reg := tools.NewRegistry()
	reg.Register(failTool)

	replies := make([]func(llm.ChatRequest) *llm.CompletionResponse, 0, 4)
	for i := 0; i < 3; i++ {
		replies = append(replies, toolReply("trying", toolCall(fmt.Sprintf("f%d", i), "guard_fail", `{"same":true}`)))
	}
	replies = append(replies, textReply("done"))
	provider := &mockProvider{replies: replies}

	sub := NewSubagentRunner(SubagentConfig{
		Provider:       provider,
		Model:          "mock-model",
		MaxTokens:      1024,
		MaxDepth:       1,
		MaxIterations:  10,
		BaseRegistry:   reg,
		DefaultWorkDir: h.workDir,
		Store:          h.store,
		SessionID:      func() string { return "sess-guardrail" },
		// Blocks the identical failing call at the second failure instead of
		// the default fifth.
		Guardrails: config.GuardrailsConfig{ExactWarn: 1, ExactBlock: 2},
	}, 0)

	outputs, err := sub.RunTasks(context.Background(), []tools.DelegateTaskInput{{Goal: "do work"}})
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	if len(outputs) != 1 {
		t.Fatalf("outputs = %+v", outputs)
	}
	if got := failTool.calls.Load(); got != 2 {
		t.Fatalf("child executed the failing tool %d times, want 2 (configured exact_block)", got)
	}
}
