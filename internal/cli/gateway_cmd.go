package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/cron"
	"github.com/Miku0139oao/go-agent/internal/gateway"
	"github.com/Miku0139oao/go-agent/internal/retention"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/stt"
	"github.com/Miku0139oao/go-agent/internal/tools"
	"github.com/Miku0139oao/go-agent/internal/webhook"
)

func newGatewayCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gateway",
		Short: "Run the WhatsApp/Discord messaging gateway and cron scheduler",
	}

	var cronOnly bool
	var noWebhook bool
	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start the enabled messaging adapters, webhook endpoint and cron scheduler",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runGatewayStart(cmd, cronOnly, noWebhook)
		},
	}
	startCmd.Flags().BoolVar(&cronOnly, "cron-only", false,
		"run only the cron scheduler, without any messaging adapters")
	startCmd.Flags().BoolVar(&noWebhook, "no-webhook", false,
		"skip the inbound webhook endpoint even when webhook.enabled is true")

	loginCmd := &cobra.Command{
		Use:   "whatsapp-login",
		Short: "Pair WhatsApp by scanning a QR code in the terminal",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runWhatsAppLogin(cmd)
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show gateway configuration and allowlist state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runGatewayStatus(cmd)
		},
	}

	cmd.AddCommand(startCmd, loginCmd, statusCmd)
	return cmd
}

// gatewayShutdownBudget bounds the whole graceful shutdown: the router drain,
// the scheduler wait, the webhook shutdown/drain, profile CloseAll and the
// primary runtime close all share it (§13.4). systemd's TimeoutStopSec=60
// leaves headroom.
const gatewayShutdownBudget = 45 * time.Second

// runGatewayStart starts the messaging adapters, the inbound webhook endpoint
// and the cron scheduler, then blocks until SIGINT/SIGTERM.
func runGatewayStart(cmd *cobra.Command, cronOnly, noWebhook bool) error {
	ctx, stop := commandSignalContext(cmd)
	defer stop()

	home, err := gatewayBaseHome(cmd)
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
	if err := validateGatewayToolAllowList(rt.Cfg); err != nil {
		return err
	}
	// A structurally corrupt state.db makes every later write fail with
	// "database disk image is malformed"; the 2026-12-11 incident ran like that
	// until the bot noticed. Fail fast with the recovery path instead of
	// serving broken turns — but only for real corruption. A check that could
	// not complete (lock contention, an interrupted start, an I/O error) is
	// not evidence of corruption, and pointing at `db restore` for it would
	// invite an unnecessary, destructive swap.
	switch problems, checkErr := rt.Store.IntegrityCheck(ctx, false); {
	case checkErr == nil && store.IntegrityOK(problems):
		// healthy
	case checkErr == nil:
		detail := strings.Join(problems, "\n  ")
		if detail == "" {
			detail = "quick_check returned no rows"
		}
		return fmt.Errorf("gateway: state database %s failed its startup integrity check:\n  %s\n\n"+
			"Refusing to serve while every write would fail. Restore a verified snapshot with every go-agent process stopped:\n"+
			"  go-agent db check <snapshot>      # verify the backup first\n"+
			"  go-agent db restore <snapshot>    # keeps the current database as state.db.pre-restore-<time>",
			rt.Paths.StateDB, detail)
	default:
		msg := strings.ToLower(checkErr.Error())
		corrupt := strings.Contains(msg, "malformed") || strings.Contains(msg, "not a database") || strings.Contains(msg, "corrupt")
		if ctx.Err() != nil && !corrupt {
			return fmt.Errorf("gateway: startup was interrupted while checking state database %s: %w", rt.Paths.StateDB, checkErr)
		}
		if corrupt {
			return fmt.Errorf("gateway: state database %s failed its startup integrity check: %v\n\n"+
				"Refusing to serve while every write would fail. Restore a verified snapshot with every go-agent process stopped:\n"+
				"  go-agent db check <snapshot>      # verify the backup first\n"+
				"  go-agent db restore <snapshot>    # keeps the current database as state.db.pre-restore-<time>",
				rt.Paths.StateDB, checkErr)
		}
		return fmt.Errorf("gateway: could not complete the startup integrity check of state database %s: %v\n"+
			"  This is not necessarily corruption (another process may hold a lock, or the check was interrupted).\n"+
			"  Inspect it directly with `go-agent db check`, then start the gateway again.", rt.Paths.StateDB, checkErr)
	}
	// LoadRuntime connects eager MCP servers in the background. The gateway's
	// primary resources below take a one-time snapshot of rt.ExtraTools(), so
	// without waiting here the gateway can start before the MCP tools exist and
	// then serve sessions without any of them for the rest of the process.
	waitCtx, cancelWait := context.WithTimeout(ctx, mcpConnectTimeout+5*time.Second)
	waitErr := rt.WaitMCPReady(waitCtx)
	cancelWait()
	if waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("gateway: MCP servers did not finish connecting: %w", waitErr)
	}
	// Connect failures are recorded as runtime warnings while WaitMCPReady
	// runs, so snapshot them after the wait (printing earlier drops them).
	printWarnings(cmd, rt.WarningsSnapshot())
	rt.StartCurator(ctx)

	cfg := rt.Cfg
	waEnabled, discordEnabled, webhookEnabled := gatewaySurfaces(cronOnly, noWebhook, cfg)
	if !waEnabled && !discordEnabled && !webhookEnabled && !cronOnly {
		return fmt.Errorf(
			"gateway: no messaging adapters are enabled\n"+
				"  enable one in %s, e.g.\n"+
				"    go-agent config set gateway.whatsapp.enabled true\n"+
				"    go-agent config set gateway.discord.enabled true\n"+
				"  enable the webhook endpoint with `go-agent config set webhook.enabled true`\n"+
				"  or pass --cron-only to run just the scheduler",
			rt.Paths.ConfigFile)
	}
	// Transcription serves voice notes in messaging adapters only; an idle STT
	// key must not block a run that has no adapters to feed.
	var transcriber stt.Transcriber
	if waEnabled || discordEnabled {
		transcriber, err = buildTranscriber(cfg, rt.Paths.EnvFile)
		if err != nil {
			return err
		}
	}

	primary := gateway.Resources{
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
		SessionSearcher: rt.SessionSearcher(),
		ProviderFactory: rt.ProviderFor,
		Backend:         rt.ExecBackend,
		Env:             rt.Env,
		BTWProvider:     rt.BTWProvider,
		BTWModel:        rt.BTWModel,
		MCP:             rt.MCP,
	}
	routerCfg := gateway.RouterConfig{
		Resources:     primary,
		DeliveryStore: rt.Store,
	}
	// Profile routing (§2): the table is static for the process and validated
	// here — gateway start is the only place a bad route is fatal, so the CLI
	// can always load the config to fix it. No routes (or the kill switch)
	// leaves the router exactly as before.
	var profileCache *ProfileCache
	if len(cfg.Gateway.ProfileRoutes) > 0 {
		if !cfg.Gateway.MultiplexProfilesEnabled() {
			fmt.Fprintf(cmd.ErrOrStderr(),
				"warning: gateway.multiplex_profiles is false; ignoring %d profile route(s)\n",
				len(cfg.Gateway.ProfileRoutes))
		} else {
			if err := config.ValidateProfileRoutes(rt.Paths.Home, cfg.Gateway.ProfileRoutes); err != nil {
				return err
			}
			if err := config.ValidateProfileRouting(cfg.Gateway); err != nil {
				return err
			}
			for _, line := range config.ProfileRouteHomesMissing(rt.Paths.Home, cfg.Gateway.ProfileRoutes) {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", line)
			}
			profileCache = NewProfileCache(ProfileCacheOptions{
				BaseHome: rt.Paths.Home,
				Gateway:  cfg.Gateway,
				Primary:  &primary,
			})
			routerCfg.Profiles = profileCache
		}
	}
	router := gateway.NewRouter(routerCfg)
	if profileCache != nil {
		profileCache.SetEvictHook(router.RetireProfileChats)
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			profileCache.CloseAll(shutdownCtx)
		}()
	}

	if waEnabled {
		adapter := gateway.NewWhatsAppAdapter(cfg.Gateway.WhatsApp, rt.Paths.WhatsAppDB)
		adapter.SetTranscriber(transcriber)
		router.RegisterAdapter(adapter)
	}
	if discordEnabled {
		envName := strings.TrimSpace(cfg.Gateway.Discord.TokenEnv)
		if envName == "" {
			envName = config.DefaultDiscordTokenEnv
		}
		token := strings.TrimSpace(rt.Env.Get(envName))
		if token == "" {
			return fmt.Errorf("gateway: discord is enabled but %s is empty; add it to %s",
				envName, rt.Paths.EnvFile)
		}
		adapter := gateway.NewDiscordAdapter(cfg.Gateway.Discord, token)
		// Surface adapter diagnostics — slash-command registration failures,
		// catch-up fetch errors, unusable attachments — on stderr, which the
		// service manager captures. Without this every logf line was dropped
		// and a failed registration stayed invisible.
		adapter.SetLogger(slog.New(slog.NewTextHandler(os.Stderr, nil)))
		adapter.SetTranscriber(transcriber)
		// /skill autocompletes the installed skills; the loader rescans on
		// every query so a skill installed mid-run shows up without a restart.
		adapter.SetSkillLister(func() []skills.SkillMeta {
			if rt.SkillsLoader == nil {
				return nil
			}
			list, err := rt.SkillsLoader.List()
			if err != nil {
				return nil
			}
			return list
		})
		// Persist per-chat inbound cursors so a restart can replay messages
		// users sent while the bot was offline, continuing the session.
		adapter.SetInboundCursorStore(rt.Store)
		// Per-user daily chat quota (client "discord") shares the gateway
		// store, so Discord turns and web turns draw from one database. A
		// no-op in a default build, where the TOS integration is compiled out.
		adapter.SetQuotaStore(rt.Store)
		router.RegisterAdapter(adapter)
	}

	// Agent-initiated sends: chat sessions get send_message from the router,
	// and cron agent turns — which run in this process without a chat — get
	// it through this provider, restricted to gateway.send_targets.
	rt.SetGatewaySendToolProvider(router.GatewaySendTools)

	scheduler := cron.NewScheduler(rt.Store, MakeCronJobExecutor(rt), router.Deliver, 0)
	// MEDIA: attachments: the same loader interactive send_media uses,
	// rooted at the workspace cron agent sessions run in.
	scheduler.DeliverFiles = router.DeliverFiles
	scheduler.ResolveMediaPath = func(_ context.Context, _ *store.CronJob, path string) (string, error) {
		resolved, _, err := tools.ResolveWithinWorkspace(rt.WorkDir, path)
		if err != nil {
			return "", err
		}
		if reason := tools.CredentialDenyReason(resolved); reason != "" {
			return "", errors.New(reason)
		}
		return resolved, nil
	}
	scheduler.CheckCommand = rt.CronCommandGate()
	scheduler.OnFailure = rt.CronFailureHook()
	scheduler.Env = rt.Env
	scheduler.DefaultDeliverRaw = cfg.Cron.DeliverRaw
	scheduler.RawOutputLimit = cfg.Cron.RawOutputLimit

	enabledJobs, err := rt.Store.ListCronJobs(ctx, true)
	if err != nil {
		return err
	}

	// The inbound webhook endpoint shares the router's Deliver, so delivery
	// reuses the platform adapters registered above. Binding the listener
	// here fails startup instead of degrading silently.
	var (
		webhookServer  *webhook.Server
		webhookHandler *webhook.Handler
		webhookAddr    string
		webhookHooks   int
	)
	if webhookEnabled {
		webhookServer, webhookHandler, webhookHooks, err = newWebhookServer(rt, router.Deliver, nil)
		if err != nil {
			return fmt.Errorf("gateway: webhook: %w", err)
		}
		webhookAddr = webhookServer.Addr().String()
	}
	printGatewaySummary(cmd, cfg, cronOnly, waEnabled, discordEnabled, len(enabledJobs), webhookAddr, webhookHooks)

	schedCtx, cancelSched := context.WithCancel(ctx)
	defer cancelSched()
	schedErrCh := make(chan error, 1)
	go func() { schedErrCh <- scheduler.Start(schedCtx) }()

	// Retention housekeeping shares the scheduler context: it runs one sweep
	// at startup (while the DB is quiet) and then every interval_hours. It is
	// disabled unless retention.enabled is true.
	if cfg.Retention.Enabled {
		go retention.RunDaily(schedCtx, retention.Options{
			Store:   rt.Store,
			HomeDir: rt.Paths.Home,
			TmpDir:  rt.Paths.TmpDir,
			Config:  cfg.Retention,
		}, func(format string, args ...any) {
			fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...)
		})
	}

	webhookErrCh := make(chan error, 1)
	if webhookServer != nil {
		go func() { webhookErrCh <- webhookServer.Serve() }()
	}

	var runErr error
	if waEnabled || discordEnabled {
		runErr = router.Start(ctx)
	} else {
		// Cron-only mode has no adapters, so Router.Start cannot run; the
		// outbox worker still needs to expire and prune old rows so the
		// table stays bounded, and any delivery queued here is retried by a
		// later process that has the adapter.
		router.StartOutbox(schedCtx)
		<-ctx.Done()
	}

	// One shutdown deadline covers the scheduler drain, the webhook, the
	// profile runtimes and the primary runtime (§13.4).
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), gatewayShutdownBudget)
	defer cancelShutdown()
	cancelSched()
	schedDone := make(chan struct{})
	go func() {
		scheduler.Wait()
		close(schedDone)
	}()
	select {
	case <-schedDone:
	case <-shutdownCtx.Done():
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: cron jobs did not finish within the shutdown budget")
	}

	if webhookServer != nil {
		whCtx, cancel := context.WithTimeout(shutdownCtx, 10*time.Second)
		_ = webhookServer.Shutdown(whCtx)
		cancel()
		webhookHandler.Close()
		drainCtx, cancel := context.WithTimeout(shutdownCtx, 5*time.Second)
		_ = webhookHandler.Drain(drainCtx)
		cancel()
		if err := <-webhookErrCh; err != nil && runErr == nil {
			runErr = err
		}
	}
	if profileCache != nil {
		profileCache.CloseAll(shutdownCtx)
	}
	_ = rt.CloseWithContext(shutdownCtx)

	if err := <-schedErrCh; err != nil && runErr == nil {
		runErr = err
	}
	return runErr
}

// gatewayBaseHome resolves the base home for the gateway. The gateway always
// runs from the base home: --profile, GO_AGENT_PROFILE and active_profile no
// longer select its home (gateway.profile_routes decide which profiles serve
// which chats), and a --home that names a profile home is refused. Without
// this, `go-agent profile use guest` followed by `gateway start` would boot
// the gateway out of the guest home — whose preset clears the gateway block —
// and crash-loop the service.
func gatewayBaseHome(cmd *cobra.Command) (string, error) {
	if profile := profileFromCmd(cmd); profile != "" {
		return "", fmt.Errorf("gateway: --profile %q does not apply to the gateway; run it from the base home and route chats with gateway.profile_routes", profile)
	}
	if env := strings.TrimSpace(os.Getenv(config.EnvProfile)); env != "" {
		return "", fmt.Errorf("gateway: %s=%q does not apply to the gateway; unset it and route chats with gateway.profile_routes", config.EnvProfile, env)
	}
	home := homeFromCmd(cmd)
	if name := config.ProfileNameFromHome(home); name != config.DefaultProfileName {
		return "", fmt.Errorf("gateway: %s is the %q profile home; run the gateway from the base home and route chats with gateway.profile_routes", home, name)
	}
	return home, nil
}

// validateGatewayToolAllowList refuses a configuration whose tools.enabled
// names concrete per-tool MCP tools while MCP tools are exposed lazily (the
// default): lazy mode only registers mcp_search/mcp_describe/mcp_call, so the
// named tools do not exist and the allow-list would silently strip every MCP
// tool. Mirrors validateGuestRuntime's lazy check for mcp serve.
func validateGatewayToolAllowList(cfg *config.Config) error {
	if cfg == nil || len(cfg.Tools.Enabled) == 0 {
		return nil
	}
	lazy := cfg.MCP.Lazy()
	if !lazy {
		for _, sc := range cfg.MCPServers {
			if sc.Lazy {
				lazy = true
				break
			}
		}
	}
	if !lazy {
		return nil
	}
	var concrete []string
	for _, name := range cfg.Tools.Enabled {
		if strings.HasPrefix(name, "mcp_") && name != "mcp_search" && name != "mcp_describe" && name != "mcp_call" {
			concrete = append(concrete, name)
		}
	}
	if len(concrete) == 0 {
		return nil
	}
	return fmt.Errorf("gateway: tools.enabled names per-tool MCP tools (%s) but MCP tools are lazy (mcp.lazy_tools defaults to true, or an mcp_servers entry has lazy: true); "+
		"set mcp.lazy_tools: false and remove lazy: true so those tools are exposed individually, or allow-list the meta tools instead",
		strings.Join(concrete, ", "))
}

// gatewaySurfaces reports which surfaces `gateway start` should bring up.
// --cron-only overrides the configuration entirely: only the cron scheduler
// runs, and enabled adapters or a webhook endpoint are left down.
func gatewaySurfaces(cronOnly, noWebhook bool, cfg *config.Config) (whatsapp, discord, webhookEndpoint bool) {
	if cronOnly {
		return false, false, false
	}
	return cfg.Gateway.WhatsApp.Enabled,
		cfg.Gateway.Discord.Enabled,
		cfg.Webhook.Enabled && !noWebhook
}

// printGatewaySummary reports what is running.
func printGatewaySummary(cmd *cobra.Command, cfg *config.Config, cronOnly, waEnabled, discordEnabled bool, enabledJobs int, webhookAddr string, webhookHooks int) {
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "go-agent gateway")
	if cronOnly {
		fmt.Fprintln(out, "  mode:     cron only — messaging adapters and webhook are not started")
	}
	if waEnabled {
		wa := cfg.Gateway.WhatsApp
		fmt.Fprintf(out, "  whatsapp: enabled (allowlist: %d phone(s), %d jid(s), self-chat %s)\n",
			len(wa.AllowedPhones), len(wa.AllowedJIDs), boolLabel(wa.AllowSelfChat))
	} else {
		fmt.Fprintln(out, "  whatsapp: disabled")
	}
	if discordEnabled {
		dc := cfg.Gateway.Discord
		fmt.Fprintf(out, "  discord:  enabled (allowlist: %d user(s), %d channel(s), %d free-response channel(s))\n",
			len(dc.AllowedUserIDs), len(dc.AllowedChannelIDs), len(dc.FreeResponseChannelIDs))
	} else {
		fmt.Fprintln(out, "  discord:  disabled")
	}
	fmt.Fprintf(out, "  cron:     active (%d enabled job(s))\n", enabledJobs)
	if webhookAddr != "" {
		fmt.Fprintf(out, "  webhook:  listening on %s (%d hook(s))\n", webhookAddr, webhookHooks)
	} else {
		fmt.Fprintln(out, "  webhook:  disabled")
	}
	fmt.Fprintf(out, "  approval: %s\n", cfg.ApprovalMode)
	if waEnabled || discordEnabled {
		fmt.Fprintln(out, "  allowlist: deny by default — add allowed senders or everyone is ignored")
	}
	fmt.Fprintln(out, "  press ctrl+c to shut down")
}

// runWhatsAppLogin pairs a device via a terminal QR code.
func runWhatsAppLogin(cmd *cobra.Command) error {
	ctx, stop := commandSignalContext(cmd)
	defer stop()

	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		return err
	}
	return gateway.LoginWhatsAppQR(ctx, paths.WhatsAppDB, cmd.OutOrStdout())
}

// runGatewayStatus prints the gateway and cron state without connecting.
func runGatewayStatus(cmd *cobra.Command) error {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	enabledJobs, err := st.ListCronJobs(ctx, true)
	if err != nil {
		return err
	}
	allJobs, err := st.ListCronJobs(ctx, false)
	if err != nil {
		return err
	}

	wa := cfg.Gateway.WhatsApp
	dc := cfg.Gateway.Discord
	waState := "disabled"
	if wa.Enabled {
		waState = "enabled"
	}
	dcState := "disabled"
	if dc.Enabled {
		dcState = "enabled"
	}

	waDB := "missing"
	if info, statErr := os.Stat(paths.WhatsAppDB); statErr == nil && !info.IsDir() {
		waDB = fmt.Sprintf("present (%d bytes)", info.Size())
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		waDB = statErr.Error()
	}

	envName := strings.TrimSpace(dc.TokenEnv)
	if envName == "" {
		envName = config.DefaultDiscordTokenEnv
	}
	tokenState := "not set"
	if strings.TrimSpace(cfg.Env.Get(envName)) != "" {
		tokenState = "set"
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "WhatsApp: %s\n", waState)
	fmt.Fprintf(out, "  allowlist phones: %d\n", len(wa.AllowedPhones))
	fmt.Fprintf(out, "  allowlist jids:   %d\n", len(wa.AllowedJIDs))
	fmt.Fprintf(out, "  self-chat:        %s\n", boolLabel(wa.AllowSelfChat))
	fmt.Fprintf(out, "  session db:       %s (%s)\n", paths.WhatsAppDB, waDB)
	fmt.Fprintf(out, "Discord: %s\n", dcState)
	fmt.Fprintf(out, "  allowlist users:    %d\n", len(dc.AllowedUserIDs))
	fmt.Fprintf(out, "  allowlist channels: %d\n", len(dc.AllowedChannelIDs))
	fmt.Fprintf(out, "  free-response:      %d\n", len(dc.FreeResponseChannelIDs))
	fmt.Fprintf(out, "  token env:          %s (%s)\n", envName, tokenState)
	fmt.Fprintf(out, "Cron jobs: %d enabled / %d total\n", len(enabledJobs), len(allJobs))
	printGatewayRuntimeState(out, paths.Home)
	return nil
}

// printGatewayRuntimeState renders gateway-state.json — the profile
// lifecycle state a running gateway writes in the base home (§4.8). The file
// is absent when profile routing never ran here, and it is reported stale
// when the recorded process is gone or the file stopped refreshing.
func printGatewayRuntimeState(out io.Writer, baseHome string) {
	state, modTime, err := readGatewayState(baseHome)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		fmt.Fprintf(out, "Gateway runtime: unreadable (%v)\n", err)
		return
	}
	status := "live"
	switch {
	case !processAlive(state.PID):
		status = "stale (the recorded process is not running)"
	case time.Since(modTime) > gatewayStateStaleAfter:
		status = "stale (the state file has not been refreshed)"
	}
	fmt.Fprintf(out, "Gateway runtime: %s\n", status)
	fmt.Fprintf(out, "  pid: %d, started: %s, routes: %d, idle timeout: %dm\n",
		state.PID, state.StartedAt.Format(time.RFC3339), state.Routes, state.IdleTimeoutMinutes)
	for _, p := range state.Loaded {
		fmt.Fprintf(out, "  profile %s: %s (%s)\n", p.Name, p.State, p.Home)
	}
	for _, p := range state.Failed {
		fmt.Fprintf(out, "  profile %s: failed (%s)\n", p.Name, p.Error)
	}
}

// buildTranscriber builds the gateway speech-to-text client when stt.enabled
// is set. It returns nil (and no error) when transcription is disabled.
func buildTranscriber(cfg *config.Config, envFile string) (stt.Transcriber, error) {
	if cfg == nil || !cfg.STT.Enabled {
		return nil, nil
	}
	envName := strings.TrimSpace(cfg.STT.APIKeyEnv)
	if envName == "" {
		envName = config.DefaultSTTAPIKeyEnv
	}
	apiKey := strings.TrimSpace(cfg.Env.Get(envName))
	if apiKey == "" {
		return nil, fmt.Errorf("gateway: stt is enabled but %s is empty; add it to %s", envName, envFile)
	}
	client, err := stt.New(stt.Config{
		BaseURL:  cfg.STT.BaseURL,
		APIKey:   apiKey,
		Model:    cfg.STT.Model,
		Language: cfg.STT.Language,
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}
