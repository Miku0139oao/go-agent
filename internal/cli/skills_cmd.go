package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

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

	cmd.AddCommand(listCmd, viewCmd)
	return cmd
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
