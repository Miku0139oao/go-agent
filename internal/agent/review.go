package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Background review defaults.
const (
	// backgroundReviewMaxIterations bounds the reviewer's tool loop.
	backgroundReviewMaxIterations = 4
	// backgroundReviewMaxTokens caps each reviewer completion.
	backgroundReviewMaxTokens = 2048
	// backgroundReviewTimeout bounds a whole review pass.
	backgroundReviewTimeout = 2 * time.Minute
	// backgroundReviewSnippetCap bounds the transcript excerpt handed to the
	// reviewer.
	backgroundReviewSnippetCap = 8 * 1024
	// backgroundReviewToolCap bounds each tool result the reviewer reads.
	backgroundReviewToolCap = 16 * 1024
)

// backgroundReviewPrompt is the reviewer's frozen system prompt. The reviewer
// is deliberately restricted to learning tools: it must never run commands,
// edit files or delegate work.
const backgroundReviewPrompt = `You are a background learning reviewer. A turn just finished; decide whether it produced durable, reusable knowledge.

Save something only when it is durable and would change future behavior:
- a stable user preference or fact about the user (use memory target "user"),
- an environment quirk, project convention or reusable procedure (use memory target "memory", or skill_manage for a multi-step procedure worth repeating).

Never store transient task state, file contents, command output, secrets or credentials.
Read existing memory and skills before adding so you do not duplicate entries.
You have only these tools: memory, skills_list, skill_view, skill_manage. You cannot run commands or edit files.
Memory additions apply immediately; replacing or removing a memory entry is only staged as a proposal for the user to approve.
You cannot delete or install skills. Before patching SKILL.md or overwriting an existing support file, load it with skill_view first; the write is refused otherwise.
Never modify a skill locked by the user, and never delete a pinned skill; the tools refuse those changes.
If nothing durable was learned, reply with exactly NOOP and make no tool calls.
Otherwise make the tool calls and finish with a one-line summary of what you saved.`

// BackgroundReviewerConfig configures a BackgroundReviewer.
type BackgroundReviewerConfig struct {
	// Provider runs the review; SummaryProvider, when set, is preferred.
	Provider        llm.Provider
	SummaryProvider llm.Provider
	// Model is the model identifier for reviewer calls.
	Model string
	// PromptCacheKey, when set, is carried on reviewer requests.
	PromptCacheKey string
	// IdleTimeout, when positive, aborts a reviewer completion that produces
	// no stream event for that long.
	IdleTimeout time.Duration
	// MaxTokens caps each reviewer completion (default 2048).
	MaxTokens int
	// Learning targets. At least one must be configured. Memory may be a staged
	// writer (memory.write_approval); SkillsManager may be a staging manager.
	Memory        tools.MemoryStore
	SkillsLoader  *skills.Loader
	SkillsManager *skills.Manager
	// SkillProtection reports the user's pin/lock state so the reviewer cannot
	// patch a locked skill or delete a pinned one. A lookup error fails closed.
	SkillProtection func(ctx context.Context, name string) (pinned, locked bool, err error)
	// BeforeCall, when set, can veto a review completion (budget guard).
	BeforeCall func(context.Context) error
	// OnUsage, when set, receives the usage of every review completion.
	OnUsage func(provider, model string, usage llm.Usage)
}

// BackgroundReviewer runs an isolated post-turn learning review in a
// background goroutine. At most one review runs at a time; triggers while busy
// are skipped. Its tool registry is frozen at construction and contains only
// the learning tools, so a review can never run commands or mutate the
// workspace.
type BackgroundReviewer struct {
	provider       llm.Provider
	model          string
	promptCacheKey string
	maxTokens      int
	maxIterations  int
	idleTimeout    time.Duration

	registry *tools.Registry
	toolDefs []llm.ToolDef
	// reads tracks skill files loaded this review pass for read-before-write.
	reads *tools.SkillReadTracker

	baseCtx    context.Context
	baseCancel context.CancelFunc

	beforeCall func(context.Context) error
	onUsage    func(provider, model string, usage llm.Usage)

	mu     sync.Mutex
	busy   bool
	closed bool
	// pending holds one flush snippet queued while a review is running. The
	// newest flush wins; it runs as soon as the active pass finishes.
	pending string
	wg      sync.WaitGroup
}

// NewBackgroundReviewer creates a reviewer. It returns nil when no provider or
// no learning tool (memory or skill management) is configured, in which case
// review passes are simply disabled.
func NewBackgroundReviewer(cfg BackgroundReviewerConfig) *BackgroundReviewer {
	provider := cfg.Provider
	if cfg.SummaryProvider != nil {
		provider = cfg.SummaryProvider
	}
	if provider == nil {
		return nil
	}

	registry := tools.NewRegistry()
	// Memory: a raw store is wrapped so that the unattended reviewer can add
	// entries directly but replacing or removing one is only a staged proposal.
	// A staged writer configured by memory.write_approval is already safe.
	reviewMemory := cfg.Memory
	if store, ok := reviewMemory.(*memory.Store); ok && store != nil {
		reviewMemory = memory.NewReviewWriter(store)
	}
	if reviewMemory != nil {
		registry.Register(tools.NewMemoryTool(reviewMemory))
	}
	var reads *tools.SkillReadTracker
	if cfg.SkillsManager != nil {
		reads = tools.NewSkillReadTracker()
	}
	if cfg.SkillsLoader != nil {
		registry.Register(tools.NewSkillsListTool(cfg.SkillsLoader))
		view := tools.NewSkillViewTool(cfg.SkillsLoader)
		if reads != nil {
			view.SetReadTracker(reads)
		}
		registry.Register(view)
	}
	if cfg.SkillsManager != nil {
		manage := tools.NewSkillManageTool(cfg.SkillsManager)
		// Unattended: no deletes or installs, and patch/write_file require the
		// target to have been loaded with skill_view in the same review pass.
		manage.SetUnattended(reads)
		manage.Protection = cfg.SkillProtection
		registry.Register(manage)
	}
	if registry.Len() == 0 {
		return nil
	}

	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = backgroundReviewMaxTokens
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &BackgroundReviewer{
		provider:       provider,
		model:          strings.TrimSpace(cfg.Model),
		promptCacheKey: cfg.PromptCacheKey,
		maxTokens:      maxTokens,
		maxIterations:  backgroundReviewMaxIterations,
		idleTimeout:    cfg.IdleTimeout,
		registry:       registry,
		toolDefs:       sortedToolDefs(registry),
		reads:          reads,
		baseCtx:        baseCtx,
		baseCancel:     baseCancel,
		beforeCall:     cfg.BeforeCall,
		onUsage:        cfg.OnUsage,
	}
}

// Tools returns the frozen reviewer tool definitions. The returned slice must
// not be modified.
func (r *BackgroundReviewer) Tools() []llm.ToolDef {
	if r == nil {
		return nil
	}
	return r.toolDefs
}

// Schedule starts a review of snippet unless one is already running. It never
// blocks the caller. The review is detached from ctx's cancellation (a
// finished turn's ctx is usually cancelled immediately) but keeps ctx values
// and has its own timeout.
func (r *BackgroundReviewer) Schedule(ctx context.Context, snippet string) {
	if r == nil || strings.TrimSpace(snippet) == "" {
		return
	}
	r.mu.Lock()
	if r.busy || r.closed {
		r.mu.Unlock()
		return
	}
	r.busy = true
	r.mu.Unlock()
	r.start(snippet)
}

// ScheduleFlush queues a pre-compression memory flush. Unlike Schedule, a
// trigger that arrives while a review is already running is kept (one slot,
// latest wins) and reviewed as soon as the active pass finishes, so durable
// facts in a history span about to be summarized are still extracted.
func (r *BackgroundReviewer) ScheduleFlush(snippet string) {
	if r == nil || strings.TrimSpace(snippet) == "" {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if r.busy {
		r.pending = snippet
		r.mu.Unlock()
		return
	}
	r.busy = true
	r.mu.Unlock()
	r.start(snippet)
}

// start runs review passes back to back until no flush is pending, then
// clears busy. Callers must have set busy under the mutex.
func (r *BackgroundReviewer) start(snippet string) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for {
			parent := r.baseCtx
			if parent == nil {
				parent = context.Background()
			}
			runCtx, cancel := context.WithTimeout(parent, backgroundReviewTimeout)
			r.review(runCtx, snippet)
			cancel()

			r.mu.Lock()
			next := r.pending
			r.pending = ""
			if next == "" || r.closed {
				r.busy = false
				r.mu.Unlock()
				return
			}
			snippet = next
			r.mu.Unlock()
		}
	}()
}

// Close rejects new review passes and cancels any in-flight review.
func (r *BackgroundReviewer) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	cancel := r.baseCancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Shutdown cancels any in-flight review and waits until it finishes or ctx expires.
func (r *BackgroundReviewer) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.Close()
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Wait blocks until every scheduled review has finished. It is safe to call
// concurrently and is a no-op on a nil reviewer.
func (r *BackgroundReviewer) Wait() {
	if r == nil {
		return
	}
	r.wg.Wait()
}

// review is the isolated ReAct loop. It stops at the first response without
// tool calls (the NOOP path) or after maxIterations.
func (r *BackgroundReviewer) review(ctx context.Context, snippet string) {
	// Read-before-write is scoped to one pass: a previous pass must not
	// authorize writing content it never loaded.
	r.reads.Reset()
	snippet = capString(snippet, backgroundReviewSnippetCap)
	messages := []llm.Message{{
		Role:    llm.RoleUser,
		Content: "Completed turn excerpt:\n\n" + snippet + "\n\nDecide whether to save durable knowledge, or reply NOOP.",
	}}

	for iter := 0; iter < r.maxIterations; iter++ {
		if ctx.Err() != nil {
			return
		}
		if r.beforeCall != nil {
			if err := r.beforeCall(ctx); err != nil {
				return
			}
		}
		resp, err := llm.Collect(ctx, r.provider, llm.ChatRequest{
			Model:          r.model,
			SystemPrompt:   backgroundReviewPrompt,
			Messages:       messages,
			Tools:          r.toolDefs,
			MaxTokens:      r.maxTokens,
			PromptCacheKey: r.promptCacheKey,
			IdleTimeout:    r.idleTimeout,
		}, nil)
		if err != nil {
			return
		}
		if r.onUsage != nil {
			r.onUsage(r.provider.Name(), r.model, resp.Usage)
		}
		if len(resp.ToolCalls) == 0 {
			return
		}
		messages = append(messages, llm.Message{
			Role:      llm.RoleAssistant,
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		for _, call := range resp.ToolCalls {
			messages = append(messages, llm.Message{
				Role:       llm.RoleTool,
				Content:    r.invoke(ctx, call),
				ToolCallID: call.ID,
				ToolName:   call.Name,
			})
		}
	}
}

// invoke runs one reviewer tool call defensively: unknown tools, bad JSON and
// panics become tool-result text instead of aborting the pass.
func (r *BackgroundReviewer) invoke(ctx context.Context, call llm.ToolCall) string {
	t, ok := r.registry.Get(call.Name)
	if !ok {
		return fmt.Sprintf("error: tool %q is not available to the background reviewer", call.Name)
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
	done := make(chan result, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- result{err: fmt.Errorf("panicked: %v", p)}
			}
		}()
		text, err := t.Execute(ctx, args)
		done <- result{text: text, err: err}
	}()

	var res result
	select {
	case <-ctx.Done():
		return "error: " + ctx.Err().Error()
	case res = <-done:
	}
	text := capString(res.text, backgroundReviewToolCap)
	if res.err != nil {
		if text == "" {
			return "error: " + res.err.Error()
		}
		return text + "\nerror: " + res.err.Error()
	}
	return text
}
