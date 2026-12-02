package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/acp"
	"github.com/Miku0139oao/go-agent/internal/agent"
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
		Source:     "acp",
		ResumeID:   resumeID,
		WorkDir:    strings.TrimSpace(cwd),
		Guard:      guard,
		ExtraTools: extras,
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

// RunPrompt runs one turn, forwarding streaming events to sink.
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

	_, err := s.runner.RunTurnWithMedia(ctx, in.Text, images, func(ev agent.Event) {
		if sink == nil {
			return
		}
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
		}
	})
	if errors.Is(err, context.Canceled) {
		return acp.ErrTurnCancelled
	}
	return err
}

// SetMode switches the session's approval policy.
func (s *acpSession) SetMode(modeID string) error {
	mode := tools.ApprovalMode(strings.ToLower(strings.TrimSpace(modeID)))
	switch mode {
	case tools.ApprovalAsk, tools.ApprovalAskAll, tools.ApprovalDenyDangerous, tools.ApprovalYOLO:
		s.guard.SetMode(mode)
		return nil
	default:
		return fmt.Errorf("acp: unknown mode %q (want %s, %s, %s or %s)",
			modeID, tools.ApprovalAsk, tools.ApprovalAskAll, tools.ApprovalDenyDangerous, tools.ApprovalYOLO)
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
