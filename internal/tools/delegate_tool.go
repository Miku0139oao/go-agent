package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DelegateTaskInput is one isolated subtask handed to a delegated agent.
type DelegateTaskInput struct {
	Goal       string `json:"goal"`
	Context    string `json:"context,omitempty"`
	WorkingDir string `json:"working_dir,omitempty"`
	// WorktreeIsolation runs the child in a fresh Git worktree on branch
	// agent/<task_id>; the report includes the branch and diff stat.
	WorktreeIsolation bool `json:"worktree_isolation,omitempty"`
	// Async starts the child in the background and returns a job id immediately.
	Async bool `json:"async,omitempty"`
}

// DelegateStatusStarted marks an output for a task that was handed to a
// background job rather than executed inline.
const DelegateStatusStarted = "started"

// DelegateTaskOutput is the result of one delegated subtask.
type DelegateTaskOutput struct {
	Index      int           `json:"index"`
	Goal       string        `json:"goal"`
	Output     string        `json:"output"`
	Err        string        `json:"err,omitempty"`
	Iterations int           `json:"iterations"`
	Duration   time.Duration `json:"duration"`
	// JobID identifies a background job created with async.
	JobID string `json:"job_id,omitempty"`
	// Status is empty for inline tasks and DelegateStatusStarted for async.
	Status string `json:"status,omitempty"`
	// Branch, Worktree and DiffStat report Git worktree isolation.
	Branch   string `json:"branch,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	DiffStat string `json:"diff_stat,omitempty"`
}

// DelegateFunc runs a batch of isolated subtasks, returning outputs in input
// order. It is implemented by internal/agent and kept as a plain function type
// so internal/tools does not depend on internal/agent.
type DelegateFunc func(ctx context.Context, tasks []DelegateTaskInput) ([]DelegateTaskOutput, error)

// DelegateTool lets the model fan work out to isolated child agents.
type DelegateTool struct {
	fn            DelegateFunc
	maxConcurrent int
}

// NewDelegateTool creates a delegate_task tool driven by fn. maxConcurrent is
// advisory and reported in the description; the DelegateFunc enforces it.
func NewDelegateTool(fn DelegateFunc, maxConcurrent int) *DelegateTool {
	return &DelegateTool{fn: fn, maxConcurrent: maxConcurrent}
}

// Name implements Tool.
func (t *DelegateTool) Name() string { return "delegate_task" }

// Description implements Tool.
func (t *DelegateTool) Description() string {
	limit := ""
	if t.maxConcurrent > 0 {
		limit = fmt.Sprintf(" Up to %d tasks run in parallel.", t.maxConcurrent)
	}
	return "Delegate one or more independent, well-scoped subtasks to isolated child agents. " +
		"Each child has its own fresh context and tool set (memory writes and cron management are unavailable) " +
		"and returns a final report. Provide a clear goal and any context the child needs; children cannot ask follow-up questions. " +
		"Set worktree_isolation to run each child in its own Git worktree on branch agent/<task_id>; the report includes the branch and diff stat. " +
		"Set async to start the tasks in the background: the call returns job ids immediately, and agent_manage lists, inspects, steers or cancels them." + limit
}

// ParametersSchema implements Tool.
func (t *DelegateTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"tasks": map[string]any{
				"type":        "array",
				"description": "Independent subtasks to run in parallel.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"goal":        map[string]any{"type": "string", "description": "What the child should accomplish. Required."},
						"context":     map[string]any{"type": "string", "description": "Relevant background, constraints and expected output format."},
						"working_dir": map[string]any{"type": "string", "description": "Optional working directory for the child (defaults to the parent's)."},
					},
					"required":             []string{"goal"},
					"additionalProperties": false,
				},
			},
			"worktree_isolation": map[string]any{
				"type":        "boolean",
				"description": "Run each task in its own Git worktree (branch agent/<task_id>) and report the branch, path and diff stat.",
			},
			"async": map[string]any{
				"type":        "boolean",
				"description": "Start tasks in the background and return job ids; inspect them with agent_manage.",
			},
		},
		"required":             []string{"tasks"},
		"additionalProperties": false,
	}
}

type delegateArgs struct {
	Tasks             []DelegateTaskInput `json:"tasks"`
	WorktreeIsolation bool                `json:"worktree_isolation"`
	Async             bool                `json:"async"`
}

// Execute implements Tool.
func (t *DelegateTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args delegateArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("delegate_task: invalid arguments: %w", err)
	}
	if t.fn == nil {
		return "", errors.New("delegate_task: delegation is not available in this context")
	}
	if len(args.Tasks) == 0 {
		return "", errors.New("delegate_task: at least one task is required")
	}
	for i := range args.Tasks {
		args.Tasks[i].Goal = strings.TrimSpace(args.Tasks[i].Goal)
		if args.Tasks[i].Goal == "" {
			return "", fmt.Errorf("delegate_task: task %d has an empty goal", i+1)
		}
		if args.WorktreeIsolation {
			args.Tasks[i].WorktreeIsolation = true
		}
		if args.Async {
			args.Tasks[i].Async = true
		}
	}

	outputs, err := t.fn(ctx, args.Tasks)
	if err != nil {
		return "", fmt.Errorf("delegate_task: %w", err)
	}
	return formatDelegateOutputs(args.Tasks, outputs), nil
}

// formatDelegateOutputs renders child reports in input order.
func formatDelegateOutputs(tasks []DelegateTaskInput, outputs []DelegateTaskOutput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Delegated %d task(s).\n", len(tasks))
	// Aggregate state on the first status line so the card glyph reflects the
	// whole batch: one failed child must not hide behind a completed sibling,
	// and a model-authored goal (flattened below) can never spoof the status.
	var failedN, cancelledN, startedN int
	for _, out := range outputs {
		switch {
		case strings.Contains(strings.ToLower(out.Err), "context canceled"):
			cancelledN++
		case out.Err != "":
			failedN++
		case out.Status == DelegateStatusStarted && out.JobID != "":
			startedN++
		}
	}
	switch {
	case failedN > 0:
		fmt.Fprintf(&b, "status: failed (%d of %d task(s) failed)\n", failedN, len(tasks))
	case cancelledN > 0:
		fmt.Fprintf(&b, "status: canceled (%d of %d task(s) canceled)\n", cancelledN, len(tasks))
	case startedN > 0:
		fmt.Fprintf(&b, "status: started in background (%d of %d task(s))\n", startedN, len(tasks))
	default:
		fmt.Fprintf(&b, "status: completed (%d task(s))\n", len(tasks))
	}
	for i, task := range tasks {
		var out DelegateTaskOutput
		if i < len(outputs) {
			out = outputs[i]
		}
		goal := strings.TrimSpace(task.Goal)
		if g := strings.TrimSpace(out.Goal); g != "" {
			goal = g
		}
		if goal == "" {
			goal = "(no goal)"
		}
		// One-line header: a newline in the goal would otherwise break the
		// "## Task" framing and could inject a fake status line.
		goal = strings.Join(strings.Fields(goal), " ")
		fmt.Fprintf(&b, "\n## Task %d: %s\n", i+1, goal)

		if out.Branch != "" {
			fmt.Fprintf(&b, "branch: %s\n", out.Branch)
		}
		if out.Worktree != "" {
			fmt.Fprintf(&b, "worktree: %s\n", out.Worktree)
		}
		if out.Status == DelegateStatusStarted && out.JobID != "" {
			fmt.Fprintf(&b, "status: started in background (job %s)\n", out.JobID)
			b.WriteString("inspect, steer or cancel it with agent_manage.\n")
			continue
		}

		duration := out.Duration.Round(time.Millisecond)
		if out.Err != "" {
			fmt.Fprintf(&b, "status: failed after %s (%d iteration(s))\nerror: %s\n",
				duration, out.Iterations, out.Err)
			if output := strings.TrimSpace(out.Output); output != "" {
				b.WriteString("\npartial output:\n")
				b.WriteString(output)
				b.WriteString("\n")
			}
			writeDiffStat(&b, out.DiffStat)
			continue
		}
		fmt.Fprintf(&b, "status: completed in %s (%d iteration(s))\n", duration, out.Iterations)
		output := strings.TrimSpace(out.Output)
		if output == "" {
			output = "(no output)"
		}
		b.WriteString("\n")
		b.WriteString(output)
		b.WriteString("\n")
		writeDiffStat(&b, out.DiffStat)
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// writeDiffStat renders a worktree diff summary when one exists.
func writeDiffStat(b *strings.Builder, diffStat string) {
	diffStat = strings.TrimSpace(diffStat)
	if diffStat == "" {
		return
	}
	b.WriteString("\ndiff stat:\n")
	b.WriteString(diffStat)
	b.WriteString("\n")
}
