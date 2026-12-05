package cli

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/gateway"
	"github.com/Miku0139oao/go-agent/internal/tools"
	"github.com/Miku0139oao/go-agent/internal/webhook"
)

// newWebhookCmd groups the inbound webhook commands.
func newWebhookCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "webhook",
		Short: "Run and inspect inbound webhook hooks",
	}

	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the inbound webhook endpoint without messaging adapters",
		Args:  cobra.NoArgs,
		RunE:  runWebhookServe,
	}

	var (
		hookFilter string
		limit      int
	)
	runsCmd := &cobra.Command{
		Use:   "runs",
		Short: "List recent webhook executions recorded in state.db",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runWebhookRuns(cmd, hookFilter, limit)
		},
	}
	runsCmd.Flags().StringVar(&hookFilter, "hook", "", "only show runs of this hook")
	runsCmd.Flags().IntVar(&limit, "limit", 20, "maximum number of runs to show")

	cmd.AddCommand(serveCmd, runsCmd)
	return cmd
}

// newWebhookServer builds the handler and its listener, shared by
// `gateway start` and `webhook serve`. It returns the number of enabled hooks.
func newWebhookServer(rt *Runtime, deliver webhook.DeliveryFunc, logger *slog.Logger) (*webhook.Server, *webhook.Handler, int, error) {
	cfg, err := webhook.ConfigFrom(rt.Cfg.Webhook, rt.Cfg.Env)
	if err != nil {
		return nil, nil, 0, err
	}
	runner, err := webhook.NewRunner(webhook.RunnerConfig{
		Store:         rt.Store,
		NewSession:    webhookSessionFactory(rt),
		Deliver:       deliver,
		Logger:        logger,
		DenyCommands:  rt.Cfg.Security.DenyCommands,
		DenyNetwork:   rt.Cfg.Security.NetworkOff(),
		AllowCommands: rt.Cfg.Security.AllowCommands,
		AllowGoCode:   rt.Cfg.Security.AllowGoCode,
		AllowGoRisks:  rt.Cfg.Security.AllowGoRisks,
	})
	if err != nil {
		return nil, nil, 0, err
	}
	handler, err := webhook.NewHandler(webhook.HandlerConfig{
		Config: cfg,
		Runner: runner,
		Logger: logger,
	})
	if err != nil {
		return nil, nil, 0, err
	}
	server, err := webhook.NewServer(webhook.ServerConfig{
		Listen:  cfg.Listen,
		Handler: handler,
		Logger:  logger,
	})
	if err != nil {
		return nil, nil, 0, err
	}
	return server, handler, len(cfg.Hooks), nil
}

// webhookProfileLocksApproval reports whether the profile forces
// deny-dangerous approval regardless of a hook's own approval_mode.
func webhookProfileLocksApproval(profileMode string) bool {
	return strings.EqualFold(strings.TrimSpace(profileMode), config.ApprovalDenyDangerous)
}

// webhookSessionFactory opens one agent session per webhook run. A profile
// locked to deny-dangerous overrides the hook's own approval mode, matching
// the cron executor's lock.
func webhookSessionFactory(rt *Runtime) webhook.SessionFactory {
	return func(ctx context.Context, source string, guard *tools.CommandGuard) (webhook.TurnRunner, error) {
		if rt.Cfg != nil && webhookProfileLocksApproval(rt.Cfg.ApprovalMode) {
			guard = rt.ApprovalGuard(config.ApprovalDenyDangerous)
		} else if guard == nil {
			guard = rt.ApprovalGuard("")
		}
		runner, err := rt.NewSessionRunner(ctx, RunnerOptions{
			Source: source,
			Guard:  guard,
		})
		if err != nil {
			return nil, err
		}
		return &webhookSession{
			runner:  runner,
			release: func() { rt.releaseRunner(runner) },
		}, nil
	}
}

// webhookSession adapts *agent.SessionRunner to webhook.TurnRunner, releasing
// the runtime's runner after the background drain.
type webhookSession struct {
	runner  *agent.SessionRunner
	release func()
	once    sync.Once
}

func (s *webhookSession) SessionID() string { return s.runner.SessionID() }

func (s *webhookSession) RunTurn(ctx context.Context, userMessage string, sink agent.EventSink) (*agent.TurnResult, error) {
	return s.runner.RunTurn(ctx, userMessage, sink)
}

func (s *webhookSession) ShutdownBackground(ctx context.Context) error {
	err := s.runner.ShutdownBackground(ctx)
	s.once.Do(s.release)
	return err
}

// runWebhookServe serves only the inbound webhook endpoint (no adapters, no
// cron). Sessions can run, but deliver_to needs a gateway for actual pushes.
func runWebhookServe(cmd *cobra.Command, _ []string) error {
	ctx, stop := commandSignalContext(cmd)
	defer stop()

	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	rt, err := LoadRuntime(ctx, RuntimeOptions{
		HomeDir: home,
		WorkDir: workdirFromCmd(cmd),
	})
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close() }()
	printWarnings(cmd, rt.WarningsSnapshot())

	cfg := rt.Cfg
	// The router provides Deliver; no adapters are registered here, so any
	// configured deliver_to fails at delivery time and is only logged.
	router := gateway.NewRouter(gateway.RouterConfig{
		Resources: gateway.Resources{
			Config:          cfg,
			Paths:           rt.Paths,
			Store:           rt.Store,
			Memory:          rt.Memory,
			ReviewMemory:    rt.ReviewMemoryWriter(),
			SkillsLoader:    rt.SkillsLoader,
			SkillsManager:   rt.SkillsManager,
			ReviewSkills:    rt.ReviewSkillsManager(),
			WorkingDir:      rt.WorkDir,
			ExtraTools:      rt.ExtraTools(rt.Cfg.Cron.AllowDangerousFromAgent),
			Hooks:           rt.Hooks,
			ProviderFactory: rt.ProviderFor,
			Backend:         rt.ExecBackend,
			BTWProvider:     rt.BTWProvider,
			BTWModel:        rt.BTWModel,
		},
	})

	server, handler, hooks, err := newWebhookServer(rt, router.Deliver, nil)
	if err != nil {
		return err
	}
	// No adapters are registered here, so the outbox worker runs in
	// maintenance mode only (expire/prune); deliveries queued by
	// deliver_to wait for a gateway process that has the adapter.
	router.StartOutbox(ctx)

	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "go-agent webhook")
	fmt.Fprintf(out, "  endpoint: http://%s/hooks/{name} (%d hook(s))\n", server.Addr(), hooks)
	fmt.Fprintln(out, "  deliver_to needs a running gateway adapter; sessions still run without one")
	fmt.Fprintln(out, "  press ctrl+c to shut down")

	serveErrCh := make(chan error, 1)
	go func() { serveErrCh <- server.Serve() }()

	var serveErr error
	select {
	case serveErr = <-serveErrCh:
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = server.Shutdown(shutdownCtx)
	cancel()
	handler.Close()
	drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = handler.Drain(drainCtx)
	cancel()
	if serveErr != nil {
		return serveErr
	}
	return <-serveErrCh
}

// runWebhookRuns prints the recent webhook_runs rows. Bodies and secrets are
// never stored, so nothing sensitive can be printed here.
func runWebhookRuns(cmd *cobra.Command, hook string, limit int) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	runs, err := st.ListWebhookRuns(context.Background(), hook, limit)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(runs) == 0 {
		fmt.Fprintln(out, "No webhook runs recorded.")
		return nil
	}
	fmt.Fprintf(out, "%-19s %-20s %-8s %-8s %10s %s\n",
		"RECEIVED", "HOOK", "STATUS", "SESSION", "DURATION", "ERROR")
	for _, run := range runs {
		session := run.SessionID
		if len(session) > 8 {
			session = session[:8]
		}
		errorText := strings.ReplaceAll(strings.TrimSpace(run.Error), "\n", " ")
		fmt.Fprintf(out, "%-19s %-20s %-8s %-8s %10s %s\n",
			run.ReceivedAt.Local().Format("2006-01-02 15:04:05"),
			clipText(run.HookName, 20),
			run.Status,
			session,
			run.Duration.Round(time.Millisecond).String(),
			clipText(errorText, 60))
	}
	return nil
}

// clipText clips s to at most max runes.
func clipText(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max || max <= 0 {
		return s
	}
	return string(runes[:max])
}
