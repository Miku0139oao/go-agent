package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
)

// knownDefaultBaseURLs are the built-in endpoints; switching provider clears a
// base_url that still points at one of them.
var knownDefaultBaseURLs = []string{
	"https://api.openai.com/v1",
	"https://api.anthropic.com",
}

func newModelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "model",
		Short: "Show or change the active provider and model",
	}

	showCmd := &cobra.Command{
		Use:   "show",
		Short: "Print the active provider, model and related settings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := effectiveHomeFromCmd(cmd)
			if err != nil {
				return err
			}
			cfg, _, err := config.Load(home)
			if err != nil {
				return err
			}
			summary := strings.TrimSpace(cfg.SummaryModel)
			if summary == "" {
				summary = "(same as model)"
			}
			baseURL := strings.TrimSpace(cfg.BaseURL)
			if baseURL == "" {
				baseURL = "(provider default)"
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "provider:       %s\n", cfg.Provider)
			fmt.Fprintf(out, "model:          %s\n", cfg.Model)
			fmt.Fprintf(out, "base_url:       %s\n", baseURL)
			fmt.Fprintf(out, "context_window: %d\n", cfg.ContextWindow)
			fmt.Fprintf(out, "summary_model:  %s\n", summary)
			return nil
		},
	}

	setCmd := &cobra.Command{
		Use:   "set [provider:]<model>",
		Short: "Set the provider and model in config.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runModelSet(cmd, args[0])
		},
	}

	cmd.AddCommand(showCmd, setCmd)
	return cmd
}

// runModelSet parses "[provider:]model", validates it and saves config.yaml.
func runModelSet(cmd *cobra.Command, arg string) error {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return fmt.Errorf("usage: go-agent model set [provider:]<model>")
	}

	providerChanged := false
	provider, model := "", arg
	if head, tail, ok := strings.Cut(arg, ":"); ok {
		if head = strings.TrimSpace(head); head != "" {
			provider, model = strings.ToLower(head), strings.TrimSpace(tail)
			providerChanged = true
		}
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("usage: go-agent model set [provider:]<model>")
	}

	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		return err
	}
	cfg, _, err := config.Load(paths.Home)
	if err != nil {
		return err
	}
	if provider != "" {
		cfg.Provider = provider
	}
	cfg.Model = model
	if err := cfg.Validate(); err != nil {
		return err
	}
	// Validate the provider kind before saving, so a typo cannot brick startup.
	// Subscription-only kinds cannot be constructed without a login, so for
	// those the config pairing checks (Validate above) are the gate.
	if !llm.RequiresSubscription(cfg.Provider) {
		if _, err := llm.NewProvider(llm.ProviderConfig{Kind: cfg.Provider, APIKey: ""}); err != nil {
			return err
		}
	}
	if providerChanged && isKnownDefaultBaseURL(cfg.BaseURL) {
		cfg.BaseURL = ""
	}
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "provider = %s\nmodel = %s\n", cfg.Provider, cfg.Model)
	return nil
}

// isKnownDefaultBaseURL reports whether baseURL is one of the built-in
// endpoints (so it is safe to clear when switching providers).
func isKnownDefaultBaseURL(baseURL string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return false
	}
	for _, known := range knownDefaultBaseURLs {
		if strings.EqualFold(trimmed, known) {
			return true
		}
	}
	return false
}
