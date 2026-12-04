package agent

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

func fakeVerifier(exitCodes []int, outputs []string) (goalVerifier, *atomic.Int32) {
	var calls atomic.Int32
	return func(context.Context, string) (int, string, error) {
		i := int(calls.Add(1)) - 1
		code := 0
		if i < len(exitCodes) {
			code = exitCodes[i]
		}
		out := ""
		if i < len(outputs) {
			out = outputs[i]
		}
		return code, out, nil
	}, &calls
}

func TestRunGoalPassesOnFirstCycle(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("Implemented the fix."),
	}}
	runner := h.newRunner(provider, nil)

	verify, calls := fakeVerifier([]int{0}, []string{"ok"})
	res, err := runGoal(context.Background(), runner, GoalOptions{
		Goal:   "fix the bug",
		Verify: "go test ./...",
	}, nil, verify)
	if err != nil {
		t.Fatalf("runGoal: %v", err)
	}
	if !res.Achieved || res.Cycles != 1 {
		t.Fatalf("result = %+v, want achieved in 1 cycle", res)
	}
	if calls.Load() != 1 || provider.requestCount() != 1 {
		t.Fatalf("verify calls=%d model calls=%d, want 1 each", calls.Load(), provider.requestCount())
	}
	if res.LastVerificationExitCode != 0 {
		t.Fatalf("last exit code = %d", res.LastVerificationExitCode)
	}

	req := provider.requests[0]
	last := req.Messages[len(req.Messages)-1]
	if !strings.Contains(last.Content, "# Goal") || !strings.Contains(last.Content, "fix the bug") ||
		!strings.Contains(last.Content, "go test ./...") {
		t.Fatalf("initial prompt missing goal/verify:\n%s", last.Content)
	}
}

func TestRunGoalFeedsVerificationFailureForward(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("First attempt."),
		textReply("Fixed the failure."),
	}}
	runner := h.newRunner(provider, nil)

	verify, calls := fakeVerifier(
		[]int{1, 0},
		[]string{"--- FAIL: TestFoo\n    foo_test.go:12: expected 2, got 1", "ok"},
	)
	res, err := runGoal(context.Background(), runner, GoalOptions{
		Goal:   "make tests pass",
		Verify: "go test ./...",
	}, nil, verify)
	if err != nil {
		t.Fatalf("runGoal: %v", err)
	}
	if !res.Achieved || res.Cycles != 2 || calls.Load() != 2 {
		t.Fatalf("result = %+v calls=%d, want achieved after 2 cycles", res, calls.Load())
	}
	if len(res.CycleResults) != 2 || res.CycleResults[0].VerifyExitCode != 1 || res.CycleResults[1].VerifyExitCode != 0 {
		t.Fatalf("cycle results = %+v", res.CycleResults)
	}

	// The second turn must carry the verification failure as its newest user
	// message so the model can fix exactly what broke.
	req := provider.requests[1]
	last := req.Messages[len(req.Messages)-1]
	if last.Role != "user" {
		t.Fatalf("last message role = %q, want user", last.Role)
	}
	for _, want := range []string{"Verification failed — cycle 1", "Exit code: 1", "foo_test.go:12"} {
		if !strings.Contains(last.Content, want) {
			t.Fatalf("feedback prompt missing %q:\n%s", want, last.Content)
		}
	}
}

func TestRunGoalStopsOnBlocked(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("I need credentials.\n[BLOCKED: missing API token]"),
	}}
	runner := h.newRunner(provider, nil)

	verify, calls := fakeVerifier([]int{0}, []string{"ok"})
	res, err := runGoal(context.Background(), runner, GoalOptions{
		Goal:   "deploy the service",
		Verify: "curl -fsS https://example.com/health",
	}, nil, verify)
	if err != nil {
		t.Fatalf("runGoal: %v", err)
	}
	if res.Blocked != "missing API token" || res.Achieved {
		t.Fatalf("result = %+v, want blocked", res)
	}
	if calls.Load() != 0 {
		t.Fatal("verification ran despite [BLOCKED]")
	}
	if res.Cycles != 1 || provider.requestCount() != 1 {
		t.Fatalf("cycles=%d model calls=%d", res.Cycles, provider.requestCount())
	}
}

func TestRunGoalStopsAtMaxCycles(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("attempt 1"),
		textReply("attempt 2"),
		textReply("attempt 3"),
	}}
	runner := h.newRunner(provider, nil)

	verify, calls := fakeVerifier([]int{1, 1, 1}, []string{"still failing"})
	res, err := runGoal(context.Background(), runner, GoalOptions{
		Goal:      "keep fixing",
		Verify:    "go test ./...",
		MaxCycles: 3,
	}, nil, verify)
	if err != nil {
		t.Fatalf("runGoal: %v", err)
	}
	if res.Achieved || res.Cycles != 3 || calls.Load() != 3 {
		t.Fatalf("result = %+v calls=%d, want stop after 3 failing cycles", res, calls.Load())
	}
	if res.MaxCycles != 3 || res.LastVerificationExitCode != 1 {
		t.Fatalf("max=%d last=%d", res.MaxCycles, res.LastVerificationExitCode)
	}
	if res.Blocked != "" {
		t.Fatalf("unexpected blocked: %q", res.Blocked)
	}
}

func TestRunGoalMaxCyclesCap(t *testing.T) {
	// Validate normalization without running: a huge budget is capped.
	if maxCycles := goalCycleLimit(9999); maxCycles != MaxGoalMaxCycles {
		t.Fatalf("cap = %d, want %d", maxCycles, MaxGoalMaxCycles)
	}
	if maxCycles := goalCycleLimit(0); maxCycles != DefaultGoalMaxCycles {
		t.Fatalf("default = %d, want %d", maxCycles, DefaultGoalMaxCycles)
	}
	if maxCycles := goalCycleLimit(3); maxCycles != 3 {
		t.Fatalf("explicit = %d, want 3", maxCycles)
	}
}

func TestRunGoalAbortsOnTurnError(t *testing.T) {
	h := newHarness(t)
	// No replies scripted: mockProvider fails the first call with a
	// non-recoverable error.
	runner := h.newRunner(&mockProvider{}, nil)

	verify, calls := fakeVerifier([]int{0}, []string{"ok"})
	res, err := runGoal(context.Background(), runner, GoalOptions{
		Goal:   "do something",
		Verify: "true",
	}, nil, verify)
	if err == nil {
		t.Fatal("runGoal succeeded despite model failure")
	}
	if res == nil || res.Achieved {
		t.Fatalf("result = %+v", res)
	}
	if calls.Load() != 0 {
		t.Fatal("verification ran after a non-recoverable turn error")
	}
}

func TestRunGoalRecoversFromMaxIterations(t *testing.T) {
	h := newHarness(t)
	replies := make([]func(llm.ChatRequest) *llm.CompletionResponse, 0, 6)
	for i := 0; i < 6; i++ {
		replies = append(replies, toolReply("working", toolCall(fmt.Sprintf("call-%d", i), "echo",
			fmt.Sprintf(`{"value":%q}`, fmt.Sprintf("v%d", i)))))
	}
	provider := &mockProvider{replies: replies}
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "echo", saw: new(atomic.Int32)})
	runner := h.newRunner(provider, reg) // MaxIterations = 5

	verify, calls := fakeVerifier([]int{0}, []string{"ok"})
	res, err := runGoal(context.Background(), runner, GoalOptions{
		Goal:   "finish the task",
		Verify: "true",
	}, nil, verify)
	if err != nil {
		t.Fatalf("runGoal: %v", err)
	}
	if !res.Achieved || res.Cycles != 1 || calls.Load() != 1 {
		t.Fatalf("result = %+v calls=%d, want achieved despite max-iterations stop", res, calls.Load())
	}
	if len(res.CycleResults) != 1 || res.CycleResults[0].TurnError == "" {
		t.Fatalf("expected a recorded turn error: %+v", res.CycleResults)
	}
}

func TestRunGoalValidation(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, nil)
	if _, err := runGoal(context.Background(), runner, GoalOptions{Verify: "true"}, nil, nil); err == nil {
		t.Fatal("empty goal accepted")
	}
	if _, err := runGoal(context.Background(), runner, GoalOptions{Goal: "g"}, nil, nil); err == nil {
		t.Fatal("empty verify accepted")
	}
	if _, err := runGoal(context.Background(), nil, GoalOptions{Goal: "g", Verify: "true"}, nil, nil); err == nil {
		t.Fatal("nil runner accepted")
	}
}

func TestRunGoalVerifyTimeoutIsFailure(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("attempt"),
	}}
	runner := h.newRunner(provider, nil)

	// A verifier that reports a timeout as exit -1 with an explanatory output
	// (matching runGoalVerify's contract) must feed the next cycle rather than
	// abort the goal.
	verify := func(context.Context, string) (int, string, error) {
		return -1, "[verification timed out after 10m]", nil
	}
	res, err := runGoal(context.Background(), runner, GoalOptions{
		Goal:      "g",
		Verify:    "sleep 1000",
		MaxCycles: 1,
	}, nil, verify)
	if err != nil {
		t.Fatalf("runGoal: %v", err)
	}
	if res.Achieved || res.LastVerificationExitCode != -1 {
		t.Fatalf("result = %+v", res)
	}
}

func TestExtractGoalBlocked(t *testing.T) {
	cases := []struct {
		text   string
		reason string
		ok     bool
	}{
		{"done\n[BLOCKED: no network]", "no network", true},
		{"[BLOCKED: unclosed\nnext line", "unclosed", true},
		{"prefix [BLOCKED: x] suffix", "x", true},
		{"nothing here", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		reason, ok := extractGoalBlocked(c.text)
		if ok != c.ok || reason != c.reason {
			t.Fatalf("extractGoalBlocked(%q) = %q,%v want %q,%v", c.text, reason, ok, c.reason, c.ok)
		}
	}
}

func TestGoalOutputTail(t *testing.T) {
	if got := goalOutputTail("  \n", 100); got != "(no output)" {
		t.Fatalf("empty tail = %q", got)
	}
	short := "line one\nline two"
	if got := goalOutputTail(short, 1000); got != short {
		t.Fatalf("short tail = %q", got)
	}
	long := strings.Repeat("x", 1000) + "\ncurrent failure\n"
	got := goalOutputTail(long, 40)
	if !strings.Contains(got, "truncated") || !strings.Contains(got, "current failure") ||
		strings.Contains(got, strings.Repeat("x", 60)) {
		t.Fatalf("long tail = %q", got)
	}
	if strings.HasPrefix(got, "\n") {
		t.Fatal("tail starts with a blank line")
	}
}

func TestFormatGoalResult(t *testing.T) {
	res := &GoalResult{
		Goal: "g", Verify: "go test ./...", Cycles: 2, Verifications: 2,
		LastVerificationExitCode: 1,
		LastVerificationOutput:   "FAIL",
		CycleResults: []GoalCycleResult{
			{Index: 1, VerifyExitCode: 1},
			{Index: 2, VerifyExitCode: 1},
		},
	}
	out := FormatGoalResult(res, true)
	for _, want := range []string{"goal not achieved after 2 cycle(s)", "verify: go test ./...", "cycle 1: verify exit 1", "FAIL"} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary missing %q:\n%s", want, out)
		}
	}
	blocked := FormatGoalResult(&GoalResult{Verify: "true", Cycles: 1, Blocked: "no access"}, false)
	if !strings.Contains(blocked, "goal blocked after 1 cycle(s): no access") {
		t.Fatalf("blocked summary = %q", blocked)
	}
	if errText := FormatGoalResult(nil, false); errText == "" {
		t.Fatal("nil result summary empty")
	}
}

func TestRunAutonomousGoalContinuesUntilDone(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("Still wiring the handler; more to do."),
		textReply("All done and verified.\n[DONE]"),
	}}
	runner := h.newRunner(provider, nil)

	res, err := RunAutonomousGoal(context.Background(), runner, GoalOptions{
		Goal:      "finish the handler",
		MaxCycles: 5,
	}, nil)
	if err != nil {
		t.Fatalf("RunAutonomousGoal: %v", err)
	}
	if !res.Achieved || res.Cycles != 2 {
		t.Fatalf("result = %+v, want achieved in 2 cycles", res)
	}
	if res.Blocked != "" {
		t.Fatalf("blocked = %q", res.Blocked)
	}
	if provider.requestCount() != 2 {
		t.Fatalf("model calls = %d, want 2", provider.requestCount())
	}

	first := provider.requestAt(t, 0)
	firstPrompt := first.Messages[len(first.Messages)-1]
	if !strings.Contains(firstPrompt.Content, "# Goal") || !strings.Contains(firstPrompt.Content, "finish the handler") {
		t.Fatalf("first prompt missing goal:\n%s", firstPrompt.Content)
	}
	second := provider.requestAt(t, 1)
	secondPrompt := second.Messages[len(second.Messages)-1]
	if secondPrompt.Role != "user" || !strings.Contains(secondPrompt.Content, "[Goal cycle 2/5") {
		t.Fatalf("continuation prompt = %q (%s)", secondPrompt.Content, secondPrompt.Role)
	}
	if !strings.Contains(secondPrompt.Content, "Do not ask the user whether to continue") {
		t.Fatalf("continuation prompt lacks the no-asking rule:\n%s", secondPrompt.Content)
	}
}

func TestRunAutonomousGoalStopsOnBlocked(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("I need credentials.\n[BLOCKED: missing API token]"),
	}}
	runner := h.newRunner(provider, nil)

	res, err := RunAutonomousGoal(context.Background(), runner, GoalOptions{Goal: "deploy"}, nil)
	if err != nil {
		t.Fatalf("RunAutonomousGoal: %v", err)
	}
	if res.Blocked != "missing API token" || res.Achieved {
		t.Fatalf("result = %+v, want blocked", res)
	}
}

func TestRunAutonomousGoalStopsAtMaxCycles(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("made some progress"),
	}}
	runner := h.newRunner(provider, nil)

	res, err := RunAutonomousGoal(context.Background(), runner, GoalOptions{
		Goal:      "never finished",
		MaxCycles: 1,
	}, nil)
	if err != nil {
		t.Fatalf("RunAutonomousGoal: %v", err)
	}
	if res.Achieved || res.Blocked != "" || res.Cycles != 1 {
		t.Fatalf("result = %+v, want one unfinished cycle", res)
	}
	if provider.requestCount() != 1 {
		t.Fatalf("model calls = %d, want 1", provider.requestCount())
	}
}

func TestParseGoalDirective(t *testing.T) {
	opts, ok, err := ParseGoalDirective("/goal 請直接實現，需要分批 commit + push。")
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if opts.Goal != "請直接實現，需要分批 commit + push。" || opts.Verify != "" || opts.MaxCycles != 0 {
		t.Fatalf("opts = %+v", opts)
	}

	opts, ok, err = ParseGoalDirective(`/goal "make tests pass" --verify "go test ./..." --max-cycles 4`)
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if opts.Goal != "make tests pass" || opts.Verify != "go test ./..." || opts.MaxCycles != 4 {
		t.Fatalf("opts = %+v", opts)
	}

	for _, text := range []string{"hello /goal world", "/goalish is a word", "goal: run", ""} {
		if _, ok, _ := ParseGoalDirective(text); ok {
			t.Fatalf("%q treated as a goal directive", text)
		}
	}

	if _, ok, err := ParseGoalDirective(`/goal "unterminated`); !ok || err == nil {
		t.Fatalf("unterminated quote: ok=%v err=%v", ok, err)
	}
	if _, ok, err := ParseGoalDirective("/goal"); !ok || err == nil {
		t.Fatalf("bare /goal: ok=%v err=%v", ok, err)
	}
}
