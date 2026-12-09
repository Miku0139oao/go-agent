package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/hooks"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Subagent defaults.
const (
	// subagentDefaultMaxTokens caps a child completion.
	subagentDefaultMaxTokens = 8192
	// subagentOutputCap bounds the report a child hands back.
	subagentOutputCap = 32 * 1024
)

// Tools a subagent never receives: memory and cron management mutate shared,
// long-lived state, delegate_task is re-added only while recursion budget
// remains, and the send tools are bound to the parent chat (a child's isolated
// worktree output could otherwise be pushed to the human behind the session).
const (
	excludedToolMemory      = "memory"
	excludedToolCron        = "cronjob_manage"
	excludedToolDelegate    = "delegate_task"
	excludedToolProcess     = "process_manage"
	excludedToolAgents      = "agent_manage"
	excludedToolSendMedia   = tools.SendMediaToolName
	excludedToolSendMessage = tools.SendMessageToolName
	// The manage tools change the bot's public identity and its platform
	// state (avatar, groups, channels); a delegated child doing isolated
	// work must not rewrite what the human sees.
	excludedToolDiscordManage  = tools.DiscordManageToolName
	excludedToolWhatsAppManage = tools.WhatsAppManageToolName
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
	// Store and SessionID enable async delegation: job state is written to
	// state.db and tied to the parent session.
	Store     *store.Store
	SessionID func() string
	// AsyncManager is shared with child runners so nested delegation controls
	// the same job set.
	AsyncManager *AsyncAgentManager
	// OnUsage, when set, receives the session the child worked for and the
	// usage of every child completion, so ledger rows can be attributed to
	// that session's USD limit.
	OnUsage func(sessionID, provider, model string, usage llm.Usage)
	// Hooks run the parent's lifecycle hooks for child tool calls too, so an
	// on_tool_before policy applies uniformly.
	Hooks *hooks.Runner
	// Budget mirrors the parent's budget policy. Child model calls check it
	// before every completion, so pause mode also stops delegated spending.
	// Store must be set for the check; SessionID identifies the session whose
	// session-limit spend counts.
	Budget config.BudgetConfig
	// IdleTimeout, when positive, aborts a child completion that produces no
	// stream event for that long.
	IdleTimeout time.Duration
	// AllowedTools, when non-empty, is the only tool surface delegated
	// children may use (on top of the fixed exclusions). It comes from
	// subagent.allowed_tools so an operator can keep delegation read-only.
	AllowedTools []string
	// Guardrails mirrors the parent's tool-loop guardrail thresholds and
	// per-turn caps so delegated children enforce the same controller.
	Guardrails config.GuardrailsConfig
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
	async        *AsyncAgentManager
}

// NewSubagentRunner creates a runner at the given depth. Depth 0 is the parent
// agent; child runs execute at currentDepth+1.
func NewSubagentRunner(cfg SubagentConfig, currentDepth int) *SubagentRunner {
	cfg = cfg.withDefaults()
	r := &SubagentRunner{cfg: cfg, currentDepth: currentDepth}
	r.async = cfg.AsyncManager
	if r.async == nil && cfg.Store != nil {
		r.async = newAsyncAgentManager(cfg.Store, cfg.SessionID, cfg.MaxConcurrent)
	}
	return r
}

// AgentJobs exposes the background job manager, or nil when async delegation is
// unavailable (no store configured).
func (r *SubagentRunner) AgentJobs() *AsyncAgentManager { return r.async }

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

	var syncIndexes []int
	for i := range tasks {
		if tasks[i].Async {
			outputs[i] = r.startAsync(ctx, tasks[i], i, risk)
			continue
		}
		syncIndexes = append(syncIndexes, i)
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(r.cfg.MaxConcurrent)
	for _, i := range syncIndexes {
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
	exclude := []string{excludedToolMemory, excludedToolCron, excludedToolProcess, excludedToolAgents, excludedToolSendMedia, excludedToolSendMessage, excludedToolDiscordManage, excludedToolWhatsAppManage}
	recursionAllowed := childDepth < r.cfg.MaxDepth
	if !recursionAllowed {
		exclude = append(exclude, excludedToolDelegate)
	}

	base := r.cfg.BaseRegistry
	var reg *tools.Registry
	if base != nil {
		if len(r.cfg.AllowedTools) > 0 {
			// The configured allowlist narrows the inherited session surface:
			// a tool the parent session does not expose is never granted, even
			// if it is named.
			reg = base.CloneAllowed(r.cfg.AllowedTools...).CloneFiltered(exclude...)
		} else {
			reg = base.CloneFiltered(exclude...)
		}
	} else {
		reg = tools.NewRegistry()
	}
	if len(r.cfg.AllowedTools) > 0 {
		// The run_go script bridge is a snapshot taken from the parent
		// registry; re-intersect it with the child's narrowed surface so an
		// allowlist that drops read_file, search_files or a web tool cannot be
		// bypassed through agentBridge.
		if candidate, ok := reg.Get("run_go"); ok {
			if runGo, ok := candidate.(*tools.RunGoTool); ok {
				names := make(map[string]bool, len(reg.Names()))
				for _, name := range reg.Names() {
					names[name] = true
				}
				reg.Register(runGo.NarrowScriptBridge(names))
			}
		}
	}
	if recursionAllowed {
		childCfg := r.cfg
		childCfg.AsyncManager = r.async
		next := NewSubagentRunner(childCfg, childDepth)
		reg.Register(tools.NewDelegateTool(next.RunTasks, r.cfg.MaxConcurrent))
	} else {
		reg.Unregister(excludedToolDelegate)
	}
	return reg
}

// runOne executes a single delegated task to completion.
func (r *SubagentRunner) runOne(ctx context.Context, task tools.DelegateTaskInput, index int, registry *tools.Registry) tools.DelegateTaskOutput {
	start := time.Now()
	workDir, out, ok := r.prepareWorktree(ctx, task, newAgentTaskID(), index)
	if !ok {
		out.Duration = time.Since(start)
		return out
	}
	// An isolated child gets confined tools: absolute paths and ".." escapes
	// are rejected so its writes cannot leak into the parent repository.
	taskRegistry := registry.CloneWithWorkDir(workDir)
	if out.Worktree != "" {
		taskRegistry = registry.CloneConfinedWithWorkDir(workDir)
	}
	return r.runPrepared(ctx, task, index, workDir, out, taskRegistry, nil, start)
}

// startAsync records a background job and returns its id immediately. The job
// survives the parent turn; it is bounded by asyncJobTimeout and can be
// cancelled or steered through the shared AsyncAgentManager.
func (r *SubagentRunner) startAsync(ctx context.Context, task tools.DelegateTaskInput, index int, registry *tools.Registry) tools.DelegateTaskOutput {
	start := time.Now()
	out := tools.DelegateTaskOutput{Index: index, Goal: task.Goal}
	if r.async == nil || r.cfg.Store == nil {
		out.Err = "async delegation is unavailable in this context"
		out.Duration = time.Since(start)
		return out
	}
	// Background children consume the same max_concurrent budget as synchronous
	// ones: without a bound, a loop of async delegations could start unlimited
	// concurrent model calls.
	if maxJobs, ok := r.async.tryStart(); !ok {
		out.Err = fmt.Sprintf("async delegation: %d background subagents already running (subagent.max_concurrent); wait for one to finish or cancel it with agent_manage", maxJobs)
		out.Duration = time.Since(start)
		return out
	}

	jobID := newAgentTaskID()
	workDir, prepared, ok := r.prepareWorktree(ctx, task, jobID, index)
	if !ok {
		r.async.releaseSlot()
		prepared.Duration = time.Since(start)
		return prepared
	}

	out.JobID = jobID
	out.Status = tools.DelegateStatusStarted
	out.Branch = prepared.Branch
	out.Worktree = prepared.Worktree

	job := &store.SubagentJob{
		ID:        jobID,
		SessionID: r.sessionID(),
		Goal:      task.Goal,
		Status:    store.SubagentRunning,
		Branch:    out.Branch,
		Worktree:  out.Worktree,
	}
	if err := r.cfg.Store.CreateSubagentJob(ctx, job); err != nil {
		r.async.releaseSlot()
		out.Err = "async delegation: " + err.Error()
		out.JobID, out.Status = "", ""
		out.Duration = time.Since(start)
		return out
	}

	jobCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), asyncJobTimeout)
	live := r.async.track(jobID, cancel)
	taskRegistry := registry.CloneWithWorkDir(workDir)
	if prepared.Worktree != "" {
		// Worktree-isolated children get confined path tools (see runOne).
		taskRegistry = registry.CloneConfinedWithWorkDir(workDir)
	}
	r.async.wg.Add(1)
	go func() {
		defer r.async.wg.Done()
		defer r.async.release(jobID)
		defer r.async.releaseSlot()
		defer cancel()

		result := r.runPrepared(jobCtx, task, index, workDir, prepared, taskRegistry, live.drainSteer, time.Now())
		status := store.SubagentCompleted
		if result.Err != "" {
			status = store.SubagentFailed
			if jobCtx.Err() != nil {
				status = store.SubagentCancelled
			}
		}
		updCtx, updCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer updCancel()
		_ = r.cfg.Store.UpdateSubagentJobResult(updCtx, jobID, status,
			result.Output, result.Err, result.Iterations, result.DiffStat)
	}()

	out.Duration = time.Since(start)
	return out
}

// runPrepared runs the child loop for an already-resolved working directory.
// steer, when non-nil, supplies parent guidance before each model call.
func (r *SubagentRunner) runPrepared(ctx context.Context, task tools.DelegateTaskInput, index int, workDir string, base tools.DelegateTaskOutput, registry *tools.Registry, steer func() []string, start time.Time) tools.DelegateTaskOutput {
	out := base
	if err := ctx.Err(); err != nil {
		out.Err = err.Error()
		out.Duration = time.Since(start)
		return out
	}

	text, iterations, err := r.runLoop(ctx, task, workDir, registry, steer)
	out.Output = redact.Redact(text)
	out.Iterations = iterations
	if err != nil {
		out.Err = redact.Redact(err.Error())
	}
	if out.Worktree != "" {
		out.DiffStat = worktreeDiffStat(ctx, out.Worktree)
	}
	out.Duration = time.Since(start)
	return out
}

// sessionID returns the parent session id recorded on background jobs.
func (r *SubagentRunner) sessionID() string {
	if r.cfg.SessionID != nil {
		if id := strings.TrimSpace(r.cfg.SessionID()); id != "" {
			return id
		}
	}
	return "subagent"
}

// checkBudget applies the parent budget policy to a child completion. Pause
// mode refuses the call; warn mode continues (the parent emits its notice).
func (r *SubagentRunner) checkBudget(ctx context.Context) error {
	b := r.cfg.Budget
	exceeded, msg := CheckSpendBudget(ctx, r.cfg.Store, b, r.sessionID(), time.Now())
	if !exceeded {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(b.OnExceed), config.BudgetWarn) {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrBudgetExceeded, msg)
}

// runLoop is the child ReAct loop. It keeps the whole conversation in memory —
// no session rows — so the parent's store stays clean.
func (r *SubagentRunner) runLoop(ctx context.Context, task tools.DelegateTaskInput, workDir string, registry *tools.Registry, steer func() []string) (string, int, error) {
	systemPrompt, err := r.childSystemPrompt(workDir)
	if err != nil {
		return "", 0, err
	}
	toolDefs := sortedToolDefs(registry)

	messages := make([]llm.Message, 0, 8)
	messages = append(messages, llm.Message{Role: llm.RoleUser, Content: buildChildBrief(task, workDir)})

	var finalText strings.Builder
	iterations := 0
	guard := newTurnGuardrails(guardrailLimitsFrom(r.cfg.Guardrails))
	var guardrailNotes []string
	windDownSent := false
	for iterations < r.cfg.MaxIterations {
		if err := ctx.Err(); err != nil {
			return finalText.String(), iterations, err
		}
		iterations++
		if !windDownSent && r.cfg.MaxIterations-iterations <= guardrailWindDownRounds {
			windDownSent = true
			guardrailNotes = append(guardrailNotes, fmt.Sprintf(
				"iteration budget: only %d model calls remain; stop exploring and converge on the final answer (or state [partial] for what remains unfinished)",
				r.cfg.MaxIterations-iterations))
		}

		// Parent guidance sent while the child was working lands before this
		// model call, so it can redirect the rest of the task.
		if steer != nil {
			for _, text := range steer() {
				messages = append(messages, llm.Message{
					Role:    llm.RoleUser,
					Content: subagentSteerPrefix + text,
				})
			}
		}
		if len(guardrailNotes) > 0 {
			messages = append(messages, llm.Message{
				Role:    llm.RoleUser,
				Content: guardrailGuidancePrefix + strings.Join(guardrailNotes, "\n- "),
			})
			guardrailNotes = nil
		}

		// Delegated work spends the same money as the parent turn: apply the
		// budget gate before every child completion. Warn mode continues; the
		// parent loop emits its own single notice.
		if err := r.checkBudget(ctx); err != nil {
			return finalText.String(), iterations, err
		}

		resp, err := llm.Collect(ctx, r.cfg.Provider, llm.ChatRequest{
			Model:        r.cfg.Model,
			SystemPrompt: systemPrompt,
			Messages:     messages,
			Tools:        toolDefs,
			MaxTokens:    r.cfg.MaxTokens,
			IdleTimeout:  r.cfg.IdleTimeout,
		}, nil)
		if err != nil {
			return finalText.String(), iterations, err
		}
		if r.cfg.OnUsage != nil {
			sessionID := ""
			if r.cfg.SessionID != nil {
				sessionID = r.cfg.SessionID()
			}
			r.cfg.OnUsage(sessionID, r.cfg.Provider.Name(), r.cfg.Model, resp.Usage)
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

		guardCalls := guardrailCallsFor(registry, resp.ToolCalls)
		blockedIdx := guard.blockedCalls(guardCalls)
		blocked := make([]bool, len(resp.ToolCalls))
		outs := make([]toolOutcome, len(resp.ToolCalls))
		for i, call := range resp.ToolCalls {
			if reason, ok := blockedIdx[i]; ok {
				blocked[i] = true
				outs[i] = toolOutcome{text: "blocked by guardrail: " + reason, err: errors.New(reason)}
			} else {
				content := r.invokeChildTool(ctx, registry, call)
				outs[i] = childToolOutcome(content)
			}
			messages = append(messages, llm.Message{
				Role:       llm.RoleTool,
				Content:    outs[i].text,
				ToolCallID: call.ID,
				ToolName:   call.Name,
			})
			if err := ctx.Err(); err != nil {
				return capString(strings.TrimSpace(finalText.String()), subagentOutputCap), iterations, err
			}
		}
		notes, halt := guard.observe(guardCalls, outs, blocked)
		guardrailNotes = append(guardrailNotes, notes...)
		if halt != "" {
			return capString(strings.TrimSpace(finalText.String()), subagentOutputCap), iterations,
				fmt.Errorf("subagent guardrail halt: %s", halt)
		}
	}

	// The child exhausted its budget: spend one no-tools call on a wrap-up so
	// the parent gets a marked partial result instead of only an error (P2-23).
	if ctx.Err() == nil {
		if text, serr := r.iterationLimitSummary(ctx, systemPrompt, messages); serr == nil {
			return capString(text, subagentOutputCap), iterations,
				fmt.Errorf("subagent reached max iterations (%d); returning a partial summary", r.cfg.MaxIterations)
		}
	}
	return capString(strings.TrimSpace(finalText.String()), subagentOutputCap), iterations,
		fmt.Errorf("subagent reached max iterations (%d) without finishing", r.cfg.MaxIterations)
}

// childToolOutcome classifies a child tool result for the guardrail
// controller: invokeChildTool renders failures as "error: ..." text (or an
// appended "error:" line), and terminal-style non-zero exits are caught by the
// shared status-line check.
func childToolOutcome(content string) toolOutcome {
	out := toolOutcome{text: content}
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "error:") || strings.Contains(content, "\nerror: ") {
		out.err = errors.New("child tool reported an error")
	}
	return out
}

// iterationLimitSummary asks the child model for the no-tools wrap-up that
// closes an exhausted run.
func (r *SubagentRunner) iterationLimitSummary(ctx context.Context, systemPrompt string, messages []llm.Message) (string, error) {
	reqMessages := make([]llm.Message, 0, len(messages)+1)
	reqMessages = append(reqMessages, messages...)
	reqMessages = append(reqMessages, llm.Message{Role: llm.RoleUser, Content: iterationLimitSummaryInstruction})
	resp, err := llm.Collect(ctx, r.cfg.Provider, llm.ChatRequest{
		Model:        r.cfg.Model,
		SystemPrompt: systemPrompt,
		Messages:     reqMessages,
		MaxTokens:    r.cfg.MaxTokens,
		IdleTimeout:  r.cfg.IdleTimeout,
		CacheTTL:     "off", // one-shot wrap-up
	}, nil)
	if err != nil {
		return "", err
	}
	if r.cfg.OnUsage != nil {
		sessionID := ""
		if r.cfg.SessionID != nil {
			sessionID = r.cfg.SessionID()
		}
		r.cfg.OnUsage(sessionID, r.cfg.Provider.Name(), r.cfg.Model, resp.Usage)
	}
	text := strings.TrimSpace(resp.Content)
	if text == "" {
		return "", errors.New("iteration limit summary returned no text")
	}
	return text, nil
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
	if r.cfg.Hooks != nil {
		if err := r.cfg.Hooks.ToolBefore(ctx, hooks.Event{
			SessionID: r.sessionID(),
			Tool:      call.Name,
			Arguments: args,
		}); err != nil {
			return "error: " + err.Error()
		}
	}

	type result struct {
		text string
		err  error
	}
	callCtx := tools.WithToolCallID(ctx, call.ID)
	start := time.Now()
	done := make(chan result, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- result{err: fmt.Errorf("panicked: %v", p)}
			}
		}()
		text, err := t.Execute(callCtx, args)
		text = redact.Redact(text)
		if r.cfg.Hooks != nil {
			// Observation only: a failing after-hook never changes the result.
			_ = r.cfg.Hooks.ToolAfter(ctx, hooks.Event{
				SessionID:  r.sessionID(),
				Tool:       call.Name,
				Arguments:  args,
				Result:     hooks.Truncate(text),
				Error:      errorText(err),
				DurationMS: time.Since(start).Milliseconds(),
			})
		}
		done <- result{text: text, err: err}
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
