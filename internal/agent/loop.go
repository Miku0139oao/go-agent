package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go-agent/internal/config"
	"go-agent/internal/llm"
	"go-agent/internal/memory"
	"go-agent/internal/skills"
	"go-agent/internal/store"
	"go-agent/internal/tools"
)

// Defaults used when RunnerConfig leaves a field unset.
const (
	defaultMaxIterations = 25
	defaultContextWindow = 128000
	defaultCompressAt    = 0.75
	// maxTitleRunes bounds the auto-generated session title.
	maxTitleRunes = 60
	// summarizeToolOutputCap bounds tool output stored in the transcript.
	summarizeToolOutputCap = 60 * 1024
)

// memoryNudge is appended to the in-flight user message — never to stored
// history or the frozen system prompt — to prompt durable learning.
const memoryNudge = "\n\n[System note: if you learned durable user preferences, environment quirks, or reusable procedures, consider saving them via memory or skill_manage.]"

// RunnerConfig configures a SessionRunner.
type RunnerConfig struct {
	Config          *config.Config
	Paths           config.Paths
	Store           *store.Store
	Memory          *memory.Store
	SkillsLoader    *skills.Loader
	SkillsManager   *skills.Manager
	Provider        llm.Provider
	SummaryProvider llm.Provider
	Registry        *tools.Registry
	WorkingDir      string
	Source          string
	ExternalChatID  string

	// Guard optionally gates terminal commands.
	Guard *tools.CommandGuard
	// ProcessManager optionally enables background process management.
	ProcessManager *tools.ProcessManager

	// NudgeTurns overrides config.Memory.NudgeTurns when > 0.
	NudgeTurns int
	// Now overrides the clock (tests).
	Now func() time.Time
}

// SessionRunner drives one conversation: it owns the persisted session, the
// frozen system prompt, the frozen tool definitions and the ReAct loop.
//
// A SessionRunner is safe for concurrent use; turns and compression are
// serialized by an internal mutex so a session's history is never mutated by
// two goroutines at once.
type SessionRunner struct {
	mu  sync.Mutex
	cfg RunnerConfig

	session      *store.Session
	systemPrompt string
	frozenTools  []llm.ToolDef
	registry     *tools.Registry

	provider      llm.Provider
	providerName  string
	modelName     string
	maxIterations int

	// nudge bookkeeping
	turnsSinceNudge   int
	nudgeTurns        int
	lastTurnUsedTools bool

	// lastPromptTokens is the provider-reported prompt size of the most recent
	// call, used alongside EstimateTokens to trigger compression.
	lastPromptTokens int
}

// NewSessionRunner creates a runner for a new session, or resumes the session
// identified by resumeSessionID. The system prompt and tool definitions are
// snapshotted here and never change for the runner's lifetime.
func NewSessionRunner(ctx context.Context, cfg RunnerConfig, resumeSessionID string) (*SessionRunner, error) {
	if cfg.Store == nil {
		return nil, errors.New("agent: runner requires a store")
	}
	if cfg.Provider == nil {
		return nil, errors.New("agent: runner requires a provider")
	}
	if strings.TrimSpace(cfg.Provider.Name()) == "" {
		return nil, errors.New("agent: provider has no name")
	}
	if cfg.Config == nil {
		cfg.Config = config.DefaultConfig()
	}

	r := &SessionRunner{cfg: cfg}
	r.provider = cfg.Provider
	r.providerName = cfg.Provider.Name()
	r.modelName = strings.TrimSpace(cfg.Config.Model)
	if r.modelName == "" {
		r.modelName = config.DefaultModel
	}
	r.maxIterations = cfg.Config.MaxIterations
	if r.maxIterations <= 0 {
		r.maxIterations = defaultMaxIterations
	}
	r.nudgeTurns = cfg.NudgeTurns
	if r.nudgeTurns <= 0 {
		r.nudgeTurns = cfg.Config.Memory.NudgeTurns
	}

	if strings.TrimSpace(resumeSessionID) != "" {
		sess, err := cfg.Store.GetSession(ctx, resumeSessionID)
		if err != nil {
			return nil, fmt.Errorf("agent: resume session %s: %w", resumeSessionID, err)
		}
		r.session = sess
		r.providerName = firstNonEmpty(sess.Provider, r.providerName)
		r.modelName = firstNonEmpty(sess.Model, r.modelName)
	} else {
		sess := &store.Session{
			Source:         firstNonEmpty(cfg.Source, "cli"),
			ExternalChatID: cfg.ExternalChatID,
			Provider:       r.providerName,
			Model:          r.modelName,
			WorkingDir:     cfg.WorkingDir,
		}
		if err := cfg.Store.CreateSession(ctx, sess); err != nil {
			return nil, fmt.Errorf("agent: create session: %w", err)
		}
		r.session = sess
	}

	prompt, err := BuildSystemPrompt(PromptInputs{
		SoulPath:   cfg.Paths.SoulFile,
		WorkingDir: cfg.WorkingDir,
		Memory:     cfg.Memory,
		Skills:     cfg.SkillsLoader,
		Now:        cfg.Now,
	})
	if err != nil {
		return nil, err
	}
	r.systemPrompt = prompt

	// With no explicit registry, wire the standard set for this session.
	registry := cfg.Registry
	if registry == nil {
		registry = BuildStandardRegistry(StandardRegistryOpts{
			WorkDir:          cfg.WorkingDir,
			Guard:            cfg.Guard,
			ProcessManager:   cfg.ProcessManager,
			Memory:           cfg.Memory,
			SkillsLoader:     cfg.SkillsLoader,
			SkillsManager:    cfg.SkillsManager,
			Store:            cfg.Store,
			ExcludeSessionID: func() string { return r.session.ID },
			EnableWeb:        true,
			MaxConcurrent:    cfg.Config.Subagent.MaxConcurrent,
		})
		r.registry = registry
		if cfg.Config.Subagent.MaxDepth > 0 {
			sub := NewSubagentRunner(SubagentConfig{
				Provider:         cfg.Provider,
				Model:            r.modelName,
				MaxTokens:        cfg.Config.MaxTokens,
				MaxConcurrent:    cfg.Config.Subagent.MaxConcurrent,
				MaxDepth:         cfg.Config.Subagent.MaxDepth,
				MaxIterations:    cfg.Config.Subagent.MaxIterations,
				BaseSystemPrompt: prompt,
				BaseRegistry:     registry,
				DefaultWorkDir:   cfg.WorkingDir,
			}, 0)
			registry.Register(tools.NewDelegateTool(sub.RunTasks, cfg.Config.Subagent.MaxConcurrent))
		}
	}
	r.registry = registry
	r.frozenTools = sortedToolDefs(registry)

	return r, nil
}

// SessionID returns the session identifier.
func (r *SessionRunner) SessionID() string {
	if r.session == nil {
		return ""
	}
	return r.session.ID
}

// Session returns the current session metadata.
func (r *SessionRunner) Session() *store.Session { return r.session }

// SystemPrompt returns the frozen system prompt.
func (r *SessionRunner) SystemPrompt() string { return r.systemPrompt }

// FrozenTools returns the frozen tool definitions. The returned slice must not
// be modified.
func (r *SessionRunner) FrozenTools() []llm.ToolDef { return r.frozenTools }

// Registry returns the tool registry backing this runner.
func (r *SessionRunner) Registry() *tools.Registry { return r.registry }

// ProviderName returns the active provider name.
func (r *SessionRunner) ProviderName() string { return r.providerName }

// ModelName returns the active model name.
func (r *SessionRunner) ModelName() string { return r.modelName }

// SetModel switches the provider/model used for subsequent calls. The frozen
// system prompt and tool definitions are unchanged, so only the cache key
// moves — callers should only switch when the user asked for it.
func (r *SessionRunner) SetModel(ctx context.Context, providerName, modelName string, newProvider llm.Provider) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if newProvider == nil {
		return errors.New("agent: SetModel: nil provider")
	}
	name := strings.TrimSpace(providerName)
	if name == "" {
		name = newProvider.Name()
	}
	model := strings.TrimSpace(modelName)
	if model == "" {
		return errors.New("agent: SetModel: model name is required")
	}
	if err := r.cfg.Store.UpdateSession(ctx, r.session.ID, "", name, model); err != nil {
		return fmt.Errorf("agent: SetModel: %w", err)
	}
	r.provider = newProvider
	r.providerName = name
	r.modelName = model
	r.session.Provider = name
	r.session.Model = model
	return nil
}

// Stats reports the session's current counters.
func (r *SessionRunner) Stats(ctx context.Context) (SessionStats, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	sess, err := r.cfg.Store.GetSession(ctx, r.session.ID)
	if err != nil {
		return SessionStats{}, fmt.Errorf("agent: stats: %w", err)
	}
	msgs, err := r.cfg.Store.GetActiveMessages(ctx, r.session.ID)
	if err != nil {
		return SessionStats{}, fmt.Errorf("agent: stats: %w", err)
	}
	stats := SessionStats{
		SessionID:       sess.ID,
		Source:          sess.Source,
		Provider:        r.providerName,
		Model:           r.modelName,
		ActiveMessages:  len(msgs),
		InputTokens:     sess.InputTokens,
		OutputTokens:    sess.OutputTokens,
		CacheReadTokens: sess.CacheReadTokens,
	}
	if denom := sess.InputTokens + sess.CacheReadTokens; denom > 0 {
		stats.CacheHitRate = float64(sess.CacheReadTokens) / float64(denom)
	}
	return stats, nil
}

// RunTurn runs one user turn to completion.
func (r *SessionRunner) RunTurn(ctx context.Context, userMessage string, sink EventSink) (*TurnResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runTurn(ctx, userMessage, sink)
}

func (r *SessionRunner) runTurn(ctx context.Context, userMessage string, sink EventSink) (*TurnResult, error) {
	if strings.TrimSpace(userMessage) == "" {
		return nil, errors.New("agent: empty user message")
	}

	// Title from the first user message.
	if strings.TrimSpace(r.session.Title) == "" {
		title := makeTitle(userMessage)
		if err := r.cfg.Store.UpdateSession(ctx, r.session.ID, title, "", ""); err == nil {
			r.session.Title = title
		}
	}

	// Decide whether this turn carries the memory nudge. The nudge rides on the
	// in-flight copy of the user message, only once enough tool-using turns have
	// passed since the last one.
	nudge := r.nudgeTurns > 0 && r.turnsSinceNudge >= r.nudgeTurns && r.lastTurnUsedTools
	if nudge {
		r.turnsSinceNudge = 0
	}

	// Persist the user message unchanged; the nudge only affects the wire copy.
	userMsg := &store.Message{SessionID: r.session.ID, Role: "user", Content: userMessage}
	if err := r.cfg.Store.AppendMessage(ctx, userMsg); err != nil {
		return nil, fmt.Errorf("agent: persist user message: %w", err)
	}

	result := &TurnResult{}

	// Auto-compression before the first model call.
	if err := r.maybeCompress(ctx, sink, result); err != nil {
		return nil, err
	}

	usedTools := false
	for iter := 0; iter < r.maxIterations; iter++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		msgs, err := r.wireMessages(ctx, nudge)
		if err != nil {
			return nil, err
		}

		resp, err := r.callModel(ctx, msgs, sink, result)
		if err != nil {
			emit(sink, Event{Type: EventError, Err: err})
			return result, err
		}
		nudge = false // the nudge applies to exactly one request

		result.FinalText = resp.Content
		result.Thinking += resp.Thinking
		result.Iterations++

		callsJSON, err := marshalToolCalls(resp.ToolCalls)
		if err != nil {
			return nil, fmt.Errorf("agent: encode tool calls: %w", err)
		}
		assistant := &store.Message{
			SessionID:     r.session.ID,
			Role:          "assistant",
			Content:       resp.Content,
			ToolCallsJSON: callsJSON,
		}
		if err := r.cfg.Store.AppendMessage(ctx, assistant); err != nil {
			return nil, fmt.Errorf("agent: persist assistant message: %w", err)
		}

		if len(resp.ToolCalls) == 0 {
			r.finishTurn(usedTools)
			emit(sink, Event{Type: EventDone, Text: resp.Content})
			return result, nil
		}
		usedTools = true
		outs := r.executeToolCalls(ctx, resp.ToolCalls, sink)
		result.ToolCallsExecuted += len(outs)

		for i, out := range outs {
			tc := resp.ToolCalls[i]
			content := out.text
			if out.err != nil && content == "" {
				content = "error: " + out.err.Error()
			}
			msg := &store.Message{
				SessionID:  r.session.ID,
				Role:       "tool",
				Content:    content,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
			}
			if err := r.cfg.Store.AppendMessage(ctx, msg); err != nil {
				return nil, fmt.Errorf("agent: persist tool result: %w", err)
			}
		}

		// Re-check compression between iterations: tool output can be large.
		if err := r.maybeCompress(ctx, sink, result); err != nil {
			return nil, err
		}
	}

	r.finishTurn(usedTools)
	err := fmt.Errorf("agent: reached max iterations (%d) without a final answer", r.maxIterations)
	emit(sink, Event{Type: EventError, Err: err})
	return result, err
}

// finishTurn advances the nudge bookkeeping after a turn.
//
// turnsSinceNudge counts tool-using turns since the last nudge (a pure chat turn
// teaches nothing durable worth saving), and lastTurnUsedTools records whether
// the most recent turn used tools. Together they gate the next turn's nudge.
func (r *SessionRunner) finishTurn(usedTools bool) {
	if r.nudgeTurns <= 0 {
		return
	}
	r.lastTurnUsedTools = usedTools
	if usedTools {
		r.turnsSinceNudge++
	}
}

// callModel streams one completion and records usage.
func (r *SessionRunner) callModel(ctx context.Context, msgs []llm.Message, sink EventSink, result *TurnResult) (*llm.CompletionResponse, error) {
	req := llm.ChatRequest{
		Model:        r.modelName,
		SystemPrompt: r.systemPrompt,
		Messages:     msgs,
		Tools:        r.frozenTools,
		MaxTokens:    r.cfg.Config.MaxTokens,
	}
	resp, err := llm.Collect(ctx, r.provider, req, func(ev llm.StreamEvent) {
		switch ev.Type {
		case llm.EventTextDelta:
			emit(sink, Event{Type: EventTextDelta, Text: ev.Text})
		case llm.EventThinkingDelta:
			emit(sink, Event{Type: EventThinkingDelta, Text: ev.Text})
		}
	})
	if err != nil {
		return nil, err
	}

	result.Usage.InputTokens += resp.Usage.InputTokens
	result.Usage.OutputTokens += resp.Usage.OutputTokens
	result.Usage.CacheReadTokens += resp.Usage.CacheReadTokens
	result.Usage.CacheCreationTokens += resp.Usage.CacheCreationTokens

	usage := resp.Usage
	emit(sink, Event{Type: EventUsage, Usage: &usage})
	if err := r.cfg.Store.AddTokenUsage(ctx, r.session.ID,
		resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadTokens); err != nil {
		return nil, fmt.Errorf("agent: record usage: %w", err)
	}
	if n := resp.Usage.InputTokens + resp.Usage.CacheReadTokens; n > 0 {
		r.lastPromptTokens = n
	}
	return resp, nil
}

// wireMessages renders the stored active history for the provider. Summaries are
// sent as user messages prefixed with a marker, so providers that reject
// non-standard roles still accept the request.
func (r *SessionRunner) wireMessages(ctx context.Context, nudge bool) ([]llm.Message, error) {
	active, err := r.cfg.Store.GetActiveMessages(ctx, r.session.ID)
	if err != nil {
		return nil, fmt.Errorf("agent: load history: %w", err)
	}

	out := make([]llm.Message, 0, len(active))
	lastUser := -1
	for _, m := range active {
		switch m.Role {
		case "summary":
			out = append(out, llm.Message{
				Role:    llm.RoleUser,
				Content: "[Previous conversation summary]\n" + m.Content,
			})
		case "tool":
			out = append(out, llm.Message{
				Role:       llm.RoleTool,
				Content:    m.Content,
				ToolCallID: m.ToolCallID,
				ToolName:   m.ToolName,
			})
		case "assistant":
			var calls []llm.ToolCall
			if strings.TrimSpace(m.ToolCallsJSON) != "" {
				if err := json.Unmarshal([]byte(m.ToolCallsJSON), &calls); err != nil {
					return nil, fmt.Errorf("agent: decode stored tool calls: %w", err)
				}
			}
			out = append(out, llm.Message{
				Role:      llm.RoleAssistant,
				Content:   m.Content,
				ToolCalls: calls,
			})
		default:
			lastUser = len(out)
			out = append(out, llm.Message{Role: llm.RoleUser, Content: m.Content})
		}
	}

	if nudge && lastUser >= 0 {
		wire := make([]llm.Message, len(out))
		copy(wire, out)
		wire[lastUser].Content += memoryNudge
		return wire, nil
	}
	return out, nil
}

// executeToolCalls runs a batch of tool calls. Consecutive read-only tools run
// concurrently; mutating tools run sequentially. Results are returned in
// tool-call order regardless of completion order.
func (r *SessionRunner) executeToolCalls(ctx context.Context, calls []llm.ToolCall, sink EventSink) []toolOutcome {
	outs := make([]toolOutcome, len(calls))
	for start := 0; start < len(calls); {
		t, ok := r.registry.Get(calls[start].Name)
		if ok && tools.IsReadOnly(t) {
			end := start
			for end < len(calls) {
				next, okNext := r.registry.Get(calls[end].Name)
				if !okNext || !tools.IsReadOnly(next) {
					break
				}
				end++
			}
			r.runConcurrent(ctx, calls[start:end], outs[start:end], sink)
			start = end
			continue
		}
		r.runSequential(ctx, calls[start], &outs[start], sink)
		start++
	}
	return outs
}

type toolOutcome struct {
	text     string
	err      error
	duration time.Duration
}

func (r *SessionRunner) runSequential(ctx context.Context, call llm.ToolCall, out *toolOutcome, sink EventSink) {
	start := time.Now()
	emit(sink, Event{
		Type:       EventToolStart,
		ToolCallID: call.ID,
		ToolName:   call.Name,
		ToolArgs:   summarizeToolArgs(call.Arguments),
	})

	text, err := r.invokeTool(ctx, call)
	out.text, out.err, out.duration = text, err, time.Since(start)

	emit(sink, Event{
		Type:         EventToolEnd,
		ToolCallID:   call.ID,
		ToolName:     call.Name,
		ToolArgs:     summarizeToolArgs(call.Arguments),
		ToolOutput:   text,
		ToolErr:      err,
		ToolDuration: out.duration,
	})
}

func (r *SessionRunner) runConcurrent(ctx context.Context, calls []llm.ToolCall, outs []toolOutcome, sink EventSink) {
	var wg sync.WaitGroup
	// A local sink keeps concurrent tool events from interleaving mid-line;
	// each event is delivered under a mutex.
	var sinkMu sync.Mutex
	safeSink := func(ev Event) {
		sinkMu.Lock()
		defer sinkMu.Unlock()
		emit(sink, ev)
	}
	for i := range calls {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r.runSequential(ctx, calls[i], &outs[i], safeSink)
		}(i)
	}
	wg.Wait()
}

// invokeTool executes one tool call, surfacing panics and timeouts as errors.
func (r *SessionRunner) invokeTool(ctx context.Context, call llm.ToolCall) (string, error) {
	t, ok := r.registry.Get(call.Name)
	if !ok {
		return "", fmt.Errorf("unknown tool %q", call.Name)
	}
	args := json.RawMessage(call.Arguments)
	if strings.TrimSpace(call.Arguments) == "" {
		args = json.RawMessage("{}")
	}
	if !json.Valid(args) {
		return "", fmt.Errorf("tool %q arguments are not valid JSON", call.Name)
	}

	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- result{err: fmt.Errorf("tool %q panicked: %v", call.Name, p)}
			}
		}()
		text, err := t.Execute(ctx, args)
		if len(text) > summarizeToolOutputCap {
			text = text[:summarizeToolOutputCap] + "\n…[tool output truncated]"
		}
		done <- result{text: text, err: err}
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-done:
		return res.text, res.err
	}
}

// maybeCompress runs a compression pass when the estimated prompt size exceeds
// the configured threshold.
func (r *SessionRunner) maybeCompress(ctx context.Context, sink EventSink, result *TurnResult) error {
	cfg := r.cfg.Config
	window := cfg.ContextWindow
	if window <= 0 {
		window = defaultContextWindow
	}
	threshold := cfg.CompressThreshold
	if threshold <= 0 {
		threshold = defaultCompressAt
	}
	limit := float64(window) * threshold

	msgs, err := r.cfg.Store.GetActiveMessages(ctx, r.session.ID)
	if err != nil {
		return fmt.Errorf("agent: compress check: %w", err)
	}
	if len(msgs) < DefaultHeadKeep+DefaultTailKeep+2 {
		return nil
	}

	wire, err := r.wireMessages(ctx, false)
	if err != nil {
		return err
	}
	estimated := EstimateTokens(r.systemPrompt, r.frozenTools, wire)
	// Trigger when either our heuristic or the provider's last reported prompt
	// size crosses the threshold.
	if float64(estimated) < limit && float64(r.lastPromptTokens) < limit {
		return nil
	}

	res, err := r.compress(ctx, sink)
	if err != nil {
		// A compression failure must not sink the turn; the model can usually
		// still answer from the current window.
		emit(sink, Event{Type: EventNotice, Text: "context compression skipped: " + err.Error()})
		return nil
	}
	if res != nil && res.CompressedCount > 0 {
		result.Compressed = true
	}
	return nil
}

// Compress forces a compression pass on the session.
func (r *SessionRunner) Compress(ctx context.Context, sink EventSink) (*CompressionResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.compress(ctx, sink)
}

func (r *SessionRunner) compress(ctx context.Context, sink EventSink) (*CompressionResult, error) {
	provider := r.cfg.SummaryProvider
	if provider == nil {
		provider = r.provider
	}
	model := r.modelName
	if strings.TrimSpace(r.cfg.Config.SummaryModel) != "" {
		model = r.cfg.Config.SummaryModel
	}

	res, err := CompressSession(ctx, r.cfg.Store, provider, model, r.session.ID, CompressionConfig{
		HeadKeep: DefaultHeadKeep,
		TailKeep: DefaultTailKeep,
	})
	if err != nil {
		return nil, err
	}
	if res.CompressedCount > 0 {
		emit(sink, Event{
			Type: EventCompressed,
			Text: fmt.Sprintf("compressed %d messages into a summary (%d kept)", res.CompressedCount, res.KeptCount),
		})
		usage := res.Usage
		emit(sink, Event{Type: EventUsage, Usage: &usage})
	}
	return res, nil
}

// makeTitle derives a session title from the first user message.
func makeTitle(msg string) string {
	title := strings.Join(strings.Fields(msg), " ")
	if utf8.RuneCountInString(title) > maxTitleRunes {
		title = string([]rune(title)[:maxTitleRunes-1]) + "…"
	}
	return title
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
