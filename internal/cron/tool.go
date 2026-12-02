package cron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// ManageTool is the "cronjob_manage" tool: it lets the model list, create,
// pause, resume, delete and inspect scheduled jobs. It only writes through the
// store; execution stays with the Scheduler.
type ManageTool struct {
	store *store.Store
	// DenyDangerous, when true, prevents the model from creating scheduled jobs
	// with allow_dangerous=true (enforcing deny-dangerous profile ceilings).
	DenyDangerous bool
	// AllowDangerousParam, when true, exposes allow_dangerous in the schema
	// the model sees. Off by default: allow_dangerous is a human decision
	// (config: cron.allow_dangerous_from_agent), never a model-facing field.
	// Humans create dangerous jobs with `cron add --allow-dangerous`.
	AllowDangerousParam bool
	// NowFunc supplies the current time for schedule validation. Defaults to
	// time.Now.
	NowFunc func() time.Time
}

// NewManageTool creates a cronjob_manage tool backed by st.
func NewManageTool(st *store.Store) *ManageTool {
	return &ManageTool{store: st}
}

// Name implements tools.Tool.
func (t *ManageTool) Name() string { return "cronjob_manage" }

// Description implements tools.Tool.
func (t *ManageTool) Description() string {
	return "Manage scheduled agent jobs. Actions: list, create, pause, resume, delete, history. " +
		"A cron job uses a standard 5-field expression (minute hour day-of-month month day-of-week), " +
		"e.g. \"0 9 * * *\", or a descriptor such as @hourly, @daily, @every 5m. " +
		"A once job uses an RFC3339 timestamp, e.g. \"2026-03-01T09:00:00Z\". " +
		"When a job fires its prompt is run by the agent; if delivery_platform (whatsapp or discord) " +
		"and delivery_target are set, the result is delivered to that chat. " +
		"Set pre_check to a shell command gate: by default exit 0 wakes the agent and its stdout is " +
		"injected into the prompt (pre_check_trigger \"on_nonzero\" flips the convention); a non-waking " +
		"run costs zero tokens. Set no_agent to true to run the prompt itself as a shell command with " +
		"no LLM, or script to run a separate command. Set timezone to an IANA name such as " +
		"\"Asia/Taipei\" to evaluate the schedule in that zone (default UTC). " +
		"Set context_from to ids of other agent jobs whose latest successful output is " +
		"injected into this job's prompt. " +
		"A job result of [SILENT] suppresses delivery."
}

// ParametersSchema implements tools.Tool.
func (t *ManageTool) ParametersSchema() map[string]any {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"list", "create", "pause", "resume", "delete", "history"},
				"description": "Operation to perform.",
			},
			"id": map[string]any{
				"type":        "string",
				"description": "Job ID. Required for pause, resume, delete and history.",
			},
			"name": map[string]any{
				"type":        "string",
				"description": "Human-readable job name (required for create).",
			},
			"schedule_type": map[string]any{
				"type":        "string",
				"enum":        []string{ScheduleTypeCron, ScheduleTypeOnce},
				"description": "Schedule kind. Defaults to \"cron\".",
			},
			"schedule_expr": map[string]any{
				"type":        "string",
				"description": "5-field cron expression for \"cron\", or an RFC3339 timestamp for \"once\".",
			},
			"prompt": map[string]any{
				"type":        "string",
				"description": "Instructions the agent runs when the job fires. Required unless script is set. With no_agent, this is the shell command to run instead. Include [SILENT] instructions if the job should stay quiet when there is nothing to report.",
			},
			"pre_check": map[string]any{
				"type":        "string",
				"description": "Optional shell command run before the agent. With the default trigger, exit 0 wakes the agent and stdout is injected into the prompt; other exits skip the run at zero token cost.",
			},
			"pre_check_trigger": map[string]any{
				"type":        "string",
				"enum":        []string{PreCheckOnZero, PreCheckOnNonzero},
				"description": "Which pre_check exit code wakes the agent. Defaults to \"on_zero\".",
			},
			"no_agent": map[string]any{
				"type":        "boolean",
				"description": "Run prompt as a shell command instead of calling the LLM (script-only job). Output is delivered unless empty or [SILENT]; a non-zero exit records an error.",
			},
			"script": map[string]any{
				"type":        "string",
				"description": "Optional shell command run instead of the agent (script-only job). Its output is delivered unless empty or [SILENT]; a non-zero exit records an error.",
			},
			"timezone": map[string]any{
				"type":        "string",
				"description": "Optional IANA time zone for the schedule, e.g. \"Asia/Taipei\". Empty means UTC.",
			},
			"delivery_platform": map[string]any{
				"type":        "string",
				"enum":        []string{"whatsapp", "discord"},
				"description": "Optional chat platform to deliver results to.",
			},
			"delivery_target": map[string]any{
				"type":        "string",
				"description": "Optional chat/channel ID for delivery.",
			},
			"context_from": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "IDs of other agent jobs whose most recent successful output is injected into this prompt (max 8). Agent jobs only.",
			},
			"allow_dangerous": map[string]any{
				"type":        "boolean",
				"description": "Allow dangerous tools while running this job (default false).",
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "Number of history entries to return (default 10).",
			},
		},
		"required":             []string{"action"},
		"additionalProperties": false,
	}
	if !t.AllowDangerousParam || t.DenyDangerous {
		// Not offered to the model: either the operator never enabled
		// agent-created dangerous jobs, or the profile forbids them outright.
		delete(schema["properties"].(map[string]any), "allow_dangerous")
	}
	return schema
}

type manageArgs struct {
	Action           string   `json:"action"`
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	ScheduleType     string   `json:"schedule_type"`
	ScheduleExpr     string   `json:"schedule_expr"`
	Timezone         string   `json:"timezone"`
	Prompt           string   `json:"prompt"`
	PreCheck         string   `json:"pre_check"`
	PreCheckTrigger  string   `json:"pre_check_trigger"`
	Script           string   `json:"script"`
	NoAgent          bool     `json:"no_agent"`
	DeliveryPlatform string   `json:"delivery_platform"`
	DeliveryTarget   string   `json:"delivery_target"`
	ContextFrom      []string `json:"context_from"`
	AllowDangerous   bool     `json:"allow_dangerous"`
	Limit            int      `json:"limit"`
}

// Execute implements tools.Tool.
func (t *ManageTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if t == nil || t.store == nil {
		return "", errors.New("cronjob_manage: no store configured")
	}
	var args manageArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("cronjob_manage: invalid arguments: %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "list":
		return t.list(ctx)
	case "create":
		return t.create(ctx, &args)
	case "pause":
		return t.pause(ctx, &args)
	case "resume":
		return t.resume(ctx, &args)
	case "delete":
		return t.delete(ctx, &args)
	case "history":
		return t.history(ctx, &args)
	case "":
		return "", errors.New("cronjob_manage: action is required")
	default:
		return "", fmt.Errorf("cronjob_manage: unknown action %q (want list, create, pause, resume, delete or history)", args.Action)
	}
}

func (t *ManageTool) now() time.Time {
	if t.NowFunc != nil {
		return t.NowFunc()
	}
	return time.Now()
}

func marshalResult(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", fmt.Errorf("cronjob_manage: encode result: %w", err)
	}
	return string(b), nil
}

func requireID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("cronjob_manage: id is required for this action")
	}
	return id, nil
}

func (t *ManageTool) list(ctx context.Context) (string, error) {
	jobs, err := t.store.ListCronJobs(ctx, false)
	if err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}
	return marshalResult(map[string]any{
		"count": len(jobs),
		"jobs":  jobs,
	})
}

func (t *ManageTool) create(ctx context.Context, args *manageArgs) (string, error) {
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return "", errors.New("cronjob_manage: name is required to create a job")
	}
	prompt := strings.TrimSpace(args.Prompt)
	preCheck := strings.TrimSpace(args.PreCheck)
	script := strings.TrimSpace(args.Script)
	switch {
	case args.NoAgent && script != "":
		return "", errors.New("cronjob_manage: use either no_agent (prompt is the command) or script, not both")
	case prompt == "" && script == "":
		return "", errors.New("cronjob_manage: prompt is required unless script is set")
	case script != "" && prompt != "":
		return "", errors.New("cronjob_manage: set either prompt (agent job) or script (script-only job), not both")
	}
	trigger, err := NormalizePreCheckTrigger(args.PreCheckTrigger)
	if err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}
	timezone := strings.TrimSpace(args.Timezone)
	loc, err := LocationForTimezone(timezone)
	if err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}

	scheduleType := strings.ToLower(strings.TrimSpace(args.ScheduleType))
	if scheduleType == "" {
		scheduleType = ScheduleTypeCron
	}
	if scheduleType != ScheduleTypeCron && scheduleType != ScheduleTypeOnce {
		return "", fmt.Errorf("cronjob_manage: schedule_type must be %q or %q", ScheduleTypeCron, ScheduleTypeOnce)
	}

	scheduleExpr := strings.TrimSpace(args.ScheduleExpr)
	if scheduleExpr == "" {
		return "", errors.New("cronjob_manage: schedule_expr is required to create a job")
	}

	platform := strings.ToLower(strings.TrimSpace(args.DeliveryPlatform))
	target := strings.TrimSpace(args.DeliveryTarget)
	if platform != "" && platform != "whatsapp" && platform != "discord" {
		return "", fmt.Errorf("cronjob_manage: delivery_platform must be \"whatsapp\" or \"discord\", got %q", args.DeliveryPlatform)
	}
	if (platform == "") != (target == "") {
		return "", errors.New("cronjob_manage: delivery_platform and delivery_target must be provided together")
	}

	contextFrom := NormalizeContextFrom(args.ContextFrom)
	if len(contextFrom) > 0 && (args.NoAgent || script != "") {
		return "", errors.New("cronjob_manage: context_from requires an agent job")
	}
	if len(contextFrom) > 0 {
		validated, err := ValidateContextFrom(ctx, t.store, "", contextFrom)
		if err != nil {
			return "", fmt.Errorf("cronjob_manage: %w", err)
		}
		contextFrom = validated
	}

	if args.AllowDangerous && t.DenyDangerous {
		return "", errors.New("cronjob_manage: allow_dangerous is prohibited under deny-dangerous approval mode")
	}
	if args.AllowDangerous && !t.AllowDangerousParam {
		// The field is not offered to the model; a client that injects it
		// anyway must not get an unattended YOLO job.
		return "", errors.New("cronjob_manage: allow_dangerous is not permitted from agent-created jobs (cron.allow_dangerous_from_agent is off); a human can create it with `cron add --allow-dangerous`")
	}
	nextRunAt, err := ParseAndNextRunIn(scheduleType, scheduleExpr, t.now(), loc)
	if err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}

	job := &store.CronJob{
		Name:             name,
		ScheduleType:     scheduleType,
		ScheduleExpr:     scheduleExpr,
		Timezone:         timezone,
		Prompt:           prompt,
		PreCheck:         preCheck,
		PreCheckTrigger:  trigger,
		Script:           script,
		NoAgent:          args.NoAgent,
		DeliveryPlatform: platform,
		DeliveryTarget:   target,
		ContextFrom:      contextFrom,
		AllowDangerous:   args.AllowDangerous,
		Enabled:          true,
		NextRunAt:        &nextRunAt,
	}
	if err := t.store.CreateCronJob(ctx, job); err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}
	return marshalResult(job)
}

func (t *ManageTool) pause(ctx context.Context, args *manageArgs) (string, error) {
	id, err := requireID(args.ID)
	if err != nil {
		return "", err
	}
	job, err := t.store.GetCronJob(ctx, id)
	if err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}
	if err := t.store.SetCronJobEnabled(ctx, id, false); err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}
	job.Enabled = false
	return marshalResult(job)
}

func (t *ManageTool) resume(ctx context.Context, args *manageArgs) (string, error) {
	id, err := requireID(args.ID)
	if err != nil {
		return "", err
	}
	job, err := t.store.GetCronJob(ctx, id)
	if err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(job.ScheduleType)) {
	case ScheduleTypeOnce:
		// Never fire a one-shot job whose moment passed while it was paused.
		if job.NextRunAt == nil || !job.NextRunAt.After(t.now()) {
			return "", fmt.Errorf("cronjob_manage: cannot resume one-shot job %s: its scheduled time has passed; create a new job instead", id)
		}
	case ScheduleTypeCron:
		if job.NextRunAt == nil {
			// Only reachable for jobs inserted without a next run time.
			loc, lerr := LocationForTimezone(job.Timezone)
			if lerr != nil {
				return "", fmt.Errorf("cronjob_manage: %w", lerr)
			}
			next, perr := ParseAndNextRunIn(ScheduleTypeCron, job.ScheduleExpr, t.now(), loc)
			if perr != nil {
				return "", fmt.Errorf("cronjob_manage: %w", perr)
			}
			var lastRun time.Time
			if job.LastRunAt != nil {
				lastRun = *job.LastRunAt
			}
			if err := t.store.UpdateCronJobRunState(ctx, id, &next, lastRun, job.LastStatus, job.RetryCount, job.LastErrorNotified); err != nil {
				return "", fmt.Errorf("cronjob_manage: %w", err)
			}
			job.NextRunAt = &next
		}
	default:
		return "", fmt.Errorf("cronjob_manage: job %s has unknown schedule type %q", id, job.ScheduleType)
	}

	if err := t.store.SetCronJobEnabled(ctx, id, true); err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}
	job.Enabled = true
	return marshalResult(job)
}

func (t *ManageTool) delete(ctx context.Context, args *manageArgs) (string, error) {
	id, err := requireID(args.ID)
	if err != nil {
		return "", err
	}
	if err := t.store.DeleteCronJob(ctx, id); err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}
	return marshalResult(map[string]any{
		"id":      id,
		"deleted": true,
	})
}

func (t *ManageTool) history(ctx context.Context, args *manageArgs) (string, error) {
	id, err := requireID(args.ID)
	if err != nil {
		return "", err
	}
	if _, err := t.store.GetCronJob(ctx, id); err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 10
	}
	runs, err := t.store.ListCronRuns(ctx, id, limit)
	if err != nil {
		return "", fmt.Errorf("cronjob_manage: %w", err)
	}
	return marshalResult(map[string]any{
		"id":    id,
		"count": len(runs),
		"runs":  runs,
	})
}
