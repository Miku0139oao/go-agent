// Package retention orchestrates session and disk-artifact housekeeping:
// archiving idle sessions, pruning old sessions, deleting checkpoint/spill
// files and optionally vacuuming the database. It is disabled by default;
// RunDaily only sweeps when the configured policy enables it, and the CLI
// always prints a plan before deleting anything.
package retention

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Defaults used when Options.Config carries zero values (for callers that
// build Options directly instead of loading config.yaml).
const (
	defaultIntervalHours    = 24
	defaultArchiveAfterDays = 30
	defaultPruneAfterDays   = 90
	defaultCheckpointDays   = 7
	defaultSpillDays        = 7
	defaultCronRunDays      = 30
	defaultVacuumMinFreedMB = 32
	pruneBatchSize          = 100
)

// Options configures one sweep.
type Options struct {
	Store *store.Store
	// HomeDir hosts checkpoints; TmpDir hosts spilled tool output.
	HomeDir string
	TmpDir  string
	Config  config.RetentionConfig
	// Now is a test clock; nil means time.Now.
	Now func() time.Time
	// DryRun reports the plan and measures disk usage without writing
	// anything: no archiving, no deletion, no cron pruning, no vacuum.
	DryRun bool
	// ExcludeSessionIDs are never pruned (for example a live TUI session).
	ExcludeSessionIDs []string
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Report summarizes one sweep. FreedBytes counts disk bytes actually removed
// (checkpoint/spill files) plus the size VACUUM returned, when it ran.
type Report struct {
	ArchivedIDs []string
	Candidates  []store.RetentionCandidate

	PrunedSessions     int
	PrunedMessages     int
	PrunedSubagentJobs int
	PrunedCronRuns     int

	CheckpointTurns int
	CheckpointFiles int
	SpillFiles      int
	FreedBytes      int64
	Vacuumed        bool

	Warnings []string
}

// effective fills zero fields with their defaults. Negative day counts are
// preserved because they disable that sweep.
func effective(c config.RetentionConfig) config.RetentionConfig {
	if c.IntervalHours <= 0 {
		c.IntervalHours = defaultIntervalHours
	}
	if c.ArchiveAfterDays == 0 {
		c.ArchiveAfterDays = defaultArchiveAfterDays
	}
	if c.PruneAfterDays == 0 {
		c.PruneAfterDays = defaultPruneAfterDays
	}
	if c.CheckpointDays == 0 {
		c.CheckpointDays = defaultCheckpointDays
	}
	if c.SpillDays == 0 {
		c.SpillDays = defaultSpillDays
	}
	if c.CronRunDays == 0 {
		c.CronRunDays = defaultCronRunDays
	}
	c.Vacuum = strings.ToLower(strings.TrimSpace(c.Vacuum))
	if c.Vacuum == "" {
		c.Vacuum = "auto"
	}
	if c.VacuumMinFreedMB <= 0 {
		c.VacuumMinFreedMB = defaultVacuumMinFreedMB
	}
	return c
}

// Sweep runs one housekeeping pass in a safe order: archive idle sessions,
// plan prune candidates, prune in bounded batches, then remove their disk
// artifacts (only after the rows committed), prune cron history and aged
// checkpoint/spill files, and finally vacuum according to policy. DryRun stops
// after the plan and never writes. Enabled is not consulted here: the manual
// CLI path uses the same code, while RunDaily is the gate for automation.
func Sweep(ctx context.Context, opts Options) (Report, error) {
	var report Report
	if opts.Store == nil {
		return report, errors.New("retention: store is required")
	}
	cfg := effective(opts.Config)
	now := opts.now()
	excluded := make(map[string]bool, len(opts.ExcludeSessionIDs))
	for _, id := range opts.ExcludeSessionIDs {
		if id = strings.TrimSpace(id); id != "" {
			excluded[id] = true
		}
	}

	// (1) Archive idle sessions. A dry run only previews the ids.
	if cfg.ArchiveAfterDays > 0 {
		cutoff := now.AddDate(0, 0, -cfg.ArchiveAfterDays)
		if opts.DryRun {
			ids, err := opts.Store.ListArchivableSessions(ctx, cutoff)
			if err != nil {
				report.Warnings = append(report.Warnings, fmt.Sprintf("archive preview: %v", err))
			}
			report.ArchivedIDs = ids
		} else {
			ids, err := opts.Store.ArchiveIdleSessions(ctx, cutoff)
			if err != nil {
				return report, fmt.Errorf("retention: archive idle sessions: %w", err)
			}
			report.ArchivedIDs = ids
		}
	}

	// (2) Plan prune candidates. A negative prune_after_days disables
	// automatic deletion entirely (including the max_sessions cap).
	pruneEnabled := cfg.PruneAfterDays >= 0
	if pruneEnabled {
		var olderThan time.Time
		if cfg.PruneAfterDays > 0 {
			olderThan = now.AddDate(0, 0, -cfg.PruneAfterDays)
		}
		if !olderThan.IsZero() || cfg.MaxSessions > 0 {
			candidates, err := opts.Store.ListRetentionCandidates(ctx, olderThan, cfg.MaxSessions, 0)
			if err != nil {
				return report, fmt.Errorf("retention: list candidates: %w", err)
			}
			for _, candidate := range candidates {
				if excluded[candidate.ID] {
					continue
				}
				report.Candidates = append(report.Candidates, candidate)
			}
		}
	}

	// (3) Measure disk usage. Dry runs stop here.
	measure := func(c *store.RetentionCandidate) {
		files, size, err := tools.CheckpointUsage(opts.HomeDir, c.ID)
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("checkpoints for %s: %v", c.ID, err))
		} else {
			c.CheckpointFiles = files
			c.CheckpointBytes = size
		}
		_, size, err = agent.SpillUsage(opts.TmpDir, c.ID)
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("spill files for %s: %v", c.ID, err))
		} else {
			c.SpillBytes = size
		}
	}
	for i := range report.Candidates {
		measure(&report.Candidates[i])
	}
	if opts.DryRun {
		return report, nil
	}

	// (4) Prune sessions in bounded batches, one transaction each.
	deleted := make([]string, 0, len(report.Candidates))
	for start := 0; start < len(report.Candidates); start += pruneBatchSize {
		end := start + pruneBatchSize
		if end > len(report.Candidates) {
			end = len(report.Candidates)
		}
		batch := make([]string, 0, end-start)
		for _, candidate := range report.Candidates[start:end] {
			batch = append(batch, candidate.ID)
		}
		result, err := opts.Store.PruneSessions(ctx, batch)
		if err != nil {
			return report, fmt.Errorf("retention: prune sessions: %w", err)
		}
		report.PrunedSessions += result.Sessions
		report.PrunedMessages += result.Messages
		report.PrunedSubagentJobs += result.SubagentJobs
		deleted = append(deleted, batch...)
	}

	// (5) Remove disk artifacts only after the DB rows are committed.
	// Failures are warnings; the rows are already gone.
	for _, id := range deleted {
		files, size, err := tools.RemoveSessionCheckpoints(opts.HomeDir, id)
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("checkpoints for %s: %v", id, err))
		}
		report.CheckpointFiles += files
		report.FreedBytes += size

		files, size, err = agent.RemoveSpilledOutput(opts.TmpDir, id)
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("spill files for %s: %v", id, err))
		}
		report.SpillFiles += files
		report.FreedBytes += size
	}

	// (6) Cron run history.
	if cfg.CronRunDays > 0 {
		removed, err := opts.Store.PruneCronRunsBefore(ctx, now.AddDate(0, 0, -cfg.CronRunDays))
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("cron runs: %v", err))
		} else {
			report.PrunedCronRuns = removed
		}
	}

	// (7) Aged checkpoint turns and spill logs.
	if cfg.CheckpointDays > 0 {
		turns, files, size, err := tools.PruneCheckpoints(opts.HomeDir, now.AddDate(0, 0, -cfg.CheckpointDays))
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("checkpoint sweep: %v", err))
		}
		report.CheckpointTurns += turns
		report.CheckpointFiles += files
		report.FreedBytes += size
	}
	if cfg.SpillDays > 0 {
		files, size, err := agent.PruneSpilledOutput(opts.TmpDir, now.AddDate(0, 0, -cfg.SpillDays))
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("spill sweep: %v", err))
		}
		report.SpillFiles += files
		report.FreedBytes += size
		// MCP tool-result images share the tmp tree and the same age policy.
		// Markers in the transcript name the file; re-reading just fails and
		// the model can call the tool again.
		mediaFiles, mediaSize, mediaErr := agent.PruneMCPMedia(filepath.Join(opts.TmpDir, "mcp_media"), now.AddDate(0, 0, -cfg.SpillDays))
		if mediaErr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("mcp media sweep: %v", mediaErr))
		}
		report.SpillFiles += mediaFiles
		report.FreedBytes += mediaSize
	}

	// (8) Vacuum. "always" runs after every sweep; "auto" only when this
	// sweep freed something and the freelist exceeds the threshold, so a
	// routine idle sweep never stalls the single-connection pool.
	if shouldVacuum(ctx, opts.Store, cfg, &report) {
		before, after, err := opts.Store.Vacuum(ctx)
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("vacuum: %v", err))
		} else {
			report.Vacuumed = true
			if after > 0 && before > after {
				report.FreedBytes += before - after
			}
		}
	}
	return report, nil
}

// shouldVacuum applies the configured vacuum policy to the finished sweep.
func shouldVacuum(ctx context.Context, st *store.Store, cfg config.RetentionConfig, report *Report) bool {
	switch cfg.Vacuum {
	case "always":
		return true
	case "auto":
		freedSomething := report.PrunedSessions > 0 || report.PrunedCronRuns > 0 ||
			report.CheckpointFiles > 0 || report.SpillFiles > 0
		if !freedSomething {
			return false
		}
		free, err := st.FreelistBytes(ctx)
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("freelist: %v", err))
			return false
		}
		return free >= int64(cfg.VacuumMinFreedMB)*1024*1024
	default: // "never"
		return false
	}
}

// RunDaily runs an immediate sweep and then repeats every interval_hours until
// ctx is canceled. It is a no-op unless the configured policy is enabled;
// callers pass a logger for sweep summaries and warnings.
func RunDaily(ctx context.Context, opts Options, logf func(string, ...any)) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if !opts.Config.Enabled {
		return
	}
	interval := opts.Config.IntervalHours
	if interval <= 0 {
		interval = defaultIntervalHours
	}
	run := func() {
		report, err := Sweep(ctx, opts)
		if err != nil {
			logf("retention: sweep failed: %v", err)
			return
		}
		if report.PrunedSessions > 0 || report.PrunedCronRuns > 0 ||
			report.CheckpointFiles > 0 || report.SpillFiles > 0 || report.Vacuumed {
			logf("retention: archived %d, pruned %d session(s)/%d message(s), %d cron run(s), "+
				"%d checkpoint file(s), %d spill file(s), freed %d bytes, vacuumed=%t",
				len(report.ArchivedIDs), report.PrunedSessions, report.PrunedMessages,
				report.PrunedCronRuns, report.CheckpointFiles, report.SpillFiles,
				report.FreedBytes, report.Vacuumed)
		}
		for _, warning := range report.Warnings {
			logf("retention: %s", warning)
		}
	}
	run()
	ticker := time.NewTicker(time.Duration(interval) * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
