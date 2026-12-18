package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/hooks"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Defaults used when RunnerConfig leaves a field unset.
const (
	defaultMaxIterations = config.DefaultMaxIterations
	defaultCompressAt    = 0.65
	// maxTitleRunes bounds the auto-generated session title.
	maxTitleRunes = 60
	// maxIdleReconnects bounds silent reconnects after a stream idle timeout
	// that produced no visible output.
	maxIdleReconnects = 2
	// defaultStallRepeats is how many consecutive identical tool-call batches
	// count as a stall. A model that repeats the exact same calls with the same
	// arguments is looping, not making progress; aborting is cheaper than
	// running out the iteration budget.
	defaultStallRepeats = 5
	// defaultFailedStallRepeats aborts sooner when every call in the repeated
	// batch is failing: retrying a broken command three times teaches nothing.
	defaultFailedStallRepeats = 3
	// maxTruncatedToolRetries bounds re-requests when the provider cut the
	// stream off in the middle of a tool call. Partial calls are never
	// executed; the output budget is raised instead.
	maxTruncatedToolRetries = 2
	// maxContinuationRounds bounds continuation requests after a text answer
	// stopped at the output token limit.
	maxContinuationRounds = 3
	// maxOverflowCompressions bounds forced compressions per turn when the
	// provider rejects a request for exceeding the context window.
	maxOverflowCompressions = 3
	// outputTokenCeiling caps max_tokens escalation.
	outputTokenCeiling = 32768
)

// continuationInstruction asks the model to resume a cut-off text answer. It
// is sent as an ephemeral user turn (never persisted): only the combined
// answer is stored.
const continuationInstruction = "Your previous message was cut off by the output token limit. Continue it from exactly where it stopped. Do not repeat any text already written, do not restart the answer, and do not add any preamble."

// bumpMaxTokens returns the output budget for the next attempt: the current
// budget (or the configured default) doubled, capped at outputTokenCeiling.
func bumpMaxTokens(current, configured int) int {
	if current <= 0 {
		current = configured
	}
	if current <= 0 {
		current = config.DefaultMaxTokens
	}
	next := current * 2
	if next > outputTokenCeiling {
		next = outputTokenCeiling
	}
	if next < current {
		next = current
	}
	return next
}

// steerMessagePrefix marks a mid-turn steering message in the persisted
// transcript and on the wire. It is a standalone user message (never smeared
// onto a tool result) so assistant(tool_calls) → tool → user stays a legal
// sequence for every provider.
const steerMessagePrefix = "[Steering message — the user sent this mid-turn to redirect you. It takes precedence over earlier guidance for the rest of this turn.]\n"

// memoryNudge is appended to the in-flight user message — never to stored
// history or the frozen system prompt — to prompt durable learning.
const memoryNudge = "\n\n[System note: if you learned durable user preferences, environment quirks, or reusable procedures, consider saving them via memory or skill_manage.]"

// RunnerConfig configures a SessionRunner.
type RunnerConfig struct {
	Config        *config.Config
	Paths         config.Paths
	Store         *store.Store
	Memory        *memory.Store
	SkillsLoader  *skills.Loader
	SkillsManager *skills.Manager
	// ReviewMemory, when non-nil, backs the background reviewer's memory tool
	// instead of Memory (e.g. a staged writer under memory.write_approval).
	ReviewMemory tools.MemoryStore
	// ReviewSkillsManager, when non-nil, replaces SkillsManager for the
	// reviewer (e.g. a staging manager under skills.write_approval).
	ReviewSkillsManager *skills.Manager
	Provider            llm.Provider
	SummaryProvider     llm.Provider

	// Auxiliary role overrides. Nil/empty falls back to Provider/SummaryProvider
	// (compression) or Provider (title, review).
	CompressionProvider llm.Provider
	CompressionModel    string
	TitleProvider       llm.Provider
	TitleModel          string
	ReviewProvider      llm.Provider
	ReviewModel         string
	Registry            *tools.Registry
	WorkingDir          string
	Source              string
	ExternalChatID      string
	// DeferPersist mints the session id immediately but inserts the store row
	// only when the first turn runs. Clients that create sessions
	// speculatively (health probes, IDE tabs) avoid accumulating empty
	// session rows this way.
	DeferPersist bool
	// SoulOverride, when non-empty, replaces the profile soul prompt with a
	// minimal system prompt (soul + runtime context). Ephemeral admin turns
	// use it so they never inherit profile memory, skills or project files.
	SoulOverride string
	// DisableToolOutputSpill keeps oversized tool results in memory instead of
	// writing them under Paths.TmpDir. Ephemeral admin turns use it so untrusted
	// tool data (logs, IPs, feedback) never touches disk and the model sees the
	// whole bounded tool result without a read_file tool to fetch the rest.
	DisableToolOutputSpill bool
	// InlineToolOutputLimit bounds tool results when DisableToolOutputSpill is
	// set: results above this many bytes are shortened in memory to a
	// rune-safe head/tail digest with no file path and no read_file hint.
	// Zero keeps them whole (ephemeral admin tools are already bounded).
	InlineToolOutputLimit int
	// DisableAutoContinue turns off the permission-question auto-continue
	// heuristic: a closing offer to keep going ("要我接著列剩下的嗎？") ends
	// the turn as the final answer instead of spending another model call on
	// it. Chat surfaces (web UI, messaging gateways) set it because the offer
	// is addressed to the user and those transports only deliver the turn's
	// last assistant text — auto-continuing would replace the visible answer
	// with the continuation. Coding/agent surfaces keep the heuristic on.
	DisableAutoContinue bool
	// AgentJobs, when non-nil, exposes background subagent jobs (agent_manage
	// and the /agents view) for this session's registry.
	AgentJobs *AsyncAgentManager

	// Guard optionally gates terminal commands.
	Guard *tools.CommandGuard
	// ProcessManager optionally enables background process management.
	ProcessManager *tools.ProcessManager
	// Backend optionally routes terminal execution through a sandbox (Docker).
	Backend tools.ExecBackend
	// Env supplies the runtime environment to spawned tools (process env plus
	// the home's .env). Nil means the bare process environment.
	Env tools.EnvResolver

	// NudgeTurns overrides config.Memory.NudgeTurns when > 0.
	NudgeTurns int
	// IdleTimeout overrides the config-derived stream idle timeout when > 0.
	IdleTimeout time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time
	// Hooks run lifecycle hooks (tool before/after, budget, cron). Optional.
	Hooks *hooks.Runner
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

	// settingsMu guards reasoningEffort on its own so a slash command can
	// change it while a turn holds mu for its whole duration. Lock order is
	// always mu (turn) → settingsMu; never the reverse.
	settingsMu sync.Mutex

	session      *store.Session
	systemPrompt string
	frozenTools  []llm.ToolDef
	registry     *tools.Registry

	// persisted records whether the session row exists in the store yet.
	// Sessions created with DeferPersist mint their id up front but reach
	// the store only on the first turn that actually runs, so a client that
	// opens sessions speculatively leaves no empty rows behind. Guarded by
	// mu (turns hold it for their whole duration).
	persisted bool

	provider      llm.Provider
	providerName  string
	modelName     string
	maxIterations int
	// idleTimeout aborts a model stream with no events; zero disables it.
	idleTimeout time.Duration

	// reasoningEffort is forwarded to every chat request.
	reasoningEffort string
	// reviewer runs the optional background learning pass after a turn.
	reviewer *BackgroundReviewer

	// titlePending marks a first turn whose deterministic title may be
	// upgraded by the auxiliary title model; titleWG bounds that call.
	titlePending bool
	titleWG      sync.WaitGroup

	// profile names the active profile in the usage ledger.
	profile string
	// prices is the resolved budget.prices override table.
	prices map[string]llm.ModelPrice
	// budgetWarned ensures warn mode notices once per runner.
	budgetWarned atomic.Bool
	// budgetHookFired ensures on_budget_exceed runs at most once per runner.
	budgetHookFired atomic.Bool

	// nudge bookkeeping
	turnsSinceNudge   int
	nudgeTurns        int
	lastTurnUsedTools bool

	// lastPromptTokens is the provider-reported prompt size of the most recent
	// call, used alongside EstimateTokens to trigger compression.
	lastPromptTokens int

	// compression health, guarded by mu. Automatic compression backs off after
	// summarizer failures and disables itself after repeated passes that did
	// not shrink the history, instead of paying one failing call per turn.
	compressFails        int
	compressCooldown     time.Time
	compressTurnAttempts int
	// compressTurnSkips counts down automatic checks to pass over after a
	// failed pass within the same turn, so a long turn does not pay a failing
	// summarizer call per tool batch. compressNoticeSent makes the failure
	// notice once-per-turn: a notice per attempt would read as a live problem
	// and send the agent debugging its own harness.
	compressTurnSkips  int
	compressNoticeSent bool
	compressNoProgress int
	compressTripped    bool

	// prepare holds the prepare-ahead summary state; prepareWG bounds the
	// background pass and prepareTurnAttempts (guarded by mu) caps starts per
	// turn. closed stops detached bookkeeping once ShutdownBackground begins.
	prepare             compressionPreparer
	prepareWG           sync.WaitGroup
	prepareTurnAttempts int
	closed              atomic.Bool

	// Per-runner overrides set from the TUI (/compress <ratio>,
	// /model <model> <window>). Zero means "use the configuration". They are
	// intentionally runner-local: the loaded *config.Config is shared by every
	// runner in the process and must not be mutated for one chat.
	compressThresholdOverride float64
	contextWindowOverride     int

	// steerMu guards pendingSteer. It is deliberately separate from mu: a turn
	// holds mu for its whole duration, while Steer must be callable at any time
	// (that is the point of steering).
	steerMu      sync.Mutex
	pendingSteer []string

	// redirectMu guards the redirect signal — the cancel function of the model
	// request currently streaming, if any — and the per-turn redirect counter.
	// Like steerMu it is independent of mu so Redirect never deadlocks a
	// running turn.
	redirectMu        sync.Mutex
	redirectSig       *redirectSignal
	redirectsThisTurn int

	// injectedContexts records local project instruction files already appended
	// as system messages, so a directory is injected at most once per session.
	injectedContexts map[string]bool

	// agentJobs exposes background subagent jobs for agent_manage and /agents.
	agentJobs *AsyncAgentManager

	// checkpoints snapshots files before write_file/patch edits so /rollback
	// can restore them; nil when the home directory is unknown.
	checkpoints *tools.CheckpointRecorder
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

	r := &SessionRunner{cfg: cfg, injectedContexts: make(map[string]bool), agentJobs: cfg.AgentJobs}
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
	r.idleTimeout = idleTimeoutFrom(cfg)
	r.nudgeTurns = cfg.NudgeTurns
	if r.nudgeTurns <= 0 {
		r.nudgeTurns = cfg.Config.Memory.NudgeTurns
	}
	r.reasoningEffort = strings.ToLower(strings.TrimSpace(cfg.Config.ReasoningEffort))
	r.profile = config.ProfileNameFromHome(cfg.Paths.Home)
	r.prices = PriceOverrides(cfg.Config.Budget.Prices)

	if strings.TrimSpace(resumeSessionID) != "" {
		sess, err := cfg.Store.GetSession(ctx, resumeSessionID)
		if err != nil {
			return nil, fmt.Errorf("agent: resume session %s: %w", resumeSessionID, err)
		}
		r.session = sess
		r.persisted = true
		r.providerName = firstNonEmpty(sess.Provider, r.providerName)
		r.modelName = firstNonEmpty(sess.Model, r.modelName)
		// History may already carry injected local instructions; rebuilding the
		// set keeps a resumed session from appending them a second time.
		r.restoreInjectedContexts(ctx)
	} else {
		sess := &store.Session{
			Source:         firstNonEmpty(cfg.Source, "cli"),
			ExternalChatID: cfg.ExternalChatID,
			Provider:       r.providerName,
			Model:          r.modelName,
			WorkingDir:     cfg.WorkingDir,
		}
		if cfg.DeferPersist {
			// The id must exist now — registries, checkpoints and tool results
			// key on it — but the row is inserted on the first turn.
			sess.ID = uuid.NewString()
			r.session = sess
		} else {
			if err := cfg.Store.CreateSession(ctx, sess); err != nil {
				return nil, fmt.Errorf("agent: create session: %w", err)
			}
			r.session = sess
			r.persisted = true
		}
	}

	// Snapshot files before edits so /rollback can undo them per turn.
	r.checkpoints = tools.NewCheckpointRecorder(cfg.Paths.Home, r.session.ID)

	prompt, err := BuildSystemPrompt(PromptInputs{
		SoulPath:        cfg.Paths.SoulFile,
		SoulOverride:    cfg.SoulOverride,
		WorkingDir:      cfg.WorkingDir,
		Memory:          cfg.Memory,
		Skills:          cfg.SkillsLoader,
		NetworkOff:      cfg.Config.Security.NetworkOff(),
		LoadCursorRules: cfg.Config.Context.LoadCursorRules,
	})
	if err != nil {
		return nil, err
	}
	r.systemPrompt = prompt

	// With no explicit registry, wire the standard set for this session.
	registry := cfg.Registry
	if registry == nil {
		registry = BuildStandardRegistry(StandardRegistryOpts{
			WorkDir:             cfg.WorkingDir,
			Guard:               cfg.Guard,
			ProcessManager:      cfg.ProcessManager,
			Memory:              cfg.Memory,
			SkillsLoader:        cfg.SkillsLoader,
			SkillsManager:       cfg.SkillsManager,
			Store:               cfg.Store,
			ExcludeSessionID:    func() string { return r.session.ID },
			EnableWeb:           cfg.Config.Web.IsEnabled() && !cfg.Config.Security.NetworkOff(),
			DenyNetwork:         cfg.Config.Security.NetworkOff(),
			WebSearchBackend:    cfg.Config.Web.SearchProvider,
			WebMaxExtractChars:  cfg.Config.Web.MaxExtractChars,
			EnableRunGo:         true,
			ScriptBridgeNetwork: cfg.Config.Tools.ScriptBridge.Network,
			DisableSyntaxCheck:  !cfg.Config.Tools.SyntaxCheckEnabled(),
			Backend:             cfg.Backend,
			Env:                 cfg.Env,
			// SSH does not see the host workspace; file tools stay only with
			// the explicit local-tools opt-in (they are not the remote files).
			AllowUnconfinedFileTools: cfg.Config.Sandbox.SSH.AllowUnconfinedFileTools,
			MaxConcurrent:            cfg.Config.Subagent.MaxConcurrent,
			DisallowedTools:          cfg.Config.Tools.Disabled,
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
				AllowedTools:     cfg.Config.Subagent.AllowedTools,
				BaseSystemPrompt: prompt,
				BaseRegistry:     registry,
				DefaultWorkDir:   cfg.WorkingDir,
				Store:            cfg.Store,
				SessionID:        func() string { return r.session.ID },
				Hooks:            cfg.Hooks,
				Budget:           cfg.Config.Budget,
				Guardrails:       cfg.Config.Guardrails,
			}, 0)
			if cfg.Config.Tools.Allows("delegate_task") {
				registry.Register(tools.NewDelegateTool(sub.RunTasks, cfg.Config.Subagent.MaxConcurrent))
			}
			if r.agentJobs == nil {
				r.agentJobs = sub.AgentJobs()
			}
			if r.agentJobs != nil && cfg.Config.Tools.Allows("agent_manage") {
				registry.Register(tools.NewAgentManageTool(r.agentJobs))
			}
		}
	}
	r.registry = registry
	r.frozenTools = sortedToolDefs(registry)

	// The background reviewer is optional and isolated: it learns through the
	// memory and skill tools only, never through the session's registry.
	if cfg.Config.Memory.BackgroundReview && (cfg.Memory != nil || cfg.SkillsManager != nil) {
		reviewProvider := cfg.Provider
		reviewSummary := cfg.SummaryProvider
		reviewModel := firstNonEmpty(cfg.Config.SummaryModel, r.modelName)
		if cfg.ReviewProvider != nil || strings.TrimSpace(cfg.ReviewModel) != "" {
			// The review role is configured explicitly: honor it exactly and do
			// not let the summary provider silently take over.
			if cfg.ReviewProvider != nil {
				reviewProvider = cfg.ReviewProvider
			}
			reviewSummary = nil
			if m := strings.TrimSpace(cfg.ReviewModel); m != "" {
				reviewModel = m
			} else {
				reviewModel = r.modelName
			}
		}
		reviewMemory := cfg.ReviewMemory
		if reviewMemory == nil && cfg.Memory != nil {
			reviewMemory = cfg.Memory
		}
		reviewSkills := cfg.ReviewSkillsManager
		if reviewSkills == nil {
			reviewSkills = cfg.SkillsManager
		}
		var skillProtection func(ctx context.Context, name string) (pinned, locked bool, err error)
		if cfg.Store != nil {
			skillProtection = cfg.Store.SkillProtection
		}
		r.reviewer = NewBackgroundReviewer(BackgroundReviewerConfig{
			Provider:        reviewProvider,
			SummaryProvider: reviewSummary,
			Model:           reviewModel,
			PromptCacheKey:  r.promptCacheKey(),
			IdleTimeout:     r.idleTimeout,
			// Leave MaxTokens unset so BackgroundReviewer uses its compact default cap.
			Memory:          reviewMemory,
			SkillsLoader:    cfg.SkillsLoader,
			SkillsManager:   reviewSkills,
			SkillProtection: skillProtection,
			BeforeCall: func(callCtx context.Context) error {
				return r.checkBudget(callCtx, nil)
			},
			OnUsage: func(provider, model string, usage llm.Usage) {
				r.recordUsageLedger(context.Background(), "review", provider, model, usage)
			},
		})
	}

	return r, nil
}

// SessionID returns the session identifier.
func (r *SessionRunner) SessionID() string {
	if r.session == nil {
		return ""
	}
	return r.session.ID
}

// Session returns a shallow copy of the current session metadata.
func (r *SessionRunner) Session() *store.Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session == nil {
		return nil
	}
	cp := *r.session
	return &cp
}

// SystemPrompt returns the frozen system prompt.
func (r *SessionRunner) SystemPrompt() string { return r.systemPrompt }

// FrozenTools returns the frozen tool definitions. The returned slice must not
// be modified.
func (r *SessionRunner) FrozenTools() []llm.ToolDef { return r.frozenTools }

// Registry returns the tool registry backing this runner.
func (r *SessionRunner) Registry() *tools.Registry { return r.registry }

// ProviderName returns the active provider name.
func (r *SessionRunner) ProviderName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.providerName
}

// ModelName returns the active model name.
func (r *SessionRunner) ModelName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.modelName
}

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
	// A deferred session (RunnerConfig.DeferPersist) has no store row yet, so
	// there is nothing to update; the first turn inserts the row from
	// r.session, which carries the provider/model set below.
	if r.persisted {
		if err := r.cfg.Store.UpdateSession(ctx, r.session.ID, "", name, model); err != nil {
			return fmt.Errorf("agent: SetModel: %w", err)
		}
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
		PromptTokens:    r.lastPromptTokens,
	}
	if denom := sess.InputTokens + sess.CacheReadTokens; denom > 0 {
		stats.CacheHitRate = float64(sess.CacheReadTokens) / float64(denom)
	}
	return stats, nil
}

// AgentJobs exposes the session's background subagent manager, or nil when
// subagents are disabled.
func (r *SessionRunner) AgentJobs() *AsyncAgentManager { return r.agentJobs }

// Checkpoints returns the session's file-checkpoint recorder, or nil when
// checkpointing is unavailable.
func (r *SessionRunner) Checkpoints() *tools.CheckpointRecorder { return r.checkpoints }

// RunTurn runs one user turn to completion.
func (r *SessionRunner) RunTurn(ctx context.Context, userMessage string, sink EventSink) (*TurnResult, error) {
	return r.RunTurnWithMedia(ctx, userMessage, nil, sink)
}

// RunTurnWithMedia runs one user turn that may carry inline images. Images are
// attached to the live user message for this turn's model calls only; SQLite
// stores the clean text plus a short "[attached image: name]" marker so the
// history stays searchable without base64 bloat.
func (r *SessionRunner) RunTurnWithMedia(ctx context.Context, userMessage string, images []llm.ImagePart, sink EventSink) (*TurnResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runTurn(ctx, userMessage, images, sink)
}

func (r *SessionRunner) runTurn(ctx context.Context, userMessage string, images []llm.ImagePart, sink EventSink) (*TurnResult, error) {
	if strings.TrimSpace(userMessage) == "" && len(images) == 0 {
		return nil, errors.New("agent: empty user message")
	}
	// A deferred session row reaches the store here, before the first write of
	// the turn (title, messages, usage).
	if err := r.ensureSessionPersisted(ctx); err != nil {
		return nil, err
	}

	// Title from the first user message.
	if strings.TrimSpace(r.session.Title) == "" {
		title := makeTitle(userMessage)
		if title == "" && len(images) > 0 {
			title = makeTitle("Image: " + imageLabel(images[0]))
		}
		if title != "" {
			if err := r.cfg.Store.UpdateSession(ctx, r.session.ID, title, "", ""); err == nil {
				r.session.Title = title
			}
			if r.titleRoleConfigured() {
				r.titlePending = true
			}
		}
	}

	// Decide whether this turn carries the memory nudge. The nudge rides on the
	// in-flight copy of the user message, only once enough tool-using turns have
	// passed since the last one.
	nudge := r.nudgeTurns > 0 && r.turnsSinceNudge >= r.nudgeTurns && r.lastTurnUsedTools
	if nudge {
		r.turnsSinceNudge = 0
	}

	// Persist the user message with concise image markers; the nudge only
	// affects the wire copy.
	storedContent := userMessage
	for _, img := range images {
		marker := "[attached image: " + imageLabel(img) + "]"
		if storedContent != "" && !strings.HasSuffix(storedContent, "\n") {
			storedContent += "\n"
		}
		storedContent += marker
	}
	userMsg := &store.Message{SessionID: r.session.ID, Role: "user", Content: storedContent}
	if err := r.cfg.Store.AppendMessage(ctx, userMsg); err != nil {
		return nil, fmt.Errorf("agent: persist user message: %w", err)
	}
	if r.checkpoints != nil {
		// Attribute file edits to this turn. The hook rides the context, so
		// delegated subagents inherit it and their writes roll back too.
		turnID := strconv.FormatInt(userMsg.ID, 10)
		ctx = tools.WithCheckpointHook(ctx, func(path string) error {
			return r.checkpoints.Snapshot(turnID, path)
		})
	}

	result := &TurnResult{}
	r.compressTurnAttempts = 0
	r.compressTurnSkips = 0
	r.compressNoticeSent = false
	r.prepareTurnAttempts = 0
	// A fresh redirect budget per turn; any signal left over from a previous
	// (cancelled) turn must not be fired by this turn's first redirect.
	r.redirectMu.Lock()
	r.redirectsThisTurn = 0
	r.redirectSig = nil
	r.redirectMu.Unlock()
	// A background prepare must not outlive the turn, but a completed one is
	// kept for a later trigger (history only grows within a turn chain).
	defer r.cancelPreparedCompression()

	// Auto-compression before the first model call.
	if err := r.maybeCompress(ctx, sink, result); err != nil {
		return nil, err
	}

	usedTools := false
	turnThinking := make(map[int64][]llm.ThinkingBlock)
	// turnReasoning replays OpenAI-wire reasoning_content for the current
	// turn's tool-call rounds; thinking-mode models behind OpenAI-compatible
	// endpoints can reject a replayed tool turn without it.
	turnReasoning := make(map[int64]string)
	lastBatchSig := ""
	repeatedBatches := 0
	// Output-budget, truncation and overflow state for this turn.
	maxTokens := 0
	truncatedToolRetries := 0
	continuationRounds := 0
	overflowCompressions := 0
	// A reply with no text and no tool calls is usually a model that spent
	// its output budget on reasoning; it is retried once per turn with
	// reasoning off and a larger budget before it becomes a turn error.
	emptyReplyRetried := false
	// A steer that never reaches the model (the turn was cancelled, or it landed
	// just as the final answer was produced) is still persisted before returning,
	// so the next turn sees it as an ordinary user message instead of losing it.
	defer r.flushLeftoverSteer()
	// Per-turn tool-loop guardrails and the guidance they inject into the next
	// request (P2-22). Wind-down notes start a few calls before the iteration
	// cap so the model converges instead of slamming into it (P2-23).
	guard := newTurnGuardrails(guardrailLimitsFrom(r.cfg.Config.Guardrails))
	var guardrailNotes []string
	windDownSent := false
	// Auto-continue: on surfaces with the heuristic enabled (coding/agent
	// loops), a reply that ends asking permission to continue is a check-in,
	// not an answer. Bounded per turn so a model that never stops asking
	// cannot spin forever. Chat surfaces opt out via DisableAutoContinue and
	// treat that reply as the final answer.
	autoContinues := 0
	autoContinuePending := ""
	for iter := 0; iter < r.maxIterations; iter++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !windDownSent && r.maxIterations-iter <= guardrailWindDownRounds {
			windDownSent = true
			guardrailNotes = append(guardrailNotes, fmt.Sprintf(
				"iteration budget: only %d model calls remain this turn; stop exploring and converge on the final answer (or state [partial] for what remains unfinished)",
				r.maxIterations-iter))
		}

		// Deliver any steer queued since the previous model call (for example
		// while the previous request was streaming). It lands after the newest
		// tool result and before this request.
		if err := r.deliverPendingSteer(ctx); err != nil {
			return nil, fmt.Errorf("agent: persist steering message: %w", err)
		}

		msgs, err := r.wireMessages(ctx, nudge, userMsg.ID, images, turnThinking, turnReasoning)
		if err != nil {
			return nil, err
		}

		// callWithOverflow runs one model request, forcing a compression pass
		// and re-wiring the history when the provider rejects it for context
		// overflow. Bounded per turn. effortOverride replaces the session's
		// reasoning effort for this request ("" keeps it).
		callWithOverflow := func(extra []llm.Message, effortOverride string) (*llm.CompletionResponse, error) {
			for {
				resp, callErr := r.callModelWithEffort(ctx, msgs, extra, maxTokens, effortOverride, sink, result)
				if callErr == nil {
					return resp, nil
				}
				if !llm.IsContextOverflow(callErr) || overflowCompressions >= maxOverflowCompressions || ctx.Err() != nil {
					// Keep the partial response so a redirect can preserve the
					// text that had already streamed before the cancellation.
					return resp, callErr
				}
				overflowCompressions++
				emit(sink, Event{Type: EventNotice, Text: fmt.Sprintf("context overflow (attempt %d/%d): compressing before retrying", overflowCompressions, maxOverflowCompressions)})
				if cerr := r.forceCompress(ctx, sink, result); cerr != nil {
					return nil, callErr
				}
				var werr error
				msgs, werr = r.wireMessages(ctx, false, userMsg.ID, images, turnThinking, turnReasoning)
				if werr != nil {
					return nil, werr
				}
			}
		}

		var resp *llm.CompletionResponse
		var extra []llm.Message
		var combined, combinedThinking strings.Builder
		emptyRetryEffort := "" // "off" while running the empty-reply retry
		for {
			var callErr error
			reqExtra := extra
			var notes []string
			if len(guardrailNotes) > 0 {
				notes = append(notes, guardrailGuidancePrefix+strings.Join(guardrailNotes, "\n- "))
				guardrailNotes = nil
			}
			if autoContinuePending != "" {
				notes = append(notes, autoContinuePending)
				autoContinuePending = ""
			}
			if len(notes) > 0 {
				reqExtra = append(append([]llm.Message{}, extra...), llm.Message{
					Role:    llm.RoleUser,
					Content: strings.Join(notes, "\n\n"),
				})
			}
			resp, callErr = callWithOverflow(reqExtra, emptyRetryEffort)
			emptyRetryEffort = ""
			if callErr != nil {
				if errors.Is(callErr, errModelRedirected) && ctx.Err() == nil {
					// The user redirected the turn: keep whatever the abandoned
					// request already produced (its tool calls are dropped — a
					// truncated call is never executed), persist the partial as
					// an assistant message, deliver the queued steer as a user
					// message, and re-issue the request with the new guidance.
					// The assistant row has no tool_calls, so the role sequence
					// stays legal for every provider.
					partial := combined.String() + respText(resp)
					if strings.TrimSpace(partial) != "" {
						assistant := &store.Message{SessionID: r.session.ID, Role: "assistant", Content: partial}
						if perr := r.cfg.Store.AppendMessage(ctx, assistant); perr != nil {
							emit(sink, Event{Type: EventError, Err: perr})
							return result, fmt.Errorf("agent: persist redirected partial answer: %w", perr)
						}
						result.FinalText = partial
						result.Thinking += respThinking(resp)
					}
					combined.Reset()
					combinedThinking.Reset()
					extra = nil
					if err := r.deliverPendingSteer(ctx); err != nil {
						return nil, fmt.Errorf("agent: persist steering message: %w", err)
					}
					var werr error
					msgs, werr = r.wireMessages(ctx, false, userMsg.ID, images, turnThinking, turnReasoning)
					if werr != nil {
						return nil, werr
					}
					emit(sink, Event{Type: EventNotice, Text: "model request redirected; continuing with your new guidance"})
					continue
				}
				emit(sink, Event{Type: EventError, Err: callErr})
				return result, callErr
			}
			// A reply with no text and no tool calls is not an answer. The
			// usual cause is a reasoning-heavy model that spent the output
			// budget thinking, so retry once with reasoning explicitly off and
			// a larger budget; if that also comes back empty, fail the turn
			// with a diagnosis instead of reporting a silent "done".
			if !llm.IsTruncatedFinish(resp.FinishReason) && len(resp.ToolCalls) == 0 &&
				strings.TrimSpace(resp.Content) == "" && strings.TrimSpace(combined.String()) == "" &&
				ctx.Err() == nil {
				if !emptyReplyRetried {
					emptyReplyRetried = true
					maxTokens = bumpMaxTokens(maxTokens, r.cfg.Config.MaxTokens)
					emptyRetryEffort = "off"
					emit(sink, Event{Type: EventNotice, Text: fmt.Sprintf("model returned an empty reply; retrying once with reasoning off and max_tokens=%d", maxTokens)})
					continue
				}
				emptyErr := errors.New("agent: model returned an empty reply (reasoning may have consumed the output budget; raise max_tokens or lower the reasoning effort)")
				emit(sink, Event{Type: EventError, Err: emptyErr})
				return result, emptyErr
			}
			if !llm.IsTruncatedFinish(resp.FinishReason) {
				break
			}
			if len(resp.ToolCalls) > 0 {
				// The stream died mid tool-call. Nothing was persisted, so the
				// transcript is consistent; raise the output budget and ask
				// again. Partial tool calls are never executed.
				if truncatedToolRetries >= maxTruncatedToolRetries {
					r.finishTurn(usedTools)
					terr := fmt.Errorf("agent: model output hit the token limit in the middle of a tool call; partial tool calls were not executed (raise max_tokens)")
					emit(sink, Event{Type: EventError, Err: terr})
					return result, terr
				}
				truncatedToolRetries++
				maxTokens = bumpMaxTokens(maxTokens, r.cfg.Config.MaxTokens)
				emit(sink, Event{Type: EventNotice, Text: fmt.Sprintf("model output truncated mid tool-call; retrying with max_tokens=%d", maxTokens)})
				continue
			}
			// Text answer cut off at the output limit: continue it where it
			// stopped, with a larger budget, up to the round limit.
			if continuationRounds >= maxContinuationRounds {
				emit(sink, Event{Type: EventNotice, Text: "answer truncated at the output token limit; it may be incomplete"})
				break
			}
			continuationRounds++
			maxTokens = bumpMaxTokens(maxTokens, r.cfg.Config.MaxTokens)
			combined.WriteString(resp.Content)
			combinedThinking.WriteString(resp.Thinking)
			extra = append(extra,
				llm.Message{Role: llm.RoleAssistant, Content: resp.Content},
				llm.Message{Role: llm.RoleUser, Content: continuationInstruction},
			)
		}
		if combined.Len() > 0 {
			resp.Content = combined.String() + resp.Content
			resp.Thinking = combinedThinking.String() + resp.Thinking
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
		if len(resp.ThinkingBlocks) > 0 {
			turnThinking[assistant.ID] = resp.ThinkingBlocks
		}
		if len(resp.ToolCalls) > 0 && strings.TrimSpace(resp.Thinking) != "" {
			// Replay the reasoning text on the next request of this turn; a
			// truncated round never reaches here (it is not persisted).
			turnReasoning[assistant.ID] = resp.Thinking
		}

		if len(resp.ToolCalls) == 0 {
			if r.hasPendingSteer() {
				// A steer arrived while the model was writing its final answer.
				// Deliver it and let the model respond instead of ending here.
				continue
			}
			// A reply that ends by asking permission to continue is the check-in
			// the autonomy rules forbid, not an answer: continue the turn with
			// explicit guidance instead of stopping. Surfaces with
			// DisableAutoContinue (chat transports that deliver only the last
			// assistant text) return such a reply as the final answer instead;
			// plan mode is the other exception — there the proposal is the
			// deliverable — and an explicit [BLOCKED: reason] inside the detector
			// keeps the sanctioned stop.
			if autoContinues < defaultMaxAutoContinues && !r.cfg.DisableAutoContinue && !r.planModeActive() &&
				asksPermissionToContinue(resp.Content) && ctx.Err() == nil {
				autoContinues++
				autoContinuePending = autoContinueGuidance
				emit(sink, Event{Type: EventNotice, Text: fmt.Sprintf("model asked permission to continue; continuing automatically (%d/%d)", autoContinues, defaultMaxAutoContinues)})
				continue
			}
			r.finishTurn(usedTools)
			r.maybeGenerateTitle(ctx, userMessage, resp.Content)
			emit(sink, Event{Type: EventDone, Text: resp.Content})
			r.maybeScheduleReview(ctx, userMessage, resp.Content, result.ToolCallsExecuted)
			return result, nil
		}
		usedTools = true

		// Stall detection: the exact same tool batch repeated without any other
		// progress is a loop, not work. Abort early with a clear error instead of
		// burning the remaining iteration budget.
		if sig := toolBatchSignature(resp.ToolCalls); sig != "" {
			if sig == lastBatchSig {
				repeatedBatches++
			} else {
				lastBatchSig, repeatedBatches = sig, 1
			}
			if repeatedBatches >= defaultStallRepeats {
				r.finishTurn(usedTools)
				// The assistant message above already recorded these tool_calls;
				// write one aborted tool result per call with the same detached
				// bounded context the normal path uses. Without them the batch
				// dangles in the transcript and every later request fails.
				stallErr := fmt.Errorf("agent: aborted after %d identical tool-call rounds without progress (possible loop)", repeatedBatches)
				if perr := r.persistAbortedToolResults(ctx, resp.ToolCalls, "aborted: stall detected"); perr != nil {
					emit(sink, Event{Type: EventError, Err: perr})
					return result, perr
				}
				emit(sink, Event{Type: EventError, Err: stallErr})
				return result, stallErr
			}
		}

		guardCalls := guardrailCallsFor(r.registry, resp.ToolCalls)
		blockedIdx := guard.blockedCalls(guardCalls)
		for _, notice := range guard.takeCapNotices() {
			emit(sink, Event{Type: EventNotice, Text: "guardrail: " + notice})
		}
		outs := r.executeToolCallsSkipping(ctx, resp.ToolCalls, blockedIdx, sink)
		result.ToolCallsExecuted += len(outs) - len(blockedIdx)

		// Persist every tool result with a detached bounded context so a mid-tool
		// cancellation never leaves orphaned tool_calls in SQLite that brick the
		// session. Each row is written on its own so a failure for one cannot
		// skip the rest and reopen the same dangling-batch hole.
		toolMsgs := make([]*store.Message, 0, len(outs))
		for i, out := range outs {
			tc := resp.ToolCalls[i]
			content := out.text
			if out.err != nil && content == "" {
				if errors.Is(out.err, context.Canceled) {
					// The turn was interrupted while this tool ran; the row still
					// exists so the assistant's tool_calls never dangle.
					content = "interrupted by user"
				} else {
					content = "error: " + redact.Redact(out.err.Error())
				}
			}
			toolMsgs = append(toolMsgs, &store.Message{
				SessionID:  r.session.ID,
				Role:       "tool",
				Content:    content,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
			})
		}
		if perr := r.persistToolResults(ctx, toolMsgs); perr != nil {
			emit(sink, Event{Type: EventError, Err: perr})
			return nil, fmt.Errorf("agent: persist tool result: %w", perr)
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}

		// Local project instructions for directories this batch read from.
		r.injectLocalContext(ctx, resp.ToolCalls, outs, sink)

		// Guardrail pass: repeated identical failures, no-progress idempotent
		// repeats, consecutive failures of one tool and A,B cycle patterns feed
		// guidance into the next request; a tool that keeps failing halts the
		// turn instead of burning the remaining budget.
		blockedFlags := make([]bool, len(guardCalls))
		for i := range blockedFlags {
			_, blockedFlags[i] = blockedIdx[i]
		}
		notes, haltMsg := guard.observe(guardCalls, outs, blockedFlags)
		for _, n := range notes {
			emit(sink, Event{Type: EventNotice, Text: "guardrail: " + n})
		}
		guardrailNotes = append(guardrailNotes, notes...)
		if haltMsg != "" {
			r.finishTurn(usedTools)
			haltErr := fmt.Errorf("agent: guardrail halt: %s", haltMsg)
			emit(sink, Event{Type: EventError, Err: haltErr})
			return result, haltErr
		}

		// A repeated batch whose calls all failed is a stall after fewer rounds:
		// retrying the same broken command cannot make progress.
		if repeatedBatches >= defaultFailedStallRepeats && allToolCallsFailed(outs) {
			r.finishTurn(usedTools)
			err := fmt.Errorf("agent: aborted after %d consecutive identical failing tool-call rounds (possible stall)", repeatedBatches)
			emit(sink, Event{Type: EventError, Err: err})
			return result, err
		}

		// Deliver a steer sent during tool execution before the (possibly slow)
		// compression pass, so it reaches the next request promptly.
		if err := r.deliverPendingSteer(ctx); err != nil {
			return nil, fmt.Errorf("agent: persist steering message: %w", err)
		}

		// Re-check compression between iterations: tool output can be large.
		if err := r.maybeCompress(ctx, sink, result); err != nil {
			return nil, err
		}
	}

	r.finishTurn(usedTools)
	limitErr := fmt.Errorf("agent: reached max iterations (%d) without a final answer", r.maxIterations)
	// Instead of failing the turn outright, spend one no-tools call on a
	// wrap-up (P2-23): the user gets what was completed, what is [partial] and
	// the next step, and the transcript keeps a real final answer.
	if ctx.Err() == nil {
		if text, serr := r.iterationLimitSummary(ctx, sink, result, userMsg.ID, images, turnThinking, turnReasoning); serr == nil {
			result.Truncated = true
			persisted := &store.Message{SessionID: r.session.ID, Role: "assistant", Content: text}
			if perr := r.cfg.Store.AppendMessage(ctx, persisted); perr == nil {
				emit(sink, Event{Type: EventNotice, Text: fmt.Sprintf("iteration budget (%d) exhausted; returning a partial summary", r.maxIterations)})
				emit(sink, Event{Type: EventDone, Text: text})
				r.maybeScheduleReview(ctx, userMessage, text, result.ToolCallsExecuted)
				return result, nil
			}
		}
	}
	emit(sink, Event{Type: EventError, Err: limitErr})
	return result, limitErr
}

// ensureSessionPersisted inserts a session row that NewSessionRunner deferred
// (RunnerConfig.DeferPersist). Called from runTurn with r.mu held, so it is
// idempotent and safe across turns without further locking.
func (r *SessionRunner) ensureSessionPersisted(ctx context.Context) error {
	if r.persisted {
		return nil
	}
	if err := r.cfg.Store.CreateSession(ctx, r.session); err != nil {
		return fmt.Errorf("agent: persist session: %w", err)
	}
	r.persisted = true
	return nil
}

// iterationLimitSummary asks for the no-tools wrap-up that closes a turn which
// exhausted its iteration budget. The reply is appended to result.FinalText by
// the caller and marked truncated.
func (r *SessionRunner) iterationLimitSummary(ctx context.Context, sink EventSink, result *TurnResult, imageMsgID int64, images []llm.ImagePart, turnThinking map[int64][]llm.ThinkingBlock, turnReasoning map[int64]string) (string, error) {
	msgs, err := r.wireMessages(ctx, false, imageMsgID, images, turnThinking, turnReasoning)
	if err != nil {
		return "", err
	}
	resp, err := r.callModelTools(ctx, msgs, []llm.Message{{
		Role:    llm.RoleUser,
		Content: iterationLimitSummaryInstruction,
	}}, 0, nil, sink, result)
	if err != nil {
		return "", err
	}
	result.Iterations++
	text := strings.TrimSpace(resp.Content)
	if text == "" {
		return "", errors.New("iteration limit summary returned no text")
	}
	result.FinalText = text
	return text, nil
}

// persistAbortedToolResults writes one tool message per abandoned call so an
// assistant row that recorded tool_calls never dangles; a dangling batch makes
// every later request in the session fail validation. It mirrors the normal
// persistence path's detached bounded context so cancellation cannot lose the
// rows. The caller reports its own abort error; this only returns persistence
// failures.
func (r *SessionRunner) persistAbortedToolResults(ctx context.Context, calls []llm.ToolCall, content string) error {
	if len(calls) == 0 {
		return nil
	}
	msgs := make([]*store.Message, 0, len(calls))
	for _, tc := range calls {
		msgs = append(msgs, &store.Message{
			SessionID:  r.session.ID,
			Role:       "tool",
			Content:    content,
			ToolCallID: tc.ID,
			ToolName:   tc.Name,
		})
	}
	if err := r.persistToolResults(ctx, msgs); err != nil {
		return fmt.Errorf("agent: persist aborted tool result: %w", err)
	}
	return nil
}

const (
	// persistToolResultTimeout bounds one tool-result row's write attempt. It
	// is deliberately shorter than SQLite's 30s busy_timeout: a row whose
	// predecessor burned its window on another process's lock still gets a
	// fresh window (and one retry) instead of inheriting an already-expired
	// batch context, and a wedged database fails a row within the turn
	// instead of stalling it for the full busy timeout.
	persistToolResultTimeout = 5 * time.Second
	// persistToolResultsDeadline bounds the whole batch: a stopped turn must
	// not stay blocked row after row when state.db is wedged. Every attempt is
	// clamped to the remaining batch time, and rows that never get a window
	// are reported as failed, never silently dropped.
	persistToolResultsDeadline = 15 * time.Second
	// lostToolResultContent marks a tool result that was never persisted (the
	// store was wedged when the tool batch finished). The transcript is
	// repaired with this explicit placeholder so the model sees the loss
	// instead of the provider rejecting an orphaned tool_call.
	lostToolResultContent = "tool result lost: persistence failed"
	// Writes for repaired results are best effort and must not stall the model
	// call they precede: they get a much shorter budget than a live batch.
	lostToolResultTimeout  = 2 * time.Second
	lostToolResultDeadline = 5 * time.Second
)

// persistToolResults writes one tool-result message per call.
func (r *SessionRunner) persistToolResults(ctx context.Context, msgs []*store.Message) error {
	return persistToolResultsWith(ctx, persistToolResultTimeout, persistToolResultsDeadline, msgs, r.cfg.Store.AppendMessage)
}

// persistToolResultsWith is the scheduling core: each row gets its own fresh
// detached bounded context (so a lock released between rows still lets later
// rows land) and one retry while the batch deadline has not passed. Failures
// never stop the remaining rows; they are joined after every row has been
// attempted, or the assistant's recorded tool_calls would dangle and every
// later request in the session would fail validation.
func persistToolResultsWith(ctx context.Context, rowTimeout, batchTimeout time.Duration, msgs []*store.Message, appendFn func(context.Context, *store.Message) error) error {
	base := context.WithoutCancel(ctx)
	batchDeadline := time.Now().Add(batchTimeout)
	var errs []error
	for _, msg := range msgs {
		var (
			err       error
			attempted bool
		)
		for attempt := 0; attempt < 2; attempt++ {
			remaining := time.Until(batchDeadline)
			if remaining <= 0 {
				break
			}
			timeout := rowTimeout
			if remaining < timeout {
				timeout = remaining
			}
			attempted = true
			attemptCtx, cancel := context.WithTimeout(base, timeout)
			err = appendFn(attemptCtx, msg)
			cancel()
			if err == nil {
				break
			}
		}
		switch {
		case !attempted:
			errs = append(errs, fmt.Errorf("persist %s result: batch persistence deadline exceeded", msg.ToolName))
		case err != nil:
			errs = append(errs, fmt.Errorf("persist %s result: %w", msg.ToolName, err))
		}
	}
	return errors.Join(errs...)
}

// Steer queues mid-turn guidance for the running turn. It is delivered to the
// model as a standalone user message after the newest tool result (or before
// the next request when no tool batch is pending), and it is persisted in the
// session transcript so a later turn still sees it. Steer never takes the turn
// mutex, so it returns immediately even while a model call is streaming.
//
// It reports false when text is empty. A steer sent while no turn is running
// stays queued and is delivered at the start of the next turn.
func (r *SessionRunner) Steer(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	r.steerMu.Lock()
	r.pendingSteer = append(r.pendingSteer, text)
	r.steerMu.Unlock()
	return true
}

// maxRedirectsPerTurn caps how many in-flight model requests one turn may
// abandon for redirect guidance. Redirects past the cap degrade to plain steers
// (delivered at the next boundary), so the turn can never be kept from
// finishing by repeated redirects.
const maxRedirectsPerTurn = 5

// errModelRedirected marks a model attempt aborted on purpose because the user
// redirected the turn. The partial response is kept and the loop re-issues the
// request with the new guidance; it is never surfaced as an error.
var errModelRedirected = errors.New("agent: model request redirected by the user")

// redirectSignal is attempt-scoped: it carries the cancel function of the
// model request currently streaming, so a redirect aborts exactly that request
// and nothing else (the turn context and running tools are untouched).
type redirectSignal struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	hit    bool
}

// fire cancels the attempt. It reports whether a cancel function was attached.
func (s *redirectSignal) fire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil {
		return false
	}
	s.hit = true
	s.cancel()
	return true
}

// fired reports whether a redirect already canceled this attempt.
func (s *redirectSignal) fired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hit
}

// Redirect queues text like Steer and, when a model request is in flight,
// cancels only that request so the turn continues immediately with the new
// guidance. Outside a model call (tools running, compression) it degrades to a
// plain steer delivered at the next boundary. It reports false when text is
// empty.
func (r *SessionRunner) Redirect(text string) bool {
	if !r.Steer(text) {
		return false
	}
	r.redirectMu.Lock()
	sig := r.redirectSig
	if sig == nil || r.redirectsThisTurn >= maxRedirectsPerTurn {
		r.redirectMu.Unlock()
		return true
	}
	r.redirectsThisTurn++
	r.redirectMu.Unlock()
	sig.fire()
	return true
}

// setRedirectSignal publishes sig as the attempt a redirect may cancel.
func (r *SessionRunner) setRedirectSignal(sig *redirectSignal) {
	r.redirectMu.Lock()
	r.redirectSig = sig
	r.redirectMu.Unlock()
}

// clearRedirectSignal retires sig, if it is still the published one.
func (r *SessionRunner) clearRedirectSignal(sig *redirectSignal) {
	r.redirectMu.Lock()
	if r.redirectSig == sig {
		r.redirectSig = nil
	}
	r.redirectMu.Unlock()
}

// respText and respThinking read a (possibly nil) partial response safely.
func respText(resp *llm.CompletionResponse) string {
	if resp == nil {
		return ""
	}
	return resp.Content
}

func respThinking(resp *llm.CompletionResponse) string {
	if resp == nil {
		return ""
	}
	return resp.Thinking
}

// PendingSteer reports how many steering messages are queued but not yet
// delivered to the model.
func (r *SessionRunner) PendingSteer() int {
	r.steerMu.Lock()
	defer r.steerMu.Unlock()
	return len(r.pendingSteer)
}

func (r *SessionRunner) hasPendingSteer() bool {
	r.steerMu.Lock()
	defer r.steerMu.Unlock()
	return len(r.pendingSteer) > 0
}

func (r *SessionRunner) takePendingSteer() []string {
	r.steerMu.Lock()
	defer r.steerMu.Unlock()
	if len(r.pendingSteer) == 0 {
		return nil
	}
	out := r.pendingSteer
	r.pendingSteer = nil
	return out
}

func (r *SessionRunner) requeueSteer(texts ...string) {
	if len(texts) == 0 {
		return
	}
	r.steerMu.Lock()
	r.pendingSteer = append(append([]string(nil), texts...), r.pendingSteer...)
	r.steerMu.Unlock()
}

// deliverPendingSteer persists every queued steer as a user message. On a
// persistence failure the undelivered texts are put back at the front of the
// queue so the next attempt preserves their order.
func (r *SessionRunner) deliverPendingSteer(ctx context.Context) error {
	texts := r.takePendingSteer()
	for i, text := range texts {
		if err := r.persistSteer(ctx, text); err != nil {
			r.requeueSteer(texts[i:]...)
			return err
		}
	}
	return nil
}

func (r *SessionRunner) persistSteer(ctx context.Context, text string) error {
	msg := &store.Message{
		SessionID: r.session.ID,
		Role:      "user",
		Content:   steerMessagePrefix + text,
	}
	if err := r.cfg.Store.AppendMessage(ctx, msg); err != nil {
		return fmt.Errorf("append steering message: %w", err)
	}
	return nil
}

// flushLeftoverSteer persists steers that arrived after the last model call.
// It uses a detached context because the turn is already ending, possibly
// because it was cancelled.
func (r *SessionRunner) flushLeftoverSteer() {
	texts := r.takePendingSteer()
	if len(texts) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i, text := range texts {
		if err := r.persistSteer(ctx, text); err != nil {
			r.requeueSteer(texts[i:]...)
			return
		}
	}
}

// allToolCallsFailed reports whether every outcome in a batch failed. A batch
// with no calls is not considered failed.
func allToolCallsFailed(outs []toolOutcome) bool {
	if len(outs) == 0 {
		return false
	}
	for _, out := range outs {
		if out.err == nil {
			return false
		}
	}
	return true
}

// toolBatchSignature renders the identity of one tool-call batch for stall
// detection. Arguments are canonicalized so formatting differences do not hide
// an otherwise identical repeat.
func toolBatchSignature(calls []llm.ToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	var b strings.Builder
	for _, call := range calls {
		args := strings.TrimSpace(call.Arguments)
		var v any
		if err := json.Unmarshal([]byte(args), &v); err == nil {
			if compact, err := json.Marshal(v); err == nil {
				args = string(compact)
			}
		}
		b.WriteString(call.Name)
		b.WriteByte(0)
		b.WriteString(args)
		b.WriteByte('\n')
	}
	return b.String()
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

// idleTimeoutFrom resolves the stream idle timeout: an explicit runner
// override wins, then config seconds, then the default. A negative config value
// disables the watchdog.
func idleTimeoutFrom(cfg RunnerConfig) time.Duration {
	if cfg.IdleTimeout > 0 {
		return cfg.IdleTimeout
	}
	seconds := cfg.Config.IdleTimeoutSeconds
	if seconds < 0 {
		return 0
	}
	if seconds == 0 {
		seconds = config.DefaultIdleTimeoutSeconds
	}
	return time.Duration(seconds) * time.Second
}

// callModel streams one completion and records usage.
// promptCacheKey is the value sent as prompt_cache_key when the user opted
// into cache-aware routing (cache_key: auto). Empty keeps the field off.
//
// The key must NOT be the session id: that is unique per conversation, so every
// new session declares a brand-new prefix and the provider never reuses the
// large shared head (system prompt, memory, skills) that is identical across
// sessions of the same profile and model. Keying on those stable inputs instead
// lets a fresh session hit the cache written by the previous one, which is the
// difference between paying for the whole system prompt on every first message
// and paying for it once.
func (r *SessionRunner) promptCacheKey() string {
	if r.cfg.Config == nil || r.session == nil {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(r.cfg.Config.CacheKey), "auto") {
		return ""
	}
	return r.stableCacheKey()
}

// stableCacheKey derives the routing key from the inputs that actually decide
// the request prefix: the home (profile), the provider and the model. Anything
// session-specific in here would defeat the purpose.
func (r *SessionRunner) stableCacheKey() string {
	parts := make([]string, 0, 3)
	if r.cfg.Paths.Home != "" {
		parts = append(parts, filepath.Base(filepath.Clean(r.cfg.Paths.Home)))
	}
	parts = append(parts, firstNonEmpty(r.providerName, "provider"))
	parts = append(parts, firstNonEmpty(r.modelName, "model"))
	key := strings.Join(parts, ":")
	// prompt_cache_key is a short opaque token on the wire; hash it so a long
	// home path and any unusual characters cannot upset a strict provider.
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// cacheTTL resolves the prompt-cache retention for interactive requests:
// "auto" and "5m" keep the provider default, "1h" opts into the extended
// retention, and "off" disables cache writes.
func (r *SessionRunner) cacheTTL() string {
	if r.cfg.Config == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(r.cfg.Config.CacheTTL)) {
	case "1h":
		return "1h"
	case "off":
		return "off"
	default:
		return ""
	}
}

func (r *SessionRunner) callModel(ctx context.Context, msgs []llm.Message, extra []llm.Message, maxTokens int, sink EventSink, result *TurnResult) (*llm.CompletionResponse, error) {
	return r.callModelTools(ctx, msgs, extra, maxTokens, r.frozenTools, sink, result)
}

// callModelWithEffort is callModel with a per-request reasoning effort
// override ("" keeps the session's effort). The empty-reply retry uses it to
// turn reasoning off for one attempt.
func (r *SessionRunner) callModelWithEffort(ctx context.Context, msgs []llm.Message, extra []llm.Message, maxTokens int, effort string, sink EventSink, result *TurnResult) (*llm.CompletionResponse, error) {
	return r.callModelToolsEffort(ctx, msgs, extra, maxTokens, r.frozenTools, sink, result, effort)
}

// callModelTools is callModel with an explicit tool surface; tools may be nil
// for the no-tools wrap-up that closes an exhausted turn.
func (r *SessionRunner) callModelTools(ctx context.Context, msgs []llm.Message, extra []llm.Message, maxTokens int, toolDefs []llm.ToolDef, sink EventSink, result *TurnResult) (*llm.CompletionResponse, error) {
	return r.callModelToolsEffort(ctx, msgs, extra, maxTokens, toolDefs, sink, result, "")
}

// callModelToolsEffort is callModelTools with a per-request reasoning effort
// override ("" keeps the session's effort).
func (r *SessionRunner) callModelToolsEffort(ctx context.Context, msgs []llm.Message, extra []llm.Message, maxTokens int, toolDefs []llm.ToolDef, sink EventSink, result *TurnResult, effortOverride string) (*llm.CompletionResponse, error) {
	if err := r.checkBudget(ctx, sink); err != nil {
		return nil, err
	}
	if maxTokens <= 0 {
		maxTokens = r.cfg.Config.MaxTokens
	}
	wire := msgs
	if len(extra) > 0 {
		wire = make([]llm.Message, 0, len(msgs)+len(extra))
		wire = append(wire, msgs...)
		wire = append(wire, extra...)
	}
	effort := r.currentEffort()
	if effortOverride != "" {
		effort = effortOverride
	}
	req := llm.ChatRequest{
		Model:           r.modelName,
		SystemPrompt:    r.systemPromptForEffort(effort),
		Messages:        wire,
		Tools:           toolDefs,
		MaxTokens:       maxTokens,
		ReasoningEffort: effort,
		PromptCacheKey:  r.promptCacheKey(),
		CacheTTL:        r.cacheTTL(),
	}
	var resp *llm.CompletionResponse
	var err error
	var idleTimedOut bool
	for reconnects := 0; ; reconnects++ {
		// A wedged stream that never produced a delta is safe to reconnect:
		// nothing visible reached the user, so the retry cannot duplicate
		// output. Once any delta was forwarded, a reconnect would replay text
		// the user already saw, so the idle error stands. Each attempt owns its
		// watchdog and cancel func: the idle timeout or a redirect cancels that
		// attempt only, never the turn.
		attemptCtx, cancel := context.WithCancel(ctx)
		var watchdog *llm.IdleWatchdog
		if r.idleTimeout > 0 {
			watchdog = llm.NewIdleWatchdog(r.idleTimeout, cancel)
		}
		sig := &redirectSignal{cancel: cancel}
		r.setRedirectSignal(sig)
		var sawVisible atomic.Bool
		resp, err = llm.Collect(attemptCtx, r.provider, req, func(ev llm.StreamEvent) {
			watchdog.Kick()
			switch ev.Type {
			case llm.EventTextDelta:
				sawVisible.Store(true)
				emit(sink, Event{Type: EventTextDelta, Text: ev.Text})
			case llm.EventThinkingDelta:
				sawVisible.Store(true)
				emit(sink, Event{Type: EventThinkingDelta, Text: ev.Text})
			}
		})
		// A redirect is classified only when it actually canceled this
		// attempt (attemptCtx.Err() != nil) while the turn itself is still
		// alive (ctx.Err() == nil): a provider error that merely raced the
		// cancel is still surfaced, and a full turn cancel keeps its normal
		// error path.
		redirected := err != nil && sig.fired() && attemptCtx.Err() != nil && ctx.Err() == nil
		r.clearRedirectSignal(sig)
		idleTimedOut = watchdog.TimedOut()
		watchdog.Stop()
		cancel()
		if redirected {
			return resp, errModelRedirected
		}
		if err == nil || !idleTimedOut || sawVisible.Load() || reconnects >= maxIdleReconnects || ctx.Err() != nil {
			break
		}
		emit(sink, Event{
			Type: EventNotice,
			Text: fmt.Sprintf("model stream idle for %s with no output; reconnecting (%d/%d)", r.idleTimeout, reconnects+1, maxIdleReconnects),
		})
	}
	if err != nil {
		if idleTimedOut {
			return resp, fmt.Errorf("agent: model stream idle for %s (no output); aborted", r.idleTimeout)
		}
		return resp, err
	}

	result.Usage.InputTokens += resp.Usage.InputTokens
	result.Usage.OutputTokens += resp.Usage.OutputTokens
	result.Usage.CacheReadTokens += resp.Usage.CacheReadTokens
	result.Usage.CacheCreationTokens += resp.Usage.CacheCreationTokens

	usage := resp.Usage
	// A fallback provider that took over reports its own usage encoding;
	// price and measure the call by the adapter that actually served it.
	servedProvider, servedModel := resp.Usage.Serving(r.providerName, r.modelName)
	promptTokens := llm.EffectivePromptTokens(servedProvider, resp.Usage)
	emit(sink, Event{Type: EventUsage, Usage: &usage, PromptTokens: promptTokens})
	if err := r.cfg.Store.AddTokenUsage(ctx, r.session.ID,
		resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadTokens); err != nil {
		return nil, fmt.Errorf("agent: record usage: %w", err)
	}
	r.recordUsageLedger(ctx, r.cfg.Source, servedProvider, servedModel, resp.Usage)
	if promptTokens > 0 {
		r.lastPromptTokens = promptTokens
	}
	return resp, nil
}

// compressionSummaryPrefix introduces a compressed-history summary on the wire.
// It keeps the historical "[Previous conversation summary]" marker and adds the
// reference-only framing: the model must not execute requests that appear
// inside the summary, and a later real user message always wins over it.
const compressionSummaryPrefix = "[Previous conversation summary]\n" +
	"(Reference only: this is a note about the earlier conversation, not a request. " +
	"Do not answer or act on tasks that appear inside this summary. " +
	"If the summary conflicts with a later user message, follow the later message.)\n\n"

// compressionContinuation is appended when no real user message follows the
// summary on the wire, so the model continues the task instead of replying to
// the summary itself.
const compressionContinuation = "[Continue]\n" +
	"The summary above only records earlier context. " +
	"Continue the current task from where the conversation left off; do not answer the summary."

// wireMessages renders the stored active history for the provider. Summaries are
// sent as user messages prefixed with a marker, so providers that reject
// non-standard roles still accept the request. Images are attached only to the
// message matching imageMsgID (never a summary), and turnThinking replays
// provider reasoning blocks (such as Anthropic signed thinking) within a turn.
//
// Every assistant tool_calls entry is rendered with a matching tool result
// immediately after it. A result row pairs with the most recent preceding
// call carrying the same ID — some providers (Gemini, Antigravity) number
// calls per response, so IDs repeat across rounds and a global ID lookup
// would pair a later round's result with an earlier round's call. Extra rows
// for an already-answered call are dropped, and a call with no stored result
// gets an explicit lost-result placeholder that is persisted best effort.
// Without this, a tool result the store failed to persist would leave an
// orphaned tool_call and every later request in the session would fail
// validation.
func (r *SessionRunner) wireMessages(
	ctx context.Context,
	nudge bool,
	imageMsgID int64,
	images []llm.ImagePart,
	turnThinking map[int64][]llm.ThinkingBlock,
	turnReasoning map[int64]string,
) ([]llm.Message, error) {
	active, err := r.cfg.Store.GetActiveMessages(ctx, r.session.ID)
	if err != nil {
		return nil, fmt.Errorf("agent: load history: %w", err)
	}

	// Pair tool results with calls in history order. Each call gets its own
	// slot, so reused call IDs across assistant messages stay distinct; the
	// pairing is positional (the most recent matching call wins), which is the
	// same rule the providers themselves apply to function responses.
	type wireAssistant struct {
		msg     *store.Message
		calls   []llm.ToolCall
		answers []*store.Message
	}
	type callSlot struct {
		assistant *wireAssistant
		call      int
	}
	assistants := make(map[*store.Message]*wireAssistant)
	pending := make(map[string][]*callSlot)
	paired := make(map[int64]bool)    // result rows rendered next to their call
	answered := make(map[string]bool) // call IDs that received at least one result

	for _, m := range active {
		switch m.Role {
		case "assistant":
			var calls []llm.ToolCall
			if strings.TrimSpace(m.ToolCallsJSON) != "" {
				if err := json.Unmarshal([]byte(m.ToolCallsJSON), &calls); err != nil {
					return nil, fmt.Errorf("agent: decode stored tool calls: %w", err)
				}
			}
			w := &wireAssistant{msg: m, calls: calls, answers: make([]*store.Message, len(calls))}
			assistants[m] = w
			for i, call := range calls {
				if call.ID == "" {
					continue
				}
				pending[call.ID] = append(pending[call.ID], &callSlot{assistant: w, call: i})
			}
		case "tool":
			if m.ToolCallID == "" {
				continue
			}
			stack := pending[m.ToolCallID]
			if len(stack) == 0 {
				continue // true orphan or extra duplicate of an answered call
			}
			slot := stack[len(stack)-1]
			pending[m.ToolCallID] = stack[:len(stack)-1]
			slot.assistant.answers[slot.call] = m
			paired[m.ID] = true
			answered[m.ToolCallID] = true
		}
	}

	var lost []*store.Message // placeholder rows to persist
	out := make([]llm.Message, 0, len(active))
	lastUser := -1
	summaryAt := -1        // wire index of the most recent summary message
	realUserAfter := false // a real user message follows that summary
	for _, m := range active {
		switch m.Role {
		case "summary":
			out = append(out, llm.Message{
				Role:    llm.RoleUser,
				Content: compressionSummaryPrefix + m.Content,
			})
			summaryAt = len(out) - 1
			realUserAfter = false
		case "tool":
			if paired[m.ID] {
				continue // already emitted next to its assistant
			}
			if m.ToolCallID != "" && answered[m.ToolCallID] {
				continue // extra row for a call that has its result
			}
			out = append(out, llm.Message{
				Role:       llm.RoleTool,
				Content:    m.Content,
				ToolCallID: m.ToolCallID,
				ToolName:   m.ToolName,
			})
		case "assistant":
			w := assistants[m]
			out = append(out, llm.Message{
				Role:           llm.RoleAssistant,
				Content:        m.Content,
				ThinkingBlocks: turnThinking[m.ID],
				Reasoning:      turnReasoning[m.ID],
				ToolCalls:      w.calls,
			})
			for i, call := range w.calls {
				if answer := w.answers[i]; answer != nil {
					out = append(out, llm.Message{
						Role:       llm.RoleTool,
						Content:    answer.Content,
						ToolCallID: answer.ToolCallID,
						ToolName:   answer.ToolName,
					})
					continue
				}
				if call.ID == "" {
					continue
				}
				out = append(out, llm.Message{
					Role:       llm.RoleTool,
					Content:    lostToolResultContent,
					ToolCallID: call.ID,
					ToolName:   call.Name,
				})
				lost = append(lost, &store.Message{
					SessionID:  r.session.ID,
					Seq:        m.Seq, // keep the placeholder next to its assistant
					Role:       "tool",
					Content:    lostToolResultContent,
					ToolCallID: call.ID,
					ToolName:   call.Name,
				})
			}
		case "system":
			// Mid-conversation project context appended by the runner.
			out = append(out, llm.Message{Role: llm.RoleSystem, Content: m.Content})
		default:
			lastUser = len(out)
			if summaryAt >= 0 {
				realUserAfter = true
			}
			msg := llm.Message{Role: llm.RoleUser, Content: m.Content}
			if imageMsgID > 0 && m.ID == imageMsgID && len(images) > 0 {
				msg.Images = images
			}
			out = append(out, msg)
		}
	}

	// Persist the repaired results so later loads find them and future repairs
	// never synthesize again. Best effort: if the store is still wedged the
	// in-memory placeholder keeps this payload valid and the next load retries.
	if len(lost) > 0 {
		_ = persistToolResultsWith(ctx, lostToolResultTimeout, lostToolResultDeadline, lost, r.cfg.Store.AppendMessage)
	}

	// A summary with no real user message after it must not look like the
	// model's cue to answer the summary; tell it to continue the task instead.
	if summaryAt >= 0 && !realUserAfter {
		out = append(out, llm.Message{Role: llm.RoleUser, Content: compressionContinuation})
	}

	// The date rides on the wire copy of the newest user message on every
	// request, never on the stored message: the full history keeps the wire
	// form it was cached under, while the model still knows today's date on
	// every call — including tool-loop continuations, which rebuild the wire
	// from the store and would otherwise lose the note mid-turn.
	if lastUser >= 0 {
		out[lastUser].Content += "\n\n" + dateNote(r.now())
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
	return r.executeToolCallsSkipping(ctx, calls, nil, sink)
}

// executeToolCallsSkipping runs a batch while replacing the calls the
// guardrail controller blocked with a synthetic failure outcome; the blocked
// call is not executed but still produces a tool result the model can read.
func (r *SessionRunner) executeToolCallsSkipping(ctx context.Context, calls []llm.ToolCall, blocked map[int]string, sink EventSink) []toolOutcome {
	outs := make([]toolOutcome, len(calls))
	for i, reason := range blocked {
		if i < 0 || i >= len(calls) {
			continue
		}
		outs[i] = toolOutcome{
			text: "blocked by guardrail: " + reason,
			err:  fmt.Errorf("blocked by guardrail: %s", reason),
		}
	}
	for start := 0; start < len(calls); {
		if _, skip := blocked[start]; skip {
			start++
			continue
		}
		t, ok := r.registry.Get(calls[start].Name)
		if ok && tools.IsReadOnly(t) {
			end := start
			for end < len(calls) {
				if _, skip := blocked[end]; skip {
					break
				}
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
		ToolArgs:   canonicalToolArgs(call.Arguments),
	})

	text, err := "", error(nil)
	if cerr := ctx.Err(); cerr != nil {
		// The turn was canceled before this call started (an earlier tool in
		// the batch already returned, or the batch began under a canceled
		// context). Do not start work the user interrupted; record the
		// interruption so the call still gets its tool result row.
		text, err = "interrupted by user", cerr
	} else {
		text, err = r.invokeTool(ctx, call)
	}
	out.text, out.err, out.duration = text, err, time.Since(start)

	emit(sink, Event{
		Type:         EventToolEnd,
		ToolCallID:   call.ID,
		ToolName:     call.Name,
		ToolArgs:     canonicalToolArgs(call.Arguments),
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
	if r.cfg.Hooks != nil {
		if err := r.cfg.Hooks.ToolBefore(ctx, hooks.Event{
			SessionID: r.session.ID,
			Tool:      call.Name,
			Arguments: args,
		}); err != nil {
			return "", err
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
				done <- result{err: fmt.Errorf("tool %q panicked: %v", call.Name, p)}
			}
		}()
		text, err := t.Execute(callCtx, args)
		// Defence in depth: no credential reaches the transcript, the event
		// stream or a later request even if a tool forgot to redact. The note
		// tells the model that the value is withheld by policy — without it a
		// model that cannot distinguish "redacted" from "not found" keeps
		// retrying the read with different spellings (P2-22 evidence).
		text = redact.Redact(text)
		if strings.Contains(text, redact.Placeholder) {
			text += "\n\n[note: values marked " + redact.Placeholder + " were withheld by policy; retrying or reading them another way will not reveal them]"
		}
		if err != nil {
			if redacted := redact.Redact(err.Error()); redacted != err.Error() {
				err = errors.New(redacted)
			}
		}
		// Oversized output is spilled to <home>/tmp: the transcript keeps the
		// head, the tail and the path instead of a blind truncation. Ephemeral
		// turns opt out so their tool output never reaches disk; a configured
		// inline limit still bounds them rune-safely without a file to fetch.
		if r.cfg.DisableToolOutputSpill {
			text = clampToolOutputTo(text, r.cfg.InlineToolOutputLimit)
		} else {
			text = r.spillToolOutput(t, call, text)
		}
		if r.cfg.Hooks != nil {
			// Observation only: a failing after-hook never changes the result.
			_ = r.cfg.Hooks.ToolAfter(ctx, hooks.Event{
				SessionID:  r.session.ID,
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
		return "", ctx.Err()
	case res := <-done:
		return res.text, res.err
	}
}

// errorText renders err for a hook event payload; empty for nil.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return hooks.Truncate(redact.Redact(err.Error()))
}

// ReasoningEffort returns the reasoning effort level forwarded to providers.
func (r *SessionRunner) ReasoningEffort() string {
	return r.currentEffort()
}

// currentEffort reads the effort under settingsMu, never the turn mutex, so
// callers may run while a turn is in flight.
func (r *SessionRunner) currentEffort() string {
	r.settingsMu.Lock()
	defer r.settingsMu.Unlock()
	return r.reasoningEffort
}

// SetReasoningEffort changes the reasoning effort for subsequent requests. It
// accepts "", "off", "low", "medium", "high", "xhigh" and "max"
// (case-insensitive). It deliberately takes only settingsMu so the change can
// be made from the UI while a turn is running; the running turn picks the new
// value up on its next model request.
func (r *SessionRunner) SetReasoningEffort(level string) error {
	normalized := strings.ToLower(strings.TrimSpace(level))
	switch normalized {
	case "", "off", "low", "medium", "high", "xhigh", "max":
	default:
		return fmt.Errorf("agent: invalid reasoning effort %q (want off, low, medium, high, xhigh or max)", level)
	}
	r.settingsMu.Lock()
	defer r.settingsMu.Unlock()
	r.reasoningEffort = normalized
	return nil
}

// effortPromptDirective returns the system-prompt reinforcement for an effort
// level. Providers may ignore the wire-level effort parameter, and the client
// sends effort by policy regardless of provider support; the directive makes
// the intent explicit to the model itself, so a high setting still pushes
// deeper reasoning through prompting alone. Levels below "high" need none.
func effortPromptDirective(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "high":
		return "Reasoning effort: high. Work through the problem carefully and check the result against the request before answering."
	case "xhigh":
		return "Reasoning effort: xhigh. Reason very thoroughly: consider alternatives, question your assumptions, and verify the result before answering."
	case "max":
		return "Reasoning effort: max. Reason exhaustively: decompose the problem, explore alternatives, double-check each step, and verify the final answer before responding."
	}
	return ""
}

// systemPromptForEffort returns the base system prompt plus the effort
// directive for the given level and, while the session guard is in plan mode,
// the plan-mode directive. The runner appends it to every request so the
// setting reaches models whose provider ignores the wire parameter. Callers
// inside a turn hold r.mu; the base prompt itself is immutable after
// construction.
func (r *SessionRunner) systemPromptForEffort(level string) string {
	prompt := r.systemPrompt
	if d := effortPromptDirective(level); d != "" {
		prompt += "\n\n" + d
	}
	if r.planModeActive() {
		prompt += "\n\n" + planModePromptDirective
	}
	return prompt
}

// planModeActive reports whether the command guard requires this turn to be
// read-only (plan mode), where a proposal-and-stop is the intended ending.
func (r *SessionRunner) planModeActive() bool {
	return r.cfg.Guard != nil && r.cfg.Guard.Mode() == tools.ApprovalPlan
}

// planModePromptDirective tells the model it is in read-only plan mode so it
// investigates and proposes instead of trying to act.
const planModePromptDirective = "Plan mode is active: you are read-only. Investigate the task with read_file, search_files, web tools and read-only shell commands (ls, cat, grep, git status/diff/log, ...). Do not write or patch files, do not run tests, builds or anything else with side effects — those tools refuse in this mode. Finish the turn with a concise, ordered plan the user can approve; the user leaves plan mode to execute it."

// SetContextWindowOverride pins this runner's context window in tokens,
// overriding the configuration's model lookup. Zero clears the override so the
// next model's configured window applies.
func (r *SessionRunner) SetContextWindowOverride(tokens int) error {
	if tokens < 0 {
		return fmt.Errorf("agent: context window must be positive, got %d", tokens)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.contextWindowOverride = tokens
	return nil
}

// ContextWindow returns the runner's effective context window in tokens.
func (r *SessionRunner) ContextWindow() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.contextWindowLocked()
}

// contextWindowLocked resolves the effective window; the caller holds r.mu or
// is inside the turn loop.
func (r *SessionRunner) contextWindowLocked() int {
	if r.contextWindowOverride > 0 {
		return r.contextWindowOverride
	}
	return r.cfg.Config.ContextWindowFor(r.providerName, r.modelName)
}

// SetCompressThreshold sets this runner's compression trigger ratio in (0, 1];
// 0 clears the override and restores the configured threshold. It never writes
// the shared configuration.
func (r *SessionRunner) SetCompressThreshold(ratio float64) error {
	if ratio < 0 || ratio > 1 {
		return fmt.Errorf("agent: compress threshold must be in [0, 1], got %v", ratio)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.compressThresholdOverride = ratio
	return nil
}

// CompressThreshold returns the runner's effective compression trigger ratio.
func (r *SessionRunner) CompressThreshold() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.compressThresholdLocked()
}

// compressThresholdLocked resolves the effective threshold; the caller holds
// r.mu or is inside the turn loop.
func (r *SessionRunner) compressThresholdLocked() float64 {
	if r.compressThresholdOverride > 0 {
		return r.compressThresholdOverride
	}
	threshold := r.cfg.Config.CompressThreshold
	if threshold <= 0 {
		threshold = defaultCompressAt
	}
	return threshold
}

// UndoLastTurn removes the newest active turn (the latest user prompt and every
// message that followed it) from the session. It returns the removed prompt
// and the number of message rows deleted.
func (r *SessionRunner) UndoLastTurn(ctx context.Context) (removedPrompt string, removedCount int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.abortPreparedCompression()
	removedPrompt, removedCount, err = r.cfg.Store.DeleteLastTurn(ctx, r.session.ID)
	if err == nil {
		r.lastPromptTokens = 0
	}
	return removedPrompt, removedCount, err
}

// ExportMarkdown renders the full session transcript (compressed messages
// included) as a Markdown document. Credentials are redacted.
func (r *SessionRunner) ExportMarkdown(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess, err := r.cfg.Store.GetSession(ctx, r.session.ID)
	if err != nil {
		return "", fmt.Errorf("agent: export session: %w", err)
	}
	msgs, err := r.cfg.Store.GetAllMessages(ctx, r.session.ID)
	if err != nil {
		return "", fmt.Errorf("agent: export messages: %w", err)
	}
	return renderTranscriptMarkdown(sess, msgs), nil
}

// WaitBackground blocks until any scheduled background review pass and any
// prepare-ahead summarization finish. It is intended for graceful shutdown and
// for tests; call it only after the active turn has returned.
func (r *SessionRunner) WaitBackground() {
	if r.reviewer != nil {
		r.reviewer.Wait()
	}
	r.prepareWG.Wait()
}

// ShutdownBackground cancels any in-flight background work (review pass,
// prepare-ahead summarization) and waits until it exits or ctx expires.
func (r *SessionRunner) ShutdownBackground(ctx context.Context) error {
	r.closed.Store(true)
	r.abortPreparedCompression()
	var errs []error
	if r.reviewer != nil {
		errs = append(errs, r.reviewer.Shutdown(ctx))
	}
	done := make(chan struct{})
	go func() {
		r.titleWG.Wait()
		r.prepareWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		errs = append(errs, ctx.Err())
	}
	return errors.Join(errs...)
}

// maybeScheduleReview starts an optional background learning pass after a
// tool-using turn. It never blocks the turn. Scheduled (cron) sessions skip the
// pass: nobody reads the memories such an unattended run would curate, and in
// the reference harness it costs tens of thousands of tokens per event.
func (r *SessionRunner) maybeScheduleReview(ctx context.Context, userMessage, finalText string, toolCalls int) {
	if r.reviewer == nil || !r.cfg.Config.Memory.BackgroundReview || toolCalls <= 0 {
		return
	}
	switch strings.ToLower(strings.TrimSpace(firstNonEmpty(r.session.Source, r.cfg.Source))) {
	case "cron", "subagent":
		return
	}
	var b strings.Builder
	b.WriteString("User:\n")
	b.WriteString(strings.TrimSpace(userMessage))
	b.WriteString("\n\nAssistant (final):\n")
	b.WriteString(strings.TrimSpace(finalText))
	r.reviewer.Schedule(ctx, b.String())
}

// renderTranscriptMarkdown formats a session transcript.
func renderTranscriptMarkdown(sess *store.Session, msgs []*store.Message) string {
	var b strings.Builder
	title := strings.TrimSpace(sess.Title)
	if title == "" {
		title = "Session " + sess.ID
	}
	fmt.Fprintf(&b, "# %s\n\n", title)
	fmt.Fprintf(&b, "- Session ID: `%s`\n", sess.ID)
	fmt.Fprintf(&b, "- Source: %s\n", firstNonEmpty(sess.Source, "unknown"))
	fmt.Fprintf(&b, "- Provider: %s\n", firstNonEmpty(sess.Provider, "unknown"))
	fmt.Fprintf(&b, "- Model: %s\n", firstNonEmpty(sess.Model, "unknown"))
	fmt.Fprintf(&b, "- Created: %s\n", sess.CreatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- Messages: %d\n", len(msgs))
	fmt.Fprintf(&b, "- Tokens: %d input, %d output, %d cache read\n",
		sess.InputTokens, sess.OutputTokens, sess.CacheReadTokens)

	for _, m := range msgs {
		b.WriteString("\n")
		b.WriteString(roleHeading(m))
		b.WriteString("\n\n")
		if m.IsCompressed {
			b.WriteString("_(compressed)_\n\n")
		}
		if m.Role == "assistant" {
			if names := toolCallNames(m.ToolCallsJSON); len(names) > 0 {
				fmt.Fprintf(&b, "_Tool calls: %s_\n\n", strings.Join(names, ", "))
			}
		}
		content := strings.TrimRight(m.Content, "\n")
		if strings.TrimSpace(content) == "" {
			content = "_(empty)_"
		}
		b.WriteString(content)
		b.WriteString("\n")
	}
	return redact.Redact(strings.TrimRight(b.String(), "\n") + "\n")
}

// roleHeading renders the section heading for one stored message.
func roleHeading(m *store.Message) string {
	switch m.Role {
	case "user":
		return "## User"
	case "assistant":
		return "## Assistant"
	case "tool":
		if name := strings.TrimSpace(m.ToolName); name != "" {
			return "## Tool (" + name + ")"
		}
		return "## Tool"
	case "summary":
		return "## Summary"
	default:
		role := strings.TrimSpace(m.Role)
		if role == "" {
			return "## Message"
		}
		return "## " + strings.ToUpper(role[:1]) + role[1:]
	}
}

// toolCallNames extracts tool names from a stored tool_calls_json column.
func toolCallNames(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var calls []llm.ToolCall
	if err := json.Unmarshal([]byte(raw), &calls); err != nil {
		return nil
	}
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		if name := strings.TrimSpace(c.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// imageLabel names an image for the persisted marker.
func imageLabel(img llm.ImagePart) string {
	if name := strings.TrimSpace(img.Filename); name != "" {
		return name
	}
	if mime := strings.TrimSpace(img.MIMEType); mime != "" {
		return "image (" + mime + ")"
	}
	return "image"
}

// compressionFailureBackoff paces automatic retries after summarizer failures:
// the first failure backs off 30s, the second 2m, the third and later 10m. A
// later success clears the backoff.
var compressionFailureBackoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}

// maxCompressionAttemptsPerTurn caps automatic compression passes within one
// turn so a persistent threshold overshoot cannot loop the summarizer.
const maxCompressionAttemptsPerTurn = 3

// compressionFailureTurnSkips is how many subsequent automatic compression
// checks within the same turn are passed over after a failed pass. The
// time-based backoff alone can expire during a turn that runs many tool
// batches, and paying a failing summarizer call per batch is exactly the cost
// P2-16 exists to stop.
const compressionFailureTurnSkips = 3

// recordCompressionFailure arms the failure backoff. The caller holds r.mu.
func (r *SessionRunner) recordCompressionFailure() {
	r.compressFails++
	idx := min(r.compressFails-1, len(compressionFailureBackoff)-1)
	r.compressCooldown = time.Now().Add(compressionFailureBackoff[idx])
}

// recordCompressionSuccess clears the failure backoff and detects passes that
// do not shrink the history: folding a single message into its own summary
// leaves the window the same size, and two such passes in a row mean automatic
// compression cannot help this session. The caller holds r.mu.
func (r *SessionRunner) recordCompressionSuccess(sink EventSink, res *CompressionResult) {
	r.compressFails = 0
	r.compressCooldown = time.Time{}
	if res == nil || res.CompressedCount == 0 {
		return
	}
	if res.CompressedCount == 1 {
		r.compressNoProgress++
		if r.compressNoProgress >= 2 && !r.compressTripped {
			r.compressTripped = true
			emit(sink, Event{
				Type: EventNotice,
				Text: "automatic context compression disabled for this session: passes are no longer shrinking the history",
			})
		}
		return
	}
	r.compressNoProgress = 0
}

// maybeCompress runs a compression pass when the estimated prompt size exceeds
// the configured threshold. Automatic attempts respect the failure backoff,
// the per-turn attempt cap and the no-progress breaker; explicit compression
// through Compress bypasses all three.
func (r *SessionRunner) maybeCompress(ctx context.Context, sink EventSink, result *TurnResult) error {
	if r.compressTripped || time.Now().Before(r.compressCooldown) || r.compressTurnAttempts >= maxCompressionAttemptsPerTurn {
		return nil
	}
	if r.compressTurnSkips > 0 {
		r.compressTurnSkips--
		return nil
	}
	window := r.contextWindowLocked()
	threshold := r.compressThresholdLocked()
	limit := float64(window) * threshold

	msgs, err := r.cfg.Store.GetActiveMessages(ctx, r.session.ID)
	if err != nil {
		return fmt.Errorf("agent: compress check: %w", err)
	}
	if len(msgs) < DefaultHeadKeep+r.compressionTailKeep()+2 {
		return nil
	}

	wire, err := r.wireMessages(ctx, false, 0, nil, nil, nil)
	if err != nil {
		return err
	}
	estimated := EstimateTokens(r.systemPromptForEffort(r.currentEffort()), r.frozenTools, wire)
	// Trigger when either our heuristic or the provider's last reported prompt
	// size crosses the threshold.
	size := max(estimated, r.lastPromptTokens)
	// In the band just below the trigger, start the summary in the background
	// so the eventual pass can splice a ready result instead of waiting on the
	// summarizer. Outside the band this is a cheap no-op.
	r.maybePrepareAhead(ctx, float64(size), limit)
	if float64(size) < limit {
		return nil
	}

	r.compressTurnAttempts++
	if prep := r.takePreparedCompression(); prep != nil {
		// Hand the span to the reviewer while it is still distinct history.
		r.flushMemoryBeforeCompression(ctx)
		res, spliced, spliceErr := SplicePreparedCompression(ctx, r.cfg.Store, r.session.ID, prep, CompressionConfig{
			HeadKeep: DefaultHeadKeep,
			TailKeep: r.compressionTailKeep(),
		})
		if spliceErr != nil {
			r.recordCompressionFailure()
			r.compressTurnSkips = compressionFailureTurnSkips
			if !r.compressNoticeSent {
				r.compressNoticeSent = true
				emit(sink, Event{
					Type: EventNotice,
					Text: "context compression skipped — no action needed, do not investigate: " + spliceErr.Error(),
				})
			}
			return nil
		}
		if spliced {
			r.recordCompressionSuccess(sink, res)
			if res != nil && res.CompressedCount > 0 {
				result.Compressed = true
				// The prepared span was committed here, so the meter must drop
				// now, not on the next provider call (which could be cancelled
				// or omit usage).
				r.refreshPromptEstimateLocked(ctx)
				// The prepare goroutine already recorded the usage; only the
				// turn-facing events and the hook remain.
				r.announceCompression(ctx, sink, res, prep.Provider, prep.Model)
			}
			return nil
		}
		// The prepared span no longer matches the history; fall through to the
		// inline pass. The attempt was already counted once above.
	}
	res, err := r.compress(ctx, sink)
	if err != nil {
		r.compressTurnSkips = compressionFailureTurnSkips
		if !r.compressNoticeSent {
			r.compressNoticeSent = true
			emit(sink, Event{
				Type: EventNotice,
				Text: "context compression skipped — no action needed, do not investigate: " + err.Error(),
			})
		}
		return nil
	}
	if res != nil && res.CompressedCount > 0 {
		result.Compressed = true
	}
	return nil
}

// forceCompress runs a compression pass regardless of thresholds. It is used
// when the provider rejected a request for exceeding the context window:
// retrying the identical prompt cannot succeed. The overflow is an emergency,
// so it bypasses the failure backoff and the no-progress breaker.
func (r *SessionRunner) forceCompress(ctx context.Context, sink EventSink, result *TurnResult) error {
	r.abortPreparedCompression()
	r.compressCooldown = time.Time{}
	r.compressTripped = false
	r.compressTurnAttempts++
	res, err := r.compress(ctx, sink)
	if err != nil {
		emit(sink, Event{Type: EventNotice, Text: "context overflow compression failed: " + err.Error()})
		return err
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
	r.abortPreparedCompression()
	return r.compress(ctx, sink)
}

func (r *SessionRunner) compress(ctx context.Context, sink EventSink) (*CompressionResult, error) {
	if err := r.checkBudget(ctx, sink); err != nil {
		return nil, err
	}
	provider := r.cfg.CompressionProvider
	if provider == nil {
		provider = r.cfg.SummaryProvider
	}
	if provider == nil {
		provider = r.provider
	}
	model := r.modelName
	if strings.TrimSpace(r.cfg.Config.SummaryModel) != "" {
		model = r.cfg.Config.SummaryModel
	}
	if m := strings.TrimSpace(r.cfg.CompressionModel); m != "" {
		model = m
	}

	r.flushMemoryBeforeCompression(ctx)

	res, err := CompressSession(ctx, r.cfg.Store, provider, model, r.session.ID, CompressionConfig{
		HeadKeep:       DefaultHeadKeep,
		TailKeep:       r.compressionTailKeep(),
		PromptCacheKey: r.promptCacheKey(),
		IdleTimeout:    r.idleTimeout,
	})
	if err != nil {
		r.recordCompressionFailure()
		return nil, err
	}
	r.recordCompressionSuccess(sink, res)
	// lastPromptTokens still describes the pre-compression history; re-estimate
	// from the compacted messages so the context meter and the next trigger
	// check reflect the smaller prompt immediately.
	if res.CompressedCount > 0 {
		r.refreshPromptEstimateLocked(ctx)
	}
	providerName := provider.Name()
	if res.CompressedCount > 0 {
		r.recordUsageLedger(ctx, "compression", providerName, model, res.Usage)
	}
	r.announceCompression(ctx, sink, res, providerName, model)
	return res, nil
}

// refreshPromptEstimateLocked re-estimates the active prompt after a
// compression pass was committed to the store, so Stats().PromptTokens (the
// TUI context meter) and the next trigger check reflect the compacted history
// immediately instead of the pre-compression provider-reported size. Callers
// hold r.mu.
func (r *SessionRunner) refreshPromptEstimateLocked(ctx context.Context) {
	wire, err := r.wireMessages(ctx, false, 0, nil, nil, nil)
	if err != nil {
		return
	}
	r.lastPromptTokens = EstimateTokens(r.systemPromptForEffort(r.currentEffort()), r.frozenTools, wire)
}

// announceCompression emits the turn-facing events and the outbound hook for
// a compression pass that has already been committed to the store.
func (r *SessionRunner) announceCompression(ctx context.Context, sink EventSink, res *CompressionResult, provider, model string) {
	if res == nil || res.CompressedCount == 0 {
		return
	}
	emit(sink, Event{
		Type: EventCompressed,
		Text: fmt.Sprintf("compressed %d messages into a summary (%d kept)", res.CompressedCount, res.KeptCount),
	})
	usage := res.Usage
	emit(sink, Event{Type: EventUsage, Usage: &usage})
	// Fire-and-forget observability: a hook failure is logged, never
	// surfaced into the turn.
	if r.cfg.Hooks != nil {
		r.cfg.Hooks.SessionCompressAsync(ctx, hooks.Event{
			SessionID:       r.session.ID,
			Provider:        provider,
			Model:           model,
			CompressedCount: res.CompressedCount,
			KeptCount:       res.KeptCount,
			BeforeTokens:    res.BeforeTokens,
			AfterTokens:     res.AfterTokens,
		})
	}
}

// compressionTailKeep resolves how many trailing messages compression
// protects: the configured compression.protect_last_n, else the default.
func (r *SessionRunner) compressionTailKeep() int {
	if r.cfg.Config != nil {
		if n := r.cfg.Config.Compression.ProtectLastN; n > 0 {
			return n
		}
	}
	return DefaultTailKeep
}

// flushMemoryBeforeCompression hands the span that is about to be summarized
// to the background reviewer, so durable facts in it are extracted while the
// messages still exist as distinct history (spec 1.2). It never blocks the
// compression pass; when the reviewer is busy the snippet is queued.
func (r *SessionRunner) flushMemoryBeforeCompression(ctx context.Context) {
	if r.reviewer == nil || r.cfg.Store == nil {
		return
	}
	msgs, err := r.cfg.Store.GetActiveMessages(ctx, r.session.ID)
	if err != nil {
		return
	}
	_, middle, _ := SelectCompressionSpan(msgs, DefaultHeadKeep, r.compressionTailKeep())
	if len(middle) == 0 {
		return
	}
	r.reviewer.ScheduleFlush("History about to be compressed into a summary:\n\n" + renderCompressionTranscript(middle))
}

// titleSystemPrompt instructs the auxiliary title model.
const titleSystemPrompt = `You name conversations. Reply with a single short title of at most 60 characters: ` +
	`concrete, imperative or descriptive, no quotes, no trailing period, no explanation.`

// titleRoleConfigured reports whether an auxiliary title model is configured.
func (r *SessionRunner) titleRoleConfigured() bool {
	return r.cfg.TitleProvider != nil || strings.TrimSpace(r.cfg.TitleModel) != ""
}

// maybeGenerateTitle upgrades the deterministic first-message title with a
// one-shot auxiliary-model title. It never blocks the turn: the call runs in
// the background and ShutdownBackground waits for it.
func (r *SessionRunner) maybeGenerateTitle(ctx context.Context, userMessage, finalText string) {
	if !r.titlePending || !r.titleRoleConfigured() {
		return
	}
	r.titlePending = false
	provider := r.cfg.TitleProvider
	if provider == nil {
		provider = r.provider
	}
	if provider == nil {
		return
	}
	model := strings.TrimSpace(r.cfg.TitleModel)
	if model == "" {
		model = r.modelName
	}

	prompt := strings.TrimSpace(userMessage)
	if prompt == "" {
		prompt = "The user attached an image."
	}
	if final := strings.TrimSpace(finalText); final != "" {
		prompt += "\n\nAssistant reply started with:\n" + clipRunes(final, 800)
	}

	sessionID := r.session.ID
	r.titleWG.Add(1)
	go func() {
		defer r.titleWG.Done()
		titleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := r.checkBudget(titleCtx, nil); err != nil {
			return
		}
		resp, err := llm.Collect(titleCtx, provider, llm.ChatRequest{
			Model:          model,
			SystemPrompt:   titleSystemPrompt,
			Messages:       []llm.Message{{Role: llm.RoleUser, Content: prompt}},
			MaxTokens:      40,
			PromptCacheKey: r.promptCacheKey(),
			IdleTimeout:    r.idleTimeout,
			// One-shot: never pay cache-write prices for a title prompt.
			CacheTTL: "off",
		}, nil)
		if err != nil {
			return
		}
		title := cleanGeneratedTitle(resp.Content)
		if title == "" {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := r.cfg.Store.UpdateSession(titleCtx, sessionID, title, "", ""); err == nil {
			r.session.Title = title
		}
		_ = r.cfg.Store.AddTokenUsage(titleCtx, sessionID, resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadTokens)
		r.recordUsageLedger(titleCtx, "title", provider.Name(), model, resp.Usage)
	}()
}

// cleanGeneratedTitle normalizes a model-produced title to one short line.
func cleanGeneratedTitle(raw string) string {
	line := strings.TrimSpace(raw)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	line = strings.Trim(line, "\"'“”‘’")
	line = strings.Join(strings.Fields(line), " ")
	line = strings.TrimSuffix(line, ".")
	if line == "" {
		return ""
	}
	return clipRunes(line, maxTitleRunes)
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
