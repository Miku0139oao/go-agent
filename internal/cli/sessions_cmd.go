package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/embeddings"
	"github.com/Miku0139oao/go-agent/internal/retention"
	"github.com/Miku0139oao/go-agent/internal/store"
)

func newSessionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sessions",
		Short: "List, search, archive, prune and delete saved sessions",
	}

	var (
		listLimit int
		listAll   bool
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List recent sessions (archived sessions are hidden unless --all)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSessionsList(cmd, listLimit, listAll)
		},
	}
	listCmd.Flags().IntVar(&listLimit, "limit", 20, "maximum number of sessions to show")
	listCmd.Flags().BoolVar(&listAll, "all", false, "include archived sessions (marked in the title)")

	var searchLimit int
	searchCmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search message history across every session (FTS5)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSessionsSearch(cmd, args[0], searchLimit)
		},
	}
	searchCmd.Flags().IntVar(&searchLimit, "limit", 10, "maximum number of matches to show")

	var deleteForce bool
	deleteCmd := &cobra.Command{
		Use:   "delete <id>",
		Short: "Delete a session and all of its messages",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSessionsDelete(cmd, args[0], deleteForce)
		},
	}
	deleteCmd.Flags().BoolVar(&deleteForce, "force", false,
		"delete even when a running gateway may still be using the session")

	archiveCmd := &cobra.Command{
		Use:   "archive <id>",
		Short: "Hide a session from default listings (reversible)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSessionsArchive(cmd, args[0], true)
		},
	}
	unarchiveCmd := &cobra.Command{
		Use:   "unarchive <id>",
		Short: "Make an archived session visible again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSessionsArchive(cmd, args[0], false)
		},
	}

	var (
		pruneDryRun         bool
		pruneYes            bool
		pruneArchiveAfter   int
		pruneAfter          int
		pruneMaxSessions    int
		pruneCronRunDays    int
		pruneCheckpointDays int
		pruneSpillDays      int
		pruneVacuum         string
	)
	pruneCmd := &cobra.Command{
		Use:   "prune",
		Short: "Archive, prune and vacuum according to the retention policy",
		Long: "Show the retention plan (archive idle sessions, prune old sessions and their\n" +
			"checkpoint/spill files, prune cron history, optionally vacuum) and apply it\n" +
			"only with --yes. --dry-run never writes. Day counts of 0 mean the built-in\n" +
			"default; negative values disable that sweep. Archived sessions remain\n" +
			"searchable until they are pruned.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSessionsPrune(cmd, pruneOptions{
				DryRun:         pruneDryRun,
				Yes:            pruneYes,
				ArchiveAfter:   pruneArchiveAfter,
				PruneAfter:     pruneAfter,
				MaxSessions:    pruneMaxSessions,
				CronRunDays:    pruneCronRunDays,
				CheckpointDays: pruneCheckpointDays,
				SpillDays:      pruneSpillDays,
				Vacuum:         pruneVacuum,
			})
		},
	}
	flags := pruneCmd.Flags()
	flags.BoolVar(&pruneDryRun, "dry-run", false, "print the plan and never write")
	flags.BoolVar(&pruneYes, "yes", false, "apply the plan (without it the command refuses to delete)")
	flags.IntVar(&pruneArchiveAfter, "archive-after-days", 0, "archive sessions idle this many days (0 = config/default)")
	flags.IntVar(&pruneAfter, "prune-after-days", 0, "delete sessions idle this many days (0 = config/default, -1 disables)")
	flags.IntVar(&pruneMaxSessions, "max-sessions", 0, "keep the newest N sessions (0 = no cap)")
	flags.IntVar(&pruneCronRunDays, "cron-run-days", 0, "delete cron run history older than this (0 = config/default)")
	flags.IntVar(&pruneCheckpointDays, "checkpoint-days", 0, "delete rollback snapshots older than this (0 = config/default)")
	flags.IntVar(&pruneSpillDays, "spill-days", 0, "delete spilled tool output older than this (0 = config/default)")
	flags.StringVar(&pruneVacuum, "vacuum", "", "auto|always|never (empty = config/default)")

	var (
		reindexLimit int
		reindexReset bool
	)
	reindexCmd := &cobra.Command{
		Use:   "reindex",
		Short: "Build or refresh semantic embeddings for past messages",
		Long: "Build or refresh semantic embeddings for past messages.\n" +
			"Requires embeddings.enabled and uses the configured endpoint and model;\n" +
			"it runs in the foreground, one batch at a time, and prints how many\n" +
			"messages it indexed. --reset first deletes embeddings made by a\n" +
			"previous model.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSessionsReindex(cmd, reindexLimit, reindexReset)
		},
	}
	reindexCmd.Flags().IntVar(&reindexLimit, "limit", 0, "maximum messages to index (0 = all)")
	reindexCmd.Flags().BoolVar(&reindexReset, "reset", false, "delete embeddings from other models first")

	cmd.AddCommand(listCmd, searchCmd, deleteCmd, archiveCmd, unarchiveCmd, pruneCmd, reindexCmd)
	return cmd
}

// runSessionsList prints sessions, most recently updated first. Archived
// sessions are hidden unless all is set, in which case they are marked.
func runSessionsList(cmd *cobra.Command, limit int, all bool) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	var sessions []*store.Session
	var archived map[string]bool
	if all {
		sessions, err = st.ListSessions(ctx, limit, 0)
		if err == nil {
			archived, err = st.ArchivedSessionIDs(ctx, 0)
		}
	} else {
		sessions, err = st.ListVisibleSessions(ctx, limit, 0)
	}
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(sessions) == 0 {
		fmt.Fprintln(out, "no sessions found")
		return nil
	}
	fmt.Fprintf(out, "%-36s  %-8s  %-20s  %-16s  %s\n", "ID", "SOURCE", "MODEL", "UPDATED", "TITLE")
	for _, sess := range sessions {
		title := strings.TrimSpace(sess.Title)
		if title == "" {
			title = "(untitled)"
		}
		if archived[sess.ID] {
			title = "[archived] " + title
		}
		fmt.Fprintf(out, "%-36s  %-8s  %-20s  %-16s  %s\n",
			sess.ID,
			clip(sess.Source, 8),
			clip(sess.Model, 20),
			sess.UpdatedAt.Local().Format("2006-01-02 15:04"),
			clip(title, 60),
		)
	}
	return nil
}

// runSessionsSearch searches all message content, including compressed history.
func runSessionsSearch(cmd *cobra.Command, query string, limit int) error {
	if strings.TrimSpace(query) == "" {
		return errors.New("search query must not be empty")
	}
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	hits, err := st.SearchMessages(context.Background(), query, "", limit)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(hits) == 0 {
		fmt.Fprintf(out, "no matches for %q\n", query)
		return nil
	}
	for _, hit := range hits {
		title := strings.TrimSpace(hit.SessionTitle)
		if title == "" {
			title = "(untitled)"
		}
		fmt.Fprintf(out, "%s  %-9s  %s\n", hit.SessionID, hit.Role, hit.Snippet)
		fmt.Fprintf(out, "  %s  %s  %s\n", dash(hit.Source), clip(title, 60),
			hit.CreatedAt.Local().Format("2006-01-02 15:04"))
	}
	return nil
}

// runSessionsDelete removes one session and its messages. The newest session
// of a gateway chat is refused without --force: a running gateway process may
// still hold it, and deleting it would fail that chat's later writes on the
// messages→sessions foreign key (the 2026-12-03 FK 787 incident).
func runSessionsDelete(cmd *cobra.Command, id string, force bool) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	trimmed := strings.TrimSpace(id)
	sess, err := st.GetSession(ctx, trimmed)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("session %q not found", id)
	}
	if err != nil {
		return err
	}
	if !force && sess.Source != "cli" && strings.TrimSpace(sess.ExternalChatID) != "" {
		latest, err := st.FindLatestSessionByExternalChat(ctx, sess.Source, sess.ExternalChatID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && latest != nil && latest.ID == sess.ID {
			return fmt.Errorf("refusing to delete session %s: it is the newest session of %s chat %s "+
				"and a running gateway may still be using it; stop that chat (or the bot) first, "+
				"or pass --force to delete anyway", trimmed, sess.Source, sess.ExternalChatID)
		}
	}
	if err := st.DeleteSession(ctx, trimmed); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("session %q not found", id)
		}
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "deleted session %s\n", id)
	return nil
}

// runSessionsArchive archives or unarchives one session.
func runSessionsArchive(cmd *cobra.Command, id string, archive bool) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	var (
		changed bool
		done    string
	)
	if archive {
		changed, err = st.ArchiveSession(ctx, id, time.Now())
		done = "archived"
	} else {
		changed, err = st.UnarchiveSession(ctx, id)
		done = "unarchived"
	}
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("session %q not found", id)
	}
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if !changed {
		fmt.Fprintf(out, "session %s was already in the requested state\n", strings.TrimSpace(id))
		return nil
	}
	fmt.Fprintf(out, "%s session %s\n", done, strings.TrimSpace(id))
	return nil
}

// pruneOptions carries the flag overrides for `sessions prune`.
type pruneOptions struct {
	DryRun         bool
	Yes            bool
	ArchiveAfter   int
	PruneAfter     int
	MaxSessions    int
	CronRunDays    int
	CheckpointDays int
	SpillDays      int
	Vacuum         string
}

// runSessionsPrune prints the plan and applies it only with --yes.
func runSessionsPrune(cmd *cobra.Command, flags pruneOptions) error {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	st, err := store.Open(paths.StateDB)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	rc := cfg.Retention
	if cmd.Flags().Changed("archive-after-days") {
		rc.ArchiveAfterDays = flags.ArchiveAfter
	}
	if cmd.Flags().Changed("prune-after-days") {
		rc.PruneAfterDays = flags.PruneAfter
	}
	if cmd.Flags().Changed("max-sessions") {
		rc.MaxSessions = flags.MaxSessions
	}
	if cmd.Flags().Changed("cron-run-days") {
		rc.CronRunDays = flags.CronRunDays
	}
	if cmd.Flags().Changed("checkpoint-days") {
		rc.CheckpointDays = flags.CheckpointDays
	}
	if cmd.Flags().Changed("spill-days") {
		rc.SpillDays = flags.SpillDays
	}
	if cmd.Flags().Changed("vacuum") {
		rc.Vacuum = flags.Vacuum
	}
	opts := retention.Options{
		Store:   st,
		HomeDir: paths.Home,
		TmpDir:  paths.TmpDir,
		Config:  rc,
		DryRun:  true,
	}
	ctx := context.Background()
	plan, err := retention.Sweep(ctx, opts)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	printPrunePlan(out, plan, rc)

	if flags.DryRun {
		return nil
	}
	if !flags.Yes {
		return errors.New("refusing to prune without --yes: review the plan above, then re-run with --yes to apply it")
	}

	opts.DryRun = false
	report, err := retention.Sweep(ctx, opts)
	if err != nil {
		return err
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "archived %d session(s)\n", len(report.ArchivedIDs))
	fmt.Fprintf(out, "pruned %d session(s), %d message(s), %d subagent job(s)\n",
		report.PrunedSessions, report.PrunedMessages, report.PrunedSubagentJobs)
	fmt.Fprintf(out, "pruned %d cron run(s); removed %d checkpoint file(s) and %d spill file(s)\n",
		report.PrunedCronRuns, report.CheckpointFiles, report.SpillFiles)
	fmt.Fprintf(out, "freed %d bytes; vacuumed=%t\n", report.FreedBytes, report.Vacuumed)
	for _, warning := range report.Warnings {
		fmt.Fprintf(out, "warning: %s\n", warning)
	}
	return nil
}

// printPrunePlan renders the dry-run plan as a table plus totals.
func printPrunePlan(out io.Writer, report retention.Report, cfg config.RetentionConfig) {
	fmt.Fprintln(out, "retention plan (nothing has been changed yet)")
	if cfg.ArchiveAfterDays > 0 {
		fmt.Fprintf(out, "would archive %d idle session(s)\n", len(report.ArchivedIDs))
	} else {
		fmt.Fprintln(out, "archiving is disabled")
	}
	if report.Candidates == nil {
		fmt.Fprintln(out, "no sessions would be pruned")
		return
	}
	fmt.Fprintf(out, "%-36s  %-8s  %-16s  %-16s  %6s  %9s  %10s  %11s  %11s  %s\n",
		"ID", "SOURCE", "UPDATED", "ARCHIVED", "MSGS", "SUBAGENTS", "CKPT FILES", "CKPT BYTES", "SPILL BYTES", "TITLE")
	var checkpointBytes, spillBytes int64
	for _, candidate := range report.Candidates {
		title := strings.TrimSpace(candidate.Title)
		if title == "" {
			title = "(untitled)"
		}
		archived := "-"
		if !candidate.ArchivedAt.IsZero() {
			archived = candidate.ArchivedAt.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(out, "%-36s  %-8s  %-16s  %-16s  %6d  %9d  %10d  %11d  %11d  %s\n",
			candidate.ID,
			clip(candidate.Source, 8),
			candidate.UpdatedAt.Local().Format("2006-01-02 15:04"),
			archived,
			candidate.Messages,
			candidate.SubagentJobs,
			candidate.CheckpointFiles,
			candidate.CheckpointBytes,
			candidate.SpillBytes,
			clip(title, 40),
		)
		checkpointBytes += candidate.CheckpointBytes
		spillBytes += candidate.SpillBytes
	}
	fmt.Fprintf(out, "%d session(s) would be pruned; checkpoint bytes=%d spill bytes=%d\n",
		len(report.Candidates), checkpointBytes, spillBytes)
	for _, warning := range report.Warnings {
		fmt.Fprintf(out, "warning: %s\n", warning)
	}
}

// runSessionsReindex embeds every message that lacks a current embedding. It
// runs RunOnce in a loop so a large backfill proceeds batch by batch (with the
// per-call time budget) and stops at --limit or when nothing is left. Errors
// are printed and returned so the command exits non-zero.
func runSessionsReindex(cmd *cobra.Command, limit int, reset bool) error {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return err
	}
	ec := cfg.Embeddings
	if !ec.Enabled {
		return errors.New("embeddings are disabled; enable them with `go-agent config set embeddings.enabled true`")
	}
	keyEnv := strings.TrimSpace(ec.APIKeyEnv)
	apiKey := strings.TrimSpace(os.Getenv(keyEnv))
	if apiKey == "" {
		return fmt.Errorf("embeddings: %s is not set; add it to your .env file", keyEnv)
	}
	model := strings.TrimSpace(ec.Model)
	client, err := embeddings.NewClient(embeddings.ClientConfig{
		BaseURL:    ec.BaseURL,
		APIKey:     apiKey,
		Model:      model,
		Dimensions: ec.Dimensions,
		Timeout:    time.Duration(ec.TimeoutSecs) * time.Second,
		BatchSize:  ec.BatchSize,
	})
	if err != nil {
		return err
	}

	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()

	out := cmd.OutOrStdout()
	if reset {
		removed, err := st.PruneMessageEmbeddings(ctx, model)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "reset: removed %d embedding(s) from other models\n", removed)
	}

	// Backfill spend belongs in the ledger like the background indexer's, with
	// the same source/provider and per-token estimate.
	profile := config.ProfileNameFromHome(paths.Home)
	onUsage := func(u embeddings.Usage) {
		_ = st.RecordUsage(ctx, store.UsageEntry{
			Profile:      profile,
			Source:       "embeddings",
			Provider:     "embeddings",
			Model:        model,
			InputTokens:  u.PromptTokens,
			EstimatedUSD: float64(u.PromptTokens) / 1e6 * ec.PricePerMTok,
		})
	}
	indexer := embeddings.NewIndexer(st, client, model, ec.BatchSize,
		time.Duration(ec.IndexEverySecs)*time.Second, ec.Dimensions, 0, onUsage, nil)
	total := 0
	for {
		// Cap each call at the remaining budget so --limit is exact even when
		// one RunOnce would otherwise index its full 256-message allowance.
		maxMessages := 256
		if limit > 0 && limit-total < maxMessages {
			maxMessages = limit - total
		}
		indexed, err := indexer.RunOnce(ctx, 30*time.Second, maxMessages)
		total += indexed
		if err != nil {
			return fmt.Errorf("reindex failed after %d message(s): %w", total, err)
		}
		if indexed == 0 {
			break
		}
		if limit > 0 && total >= limit {
			break
		}
	}
	fmt.Fprintf(out, "indexed %d message(s) with %s\n", total, model)
	if skipped := indexer.SkippedMessages(); skipped > 0 {
		fmt.Fprintf(out, "skipped %d message(s) after repeated embedding failures\n", skipped)
	}
	return nil
}
