package webhook

import (
	"context"
	"errors"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

var runnerTestNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// fakeTurnRunner is a scripted TurnRunner.
type fakeTurnRunner struct {
	id         string
	reply      string
	runErr     error
	toolCalls  int
	panicOnRun bool
	block      bool
	release    chan struct{}
	prompt     string
	shutdown   bool
}

func (f *fakeTurnRunner) SessionID() string { return f.id }

func (f *fakeTurnRunner) RunTurn(ctx context.Context, userMessage string, _ agent.EventSink) (*agent.TurnResult, error) {
	f.prompt = userMessage
	if f.panicOnRun {
		panic("turn boom")
	}
	if f.block {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.release:
		}
	}
	if f.runErr != nil {
		return nil, f.runErr
	}
	return &agent.TurnResult{FinalText: f.reply, ToolCallsExecuted: f.toolCalls}, nil
}

func (f *fakeTurnRunner) ShutdownBackground(context.Context) error {
	f.shutdown = true
	return nil
}

// runnerFixture wires a Runner over an in-memory store and fake session.
type runnerFixture struct {
	runner      Runner
	store       *store.Store
	turn        *fakeTurnRunner
	source      string
	guard       *tools.CommandGuard
	factoryErr  error
	deliverErr  error
	deliveries  []string
	sessionMade bool
}

func newRunnerFixture(t *testing.T, mutate func(*RunnerConfig)) *runnerFixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	f := &runnerFixture{
		store: st,
		turn:  &fakeTurnRunner{id: "sess-webhook", reply: "done"},
	}
	cfg := RunnerConfig{
		Store: st,
		NewSession: func(_ context.Context, source string, guard *tools.CommandGuard) (TurnRunner, error) {
			if f.factoryErr != nil {
				return nil, f.factoryErr
			}
			f.sessionMade = true
			f.source = source
			f.guard = guard
			return f.turn, nil
		},
		Deliver: func(_ context.Context, platform, target, message string) error {
			if f.deliverErr != nil {
				return f.deliverErr
			}
			f.deliveries = append(f.deliveries, platform+":"+target+"="+message)
			return nil
		},
		Now: func() time.Time { return runnerTestNow },
	}
	if mutate != nil {
		mutate(&cfg)
	}
	runner, err := NewRunner(cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	f.runner = runner
	return f
}

func runnerTestHook() Hook {
	return Hook{
		Name:            "push",
		Prompt:          template.Must(template.New("push").Parse("event {{.EventType}}: {{.Body}}")),
		ApprovalMode:    tools.ApprovalDenyDangerous,
		MaxBodyBytes:    1024,
		MaxPayloadBytes: 65536,
		DeliverPlatform: "discord",
		DeliverTarget:   "chat-1",
	}
}

func runnerTestEvent() Event {
	body := `{"x":1}`
	return Event{
		Hook:        "push",
		ReceivedAt:  runnerTestNow,
		EventType:   "push",
		DeliveryID:  "d-1",
		Body:        body,
		BodyBytes:   int64(len(body)),
		ContentType: "application/json",
	}
}

func (f *runnerFixture) lastRun(t *testing.T) *store.WebhookRun {
	t.Helper()
	runs, err := f.store.ListWebhookRuns(context.Background(), "", 10)
	if err != nil {
		t.Fatalf("ListWebhookRuns: %v", err)
	}
	if len(runs) == 0 {
		t.Fatal("no webhook runs recorded")
	}
	return runs[0]
}

func TestRunnerSuccessRendersAndDelivers(t *testing.T) {
	f := newRunnerFixture(t, nil)
	res := f.runner.Run(context.Background(), runnerTestHook(), runnerTestEvent())

	if res.Status != "ok" || !res.Delivered || res.Silent {
		t.Fatalf("result = %+v", res)
	}
	if res.SessionID != "sess-webhook" {
		t.Fatalf("session = %q", res.SessionID)
	}
	if f.turn.prompt != `event push: {"x":1}` {
		t.Fatalf("prompt = %q", f.turn.prompt)
	}
	if f.source != "webhook:push" {
		t.Fatalf("session source = %q", f.source)
	}
	if f.guard == nil {
		t.Fatal("session got no command guard")
	}
	if len(f.deliveries) != 1 || !strings.Contains(f.deliveries[0], "discord:chat-1=") {
		t.Fatalf("deliveries = %v", f.deliveries)
	}
	if !f.turn.shutdown {
		t.Fatal("session was not drained")
	}

	run := f.lastRun(t)
	if run.Status != "ok" || run.SessionID != "sess-webhook" || !run.Delivered || run.Silent {
		t.Fatalf("recorded run = %+v", run)
	}
	if run.FinishedAt == nil {
		t.Fatal("run never finished")
	}
}

func TestRunnerSilentSuppressesDelivery(t *testing.T) {
	f := newRunnerFixture(t, nil)
	f.turn.reply = "[SILENT]"
	res := f.runner.Run(context.Background(), runnerTestHook(), runnerTestEvent())

	if res.Status != "silent" || !res.Silent || res.Delivered {
		t.Fatalf("result = %+v", res)
	}
	if len(f.deliveries) != 0 {
		t.Fatalf("silent run delivered: %v", f.deliveries)
	}
	run := f.lastRun(t)
	if run.Status != "silent" || !run.Silent || run.Delivered {
		t.Fatalf("recorded run = %+v", run)
	}
}

func TestRunnerDeliveryErrorKeepsStatusOK(t *testing.T) {
	f := newRunnerFixture(t, nil)
	f.deliverErr = errors.New("adapter down")
	res := f.runner.Run(context.Background(), runnerTestHook(), runnerTestEvent())

	if res.Status != "ok" || res.Delivered {
		t.Fatalf("result = %+v", res)
	}
	run := f.lastRun(t)
	if run.Status != "ok" || run.Delivered {
		t.Fatalf("recorded run = %+v", run)
	}
}

func TestRunnerTurnError(t *testing.T) {
	f := newRunnerFixture(t, nil)
	f.turn.runErr = errors.New("turn failed")
	res := f.runner.Run(context.Background(), runnerTestHook(), runnerTestEvent())

	if res.Status != "error" || res.Err == nil {
		t.Fatalf("result = %+v", res)
	}
	run := f.lastRun(t)
	if run.Status != "error" || !strings.Contains(run.Error, "turn failed") {
		t.Fatalf("recorded run = %+v", run)
	}
	if run.SessionID != "sess-webhook" {
		t.Fatalf("session = %q", run.SessionID)
	}
}

func TestRunnerSessionFactoryError(t *testing.T) {
	f := newRunnerFixture(t, nil)
	f.factoryErr = errors.New("no provider")
	res := f.runner.Run(context.Background(), runnerTestHook(), runnerTestEvent())

	if res.Status != "error" || res.Err == nil {
		t.Fatalf("result = %+v", res)
	}
	run := f.lastRun(t)
	if run.Status != "error" {
		t.Fatalf("recorded run = %+v, want a terminal error, not running", run)
	}
	if !strings.Contains(run.Error, "no provider") {
		t.Fatalf("error = %q", run.Error)
	}
}

func TestRunnerTemplateExecutionError(t *testing.T) {
	f := newRunnerFixture(t, nil)
	hook := runnerTestHook()
	hook.Prompt = template.Must(template.New("bad").Parse("{{.Nope}}"))
	res := f.runner.Run(context.Background(), hook, runnerTestEvent())

	if res.Status != "error" || !strings.Contains(res.Err.Error(), "render prompt") {
		t.Fatalf("result = %+v", res)
	}
	if f.sessionMade {
		t.Fatal("session was created despite a template error")
	}
	run := f.lastRun(t)
	if run.Status != "error" {
		t.Fatalf("recorded run = %+v", run)
	}
}

func TestRunnerTurnTimeout(t *testing.T) {
	f := newRunnerFixture(t, func(cfg *RunnerConfig) {
		cfg.TurnTimeout = 20 * time.Millisecond
	})
	f.turn.block = true
	res := f.runner.Run(context.Background(), runnerTestHook(), runnerTestEvent())

	if res.Status != "error" || !errors.Is(res.Err, context.DeadlineExceeded) {
		t.Fatalf("result = %+v", res)
	}
	run := f.lastRun(t)
	if run.Status != "error" || !strings.Contains(run.Error, "deadline exceeded") {
		t.Fatalf("recorded run = %+v", run)
	}
}

func TestRunnerRecoversFromPanic(t *testing.T) {
	f := newRunnerFixture(t, nil)
	f.turn.panicOnRun = true
	res := f.runner.Run(context.Background(), runnerTestHook(), runnerTestEvent())

	if res.Status != "error" || !strings.Contains(res.Err.Error(), "panic") {
		t.Fatalf("result = %+v", res)
	}
	run := f.lastRun(t)
	if run.Status != "error" {
		t.Fatalf("recorded run = %+v", run)
	}
}

func TestRunnerToolCallsWithoutText(t *testing.T) {
	f := newRunnerFixture(t, nil)
	f.turn.reply = ""
	f.turn.toolCalls = 3
	res := f.runner.Run(context.Background(), runnerTestHook(), runnerTestEvent())
	if res.FinalText != "completed 3 tool call(s)" {
		t.Fatalf("final text = %q", res.FinalText)
	}
	if res.Status != "ok" {
		t.Fatalf("status = %q", res.Status)
	}
}

func TestFormatDeliveryMessage(t *testing.T) {
	hook := runnerTestHook()
	msg := FormatDeliveryMessage(hook, Result{Status: "error", Err: errors.New("boom"), FinalText: "partial"})
	if !strings.Contains(msg, `Webhook "push"`) || !strings.Contains(msg, "status error") ||
		!strings.Contains(msg, "boom") || !strings.Contains(msg, "partial") {
		t.Fatalf("message = %q", msg)
	}

	long := strings.Repeat("x", 5000)
	clipped := FormatDeliveryMessage(hook, Result{Status: "ok", FinalText: long})
	if n := len([]rune(clipped)); n > 4000 {
		t.Fatalf("message is %d runes, over the cap", n)
	}
}
