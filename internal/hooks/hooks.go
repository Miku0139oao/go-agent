// Package hooks runs user-configured lifecycle hooks: external commands or
// webhooks that observe agent events. on_tool_before is special: a command
// that exits non-zero vetoes the tool call.
//
// Every hook receives one JSON document describing the event. Commands read it
// from stdin; webhooks receive it as a POST body. Commands run without a shell
// and with a bounded timeout, and the document is redacted before it leaves
// the process.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/procguard"
	"github.com/Miku0139oao/go-agent/internal/redact"
)

// Event names, matching the config keys.
const (
	EventToolBefore   = "on_tool_before"
	EventToolAfter    = "on_tool_after"
	EventCronFail     = "on_cron_fail"
	EventBudgetExceed = "on_budget_exceed"
)

// DefaultTimeout bounds one hook run when timeout_seconds is unset.
const DefaultTimeout = 10 * time.Second

// MaxTimeout is the largest accepted timeout_seconds; a hung hook must not be
// able to stall the agent indefinitely.
const MaxTimeout = 5 * time.Minute

// maxEventFieldBytes caps the variable-length strings carried in an event.
const maxEventFieldBytes = 8 * 1024

// Event is the JSON document passed to a hook.
type Event struct {
	Event      string          `json:"event"`
	Time       time.Time       `json:"time"`
	SessionID  string          `json:"session_id,omitempty"`
	Tool       string          `json:"tool,omitempty"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	Result     string          `json:"result,omitempty"`
	Error      string          `json:"error,omitempty"`
	DurationMS int64           `json:"duration_ms,omitempty"`
	// Reason describes a budget breach; OnExceed is the configured budget
	// action ("warn" or "pause").
	Reason   string `json:"reason,omitempty"`
	OnExceed string `json:"on_exceed,omitempty"`
	// Cron failure context.
	JobID     string `json:"job_id,omitempty"`
	JobName   string `json:"job_name,omitempty"`
	RunID     int64  `json:"run_id,omitempty"`
	RunStatus string `json:"run_status,omitempty"`
}

// HookConfig describes one event's hooks. A command and a webhook may both be
// configured; the command runs first, and for on_tool_before only the command
// exit status can veto the action.
type HookConfig struct {
	Command        string   `yaml:"command,omitempty"`
	Args           []string `yaml:"args,omitempty"`
	Webhook        string   `yaml:"webhook,omitempty"`
	TimeoutSeconds int      `yaml:"timeout_seconds,omitempty"`
}

// Configured reports whether the hook will do anything.
func (c HookConfig) Configured() bool {
	return strings.TrimSpace(c.Command) != "" || strings.TrimSpace(c.Webhook) != ""
}

// timeout returns the effective bound for one hook run.
func (c HookConfig) timeout() time.Duration {
	if c.TimeoutSeconds <= 0 {
		return DefaultTimeout
	}
	return time.Duration(c.TimeoutSeconds) * time.Second
}

// Validate checks one hook's settings.
func (c HookConfig) Validate(name string) error {
	if len(c.Args) > 0 && strings.TrimSpace(c.Command) == "" {
		return fmt.Errorf("hooks: %s.args requires %s.command", name, name)
	}
	if c.TimeoutSeconds < 0 {
		return fmt.Errorf("hooks: %s.timeout_seconds must not be negative", name)
	}
	if c.TimeoutSeconds > int(MaxTimeout/time.Second) {
		return fmt.Errorf("hooks: %s.timeout_seconds must not exceed %d", name, int(MaxTimeout/time.Second))
	}
	if webhook := strings.TrimSpace(c.Webhook); webhook != "" {
		u, err := url.Parse(webhook)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("hooks: invalid %s.webhook %q", name, c.Webhook)
		}
		if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("hooks: %s.webhook must use https (plain http is only allowed for loopback)", name)
		}
	}
	return nil
}

// Config maps the four lifecycle events to hooks.
type Config struct {
	OnToolBefore   HookConfig `yaml:"on_tool_before"`
	OnToolAfter    HookConfig `yaml:"on_tool_after"`
	OnCronFail     HookConfig `yaml:"on_cron_fail"`
	OnBudgetExceed HookConfig `yaml:"on_budget_exceed"`
}

// Validate checks every configured hook.
func (c Config) Validate() error {
	for _, entry := range []struct {
		name string
		hook HookConfig
	}{
		{EventToolBefore, c.OnToolBefore},
		{EventToolAfter, c.OnToolAfter},
		{EventCronFail, c.OnCronFail},
		{EventBudgetExceed, c.OnBudgetExceed},
	} {
		if err := entry.hook.Validate(entry.name); err != nil {
			return err
		}
	}
	return nil
}

// Truncate caps a tool result or error before it is carried in an event.
func Truncate(s string) string {
	if len(s) <= maxEventFieldBytes {
		return s
	}
	cut := maxEventFieldBytes
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…(truncated)"
}

// Runner executes configured hooks. The zero value and a nil *Runner are valid
// and run nothing, so callers can treat the field as optional.
type Runner struct {
	cfg    Config
	client *http.Client
}

// New returns a runner for cfg, or nil when no hook is configured.
func New(cfg Config) *Runner {
	if !cfg.OnToolBefore.Configured() && !cfg.OnToolAfter.Configured() &&
		!cfg.OnCronFail.Configured() && !cfg.OnBudgetExceed.Configured() {
		return nil
	}
	return &Runner{cfg: cfg, client: &http.Client{
		// A redirect could downgrade an https webhook to a plaintext host;
		// surface it as a status error instead of following it.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// ToolBefore fires on_tool_before. A non-zero command exit, a command that
// cannot start, or a timeout vetoes the tool call (fail closed); webhook
// failures never veto.
func (r *Runner) ToolBefore(ctx context.Context, ev Event) error {
	if r == nil {
		return nil
	}
	return r.fire(ctx, r.cfg.OnToolBefore, EventToolBefore, ev, true)
}

// ToolAfter fires on_tool_after. Failures are returned for the caller to log or
// drop; they never affect the tool result.
func (r *Runner) ToolAfter(ctx context.Context, ev Event) error {
	if r == nil {
		return nil
	}
	return r.fire(ctx, r.cfg.OnToolAfter, EventToolAfter, ev, false)
}

// CronFail fires on_cron_fail for a terminal failed cron run.
func (r *Runner) CronFail(ctx context.Context, ev Event) error {
	if r == nil {
		return nil
	}
	return r.fire(ctx, r.cfg.OnCronFail, EventCronFail, ev, false)
}

// BudgetExceed fires on_budget_exceed.
func (r *Runner) BudgetExceed(ctx context.Context, ev Event) error {
	if r == nil {
		return nil
	}
	return r.fire(ctx, r.cfg.OnBudgetExceed, EventBudgetExceed, ev, false)
}

// fire runs one event's command and webhook. When veto is true, a command
// failure is returned immediately and the webhook is skipped.
func (r *Runner) fire(ctx context.Context, hook HookConfig, name string, ev Event, veto bool) error {
	if !hook.Configured() {
		return nil
	}
	ev.Event = name
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	payload, err := r.encode(ev)
	if err != nil {
		return err
	}
	if cmd := strings.TrimSpace(hook.Command); cmd != "" {
		if cmdErr := r.runCommand(ctx, hook, payload); cmdErr != nil {
			if veto {
				return fmt.Errorf("tool blocked by %s hook: %w", name, cmdErr)
			}
			return fmt.Errorf("hooks: %s command: %w", name, cmdErr)
		}
	}
	var webhookErr error
	if webhook := strings.TrimSpace(hook.Webhook); webhook != "" {
		if whErr := r.postWebhook(ctx, hook, payload); whErr != nil {
			if veto {
				// The command is the policy gate; a notification webhook's
				// failure must never veto the tool call.
				return nil
			}
			webhookErr = fmt.Errorf("hooks: %s webhook: %w", name, whErr)
		}
	}
	return webhookErr
}

// encode marshals and redacts the event document.
func (r *Runner) encode(ev Event) ([]byte, error) {
	data, err := json.Marshal(ev)
	if err != nil {
		return nil, fmt.Errorf("hooks: encode %s event: %w", ev.Event, err)
	}
	return []byte(redact.Redact(string(data))), nil
}

// runCommand executes the hook command with the event on stdin.
func (r *Runner) runCommand(ctx context.Context, hook HookConfig, payload []byte) error {
	timeout := hook.timeout()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := procguard.CommandContext(cctx, strings.TrimSpace(hook.Command), hook.Args...)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return fmt.Errorf("timed out after %s", timeout)
	}
	// The command itself finished; only an orphaned grandchild kept the stdio
	// pipes open until WaitDelay closed them. Treat its exit code as the result.
	if code, ok := procguard.StartedExit(cmd, err); ok {
		if code == 0 {
			return nil
		}
		return fmt.Errorf("exited with status %d", code)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if msg := strings.TrimSpace(redact.Redact(stderr.String())); msg != "" {
				return fmt.Errorf("exited with status %d: %s", exitErr.ExitCode(), Truncate(msg))
			}
			if msg := strings.TrimSpace(redact.Redact(stdout.String())); msg != "" {
				return fmt.Errorf("exited with status %d: %s", exitErr.ExitCode(), Truncate(msg))
			}
			return fmt.Errorf("exited with status %d", exitErr.ExitCode())
		}
		return fmt.Errorf("start %q: %w", hook.Command, err)
	}
	return nil
}

// postWebhook posts the event document.
func (r *Runner) postWebhook(ctx context.Context, hook HookConfig, payload []byte) error {
	cctx, cancel := context.WithTimeout(ctx, hook.timeout())
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, strings.TrimSpace(hook.Webhook), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "go-agent-hooks/1.0")
	client := r.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// isLoopbackHost reports whether host names the local machine.
func isLoopbackHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
