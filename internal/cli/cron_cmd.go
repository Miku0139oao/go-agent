package cli

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/cron"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// cronAddOptions collects the flags of `cron add`.
type cronAddOptions struct {
	name               string
	schedule           string
	once               bool
	timezone           string
	prompt             string
	preCheck           string
	preCheckTrigger    string
	script             string
	noAgent            bool
	deliverPlatform    string
	deliverTarget      string
	contextFrom        []string
	allowDangerous     bool
	deliverAttachments bool
	deliverRaw         bool
	timeoutSeconds     int
}

func newCronCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cron",
		Short: "Manage scheduled agent jobs",
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List scheduled jobs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCronList(cmd)
		},
	}

	var addOpts cronAddOptions
	addCmd := &cobra.Command{
		Use:   "add",
		Short: "Create a scheduled job",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCronAdd(cmd, addOpts)
		},
	}
	addCmd.Flags().StringVar(&addOpts.name, "name", "", "human-readable job name (required)")
	addCmd.Flags().StringVar(&addOpts.schedule, "schedule", "",
		`5-field cron expression or @descriptor (e.g. "0 9 * * *", "@hourly"), or RFC3339 for --once`)
	addCmd.Flags().BoolVar(&addOpts.once, "once", false, "run once at the given RFC3339 timestamp")
	addCmd.Flags().StringVar(&addOpts.timezone, "timezone", "",
		`IANA time zone for the schedule (e.g. "Asia/Taipei"); empty means UTC`)
	addCmd.Flags().StringVar(&addOpts.prompt, "prompt", "", "prompt the agent runs when the job fires (required unless --script is set); with --no-agent, the shell command to run")
	addCmd.Flags().StringVar(&addOpts.preCheck, "pre-check", "",
		"shell command gate run before the agent; by default exit 0 wakes the model and its output is injected into the prompt")
	addCmd.Flags().StringVar(&addOpts.preCheckTrigger, "pre-check-trigger", cron.PreCheckOnZero,
		`which pre-check exit code wakes the agent: "on_zero" or "on_nonzero"`)
	addCmd.Flags().BoolVar(&addOpts.noAgent, "no-agent", false,
		"run --prompt as a shell command without the LLM (script-only job)")
	addCmd.Flags().StringVar(&addOpts.script, "script", "",
		"shell command run instead of the agent (script-only job)")
	addCmd.Flags().StringVar(&addOpts.deliverPlatform, "deliver-platform", "", "deliver results to whatsapp or discord")
	addCmd.Flags().StringVar(&addOpts.deliverTarget, "deliver-target", "", "chat/channel ID for delivery")
	addCmd.Flags().StringSliceVar(&addOpts.contextFrom, "context-from", nil,
		"comma-separated IDs of other agent jobs whose most recent successful output is injected into this prompt")
	addCmd.Flags().BoolVar(&addOpts.allowDangerous, "allow-dangerous", false,
		"allow dangerous commands while this job runs")
	addCmd.Flags().BoolVar(&addOpts.deliverAttachments, "deliver-attachments", false,
		"deliver files the agent declares with MEDIA:<absolute path> lines as attachments (agent jobs only)")
	addCmd.Flags().BoolVar(&addOpts.deliverRaw, "deliver-raw", false,
		"deliver the run's output verbatim instead of the \"Scheduled job ... finished\" wrapper; a failed run still arrives as an explicit failure notice")
	addCmd.Flags().IntVar(&addOpts.timeoutSeconds, "timeout", 0,
		"seconds this job's script/no_agent command may run before it is killed (0 = the scheduler default, 2m)")

	pauseCmd := &cobra.Command{
		Use:   "pause <id>",
		Short: "Pause a job",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCronSetEnabled(cmd, args[0], false)
		},
	}
	resumeCmd := &cobra.Command{
		Use:   "resume <id>",
		Short: "Resume a paused job",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCronResume(cmd, args[0])
		},
	}
	removeCmd := &cobra.Command{
		Use:   "remove <id>",
		Short: "Delete a job and its run history",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCronRemove(cmd, args[0])
		},
	}
	runCmd := &cobra.Command{
		Use:   "run <id>",
		Short: "Run a job immediately and print the result",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCronRunNow(cmd, args[0])
		},
	}

	var historyLimit int
	historyCmd := &cobra.Command{
		Use:   "history <id>",
		Short: "Show recent runs of a job",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCronHistory(cmd, args[0], historyLimit)
		},
	}
	historyCmd.Flags().IntVar(&historyLimit, "limit", 10, "maximum number of runs to show")

	cmd.AddCommand(listCmd, addCmd, pauseCmd, resumeCmd, removeCmd, runCmd, historyCmd)
	return cmd
}

// runCronList prints every job.
func runCronList(cmd *cobra.Command) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	jobs, err := st.ListCronJobs(context.Background(), false)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(jobs) == 0 {
		fmt.Fprintln(out, "no cron jobs")
		return nil
	}
	fmt.Fprintf(out, "%-36s  %-7s  %-20s  %-30s  %-16s  %s\n",
		"ID", "ENABLED", "NAME", "SCHEDULE", "NEXT RUN", "LAST STATUS")
	for _, job := range jobs {
		schedule := job.ScheduleType + " " + job.ScheduleExpr
		if job.Timezone != "" {
			schedule += " " + job.Timezone
		}
		fmt.Fprintf(out, "%-36s  %-7s  %-20s  %-30s  %-16s  %s\n",
			job.ID,
			boolLabel(job.Enabled),
			clip(job.Name, 20),
			clip(schedule, 30),
			formatOptionalTime(job.NextRunAt),
			dash(job.LastStatus),
		)
	}
	return nil
}

// runCronAdd validates and creates a scheduled job.
func runCronAdd(cmd *cobra.Command, opts cronAddOptions) error {
	name := strings.TrimSpace(opts.name)
	prompt := strings.TrimSpace(opts.prompt)
	preCheck := strings.TrimSpace(opts.preCheck)
	script := strings.TrimSpace(opts.script)
	schedule := strings.TrimSpace(opts.schedule)
	timezone := strings.TrimSpace(opts.timezone)
	platform := strings.ToLower(strings.TrimSpace(opts.deliverPlatform))
	target := strings.TrimSpace(opts.deliverTarget)

	switch {
	case name == "":
		return errors.New("cron add: --name is required")
	case opts.noAgent && script != "":
		return errors.New("cron add: use --no-agent with --prompt, or --script alone, not both")
	case prompt == "" && script == "":
		return errors.New("cron add: --prompt is required unless --script is set")
	case prompt != "" && script != "":
		return errors.New("cron add: use either --prompt (agent job) or --script (script-only job), not both")
	case schedule == "":
		return errors.New("cron add: --schedule is required")
	}
	trigger, err := cron.NormalizePreCheckTrigger(opts.preCheckTrigger)
	if err != nil {
		return fmt.Errorf("cron add: %w", err)
	}
	loc, err := cron.LocationForTimezone(timezone)
	if err != nil {
		return fmt.Errorf("cron add: %w", err)
	}
	if platform != "" && platform != "whatsapp" && platform != "discord" {
		return fmt.Errorf("cron add: --deliver-platform must be \"whatsapp\" or \"discord\", got %q", platform)
	}
	if (platform == "") != (target == "") {
		return errors.New("cron add: --deliver-platform and --deliver-target must be provided together")
	}
	contextFrom := cron.NormalizeContextFrom(opts.contextFrom)
	if len(contextFrom) > 0 && (opts.noAgent || script != "") {
		return errors.New("cron add: --context-from requires an agent job")
	}
	if opts.deliverAttachments && (opts.noAgent || script != "") {
		return errors.New("cron add: --deliver-attachments requires an agent job")
	}

	scheduleType := cron.ScheduleTypeCron
	if opts.once {
		scheduleType = cron.ScheduleTypeOnce
	}
	nextRunAt, err := cron.ParseAndNextRunIn(scheduleType, schedule, time.Now(), loc)
	if err != nil {
		return err
	}

	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	if len(contextFrom) > 0 {
		validated, err := cron.ValidateContextFrom(context.Background(), st, "", contextFrom)
		if err != nil {
			return fmt.Errorf("cron add: %w", err)
		}
		contextFrom = validated
	}

	job := &store.CronJob{
		Name:               name,
		ScheduleType:       scheduleType,
		ScheduleExpr:       schedule,
		Timezone:           timezone,
		Prompt:             prompt,
		PreCheck:           preCheck,
		PreCheckTrigger:    trigger,
		Script:             script,
		NoAgent:            opts.noAgent,
		DeliveryPlatform:   platform,
		DeliveryTarget:     target,
		ContextFrom:        contextFrom,
		DeliverAttachments: opts.deliverAttachments,
		AllowDangerous:     opts.allowDangerous,
		Enabled:            true,
		TimeoutSeconds:     opts.timeoutSeconds,
		NextRunAt:          &nextRunAt,
	}
	// Only an explicit flag records a per-job choice; without it the job
	// inherits cron.deliver_raw at delivery time.
	if cmd.Flags().Changed("deliver-raw") {
		raw := opts.deliverRaw
		job.DeliverRaw = &raw
	}
	if err := st.CreateCronJob(context.Background(), job); err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "created cron job %s\n", job.ID)
	fmt.Fprintf(out, "  name:     %s\n", job.Name)
	fmt.Fprintf(out, "  schedule: %s %s\n", job.ScheduleType, job.ScheduleExpr)
	if timezone != "" {
		fmt.Fprintf(out, "  timezone: %s\n", timezone)
	}
	fmt.Fprintf(out, "  next run: %s\n", nextRunAt.Local().Format(time.RFC3339))
	if platform != "" {
		fmt.Fprintf(out, "  delivery: %s/%s\n", platform, target)
	}
	if job.DeliverRaw != nil {
		fmt.Fprintf(out, "  deliver raw: %t\n", *job.DeliverRaw)
	}
	if job.TimeoutSeconds > 0 {
		fmt.Fprintf(out, "  timeout: %ds\n", job.TimeoutSeconds)
	}
	if len(contextFrom) > 0 {
		fmt.Fprintf(out, "  context from: %s\n", strings.Join(contextFrom, ", "))
	}
	if opts.noAgent {
		fmt.Fprintf(out, "  mode:     no-agent (%s)\n", prompt)
	} else if script != "" {
		fmt.Fprintf(out, "  mode:     script (%s)\n", script)
	}
	if preCheck != "" {
		fmt.Fprintf(out, "  pre-check: %s (wake on %s)\n", preCheck, trigger)
	}
	return nil
}

// runCronSetEnabled pauses (enabled=false) a job.
func runCronSetEnabled(cmd *cobra.Command, id string, enabled bool) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	if err := st.SetCronJobEnabled(context.Background(), strings.TrimSpace(id), enabled); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("cron job %q not found", id)
		}
		return err
	}
	action := "paused"
	if enabled {
		action = "resumed"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s cron job %s\n", action, id)
	return nil
}

// runCronResume re-enables a job, recomputing a missing next run time and
// refusing to resume a one-shot job whose moment already passed.
func runCronResume(cmd *cobra.Command, id string) error {
	ctx := context.Background()
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	id = strings.TrimSpace(id)
	job, err := st.GetCronJob(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("cron job %q not found", id)
		}
		return err
	}

	switch job.ScheduleType {
	case cron.ScheduleTypeOnce:
		if job.NextRunAt == nil || !job.NextRunAt.After(time.Now()) {
			return fmt.Errorf("cannot resume one-shot job %s: its scheduled time has passed; create a new job instead", id)
		}
	case cron.ScheduleTypeCron:
		if job.NextRunAt == nil {
			loc, lerr := cron.LocationForTimezone(job.Timezone)
			if lerr != nil {
				return lerr
			}
			next, perr := cron.ParseAndNextRunIn(cron.ScheduleTypeCron, job.ScheduleExpr, time.Now(), loc)
			if perr != nil {
				return perr
			}
			var lastRun time.Time
			if job.LastRunAt != nil {
				lastRun = *job.LastRunAt
			}
			if err := st.UpdateCronJobRunState(ctx, id, &next, lastRun, job.LastStatus, job.RetryCount, job.LastErrorNotified); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("cron job %s has unknown schedule type %q", id, job.ScheduleType)
	}

	if err := st.SetCronJobEnabled(ctx, id, true); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "resumed cron job %s\n", id)
	return nil
}

// runCronRemove deletes a job.
func runCronRemove(cmd *cobra.Command, id string) error {
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	if err := st.DeleteCronJob(context.Background(), strings.TrimSpace(id)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("cron job %q not found", id)
		}
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "removed cron job %s\n", id)
	return nil
}

// runCronRunNow executes one job immediately through the real agent loop and
// prints the recorded run.
func runCronRunNow(cmd *cobra.Command, id string) error {
	ctx, stop := commandSignalContext(cmd)
	defer stop()

	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	rt, err := LoadRuntime(ctx, RuntimeOptions{
		HomeDir: home,
		WorkDir: workdirFromCmd(cmd),
	})
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close() }()
	printWarnings(cmd, rt.WarningsSnapshot())

	scheduler := cron.NewScheduler(rt.Store, MakeCronJobExecutor(rt), nil, 0)
	scheduler.CheckCommand = rt.CronCommandGate()
	scheduler.OnFailure = rt.CronFailureHook()
	scheduler.DefaultDeliverRaw = rt.Cfg.Cron.DeliverRaw
	scheduler.RawOutputLimit = rt.Cfg.Cron.RawOutputLimit
	run, err := scheduler.RunJobNow(ctx, strings.TrimSpace(id))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("cron job %q not found", id)
		}
		return err
	}
	printCronRun(cmd, run)
	if run != nil && run.Status == "error" {
		return errors.New("cron job failed: " + run.Error)
	}
	return nil
}

// printCronRun renders one recorded run.
func printCronRun(cmd *cobra.Command, run *store.CronRun) {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "status:  %s\n", dash(run.Status))
	fmt.Fprintf(out, "started: %s\n", run.StartedAt.Local().Format("2006-01-02 15:04:05"))
	if run.FinishedAt != nil {
		fmt.Fprintf(out, "finished: %s\n", run.FinishedAt.Local().Format("2006-01-02 15:04:05"))
	}
	if strings.TrimSpace(run.Error) != "" {
		fmt.Fprintf(out, "error:   %s\n", run.Error)
	}
	if len(run.ContextRunIDs) > 0 {
		refs := make([]string, 0, len(run.ContextRunIDs))
		for ref := range run.ContextRunIDs {
			refs = append(refs, ref)
		}
		sort.Strings(refs)
		parts := make([]string, 0, len(refs))
		for _, ref := range refs {
			parts = append(parts, fmt.Sprintf("%s=%d", ref, run.ContextRunIDs[ref]))
		}
		fmt.Fprintf(out, "context: %s\n", strings.Join(parts, ","))
	}
	if summary := strings.TrimSpace(run.OutputSummary); summary != "" {
		fmt.Fprintln(out, "output:")
		fmt.Fprintln(out, summary)
	}
}

// runCronHistory prints a job's recent runs, newest first.
func runCronHistory(cmd *cobra.Command, id string, limit int) error {
	ctx := context.Background()
	st, _, err := openStoreOnly(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	id = strings.TrimSpace(id)
	if _, err := st.GetCronJob(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("cron job %q not found", id)
		}
		return err
	}
	runs, err := st.ListCronRuns(ctx, id, limit)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(runs) == 0 {
		fmt.Fprintf(out, "no runs recorded for %s\n", id)
		return nil
	}
	for _, run := range runs {
		fmt.Fprintf(out, "%s  %-8s  %s\n",
			run.StartedAt.Local().Format("2006-01-02 15:04:05"),
			dash(run.Status),
			clip(strings.TrimSpace(run.OutputSummary+" "+run.Error), 100),
		)
	}
	return nil
}

// boolLabel renders an enabled flag for tables.
func boolLabel(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

// formatOptionalTime renders an optional timestamp, hiding zero times.
func formatOptionalTime(t *time.Time) string {
	if t == nil || t.IsZero() || t.Year() < 2000 {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04")
}
