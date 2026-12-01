package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AgentJobInfo is the status of one background subagent job.
type AgentJobInfo struct {
	ID         string
	SessionID  string
	Goal       string
	Status     string
	Output     string
	Error      string
	Iterations int
	Branch     string
	Worktree   string
	DiffStat   string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// AgentJobManager exposes background subagent jobs to the agent_manage tool
// and to front ends. It is implemented by internal/agent.
type AgentJobManager interface {
	List(limit int) ([]AgentJobInfo, error)
	Get(id string) (AgentJobInfo, bool)
	Cancel(id string) bool
	Steer(id, message string) bool
}

// AgentManageTool lets the model inspect and control background subagent jobs.
type AgentManageTool struct {
	jobs AgentJobManager
}

// NewAgentManageTool creates the agent_manage tool. A nil manager yields a tool
// that reports background delegation as unavailable.
func NewAgentManageTool(jobs AgentJobManager) *AgentManageTool {
	return &AgentManageTool{jobs: jobs}
}

// Name implements Tool.
func (t *AgentManageTool) Name() string { return "agent_manage" }

// Description implements Tool.
func (t *AgentManageTool) Description() string {
	return "Inspect and control subagent jobs started with delegate_task async:true. " +
		"Actions: list, status <id>, cancel <id>, steer <id> <message>."
}

// ParametersSchema implements Tool.
func (t *AgentManageTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":  map[string]any{"type": "string", "enum": []string{"list", "status", "cancel", "steer"}, "description": "Operation to perform."},
			"id":      map[string]any{"type": "string", "description": "Job id for status, cancel and steer."},
			"message": map[string]any{"type": "string", "description": "Guidance to deliver to a running job (steer)."},
			"limit":   map[string]any{"type": "integer", "description": "Maximum jobs to list (default 20, max 200)."},
		},
		"required":             []string{"action"},
		"additionalProperties": false,
	}
}

type agentManageArgs struct {
	Action  string `json:"action"`
	ID      string `json:"id"`
	Message string `json:"message"`
	Limit   int    `json:"limit"`
}

// Execute implements Tool.
func (t *AgentManageTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args agentManageArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("agent_manage: invalid arguments: %w", err)
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	id := strings.TrimSpace(args.ID)
	if t.jobs == nil {
		return "", errors.New("agent_manage: background subagents are not available in this context")
	}
	switch action {
	case "list":
		jobs, err := t.jobs.List(args.Limit)
		if err != nil {
			return "", fmt.Errorf("agent_manage: %w", err)
		}
		return FormatAgentJobs(jobs), nil
	case "status":
		if id == "" {
			return "", errors.New("agent_manage: status requires an id")
		}
		job, ok := t.jobs.Get(id)
		if !ok {
			return "", fmt.Errorf("agent_manage: no job %q", id)
		}
		return FormatAgentJobDetail(job), nil
	case "cancel":
		if id == "" {
			return "", errors.New("agent_manage: cancel requires an id")
		}
		if !t.jobs.Cancel(id) {
			return "", fmt.Errorf("agent_manage: no running job %q", id)
		}
		return fmt.Sprintf("Cancellation requested for job %s.\n", id), nil
	case "steer":
		if id == "" {
			return "", errors.New("agent_manage: steer requires an id")
		}
		message := strings.TrimSpace(args.Message)
		if message == "" {
			return "", errors.New("agent_manage: steer requires a message")
		}
		if !t.jobs.Steer(id, message) {
			return "", fmt.Errorf("agent_manage: no running job %q", id)
		}
		return fmt.Sprintf("Steering message queued for job %s.\n", id), nil
	default:
		return "", fmt.Errorf("agent_manage: unknown action %q", args.Action)
	}
}

func FormatAgentJobs(jobs []AgentJobInfo) string {
	if len(jobs) == 0 {
		return "No subagent jobs.\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d subagent job(s):\n", len(jobs))
	for _, job := range jobs {
		goal := strings.TrimSpace(job.Goal)
		if len(goal) > 80 {
			goal = goal[:80] + "…"
		}
		fmt.Fprintf(&b, "- %s  %-9s  %s  %s\n", job.ID, job.Status,
			job.CreatedAt.UTC().Format("2006-01-02 15:04"), goal)
		if job.Branch != "" {
			fmt.Fprintf(&b, "  branch: %s\n", job.Branch)
		}
	}
	return b.String()
}

func FormatAgentJobDetail(job AgentJobInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "job: %s\n", job.ID)
	fmt.Fprintf(&b, "status: %s\n", job.Status)
	fmt.Fprintf(&b, "goal: %s\n", job.Goal)
	fmt.Fprintf(&b, "iterations: %d\n", job.Iterations)
	if job.Branch != "" {
		fmt.Fprintf(&b, "branch: %s\n", job.Branch)
	}
	if job.Worktree != "" {
		fmt.Fprintf(&b, "worktree: %s\n", job.Worktree)
	}
	if job.UpdatedAt.After(job.CreatedAt) {
		fmt.Fprintf(&b, "updated: %s\n", job.UpdatedAt.UTC().Format(time.RFC3339))
	}
	if job.DiffStat != "" {
		fmt.Fprintf(&b, "\ndiff stat:\n%s\n", strings.TrimSpace(job.DiffStat))
	}
	if job.Error != "" {
		fmt.Fprintf(&b, "\nerror: %s\n", job.Error)
	}
	if output := strings.TrimSpace(job.Output); output != "" {
		fmt.Fprintf(&b, "\noutput:\n%s\n", output)
	}
	return b.String()
}
