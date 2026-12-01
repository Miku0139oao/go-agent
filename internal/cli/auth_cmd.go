package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/auth"
	"github.com/Miku0139oao/go-agent/internal/config"
)

// authRefreshWindow mirrors auth.refreshSkew: credentials inside this window
// are refreshed before the next request, so the status view labels them
// "refresh due" instead of "valid".
const authRefreshWindow = 3 * time.Minute

// newLoginCmd builds `go-agent login <provider>`.
func newLoginCmd() *cobra.Command {
	var noBrowser bool
	cmd := &cobra.Command{
		Use:   "login <provider>",
		Short: "Log in to a subscription provider with OAuth",
		Long: "Run the provider's OAuth flow and store the resulting credential under\n" +
			"<home>/auth/<provider>.json (0600). Credentials are used when config.yaml\n" +
			"sets auth.mode: subscription and auth.provider to the same provider.\n\n" +
			"Supported providers: claude, codex, gemini, antigravity. Claude and Gemini\n" +
			"print a URL and ask for the authorization code; Codex and Antigravity use\n" +
			"loopback callbacks on http://localhost:1455 and http://localhost:8085.",
		Example: "  go-agent login claude\n  go-agent login codex\n  go-agent login gemini\n  go-agent login antigravity",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			provider := strings.ToLower(strings.TrimSpace(args[0]))
			if _, ok := auth.Lookup(provider); !ok {
				return fmt.Errorf("auth: unsupported provider %q (supported: %s)",
					args[0], strings.Join(auth.Names(), ", "))
			}
			home, err := effectiveHomeFromCmd(cmd)
			if err != nil {
				return err
			}
			paths := config.NewPaths(home)
			if err := paths.EnsureDirs(); err != nil {
				return err
			}
			store := auth.NewStore(paths.AuthDir)
			ctx, stop := commandSignalContext(cmd)
			defer stop()

			opts := auth.LoginOptions{
				In:  cmd.InOrStdin(),
				Out: cmd.OutOrStdout(),
				Err: cmd.ErrOrStderr(),
			}
			if noBrowser {
				opts.OpenBrowser = func(string) {}
			}
			cred, err := auth.Login(ctx, store, provider, opts)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "\nLogged in to %s%s.\nCredential: %s\n",
				cred.Provider, authAccountSuffix(cred),
				filepath.Join(paths.AuthDir, cred.Provider+".json"))
			if hint := subscriptionConfigHint(home, cred.Provider); hint != "" {
				fmt.Fprintf(out, "\n%s\n", hint)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "print the login URL without opening a browser")
	return cmd
}

// newLogoutCmd builds `go-agent logout <provider>`.
func newLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "logout <provider>",
		Short:   "Remove a stored subscription login",
		Args:    cobra.ExactArgs(1),
		Example: "  go-agent logout claude",
		RunE: func(cmd *cobra.Command, args []string) error {
			provider := strings.ToLower(strings.TrimSpace(args[0]))
			if _, ok := auth.Lookup(provider); !ok {
				return fmt.Errorf("auth: unsupported provider %q (supported: %s)",
					args[0], strings.Join(auth.Names(), ", "))
			}
			home, err := effectiveHomeFromCmd(cmd)
			if err != nil {
				return err
			}
			store := auth.NewStore(config.NewPaths(home).AuthDir)
			if err := store.Delete(provider); err != nil {
				if errors.Is(err, auth.ErrNotLoggedIn) {
					fmt.Fprintf(cmd.OutOrStdout(), "Not logged in to %s.\n", provider)
					return nil
				}
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed the %s subscription login.\n", provider)
			return nil
		},
	}
}

// newAuthCmd builds `go-agent auth status`.
func newAuthCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Inspect subscription logins",
	}
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show stored subscription logins and their expiry",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := effectiveHomeFromCmd(cmd)
			if err != nil {
				return err
			}
			paths := config.NewPaths(home)
			store := auth.NewStore(paths.AuthDir)
			creds, listErr := store.List()
			cfg, _, cfgErr := config.Load(home)
			if cfgErr != nil {
				cfg = nil
			}
			fmt.Fprint(cmd.OutOrStdout(), formatAuthStatus(cfg, creds, paths.AuthDir, time.Now()))
			if listErr != nil {
				return listErr
			}
			return cfgErr
		},
	}
	cmd.AddCommand(statusCmd)
	return cmd
}

// authAccountSuffix renders " (email)" or " (plan)" for a login confirmation.
func authAccountSuffix(cred *auth.Credential) string {
	if cred == nil {
		return ""
	}
	if email := strings.TrimSpace(cred.AccountEmail); email != "" {
		return " (" + email + ")"
	}
	if plan := strings.TrimSpace(cred.PlanType); plan != "" {
		return " (" + plan + ")"
	}
	return ""
}

// subscriptionConfigHint tells the user how to activate a fresh login when
// config.yaml does not already select it.
func subscriptionConfigHint(home, provider string) string {
	cfg, _, err := config.Load(home)
	if err != nil {
		return ""
	}
	if cfg.Auth.Mode == config.AuthModeSubscription && strings.EqualFold(cfg.Auth.Provider, provider) {
		return ""
	}
	model := ""
	if desc, ok := auth.Lookup(provider); ok {
		model = desc.DefaultModel
	}
	if model != "" {
		return fmt.Sprintf("To use it, set in config.yaml:\n  provider: %s\n  model: %s\n  auth:\n    mode: subscription\n    provider: %s",
			provider, model, provider)
	}
	return fmt.Sprintf("To use it, set in config.yaml:\n  auth:\n    mode: subscription\n    provider: %s", provider)
}

// authCredentialState labels a credential for `auth status`.
func authCredentialState(cred *auth.Credential, now time.Time) string {
	if cred == nil {
		return "not logged in"
	}
	refreshable := strings.TrimSpace(cred.RefreshToken) != ""
	if cred.ExpiresAt.IsZero() {
		if refreshable {
			return "refreshable"
		}
		return "expired (login required)"
	}
	if now.Before(cred.ExpiresAt.Add(-authRefreshWindow)) {
		return "valid"
	}
	if refreshable {
		return "refresh due"
	}
	return "expired (login required)"
}

// formatAuthStatus renders the `auth status` table.
func formatAuthStatus(cfg *config.Config, creds []*auth.Credential, authDir string, now time.Time) string {
	var b strings.Builder
	mode := config.AuthModeAPIKey
	active := ""
	if cfg != nil {
		if strings.TrimSpace(cfg.Auth.Mode) != "" {
			mode = cfg.Auth.Mode
		}
		active = strings.TrimSpace(cfg.Auth.Provider)
	}
	fmt.Fprintf(&b, "auth mode: %s\n", mode)
	if active != "" {
		fmt.Fprintf(&b, "subscription provider: %s\n", active)
	}
	fmt.Fprintf(&b, "auth dir: %s\n\n", authDir)

	byProvider := make(map[string]*auth.Credential, len(creds))
	for _, cred := range creds {
		if cred != nil {
			byProvider[cred.Provider] = cred
		}
	}
	tw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "PROVIDER\tSTATUS\tACCOUNT\tPLAN\tEXPIRES\tPROJECT")
	for _, name := range auth.Names() {
		cred := byProvider[name]
		if cred == nil {
			fmt.Fprintf(tw, "%s\tnot logged in\t-\t-\t-\t-\n", name)
			continue
		}
		account := strings.TrimSpace(cred.AccountEmail)
		if account == "" {
			account = strings.TrimSpace(cred.AccountID)
		}
		if account == "" {
			account = "-"
		}
		plan := strings.TrimSpace(cred.PlanType)
		if plan == "" {
			plan = "-"
		}
		expires := "-"
		if !cred.ExpiresAt.IsZero() {
			expires = cred.ExpiresAt.Local().Format("2006-01-02 15:04 MST")
		}
		project := "-"
		if cred.Provider == "gemini" || cred.Provider == "antigravity" {
			project = strings.TrimSpace(cred.ProjectID)
			if project == "" {
				project = "missing"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", name, authCredentialState(cred, now), account, plan, expires, project)
	}
	_ = tw.Flush()
	if len(creds) == 0 {
		fmt.Fprintf(&b, "\nNo subscription logins yet. Run `go-agent login %s`.\n", strings.Join(auth.Names(), "` or `go-agent login "))
	}
	return b.String()
}
