package cli

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/acp"
	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/mcp"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// newACPCmd builds `go-agent acp`, which serves the Agent Client Protocol over
// stdio so editors and IDEs (Zed, JetBrains, T3 Code, ...) can drive go-agent.
func newACPCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "acp",
		Short: "Serve the Agent Client Protocol over stdio for editors and IDEs",
		Long: `Speak ACP v1 (JSON-RPC 2.0, newline-delimited) on stdin/stdout.

stdout carries protocol frames only; every diagnostic goes to stderr so the
stream stays parseable by the client.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runACP(cmd)
		},
	}
}

// runACP boots the runtime and serves ACP until the client disconnects or the
// process receives a signal.
func runACP(cmd *cobra.Command) error {
	ctx, stop := commandSignalContext(cmd)
	defer stop()

	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	rt, err := LoadRuntime(ctx, RuntimeOptions{
		HomeDir: home,
		WorkDir: workdirFromCmd(cmd),
	})
	if err != nil {
		return err
	}

	// Deferred cleanup runs LIFO: the runtime (which flushes background reviews)
	// must close before the per-session MCP connections those reviews may use.
	backend := &acpBackend{rt: rt}
	defer backend.close()
	defer func() { _ = rt.Close() }()

	// Warnings must never reach stdout: stdout is the JSON-RPC channel.
	printWarnings(cmd, rt.WarningsSnapshot())
	rt.StartCurator(ctx)

	// Report the real build version over ACP so clients can tell binary builds
	// apart (e.g. "0.1.0" would hide a stale install behind a newer config).
	if v := strings.TrimSpace(BuildVersion); v != "" && v != "dev" {
		acp.AgentVersion = v
	}

	server := acp.NewServer(backend, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
	return server.Serve(ctx)
}

// ---------------------------------------------------------------------------
// backend
// ---------------------------------------------------------------------------

// acpBackend adapts Runtime sessions to the acp.Backend interface.
type acpBackend struct {
	rt *Runtime

	mu       sync.Mutex
	sessions []*acpSession
}

// NewSession creates a fresh session rooted at cwd.
func (b *acpBackend) NewSession(ctx context.Context, cwd string, servers []acp.MCPServerSpec, ask acp.PermissionFunc) (acp.Session, error) {
	return b.openSession(ctx, "", cwd, servers, ask)
}

// LoadSession reopens a persisted session and replays its history.
func (b *acpBackend) LoadSession(ctx context.Context, sessionID, cwd string, servers []acp.MCPServerSpec, ask acp.PermissionFunc) (acp.Session, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("acp: session id is required")
	}
	return b.openSession(ctx, sessionID, cwd, servers, ask)
}

func (b *acpBackend) openSession(ctx context.Context, resumeID, cwd string, servers []acp.MCPServerSpec, ask acp.PermissionFunc) (acp.Session, error) {
	guard := tools.NewCommandGuard(toolsApprovalMode(b.rt.Cfg.ApprovalMode), acpApprovalHandler{ask: ask})
	guard.SetDenyNetwork(b.rt.Cfg.Security.NetworkOff())
	guard.SetDenyCommands(b.rt.Cfg.Security.DenyCommands)
	guard.SetAllowCommands(b.rt.Cfg.Security.AllowCommands)
	guard.SetAllowGoCode(b.rt.Cfg.Security.AllowGoCode)
	guard.SetAllowGoRisks(b.rt.Cfg.Security.AllowGoRisks)

	var (
		mgr    *mcp.Manager
		extras []tools.Tool
	)
	if len(servers) > 0 {
		mgr = mcp.NewManager()
		mgr.SetDenyNetwork(b.rt.Cfg.Security.NetworkOff())
		mgr.SetEnvResolver(b.rt.Env)
		cfgs := make([]mcp.ServerConfig, 0, len(servers))
		for _, spec := range servers {
			cfg := mcpConfigFromACP(spec)
			if b.rt.Cfg.Security.NetworkOff() && mcp.IsNetworkTransport(cfg) {
				// security.network=off also covers client-supplied MCP servers:
				// refuse the network transport instead of granting egress.
				continue
			}
			cfgs = append(cfgs, cfg)
		}
		mcpCtx, cancelMCP := context.WithTimeout(ctx, mcpConnectTimeout)
		errs := mgr.ConnectAll(mcpCtx, cfgs)
		cancelMCP()
		if len(errs) > 0 {
			_ = mgr.Close()
			return nil, errors.Join(errs...)
		}
		if len(cfgs) == 0 {
			_ = mgr.Close()
			mgr = nil
		} else {
			// Expose client-supplied MCP tools lazily too: one search/describe/call
			// tool set keeps the session prompt small no matter how many tools the
			// client's servers advertise.
			extras = mcp.NewLazyTools(mgr)
		}
	}

	runner, err := b.rt.NewSessionRunner(ctx, RunnerOptions{
		Source: "acp",
		// A fresh ACP session mints its id now but only reaches the store on
		// the first prompt: clients like T3 Code re-probe the provider every
		// few minutes with session/new, and eagerly persisted rows left
		// hundreds of empty sessions behind.
		DeferPersist: strings.TrimSpace(resumeID) == "",
		ResumeID:     resumeID,
		WorkDir:      strings.TrimSpace(cwd),
		Guard:        guard,
		ExtraTools:   extras,
	})
	if err != nil {
		if mgr != nil {
			_ = mgr.Close()
		}
		return nil, err
	}

	sess := &acpSession{rt: b.rt, runner: runner, guard: guard, mcp: mgr}
	b.mu.Lock()
	b.sessions = append(b.sessions, sess)
	b.mu.Unlock()
	return sess, nil
}

// close releases every per-session MCP connection this backend opened.
func (b *acpBackend) close() {
	b.mu.Lock()
	sessions := b.sessions
	b.sessions = nil
	b.mu.Unlock()
	for _, sess := range sessions {
		sess.close()
	}
}

// mcpConfigFromACP converts a client-supplied MCP server spec. ACP's legacy
// "sse" transport is served by the streamable HTTP client.
func mcpConfigFromACP(spec acp.MCPServerSpec) mcp.ServerConfig {
	transport := strings.ToLower(strings.TrimSpace(spec.Type))
	if transport == "sse" {
		transport = "http"
	}
	cfg := mcp.ServerConfig{
		Name:      spec.Name,
		Transport: transport,
		Command:   spec.Command,
		Args:      spec.Args,
		URL:       spec.URL,
	}
	if len(spec.Env) > 0 {
		cfg.Env = make(map[string]string, len(spec.Env))
		for _, env := range spec.Env {
			cfg.Env[env.Name] = env.Value
		}
	}
	if len(spec.Headers) > 0 {
		cfg.Headers = make(map[string]string, len(spec.Headers))
		for _, header := range spec.Headers {
			cfg.Headers[header.Name] = header.Value
		}
	}
	return cfg
}

// ---------------------------------------------------------------------------
// approval bridge
// ---------------------------------------------------------------------------

// acpApprovalHandler adapts an acp.PermissionFunc to tools.ApprovalHandler.
type acpApprovalHandler struct {
	ask acp.PermissionFunc
}

func (h acpApprovalHandler) RequestApproval(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	if h.ask == nil {
		return tools.DecisionDeny, nil
	}
	callID := strings.TrimSpace(tools.ToolCallIDFromContext(ctx))
	if callID == "" {
		callID = req.ID
	}
	decision, err := h.ask(ctx, acp.PermissionRequest{
		ToolCallID: callID,
		Title:      req.Command,
		Kind:       acp.ToolKindExecute,
		Command:    req.Command,
		Reason:     req.Reason,
	})
	if err != nil {
		return tools.DecisionDeny, err
	}
	switch decision {
	case acp.DecisionAllowOnce:
		return tools.DecisionAllowOnce, nil
	case acp.DecisionAllowAlways:
		return tools.DecisionAllowSession, nil
	default:
		return tools.DecisionDeny, nil
	}
}

// ---------------------------------------------------------------------------
// session
// ---------------------------------------------------------------------------

// acpSession wraps one agent.SessionRunner.
type acpSession struct {
	rt        *Runtime
	runner    *agent.SessionRunner
	guard     *tools.CommandGuard
	mcp       *mcp.Manager
	closeOnce sync.Once
}

// ID returns the persisted session identifier.
func (s *acpSession) ID() string { return s.runner.SessionID() }

// CurrentMode reports the approval mode as the ACP mode id.
func (s *acpSession) CurrentMode() string { return string(guardModeOf(s.guard)) }

// Modes advertises the approval modes ACP clients may switch between.
func (s *acpSession) Modes() []acp.SessionMode {
	return []acp.SessionMode{
		{ID: string(tools.ApprovalPlan), Name: "Plan", Description: "Read-only: investigate and propose a plan; no changes"},
		{ID: string(tools.ApprovalAsk), Name: "Ask", Description: "Ask before dangerous commands"},
		{ID: string(tools.ApprovalAskAll), Name: "Ask All", Description: "Ask before every command"},
		{ID: string(tools.ApprovalDenyDangerous), Name: "Deny Dangerous", Description: "Refuse dangerous commands, allow the rest"},
		{ID: string(tools.ApprovalYOLO), Name: "YOLO", Description: "Run every command without asking"},
	}
}

// Steer queues mid-turn guidance for the running prompt (acp.SteerProvider).
func (s *acpSession) Steer(text string) bool {
	return s.runner.Steer(text)
}

// RunPrompt runs one turn, forwarding streaming events to sink. A prompt that
// starts with /goal runs the goal loop instead of a single turn: with
// --verify it repeats until the command passes, without one until the agent
// reports [DONE] or [BLOCKED: reason].
func (s *acpSession) RunPrompt(ctx context.Context, in acp.PromptInput, sink func(acp.TurnEvent)) error {
	images := make([]llm.ImagePart, 0, len(in.Images))
	for _, img := range in.Images {
		images = append(images, llm.ImagePart{
			MIMEType: img.MIMEType,
			Data:     img.Data,
			Filename: img.URI,
		})
	}
	if strings.TrimSpace(in.Text) == "" && len(images) == 0 {
		return errors.New("acp: empty prompt")
	}

	if opts, isGoal, perr := agent.ParseGoalDirective(in.Text); isGoal {
		return s.runGoalPrompt(ctx, opts, perr, len(images) > 0, sink)
	}

	_, err := s.runner.RunTurnWithMedia(ctx, in.Text, images, acpEventSink(sink, false))
	if errors.Is(err, context.Canceled) {
		return acp.ErrTurnCancelled
	}
	return err
}

// runGoalPrompt runs a /goal directive to completion. Goal notices (cycle
// progress, verification results) surface as assistant text so the client
// shows what the loop is doing; a malformed directive becomes the turn's
// reply instead of a provider failure.
func (s *acpSession) runGoalPrompt(ctx context.Context, opts agent.GoalOptions, parseErr error, hadImages bool, sink func(acp.TurnEvent)) error {
	reply := func(text string) {
		if sink != nil && text != "" {
			sink(acp.TurnEvent{Type: acp.EventTextDelta, Text: text})
		}
	}
	if parseErr != nil {
		reply(parseErr.Error())
		return nil
	}
	if hadImages {
		reply("goal mode works on the text directive; the attached images were ignored.\n\n")
	}
	var res *agent.GoalResult
	var err error
	if strings.TrimSpace(opts.Verify) != "" {
		res, err = agent.RunGoal(ctx, s.runner, opts, acpEventSink(sink, true))
	} else {
		res, err = agent.RunAutonomousGoal(ctx, s.runner, opts, acpEventSink(sink, true))
	}
	if res != nil {
		reply("\n\n" + agent.FormatGoalResult(res, false) + "\n")
	}
	if errors.Is(err, context.Canceled) {
		return acp.ErrTurnCancelled
	}
	return err
}

// acpEventSink maps agent events onto ACP turn events. Goal runs also turn
// notices into assistant text so cycle markers stay visible; ordinary turns
// drop them, as before.
func acpEventSink(sink func(acp.TurnEvent), notices bool) agent.EventSink {
	if sink == nil {
		return nil
	}
	return func(ev agent.Event) {
		switch ev.Type {
		case agent.EventTextDelta:
			sink(acp.TurnEvent{Type: acp.EventTextDelta, Text: ev.Text})
		case agent.EventThinkingDelta:
			sink(acp.TurnEvent{Type: acp.EventThinkingDelta, Text: ev.Text})
		case agent.EventToolStart:
			sink(acp.TurnEvent{
				Type:       acp.EventToolStart,
				ToolCallID: ev.ToolCallID,
				ToolName:   ev.ToolName,
				ToolArgs:   ev.ToolArgs,
			})
		case agent.EventToolEnd:
			sink(acp.TurnEvent{
				Type:       acp.EventToolEnd,
				ToolCallID: ev.ToolCallID,
				ToolName:   ev.ToolName,
				Output:     ev.ToolOutput,
				Err:        ev.ToolErr,
			})
		case agent.EventNotice:
			if notices && strings.TrimSpace(ev.Text) != "" {
				sink(acp.TurnEvent{Type: acp.EventTextDelta, Text: "\n\n_" + ev.Text + "_\n\n"})
			}
		}
	}
}

// SetMode switches the session's approval policy.
func (s *acpSession) SetMode(modeID string) error {
	mode := tools.ApprovalMode(strings.ToLower(strings.TrimSpace(modeID)))
	switch mode {
	case tools.ApprovalPlan, tools.ApprovalAsk, tools.ApprovalAskAll, tools.ApprovalDenyDangerous, tools.ApprovalYOLO:
		s.guard.SetMode(mode)
		return nil
	default:
		return fmt.Errorf("acp: unknown mode %q (want %s, %s, %s, %s or %s)",
			modeID, tools.ApprovalPlan, tools.ApprovalAsk, tools.ApprovalAskAll, tools.ApprovalDenyDangerous, tools.ApprovalYOLO)
	}
}

// ---------------------------------------------------------------------------
// session config options
// ---------------------------------------------------------------------------

// ConfigOption IDs. Clients such as T3 Code also match on the category, but a
// stable id keeps older clients working.
const (
	configIDModel     = "model"
	configIDEffort    = "thought_level"
	configIDMode      = "mode"
	configEffortUnset = "default"
)

// ConfigOptions advertises the session's model, reasoning effort and approval
// mode selectors (acp.ConfigOptionProvider). Modern ACP clients send
// session/set_config_option for these; the legacy options object alone does
// not carry model or effort.
func (s *acpSession) ConfigOptions() []acp.SessionConfigOption {
	return []acp.SessionConfigOption{
		s.modelConfigOption(),
		s.effortConfigOption(),
		s.modeConfigOption(),
	}
}

// SetConfigOption applies one configuration change and returns the refreshed
// option list.
func (s *acpSession) SetConfigOption(ctx context.Context, configID, value string) ([]acp.SessionConfigOption, error) {
	switch strings.ToLower(strings.TrimSpace(configID)) {
	case configIDModel:
		if err := s.SetModel(ctx, value); err != nil {
			return nil, err
		}
	case configIDEffort:
		level := strings.ToLower(strings.TrimSpace(value))
		if level == configEffortUnset {
			level = ""
		}
		if err := s.runner.SetReasoningEffort(level); err != nil {
			return nil, err
		}
	case configIDMode:
		if err := s.SetMode(value); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("acp: unknown config option %q", configID)
	}
	return s.ConfigOptions(), nil
}

// modelConfigOption builds the model picker: the current provider/model plus
// every model the configuration mentions (primary, fallback, auxiliary routes
// and context-window overrides). Values are "provider:model" so a selection
// switches the provider too.
func (s *acpSession) modelConfigOption() acp.SessionConfigOption {
	cfg := s.rt.Cfg
	currentProvider := s.runner.ProviderName()
	currentModel := s.runner.ModelName()

	type modelEntry struct{ provider, model string }
	entries := []modelEntry{{currentProvider, currentModel}}
	add := func(provider, model string) {
		provider = strings.TrimSpace(provider)
		model = strings.TrimSpace(model)
		if model == "" {
			return
		}
		if provider == "" {
			provider = currentProvider
		}
		for _, e := range entries {
			if e.provider == provider && e.model == model {
				return
			}
		}
		entries = append(entries, modelEntry{provider, model})
	}
	if cfg != nil {
		add(cfg.Provider, cfg.Model)
		if cfg.Fallback.Enabled() {
			add(cfg.Fallback.Provider, cfg.Fallback.Model)
		}
		for _, fb := range cfg.FallbackProviders {
			add(fb.Provider, fb.Model)
		}
		aux := []config.AuxModelConfig{
			cfg.Auxiliary.Compression,
			cfg.Auxiliary.Title,
			cfg.Auxiliary.Review,
			cfg.Auxiliary.BTW,
		}
		for _, a := range aux {
			if strings.TrimSpace(a.Model) == "" {
				continue // provider-only overrides inherit the main model
			}
			add(a.Provider, a.Model)
		}
		overrideKeys := make([]string, 0, len(cfg.ContextWindowOverrides))
		for key := range cfg.ContextWindowOverrides {
			overrideKeys = append(overrideKeys, key)
		}
		sort.Strings(overrideKeys)
		for _, key := range overrideKeys {
			if head, tail, ok := strings.Cut(key, ":"); ok {
				add(head, tail)
			} else if !strings.Contains(key, "/") {
				add(currentProvider, key)
			}
		}
	}

	options := make([]acp.SessionConfigOptionValue, 0, len(entries))
	for _, e := range entries {
		value := e.model
		description := ""
		if e.provider != "" {
			value = e.provider + ":" + e.model
			description = "provider: " + e.provider
		}
		options = append(options, acp.SessionConfigOptionValue{
			Value:       value,
			Name:        e.model,
			Description: description,
		})
	}
	current := currentModel
	if currentProvider != "" && currentModel != "" {
		current = currentProvider + ":" + currentModel
	}
	return acp.SessionConfigOption{
		ConfigID:     configIDModel,
		Name:         "Model",
		Category:     acp.ConfigCategoryModel,
		Type:         acp.ConfigOptionTypeSelect,
		CurrentValue: current,
		Options:      options,
	}
}

// effortConfigOption builds the reasoning-effort selector. "default" maps to
// an empty level, i.e. the model's own default.
func (s *acpSession) effortConfigOption() acp.SessionConfigOption {
	options := []acp.SessionConfigOptionValue{
		{Value: configEffortUnset, Name: "Default", Description: "Use the model's default reasoning effort"},
	}
	for _, level := range llm.EffortLevels {
		options = append(options, acp.SessionConfigOptionValue{Value: level, Name: effortDisplayName(level)})
	}
	current := strings.ToLower(strings.TrimSpace(s.runner.ReasoningEffort()))
	if current == "" {
		current = configEffortUnset
	}
	return acp.SessionConfigOption{
		ConfigID:     configIDEffort,
		Name:         "Reasoning Effort",
		Category:     acp.ConfigCategoryThoughtLevel,
		Type:         acp.ConfigOptionTypeSelect,
		CurrentValue: current,
		Options:      options,
	}
}

// modeConfigOption builds the mode selector from the same approval modes the
// legacy modes object advertises.
func (s *acpSession) modeConfigOption() acp.SessionConfigOption {
	modes := s.Modes()
	options := make([]acp.SessionConfigOptionValue, 0, len(modes))
	for _, m := range modes {
		options = append(options, acp.SessionConfigOptionValue{Value: m.ID, Name: m.Name, Description: m.Description})
	}
	return acp.SessionConfigOption{
		ConfigID:     configIDMode,
		Name:         "Mode",
		Category:     acp.ConfigCategoryMode,
		Type:         acp.ConfigOptionTypeSelect,
		CurrentValue: s.CurrentMode(),
		Options:      options,
	}
}

func effortDisplayName(level string) string {
	switch level {
	case "off":
		return "Off"
	case "low":
		return "Low"
	case "medium":
		return "Medium"
	case "high":
		return "High"
	case "xhigh":
		return "Extra High"
	case "max":
		return "Max"
	default:
		return level
	}
}

// SetModel switches the session's provider/model. A "[provider:]model" form
// selects the provider explicitly.
func (s *acpSession) SetModel(ctx context.Context, modelID string) error {
	kind := s.runner.ProviderName()
	model := strings.TrimSpace(modelID)
	if head, tail, ok := strings.Cut(model, ":"); ok && strings.TrimSpace(head) != "" {
		kind, model = strings.TrimSpace(head), strings.TrimSpace(tail)
	}
	if model == "" {
		return errors.New("acp: model id is required")
	}
	provider, err := s.rt.ProviderFor(kind, model)
	if err != nil {
		return err
	}
	return s.runner.SetModel(ctx, kind, model, provider)
}

// History returns the persisted conversation for session/load replay.
func (s *acpSession) History(ctx context.Context) ([]acp.HistoryEntry, error) {
	if s.rt.Store == nil {
		return nil, nil
	}
	msgs, err := s.rt.Store.GetAllMessages(ctx, s.runner.SessionID())
	if err != nil {
		return nil, err
	}
	entries := make([]acp.HistoryEntry, 0, len(msgs))
	for _, msg := range msgs {
		if msg == nil || strings.TrimSpace(msg.Content) == "" {
			continue
		}
		entries = append(entries, acp.HistoryEntry{Role: msg.Role, Text: msg.Content})
	}
	return entries, nil
}

// Close implements io.Closer so replaced or shutting-down ACP sessions release
// their per-session MCP connections promptly.
func (s *acpSession) Close() error {
	s.close()
	return nil
}

// close releases the session's extra MCP connections.
func (s *acpSession) close() {
	s.closeOnce.Do(func() {
		if s.mcp != nil {
			_ = s.mcp.Close()
		}
	})
}

// guardModeOf reports a guard's mode, defaulting to deny-dangerous when the
// guard is missing.
func guardModeOf(guard *tools.CommandGuard) tools.ApprovalMode {
	if guard == nil {
		return tools.ApprovalDenyDangerous
	}
	return guard.Mode()
}
