package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"go-agent/internal/skills"
)

// skillsArchiveBaseURLEnv optionally overrides the tarball host used by
// `go-agent skills install`. It exists so tests (and offline mirrors) can point
// the installer at a local server; it is empty in normal use.
const skillsArchiveBaseURLEnv = "GO_AGENT_SKILLS_ARCHIVE_BASE_URL"

func newSkillsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skills",
		Short: "List installed skills and view their instructions",
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List installed skills",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSkillsList(cmd)
		},
	}

	viewCmd := &cobra.Command{
		Use:   "view <name> [support-file]",
		Short: "Show a skill's instructions or one of its support files",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			supportFile := ""
			if len(args) == 2 {
				supportFile = args[1]
			}
			return runSkillsView(cmd, args[0], supportFile)
		},
	}

	var (
		installCategory      string
		installOverwrite     bool
		installAllowWarnings bool
	)
	installCmd := &cobra.Command{
		Use:   "install <github-owner/repo-or-url>",
		Short: "Install skills from a GitHub repository",
		Long: `Download a repository tarball from GitHub and install every skill found
(SKILL.md plus references/, scripts/, templates/ and assets/).

Supported sources:
  owner/repo
  owner/repo/sub/path
  https://github.com/owner/repo
  https://github.com/owner/repo/tree/<ref>[/<subpath>]

Archives are validated before anything is written; symlinks, absolute paths and
".." traversal abort the install. Content that trips the security lint is
refused unless you pass --allow-warnings.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsInstall(cmd, args[0], skills.InstallOptions{
				Category:      strings.TrimSpace(installCategory),
				Overwrite:     installOverwrite,
				AllowWarnings: installAllowWarnings,
			})
		},
	}
	installCmd.Flags().StringVar(&installCategory, "category", "",
		"install under this category folder, e.g. devops/containers")
	installCmd.Flags().BoolVarP(&installOverwrite, "overwrite", "f", false,
		"replace an existing skill with the same name")
	installCmd.Flags().BoolVar(&installAllowWarnings, "allow-warnings", false,
		"install even when security lint warnings are found (only for sources you trust)")

	cmd.AddCommand(listCmd, viewCmd, installCmd)
	return cmd
}

// runSkillsInstall downloads and installs skills from a GitHub source into the
// configured skills directory.
func runSkillsInstall(cmd *cobra.Command, source string, opts skills.InstallOptions) error {
	_, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	if base := strings.TrimSpace(os.Getenv(skillsArchiveBaseURLEnv)); base != "" {
		opts.ArchiveBaseURL = base
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	results, err := skills.InstallFromGitHub(ctx, paths.SkillsDir, source, opts)
	if err != nil {
		return reportSkillsInstallError(cmd, source, err)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "installed %d skill(s) into %s\n", len(results), paths.SkillsDir)
	for _, result := range results {
		name := result.Name
		if result.Category != "" {
			name += " [" + result.Category + "]"
		}
		fmt.Fprintf(out, "\n  %s\n", name)
		if desc := strings.TrimSpace(result.Description); desc != "" {
			fmt.Fprintf(out, "    %s\n", clip(desc, 120))
		}
		fmt.Fprintf(out, "    files: %d\n", result.Files)
		fmt.Fprintf(out, "    dir:   %s\n", result.Dir)
		if len(result.Warnings) > 0 {
			fmt.Fprintln(out, "    warnings (installed because --allow-warnings was set):")
			for _, warning := range result.Warnings {
				fmt.Fprintf(out, "      - %s\n", warning)
			}
		}
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "next: run `go-agent skills list` to see the installed skills.")
	return nil
}

// reportSkillsInstallError prints actionable guidance for the common install
// failures and returns the original error for a non-zero exit.
func reportSkillsInstallError(cmd *cobra.Command, source string, err error) error {
	errOut := cmd.ErrOrStderr()
	switch {
	case errors.Is(err, skills.ErrLintWarnings):
		fmt.Fprintln(errOut, "install refused: the skill content triggered security lint warnings:")
		fmt.Fprintln(errOut, err)
		fmt.Fprintln(errOut)
		fmt.Fprintln(errOut, "Nothing was installed. Review the warnings above.")
		fmt.Fprintln(errOut, "Only if you trust this source, re-run with --allow-warnings:")
		fmt.Fprintf(errOut, "  go-agent skills install %s --allow-warnings\n", source)
	case errors.Is(err, skills.ErrSkillExists):
		fmt.Fprintln(errOut, err)
		fmt.Fprintln(errOut, "Re-run with --overwrite to replace the installed skill:")
		fmt.Fprintf(errOut, "  go-agent skills install %s --overwrite\n", source)
	}
	return err
}

// runSkillsList prints every enabled skill.
func runSkillsList(cmd *cobra.Command) error {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	// Initialize a loader with the same configuration the agent uses.
	loader := newSkillsLoader(cfg, paths)

	list, err := loader.List()
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(list) == 0 {
		fmt.Fprintf(out, "no skills installed in %s\n", paths.SkillsDir)
		return nil
	}
	for _, meta := range list {
		line := meta.Name
		if meta.Category != "" {
			line += " [" + meta.Category + "]"
		}
		if meta.Source != "" {
			line += " (" + meta.Source + ")"
		}
		fmt.Fprintln(out, line)
		if desc := strings.TrimSpace(meta.Description); desc != "" {
			fmt.Fprintf(out, "  %s\n", clip(desc, 120))
		}
	}
	return nil
}

// runSkillsView prints a skill's body, or one support file when given.
func runSkillsView(cmd *cobra.Command, name, supportFile string) error {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	loader := newSkillsLoader(cfg, paths)
	out := cmd.OutOrStdout()

	if strings.TrimSpace(supportFile) != "" {
		content, err := loader.ViewFile(name, supportFile)
		if err != nil {
			return err
		}
		fmt.Fprint(out, content)
		if !strings.HasSuffix(content, "\n") {
			fmt.Fprintln(out)
		}
		return nil
	}

	detail, err := loader.View(name)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "name:        %s\n", detail.Meta.Name)
	fmt.Fprintf(out, "category:    %s\n", dash(detail.Meta.Category))
	fmt.Fprintf(out, "source:      %s\n", dash(detail.Meta.Source))
	fmt.Fprintf(out, "directory:   %s\n", detail.Meta.Dir)
	fmt.Fprintf(out, "description: %s\n", dash(detail.Meta.Description))
	if len(detail.Meta.Tags) > 0 {
		fmt.Fprintf(out, "tags:        %s\n", strings.Join(detail.Meta.Tags, ", "))
	}
	if len(detail.SupportFiles) > 0 {
		fmt.Fprintf(out, "support:     %s\n", strings.Join(detail.SupportFiles, ", "))
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, detail.Content)
	return nil
}
