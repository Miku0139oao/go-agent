package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go-agent/internal/store"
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

	cmd.AddCommand(listCmd, searchCmd, deleteCmd)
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
