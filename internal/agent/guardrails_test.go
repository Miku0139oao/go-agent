package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// guardFailTool is a mutating tool that always fails; its call count shows
// whether a guardrail block actually skipped execution.
type guardFailTool struct {
	calls atomic.Int32
}

func (t *guardFailTool) Name() string                     { return "guard_fail" }
func (t *guardFailTool) Description() string              { return "always fails" }
func (t *guardFailTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (t *guardFailTool) Execute(context.Context, json.RawMessage) (string, error) {
	t.calls.Add(1)
	return "", errors.New("boom")
}

func TestToolOutcomeFailedReadsExitStatus(t *testing.T) {
	cases := []struct {
		out  toolOutcome
		want bool
	}{
		{toolOutcome{text: "ok", err: nil}, false},
		{toolOutcome{text: "", err: errors.New("boom")}, true},
		{toolOutcome{text: "status: exited with code 0\noutput:\n"}, false},
		{toolOutcome{text: "status: exited with code 1\noutput:\n"}, true},
		{toolOutcome{text: "status: exited with code -1\n"}, true},
		// The pattern must match the status line, not text inside output.
		{toolOutcome{text: "output:\nstatus: exited with code 1\n"}, true},
	}
	for i, c := range cases {
		if got := toolOutcomeFailed(c.out); got != c.want {
			t.Fatalf("case %d: failed(%q) = %v, want %v", i, c.out.text, got, c.want)
		}
	}
}

func TestGuardrailsBlockRepeatedIdenticalFailure(t *testing.T) {
	g := newTurnGuardrails(defaultGuardrailLimits())
	call := guardrailCall{Name: "terminal", Args: `{"command":"false"}`}
	out := toolOutcome{text: "status: exited with code 1"}

	warned := 0
	for i := 1; i <= guardrailExactBlock; i++ {
		notes, halt := g.observe([]guardrailCall{call}, []toolOutcome{out}, nil)
		warned += len(notes)
		if halt != "" {
			t.Fatalf("halt after %d identical failures, want block not halt", i)
		}
		if i < guardrailExactBlock && g.blockReason(call) != "" {
			t.Fatalf("blocked after only %d identical failures", i)
		}
	}
	// Three distinct guardrails fire on this pattern: the exact-failure
	// warning at 2, the same-tool failure warning at 3, and the batch-cycle
	// warning at 4 (A,A,A,A is a period-2 cycle).
	if warned != 3 {
		t.Fatalf("warnings = %d, want exact + same-tool + cycle warnings", warned)
	}
	if g.blockReason(call) == "" {
		t.Fatalf("identical failure not blocked after %d observations", guardrailExactBlock)
	}
	// A different result resets the record: real progress re-opens the call.
	g.observe([]guardrailCall{call}, []toolOutcome{{text: "status: exited with code 2"}}, nil)
	if g.blockReason(call) != "" {
		t.Fatal("block persisted after the result changed")
	}
}

func TestGuardrailsSameToolFailureWarnsThenHalts(t *testing.T) {
	g := newTurnGuardrails(defaultGuardrailLimits())
	var notes []string
	halt := ""
	for i := 0; i < guardrailSameToolHalt; i++ {
		call := guardrailCall{Name: "guard_fail", Args: fmt.Sprintf(`{"i":%d}`, i)}
		n, h := g.observe([]guardrailCall{call}, []toolOutcome{{err: errors.New("boom")}}, nil)
		notes = append(notes, n...)
		if h != "" {
			halt = h
			break
		}
	}
	if halt == "" {
		t.Fatalf("no halt after %d consecutive same-tool failures", guardrailSameToolHalt)
	}
	if !strings.Contains(halt, "guard_fail") {
		t.Fatalf("halt does not name the tool: %q", halt)
	}
	warnedAt := guardrailSameToolWarn
	if len(notes) == 0 || !strings.Contains(strings.Join(notes, "\n"), fmt.Sprintf("%d times in a row", warnedAt)) {
		t.Fatalf("guidance did not warn at %d consecutive failures: %v", warnedAt, notes)
	}
}

func TestGuardrailsIdempotentNoProgressAndExemptions(t *testing.T) {
	g := newTurnGuardrails(defaultGuardrailLimits())
	call := guardrailCall{Name: "search_files", Args: `{"pattern":"x"}`, ReadOnly: true}
	out := toolOutcome{text: "no matches"}
	notes, _ := g.observe([]guardrailCall{call}, []toolOutcome{out}, nil)
	if len(notes) != 0 {
		t.Fatalf("warned after one observation: %v", notes)
	}
	notes, _ = g.observe([]guardrailCall{call}, []toolOutcome{out}, nil)
	if len(notes) != 1 || !strings.Contains(notes[0], "identical result") {
		t.Fatalf("second identical result did not warn: %v", notes)
	}
	for i := 0; i < guardrailNoProgressBlock; i++ {
		g.observe([]guardrailCall{call}, []toolOutcome{out}, nil)
	}
	if g.blockReason(call) == "" {
		t.Fatalf("idempotent repeat not blocked after %d observations", guardrailNoProgressBlock)
	}

	// read_file is exempt from no-progress blocking but its failures still count.
	read := guardrailCall{Name: "read_file", Args: `{"path":"a.txt"}`, ReadOnly: true}
	for i := 0; i < guardrailNoProgressBlock+3; i++ {
		g.observe([]guardrailCall{read}, []toolOutcome{{text: "same contents"}}, nil)
	}
	if g.blockReason(read) != "" {
		t.Fatal("read_file repeated reads were blocked")
	}
}

func TestGuardrailsBlockCountsStaySticky(t *testing.T) {
	g := newTurnGuardrails(defaultGuardrailLimits())
	call := guardrailCall{Name: "terminal", Args: `{"command":"false"}`}
	out := toolOutcome{text: "status: exited with code 1"}
	for i := 0; i < guardrailExactBlock; i++ {
		g.observe([]guardrailCall{call}, []toolOutcome{out}, nil)
	}
	if g.blockReason(call) == "" {
		t.Fatal("call not blocked")
	}
	// A blocked observation must not reset the record with its synthetic result.
	g.observe([]guardrailCall{call}, []toolOutcome{{text: "blocked by guardrail: ...", err: errors.New("blocked")}}, []bool{true})
	if g.blockReason(call) == "" {
		t.Fatal("block evaporated after a blocked observation")
	}
}

func TestGuardrailsBatchCycleDetected(t *testing.T) {
	g := newTurnGuardrails(defaultGuardrailLimits())
	a := []guardrailCall{{Name: "terminal", Args: `{"command":"go test ./..."}`}}
	b := []guardrailCall{{Name: "search_files", Args: `{"pattern":"FAIL"}`}}
	oa := []toolOutcome{{text: "test output 1"}}
	ob := []toolOutcome{{text: "no matches 1"}}
	var notes []string
	for i := 0; i < 2; i++ {
		// Alternate results so the identical-result counters stay quiet: this
		// test pins the cycle detector, not no-progress.
		n, _ := g.observe(a, oa, nil)
		notes = append(notes, n...)
		n, _ = g.observe(b, ob, nil)
		notes = append(notes, n...)
		oa[0].text = fmt.Sprintf("test output %d", i+2)
		ob[0].text = fmt.Sprintf("no matches %d", i+2)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "cycle") {
		t.Fatalf("A,B,A,B pattern not reported: %v", notes)
	}
}

func TestGuardrailIntegrationBlocksRepeatedFailingTool(t *testing.T) {
	h := newHarness(t)
	failTool := &guardFailTool{}
	reg := tools.NewRegistry()
	reg.Register(failTool)
	reg.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})

	// Every batch repeats the identical guard_fail call but varies the echo
	// argument, so the whole-batch signature stall detector stays quiet and
	// the exact-failure counter is what triggers the block.
	replies := make([]func(llm.ChatRequest) *llm.CompletionResponse, 0, 7)
	for i := 0; i < 6; i++ {
		replies = append(replies, toolReply("trying",
			toolCall(fmt.Sprintf("f%d", i), "guard_fail", `{"same":true}`),
			toolCall(fmt.Sprintf("e%d", i), "echo", fmt.Sprintf(`{"value":"%d"}`, i)),
		))
	}
	replies = append(replies, textReply("done"))
	provider := &mockProvider{replies: replies}
	cfg := h.cfg(provider, reg)
	cfg.Config.MaxIterations = 20
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	result, err := runner.RunTurn(context.Background(), "go", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if result.FinalText != "done" {
		t.Fatalf("final text = %q", result.FinalText)
	}
	if got := failTool.calls.Load(); got != guardrailExactBlock {
		t.Fatalf("tool executions = %d, want %d (the sixth identical call is blocked)", got, guardrailExactBlock)
	}
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	blocked := false
	for _, m := range msgs {
		if m.Role == "tool" && strings.Contains(m.Content, "blocked by guardrail") {
			blocked = true
		}
	}
	if !blocked {
		t.Fatal("no blocked tool result was persisted")
	}
	// The repeated failure must have produced in-band guidance for the model.
	guided := false
	provider.mu.Lock()
	for _, req := range provider.requests {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, guardrailGuidancePrefix) {
				guided = true
			}
		}
	}
	provider.mu.Unlock()
	if !guided {
		t.Fatal("guardrail guidance never reached a request")
	}
}

func TestGuardrailIntegrationHaltsRepeatedSameToolFailures(t *testing.T) {
	h := newHarness(t)
	failTool := &guardFailTool{}
	reg := tools.NewRegistry()
	reg.Register(failTool)

	replies := make([]func(llm.ChatRequest) *llm.CompletionResponse, 0, guardrailSameToolHalt)
	for i := 0; i < guardrailSameToolHalt; i++ {
		replies = append(replies, toolReply("trying", toolCall(fmt.Sprintf("c%d", i), "guard_fail", fmt.Sprintf(`{"attempt":%d}`, i))))
	}
	provider := &mockProvider{replies: replies}
	cfg := h.cfg(provider, reg)
	cfg.Config.MaxIterations = 20
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	if _, err := runner.RunTurn(context.Background(), "go", nil); err == nil || !strings.Contains(err.Error(), "guardrail halt") {
		t.Fatalf("RunTurn error = %v, want a guardrail halt", err)
	}
	if got := failTool.calls.Load(); got != guardrailSameToolHalt {
		t.Fatalf("tool executions = %d, want %d", got, guardrailSameToolHalt)
	}
}

func TestIterationLimitReturnsPartialSummary(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("working", toolCall("c1", "echo", `{"value":"a"}`)),
		toolReply("working", toolCall("c2", "echo", `{"value":"b"}`)),
		textReply("done: [partial] thing remains"),
	}}
	cfg := h.cfg(provider, reg)
	cfg.Config.MaxIterations = 2
	runner, err := NewSessionRunner(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}

	result, err := runner.RunTurn(context.Background(), "go", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !result.Truncated {
		t.Fatal("iteration-exhausted turn not marked truncated")
	}
	if !strings.Contains(result.FinalText, "[partial]") {
		t.Fatalf("final text = %q, want the wrap-up summary", result.FinalText)
	}
	// The wrap-up call must run without a tool surface.
	last := provider.lastRequest(t)
	if len(last.Tools) != 0 {
		t.Fatalf("wrap-up request carried %d tool definitions", len(last.Tools))
	}
	if got := last.Messages[len(last.Messages)-1].Content; got != iterationLimitSummaryInstruction {
		t.Fatalf("last message = %q, want the wrap-up instruction", got)
	}
	// The wind-down hint must have been injected before the budget ran out.
	provider.mu.Lock()
	windDown := false
	for _, req := range provider.requests {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "iteration budget") && strings.Contains(m.Content, guardrailGuidancePrefix) {
				windDown = true
			}
		}
	}
	provider.mu.Unlock()
	if !windDown {
		t.Fatal("wind-down guidance never reached a request")
	}
}

func TestSubagentIterationLimitReturnsPartialSummary(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("working", toolCall("c1", "echo", `{"value":"a"}`)),
		toolReply("working", toolCall("c2", "echo", `{"value":"b"}`)),
		textReply("[partial] child summary"),
	}}
	sub := NewSubagentRunner(SubagentConfig{
		Provider:       provider,
		Model:          "mock-model",
		MaxTokens:      1024,
		MaxDepth:       1,
		MaxIterations:  2,
		BaseRegistry:   reg,
		DefaultWorkDir: h.workDir,
		Store:          h.store,
		SessionID:      func() string { return "sess-guard" },
	}, 0)

	outputs, err := sub.RunTasks(context.Background(), []tools.DelegateTaskInput{{Goal: "do work"}})
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	if len(outputs) != 1 {
		t.Fatalf("outputs = %+v", outputs)
	}
	if !strings.Contains(outputs[0].Output, "[partial]") {
		t.Fatalf("child output = %q, want the partial summary", outputs[0].Output)
	}
	if !strings.Contains(outputs[0].Err, "partial summary") {
		t.Fatalf("child error = %q, want the partial marker", outputs[0].Err)
	}
}
