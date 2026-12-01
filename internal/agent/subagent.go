package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"go-agent/internal/llm"
	"go-agent/internal/redact"
	"go-agent/internal/tools"
)

// Subagent defaults.
const (
	// subagentDefaultMaxTokens caps a child completion.
	subagentDefaultMaxTokens = 8192
	// subagentOutputCap bounds the report a child hands back.
	subagentOutputCap = 32 * 1024
)

// Tools a subagent never receives: memory and cron management mutate shared,
// long-lived state, and delegate_task is re-added only while recursion budget
// remains.
const (
	excludedToolMemory   = "memory"
	excludedToolCron     = "cronjob_manage"
	excludedToolDelegate = "delegate_task"
	excludedToolProcess  = "process_manage"
)

// SubagentConfig configures delegation.
type SubagentConfig struct {
	Provider         llm.Provider
	Model            string
	MaxTokens        int
	MaxConcurrent    int
	MaxDepth         int
	MaxIterations    int
	BaseSystemPrompt string
	BaseRegistry     *tools.Registry
	DefaultWorkDir   string
	// OnUsage, when set, receives the usage of every child completion.
	OnUsage func(provider, model string, usage llm.Usage)
}

// withDefaults fills unset fields.
func (c SubagentConfig) withDefaults() SubagentConfig {
	if c.MaxTokens <= 0 {
		c.MaxTokens = subagentDefaultMaxTokens
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = 1
	}
	if c.MaxDepth < 0 {
		c.MaxDepth = 0
	}
	if c.MaxIterations <= 0 {
		c.MaxIterations = 15
	}
	return c
}

// SubagentRunner executes batches of delegated tasks at one recursion depth.
type SubagentRunner struct {
	cfg          SubagentConfig
	currentDepth int
}

// NewSubagentRunner creates a runner at the given depth. Depth 0 is the parent
// agent; child runs execute at currentDepth+1.
func NewSubagentRunner(cfg SubagentConfig, currentDepth int) *SubagentRunner {
	return &SubagentRunner{cfg: cfg.withDefaults(), currentDepth: currentDepth}
}

// RunTasks runs every task in its own isolated agent loop and returns the
// outputs in input order. At most MaxConcurrent tasks run at once; the first
// child failure does not cancel the others (its error is recorded in that
// child's output), but a cancelled parent ctx aborts every child promptly.
func (r *SubagentRunner) RunTasks(ctx context.Context, tasks []tools.DelegateTaskInput) ([]tools.DelegateTaskOutput, error) {
	if len(tasks) == 0 {
		return nil, errors.New("agent: RunTasks: no tasks")
	}
	if r.cfg.Provider == nil {
		return nil, errors.New("agent: RunTasks: nil provider")
	}

	risk := r.childRegistry()
	outputs := make([]tools.DelegateTaskOutput, len(tasks))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(r.cfg.MaxConcurrent)
	for i := range tasks {
		g.Go(func() error {
			outputs[i] = r.runOne(gctx, tasks[i], i, risk)
			return nil // failures are reported per task, not fatal to the batch
		})
	}
	_ = g.Wait()

	if err := ctx.Err(); err != nil {
		return outputs, err
	}
	return outputs, nil
}

// childRegistry builds the tool set a child may use. memory and cron management
// are always stripped; delegate_task is present only while recursion budget
// remains.
func (r *SubagentRunner) childRegistry() *tools.Registry {
	childDepth := r.currentDepth + 1
	exclude := []string{excludedToolMemory, excludedToolCron, excludedToolProcess}
	recursionAllowed := childDepth < r.cfg.MaxDepth
	if !recursionAllowed {
		exclude = append(exclude, excludedToolDelegate)
	}

	base := r.cfg.BaseRegistry
	var reg *tools.Registry
	if base != nil {
		reg = base.CloneFiltered(exclude...)
	} else {
		reg = tools.NewRegistry()
	}
	if recursionAllowed {
		next := NewSubagentRunner(r.cfg, childDepth)
		reg.Register(tools.NewDelegateTool(next.RunTasks, r.cfg.MaxConcurrent))
	} else {
		reg.Unregister(excludedToolDelegate)
	}
	return reg
}

// runOne executes a single delegated task to completion.
func (r *SubagentRunner) runOne(ctx context.Context, task tools.DelegateTaskInput, index int, registry *tools.Registry) tools.DelegateTaskOutput {
	start := time.Now()
	out := tools.DelegateTaskOutput{Index: index, Goal: task.Goal}

	if err := ctx.Err(); err != nil {
		out.Err = err.Error()
		out.Duration = time.Since(start)
		return out
	}

	workDir := strings.TrimSpace(task.WorkingDir)
	if workDir == "" {
		workDir = r.cfg.DefaultWorkDir
	}

	text, iterations, err := r.runLoop(ctx, task, workDir, registry)
	out.Output = redact.Redact(text)
	out.Iterations = iterations
	if err != nil {
		out.Err = redact.Redact(err.Error())
	}
	out.Duration = time.Since(start)
	return out
}

// runLoop is the child ReAct loop. It keeps the whole conversation in memory —
// no session rows — so the parent's store stays clean.
func (r *SubagentRunner) runLoop(ctx context.Context, task tools.DelegateTaskInput, workDir string, registry *tools.Registry) (string, int, error) {
	systemPrompt, err := r.childSystemPrompt(workDir)
	if err != nil {
		return "", 0, err
	}
	toolDefs := sortedToolDefs(registry)

	messages := make([]llm.Message, 0, 8)
	messages = append(messages, llm.Message{Role: llm.RoleUser, Content: buildChildBrief(task, workDir)})

	var finalText strings.Builder
	iterations := 0
	for iterations < r.cfg.MaxIterations {
		if err := ctx.Err(); err != nil {
			return finalText.String(), iterations, err
		}
		iterations++

		resp, err := llm.Collect(ctx, r.cfg.Provider, llm.ChatRequest{
			Model:        r.cfg.Model,
			SystemPrompt: systemPrompt,
			Messages:     messages,
			Tools:        toolDefs,
			MaxTokens:    r.cfg.MaxTokens,
		}, nil)
		if err != nil {
			return finalText.String(), iterations, err
		}
		if r.cfg.OnUsage != nil {
			r.cfg.OnUsage(r.cfg.Provider.Name(), r.cfg.Model, resp.Usage)
		}

		if resp.Content != "" {
			if finalText.Len() > 0 {
				finalText.WriteString("\n")
			}
			finalText.WriteString(resp.Content)
		}

		messages = append(messages, llm.Message{
			Role:      llm.RoleAssistant,
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		if len(resp.ToolCalls) == 0 {
			return capString(strings.TrimSpace(finalText.String()), subagentOutputCap), iterations, nil
		}

		for _, call := range resp.ToolCalls {
			content := r.invokeChildTool(ctx, registry, call)
			if err := ctx.Err(); err != nil {
				return capString(strings.TrimSpace(finalText.String()), subagentOutputCap), iterations, err
			}
			messages = append(messages, llm.Message{
				Role:       llm.RoleTool,
				Content:    content,
				ToolCallID: call.ID,
				ToolName:   call.Name,
			})
		}
	}

	return capString(strings.TrimSpace(finalText.String()), subagentOutputCap), iterations,
		fmt.Errorf("subagent reached max iterations (%d) without finishing", r.cfg.MaxIterations)
}

// invokeChildTool runs one tool call, converting unknown tools, bad JSON and
// panics into tool-result text the child can read.
func (r *SubagentRunner) invokeChildTool(ctx context.Context, registry *tools.Registry, call llm.ToolCall) string {
	t, ok := registry.Get(call.Name)
	if !ok {
		return fmt.Sprintf("error: tool %q is not available to subagents", call.Name)
	}
	args := json.RawMessage(call.Arguments)
	if strings.TrimSpace(call.Arguments) == "" {
		args = json.RawMessage("{}")
	}
	if !json.Valid(args) {
		return fmt.Sprintf("error: tool %q arguments are not valid JSON", call.Name)
	}

	type result struct {
		text string
		err  error
	}
	callCtx := tools.WithToolCallID(ctx, call.ID)
	done := make(chan result, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- result{err: fmt.Errorf("panicked: %v", p)}
			}
		}()
		text, err := t.Execute(callCtx, args)
		done <- result{text: redact.Redact(text), err: err}
	}()

	select {
	case <-ctx.Done():
		return "error: " + ctx.Err().Error()
	case res := <-done:
		if res.err != nil {
			errMsg := redact.Redact(res.err.Error())
			if res.text == "" {
				return "error: " + errMsg
			}
			return res.text + "\nerror: " + errMsg
		}
		return res.text
	}
}

// childSystemPrompt reuses the parent's prompt (so the child shares the cached
// prefix) and appends subagent operating rules.
func (r *SubagentRunner) childSystemPrompt(workDir string) (string, error) {
	base := strings.TrimSpace(r.cfg.BaseSystemPrompt)
	if base == "" {
		prompt, err := BuildSystemPrompt(PromptInputs{WorkingDir: workDir})
		if err != nil {
			return "", err
		}
		base = prompt
	}
	return base + "\n\n" + subagentPromptSuffix, nil
}

// subagentPromptSuffix is appended to every child's system prompt.
const subagentPromptSuffix = `# Subagent mode

You are a subagent working on exactly one delegated task.
- You have your own fresh conversation; the parent cannot see your intermediate steps, only your final message.
- Do not ask questions — nobody will answer. State any assumption you had to make.
- Stay tightly scoped to the goal. Do not start unrelated work.
- Finish with a complete, self-contained report: what you did, what you found, exact paths/commands/outputs that matter, and anything the parent must know.
- If you cannot finish, report what you completed, what blocked you, and the most useful next step.`

// buildChildBrief renders the child's opening user message.
func buildChildBrief(task tools.DelegateTaskInput, workDir string) string {
	var b strings.Builder
	b.WriteString("# Delegated task\n\n")
	b.WriteString("Goal: ")
	b.WriteString(strings.TrimSpace(task.Goal))
	b.WriteString("\n")
	if ctx := strings.TrimSpace(task.Context); ctx != "" {
		b.WriteString("\nContext:\n")
		b.WriteString(ctx)
		b.WriteString("\n")
	}
	if workDir != "" {
		b.WriteString("\nWorking directory: ")
		b.WriteString(workDir)
		b.WriteString("\n")
	}
	b.WriteString("\nComplete the goal fully, then reply with your final report. Do not ask questions.")
	return b.String()
}

// capString truncates s to at most n bytes at a rune boundary.
func capString(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "\n…[truncated]"
}
