package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/backup"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// newBackupCmd builds `go-agent backup`.
func newBackupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Archive config, memories, skills and state into a .tar.gz",
		Long: "Create a portable .tar.gz of the go-agent home: config.yaml, SOUL.md,\n" +
			"memories/, skills/ and a consistent snapshot of state.db.\n\n" +
			"Secrets and device state are never included: .env, auth/ (subscription\n" +
			"OAuth tokens), whatsapp.db (WhatsApp pairing) and tmp/ are excluded.\n" +
			"Restore by extracting into a new home, then re-create .env, run\n" +
			"`go-agent login <provider>` for subscription auth, and re-pair WhatsApp.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out, err := cmd.Flags().GetString("output")
			if err != nil {
				return err
			}
			home, err := effectiveHomeFromCmd(cmd)
			if err != nil {
				return err
			}
			paths := config.NewPaths(home)
			if strings.TrimSpace(out) == "" {
				out = "go-agent-backup-" + time.Now().Format("20060102-150405") + ".tar.gz"
			}
			res, err := backup.Create(cmd.Context(), backup.Options{
				Paths:   paths,
				OutPath: out,
				SnapshotDB: func(ctx context.Context, dst string) error {
					st, err := store.Open(paths.StateDB)
					if err != nil {
						return err
					}
					defer func() { _ = st.Close() }()
					return st.BackupTo(ctx, dst)
				},
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Backup written to %s (%d entries, %s).\n",
				res.Path, res.Entries, formatByteSize(res.Bytes))
			fmt.Fprintf(cmd.OutOrStdout(), "Excluded by design: %s\n", strings.Join(backup.ExcludedEntries, ", "))
			return nil
		},
	}
	cmd.Flags().StringP("output", "o", "", "archive path (default go-agent-backup-<timestamp>.tar.gz in the current directory)")
	return cmd
}

// formatByteSize renders a byte count with a binary unit.
func formatByteSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
