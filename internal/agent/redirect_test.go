package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// ---------------------------------------------------------------------------
// scripted provider for redirect tests
// ---------------------------------------------------------------------------

// stepFn scripts one provider call. It runs on the stream goroutine and may
// block (for example on ctx.Done) to simulate a long in-flight request.
type stepFn func(ctx context.Context, ch chan<- llm.StreamEvent)

// scriptedProvider plays one step per call and records every request.
type scriptedProvider struct {
	mu       sync.Mutex
	steps    []stepFn
	calls    int
	requests []llm.ChatRequest
}

func (p *scriptedProvider) Name() string { return "scripted" }

func (p *scriptedProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	call := p.calls
	p.calls++
	p.requests = append(p.requests, req)
	var step stepFn
	if call < len(p.steps) {
		step = p.steps[call]
	}
	p.mu.Unlock()

	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		if step == nil {
			ch <- llm.StreamEvent{Type: llm.EventError, Err: fmt.Errorf("scripted: no step for call %d", call)}
			return
		}
		step(ctx, ch)
	}()
	return ch, nil
}

func (p *scriptedProvider) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *scriptedProvider) lastRequest(t *testing.T) llm.ChatRequest {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		t.Fatal("no request recorded")
	}
	return p.requests[len(p.requests)-1]
}

// parkAfter emits text (when non-empty) and then blocks until the request
// context is cancelled, signalling started after the delta was delivered so a
// test can redirect exactly while the stream is in flight.
func parkAfter(text string, started chan<- struct{}) stepFn {
	return func(ctx context.Context, ch chan<- llm.StreamEvent) {
		if text != "" {
			ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: text}
		}
		started <- struct{}{}
		<-ctx.Done()
	}
}

// answer emits one complete text response.
func answer(text string) stepFn {
	return func(_ context.Context, ch chan<- llm.StreamEvent) {
		ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: text}
		usage := llm.Usage{InputTokens: 10, OutputTokens: 5}
		ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: &usage}
		ch <- llm.StreamEvent{Type: llm.EventDone, FinishReason: "stop"}
	}
}

// holdThenAnswer streams a partial, signals started, and then waits for the
// test to release it (or for the request to be cancelled), finally answering.
// It lets an over-cap redirect be observed as a non-cancel: the stream only
// completes because the test releases it.
func holdThenAnswer(partial, rest string, started chan<- struct{}, release <-chan struct{}) stepFn {
	return func(ctx context.Context, ch chan<- llm.StreamEvent) {
		if partial != "" {
			ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: partial}
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return
		}
		ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: rest}
		ch <- llm.StreamEvent{Type: llm.EventDone, FinishReason: "stop"}
	}
}

// truncated emits text and a length finish reason, provoking a continuation.
func truncated(text string) stepFn {
	return func(_ context.Context, ch chan<- llm.StreamEvent) {
		ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: text}
		ch <- llm.StreamEvent{Type: llm.EventDone, FinishReason: "length"}
	}
}

// runTurnAsync runs a turn in the background and returns a result channel.
func runTurnAsync(runner *SessionRunner, ctx context.Context, prompt string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := runner.RunTurn(ctx, prompt, nil)
		done <- err
	}()
	return done
}

// waitStream parks until the provider reports an in-flight stream.
func waitStream(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider never started a stream")
	}
}

func waitTurn(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("turn did not finish")
		return nil
	}
}

// storedRows returns role and content of every active message in order.
func storedRows(t *testing.T, h *harness, sessionID string) [][2]string {
	t.Helper()
	msgs, err := h.store.GetActiveMessages(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	rows := make([][2]string, 0, len(msgs))
	for _, msg := range msgs {
		rows = append(rows, [2]string{msg.Role, msg.Content})
	}
	return rows
}

// ---------------------------------------------------------------------------
// tests
// ---------------------------------------------------------------------------

// TestRedirectCancelsInFlightRequest pins the core contract: Redirect cancels
// only the streaming request, the partial text is persisted before the steer
// user message, and the turn continues with the new guidance.
func TestRedirectCancelsInFlightRequest(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{}, 4)
	provider := &scriptedProvider{steps: []stepFn{
		parkAfter("partial ", started),
		answer("final answer"),
	}}
	runner := h.newRunner(provider, nil)

	done := runTurnAsync(runner, context.Background(), "write a report")
	waitStream(t, started)
	if !runner.Redirect("answer in French") {
		t.Fatal("Redirect rejected a non-empty message")
	}
	if err := waitTurn(t, done); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	if provider.requestCount() != 2 {
		t.Fatalf("provider calls = %d, want 2", provider.requestCount())
	}
	req := provider.lastRequest(t)
	if len(req.Messages) < 2 {
		t.Fatalf("second request has %d messages", len(req.Messages))
	}
	last := req.Messages[len(req.Messages)-1]
	prev := req.Messages[len(req.Messages)-2]
	if last.Role != llm.RoleUser || !strings.Contains(last.Content, "answer in French") {
		t.Fatalf("last message = %+v, want the redirect steer", last)
	}
	if !strings.HasPrefix(last.Content, steerMessagePrefix) {
		t.Fatalf("steer lacks its marker: %q", last.Content)
	}
	if prev.Role != llm.RoleAssistant || prev.Content != "partial " {
		t.Fatalf("message before the steer = %+v, want the partial assistant answer", prev)
	}

	// Durable order: assistant(partial) is persisted before the steer user row.
	rows := storedRows(t, h, runner.SessionID())
	var partialIdx, steerIdx = -1, -1
	for i, row := range rows {
		if row[0] == "assistant" && row[1] == "partial " && partialIdx < 0 {
			partialIdx = i
		}
		if row[0] == "user" && strings.Contains(row[1], "answer in French") {
			steerIdx = i
		}
		if row[0] == "tool" {
			t.Fatalf("a partial tool call was persisted/executed: %+v", rows)
		}
	}
	if partialIdx < 0 || steerIdx < 0 || partialIdx > steerIdx {
		t.Fatalf("persisted rows = %+v", rows)
	}
}

// TestRedirectWhileToolsRunOnlyQueues pins the boundary case: with no model
// request in flight, Redirect degrades to a plain steer that lands after the
// tool result, before the next call.
func TestRedirectWhileToolsRunOnlyQueues(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	tool := &steerTool{}
	reg.Register(tool)

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("call-1", "steer_tool", "{}")),
		textReply("done"),
	}}
	runner := h.newRunner(provider, reg)
	tool.steer = runner.Redirect

	if _, err := runner.RunTurn(context.Background(), "do the thing", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if got := tool.saw.Load(); got != 1 {
		t.Fatalf("tool ran %d times, want 1", got)
	}
	req := provider.lastRequest(t)
	last := req.Messages[len(req.Messages)-1]
	if last.Role != llm.RoleUser || !strings.Contains(last.Content, "prefer the second file") {
		t.Fatalf("last message = %+v, want the queued redirect steer", last)
	}
}

// TestRedirectWithoutVisiblePartialSkipsAssistantRow pins that a redirect
// before any text streamed persists only the steer, never an empty assistant
// message.
func TestRedirectWithoutVisiblePartialSkipsAssistantRow(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{}, 2)
	provider := &scriptedProvider{steps: []stepFn{
		parkAfter("", started),
		answer("final answer"),
	}}
	runner := h.newRunner(provider, nil)

	done := runTurnAsync(runner, context.Background(), "say hi")
	waitStream(t, started)
	if !runner.Redirect("be brief") {
		t.Fatal("Redirect rejected a non-empty message")
	}
	if err := waitTurn(t, done); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	for _, row := range storedRows(t, h, runner.SessionID()) {
		if row[0] == "assistant" && strings.TrimSpace(row[1]) == "" {
			t.Fatalf("empty assistant row persisted: %+v", storedRows(t, h, runner.SessionID()))
		}
	}
}

// TestRedirectCapFallsBackToSteer pins maxRedirectsPerTurn: past the cap a
// redirect only queues, so the in-flight request completes normally and the
// steer lands at the next boundary.
func TestRedirectCapFallsBackToSteer(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{}, maxRedirectsPerTurn+2)
	release := make(chan struct{})
	steps := make([]stepFn, 0, maxRedirectsPerTurn+2)
	for i := 0; i < maxRedirectsPerTurn; i++ {
		steps = append(steps, parkAfter(fmt.Sprintf("part%d ", i), started))
	}
	steps = append(steps,
		holdThenAnswer("sixth partial ", "completed", started, release),
		answer("after queued steer"))
	provider := &scriptedProvider{steps: steps}
	runner := h.newRunner(provider, nil)

	done := runTurnAsync(runner, context.Background(), "keep going")
	for i := 0; i < maxRedirectsPerTurn; i++ {
		waitStream(t, started)
		if !runner.Redirect(fmt.Sprintf("guidance %d", i)) {
			t.Fatalf("redirect %d rejected", i)
		}
	}
	// The (maxRedirectsPerTurn+1)th redirect only queues: the sixth stream
	// keeps running until the test releases it.
	waitStream(t, started)
	if !runner.Redirect("queued only") {
		t.Fatal("over-cap redirect rejected")
	}
	close(release)
	if err := waitTurn(t, done); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	runner.redirectMu.Lock()
	redirects := runner.redirectsThisTurn
	runner.redirectMu.Unlock()
	if redirects != maxRedirectsPerTurn {
		t.Fatalf("redirects fired = %d, want the cap %d", redirects, maxRedirectsPerTurn)
	}
	// The sixth stream was not cancelled, so its complete answer is persisted;
	// a cancelled stream would have persisted only the bare partial. The
	// queued steer then lands and drives one more call.
	rows := storedRows(t, h, runner.SessionID())
	var sawSixth, sawQueuedSteer bool
	for _, row := range rows {
		if row[0] == "assistant" && row[1] == "sixth partial " {
			t.Fatalf("over-cap redirect cancelled the in-flight stream: %+v", rows)
		}
		if row[0] == "assistant" && row[1] == "sixth partial completed" {
			sawSixth = true
		}
		if row[0] == "user" && strings.Contains(row[1], "queued only") {
			sawQueuedSteer = true
		}
	}
	if !sawSixth || !sawQueuedSteer {
		t.Fatalf("rows = %+v (sixth=%v steer=%v)", rows, sawSixth, sawQueuedSteer)
	}
}

// TestTurnCancelStillAborts pins that a full cancellation keeps its normal
// error path, and that a redirect racing the cancellation is treated as a
// cancellation, not as a redirect.
func TestTurnCancelStillAborts(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{}, 2)
	provider := &scriptedProvider{steps: []stepFn{parkAfter("partial ", started)}}
	runner := h.newRunner(provider, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := runTurnAsync(runner, ctx, "long task")
	waitStream(t, started)
	cancel()
	runner.Redirect("late guidance")
	err := waitTurn(t, done)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// The steer is still durable: flushLeftoverSteer persists it so the next
	// turn sees it. A redirect that lands just after the turn finished
	// flushing is not lost either — Steer keeps it queued for the next turn,
	// which persists it at its start. Accept both interleavings; the turn
	// goroutine unwinds concurrently with the cancel/Redirect pair.
	var sawSteer bool
	for _, row := range storedRows(t, h, runner.SessionID()) {
		if row[0] == "user" && strings.Contains(row[1], "late guidance") {
			sawSteer = true
		}
	}
	if !sawSteer && runner.PendingSteer() == 0 {
		t.Fatal("steer racing a cancellation was lost")
	}
}

// TestRedirectDuringContinuationPreservesCombinedText pins that a redirect in
// a continuation round keeps the text of the earlier truncated round.
func TestRedirectDuringContinuationPreservesCombinedText(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{}, 2)
	provider := &scriptedProvider{steps: []stepFn{
		truncated("part A"),
		parkAfter("part B ", started),
		answer("final answer"),
	}}
	runner := h.newRunner(provider, nil)

	done := runTurnAsync(runner, context.Background(), "write the essay")
	waitStream(t, started)
	if !runner.Redirect("finish with a summary") {
		t.Fatal("Redirect rejected a non-empty message")
	}
	if err := waitTurn(t, done); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	var persisted string
	for _, row := range storedRows(t, h, runner.SessionID()) {
		if row[0] == "assistant" && strings.Contains(row[1], "part A") {
			persisted = row[1]
		}
	}
	if persisted != "part Apart B " {
		t.Fatalf("persisted continuation partial = %q, want combined text", persisted)
	}
}

// TestRedirectToolCallsDropped pins that partial tool calls in the cancelled
// response are neither executed nor persisted, keeping the transcript legal.
func TestRedirectToolCallsDropped(t *testing.T) {
	h := newHarness(t)
	reg := tools.NewRegistry()
	saw := new(atomic.Int32)
	reg.Register(&echoTool{name: "echo", saw: saw})

	started := make(chan struct{}, 2)
	provider := &scriptedProvider{steps: []stepFn{
		func(ctx context.Context, ch chan<- llm.StreamEvent) {
			ch <- llm.StreamEvent{Type: llm.EventTextDelta, Text: "thinking "}
			ch <- llm.StreamEvent{Type: llm.EventToolCallDelta, ToolCall: &llm.ToolCall{ID: "call-x", Name: "echo"}}
			started <- struct{}{}
			<-ctx.Done()
		},
		answer("final answer"),
	}}
	runner := h.newRunner(provider, reg)

	done := runTurnAsync(runner, context.Background(), "use the tool")
	waitStream(t, started)
	if !runner.Redirect("no tools, just answer") {
		t.Fatal("Redirect rejected a non-empty message")
	}
	if err := waitTurn(t, done); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if got := saw.Load(); got != 0 {
		t.Fatalf("partial tool call executed %d times", got)
	}
	for _, row := range storedRows(t, h, runner.SessionID()) {
		if row[0] == "tool" {
			t.Fatalf("tool row persisted from a cancelled stream: %+v", row)
		}
	}
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	for _, msg := range msgs {
		if msg.Role == "assistant" && msg.ToolCallsJSON != "" {
			var calls []llm.ToolCall
			_ = json.Unmarshal([]byte(msg.ToolCallsJSON), &calls)
			if len(calls) != 0 {
				t.Fatalf("assistant row carries tool calls from a cancelled stream: %+v", calls)
			}
		}
	}
}
