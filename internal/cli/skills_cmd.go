package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/curator"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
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

	var curateDryRun bool
	curateCmd := &cobra.Command{
		Use:   "curate",
		Short: "Mark stale agent-created skills and archive unused ones",
		Long: `Review usage metadata for agent-created skills: skills unused for 14 days
are marked stale, and skills unused for 30 days move to skills/.archive/
(restore with "go-agent skills restore <name>"). User-installed skills and
skills without usage metadata are never touched.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSkillsCurate(cmd, curateDryRun)
		},
	}
	curateCmd.Flags().BoolVar(&curateDryRun, "dry-run", false, "report what would happen without changing anything")

	restoreCmd := &cobra.Command{
		Use:   "restore <name>",
		Short: "Restore an archived skill to its original location",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsRestore(cmd, args[0])
		},
	}

	pendingCmd := &cobra.Command{
		Use:   "pending",
		Short: "Show skill writes staged for approval (skills.write_approval)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSkillsPending(cmd)
		},
	}
	approveCmd := &cobra.Command{
		Use:   "approve <id|all>",
		Short: "Apply staged skill writes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsApprove(cmd, args[0])
		},
	}
	discardCmd := &cobra.Command{
		Use:   "discard <id|all>",
		Short: "Discard staged skill writes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsDiscard(cmd, args[0])
		},
	}

	pinCmd := &cobra.Command{
		Use:   "pin <name>",
		Short: "Pin a skill: the curator and the agent must not delete it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsProtection(cmd, "pin", args[0])
		},
	}
	unpinCmd := &cobra.Command{
		Use:   "unpin <name>",
		Short: "Unpin a skill",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsProtection(cmd, "unpin", args[0])
		},
	}
	lockCmd := &cobra.Command{
		Use:   "lock <name>",
		Short: "Lock a skill: the agent cannot create, patch, write or delete it",
		Long: `Lock a skill against agent modifications. This is a policy guard, not a
filesystem sandbox: you (and tools outside skill_manage) can still edit files
under the skills directory. The curator also never touches a locked skill.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsProtection(cmd, "lock", args[0])
		},
	}
	unlockCmd := &cobra.Command{
		Use:   "unlock <name>",
		Short: "Unlock a skill",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsProtection(cmd, "unlock", args[0])
		},
	}

	var auditLimit int
	auditCmd := &cobra.Command{
		Use:   "audit",
		Short: "Show the curator and protection audit trail",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSkillsAudit(cmd, auditLimit)
		},
	}
	auditCmd.Flags().IntVar(&auditLimit, "limit", 50, "maximum number of audit entries to show")

	cmd.AddCommand(listCmd, viewCmd, installCmd, curateCmd, restoreCmd, pendingCmd, approveCmd, discardCmd,
		pinCmd, unpinCmd, lockCmd, unlockCmd, auditCmd)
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
	// Record user origin so the curator never archives installed skills.
	if st, _, serr := openStoreOnly(cmd); serr == nil {
		for _, result := range results {
			_ = st.RecordSkillCreated(ctx, result.Name, store.SkillOriginUser)
		}
		_ = st.Close()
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
	// Annotate agent-created skills the curator has marked stale, and any
	// user-protected (pinned/locked) skills.
	usageByName := map[string]*store.SkillUsage{}
	if st, _, serr := openStoreOnly(cmd); serr == nil {
		if usages, uerr := st.ListSkillUsage(context.Background()); uerr == nil {
			for _, u := range usages {
				usageByName[u.Name] = u
			}
		}
		_ = st.Close()
	}
	for _, meta := range list {
		line := meta.Name
		if meta.Category != "" {
			line += " [" + meta.Category + "]"
		}
		if meta.Source != "" {
			line += " (" + meta.Source + ")"
		}
		if u := usageByName[meta.Name]; u != nil {
			if u.Stale {
				line += " (stale)"
			}
			if u.Pinned {
				line += " (pinned)"
			}
			if u.Locked {
				line += " (locked)"
			}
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

// runSkillsCurate applies the curator policy to agent-created skills. Output
// is byte-compatible with the original inline implementation; orchestration,
// pin/lock protection and the audit trail live in internal/curator.
func runSkillsCurate(cmd *cobra.Command, dryRun bool) error {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	cur := curator.New(curator.Options{
		Store:     st,
		Loader:    newSkillsLoader(cfg, paths),
		SkillsDir: paths.SkillsDir,
	})
	result, err := cur.Run(context.Background(), curator.RunOptions{
		Trigger: curator.TriggerManual,
		DryRun:  dryRun,
	})
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	errOut := cmd.ErrOrStderr()
	// Errors carries archive failures ("archive <skill>: <err>") and store
	// problems in the same wording the inline implementation used.
	for _, entry := range result.Errors {
		fmt.Fprintln(errOut, entry)
	}
	for _, action := range result.Actions {
		switch action.Kind {
		case curator.ActionArchive:
			if dryRun {
				fmt.Fprintf(out, "would archive %s (agent-created, unused since %s)\n",
					action.Skill, action.Ref.Format("2006-01-02"))
				continue
			}
			fmt.Fprintf(out, "archived %s -> %s\n", action.Skill, action.Dest)
		case curator.ActionMarkStale:
			if dryRun {
				fmt.Fprintf(out, "would mark stale: %s (agent-created, unused since %s)\n",
					action.Skill, action.Ref.Format("2006-01-02"))
				continue
			}
			fmt.Fprintf(out, "marked stale: %s (unused since %s; archived after %s)\n",
				action.Skill, action.Ref.Format("2006-01-02"),
				action.UntilArchive.Round(24*time.Hour))
		case curator.ActionClearStale:
			fmt.Fprintf(out, "cleared stale mark: %s\n", action.Skill)
		case curator.ActionArchiveFailed:
			// Already reported through result.Errors; do not print twice.
		}
	}
	if result.MarkedStale == 0 && result.Archived == 0 && result.ArchiveFailed == 0 {
		fmt.Fprintln(out, "nothing to curate: no agent-created skills are due")
	}
	return nil
}

// runSkillsProtection implements pin/unpin/lock/unlock: verify the skill is
// installed, update the protection flag and record one audit row.
func runSkillsProtection(cmd *cobra.Command, verb, name string) error {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("skill name is required")
	}
	list, err := newSkillsLoader(cfg, paths).List()
	if err != nil {
		return err
	}
	found := false
	for _, meta := range list {
		if meta.Name == name {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("skill %q is not installed", name)
	}

	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()

	var (
		auditAction string
		message     string
		setErr      error
	)
	switch verb {
	case "pin":
		setErr = st.SetSkillPinned(ctx, name, true)
		auditAction, message = store.SkillAuditProtectionPin, "pinned skill %s\n"
	case "unpin":
		setErr = st.SetSkillPinned(ctx, name, false)
		auditAction, message = store.SkillAuditProtectionUnpin, "unpinned skill %s\n"
	case "lock":
		setErr = st.SetSkillLocked(ctx, name, true)
		auditAction, message = store.SkillAuditProtectionLock, "locked skill %s\n"
	case "unlock":
		setErr = st.SetSkillLocked(ctx, name, false)
		auditAction, message = store.SkillAuditProtectionUnlock, "unlocked skill %s\n"
	default:
		return fmt.Errorf("unknown skill protection verb %q", verb)
	}
	if setErr != nil {
		return setErr
	}
	if err := st.RecordSkillAudit(ctx, name, auditAction, ""); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), message, name)
	return nil
}

// runSkillsAudit prints the audit trail, newest first.
func runSkillsAudit(cmd *cobra.Command, limit int) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	entries, err := st.ListSkillAudit(context.Background(), limit)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(entries) == 0 {
		fmt.Fprintln(out, "no skill audit entries")
		return nil
	}
	fmt.Fprintf(out, "%-19s  %-20s  %-26s  %s\n", "TIMESTAMP", "SKILL", "ACTION", "DETAIL")
	for _, entry := range entries {
		fmt.Fprintf(out, "%s  %-20s  %-26s  %s\n",
			entry.At.Local().Format("2006-01-02 15:04:05"),
			clip(dash(entry.Skill), 20),
			entry.Action,
			entry.Detail)
	}
	return nil
}

// runSkillsRestore moves an archived skill back into the active tree.
func runSkillsRestore(cmd *cobra.Command, name string) error {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	dest, err := skills.RestoreSkill(paths.SkillsDir, name)
	if err != nil {
		return err
	}
	if st, _, serr := openStoreOnly(cmd); serr == nil {
		ctx := context.Background()
		_ = st.RecordSkillUse(ctx, name) // fresh grace period after restoring
		_ = st.SetSkillFlags(ctx, name, false, false)
		_ = st.Close()
	}
	_ = cfg
	fmt.Fprintf(cmd.OutOrStdout(), "restored skill %s to %s\n", name, dest)
	return nil
}

// skillsPendingDir resolves the staging directory for a home.
func skillsPendingDir(cmd *cobra.Command) (string, error) {
	_, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return "", err
	}
	return skills.PendingDir(paths.SkillsDir), nil
}

// pendingSkillOps loads the staged operations selected by target ("all" or one
// ID).
func pendingSkillOps(dir, target string) ([]skills.PendingOp, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, errors.New("usage: specify a pending id or \"all\"")
	}
	if strings.EqualFold(target, "all") {
		return skills.ListPendingOps(dir)
	}
	op, err := skills.LoadPendingOp(dir, target)
	if err != nil {
		return nil, err
	}
	return []skills.PendingOp{op}, nil
}

// runSkillsPending lists staged skill writes with their diffs.
func runSkillsPending(cmd *cobra.Command) error {
	dir, err := skillsPendingDir(cmd)
	if err != nil {
		return err
	}
	ops, err := skills.ListPendingOps(dir)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(ops) == 0 {
		fmt.Fprintf(out, "no pending skill changes in %s\n", dir)
		fmt.Fprintln(out, "Enable staging with: go-agent config set skills.write_approval true")
		return nil
	}
	fmt.Fprintf(out, "%d pending skill change(s) in %s\n", len(ops), dir)
	for _, op := range ops {
		fmt.Fprintf(out, "\n%s  %s\n", op.CreatedAt.Local().Format("2006-01-02 15:04:05"), op.ID)
		for _, line := range strings.Split(op.Diff(), "\n") {
			fmt.Fprintf(out, "    %s\n", line)
		}
	}
	fmt.Fprintln(out, "\napprove with: go-agent skills approve <id|all>")
	fmt.Fprintln(out, "discard with: go-agent skills discard <id|all>")
	return nil
}

// runSkillsApprove applies staged skill writes through a real manager.
func runSkillsApprove(cmd *cobra.Command, target string) error {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	dir := skills.PendingDir(paths.SkillsDir)
	ops, err := pendingSkillOps(dir, target)
	if err != nil {
		return err
	}
	mgr := skills.NewManager(paths.SkillsDir, newSkillsLoader(cfg, paths))
	ctx := context.Background()
	mgr.OnCreate = func(name string) {
		_ = st.RecordSkillCreated(ctx, name, store.SkillOriginAgent)
	}
	mgr.OnDelete = func(name string) {
		_ = st.DeleteSkillMeta(ctx, name)
	}

	out := cmd.OutOrStdout()
	failed := false
	for _, op := range ops {
		if err := skills.ApplyPendingOp(mgr, dir, op); err != nil {
			failed = true
			fmt.Fprintf(cmd.ErrOrStderr(), "apply %s %s %q: %v\n", op.ID, op.Action, op.Name, err)
			continue
		}
		fmt.Fprintf(out, "applied %s (%s %s)\n", op.ID, op.Action, op.Name)
	}
	if failed {
		return errors.New("some pending skill changes could not be applied; see the errors above")
	}
	return nil
}

// runSkillsDiscard deletes staged skill writes.
func runSkillsDiscard(cmd *cobra.Command, target string) error {
	dir, err := skillsPendingDir(cmd)
	if err != nil {
		return err
	}
	ops, err := pendingSkillOps(dir, target)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	for _, op := range ops {
		if err := skills.RemovePendingOp(dir, op.ID); err != nil {
			return err
		}
		fmt.Fprintf(out, "discarded %s (%s %s)\n", op.ID, op.Action, op.Name)
	}
	return nil
}
