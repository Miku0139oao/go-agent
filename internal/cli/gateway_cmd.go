package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"go-agent/internal/config"
	"go-agent/internal/cron"
	"go-agent/internal/gateway"
	"go-agent/internal/stt"
)

func newGatewayCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gateway",
		Short: "Run the WhatsApp/Discord messaging gateway and cron scheduler",
	}

	var cronOnly bool
	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start the enabled messaging adapters and the cron scheduler",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runGatewayStart(cmd, cronOnly)
		},
	}
	startCmd.Flags().BoolVar(&cronOnly, "cron-only", false,
		"run only the cron scheduler, without any messaging adapters")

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

// runGatewayStart starts the messaging adapters and the cron scheduler, then
// blocks until SIGINT/SIGTERM.
func runGatewayStart(cmd *cobra.Command, cronOnly bool) error {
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
	transcriber, err := buildTranscriber(cfg, rt.Paths.EnvFile)
	if err != nil {
		return err
	}
	waEnabled := cfg.Gateway.WhatsApp.Enabled
	discordEnabled := cfg.Gateway.Discord.Enabled
	if !waEnabled && !discordEnabled && !cronOnly {
		return fmt.Errorf(
			"gateway: no messaging adapters are enabled\n"+
				"  enable one in %s, e.g.\n"+
				"    go-agent config set gateway.whatsapp.enabled true\n"+
				"    go-agent config set gateway.discord.enabled true\n"+
				"  or pass --cron-only to run just the scheduler",
			rt.Paths.ConfigFile)
	}

	router := gateway.NewRouter(gateway.RouterConfig{
		Config:          cfg,
		Paths:           rt.Paths,
		Store:           rt.Store,
		Memory:          rt.Memory,
		ReviewMemory:    rt.ReviewMemoryWriter(),
		SkillsLoader:    rt.SkillsLoader,
		SkillsManager:   rt.SkillsManager,
		ReviewSkills:    rt.ReviewSkillsManager(),
		WorkingDir:      rt.WorkDir,
		ExtraTools:      rt.ExtraTools(),
		Hooks:           rt.Hooks,
		ProviderFactory: rt.ProviderFor,
		Backend:         rt.ExecBackend,
	})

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
		token := strings.TrimSpace(os.Getenv(envName))
		if token == "" {
			return fmt.Errorf("gateway: discord is enabled but %s is empty; add it to %s",
				envName, rt.Paths.EnvFile)
		}
		adapter := gateway.NewDiscordAdapter(cfg.Gateway.Discord, token)
		adapter.SetTranscriber(transcriber)
		router.RegisterAdapter(adapter)
	}

	scheduler := cron.NewScheduler(rt.Store, MakeCronJobExecutor(rt), router.Deliver, 0)
	scheduler.OnFailure = rt.CronFailureHook()

	enabledJobs, err := rt.Store.ListCronJobs(ctx, true)
	if err != nil {
		return err
	}
	printGatewaySummary(cmd, cfg, waEnabled, discordEnabled, len(enabledJobs))

	schedCtx, cancelSched := context.WithCancel(ctx)
	defer cancelSched()
	schedErrCh := make(chan error, 1)
	go func() { schedErrCh <- scheduler.Start(schedCtx) }()

	var runErr error
	if waEnabled || discordEnabled {
		runErr = router.Start(ctx)
	} else {
		<-ctx.Done()
	}
	cancelSched()
	scheduler.Wait()

	if err := <-schedErrCh; err != nil && runErr == nil {
		runErr = err
	}
	return runErr
}

// printGatewaySummary reports what is running.
func printGatewaySummary(cmd *cobra.Command, cfg *config.Config, waEnabled, discordEnabled bool, enabledJobs int) {
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "go-agent gateway")
	if waEnabled {
		wa := cfg.Gateway.WhatsApp
		fmt.Fprintf(out, "  whatsapp: enabled (allowlist: %d phone(s), %d jid(s), self-chat %s)\n",
			len(wa.AllowedPhones), len(wa.AllowedJIDs), boolLabel(wa.AllowSelfChat))
	} else {
		fmt.Fprintln(out, "  whatsapp: disabled")
	}
	if discordEnabled {
		dc := cfg.Gateway.Discord
		fmt.Fprintf(out, "  discord:  enabled (allowlist: %d user(s), %d channel(s))\n",
			len(dc.AllowedUserIDs), len(dc.AllowedChannelIDs))
	} else {
		fmt.Fprintln(out, "  discord:  disabled")
	}
	fmt.Fprintf(out, "  cron:     active (%d enabled job(s))\n", enabledJobs)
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
	if strings.TrimSpace(os.Getenv(envName)) != "" {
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
	fmt.Fprintf(out, "  token env:          %s (%s)\n", envName, tokenState)
	fmt.Fprintf(out, "Cron jobs: %d enabled / %d total\n", len(enabledJobs), len(allJobs))
	return nil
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
	apiKey := strings.TrimSpace(os.Getenv(envName))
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
