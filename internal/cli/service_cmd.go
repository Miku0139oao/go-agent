package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/service"
)

func newServiceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Install the gateway as a login service (systemd, launchd, Scheduled Task)",
		Long: "Install, remove and inspect the go-agent gateway as a per-user\n" +
			"login service that starts automatically and restarts after a crash:\n" +
			"systemd --user on Linux, launchd on macOS, and a Scheduled Task on Windows.",
	}

	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Install and start the gateway service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := serviceManagerFromCmd(cmd)
			if err != nil {
				return err
			}
			ctx, stop := commandSignalContext(cmd)
			defer stop()
			report, err := m.Install(ctx)
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), report)
			return nil
		},
	}

	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Stop and remove the gateway service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := serviceManagerFromCmd(cmd)
			if err != nil {
				return err
			}
			ctx, stop := commandSignalContext(cmd)
			defer stop()
			report, err := m.Uninstall(ctx)
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), report)
			return nil
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show whether the gateway service is installed and running",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := serviceManagerFromCmd(cmd)
			if err != nil {
				return err
			}
			ctx, stop := commandSignalContext(cmd)
			defer stop()
			st, err := m.Status(ctx)
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), formatServiceStatus(st))
			return nil
		},
	}

	cmd.AddCommand(installCmd, uninstallCmd, statusCmd)
	return cmd
}

// serviceManagerFromCmd builds a Manager for the resolved executable and home.
// The service always runs the gateway, so it follows the gateway's base-home
// rules: --profile / GO_AGENT_PROFILE / a profile home are refused.
func serviceManagerFromCmd(cmd *cobra.Command) (*service.Manager, error) {
	home, err := gatewayBaseHome(cmd)
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("service: locate the go-agent executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return service.New(service.Options{
		Executable: exe,
		Home:       home,
		WorkDir:    workdirFromCmd(cmd),
	}), nil
}

// formatServiceStatus renders a Status for the terminal.
func formatServiceStatus(st service.Status) string {
	state := "not installed"
	if st.Installed {
		state = "installed"
	}
	if st.Running {
		state = "installed, running"
	} else if st.Installed {
		state = "installed, not running"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "service: %s\n", state)
	fmt.Fprintf(&b, "  platform:   %s\n", st.Platform)
	if strings.TrimSpace(st.Path) != "" {
		fmt.Fprintf(&b, "  definition: %s\n", st.Path)
	}
	if strings.TrimSpace(st.Detail) != "" {
		fmt.Fprintf(&b, "  %s\n", st.Detail)
	}
	return b.String()
}
