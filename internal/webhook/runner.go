package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/cron"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Runner executes one hook event and writes its webhook_runs record. Run must
// not panic.
type Runner interface {
	Run(ctx context.Context, hook Hook, ev Event) Result
}

// TurnRunner is the subset of *agent.SessionRunner the runner needs.
type TurnRunner interface {
	SessionID() string
	RunTurn(ctx context.Context, userMessage string, sink agent.EventSink) (*agent.TurnResult, error)
	ShutdownBackground(ctx context.Context) error
}

// SessionFactory opens a session with source "webhook:<name>". The returned
// TurnRunner must drain and release its runtime resources when
// ShutdownBackground is called, exactly once.
type SessionFactory func(ctx context.Context, source string, guard *tools.CommandGuard) (TurnRunner, error)

// DeliveryFunc matches cron.DeliveryFunc and gateway.Router.Deliver.
type DeliveryFunc func(ctx context.Context, platform, target, message string) error

// RunnerConfig configures the default Runner.
type RunnerConfig struct {
	Store       *store.Store
	NewSession  SessionFactory
	Deliver     DeliveryFunc // nil means no delivery
	TurnTimeout time.Duration
	Now         func() time.Time
	Logger      *slog.Logger
	// DenyCommands and DenyNetwork carry the global security policy onto the
	// per-hook guard the runner builds; a hook's own approval mode (even yolo)
	// does not lift the floor.
	DenyCommands []string
	DenyNetwork  bool
	// AllowCommands, AllowGoCode and AllowGoRisks carry the global approval
	// allowlist onto the per-hook guard, so allowlisted actions skip approval
	// inside webhook sessions exactly as they do in interactive ones.
	AllowCommands []string
	AllowGoCode   []string
	AllowGoRisks  []string
}

// NewRunner builds the default Runner.
func NewRunner(cfg RunnerConfig) (Runner, error) {
	if cfg.Store == nil {
		return nil, errors.New("webhook: store is required")
	}
	if cfg.NewSession == nil {
		return nil, errors.New("webhook: session factory is required")
	}
	timeout := cfg.TurnTimeout
	if timeout <= 0 {
		timeout = DefaultTurnTimeout
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &runner{
		store:         cfg.Store,
		newSession:    cfg.NewSession,
		deliver:       cfg.Deliver,
		turnTimeout:   timeout,
		now:           now,
		logger:        logger,
		denyCommands:  cfg.DenyCommands,
		denyNetwork:   cfg.DenyNetwork,
		allowCommands: cfg.AllowCommands,
		allowGoCode:   cfg.AllowGoCode,
		allowGoRisks:  cfg.AllowGoRisks,
	}, nil
}

// runner is the default Runner implementation.
type runner struct {
	store         *store.Store
	newSession    SessionFactory
	deliver       DeliveryFunc
	turnTimeout   time.Duration
	now           func() time.Time
	logger        *slog.Logger
	denyCommands  []string
	denyNetwork   bool
	allowCommands []string
	allowGoCode   []string
	allowGoRisks  []string
}

// Run executes one event. It always leaves the run record in a terminal state
// (ok, silent or error), even on panic or shutdown.
func (r *runner) Run(ctx context.Context, hook Hook, ev Event) (res Result) {
	started := r.now()
	run := &store.WebhookRun{
		HookName:   hook.Name,
		ReceivedAt: ev.ReceivedAt,
		StartedAt:  started,
		Status:     "running",
	}
	recorded := false

	defer func() {
		if p := recover(); p != nil {
			res = Result{
				Status:   "error",
				Err:      fmt.Errorf("webhook: panic: %v", p),
				Duration: r.now().Sub(started),
			}
			r.finish(ctx, run, recorded, res)
			r.logger.Error("webhook run panicked", "hook", hook.Name, "panic", p)
		}
	}()

	if err := r.store.RecordWebhookRun(context.WithoutCancel(ctx), run); err != nil {
		return Result{Status: "error", Err: fmt.Errorf("webhook: record run: %w", err)}
	}
	recorded = true

	// Render before opening a session: a broken template must not cost an
	// LLM session.
	prompt, err := renderPrompt(hook, ev)
	if err != nil {
		res = Result{Status: "error", Err: err, Duration: r.now().Sub(started)}
		r.finish(ctx, run, recorded, res)
		return res
	}

	guard := tools.NewCommandGuard(hook.ApprovalMode, nil)
	guard.SetDenyCommands(r.denyCommands)
	guard.SetDenyNetwork(r.denyNetwork)
	guard.SetAllowCommands(r.allowCommands)
	guard.SetAllowGoCode(r.allowGoCode)
	guard.SetAllowGoRisks(r.allowGoRisks)
	if hook.ApprovalMode == tools.ApprovalYOLO {
		r.logger.Warn("webhook: hook runs with approval_mode yolo", "hook", hook.Name)
	}
	session, err := r.newSession(ctx, "webhook:"+hook.Name, guard)
	if err != nil {
		res = Result{Status: "error", Err: fmt.Errorf("webhook: start session: %w", err), Duration: r.now().Sub(started)}
		r.finish(ctx, run, recorded, res)
		return res
	}
	defer func() {
		drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = session.ShutdownBackground(drainCtx)
		cancel()
	}()

	turnCtx := ctx
	var cancel context.CancelFunc
	if r.turnTimeout > 0 {
		turnCtx, cancel = context.WithTimeout(ctx, r.turnTimeout)
		defer cancel()
	}
	result, runErr := session.RunTurn(turnCtx, prompt, nil)
	duration := r.now().Sub(started)

	finalText := ""
	if result != nil {
		finalText = strings.TrimSpace(result.FinalText)
	}
	if finalText == "" && runErr == nil && result != nil && result.ToolCallsExecuted > 0 {
		finalText = fmt.Sprintf("completed %d tool call(s)", result.ToolCallsExecuted)
	}
	status := "ok"
	if runErr != nil {
		status = "error"
	}
	silent := cron.IsSilentResponse(finalText)
	if silent {
		status = "silent"
	}
	res = Result{
		Status:    status,
		FinalText: finalText,
		SessionID: session.SessionID(),
		Silent:    silent,
		Duration:  duration,
		Err:       runErr,
	}

	if hook.DeliverPlatform != "" && !silent && r.deliver != nil {
		if err := r.deliver(ctx, hook.DeliverPlatform, hook.DeliverTarget, FormatDeliveryMessage(hook, res)); err != nil {
			r.logger.Warn("webhook: delivery failed",
				"hook", hook.Name, "platform", hook.DeliverPlatform, "error", err)
		} else {
			res.Delivered = true
		}
	}

	r.finish(ctx, run, recorded, res)
	if res.Err != nil {
		r.logger.Warn("webhook run failed", "hook", hook.Name, "error", res.Err)
	}
	return res
}

// finish persists the terminal state. It never cancels with ctx: shutdown
// still needs to record the outcome.
func (r *runner) finish(ctx context.Context, run *store.WebhookRun, recorded bool, res Result) {
	if !recorded || run == nil {
		return
	}
	errText := ""
	if res.Err != nil {
		errText = res.Err.Error()
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.store.FinishWebhookRun(finishCtx, run.ID, store.WebhookRunResult{
		Status:     res.Status,
		SessionID:  res.SessionID,
		Delivered:  res.Delivered,
		Silent:     res.Silent,
		Error:      errText,
		FinishedAt: r.now(),
		Duration:   res.Duration,
	}); err != nil {
		r.logger.Warn("webhook: record run outcome failed", "hook", run.HookName, "error", err)
	}
}

// renderPrompt executes the hook's template against the event.
func renderPrompt(hook Hook, ev Event) (string, error) {
	if hook.Prompt == nil {
		return "", errors.New("webhook: hook has no prompt template")
	}
	var buf bytes.Buffer
	if err := hook.Prompt.Execute(&buf, ev); err != nil {
		return "", fmt.Errorf("webhook: render prompt: %w", err)
	}
	return buf.String(), nil
}

// FormatDeliveryMessage renders the notification pushed after a run, in the
// spirit of cron.FormatDeliveryMessage and capped at 4000 runes.
func FormatDeliveryMessage(hook Hook, res Result) string {
	status := strings.TrimSpace(res.Status)
	if status == "" {
		status = "unknown"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Webhook %q finished with status %s.", hook.Name, status)
	if res.Duration > 0 {
		fmt.Fprintf(&b, " Duration %s.", res.Duration.Round(time.Millisecond))
	}
	if res.Err != nil {
		b.WriteString("\n\nError: ")
		b.WriteString(res.Err.Error())
	}
	if res.FinalText != "" {
		b.WriteString("\n\n")
		b.WriteString(res.FinalText)
	}
	return clipRunes(b.String(), 4000)
}

// clipRunes truncates s to at most limit runes.
func clipRunes(s string, limit int) string {
	if limit <= 0 || len([]rune(s)) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
}
