package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/embeddings"
	"github.com/Miku0139oao/go-agent/internal/store"
)

func newSessionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sessions",
		Short: "List, search and delete saved sessions",
	}

	var listLimit int
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List recent sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSessionsList(cmd, listLimit)
		},
	}
	listCmd.Flags().IntVar(&listLimit, "limit", 20, "maximum number of sessions to show")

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

	deleteCmd := &cobra.Command{
		Use:   "delete <id>",
		Short: "Delete a session and all of its messages",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSessionsDelete(cmd, args[0])
		},
	}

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

	cmd.AddCommand(listCmd, searchCmd, deleteCmd, reindexCmd)
	return cmd
}

// runSessionsList prints sessions, most recently updated first.
func runSessionsList(cmd *cobra.Command, limit int) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	sessions, err := st.ListSessions(context.Background(), limit, 0)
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

// runSessionsDelete removes one session and its messages.
func runSessionsDelete(cmd *cobra.Command, id string) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	if err := st.DeleteSession(context.Background(), strings.TrimSpace(id)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("session %q not found", id)
		}
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "deleted session %s\n", id)
	return nil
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
