package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// newProfileCmd builds `go-agent profile`, the manager for isolated profiles.
// Profiles always live under the base home (<home>/profiles/<name>); the
// built-in "default" profile is the base home itself, so the profile command
// resolves the base home rather than the active profile's home.
func newProfileCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "Manage isolated profiles (separate config, memory and sessions)",
		Long: `Profiles are self-contained go-agent homes.

The built-in "default" profile is the base home itself. Every other profile
lives under <home>/profiles/<name> with its own config.yaml, .env, sessions,
memory and skills, so profiles never share state. Select one per run with
--profile <name>, with GO_AGENT_PROFILE, or as the default with
'go-agent profile use <name>'.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List profiles and mark the active one",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runProfileList(cmd)
		},
	}

	currentCmd := &cobra.Command{
		Use:   "current",
		Short: "Print the active profile and its home directory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runProfileCurrent(cmd)
		},
	}

	var (
		preset  string
		copyEnv bool
	)
	createCmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a new isolated profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProfileCreate(cmd, args[0], config.CreateProfileOptions{
				Preset:     preset,
				CopyLLMEnv: copyEnv,
			})
		},
	}
	createCmd.Flags().StringVar(&preset, "preset", "",
		"profile preset: default or guest (a profile named guest defaults to the guest preset)")
	createCmd.Flags().BoolVar(&copyEnv, "copy-env", false,
		"copy LLM API keys (never gateway tokens) from the base .env")

	useCmd := &cobra.Command{
		Use:   "use <name>",
		Short: "Make a profile the default active profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProfileUse(cmd, args[0])
		},
	}

	var force bool
	deleteCmd := &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a profile and all of its data",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProfileDelete(cmd, args[0], force)
		},
	}
	deleteCmd.Flags().BoolVar(&force, "force", false,
		"delete the profile even when it is active (resets the active profile to default)")

	cmd.AddCommand(listCmd, currentCmd, createCmd, useCmd, deleteCmd)
	return cmd
}

// runProfileList prints every profile with the active one marked by "*".
func runProfileList(cmd *cobra.Command) error {
	baseHome := homeFromCmd(cmd)
	profiles, err := config.ListProfiles(baseHome)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "%-1s %-16s %-20s %-16s %-8s %s\n", "", "NAME", "MODEL", "APPROVAL", "SANDBOX", "HOME")
	for _, p := range profiles {
		marker := " "
		if p.Active {
			marker = "*"
		}
		fmt.Fprintf(out, "%-1s %-16s %-20s %-16s %-8s %s\n",
			marker,
			clip(p.Name, 16),
			clip(dash(p.Model), 20),
			clip(dash(p.ApprovalMode), 16),
			clip(dash(p.SandboxBackend), 8),
			p.HomeDir,
		)
	}
	return nil
}

// runProfileCurrent prints the active profile and the home backing it.
func runProfileCurrent(cmd *cobra.Command) error {
	name, homeDir, err := config.ResolveProfileHome(homeFromCmd(cmd), "")
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "profile: %s\n", name)
	fmt.Fprintf(out, "home:    %s\n", homeDir)
	return nil
}

// runProfileCreate creates a profile and prints how to use it.
func runProfileCreate(cmd *cobra.Command, name string, opts config.CreateProfileOptions) error {
	info, err := config.CreateProfile(homeFromCmd(cmd), name, opts)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "created profile %q\n", info.Name)
	fmt.Fprintf(out, "  home:           %s\n", info.HomeDir)
	fmt.Fprintf(out, "  provider/model: %s / %s\n", dash(info.Provider), dash(info.Model))
	fmt.Fprintf(out, "  approval:       %s\n", dash(info.ApprovalMode))
	fmt.Fprintln(out)
	fmt.Fprintln(out, "use it with:")
	fmt.Fprintf(out, "  go-agent --profile %s\n", info.Name)
	fmt.Fprintf(out, "  go-agent profile use %s\n", info.Name)
	return nil
}

// runProfileUse records name as the default active profile.
func runProfileUse(cmd *cobra.Command, name string) error {
	name = strings.TrimSpace(name)
	if err := config.SetActiveProfile(homeFromCmd(cmd), name); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if name == config.DefaultProfileName {
		fmt.Fprintf(out, "active profile: %s (selection cleared)\n", config.DefaultProfileName)
		return nil
	}
	fmt.Fprintf(out, "active profile: %s\n", name)
	return nil
}

// runProfileDelete removes a profile, reporting when the active selection was
// reset to default.
func runProfileDelete(cmd *cobra.Command, name string, force bool) error {
	baseHome := homeFromCmd(cmd)
	wasActive := config.ActiveProfile(baseHome) == name
	if err := config.DeleteProfile(baseHome, name, force); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "deleted profile %q\n", name)
	if wasActive {
		fmt.Fprintf(out, "active profile reset to %s\n", config.DefaultProfileName)
	}
	return nil
}
