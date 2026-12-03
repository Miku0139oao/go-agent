package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// newUsageCmd shows the usage ledger recorded in state.db.
func newUsageCmd() *cobra.Command {
	var today, month, bySource, bySession bool
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show token usage and estimated cost",
		Long: `Show API usage recorded in the local usage ledger.

By default today's usage is shown; --month switches to the current calendar
month, --by-source breaks the totals down per source (tui, discord,
whatsapp, cron, subagent, review, compression, title, vision) and
--by-session lists each session with its own cache hit rate.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUsage(cmd, today, month, bySource, bySession)
		},
	}
	cmd.Flags().BoolVar(&today, "today", false, "show today's usage (default)")
	cmd.Flags().BoolVar(&month, "month", false, "show this calendar month's usage")
	cmd.Flags().BoolVar(&bySource, "by-source", false, "group the totals by source")
	cmd.Flags().BoolVar(&bySession, "by-session", false, "group the totals by session")
	return cmd
}

// runUsage prints the requested usage summary.
func runUsage(cmd *cobra.Command, today, month, bySource, bySession bool) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer st.Close()

	now := time.Now()
	since := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	label := "today, " + now.Format("2006-01-02")
	if month {
		since = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		label = now.Format("2006-01")
	} else if today {
		label = "today, " + now.Format("2006-01-02")
	}
	out := cmd.OutOrStdout()
	ctx := context.Background()

	if bySession {
		rows, err := st.UsageTotalsBySessionSince(ctx, since)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			fmt.Fprintf(out, "No API usage recorded for %s.\n", label)
			return nil
		}
		fmt.Fprintf(out, "Usage by session — %s\n\n", label)
		fmt.Fprintf(out, "%-10s %-24s %7s %12s %12s %12s %12s %7s %10s %s\n",
			"SESSION", "TITLE", "CALLS", "INPUT", "OUTPUT", "CACHE-R", "CACHE-W", "HIT%", "USD", "LAST")
		var total store.UsageTotals
		for _, row := range rows {
			id := row.SessionID
			if id == "" {
				id = "(unattrib)"
			} else if len(id) > 8 {
				id = id[:8]
			}
			last := "-"
			if !row.LastUsed.IsZero() {
				last = row.LastUsed.Local().Format("2006-01-02 15:04")
			}
			fmt.Fprintf(out, "%-10s %-24s %7d %12d %12d %12d %12d %7s %10.4f %s\n",
				id, clip(dash(row.Title), 24), row.Calls, row.InputTokens, row.OutputTokens,
				row.CacheReadTokens, row.CacheWriteTokens,
				cacheHitRateValues(row.PromptTokens, row.CacheReadTokens), row.EstimatedUSD, last)
			total.Calls += row.Calls
			total.InputTokens += row.InputTokens
			total.OutputTokens += row.OutputTokens
			total.CacheReadTokens += row.CacheReadTokens
			total.PromptTokens += row.PromptTokens
			total.CacheWriteTokens += row.CacheWriteTokens
			total.EstimatedUSD += row.EstimatedUSD
		}
		fmt.Fprintf(out, "\nCache hit rate: %s\n", cacheHitRate(total))
		return nil
	}

	if bySource {
		rows, err := st.UsageTotalsBySourceSince(ctx, since)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			fmt.Fprintf(out, "No API usage recorded for %s.\n", label)
			return nil
		}
		fmt.Fprintf(out, "Usage by source — %s\n\n", label)
		fmt.Fprintf(out, "%-12s %7s %12s %12s %12s %12s %10s\n",
			"SOURCE", "CALLS", "INPUT", "OUTPUT", "CACHE-READ", "CACHE-WRITE", "USD")
		var total store.UsageTotals
		for _, row := range rows {
			printUsageRow(out, row.Source, row)
			total.Calls += row.Calls
			total.InputTokens += row.InputTokens
			total.OutputTokens += row.OutputTokens
			total.CacheReadTokens += row.CacheReadTokens
			total.PromptTokens += row.PromptTokens
			total.CacheWriteTokens += row.CacheWriteTokens
			total.EstimatedUSD += row.EstimatedUSD
		}
		fmt.Fprintf(out, "%-12s", "TOTAL")
		fmt.Fprintf(out, " %7d %12d %12d %12d %12d %10.4f\n",
			total.Calls, total.InputTokens, total.OutputTokens, total.CacheReadTokens, total.CacheWriteTokens, total.EstimatedUSD)
		fmt.Fprintf(out, "\nCache hit rate: %s\n", cacheHitRate(total))
		return nil
	}

	totals, err := st.UsageTotalsSince(ctx, since)
	if err != nil {
		return err
	}
	if totals.Calls == 0 {
		fmt.Fprintf(out, "No API usage recorded for %s.\n", label)
		return nil
	}
	fmt.Fprintf(out, "Usage — %s\n\n", label)
	fmt.Fprintf(out, "API calls:    %d\n", totals.Calls)
	fmt.Fprintf(out, "Input tokens: %d\n", totals.InputTokens)
	fmt.Fprintf(out, "Output:       %d\n", totals.OutputTokens)
	fmt.Fprintf(out, "Cache read:   %d\n", totals.CacheReadTokens)
	fmt.Fprintf(out, "Cache write:  %d\n", totals.CacheWriteTokens)
	fmt.Fprintf(out, "Estimated:    $%.4f\n", totals.EstimatedUSD)
	fmt.Fprintf(out, "Cache hit rate: %s\n", cacheHitRate(totals))
	return nil
}

// printUsageRow prints one by-source row.
func printUsageRow(out io.Writer, source string, row store.UsageTotals) {
	fmt.Fprintf(out, "%-12s %7d %12d %12d %12d %12d %10.4f\n",
		source, row.Calls, row.InputTokens, row.OutputTokens, row.CacheReadTokens, row.CacheWriteTokens, row.EstimatedUSD)
}

// cacheHitRate renders cache_read / prompt_total, where prompt_total is the
// normalized prompt size from the store (see store.promptTokensSQL). Dividing
// by input_tokens alone halves the rate for OpenAI-compatible adapters, whose
// prompt_tokens already include the cached part.
func cacheHitRate(t store.UsageTotals) string {
	return cacheHitRateValues(t.PromptTokens, t.CacheReadTokens)
}

func cacheHitRateValues(promptTokens, cacheRead int) string {
	if promptTokens <= 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", float64(cacheRead)*100/float64(promptTokens))
}
