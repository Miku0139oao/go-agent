package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"go-agent/internal/agent"
	"go-agent/internal/config"
	"go-agent/internal/cron"
	"go-agent/internal/llm"
	"go-agent/internal/mcp"
	"go-agent/internal/memory"
	"go-agent/internal/skills"
	"go-agent/internal/store"
	"go-agent/internal/tools"
)

// mcpConnectTimeout bounds how long startup waits for all MCP servers.
const mcpConnectTimeout = 30 * time.Second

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

	Store         *store.Store
	Memory        *memory.Store
	SkillsLoader  *skills.Loader
	SkillsManager *skills.Manager
	MCP           *mcp.Manager

	Provider        llm.Provider
	SummaryProvider llm.Provider

	// Warnings holds non-fatal startup problems (MCP servers that failed,
	// ...) for the caller to print.
	Warnings []string

	procMu       sync.Mutex
	procManagers []*tools.ProcessManager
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
	// SkipMCP disables MCP server connections (status/list commands that only
	// need the store).
	SkipMCP bool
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
	workDir := strings.TrimSpace(opts.WorkDir)
	if workDir == "" {
		if wd, err := os.Getwd(); err == nil {
			workDir = wd
		}
	}

	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		return nil, err
	}
	cfg, paths, err := config.Load(home)
	if err != nil {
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
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	st, err := store.Open(paths.StateDB)
	if err != nil {
		return nil, err
	}

	rt := &Runtime{
		HomeDir: home,
		WorkDir: workDir,
		Cfg:     cfg,
		Paths:   paths,
		Store:   st,
		Memory: memory.New(paths.MemoriesDir,
			cfg.Memory.MemoryCharLimit, cfg.Memory.UserCharLimit),
		SkillsLoader: newSkillsLoader(cfg, paths),
		MCP:          mcp.NewManager(),
	}
	rt.SkillsManager = skills.NewManager(paths.SkillsDir, rt.SkillsLoader)

	rt.Provider, err = rt.newProvider(cfg.Provider)
	if err != nil {
		_ = rt.Close()
		return nil, err
	}
	if strings.TrimSpace(cfg.SummaryModel) != "" {
		rt.SummaryProvider, err = rt.newProvider(cfg.Provider)
		if err != nil {
			rt.Warnings = append(rt.Warnings, "summary model provider unavailable: "+err.Error())
			rt.SummaryProvider = nil
		}
	}

	if !opts.SkipMCP {
		rt.connectMCP(ctx)
	}
	return rt, nil
}

// newProvider builds a provider for providerKind. BaseURL is applied only for
// the configured provider, so switching to a different provider kind does not
// inherit an unrelated endpoint override.
func (rt *Runtime) newProvider(providerKind string) (llm.Provider, error) {
	kind := strings.ToLower(strings.TrimSpace(providerKind))
	if kind == "" {
		kind = rt.Cfg.Provider
	}
	probe := *rt.Cfg
	probe.Provider = kind
	baseURL := ""
	if kind == rt.Cfg.Provider {
		baseURL = rt.Cfg.BaseURL
	}
	return llm.NewProvider(llm.ProviderConfig{
		Kind:    kind,
		BaseURL: baseURL,
		APIKey:  probe.ResolveAPIKey(),
	})
}

// ProviderFor builds a provider suitable for model switching. This is the
// ProviderFactory handed to the gateway router and to /model in the TUI.
func (rt *Runtime) ProviderFor(providerKind, _ string) (llm.Provider, error) {
	return rt.newProvider(providerKind)
}

// connectMCP starts every enabled MCP server. Partial failures are warnings;
// startup continues.
func (rt *Runtime) connectMCP(ctx context.Context) {
	servers := make([]mcp.ServerConfig, 0, len(rt.Cfg.MCPServers))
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
		servers = append(servers, mcp.ServerConfig{
			Name:      name,
			Transport: cfg.Transport,
			Command:   cfg.Command,
			Args:      cfg.Args,
			Env:       config.ExpandEnvMap(cfg.Env),
			URL:       config.ExpandEnvString(cfg.URL),
			Headers:   config.ExpandEnvMap(cfg.Headers),
		})
	}
	if len(servers) == 0 {
		return
	}
	connectCtx, cancel := context.WithTimeout(ctx, mcpConnectTimeout)
	defer cancel()
	for _, err := range rt.MCP.ConnectAll(connectCtx, servers) {
		rt.Warnings = append(rt.Warnings, err.Error())
	}
}

// Close releases background processes, MCP sessions and the store.
func (rt *Runtime) Close() error {
	if rt == nil {
		return nil
	}
	rt.procMu.Lock()
	pms := append([]*tools.ProcessManager(nil), rt.procManagers...)
	rt.procManagers = nil
	rt.procMu.Unlock()
	for _, pm := range pms {
		pm.CloseAll()
	}

	var errs []error
	if rt.MCP != nil {
		errs = append(errs, rt.MCP.Close())
	}
	if rt.Store != nil {
		errs = append(errs, rt.Store.Close())
	}
	return errors.Join(errs...)
}

// ApprovalGuard creates a command guard for this process. mode overrides
// cfg.ApprovalMode when non-empty.
func (rt *Runtime) ApprovalGuard(mode string) *tools.CommandGuard {
	if strings.TrimSpace(mode) == "" {
		mode = rt.Cfg.ApprovalMode
	}
	return tools.NewCommandGuard(toolsApprovalMode(mode), nil)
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
	default:
		return tools.ApprovalAsk
	}
}

// ExtraTools returns the non-standard tools every session registry receives:
// the MCP server tools and the cron management tool.
func (rt *Runtime) ExtraTools() []tools.Tool {
	extras := make([]tools.Tool, 0, len(rt.MCP.Tools())+1)
	extras = append(extras, rt.MCP.Tools()...)
	if rt.Store != nil {
		extras = append(extras, cron.NewManageTool(rt.Store))
	}
	return extras
}

// BuildRegistry assembles the standard registry plus extra tools and, when
// subagents are enabled, delegate_task. provider/model are the session's
// effective values (they differ from the config when resuming a session that
// used another model).
func (rt *Runtime) BuildRegistry(provider llm.Provider, model string, guard *tools.CommandGuard, excludeSessionID func() string) (*tools.Registry, error) {
	cfg := rt.Cfg
	pm := tools.NewProcessManager(rt.WorkDir, guard)
	rt.procMu.Lock()
	rt.procManagers = append(rt.procManagers, pm)
	rt.procMu.Unlock()

	registry := agent.BuildStandardRegistry(agent.StandardRegistryOpts{
		WorkDir:          rt.WorkDir,
		Guard:            guard,
		ProcessManager:   pm,
		Memory:           rt.Memory,
		SkillsLoader:     rt.SkillsLoader,
		SkillsManager:    rt.SkillsManager,
		Store:            rt.Store,
		ExcludeSessionID: excludeSessionID,
		EnableWeb:        true,
		Extra:            rt.ExtraTools(),
		MaxConcurrent:    cfg.Subagent.MaxConcurrent,
	})
	if cfg.Subagent.MaxDepth <= 0 {
		return registry, nil
	}

	prompt, err := agent.BuildSystemPrompt(agent.PromptInputs{
		SoulPath:   rt.Paths.SoulFile,
		WorkingDir: rt.WorkDir,
		Memory:     rt.Memory,
		Skills:     rt.SkillsLoader,
	})
	if err != nil {
		return nil, fmt.Errorf("build system prompt: %w", err)
	}
	sub := agent.NewSubagentRunner(agent.SubagentConfig{
		Provider:         provider,
		Model:            model,
		MaxTokens:        cfg.MaxTokens,
		MaxConcurrent:    cfg.Subagent.MaxConcurrent,
		MaxDepth:         cfg.Subagent.MaxDepth,
		MaxIterations:    cfg.Subagent.MaxIterations,
		BaseSystemPrompt: prompt,
		BaseRegistry:     registry,
		DefaultWorkDir:   rt.WorkDir,
	}, 0)
	registry.Register(tools.NewDelegateTool(sub.RunTasks, cfg.Subagent.MaxConcurrent))
	return registry, nil
}

// RunnerOptions describes one session to open.
type RunnerOptions struct {
	Source         string
	ExternalChatID string
	ResumeID       string
	WorkDir        string
	Guard          *tools.CommandGuard
}

// NewSessionRunner opens a new (or resumed) session wired with the full tool
// set: standard tools, MCP tools, cron management and delegation.
func (rt *Runtime) NewSessionRunner(ctx context.Context, opts RunnerOptions) (*agent.SessionRunner, error) {
	guard := opts.Guard
	if guard == nil {
		guard = rt.ApprovalGuard("")
	}
	workDir := strings.TrimSpace(opts.WorkDir)
	if workDir == "" {
		workDir = rt.WorkDir
	}
	source := strings.TrimSpace(opts.Source)
	if source == "" {
		source = "cli"
	}

	// A resumed session may have run on a different provider/model; use the
	// stored values so the right endpoint and model are used.
	provider := rt.Provider
	model := rt.Cfg.Model
	if resumeID := strings.TrimSpace(opts.ResumeID); resumeID != "" {
		if sess, err := rt.Store.GetSession(ctx, resumeID); err == nil {
			kind := firstNonEmpty(sess.Provider, rt.Cfg.Provider)
			model = firstNonEmpty(sess.Model, model)
			if kind != rt.Cfg.Provider {
				p, perr := rt.ProviderFor(kind, model)
				if perr != nil {
					return nil, perr
				}
				provider = p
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

	registry, err := rt.BuildRegistry(provider, model, guard, excludeSessionID)
	if err != nil {
		return nil, err
	}

	runner, err := agent.NewSessionRunner(ctx, agent.RunnerConfig{
		Config:          rt.Cfg,
		Paths:           rt.Paths,
		Store:           rt.Store,
		Memory:          rt.Memory,
		SkillsLoader:    rt.SkillsLoader,
		SkillsManager:   rt.SkillsManager,
		Provider:        provider,
		SummaryProvider: rt.SummaryProvider,
		Registry:        registry,
		WorkingDir:      workDir,
		Source:          source,
		ExternalChatID:  opts.ExternalChatID,
		Guard:           guard,
	}, opts.ResumeID)
	if err != nil {
		return nil, err
	}
	holderMu.Lock()
	holder = runner
	holderMu.Unlock()
	return runner, nil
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

// MakeCronJobExecutor adapts the runtime to cron.JobExecutor. Each run gets an
// isolated session (source "cron"). Dangerous commands are refused unless the
// job opted in with allow_dangerous, in which case the guard runs in yolo mode.
func MakeCronJobExecutor(rt *Runtime) cron.JobExecutor {
	return func(ctx context.Context, job *store.CronJob) (string, error) {
		if job == nil {
			return "", errors.New("cron: nil job")
		}
		mode := config.ApprovalDenyDangerous
		if job.AllowDangerous {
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
