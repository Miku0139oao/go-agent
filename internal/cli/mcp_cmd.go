package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/agent"
	agentmcp "github.com/Miku0139oao/go-agent/internal/mcp"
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

An optional browser-facing API port (mcp_serve.webui, off by default) serves
JSON/SSE endpoints under /api/* on the same listener for the integrating
site's own chat + playground page; the UI itself is not served here. Signed-in
visitors are recognized by forwarding their session cookie to
mcp_serve.webui.auth.check_url (a server-to-server GET); the check may also
return a short-lived per-visitor MCP credential (mcp_token_field, cached until
mcp_token_expires_field), which is used for that visitor's turns and
playground calls so the site's own quotas and tool visibility apply. Visitors
without a valid session are served as anonymous under
mcp_serve.webui.anonymous_per_day (default 3), or refused with 401 when
allow_anonymous is false. The site's page should reach this API through a
same-origin reverse proxy that flushes SSE chunks.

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
	// Resolve the machine token shared with the co-located site backend: it
	// authorizes the outbound feedback/question forwarding and the inbound
	// /internal/expert-calibrate endpoint. The token comes from the
	// environment/.env; without it those features stay off and the rest of the
	// API is unaffected.
	if settings.WebUI.InternalToken == "" {
		settings.WebUI.InternalToken = strings.TrimSpace(rt.Env.Get(settings.WebUI.InternalTokenEnv))
	}
	if err := settings.ValidateWebUI(); err != nil {
		return err
	}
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
		WebUI:           settings.WebUI,
		WebTools:        webUITools(rt),
		AdminTools:      adminAskTools(rt),
		MediaDir:        filepath.Join(rt.Paths.TmpDir, "mcp_media"),
		Calibrate:       expertCalibrateLLM(rt),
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
		webuiText := "disabled"
		if settings.WebUI.Enabled {
			access := "login required"
			if settings.WebUI.AllowAnonymous {
				access = fmt.Sprintf("anonymous allowed, %d/day", settings.WebUI.AnonymousPerDay)
			}
			playground := "login only"
			if settings.WebUI.AllowAnonymousPlayground {
				playground = "anonymous allowed"
			}
			access += ", playground " + playground
			if settings.WebUI.IPPerMinute > 0 {
				access += fmt.Sprintf(", %d/min/ip", settings.WebUI.IPPerMinute)
			} else {
				access += ", per-ip minute gate disabled"
			}
			if settings.WebUI.ClientIPHeader != "" {
				access += ", client_ip_header=" + settings.WebUI.ClientIPHeader
			}
			if settings.WebUI.AnonymousPerIPPerDay > 0 {
				access += fmt.Sprintf(", %d/ip/day anonymous", settings.WebUI.AnonymousPerIPPerDay)
			}
			if settings.WebUI.MemberPerIPPerDay > 0 {
				access += fmt.Sprintf(", %d/ip/day member", settings.WebUI.MemberPerIPPerDay)
			}
			if settings.WebUI.InternalToken != "" {
				access += ", feedback/question events on"
			} else {
				access += ", feedback/question events off (no " + settings.WebUI.InternalTokenEnv + ")"
			}
			webuiText = "enabled, /api port, " + access
			if settings.WebUI.Auth.CheckURL != "" {
				webuiText += ", check " + settings.WebUI.Auth.CheckURL
			}
		}
		soulText := rt.Paths.SoulFile
		if soul, err := os.ReadFile(rt.Paths.SoulFile); err == nil {
			sum := sha256.Sum256(soul)
			soulText += fmt.Sprintf(" (sha256 %s)", hex.EncodeToString(sum[:6]))
		} else {
			soulText += " (unreadable: " + err.Error() + ")"
		}
		fmt.Fprintf(cmd.OutOrStdout(),
			"mcp serve: configuration OK\n  listen: %s (allow_external=%t)\n  clients: %s\n  model: %s/%s\n  soul: %s\n  tools: %d (%s)\n  limits: %d/visitor/day, %d/visitor/min, %d/day global, concurrency %d/visitor (%d pro), %d global\n  turn: %s, max %d iterations\n  memory: %d messages, %d chars, %s idle reset\n  webui: %s\n",
			listen, settings.AllowExternal, strings.Join(clientNames, ", "),
			rt.Cfg.Provider, rt.Cfg.Model, soulText,
			len(rt.Cfg.Tools.Enabled), strings.Join(rt.Cfg.Tools.Enabled, ", "),
			settings.Limits.PerGuestPerDay, settings.Limits.PerGuestPerMinute, settings.Limits.GlobalPerDay,
			settings.Limits.PerGuestConcurrency, settings.Limits.ProConcurrency, settings.Limits.GlobalConcurrency,
			settings.Turn.Timeout, settings.Turn.MaxIterations,
			settings.Memory.MaxMessages, settings.Memory.MaxChars, idleText,
			webuiText)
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
	// The guest prompt falls back to the built-in default soul when SOUL.md is
	// missing — a general-purpose software assistant that can be talked into
	// unrelated work. Refuse to serve without an explicit domain-locked soul.
	soulPath := rt.Paths.SoulFile
	soul, err := os.ReadFile(soulPath)
	if err != nil || strings.TrimSpace(string(soul)) == "" {
		return fmt.Errorf("mcp serve: %s is missing or empty; write the domain-locked SOUL.md before serving (the built-in default is a general-purpose assistant)", soulPath)
	}
	if !strings.Contains(string(soul), "神魔之塔") {
		return fmt.Errorf("mcp serve: %s lacks the 神魔之塔 domain marker; refusing to serve a general-purpose assistant", soulPath)
	}
	// Background review writes MEMORY.md/USER.md that every later guest prompt
	// inherits: visitor text could then steer future guests.
	if cfg.Memory.BackgroundReview {
		return errors.New("mcp serve: set memory.background_review: false; visitor conversations must not write memory that future guest prompts inherit")
	}
	// Project context files in the guest workspace would be concatenated into
	// the guest prompt alongside the domain-locked soul.
	workDir := filepath.Join(rt.Paths.Home, "workspace")
	for _, name := range []string{".go-agent.md", "AGENTS.override.md", "AGENTS.md", "CLAUDE.md"} {
		if _, statErr := os.Stat(filepath.Join(workDir, name)); statErr == nil {
			return fmt.Errorf("mcp serve: %s exists in the guest workspace; remove it so visitor turns cannot inherit project instructions", filepath.Join(workDir, name))
		}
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

// guestInlineToolOutputLimit matches the hosted MCP server's per-result
// ceiling (64 KiB): anything larger has already been structurally pruned
// upstream, so a guest turn keeps every tool result whole instead of cutting a
// valid single-line JSON payload at the 16 KiB spill bound.
const guestInlineToolOutputLimit = 64 * 1024

// mcpGuestTurn adapts the runtime to mcpserve.TurnFunc: one fresh (or
// resumed) agent session per turn, restricted by tools.enabled, with the
// runner released afterwards so long-running servers do not accumulate
// runner state.
func mcpGuestTurn(rt *Runtime) mcpserve.TurnFunc {
	return func(ctx context.Context, resumeID, externalChatID string, req mcpserve.TurnRequest) (*agent.TurnResult, error) {
		if req.Ephemeral {
			return runAdminEphemeralTurn(rt, ctx, req)
		}
		runner, err := rt.NewSessionRunner(ctx, RunnerOptions{
			Source:         mcpserve.SessionSource,
			ExternalChatID: externalChatID,
			ResumeID:       resumeID,
			MaxIterations:  req.MaxIterations,
			// Per-visitor MCP credentials arrive as extra tools. When the web UI
			// supplies them, they replace the profile's shared MCP tools for this
			// session: a tool hidden from the visitor's credential must never fall
			// back to the service token.
			ExtraTools:      req.ExtraTools,
			ReplaceMCPTools: req.ReplaceMCPTools,
			// The browser guest surface has no read_file tool and must not
			// leak server paths: never spill tool output to <home>/tmp (the
			// footer would point the model at a read_file that does not exist),
			// and keep results in memory bounded at the same 64 KiB ceiling the
			// hosted MCP server already enforces.
			DisableToolOutputSpill: true,
			InlineToolOutputLimit:  guestInlineToolOutputLimit,
			// A closing follow-up offer ("要我接著列剩下的嗎？") is for the
			// visitor, not a permission check-in to auto-answer: the SSE
			// done.reply carries only the turn's last assistant text, so
			// auto-continuing would replace the answer the visitor just read
			// with the continuation.
			DisableAutoContinue: true,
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
		if len(req.Images) > 0 {
			// Inline vision parts ride with this turn's user message; the agent
			// persists only a short "[attached image: …]" marker.
			return runner.RunTurnWithMedia(ctx, req.Message, req.Images, req.Sink)
		}
		return runner.RunTurn(ctx, req.Message, req.Sink)
	}
}

// webVisitorServerHeaders copies a server's configured headers and replaces the
// credential with the visitor's Authorization, adding the visitor's address as
// a single X-Forwarded-For value when one was validated. Both keys are dropped
// from the copy even under a non-canonical spelling: two map entries would let
// Go's randomized iteration decide which value is sent, and a configured
// forwarding chain must not survive next to the visitor's own address.
func webVisitorServerHeaders(base map[string]string, token, clientIP string) map[string]string {
	headers := make(map[string]string, len(base)+2)
	for k, v := range base {
		if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "X-Forwarded-For") {
			continue
		}
		headers[k] = v
	}
	headers["Authorization"] = "Bearer " + token
	if ip, ok := normalizeWebVisitorIP(clientIP); ok {
		headers["X-Forwarded-For"] = ip
	}
	return headers
}

// normalizeWebVisitorIP accepts exactly one literal address: anything
// malformed or multi-valued is dropped so a bad value can never inject extra
// forwarding hops into the site's account logs.
func normalizeWebVisitorIP(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if v == "" || strings.ContainsAny(v, ",") {
		return "", false
	}
	ip := net.ParseIP(v)
	if ip == nil {
		return "", false
	}
	return ip.String(), true
}

// webUITools returns the allow-listed guest tools for the browser page. With a
// visitor credential it dials the same servers again under that token, so the
// site's per-user quotas and tool visibility apply; without one it returns the
// profile's already-connected servers (the service credential).
func webUITools(rt *Runtime) mcpserve.WebToolsFunc {
	return func(ctx context.Context, token, clientIP string) ([]tools.Tool, func(), error) {
		if rt.Cfg == nil {
			return nil, nil, errors.New("webui: configuration is not loaded")
		}
		allow := make(map[string]bool, len(rt.Cfg.Tools.Enabled))
		for _, name := range rt.Cfg.Tools.Enabled {
			allow[strings.TrimSpace(name)] = true
		}
		filter := func(in []tools.Tool) []tools.Tool {
			out := make([]tools.Tool, 0, len(in))
			for _, t := range in {
				if allow[t.Name()] {
					out = append(out, t)
				}
			}
			return out
		}
		return dialVisitorTools(rt, ctx, token, clientIP, filter, true, false)
	}
}

// dialVisitorTools dials the profile's network MCP servers under the
// visitor's short-lived credential and filters the resulting tools. When
// allowService is true and token is empty it returns the profile's shared
// service-connection tools instead (anonymous web UI visitors). Callers with
// a stricter allow-list (the admin debug assistant) pass their own filter.
// clearServerFilters drops the profile's mcp_servers include/exclude globs
// for this dial only: the admin debug endpoint must see AdminOnly tools even
// when include enumerates only the guest surface (its own filter is the
// surface).
func dialVisitorTools(rt *Runtime, ctx context.Context, token, clientIP string, filter func([]tools.Tool) []tools.Tool, allowService, clearServerFilters bool) ([]tools.Tool, func(), error) {
	if rt.Cfg == nil {
		return nil, nil, errors.New("webui: configuration is not loaded")
	}
	if strings.TrimSpace(token) == "" {
		if !allowService {
			return nil, nil, errors.New("webui: a per-user credential is required")
		}
		// Anonymous visitors ride the profile's shared service connections.
		// Their headers were fixed at connect time and cannot carry a
		// per-visitor address; the session check (/api/session) still
		// forwards the address upstream, so the account center's log is
		// not stuck on loopback.
		if rt.MCP == nil {
			return nil, nil, nil
		}
		return filter(rt.MCP.Tools()), func() {}, nil
	}
	eager, lazy := rt.planMCP()
	if len(lazy) > 0 {
		// `mcp serve` refuses lazy servers at startup; keep the invariant
		// here too, because a lazy server would bypass the per-visitor
		// credential.
		return nil, nil, errors.New("webui: lazy MCP servers cannot use a per-visitor credential")
	}
	// Only network transports can act on the visitor's credential. stdio
	// servers know nothing about the visitor and would be a fresh child
	// process per request, so they keep coming from the shared connection
	// (their tool names are not overridden here).
	conns := visitorMCPConns(eager, token, clientIP, clearServerFilters)
	if len(conns) == 0 {
		// Fail closed: falling back to the shared service connections here
		// would run a member's turn on the profile's credential, bypassing the
		// site's per-user quotas and tool visibility.
		return nil, nil, errors.New("webui: no network MCP servers can carry a per-visitor credential (stdio-only configuration)")
	}
	connectCtx, cancel := context.WithTimeout(ctx, mcpConnectTimeout)
	defer cancel()
	mgr := agentmcp.NewManager()
	mgr.SetEnvResolver(rt.Env)
	// Same media directory as the service manager, so image tool results on
	// the member path become files + markers (and SSE image events) too.
	mgr.SetMediaDir(filepath.Join(rt.Paths.TmpDir, "mcp_media"))
	connectErrs := mgr.ConnectAll(connectCtx, conns)
	connected := filter(mgr.Tools())
	if len(connectErrs) > 0 && len(connected) == 0 {
		// Nothing came up under the visitor's credential: surface it as an
		// auth/tooling failure instead of quietly running on service-token
		// tools. A partial failure keeps the servers that did connect.
		_ = mgr.Close()
		return nil, nil, errors.Join(connectErrs...)
	}
	return connected, func() { _ = mgr.Close() }, nil
}

// visitorMCPConns adapts the profile's planned servers for a visitor-bound
// dial: network transports only, with the visitor credential substituted.
// clearServerFilters drops the profile's include/exclude globs for this dial
// only; an empty Include allows every tool the credential can see, and
// adminAskTools' read-only tos_admin_* filter is then the real surface.
func visitorMCPConns(eager []agentmcp.ServerConfig, token, clientIP string, clearServerFilters bool) []agentmcp.ServerConfig {
	conns := make([]agentmcp.ServerConfig, 0, len(eager))
	for _, sc := range eager {
		if !agentmcp.IsNetworkTransport(sc) {
			continue
		}
		if clearServerFilters {
			sc.Include = nil
			sc.Exclude = nil
		}
		// Replace any operator-configured Authorization header, including a
		// non-canonical spelling: two map entries would make Go's randomized
		// iteration decide whether the visitor or the service token is sent.
		sc.Headers = webVisitorServerHeaders(sc.Headers, token, clientIP)
		conns = append(conns, sc)
	}
	return conns
}

// adminAskTools returns the read-only admin debug tools for the admin debug
// assistant: only tools whose MCP name carries the tos_admin_ family and
// declare readOnlyHint, dialed with the admin's own short-lived credential.
// The profile's tools.enabled list and mcp_servers include globs do not need
// to name them: upstream visibility is what grants them (AdminOnly tools are
// visible only to admin tokens), so a non-admin credential can never see them
// here.
func adminAskTools(rt *Runtime) mcpserve.WebToolsFunc {
	return func(ctx context.Context, token, clientIP string) ([]tools.Tool, func(), error) {
		filter := func(in []tools.Tool) []tools.Tool {
			out := make([]tools.Tool, 0, 8)
			for _, t := range in {
				if t != nil && isAdminDebugToolName(t.Name()) && tools.IsReadOnly(t) {
					out = append(out, t)
				}
			}
			return out
		}
		set, closeFn, err := dialVisitorTools(rt, ctx, strings.TrimSpace(token), clientIP, filter, false, true)
		if err != nil {
			return nil, nil, err
		}
		if len(set) == 0 {
			if closeFn != nil {
				closeFn()
			}
			return nil, nil, errors.New("webui: the admin credential advertised no tos_admin_* read-only tools")
		}
		return set, closeFn, nil
	}
}

// isAdminDebugToolName reports whether an MCP tool name belongs to the admin
// debug family (tos_admin_*), tolerating the mcp_<server>_ prefix the agent
// MCP manager adds.
func isAdminDebugToolName(name string) bool {
	return strings.Contains(strings.TrimSpace(name), "tos_admin_")
}
