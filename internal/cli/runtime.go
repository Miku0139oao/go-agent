package cli

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/auth"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/cron"
	"github.com/Miku0139oao/go-agent/internal/curator"
	"github.com/Miku0139oao/go-agent/internal/embeddings"
	"github.com/Miku0139oao/go-agent/internal/hooks"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/mcp"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// mcpConnectTimeout bounds the background MCP connection phase. Startup never
// waits for it; sessions can begin while servers are still connecting.
const mcpConnectTimeout = 30 * time.Second

// profileMCPConnectTimeout bounds a routed profile's synchronous MCP connect:
// the first turn must already see the profile's tools, so the load waits, but
// never longer than this.
const profileMCPConnectTimeout = 10 * time.Second

// RuntimeRole selects how a runtime is loaded. RolePrimary is the full
// process-wide runtime every front end loads. RoleProfile is a routed
// profile's runtime: it never runs background services (curator, embeddings
// indexer, retention loop), connects MCP synchronously within a bounded
// budget, works in <home>/workspace and holds the home's runtime lock.
type RuntimeRole int

const (
	// RolePrimary is the full runtime (the zero value, so existing callers are
	// unchanged).
	RolePrimary RuntimeRole = iota
	// RoleProfile is a lazily loaded routed profile.
	RoleProfile
)

// Runtime is the shared, process-wide state every CLI front end needs: the
// loaded configuration, the home paths, the SQLite store, memory/skills, the
// MCP connections and the chat provider.
//
// A Runtime owns the store and MCP manager; call Close when done.
type Runtime struct {
	HomeDir string
	WorkDir string
	Cfg     *config.Config
	Paths   config.Paths
	// Profile is the active profile name recorded in the usage ledger.
	Profile string
	// Env resolves environment values for this home: the real process
	// environment first, then this home's parsed .env (which is never exported
	// into the process environment). All credential lookups and every spawned
	// child process environment go through it.
	Env *config.EnvResolver

	Store         *store.Store
	Memory        *memory.Store
	SkillsLoader  *skills.Loader
	SkillsManager *skills.Manager
	MCP           *mcp.Manager
	// Curator runs background skills curation (startup/idle triggers). Nil
	// unless a trigger is enabled.
	Curator *curator.Curator
	// AuthStore holds subscription OAuth credentials under <home>/auth.
	AuthStore *auth.Store
	// Hooks runs the configured lifecycle hooks. Nil when none are configured.
	Hooks *hooks.Runner

	// HomeLock holds the single-instance lock of a profile home (nil for the
	// primary home, which is deliberately shared with the CLI). Close releases
	// it after the store closes.
	HomeLock *config.HomeLock

	// Embeddings holds the semantic-recall service (HTTP client, hybrid
	// searcher, background indexer). Nil unless embeddings.enabled is set.
	Embeddings *embeddings.Service

	Provider        llm.Provider
	SummaryProvider llm.Provider

	// Auxiliary role overrides. A nil provider means "use the main provider";
	// an empty model means "use the main model" (compression: summary_model
	// first when set).
	CompressionProvider llm.Provider
	CompressionModel    string
	TitleProvider       llm.Provider
	TitleModel          string
	ReviewProvider      llm.Provider
	ReviewModel         string
	BTWProvider         llm.Provider
	BTWModel            string

	// ExecBackend routes terminal execution. It is nil in local mode, a Docker
	// backend for sandbox.backend=docker, and an SSH backend (remote host,
	// terminal-only) for sandbox.backend=ssh.
	ExecBackend tools.ExecBackend

	// Warnings holds non-fatal startup problems (MCP servers that failed,
	// ...) for the caller to print.
	warnMu   sync.Mutex
	Warnings []string

	// mcpReady is closed when the startup MCP connection phase has finished
	// (nil when MCP loading was skipped or no eager servers exist). It is
	// written by connectMCP/connectMCPBlocking during LoadRuntime, before the
	// Runtime is returned, and only read by WaitMCPReady afterwards.
	mcpReady chan struct{}

	procMu       sync.Mutex
	procManagers []*tools.ProcessManager

	runnerMu sync.Mutex
	runners  []*agent.SessionRunner
	// runnerPM maps a live runner to the per-session ProcessManager that
	// BuildRegistry created for it. Long-lived sessions (gateway, TUI) keep it
	// until Close; short-lived ones (mcp, cron, webhook) hand it back through
	// releaseRunner so a per-request session does not accumulate a process
	// manager for the life of the process.
	runnerPM map[*agent.SessionRunner]*tools.ProcessManager

	// gatewaySendTools, when set, supplies per-session tools that need the
	// gateway's live platform adapters (send_message). Only the gateway
	// command installs it; standalone TUI/ACP processes have no adapters and
	// leave it nil. It is set once at startup before any session runs.
	gatewaySendTools func(workDir string) []tools.Tool

	// closeMu guards closed, making Close idempotent: commands defer Close
	// and the gateway's shutdown path also closes explicitly with its own
	// deadline.
	closeMu sync.Mutex
	closed  bool
}

// SetGatewaySendToolProvider installs the provider for gateway-backed send
// tools. The gateway command sets it after its adapters are registered; with
// no provider, sessions simply lack the tool (a CLI session could not send
// anyway).
func (rt *Runtime) SetGatewaySendToolProvider(f func(workDir string) []tools.Tool) {
	rt.gatewaySendTools = f
}

func (rt *Runtime) addWarning(msg string) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	rt.warnMu.Lock()
	rt.Warnings = append(rt.Warnings, msg)
	rt.warnMu.Unlock()
}

// WarningsSnapshot returns a copy of the recorded warnings. Background work
// (MCP connection attempts) may append concurrently, so callers must not read
// the Warnings field directly.
func (rt *Runtime) WarningsSnapshot() []string {
	rt.warnMu.Lock()
	defer rt.warnMu.Unlock()
	return append([]string(nil), rt.Warnings...)
}

// modelPrices converts budget.prices for the pricing table.
func (rt *Runtime) modelPrices() map[string]llm.ModelPrice {
	if rt.Cfg == nil {
		return nil
	}
	return agent.PriceOverrides(rt.Cfg.Budget.Prices)
}

// recordUsage appends one auxiliary API call (subagent and similar) to the
// usage ledger, attributed to the session that incurred it so the session USD
// limit counts it. A usage stamped by a fallback provider is recorded (and
// priced) under the adapter that actually served it. Failures are ignored:
// accounting never breaks the work.
func (rt *Runtime) recordUsage(source, sessionID, provider, model string, usage llm.Usage) {
	if rt.Store == nil {
		return
	}
	provider, model = usage.Serving(provider, model)
	_ = rt.Store.RecordUsage(context.Background(), store.UsageEntry{
		Profile:          rt.Profile,
		Source:           source,
		SessionID:        sessionID,
		Provider:         provider,
		Model:            model,
		Credential:       usage.Credential,
		InputTokens:      usage.InputTokens,
		OutputTokens:     usage.OutputTokens,
		CacheReadTokens:  usage.CacheReadTokens,
		CacheWriteTokens: usage.CacheCreationTokens,
		EstimatedUSD:     llm.EstimateCostUSD(provider, model, usage, rt.modelPrices()),
	})
}

// RuntimeOptions tunes Runtime construction.
type RuntimeOptions struct {
	// HomeDir overrides the go-agent home directory. Empty falls back to
	// config.ResolveHomeDir (GO_AGENT_HOME or ~/.go-agent).
	HomeDir string
	// WorkDir roots the filesystem and terminal tools. Empty uses the current
	// working directory.
	WorkDir string
	// ProviderOverride and ModelOverride replace config.yaml values for this
	// process only (the --provider/--model flags).
	ProviderOverride string
	ModelOverride    string
	// ApprovalModeOverride replaces the configured approval mode (--yolo).
	ApprovalModeOverride string
	// ReasoningEffortOverride replaces the configured reasoning effort
	// (--effort) before validation.
	ReasoningEffortOverride string
	// SkipMCP disables MCP server connections (status/list commands that only
	// need the store).
	SkipMCP bool
	// Role selects the loading profile: the full primary runtime (default) or
	// a routed profile runtime. See RuntimeRole.
	Role RuntimeRole
}

// LoadRuntime loads the configuration and every shared resource.
func LoadRuntime(ctx context.Context, opts RuntimeOptions) (*Runtime, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" {
		home = config.ResolveHomeDir()
	}
	var workDir string
	if opts.Role == RoleProfile {
		// A routed profile always works inside its own home: the process-level
		// --workdir never applies, so a profile can never read or write the
		// primary's workspace.
		workDir = filepath.Join(home, "workspace")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return nil, fmt.Errorf("create profile workspace %s: %w", workDir, err)
		}
	} else {
		workDir = strings.TrimSpace(opts.WorkDir)
		if workDir == "" {
			if wd, err := os.Getwd(); err == nil {
				workDir = wd
			}
		}
	}

	// A profile home may be served by only one go-agent process at a time.
	// The lock is taken before store.Open (and its migrations) and held until
	// Close, so the gateway, the CLI/TUI, acp and webhook all exclude each
	// other on the same profile home. The primary home is never locked: the
	// CLI and the gateway share it by design.
	var homeLock *config.HomeLock
	if config.ProfileNameFromHome(home) != config.DefaultProfileName {
		lock, err := config.LockHome(home)
		if err != nil {
			return nil, err
		}
		homeLock = lock
	}
	releaseLock := func() {
		if homeLock != nil {
			_ = homeLock.Release()
			homeLock = nil
		}
	}

	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		releaseLock()
		return nil, err
	}
	cfg, paths, err := config.Load(home)
	if err != nil {
		releaseLock()
		return nil, err
	}
	if v := strings.TrimSpace(opts.ProviderOverride); v != "" {
		cfg.Provider = strings.ToLower(v)
	}
	if v := strings.TrimSpace(opts.ModelOverride); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(opts.ApprovalModeOverride); v != "" {
		cfg.ApprovalMode = strings.ToLower(v)
	}
	if v := strings.TrimSpace(opts.ReasoningEffortOverride); v != "" {
		cfg.ReasoningEffort = strings.ToLower(v)
	}
	if err := cfg.Validate(); err != nil {
		releaseLock()
		return nil, err
	}
	// An armed approval allowlist must never be silent: print one startup
	// summary (log goes to stderr, so the ACP stdout protocol is untouched).
	if summary := cfg.SecurityAllowlistSummary(); summary != "" {
		log.Printf("go-agent: %s", summary)
	}

	execBackend, err := buildExecBackend(cfg)
	if err != nil {
		releaseLock()
		return nil, err
	}

	st, err := store.Open(paths.StateDB)
	if err != nil {
		releaseLock()
		return nil, err
	}

	rt := &Runtime{
		HomeDir:     home,
		WorkDir:     workDir,
		Cfg:         cfg,
		Env:         cfg.Env,
		Paths:       paths,
		Profile:     config.ProfileNameFromHome(home),
		Store:       st,
		ExecBackend: execBackend,
		HomeLock:    homeLock,
		Memory: memory.New(paths.MemoriesDir,
			cfg.Memory.MemoryCharLimit, cfg.Memory.UserCharLimit),
		SkillsLoader: newSkillsLoader(cfg, paths),
		MCP:          mcp.NewManager(),
		AuthStore:    auth.NewStore(paths.AuthDir),
		Hooks:        hooks.New(cfg.Hooks),
	}
	// From here on every error path closes rt, which releases the home lock.
	if rt.Hooks != nil {
		rt.Hooks.SetEnv(rt.Env)
	}
	// MCP policy: the network gate applies to every dial path (including
	// on-demand lazy starts), lazy servers keep a validated schema cache under
	// the home directory, and stdio servers spawn with this home's environment.
	// All must be set before connectMCP.
	rt.MCP.SetDenyNetwork(cfg.Security.NetworkOff())
	rt.MCP.SetSchemaCacheDir(paths.MCPCacheDir)
	rt.MCP.SetMediaDir(filepath.Join(paths.TmpDir, "mcp_media"))
	rt.MCP.SetEnvResolver(rt.Env)
	for _, warning := range st.Warnings() {
		rt.addWarning(warning)
	}
	if cfg.Security.NetworkOff() {
		rt.addWarning("security.network=off: terminal commands that reach the network count as dangerous, and web tools are disabled. This is a prompt + guardrail policy, not a sandbox — only sandbox.backend=docker with sandbox.network=none provides hard isolation.")
	}
	if execBackend != nil && execBackend.Name() == tools.BackendSSH {
		// Honest capability reporting: SSH ships terminal-only until file I/O
		// runs through the backend (audit #9).
		if cfg.Sandbox.SSH.AllowUnconfinedFileTools {
			rt.addWarning("sandbox.backend=ssh: terminal commands run on " + cfg.Sandbox.SSH.Host + "; the file tools and vision_analyze operate on THIS host's workspace (NOT the remote files) and are not a confinement boundary; run_go and process_manage are unavailable; cron scripts, hooks, send_media, send_message and MCP servers still execute on this host")
		} else {
			rt.addWarning("sandbox.backend=ssh: terminal commands run on " + cfg.Sandbox.SSH.Host + "; file tools and vision_analyze are disabled until file I/O runs through the backend (audit #9); run_go and process_manage are unavailable; cron scripts, hooks, send_media, send_message and MCP servers still execute on this host")
		}
	}
	rt.SkillsManager = skills.NewManager(paths.SkillsDir, rt.SkillsLoader)
	// Record curator metadata for skills the agent creates or deletes through
	// skill_manage. User installs are recorded by the skills CLI.
	rt.SkillsManager.OnCreate = func(name string) {
		_ = rt.Store.RecordSkillCreated(context.Background(), name, store.SkillOriginAgent)
	}
	rt.SkillsManager.OnDelete = func(name string) {
		_ = rt.Store.DeleteSkillMeta(context.Background(), name)
	}
	// A routed profile only serves gateway traffic: background services of the
	// primary runtime (curator, embeddings indexer, cron, webhook) never run
	// here, and the profile's own copies of those settings are inert. Say so
	// once instead of silently ignoring them.
	if opts.Role == RoleProfile {
		if jobs, err := st.ListCronJobs(ctx, false); err == nil && len(jobs) > 0 {
			rt.addWarning(fmt.Sprintf(
				"profile home has %d cron job(s); profile cron execution is not supported in this version and they will not run",
				len(jobs)))
		}
		if cfg.Webhook.Enabled {
			rt.addWarning("profile webhook configuration is ignored; only the base home serves the webhook endpoint")
		}
	}
	if opts.Role != RoleProfile && (cfg.Skills.Curate.OnStartup || cfg.Skills.Curate.IdleMinutes > 0) {
		rt.Curator = curator.New(curator.Options{
			Store:     rt.Store,
			Loader:    rt.SkillsLoader,
			SkillsDir: paths.SkillsDir,
		})
	}

	rt.Provider, err = rt.newProvider(cfg.Provider)
	if err != nil {
		_ = rt.Close()
		return nil, err
	}
	if strings.TrimSpace(cfg.SummaryModel) != "" {
		rt.SummaryProvider, err = rt.newProvider(cfg.Provider)
		if err != nil {
			rt.addWarning("summary model provider unavailable: " + err.Error())
			rt.SummaryProvider = nil
		}
	}
	rt.resolveAuxiliary()

	// Semantic recall is an optional enhancement: a misconfigured or offline
	// embeddings endpoint degrades to a warning and pure-FTS search, never a
	// startup failure. A routed profile skips the indexer entirely: its
	// background chatter would contend with the primary's and the profile's
	// agent sessions are short-lived.
	if opts.Role != RoleProfile {
		if err := rt.initEmbeddings(); err != nil {
			rt.addWarning(err.Error())
		}
	}

	if !opts.SkipMCP {
		if opts.Role == RoleProfile {
			// The profile's first turn must already see its MCP tools, so the
			// connect is synchronous and bounded; a server that misses the
			// budget is simply absent for this load with a warning.
			rt.connectMCPBlocking(ctx, profileMCPConnectTimeout)
		} else {
			rt.connectMCP(ctx)
		}
	}
	return rt, nil
}

// resolveAuxiliary builds the per-role provider overrides. A role that names
// the main provider (or none) reuses rt.Provider, so /model switches keep
// working; only a genuinely different provider kind gets its own client.
// Provider construction failures fall back to the main provider with a
// warning rather than failing startup.
func (rt *Runtime) resolveAuxiliary() {
	aux := rt.Cfg.Auxiliary
	rt.CompressionModel = strings.TrimSpace(aux.Compression.Model)
	rt.TitleModel = strings.TrimSpace(aux.Title.Model)
	rt.ReviewModel = strings.TrimSpace(aux.Review.Model)
	rt.BTWModel = strings.TrimSpace(aux.BTW.Model)

	// On failure both the provider and the model role fall back to the main
	// provider; keeping the aux model would send it to a different wire format.
	if p, err := rt.auxProviderFor("compression", aux.Compression); err != nil {
		rt.addWarning(err.Error())
		rt.CompressionModel = ""
	} else {
		rt.CompressionProvider = p
	}
	if p, err := rt.auxProviderFor("title", aux.Title); err != nil {
		rt.addWarning(err.Error())
		rt.TitleModel = ""
	} else {
		rt.TitleProvider = p
	}
	if p, err := rt.auxProviderFor("review", aux.Review); err != nil {
		rt.addWarning(err.Error())
		rt.ReviewModel = ""
	} else {
		rt.ReviewProvider = p
	}
	if p, err := rt.auxProviderFor("btw", aux.BTW); err != nil {
		rt.addWarning(err.Error())
		rt.BTWModel = ""
	} else {
		rt.BTWProvider = p
	}
}

// auxProviderFor returns a dedicated provider when the role names a provider
// kind different from the main one; nil means "reuse the main provider".
func (rt *Runtime) auxProviderFor(role string, aux config.AuxModelConfig) (llm.Provider, error) {
	kind := strings.ToLower(strings.TrimSpace(aux.Provider))
	if kind == "" || kind == strings.ToLower(strings.TrimSpace(rt.Cfg.Provider)) {
		return nil, nil
	}
	p, err := rt.newProvider(kind)
	if err != nil {
		return nil, fmt.Errorf("auxiliary %s provider %q unavailable; using the main provider: %w", role, aux.Provider, err)
	}
	return p, nil
}

// newProvider builds a provider for providerKind and wraps it with the
// configured retry policy, credential pool and fallback chain.
func (rt *Runtime) newProvider(providerKind string) (llm.Provider, error) {
	primary, err := rt.buildProvider(providerKind)
	if err != nil {
		return nil, err
	}
	return rt.wrapResilient(providerKind, primary), nil
}

// buildProvider constructs the bare provider for providerKind. BaseURL is
// applied only for the configured provider, so switching to a different
// provider kind does not inherit an unrelated endpoint override.
func (rt *Runtime) buildProvider(providerKind string) (llm.Provider, error) {
	kind := strings.ToLower(strings.TrimSpace(providerKind))
	if kind == "" {
		kind = rt.Cfg.Provider
	}
	baseURL := ""
	if strings.EqualFold(kind, rt.Cfg.Provider) {
		baseURL = rt.Cfg.BaseURL
	}
	if rt.Cfg.Auth.Mode == config.AuthModeSubscription {
		return rt.buildSubscriptionProvider(kind, baseURL)
	}
	return llm.NewProvider(llm.ProviderConfig{
		Kind:    kind,
		BaseURL: baseURL,
		APIKey:  providerAPIKey(rt.Cfg, kind),
	})
}

// providerAPIKey resolves the API key for a provider kind. The configured
// api_key_env names the primary provider's key; a different kind must resolve
// its own conventional variable instead of sending, say, an Anthropic key to
// OpenAI.
func providerAPIKey(cfg *config.Config, kind string) string {
	probe := *cfg
	probe.Provider = kind
	if !strings.EqualFold(kind, cfg.Provider) {
		probe.APIKeyEnv = ""
	}
	return probe.ResolveAPIKey()
}

// authSubscriptionKinds maps a subscription provider to the wire kind its
// inference endpoint speaks and the configured provider names it may serve.
// claude reuses the Anthropic Messages client; codex requires the Responses
// wire that the ChatGPT backend speaks.
func authSubscriptionKinds(provider string) (wireKind string, accepted map[string]struct{}, ok bool) {
	desc, found := auth.Lookup(provider)
	if !found {
		return "", nil, false
	}
	switch desc.Name {
	case auth.ProviderClaude:
		return desc.WireKind, map[string]struct{}{"anthropic": {}, "claude": {}}, true
	case auth.ProviderCodex:
		return desc.WireKind, map[string]struct{}{"openai": {}, "openai-responses": {}, "codex": {}}, true
	case auth.ProviderGemini:
		return desc.WireKind, map[string]struct{}{"gemini": {}}, true
	case auth.ProviderAntigravity:
		return desc.WireKind, map[string]struct{}{"antigravity": {}}, true
	default:
		return desc.WireKind, map[string]struct{}{string(desc.Name): {}}, true
	}
}

// buildSubscriptionProvider builds the provider for auth.mode=subscription.
// The stored OAuth credential replaces the API key, so only endpoints that
// accept subscription tokens can be served.
func (rt *Runtime) buildSubscriptionProvider(kind, baseURL string) (llm.Provider, error) {
	provider := rt.Cfg.Auth.Provider
	wireKind, accepted, ok := authSubscriptionKinds(provider)
	if !ok {
		return nil, fmt.Errorf("auth: subscription provider %q is not supported", provider)
	}
	if _, match := accepted[kind]; !match {
		return nil, fmt.Errorf("auth: subscription login %q cannot serve provider %q; "+
			"set provider: %s in config.yaml (or log in to %s)", provider, kind, wireKind, kind)
	}
	if rt.AuthStore == nil {
		return nil, errors.New("auth: subscription credentials are not initialized")
	}
	if _, err := rt.AuthStore.Load(provider); err != nil {
		if errors.Is(err, auth.ErrNotLoggedIn) {
			return nil, fmt.Errorf("auth: no subscription login for %q; run `go-agent login %s`", provider, provider)
		}
		return nil, err
	}
	source, err := auth.NewTokenSource(rt.AuthStore, provider)
	if err != nil {
		return nil, err
	}
	return llm.NewProvider(llm.ProviderConfig{
		Kind:        wireKind,
		BaseURL:     baseURL,
		TokenSource: source,
	})
}

// wrapResilient applies cfg.Retry to primary and, when configured, an API-key
// pool for the provider kind and the ordered fallback chain (or the legacy
// single fallback). A zero retry count disables retries; a pool needs
// retry.max_retries >= len(pool)-1 to try every key within one request.
func (rt *Runtime) wrapResilient(kind string, primary llm.Provider) llm.Provider {
	if primary == nil || rt.Cfg == nil {
		return primary
	}
	rc := llm.ResilientConfig{
		Primary: primary,
		Policy: llm.RetryPolicy{
			MaxRetries:     rt.Cfg.Retry.MaxRetries,
			InitialBackoff: time.Duration(rt.Cfg.Retry.InitialBackoffMs) * time.Millisecond,
			MaxBackoff:     time.Duration(rt.Cfg.Retry.MaxBackoffMs) * time.Millisecond,
		},
		AuthCooldown:      time.Duration(rt.Cfg.Credentials.AuthCooldownSeconds) * time.Second,
		RateLimitCooldown: time.Duration(rt.Cfg.Credentials.RateLimitCooldownSeconds) * time.Second,
	}
	if pool := rt.buildCredentialPool(kind); len(pool) > 0 {
		// The pool replaces the single primary key; the wrapped primary is
		// only kept as the documented fallback when every pool entry is unusable.
		rc.Credentials = pool
		rc.Primary = nil
	}
	if len(rt.Cfg.FallbackProviders) > 0 {
		if rt.Cfg.Fallback.Enabled() {
			rt.addWarning("fallback_providers is set; the legacy fallback section is ignored")
		}
		rc.Fallbacks = rt.buildFallbackChain()
	} else if rt.Cfg.Fallback.Enabled() {
		if fallback := rt.buildLegacyFallback(); fallback != nil {
			rc.Fallback = fallback
			rc.FallbackModel = rt.Cfg.Fallback.Model
		}
	}
	return llm.NewResilientProvider(rc)
}

// buildCredentialPool builds the ordered API-key pool for provider kind from
// credentials.providers. It returns nil when no pool is configured (or in
// subscription mode, where one OAuth credential serves every request), when
// every entry is unusable, or when the kind is unknown. Entries with an unset
// environment variable are skipped with a warning naming only the variable.
func (rt *Runtime) buildCredentialPool(kind string) []llm.Credential {
	if rt.Cfg == nil || rt.Cfg.Auth.Mode == config.AuthModeSubscription {
		return nil
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = rt.Cfg.Provider
	}
	entries := rt.Cfg.Credentials.Providers[kind]
	if len(entries) == 0 {
		return nil
	}
	pool := make([]llm.Credential, 0, len(entries))
	for i, entry := range entries {
		env := strings.TrimSpace(entry.Env)
		apiKey := strings.TrimSpace(rt.Env.Get(env))
		if apiKey == "" {
			rt.addWarning(fmt.Sprintf("credentials.%s[%d]: env %s is unset; skipped", kind, i, env))
			continue
		}
		baseURL := strings.TrimSpace(entry.BaseURL)
		if baseURL == "" && strings.EqualFold(kind, rt.Cfg.Provider) {
			baseURL = rt.Cfg.BaseURL
		}
		provider, err := llm.NewProvider(llm.ProviderConfig{
			Kind:    kind,
			BaseURL: baseURL,
			APIKey:  apiKey,
		})
		if err != nil {
			rt.addWarning(fmt.Sprintf("credentials.%s[%d]: %v", kind, i, err))
			continue
		}
		pool = append(pool, llm.Credential{Label: env, Provider: provider})
	}
	if len(pool) == 0 {
		rt.addWarning(fmt.Sprintf("credentials.%s: no usable entries; using the configured primary key", kind))
		return nil
	}
	return pool
}

// buildFallbackChain builds the ordered fallback chain from
// fallback_providers. Entries that cannot be built are warned and skipped.
func (rt *Runtime) buildFallbackChain() []llm.FallbackTarget {
	if rt.Cfg == nil {
		return nil
	}
	chain := make([]llm.FallbackTarget, 0, len(rt.Cfg.FallbackProviders))
	for i, fb := range rt.Cfg.FallbackProviders {
		provider := rt.buildFallbackProvider(i, fb)
		if provider == nil {
			continue
		}
		chain = append(chain, llm.FallbackTarget{
			Provider: provider,
			Model:    strings.TrimSpace(fb.Model),
			Reasons:  llmReasons(fb.Reasons),
		})
	}
	if len(chain) == 0 {
		rt.addWarning("fallback_providers: no usable entries; fallback is disabled")
		return nil
	}
	return chain
}

// buildFallbackProvider constructs one chain entry, reusing the legacy
// endpoint and subscription reuse rules.
func (rt *Runtime) buildFallbackProvider(index int, fb config.FallbackProviderConfig) llm.Provider {
	kind := strings.ToLower(strings.TrimSpace(fb.Provider))
	sameProvider := strings.EqualFold(kind, strings.TrimSpace(rt.Cfg.Provider))
	baseURL := strings.TrimSpace(fb.BaseURL)
	if baseURL == "" && sameProvider {
		baseURL = rt.Cfg.BaseURL
	}
	var (
		provider llm.Provider
		err      error
	)
	// A fallback on the subscription's own provider must reuse the OAuth
	// token source; an API-key client would fail with 401.
	if rt.Cfg.Auth.Mode == config.AuthModeSubscription {
		if _, accepted, ok := authSubscriptionKinds(rt.Cfg.Auth.Provider); ok {
			if _, match := accepted[kind]; match {
				provider, err = rt.buildSubscriptionProvider(kind, baseURL)
			} else {
				err = fmt.Errorf("subscription login %q cannot serve provider %q", rt.Cfg.Auth.Provider, kind)
			}
		} else {
			err = fmt.Errorf("auth: subscription provider %q is not supported", rt.Cfg.Auth.Provider)
		}
	} else {
		apiKey := fb.ResolveAPIKey(rt.Env)
		if apiKey == "" && sameProvider && strings.TrimSpace(fb.APIKeyEnv) == "" {
			apiKey = rt.Cfg.ResolveAPIKey()
		}
		provider, err = llm.NewProvider(llm.ProviderConfig{
			Kind:    kind,
			BaseURL: baseURL,
			APIKey:  apiKey,
		})
	}
	if err != nil {
		rt.addWarning(fmt.Sprintf("fallback_providers[%d] unavailable: %v", index, err))
		return nil
	}
	return provider
}

// llmReasons maps configured reason keys to the llm constants. Validation
// already restricted the set; unknown keys are dropped (the default set
// applies only when the resulting slice is empty).
func llmReasons(reasons []string) []llm.FallbackReason {
	out := make([]llm.FallbackReason, 0, len(reasons))
	for _, reason := range reasons {
		switch key := strings.ToLower(strings.TrimSpace(reason)); key {
		case string(llm.ReasonRateLimit):
			out = append(out, llm.ReasonRateLimit)
		case string(llm.ReasonOverloaded):
			out = append(out, llm.ReasonOverloaded)
		case string(llm.ReasonServer):
			out = append(out, llm.ReasonServer)
		case string(llm.ReasonTransport):
			out = append(out, llm.ReasonTransport)
		case string(llm.ReasonTimeout):
			out = append(out, llm.ReasonTimeout)
		case string(llm.ReasonSetup):
			out = append(out, llm.ReasonSetup)
		case string(llm.ReasonAuth):
			out = append(out, llm.ReasonAuth)
		}
	}
	return out
}

// buildLegacyFallback constructs the single legacy fallback provider.
func (rt *Runtime) buildLegacyFallback() llm.Provider {
	kind := strings.ToLower(strings.TrimSpace(firstNonEmpty(rt.Cfg.Fallback.Provider, rt.Cfg.Provider)))
	sameProvider := strings.EqualFold(kind, strings.TrimSpace(rt.Cfg.Provider))
	baseURL := strings.TrimSpace(rt.Cfg.Fallback.BaseURL)
	if baseURL == "" && sameProvider {
		baseURL = rt.Cfg.BaseURL
	}
	apiKey := rt.Cfg.Fallback.ResolveAPIKey(rt.Env, rt.Cfg.Provider)
	if apiKey == "" && sameProvider && strings.TrimSpace(rt.Cfg.Fallback.APIKeyEnv) == "" {
		apiKey = rt.Cfg.ResolveAPIKey()
	}
	var (
		fallback llm.Provider
		err      error
	)
	// A fallback on the subscription's own provider must reuse the OAuth
	// token source; an API-key client would fail with 401.
	if rt.Cfg.Auth.Mode == config.AuthModeSubscription {
		if _, accepted, ok := authSubscriptionKinds(rt.Cfg.Auth.Provider); ok {
			if _, match := accepted[kind]; match {
				fallback, err = rt.buildSubscriptionProvider(kind, baseURL)
			}
		}
	}
	if fallback == nil && err == nil {
		fallback, err = llm.NewProvider(llm.ProviderConfig{
			Kind:    kind,
			BaseURL: baseURL,
			APIKey:  apiKey,
		})
	}
	if err != nil {
		rt.addWarning("fallback provider unavailable: " + err.Error())
		return nil
	}
	return fallback
}

// buildExecBackend returns the configured sandbox backend and validates its
// configuration up front (a bad key, known_hosts or Docker config fails startup
// instead of the first command). Local mode returns nil.
func buildExecBackend(cfg *config.Config) (tools.ExecBackend, error) {
	if cfg == nil {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Sandbox.Backend)) {
	case tools.BackendDocker:
		backend := tools.NewDockerBackend(tools.DockerSandboxConfig{
			Image:        cfg.Sandbox.Image,
			Network:      cfg.Sandbox.Network,
			MountWorkDir: cfg.Sandbox.MountWorkDir,
			ReadOnlyRoot: cfg.Sandbox.ReadOnlyRoot,
			MemoryLimit:  cfg.Sandbox.MemoryLimit,
			CPULimit:     cfg.Sandbox.CPULimit,
			PIDsLimit:    cfg.Sandbox.PIDsLimit,
			Shell:        cfg.Sandbox.Shell,
			ExtraArgs:    cfg.Sandbox.ExtraArgs,
			DockerBinary: cfg.Sandbox.DockerBinary,
		})
		// The docker CLI needs the runtime environment (DOCKER_HOST,
		// DOCKER_CONFIG, and this home's .env), not whichever home was loaded
		// last.
		backend.SetEnv(cfg.Env)
		if err := backend.Config().Validate(); err != nil {
			return nil, fmt.Errorf("sandbox: docker backend: %w", err)
		}
		return backend, nil
	case tools.BackendSSH:
		backend, err := tools.NewSSHBackend(tools.SSHSandboxConfig{
			Host:       cfg.Sandbox.SSH.Host,
			Port:       cfg.Sandbox.SSH.Port,
			User:       cfg.Sandbox.SSH.User,
			KeyPath:    cfg.Sandbox.SSH.KeyPath,
			KnownHosts: splitPathList(cfg.Sandbox.SSH.KnownHosts),
			WorkDir:    cfg.Sandbox.SSH.WorkDir,
			Shell:      cfg.Sandbox.Shell,
		})
		if err != nil {
			return nil, fmt.Errorf("sandbox: ssh backend: %w", err)
		}
		return backend, nil
	default:
		return nil, nil
	}
}

// splitPathList splits an os.PathListSeparator-separated list, dropping empty
// entries.
func splitPathList(value string) []string {
	var out []string
	for _, part := range filepath.SplitList(strings.TrimSpace(value)) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// ProviderFor builds a provider suitable for model switching. This is the
// ProviderFactory handed to the gateway router and to /model in the TUI.
func (rt *Runtime) ProviderFor(providerKind, _ string) (llm.Provider, error) {
	return rt.newProvider(providerKind)
}

// connectMCP starts every enabled eager MCP server in the background, at the
// same time, so startup and time-to-first-token never wait on an MCP
// handshake. Lazy servers are registered synchronously (no dial, no disk I/O)
// and connect on first use. A server that fails to connect is retried with
// backoff for the rest of the connect budget, so a daemon that is restarting
// while the process starts is picked up instead of staying missing for the
// process's whole lifetime; failures left at the deadline are recorded as
// warnings. The mcp_search/mcp_describe/mcp_call meta tools see a server as
// soon as it connects.
func (rt *Runtime) connectMCP(ctx context.Context) {
	eager, lazyServers := rt.planMCP()
	// Register lazy servers before any session can be built, so ExtraTools
	// exposes the meta tools even when mcp.lazy_tools is false.
	rt.MCP.AddLazy(lazyServers)
	if len(eager) == 0 {
		return
	}
	ready := make(chan struct{})
	rt.mcpReady = ready
	// Detach from the caller's cancellation: the CLI context may be replaced
	// when an interactive front end takes over signal handling.
	base := context.WithoutCancel(ctx)
	go func() {
		defer close(ready)
		connectCtx, cancel := context.WithTimeout(base, mcpConnectTimeout)
		defer cancel()
		for _, err := range rt.MCP.ConnectAllRetry(connectCtx, eager) {
			rt.addWarning(err.Error())
		}
	}()
}

// connectMCPBlocking connects every enabled eager MCP server synchronously
// within timeout, retrying failed dials until the budget is spent. A routed
// profile uses it so its first turn already sees the profile's tools; servers
// that miss the budget are absent for this load (their failure is a warning,
// not a load failure).
func (rt *Runtime) connectMCPBlocking(ctx context.Context, timeout time.Duration) {
	eager, lazyServers := rt.planMCP()
	rt.MCP.AddLazy(lazyServers)
	if len(eager) == 0 {
		return
	}
	connectCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for _, err := range rt.MCP.ConnectAllRetry(connectCtx, eager) {
		rt.addWarning(err.Error())
	}
}

// WaitMCPReady blocks until the startup MCP connection phase (launched in the
// background by LoadRuntime) has finished, so a command that must inspect the
// discovered tool set can do so deterministically. It returns immediately
// when MCP loading was synchronous or skipped.
func (rt *Runtime) WaitMCPReady(ctx context.Context) error {
	ready := rt.mcpReady
	if ready == nil {
		return nil
	}
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// planMCP builds the server configurations for this home and splits them into
// eager and lazy servers. The network policy and env expansion apply to both
// modes, before any dial.
func (rt *Runtime) planMCP() (eager, lazyServers []mcp.ServerConfig) {
	names := make([]string, 0, len(rt.Cfg.MCPServers))
	for name := range rt.Cfg.MCPServers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cfg := rt.Cfg.MCPServers[name]
		if !cfg.IsEnabled() {
			continue
		}
		serverCfg := mcp.ServerConfig{
			Name:      name,
			Transport: cfg.Transport,
			Command:   cfg.Command,
			Args:      cfg.Args,
			// References resolve against this home's .env before the process
			// environment, so a profile never inherits the primary's values.
			Env:               rt.Env.ExpandMap(cfg.Env),
			URL:               rt.Env.Expand(cfg.URL),
			Headers:           rt.Env.ExpandMap(cfg.Headers),
			Include:           cfg.Include,
			Exclude:           cfg.Exclude,
			RequireUserBearer: cfg.RequireUserBearer,
			TokenFile:         filepath.Join(rt.Paths.Home, "mcp_tokens.json"),
		}
		if rt.Cfg.Security.NetworkOff() && mcp.IsNetworkTransport(serverCfg) {
			// The network policy must reach MCP too: an HTTP server would be an
			// egress channel the operator explicitly disabled.
			rt.addWarning(fmt.Sprintf("mcp server %q skipped: security.network is off and its transport uses the network", name))
			continue
		}
		if cfg.OAuth != nil {
			serverCfg.OAuth = &mcp.OAuthConfig{
				ClientID:     strings.TrimSpace(cfg.OAuth.ClientID),
				ClientSecret: rt.Env.Get(strings.TrimSpace(cfg.OAuth.ClientSecretEnv)),
				Scopes:       cfg.OAuth.Scopes,
				RedirectURL:  rt.Env.Expand(cfg.OAuth.RedirectURL),
			}
		}
		if cfg.Lazy {
			lazyServers = append(lazyServers, serverCfg)
		} else {
			eager = append(eager, serverCfg)
		}
	}
	return eager, lazyServers
}

// StartCurator runs one startup curation pass when skills.curate.on_startup is
// enabled. Callers pass the context of the long-lived front end they are about
// to run (never a context that is cancelled immediately afterwards). The pass
// runs in a goroutine; ErrBusy is ignored and errors become startup warnings.
func (rt *Runtime) StartCurator(ctx context.Context) {
	if rt == nil || rt.Curator == nil || rt.Cfg == nil || !rt.Cfg.Skills.Curate.OnStartup {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		_, err := rt.Curator.Run(ctx, curator.RunOptions{Trigger: curator.TriggerStartup})
		if err != nil && !errors.Is(err, curator.ErrBusy) &&
			!errors.Is(err, curator.ErrClosed) && !errors.Is(err, context.Canceled) {
			rt.addWarning("curator: " + err.Error())
		}
	}()
}

// Close releases background processes, MCP sessions and the store. It uses a
// 10-second budget for background waits; the gateway uses CloseWithContext to
// share its single shutdown deadline instead.
func (rt *Runtime) Close() error {
	return rt.CloseWithContext(nil)
}

// CloseWithContext releases background processes, MCP sessions, the store and
// the profile home lock. ctx bounds every wait (background reviewers, the
// embedding indexer, the curator); a nil ctx keeps the historical 10-second
// budget. Close is idempotent: the deferred call in a command and an explicit
// shutdown call may both run.
func (rt *Runtime) CloseWithContext(ctx context.Context) error {
	if rt == nil {
		return nil
	}
	rt.closeMu.Lock()
	if rt.closed {
		rt.closeMu.Unlock()
		return nil
	}
	rt.closed = true
	rt.closeMu.Unlock()
	if ctx == nil {
		var cancelShutdown context.CancelFunc
		ctx, cancelShutdown = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelShutdown()
	}
	rt.procMu.Lock()
	pms := append([]*tools.ProcessManager(nil), rt.procManagers...)
	rt.procManagers = nil
	rt.procMu.Unlock()
	for _, pm := range pms {
		pm.CloseAll()
	}

	// Cancel and bound-wait any in-flight background reviews before closing SQLite.
	rt.runnerMu.Lock()
	runners := append([]*agent.SessionRunner(nil), rt.runners...)
	rt.runners = nil
	rt.runnerMu.Unlock()
	for _, runner := range runners {
		if runner != nil {
			_ = runner.ShutdownBackground(ctx)
		}
	}

	// Stop the embedding indexer before closing SQLite so it cannot write to a
	// closed database.
	_ = rt.stopEmbeddings(ctx)

	var errs []error
	// The curator may still be writing skill flags/audit rows: cancel and wait
	// for any in-flight pass before closing SQLite.
	if rt.Curator != nil {
		if err := rt.Curator.Close(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			errs = append(errs, fmt.Errorf("curator: %w", err))
		}
	}
	if rt.MCP != nil {
		errs = append(errs, rt.MCP.Close())
	}
	if rt.Store != nil {
		errs = append(errs, rt.Store.Close())
	}
	// Release the single-instance lock last, after the store is closed: a
	// process that acquires it next must find a fully released home.
	if rt.HomeLock != nil {
		errs = append(errs, rt.HomeLock.Release())
		rt.HomeLock = nil
	}
	return errors.Join(errs...)
}

// ApprovalGuard creates a command guard for this process. mode overrides
// cfg.ApprovalMode when non-empty. The guard carries the session network
// policy (security.network=off marks network commands dangerous).
func (rt *Runtime) ApprovalGuard(mode string) *tools.CommandGuard {
	if strings.TrimSpace(mode) == "" {
		mode = rt.Cfg.ApprovalMode
	}
	guard := tools.NewCommandGuard(toolsApprovalMode(mode), nil)
	if rt.Cfg != nil {
		guard.SetDenyNetwork(rt.Cfg.Security.NetworkOff())
		guard.SetDenyCommands(rt.Cfg.Security.DenyCommands)
		guard.SetAllowCommands(rt.Cfg.Security.AllowCommands)
		guard.SetAllowGoCode(rt.Cfg.Security.AllowGoCode)
		guard.SetAllowGoRisks(rt.Cfg.Security.AllowGoRisks)
	}
	return guard
}

// CronCommandGate returns the execution-time vetting hook for the scheduler's
// shell commands (script/no_agent bodies and pre_checks). Headless runs refuse
// dangerous commands unless the job opted in with allow_dangerous and the
// profile is not locked to deny-dangerous or plan — the same policy
// MakeCronJobExecutor applies to an agent job's tool calls.
func (rt *Runtime) CronCommandGate() func(context.Context, *store.CronJob, string) error {
	profileMode := ""
	if rt != nil && rt.Cfg != nil {
		profileMode = strings.ToLower(strings.TrimSpace(rt.Cfg.ApprovalMode))
	}
	profileLocked := profileMode == config.ApprovalDenyDangerous || profileMode == config.ApprovalPlan
	return func(ctx context.Context, job *store.CronJob, command string) error {
		mode := config.ApprovalDenyDangerous
		if profileMode == config.ApprovalPlan {
			mode = config.ApprovalPlan
		}
		if job != nil && job.AllowDangerous && !profileLocked {
			mode = config.ApprovalYOLO
		}
		guard := rt.ApprovalGuard(mode)
		if err := guard.Check(ctx, command, rt.WorkDir); err != nil {
			return err
		}
		return nil
	}
}

// toolsApprovalMode maps a config approval mode onto the tool guard's mode.
func toolsApprovalMode(mode string) tools.ApprovalMode {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case config.ApprovalYOLO:
		return tools.ApprovalYOLO
	case config.ApprovalAskAll:
		return tools.ApprovalAskAll
	case config.ApprovalDenyDangerous:
		return tools.ApprovalDenyDangerous
	case config.ApprovalPlan:
		return tools.ApprovalPlan
	default:
		return tools.ApprovalAsk
	}
}

// ExtraTools returns the non-standard tools every primary-home session
// registry receives: the MCP tools (lazily exposed meta tools by default) and
// the cron management tool. allowDangerous controls whether the cron tool's
// schema offers allow_dangerous at all; it defaults to off so a model cannot
// schedule unattended YOLO runs by itself.
func (rt *Runtime) ExtraTools(allowDangerous bool) []tools.Tool {
	return rt.buildExtraTools(true, allowDangerous)
}

// ProfileExtraTools returns the non-standard tools a routed profile session
// receives: its own MCP tools only. Cron management is stripped regardless of
// the profile's configuration — profiles never run cron in this version, and
// a cron_manage tool that could only schedule jobs nothing executes would be
// a lie.
func (rt *Runtime) ProfileExtraTools() []tools.Tool {
	return rt.buildExtraTools(false, false)
}

// buildExtraTools assembles the extras; includeCron controls whether the cron
// management tool is registered.
func (rt *Runtime) buildExtraTools(includeCron, allowDangerous bool) []tools.Tool {
	eagerDirect := rt.Cfg != nil && !rt.Cfg.MCP.Lazy()
	var extras []tools.Tool
	if rt.MCP != nil {
		// Meta tools are required whenever any lazy server exists, even when
		// mcp.lazy_tools is false: lazy servers' tools can only be reached
		// through them. The nil-Cfg fail-safe (meta only) is preserved.
		if !eagerDirect || rt.MCP.HasLazyServers() {
			extras = append(extras, mcp.NewLazyTools(rt.MCP)...)
		}
		if eagerDirect {
			extras = append(extras, rt.MCP.Tools()...)
		}
	}
	if includeCron && rt.Store != nil {
		mt := cron.NewManageTool(rt.Store)
		if rt.Cfg != nil && strings.EqualFold(strings.TrimSpace(rt.Cfg.ApprovalMode), config.ApprovalDenyDangerous) {
			mt.DenyDangerous = true
		}
		mt.AllowDangerousParam = allowDangerous
		extras = append(extras, mt)
	}
	return extras
}

// withoutTools returns extras minus every tool whose name appears in drop.
// The order of the remaining tools is preserved.
func withoutTools(extras, drop []tools.Tool) []tools.Tool {
	if len(drop) == 0 {
		return extras
	}
	names := make(map[string]bool, len(drop))
	for _, t := range drop {
		names[t.Name()] = true
	}
	kept := extras[:0]
	for _, t := range extras {
		if !names[t.Name()] {
			kept = append(kept, t)
		}
	}
	return kept
}

// extraToolsFor is ExtraTools restricted to the session's tool allow-list
// (nil means unrestricted). Tools outside the list are dropped before the
// registry filter runs, so restricted sessions (webhook, cron) are not left
// with a registry whose extras happen to be allowed anyway.
func (rt *Runtime) extraToolsFor(allowDangerous bool, allowedTools []string) []tools.Tool {
	extras := rt.ExtraTools(allowDangerous)
	if allowedTools == nil {
		return extras
	}
	allowed := make(map[string]bool, len(allowedTools))
	for _, name := range allowedTools {
		allowed[name] = true
	}
	kept := extras[:0]
	for _, t := range extras {
		if allowed[t.Name()] {
			kept = append(kept, t)
		}
	}
	return kept
}

// sessionToolPolicy resolves the tool allow-list and cron allow_dangerous
// flag for a session. An explicit per-session list always wins; otherwise
// source-based defaults apply: cron sessions get the cron preset (standard
// minus cronjob_manage unless cron.allow_agent_scheduling) with the cron
// tool's allow_dangerous field following cron.allow_dangerous_from_agent,
// and webhook sessions get the webhook-safe read-only preset because their
// payloads are untrusted third-party content.
func sessionToolPolicy(cfg *config.Config, source string, allowedTools []string, allowDangerous bool) ([]string, bool) {
	if allowedTools != nil {
		return allowedTools, allowDangerous
	}
	switch {
	case source == "cron" && cfg != nil:
		return cfg.CronToolNames(), cfg.Cron.AllowDangerousFromAgent
	case strings.HasPrefix(source, "webhook:"):
		if cfg != nil {
			return cfg.WebhookToolNames(), allowDangerous
		}
		return config.DefaultConfig().WebhookToolNames(), allowDangerous
	default:
		return nil, allowDangerous
	}
}

// resolvedAllowedTools merges the global tools.enabled/disabled switches with
// an optional per-session allow-list (webhook/cron). It returns nil when no
// restriction applies; a non-nil (even empty) session list restricts the
// session to exactly that set.
func resolvedAllowedTools(cfg *config.Config, sessionAllowed []string) []string {
	var base map[string]bool
	if sessionAllowed != nil {
		base = make(map[string]bool, len(sessionAllowed))
		for _, name := range sessionAllowed {
			base[name] = true
		}
	}
	if cfg != nil && len(cfg.Tools.Enabled) > 0 {
		enabled := make(map[string]bool, len(cfg.Tools.Enabled))
		for _, name := range cfg.Tools.Enabled {
			enabled[name] = true
		}
		if base == nil {
			base = enabled
		} else {
			for name := range base {
				if !enabled[name] {
					delete(base, name)
				}
			}
		}
	}
	if base == nil {
		return nil
	}
	if cfg != nil {
		for _, name := range cfg.Tools.Disabled {
			delete(base, name)
		}
	}
	out := make([]string, 0, len(base))
	for name := range base {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ReviewMemoryWriter returns the backend for background-reviewer memory writes:
// a staged writer when memory.write_approval is enabled, else nil (the reviewer
// then wraps the live store in memory.ReviewWriter, applying adds but staging
// replacements and removals as proposals).
func (rt *Runtime) ReviewMemoryWriter() tools.MemoryStore {
	if rt == nil || rt.Cfg == nil || !rt.Cfg.Memory.WriteApproval || rt.Memory == nil {
		return nil
	}
	return memory.NewStagedWriter(rt.Memory, memory.PendingDir(rt.Memory.Dir()))
}

// ReviewSkillsManager returns a staging manager for background-reviewer skill
// writes when skills.write_approval is enabled, else nil.
func (rt *Runtime) ReviewSkillsManager() *skills.Manager {
	if rt == nil || rt.Cfg == nil || !rt.Cfg.Skills.WriteApproval || rt.SkillsManager == nil {
		return nil
	}
	return rt.SkillsManager.WithStaging(skills.PendingDir(rt.SkillsManager.PrimaryDir()))
}

// recordSkillUse records curator usage metadata for a loaded skill.
func (rt *Runtime) recordSkillUse(name string) {
	if rt == nil || rt.Store == nil {
		return
	}
	_ = rt.Store.RecordSkillUse(context.Background(), name)
}

// BuildRegistry assembles the standard registry plus extra tools and, when
// subagents are enabled, delegate_task. workDir roots filesystem/terminal tools
// for this session (defaulting to rt.WorkDir when empty). The extra tools are
// added to the runtime-wide extras (MCP, cron); a session may pass additional
// tools such as per-connection MCP servers from an ACP client.
func (rt *Runtime) BuildRegistry(workDir string, provider llm.Provider, model string, guard *tools.CommandGuard, excludeSessionID func() string, extra []tools.Tool, allowedTools []string, allowDangerous bool, replaceMCPTools bool) (*tools.Registry, *tools.ProcessManager, *agent.AsyncAgentManager, error) {
	return rt.buildRegistryWithConfig(rt.Cfg, workDir, provider, model, guard, excludeSessionID, extra, allowedTools, allowDangerous, replaceMCPTools)
}

// buildRegistryWithConfig is BuildRegistry against an explicit config, so a
// session-scoped config override (ephemeral admin turns) never mutates rt.Cfg.
func (rt *Runtime) buildRegistryWithConfig(cfg *config.Config, workDir string, provider llm.Provider, model string, guard *tools.CommandGuard, excludeSessionID func() string, extra []tools.Tool, allowedTools []string, allowDangerous bool, replaceMCPTools bool) (*tools.Registry, *tools.ProcessManager, *agent.AsyncAgentManager, error) {
	if cfg == nil {
		cfg = rt.Cfg
	}
	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		workDir = rt.WorkDir
	}
	var pm *tools.ProcessManager
	if rt.ExecBackend == nil {
		pm = tools.NewProcessManager(workDir, guard)
		pm.SetEnv(rt.Env)
		rt.procMu.Lock()
		rt.procManagers = append(rt.procManagers, pm)
		rt.procMu.Unlock()
	}

	extras := rt.extraToolsFor(allowDangerous, allowedTools)
	if replaceMCPTools && rt.MCP != nil {
		// The visitor-bound tools appended below are the whole MCP surface for
		// this session. Drop every shared service tool first — including ones
		// the visitor's credential cannot see — so none stays callable under
		// the profile's credential.
		extras = withoutTools(extras, rt.MCP.Tools())
	}
	if len(extra) > 0 {
		extras = append(extras, extra...)
	}
	allowed := resolvedAllowedTools(cfg, allowedTools)
	globalAllows := cfg.Tools.Allows
	registry := agent.BuildStandardRegistry(agent.StandardRegistryOpts{
		WorkDir:             workDir,
		Guard:               guard,
		ProcessManager:      pm,
		Memory:              rt.Memory,
		SkillsLoader:        rt.SkillsLoader,
		SkillsManager:       rt.SkillsManager,
		Store:               rt.Store,
		OnSkillUse:          rt.recordSkillUse,
		ExcludeSessionID:    excludeSessionID,
		SessionSearcher:     rt.SessionSearcher(),
		Warn:                rt.addWarning,
		EnableWeb:           cfg.Web.IsEnabled() && !cfg.Security.NetworkOff(),
		DenyNetwork:         cfg.Security.NetworkOff(),
		WebSearchBackend:    cfg.Web.SearchProvider,
		WebMaxExtractChars:  cfg.Web.MaxExtractChars,
		EnableRunGo:         true,
		ScriptBridgeNetwork: cfg.Tools.ScriptBridge.Network,
		DisableSyntaxCheck:  !cfg.Tools.SyntaxCheckEnabled(),
		Backend:             rt.ExecBackend,
		Env:                 rt.Env,
		// SSH cannot see the host workspace; keep the local file tools only
		// when the operator explicitly opted in (they are not the remote files).
		AllowUnconfinedFileTools: cfg.Sandbox.SSH.AllowUnconfinedFileTools,
		Extra:                    extras,
		MaxConcurrent:            cfg.Subagent.MaxConcurrent,
		AllowedTools:             allowed,
		DisallowedTools:          cfg.Tools.Disabled,
		FileSafety: tools.FileSafetyOptions{
			DisableInstructionGate: !cfg.Security.ProtectInstructionFilesEnabled(),
			InstructionPatterns:    cfg.Security.ProtectedInstructionExtraPatterns,
		},
	})
	// vision_analyze: analyze image files or URLs with the session's model.
	// Registered here rather than in BuildStandardRegistry so the tool gets a
	// one-shot call bound to this session's provider and model; subagents
	// inherit it through BaseRegistry below. A session tool allow-list
	// (webhook/cron) also applies here, since this registration happens after
	// the registry filter.
	visionAllowed := globalAllows("vision_analyze")
	if allowed != nil {
		visionAllowed = false
		for _, name := range allowed {
			if name == "vision_analyze" {
				visionAllowed = globalAllows(name)
				break
			}
		}
	}
	// vision_analyze reads local image files, so it is part of the same
	// file-surface gate as the file tools: a backend that does not see the
	// host workspace (SSH) gets it only with the explicit local-tools opt-in,
	// and then confined to the workspace like the confined file tools.
	hostFS := tools.BackendSeesHostWorkspace(rt.ExecBackend)
	if provider != nil && visionAllowed && (hostFS || cfg.Sandbox.SSH.AllowUnconfinedFileTools) {
		vision := tools.NewVisionTool(workDir, func(ctx context.Context, req tools.VisionRequest) (string, error) {
			// Vision is a model call outside the main loop; enforce the same
			// budget gate so pause mode stops it too.
			budgetSession := ""
			if excludeSessionID != nil {
				budgetSession = excludeSessionID()
			}
			if exceeded, msg := agent.CheckSpendBudget(ctx, rt.Store, cfg.Budget, budgetSession, time.Now()); exceeded &&
				!strings.EqualFold(strings.TrimSpace(cfg.Budget.OnExceed), config.BudgetWarn) {
				return "", fmt.Errorf("vision_analyze: %w: %s", agent.ErrBudgetExceeded, msg)
			}
			visionCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			resp, err := llm.Collect(visionCtx, provider, llm.ChatRequest{
				Model:        model,
				SystemPrompt: llm.VisionToolSystemPrompt,
				Messages: []llm.Message{{
					Role:    llm.RoleUser,
					Content: req.Prompt,
					Images:  []llm.ImagePart{{MIMEType: req.MIMEType, Data: req.Data, Filename: req.Filename}},
				}},
				MaxTokens: 1500,
				CacheTTL:  "off", // one-shot
			}, nil)
			if err != nil {
				return "", err
			}
			rt.recordUsage("vision", budgetSession, provider.Name(), model, resp.Usage)
			return resp.Content, nil
		})
		vision.DenyNetwork = cfg.Security.NetworkOff()
		vision.SetConfined(!hostFS)
		registry.Register(vision)
	}

	if cfg.Subagent.MaxDepth <= 0 {
		return registry, pm, nil, nil
	}

	prompt, err := agent.BuildSystemPrompt(agent.PromptInputs{
		SoulPath:        rt.Paths.SoulFile,
		WorkingDir:      workDir,
		Memory:          rt.Memory,
		Skills:          rt.SkillsLoader,
		NetworkOff:      cfg.Security.NetworkOff(),
		LoadCursorRules: cfg.Context.LoadCursorRules,
	})
	if err != nil {
		if pm != nil {
			rt.releaseProcessManager(pm)
		}
		return nil, nil, nil, fmt.Errorf("build system prompt: %w", err)
	}
	idleSeconds := cfg.IdleTimeoutSeconds
	if idleSeconds == 0 {
		idleSeconds = config.DefaultIdleTimeoutSeconds
	}
	sub := agent.NewSubagentRunner(agent.SubagentConfig{
		Provider:         provider,
		Model:            model,
		MaxTokens:        cfg.MaxTokens,
		MaxConcurrent:    cfg.Subagent.MaxConcurrent,
		MaxDepth:         cfg.Subagent.MaxDepth,
		MaxIterations:    cfg.Subagent.MaxIterations,
		AllowedTools:     cfg.Subagent.AllowedTools,
		BaseSystemPrompt: prompt,
		BaseRegistry:     registry,
		DefaultWorkDir:   workDir,
		Store:            rt.Store,
		SessionID:        excludeSessionID,
		Budget:           cfg.Budget,
		Hooks:            rt.Hooks,
		Guardrails:       cfg.Guardrails,
		IdleTimeout:      time.Duration(idleSeconds) * time.Second,
		OnUsage: func(sessionID, providerName, usedModel string, usage llm.Usage) {
			rt.recordUsage("subagent", sessionID, providerName, usedModel, usage)
		},
	}, 0)
	if globalAllows("delegate_task") {
		registry.Register(tools.NewDelegateTool(sub.RunTasks, cfg.Subagent.MaxConcurrent))
	}
	jobs := sub.AgentJobs()
	if jobs != nil && globalAllows("agent_manage") {
		registry.Register(tools.NewAgentManageTool(jobs))
	}
	return registry, pm, jobs, nil
}

func (rt *Runtime) releaseProcessManager(pm *tools.ProcessManager) {
	if pm == nil {
		return
	}
	pm.CloseAll()
	rt.procMu.Lock()
	for i, existing := range rt.procManagers {
		if existing == pm {
			rt.procManagers = append(rt.procManagers[:i], rt.procManagers[i+1:]...)
			break
		}
	}
	rt.procMu.Unlock()
}

func (rt *Runtime) releaseRunner(runner *agent.SessionRunner) {
	if runner == nil {
		return
	}
	rt.runnerMu.Lock()
	var pm *tools.ProcessManager
	for i, existing := range rt.runners {
		if existing == runner {
			rt.runners = append(rt.runners[:i], rt.runners[i+1:]...)
			break
		}
	}
	if rt.runnerPM != nil {
		pm = rt.runnerPM[runner]
		delete(rt.runnerPM, runner)
	}
	rt.runnerMu.Unlock()
	rt.releaseProcessManager(pm)
}

// RunnerOptions describes one session to open.
type RunnerOptions struct {
	Source         string
	ExternalChatID string
	ResumeID       string
	WorkDir        string
	Guard          *tools.CommandGuard
	// ExtraTools are added to this session's registry only (for example MCP
	// servers supplied by an ACP client).
	ExtraTools []tools.Tool
	// ReplaceMCPTools drops the runtime's shared MCP tools from this session;
	// ExtraTools then supply its entire MCP surface. The web UI sets it for
	// turns carrying a per-visitor credential, so a tool that credential
	// cannot see never runs under the profile's service token.
	ReplaceMCPTools bool
	// AllowedTools, when non-nil, restricts this session's registry to the
	// named tools (fail closed). Webhook and cron sessions use it.
	AllowedTools []string
	// AllowDangerous lets this session's cronjob_manage accept
	// allow_dangerous=true; false removes the field from the model's schema.
	AllowDangerous bool
	// MaxIterations overrides config.MaxIterations for this session when > 0.
	MaxIterations int
	// DeferPersist mints the session id now but stores the row only on the
	// first turn; ACP uses it so session/new probes leave no empty rows.
	DeferPersist bool
	// StoreOverride replaces rt.Store for this session. Ephemeral admin turns
	// pass a per-request in-memory store so no transcript reaches disk.
	StoreOverride *store.Store
	// ConfigOverride replaces rt.Cfg for this session's registry and
	// iteration cap (nil keeps rt.Cfg). The shared runtime config is never
	// mutated.
	ConfigOverride *config.Config
	// SoulOverride replaces the profile soul prompt for this session with a
	// minimal system prompt (soul + runtime context).
	SoulOverride string
	// DisableToolOutputSpill keeps tool output in memory instead of writing
	// oversized results under Paths.TmpDir (ephemeral admin turns).
	DisableToolOutputSpill bool
	// InlineToolOutputLimit, with DisableToolOutputSpill, bounds tool results
	// in memory (rune-safe head/tail) instead of spilling them to a file.
	InlineToolOutputLimit int
	// DisableTitleGeneration skips the auxiliary title-model call for this
	// session (ephemeral admin turns must not bill background model calls).
	DisableTitleGeneration bool
	// DisableAutoContinue stops a chat turn from auto-answering its own
	// closing follow-up offer ("要我接著列剩下的嗎？"); the reply stays the
	// answer the visitor reads.
	DisableAutoContinue bool
}

// NewSessionRunner opens a new (or resumed) session wired with the full tool
// set: standard tools, MCP tools, cron management and delegation.
func (rt *Runtime) NewSessionRunner(ctx context.Context, opts RunnerOptions) (*agent.SessionRunner, error) {
	guard := opts.Guard
	if guard == nil {
		guard = rt.ApprovalGuard("")
	}
	runStore := rt.Store
	if opts.StoreOverride != nil {
		runStore = opts.StoreOverride
	}
	baseCfg := rt.Cfg
	if opts.ConfigOverride != nil {
		baseCfg = opts.ConfigOverride
	}
	workDir := strings.TrimSpace(opts.WorkDir)
	if workDir == "" {
		workDir = rt.WorkDir
	}
	source := strings.TrimSpace(opts.Source)
	if source == "" {
		source = "cli"
	}
	// Inbound webhook sessions run untrusted payloads: the tool surface
	// defaults to the webhook-safe preset (read-only lookup tools) unless the
	// operator configured a tools.webhook allow-list. Cron sessions default
	// to the standard set minus cronjob_manage; allow_dangerous in the cron
	// tool schema follows cron.allow_dangerous_from_agent.
	allowedTools, allowDangerous := sessionToolPolicy(rt.Cfg, source, opts.AllowedTools, opts.AllowDangerous)

	// A resumed session may have run on a different provider/model; use the
	// stored values so the right endpoint and model are used.
	provider := rt.Provider
	model := rt.Cfg.Model
	if resumeID := strings.TrimSpace(opts.ResumeID); resumeID != "" {
		if sess, err := runStore.GetSession(ctx, resumeID); err == nil {
			kind := firstNonEmpty(sess.Provider, rt.Cfg.Provider)
			model = firstNonEmpty(sess.Model, model)
			if !strings.EqualFold(kind, rt.Cfg.Provider) {
				p, perr := rt.ProviderFor(kind, model)
				if perr != nil {
					// The stored provider may no longer be reachable (expired
					// login, edited config); resume on the configured provider
					// rather than refusing with advice that cannot help.
					rt.addWarning(fmt.Sprintf("resumed session provider %q is unavailable; using %q: %v",
						kind, rt.Cfg.Provider, perr))
					model = rt.Cfg.Model
				} else {
					provider = p
				}
			}
		}
	}

	// The registry's session_search exclusion needs the session ID, which only
	// exists after the runner is built.
	var (
		holderMu sync.Mutex
		holder   *agent.SessionRunner
	)
	excludeSessionID := func() string {
		holderMu.Lock()
		defer holderMu.Unlock()
		if holder == nil {
			return ""
		}
		return holder.SessionID()
	}

	// Gateway-backed tools (send_message) need the live platform adapters,
	// so only a process that installed the provider has them. They merge
	// into the session extras and pass the same allow-list filter below, so
	// restricted sessions (webhook, cron) only see them when their policy
	// names the tool.
	extra := opts.ExtraTools
	if rt.gatewaySendTools != nil {
		if gatewayTools := rt.gatewaySendTools(workDir); len(gatewayTools) > 0 {
			extra = append(append([]tools.Tool(nil), opts.ExtraTools...), gatewayTools...)
		}
	}

	registry, pm, agentJobs, err := rt.buildRegistryWithConfig(baseCfg, workDir, provider, model, guard, excludeSessionID, extra, allowedTools, allowDangerous, opts.ReplaceMCPTools)
	if err != nil {
		return nil, err
	}

	titleProvider := rt.TitleProvider
	titleModel := rt.TitleModel
	if opts.DisableTitleGeneration {
		titleProvider = nil
		titleModel = ""
	}
	runner, err := agent.NewSessionRunner(ctx, agent.RunnerConfig{
		Config:                 cfgForRunner(baseCfg, opts.MaxIterations),
		Paths:                  rt.Paths,
		Store:                  runStore,
		Memory:                 rt.Memory,
		SkillsLoader:           rt.SkillsLoader,
		SkillsManager:          rt.SkillsManager,
		ReviewMemory:           rt.ReviewMemoryWriter(),
		ReviewSkillsManager:    rt.ReviewSkillsManager(),
		Provider:               provider,
		SummaryProvider:        rt.SummaryProvider,
		Hooks:                  rt.Hooks,
		SoulOverride:           opts.SoulOverride,
		DisableToolOutputSpill: opts.DisableToolOutputSpill,
		InlineToolOutputLimit:  opts.InlineToolOutputLimit,
		DisableAutoContinue:    opts.DisableAutoContinue,

		CompressionProvider: rt.CompressionProvider,
		CompressionModel:    rt.CompressionModel,
		TitleProvider:       titleProvider,
		TitleModel:          titleModel,
		ReviewProvider:      rt.ReviewProvider,
		ReviewModel:         rt.ReviewModel,
		Registry:            registry,
		WorkingDir:          workDir,
		Source:              source,
		ExternalChatID:      opts.ExternalChatID,
		DeferPersist:        opts.DeferPersist,
		Guard:               guard,
		Backend:             rt.ExecBackend,
		AgentJobs:           agentJobs,
	}, opts.ResumeID)
	if err != nil {
		rt.releaseProcessManager(pm)
		return nil, err
	}
	holderMu.Lock()
	holder = runner
	holderMu.Unlock()

	rt.runnerMu.Lock()
	rt.runners = append(rt.runners, runner)
	if pm != nil {
		if rt.runnerPM == nil {
			rt.runnerPM = make(map[*agent.SessionRunner]*tools.ProcessManager)
		}
		rt.runnerPM[runner] = pm
	}
	rt.runnerMu.Unlock()
	return runner, nil
}

// cfgForRunner returns cfg, optionally with this session's iteration cap
// overridden. The shared runtime config is never mutated.
func cfgForRunner(cfg *config.Config, maxIterations int) *config.Config {
	if cfg == nil || maxIterations <= 0 {
		return cfg
	}
	clone := *cfg
	clone.MaxIterations = maxIterations
	return &clone
}

// firstNonEmpty returns the first non-blank string.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// CronFailureHook returns the scheduler callback for on_cron_fail, or nil when
// no hook is configured.
func (rt *Runtime) CronFailureHook() func(context.Context, *store.CronJob, *store.CronRun) {
	if rt == nil || rt.Hooks == nil {
		return nil
	}
	return func(ctx context.Context, job *store.CronJob, run *store.CronRun) {
		_ = rt.Hooks.CronFail(ctx, hooks.Event{
			JobID:     job.ID,
			JobName:   job.Name,
			RunID:     run.ID,
			RunStatus: run.Status,
			Error:     hooks.Truncate(run.Error),
		})
	}
}

// MakeCronJobExecutor adapts the runtime to cron.JobExecutor. Each run gets an
// isolated session (source "cron"). Dangerous commands are refused unless the
// job opted in with allow_dangerous AND the profile is not locked to
// deny-dangerous or plan.
func MakeCronJobExecutor(rt *Runtime) cron.JobExecutor {
	return func(ctx context.Context, job *store.CronJob) (string, error) {
		if job == nil {
			return "", errors.New("cron: nil job")
		}
		profileMode := ""
		if rt.Cfg != nil {
			profileMode = strings.ToLower(strings.TrimSpace(rt.Cfg.ApprovalMode))
		}
		profileLocked := profileMode == config.ApprovalDenyDangerous || profileMode == config.ApprovalPlan
		mode := config.ApprovalDenyDangerous
		if profileMode == config.ApprovalPlan {
			mode = config.ApprovalPlan
		}
		if job.AllowDangerous && !profileLocked {
			mode = config.ApprovalYOLO
		}
		guard := rt.ApprovalGuard(mode)
		runner, err := rt.NewSessionRunner(ctx, RunnerOptions{
			Source: "cron",
			Guard:  guard,
		})
		if err != nil {
			return "", fmt.Errorf("cron: start session: %w", err)
		}
		defer func() {
			drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = runner.ShutdownBackground(drainCtx)
			cancel()
			rt.releaseRunner(runner)
		}()

		result, runErr := runner.RunTurn(ctx, job.Prompt, nil)
		if result != nil {
			if text := strings.TrimSpace(result.FinalText); text != "" {
				return text, runErr
			}
		}
		if runErr != nil {
			return "", runErr
		}
		if result != nil && result.ToolCallsExecuted > 0 {
			return fmt.Sprintf("completed %d tool call(s)", result.ToolCallsExecuted), nil
		}
		return "(no output)", nil
	}
}
