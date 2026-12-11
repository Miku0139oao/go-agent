package cli

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/mcpserve"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// mcpShutdownBudget bounds the graceful shutdown of `mcp serve`. In-flight
// guest turns are canceled through Deps.BaseContext the moment the process
// gets SIGINT/SIGTERM, so this budget only covers finishing request cleanup
// and flushing connections — not a full 90-second turn.
const mcpShutdownBudget = 30 * time.Second

// newMCPCmd groups the guest-facing MCP server commands.
func newMCPCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the guest-facing MCP server",
	}
	cmd.AddCommand(newMCPServeCmd())
	return cmd
}

func newMCPServeCmd() *cobra.Command {
	var checkOnly bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the guest_ask MCP endpoint",
		Long: `Serve the guest-facing MCP endpoint: one read-only tool, guest_ask, that a
shop website's backend calls on behalf of anonymous visitors.

The server is stateless streamable HTTP (JSON responses) on mcp_serve.listen
(default 127.0.0.1:8071), plus GET /healthz. Every request needs
"Authorization: Bearer <token>", where each token is resolved from the
environment variable named in mcp_serve.clients.<name>.token_env (put it in
this home's .env; tokens never live in config.yaml). The visitor identity
travels in the X-Guest-Id header; requests without it share the "shared"
bucket.

What a guest turn may do is fixed by configuration, not by the caller:

  - mcp.lazy_tools must be false, mcp_servers must not use lazy: true, and
    every server needs a non-empty include list, so the exposed surface is an
    explicit, enumerable set of read-only tools.
  - tools.enabled must be a non-empty list of the concrete mcp_* tools to
    expose (the fail-closed allow-list), and every listed tool must be
    advertised by the connected servers with readOnlyHint set. The command
    refuses to start otherwise, which also catches an expired or missing
    upstream token. subagent.max_depth must be 0: delegation tools are
    registered after the allow-list filter and would bypass it.
  - The model, provider and reasoning effort are whatever this home's
    config.yaml sets; callers cannot override them.
  - Conversation memory is bounded (mcp_serve.memory): oldest complete
    user-turns are hidden from the active window (still stored, still
    searchable), and a conversation idle for mcp_serve.memory.idle_reset_hours
    starts fresh under the same conversation_id.

Usage is bounded per visitor (mcp_serve.limits): a persisted daily request
quota, an in-memory per-minute rate and a fail-fast concurrency slot, plus a
global daily quota and concurrency cap across all visitors. Replies contain
the assistant's final answer only — never intermediate reasoning or tool
traces.

A non-loopback listen address additionally requires mcp_serve.allow_external:
true. The server itself serves plain HTTP and belongs behind a TLS proxy.
Run it from a dedicated profile home as its own service:

  go-agent --profile shop profile create shop      # once, from the base home
  go-agent --profile shop mcp serve --check        # validate (the profile home
                                                   # is free until the service runs)
  go-agent --profile shop service install --name go-agent-mcp --args "mcp serve"`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMCPServe(cmd, checkOnly)
		},
	}
	cmd.Flags().BoolVar(&checkOnly, "check", false,
		"validate configuration, credentials and the discovered tool set, then exit without serving")
	return cmd
}

func runMCPServe(cmd *cobra.Command, checkOnly bool) error {
	ctx, stop := commandSignalContext(cmd)
	defer stop()

	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	rt, err := LoadRuntime(ctx, RuntimeOptions{
		HomeDir: home,
		// RoleProfile roots every tool in <home>/workspace and skips the
		// embedding indexer/curator, so a guest turn can never pick up the
		// process's cwd, AGENTS.md or CLAUDE.md from wherever the service
		// happens to start.
		Role: RoleProfile,
	})
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close() }()
	printWarnings(cmd, rt.WarningsSnapshot())

	settings := mcpserve.SettingsFrom(rt.Cfg.MCPServe)
	listen, err := mcpserve.ValidateListen(settings.Listen, settings.AllowExternal)
	if err != nil {
		return err
	}
	tokens, err := resolveMCPServeTokens(rt)
	if err != nil {
		return err
	}
	// The tool allow-list is validated against what the servers actually
	// advertise, so wait for the background connect phase first.
	waitCtx, cancelWait := context.WithTimeout(ctx, mcpConnectTimeout+5*time.Second)
	waitErr := rt.WaitMCPReady(waitCtx)
	cancelWait()
	if waitErr != nil {
		if ctx.Err() != nil {
			// Interrupted (SIGINT/SIGTERM) while waiting: this is not a
			// configuration problem, so surface the cancellation itself.
			return ctx.Err()
		}
		return fmt.Errorf("mcp serve: MCP servers did not finish connecting: %w", waitErr)
	}
	if err := validateGuestRuntime(rt, settings); err != nil {
		return err
	}

	clientNames := make([]string, 0, len(tokens))
	for name := range tokens {
		clientNames = append(clientNames, name)
	}
	sort.Strings(clientNames)
	logger := log.New(cmd.ErrOrStderr(), "go-agent mcp: ", log.LstdFlags)
	srv, err := mcpserve.New(mcpserve.Deps{
		Store:           rt.Store,
		Turn:            mcpGuestTurn(rt),
		Tokens:          tokens,
		Limits:          settings.Limits,
		TurnLimits:      settings.Turn,
		Memory:          settings.Memory,
		MaxMessageChars: settings.MaxMessageChars,
		Model:           rt.Cfg.Provider + "/" + rt.Cfg.Model,
		// BaseContext is the SIGINT/SIGTERM context: when the process is asked
		// to stop, in-flight guest turns are canceled instead of burning tokens
		// through the remaining turn timeout.
		BaseContext: ctx,
		Logger:      logger,
	})
	if err != nil {
		return err
	}
	if checkOnly {
		idleText := fmt.Sprintf("%dh", int(settings.Memory.IdleReset.Hours()))
		if settings.Memory.IdleReset <= 0 {
			idleText = "disabled"
		}
		fmt.Fprintf(cmd.OutOrStdout(),
			"mcp serve: configuration OK\n  listen: %s (allow_external=%t)\n  clients: %s\n  model: %s/%s\n  tools: %d (%s)\n  limits: %d/visitor/day, %d/visitor/min, %d/day global, concurrency %d/visitor, %d global\n  turn: %s, max %d iterations\n  memory: %d messages, %d chars, %s idle reset\n",
			listen, settings.AllowExternal, strings.Join(clientNames, ", "),
			rt.Cfg.Provider, rt.Cfg.Model,
			len(rt.Cfg.Tools.Enabled), strings.Join(rt.Cfg.Tools.Enabled, ", "),
			settings.Limits.PerGuestPerDay, settings.Limits.PerGuestPerMinute, settings.Limits.GlobalPerDay,
			settings.Limits.PerGuestConcurrency, settings.Limits.GlobalConcurrency,
			settings.Turn.Timeout, settings.Turn.MaxIterations,
			settings.Memory.MaxMessages, settings.Memory.MaxChars, idleText)
		return nil
	}

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("mcp serve: listen on %s: %w", listen, err)
	}
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		// The endpoint is stateless JSON-over-POST; a slow body must not hold
		// a connection indefinitely.
		ReadTimeout: 30 * time.Second,
		IdleTimeout: 2 * time.Minute,
	}
	logger.Printf("listening on %s (clients: %s; model %s/%s; %d tools)",
		ln.Addr(), strings.Join(clientNames, ", "), rt.Cfg.Provider, rt.Cfg.Model, len(rt.Cfg.Tools.Enabled))

	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), mcpShutdownBudget)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("mcp serve: shutdown: %w", err)
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("mcp serve: %w", err)
	}
}

// resolveMCPServeTokens resolves every configured client token from the
// environment (process env, then this home's .env). Errors name the variable,
// never its value.
func resolveMCPServeTokens(rt *Runtime) (map[string]string, error) {
	if rt.Cfg == nil || len(rt.Cfg.MCPServe.Clients) == 0 {
		return nil, errors.New("mcp serve: mcp_serve.clients must define at least one client and the environment variable holding its bearer token")
	}
	names := make([]string, 0, len(rt.Cfg.MCPServe.Clients))
	for name := range rt.Cfg.MCPServe.Clients {
		names = append(names, name)
	}
	sort.Strings(names)
	tokens := make(map[string]string, len(names))
	for _, name := range names {
		envName := strings.TrimSpace(rt.Cfg.MCPServe.Clients[name].TokenEnv)
		if envName == "" {
			return nil, fmt.Errorf("mcp serve: mcp_serve.clients.%s.token_env is empty", name)
		}
		value, ok := rt.Env.Lookup(envName)
		if !ok || strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("mcp serve: environment variable %s (mcp_serve.clients.%s.token_env) is empty; put the token in this home's .env", envName, name)
		}
		tokens[name] = value
	}
	return tokens, nil
}

// validateGuestRuntime enforces the guest surface: eager, explicitly listed
// MCP tools only, and a configuration that cannot silently expose more.
func validateGuestRuntime(rt *Runtime, settings mcpserve.Settings) error {
	cfg := rt.Cfg
	if cfg == nil {
		return errors.New("mcp serve: configuration is not loaded")
	}
	if cfg.MCP.Lazy() {
		return errors.New("mcp serve: set mcp.lazy_tools: false in this home; the guest allow-list must name each exposed tool, which lazy meta tools would bypass")
	}
	if rt.MCP != nil && rt.MCP.HasLazyServers() {
		return errors.New("mcp serve: remove lazy: true from every mcp_servers entry; a lazy server's tools are only reachable through mcp_call, which bypasses the guest allow-list")
	}
	if len(cfg.MCPServers) == 0 {
		return errors.New("mcp serve: no mcp_servers configured; the guest would have no tools")
	}
	serverNames := make([]string, 0, len(cfg.MCPServers))
	for name := range cfg.MCPServers {
		serverNames = append(serverNames, name)
	}
	sort.Strings(serverNames)
	for _, name := range serverNames {
		sc := cfg.MCPServers[name]
		if sc.Enabled != nil && !*sc.Enabled {
			return fmt.Errorf("mcp serve: mcp_servers.%s is disabled; remove disabled servers from the guest home", name)
		}
		if len(sc.Include) == 0 {
			return fmt.Errorf("mcp serve: mcp_servers.%s.include must be a non-empty explicit tool list; the guest surface may not inherit a server's full tool set", name)
		}
	}
	enabled := make([]string, 0, len(cfg.Tools.Enabled))
	if len(cfg.Tools.Enabled) == 0 {
		return errors.New("mcp serve: tools.enabled must list the read-only guest tools (fail closed)")
	}
	disabled := make(map[string]bool, len(cfg.Tools.Disabled))
	for _, name := range cfg.Tools.Disabled {
		disabled[strings.TrimSpace(name)] = true
	}
	for _, raw := range cfg.Tools.Enabled {
		name := strings.TrimSpace(raw)
		switch {
		case !strings.HasPrefix(name, "mcp_"):
			return fmt.Errorf("mcp serve: tools.enabled entry %q is not an mcp_ tool; the guest surface must be MCP tools only", name)
		case name == "mcp_search" || name == "mcp_describe" || name == "mcp_call":
			return fmt.Errorf("mcp serve: tools.enabled entry %q is a lazy meta tool; list the concrete read-only tools instead", name)
		case disabled[name]:
			return fmt.Errorf("mcp serve: tool %q is both enabled and disabled in tools; fix the configuration", name)
		}
		enabled = append(enabled, name)
	}
	// Delegation is registered after the allow-list filter (that is what lets
	// ACP clients delegate despite their own allow-lists), so a guest session
	// with tools.enabled set would still carry delegate_task/agent_manage —
	// write paths the allow-list cannot gate. Refuse the configuration
	// instead of silently exposing them.
	if cfg.Subagent.MaxDepth > 0 {
		return errors.New("mcp serve: set subagent.max_depth: 0 in this home; delegation tools are registered after the guest allow-list filter and would expose write paths the allow-list cannot name")
	}
	advertised := make(map[string]tools.Tool)
	if rt.MCP != nil {
		for _, t := range rt.MCP.Tools() {
			advertised[t.Name()] = t
		}
	}
	var missing, mutable []string
	for _, name := range enabled {
		t, ok := advertised[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		// The upstream server must declare readOnlyHint; an unannotated tool
		// is assumed to mutate and is refused (fail closed).
		if !tools.IsReadOnly(t) {
			mutable = append(mutable, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("mcp serve: %d enabled tool(s) are not advertised by the connected MCP servers: %s\n"+
			"check that the servers connect (token, URL, include list) — this is also what a missing or expired upstream token looks like",
			len(missing), strings.Join(missing, ", "))
	}
	if len(mutable) > 0 {
		sort.Strings(mutable)
		return fmt.Errorf("mcp serve: %d enabled tool(s) are not marked read-only by their MCP server: %s\n"+
			"the guest surface may only expose tools whose server sets readOnlyHint (an unannotated tool counts as mutating)",
			len(mutable), strings.Join(mutable, ", "))
	}
	if settings.MaxMessageChars < 1 {
		return errors.New("mcp serve: mcp_serve.max_message_chars must be positive")
	}
	return nil
}

// mcpGuestTurn adapts the runtime to mcpserve.TurnFunc: one fresh (or
// resumed) agent session per turn, restricted by tools.enabled, with the
// runner released afterwards so long-running servers do not accumulate
// runner state.
func mcpGuestTurn(rt *Runtime) mcpserve.TurnFunc {
	return func(ctx context.Context, resumeID, externalChatID string, req mcpserve.TurnRequest) (*agent.TurnResult, error) {
		runner, err := rt.NewSessionRunner(ctx, RunnerOptions{
			Source:         mcpserve.SessionSource,
			ExternalChatID: externalChatID,
			ResumeID:       resumeID,
			MaxIterations:  req.MaxIterations,
		})
		if err != nil {
			return nil, err
		}
		defer func() {
			// A turn may leave title/reviewer/prepare work running; drain it
			// briefly (bounded, so a stuck job cannot hold the server), then
			// hand the runner and its ProcessManager back: `mcp serve` handles
			// many turns per process and must not accumulate either.
			drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = runner.ShutdownBackground(drainCtx)
			cancel()
			rt.releaseRunner(runner)
		}()
		return runner.RunTurn(ctx, req.Message, nil)
	}
}
