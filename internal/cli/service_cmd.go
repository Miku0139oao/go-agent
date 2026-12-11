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
			"systemd --user on Linux, launchd on macOS, and a Scheduled Task on Windows.\n\n" +
			"--name and --args install a different service definition, for example the\n" +
			"guest MCP server:\n" +
			"  go-agent service install --name go-agent-mcp --args \"mcp serve\"",
	}
	cmd.PersistentFlags().String("name", "",
		"service name (default "+service.DefaultName+"; custom names install <name>.service / com.go-agent.<name> / Scheduled Task <name>)")
	cmd.PersistentFlags().String("args", "",
		`command the service runs (default "gateway start"; e.g. "mcp serve")`)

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
// The default service runs the gateway and follows its base-home rules
// (--profile / GO_AGENT_PROFILE / a profile home are refused). A custom
// definition — a non-default --name or --args (for example "mcp serve") — may
// run from a profile home, because that is exactly how the guest MCP server is
// deployed; status/uninstall must resolve the same home install used.
func serviceManagerFromCmd(cmd *cobra.Command) (*service.Manager, error) {
	name, _ := cmd.Flags().GetString("name")
	args, _ := cmd.Flags().GetString("args")
	// Compare normalized values, the same way Manager will: a name that
	// sanitizes to the default, or args that parse to "gateway start", install
	// the default gateway definition and must therefore follow its base-home
	// rules.
	customName := strings.TrimSpace(name)
	if customName != "" && service.NormalizeServiceName(customName) == service.DefaultName {
		customName = ""
	}
	customArgs := strings.TrimSpace(args)
	if customArgs != "" {
		parsed, parseErr := service.ParseArgs(customArgs)
		if parseErr != nil {
			// Fail here rather than let Manager fall back to whitespace
			// splitting and install a service whose command line was mistyped.
			return nil, fmt.Errorf("service: --args: %w", parseErr)
		}
		if len(parsed) == 2 && parsed[0] == "gateway" && parsed[1] == "start" {
			customArgs = ""
		}
	}
	var home string
	var err error
	if customName != "" || customArgs != "" {
		home, err = effectiveHomeFromCmd(cmd)
	} else {
		home, err = gatewayBaseHome(cmd)
	}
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
		Name:       name,
		Args:       args,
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
