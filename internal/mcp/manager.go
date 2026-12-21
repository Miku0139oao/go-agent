// Package mcp connects go-agent to Model Context Protocol servers and exposes
// their tools as tools.Tool values.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// ServerConfig describes one MCP server to connect to.
type ServerConfig struct {
	// Name identifies the server; tool names are prefixed with it.
	Name string
	// Transport is "stdio" or "http". When empty it is inferred from
	// Command/URL.
	Transport string
	// Command, Args and Env configure a stdio server.
	Command string
	Args    []string
	Env     map[string]string
	// URL and Headers configure a streamable HTTP server.
	URL     string
	Headers map[string]string
	// Include and Exclude filter discovered tools by glob (path.Match syntax,
	// matched against the remote name or the exposed mcp_<server>_<tool>
	// name). Exclude wins; an empty Include list allows everything.
	Include []string
	Exclude []string
	// RequireUserBearer lists remote tool names (or exposed
	// mcp_<server>_<tool> names / globs) that may only run when the call
	// carries a per-request user bearer (WithBearer). Without it the tool
	// fails closed instead of falling back to the server's shared headers.
	RequireUserBearer []string
	// OAuth enables the OAuth 2.1 authorization-code (PKCE) flow for HTTP.
	OAuth *OAuthConfig
	// TokenFile is the OAuth token cache (default <home>/.go-agent/
	// mcp_tokens.json). Only used with OAuth.
	TokenFile string
}

// IsNetworkTransport reports whether cfg talks to the server over the network
// (the "http" transport, or an inferred one when Transport is empty and URL is
// set) rather than a local stdio subprocess. security.network=off refuses
// these servers instead of silently granting the session an egress channel.
func IsNetworkTransport(cfg ServerConfig) bool {
	transport := strings.ToLower(strings.TrimSpace(cfg.Transport))
	if transport == "" {
		return strings.TrimSpace(cfg.URL) != ""
	}
	return transport == "http" || transport == "sse" || transport == "streamable-http" || transport == "streamable"
}

type serverConn struct {
	cfg     ServerConfig
	client  *sdk.Client
	session *sdk.ClientSession
	tools   []tools.Tool
	// dead marks a connection whose session terminated and whose server is
	// being reconnected in the background. Guarded by Manager.mu.
	dead bool
}

// EnvResolver supplies one runtime's environment to spawned stdio servers:
// ChildEnv builds the subprocess environment (the process snapshot plus the
// home's .env, process values winning). config.EnvResolver implements it; nil
// means the bare process environment plus the server's own configured env.
type EnvResolver interface {
	ChildEnv(base []string) []string
}

// Manager owns a set of MCP client sessions and the tools discovered from
// them. It is safe for concurrent use.
type Manager struct {
	mu      sync.RWMutex
	servers map[string]*serverConn
	tools   []tools.Tool
	closed  bool
	// done is closed by Close so reconnect backoff stops promptly.
	done chan struct{}
	// env is the runtime environment for stdio servers; nil means the bare
	// process environment. Guarded by mu.
	env EnvResolver

	// lazy holds servers that connect on first use (mcp_servers.<name>.lazy).
	lazy map[string]*lazyServer
	// cacheDir is the schema cache directory; "" disables the cache.
	cacheDir string
	// mediaDir stores binary tool-result content (images) as files; "" leaves
	// such content unsaved and the transcript carries a marker only.
	mediaDir string
	// denyNetwork applies security.network=off to every dial.
	denyNetwork bool
	// Lazy dial timing knobs (test-tunable).
	lazyDialTimeout time.Duration
	lazyRetryBase   time.Duration
	lazyRetryMax    time.Duration

	// dialFunc overrides transport dialing in tests.
	dialFunc func(ctx context.Context, cfg ServerConfig) (*serverConn, error)
	// reconnectBase is the first reconnect delay (default 1s).
	reconnectBase time.Duration
	// reconnectTimeout bounds one reconnect attempt (default
	// defaultReconnectTimeout) so a hung server cannot pin the watcher.
	reconnectTimeout time.Duration
}

// defaultReconnectTimeout bounds one reconnect dial.
const defaultReconnectTimeout = 60 * time.Second

// NewManager creates an empty manager.
func NewManager() *Manager {
	return &Manager{
		servers:         make(map[string]*serverConn),
		lazy:            make(map[string]*lazyServer),
		done:            make(chan struct{}),
		reconnectBase:   time.Second,
		lazyDialTimeout: defaultLazyDialTimeout,
		lazyRetryBase:   defaultLazyRetryBase,
		lazyRetryMax:    defaultLazyRetryMax,
	}
}

// ConnectAll connects every configured server concurrently. Failures are
// collected and returned; other servers are still connected.
func (m *Manager) ConnectAll(ctx context.Context, servers []ServerConfig) []error {
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, cfg := range servers {
		wg.Add(1)
		go func(i int, cfg ServerConfig) {
			defer wg.Done()
			if err := m.ConnectServer(ctx, cfg); err != nil {
				errs[i] = fmt.Errorf("mcp server %q: %w", cfg.Name, err)
			}
		}(i, cfg)
	}
	wg.Wait()
	var out []error
	for _, err := range errs {
		if err != nil {
			out = append(out, err)
		}
	}
	return out
}

// ConnectAllRetry connects every configured server concurrently like
// ConnectAll. A plain streamable-HTTP server whose dial fails is retried with
// exponential backoff until it connects, ctx is done, or the manager closes:
// a dependency that is briefly unavailable at startup (a local daemon being
// restarted) must not leave the process without that server's tools for its
// whole lifetime. Failures that another attempt cannot fix are reported at
// once instead of burning the budget: invalid configuration, a policy refusal,
// an HTTP rejection such as 401/403/404, a stdio server (a missing command
// fails the same way every time) and an OAuth server (every dial builds a new
// transport, which binds a loopback callback listener and may start an
// interactive authorization flow; see retryableTransport). It returns the
// last failure of every server that never connected.
func (m *Manager) ConnectAllRetry(ctx context.Context, servers []ServerConfig) []error {
	errs := make([]error, len(servers))
	base := m.reconnectBase
	if base <= 0 {
		base = time.Second
	}
	const maxBackoff = 30 * time.Second
	var wg sync.WaitGroup
	for i, cfg := range servers {
		wg.Add(1)
		go func(i int, cfg ServerConfig) {
			defer wg.Done()
			retry := retryableTransport(cfg)
			backoff := base
			for {
				err := m.ConnectServer(ctx, cfg)
				if err == nil {
					errs[i] = nil
					return
				}
				// Keep the last failure seen while ctx was still live so an
				// expired attempt does not hide the real cause (connection
				// refused, auth, ...).
				if ctx.Err() == nil || errs[i] == nil {
					errs[i] = fmt.Errorf("mcp server %q: %w", cfg.Name, err)
				}
				if !retry || isPermanentConnectError(err) {
					return
				}
				m.mu.RLock()
				done := m.done
				closed := m.closed
				m.mu.RUnlock()
				if closed || ctx.Err() != nil {
					return
				}
				timer := time.NewTimer(backoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-done:
					timer.Stop()
					return
				case <-timer.C:
				}
				if backoff < maxBackoff {
					backoff *= 2
				}
			}
		}(i, cfg)
	}
	wg.Wait()
	var out []error
	for _, err := range errs {
		if err != nil {
			out = append(out, err)
		}
	}
	return out
}

// retryableTransport reports whether a failed dial to cfg may succeed on a
// later attempt. Only plain streamable-HTTP servers are retried: a stdio
// server that fails to launch, a bad configuration and an OAuth server are
// attempted once per call, like ConnectAll. OAuth is excluded because every
// dial builds a fresh transport, and newOAuthHandler binds a loopback
// callback listener for the authorization redirect; recreating it per attempt
// leaks listeners and collides on a fixed redirect_url port.
func retryableTransport(cfg ServerConfig) bool {
	if cfg.OAuth != nil {
		return false
	}
	transport := strings.ToLower(strings.TrimSpace(cfg.Transport))
	if transport == "" {
		switch {
		case cfg.Command != "":
			transport = "stdio"
		case cfg.URL != "":
			transport = "http"
		}
	}
	switch transport {
	case "http", "streamable-http", "streamable":
		return true
	}
	return false
}

// permanentError marks a connect failure that another attempt cannot fix
// (invalid configuration, a policy refusal). Error and Unwrap keep the
// original message and error chain.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

func markPermanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

// permanentHTTPStatusTexts are the http.StatusText values the go-sdk puts in
// its errors for non-2xx responses (e.g. `sending "initialize": Unauthorized`)
// where the server is reachable and rejects this client, so retrying cannot
// help. Transient statuses (429, 500, 502, 503, 504) are reported as
// "rejected by transport" by the SDK and deliberately stay retryable.
var permanentHTTPStatusTexts = []string{
	http.StatusText(http.StatusBadRequest),
	http.StatusText(http.StatusUnauthorized),
	http.StatusText(http.StatusForbidden),
	http.StatusText(http.StatusNotFound),
	http.StatusText(http.StatusMethodNotAllowed),
	http.StatusText(http.StatusNotAcceptable),
	http.StatusText(http.StatusProxyAuthRequired),
	http.StatusText(http.StatusGone),
	http.StatusText(http.StatusUnsupportedMediaType),
	http.StatusText(http.StatusUnprocessableEntity),
	http.StatusText(http.StatusUpgradeRequired),
	http.StatusText(http.StatusRequestHeaderFieldsTooLarge),
	http.StatusText(http.StatusUnavailableForLegalReasons),
	http.StatusText(http.StatusNotImplemented),
	http.StatusText(http.StatusHTTPVersionNotSupported),
}

// isPermanentConnectError reports whether retrying ConnectServer with the
// same config cannot succeed. Besides our own configuration errors
// (permanentError), the go-sdk exports no typed HTTP status error, so a
// rejected HTTP response is recognised by the status text it embeds.
func isPermanentConnectError(err error) bool {
	if err == nil {
		return false
	}
	var pe *permanentError
	if errors.As(err, &pe) {
		return true
	}
	msg := err.Error()
	for _, text := range permanentHTTPStatusTexts {
		if text != "" && strings.Contains(msg, ": "+text) {
			return true
		}
	}
	return false
}

// ConnectServer connects one server, discovers its tools and registers them.
// An existing connection under the same name is closed and replaced. A server
// whose session terminates unexpectedly is reconnected in the background
// with exponential backoff.
func (m *Manager) ConnectServer(ctx context.Context, cfg ServerConfig) error {
	if strings.TrimSpace(cfg.Name) == "" {
		return errors.New("server name is required")
	}
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	if closed {
		return errors.New("mcp manager is closed")
	}
	conn, err := m.dial(ctx, cfg)
	if err != nil {
		return err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		if conn.session != nil {
			_ = conn.session.Close()
		}
		return errors.New("mcp manager is closed")
	}
	if old, ok := m.servers[cfg.Name]; ok && old.session != nil {
		_ = old.session.Close()
	}
	m.servers[cfg.Name] = conn
	m.rebuildLocked()
	m.mu.Unlock()
	m.refreshCachedTools(cfg, conn.tools)
	if conn.session != nil {
		go m.watch(conn)
	}
	return nil
}

// ConnectTransport connects a client over an already-built transport and
// registers the discovered tools under the given server name. It is primarily
// useful for tests (e.g. with mcp.NewInMemoryTransports) and embedders.
func (m *Manager) ConnectTransport(ctx context.Context, name string, transport sdk.Transport) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("server name is required")
	}
	conn, err := m.dialTransport(ctx, ServerConfig{Name: name}, transport)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if old, ok := m.servers[name]; ok && old.session != nil {
		_ = old.session.Close()
	}
	m.servers[name] = conn
	m.rebuildLocked()
	m.mu.Unlock()
	return nil
}

// Tools returns all discovered tools sorted by name.
func (m *Manager) Tools() []tools.Tool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]tools.Tool, len(m.tools))
	copy(out, m.tools)
	return out
}

// ServerNames returns the names of connected servers, sorted.
func (m *Manager) ServerNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.servers))
	for name := range m.servers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Close closes every session and clears the manager. It also stops any
// background reconnects.
func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	if m.done != nil {
		close(m.done)
		m.done = nil
	}
	conns := m.servers
	m.servers = make(map[string]*serverConn)
	m.tools = nil
	m.lazy = nil
	m.mu.Unlock()

	var errs []error
	for name, conn := range conns {
		if conn.session != nil {
			if err := conn.session.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close mcp server %q: %w", name, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) rebuildLocked() {
	names := make([]string, 0, len(m.servers))
	for name := range m.servers {
		names = append(names, name)
	}
	sort.Strings(names)
	var all []tools.Tool
	for _, name := range names {
		all = append(all, m.servers[name].tools...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Name() < all[j].Name() })
	m.tools = all
}

// SetEnvResolver supplies the runtime environment used to spawn stdio
// servers. It must be called before connecting.
func (m *Manager) SetEnvResolver(env EnvResolver) {
	m.mu.Lock()
	m.env = env
	m.mu.Unlock()
}

func (m *Manager) dial(ctx context.Context, cfg ServerConfig) (*serverConn, error) {
	m.mu.RLock()
	deny := m.denyNetwork
	env := m.env
	m.mu.RUnlock()
	if deny && IsNetworkTransport(cfg) {
		// Defense in depth on top of the runtime/ACP pre-filter: every dial
		// path — ConnectAll, StartServer, reconnect, embedders — is refused
		// when the operator disabled the network.
		return nil, markPermanent(fmt.Errorf("security.network is off and MCP server %q uses a network transport", cfg.Name))
	}
	if m.dialFunc != nil {
		return m.dialFunc(ctx, cfg)
	}
	transport, err := transportFor(cfg, env)
	if err != nil {
		return nil, markPermanent(err)
	}
	return m.dialTransport(ctx, cfg, transport)
}

func (m *Manager) dialTransport(ctx context.Context, cfg ServerConfig, transport sdk.Transport) (*serverConn, error) {
	client := sdk.NewClient(&sdk.Implementation{
		Name:    "go-agent",
		Version: "1.0.0",
	}, nil)

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}

	var remoteTools []*sdk.Tool
	params := &sdk.ListToolsParams{}
	for {
		res, err := session.ListTools(ctx, params)
		if err != nil {
			_ = session.Close()
			return nil, fmt.Errorf("list tools: %w", err)
		}
		remoteTools = append(remoteTools, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		params.Cursor = res.NextCursor
	}

	conn := &serverConn{cfg: cfg, client: client, session: session}
	conn.tools = make([]tools.Tool, 0, len(remoteTools))
	for _, rt := range remoteTools {
		if rt == nil || rt.Name == "" {
			continue
		}
		if !toolAllowed(cfg, rt.Name) {
			continue
		}
		conn.tools = append(conn.tools, &remoteTool{
			name:              toolName(cfg.Name, rt.Name),
			description:       rt.Description,
			schema:            schemaMap(rt.InputSchema),
			readOnly:          rt.Annotations != nil && rt.Annotations.ReadOnlyHint,
			requireUserBearer: matchesAnyPattern(cfg.RequireUserBearer, rt.Name, toolName(cfg.Name, rt.Name)),
			server:            cfg.Name,
			remoteName:        rt.Name,
			manager:           m,
		})
	}
	return conn, nil
}

// toolAllowed applies the server's include/exclude globs to a remote tool.
// Patterns match the remote name or the exposed mcp_<server>_<tool> name;
// exclude wins, and an empty include list allows everything.
func toolAllowed(cfg ServerConfig, remoteName string) bool {
	exposed := toolName(cfg.Name, remoteName)
	if matchesAnyPattern(cfg.Exclude, remoteName, exposed) {
		return false
	}
	if len(cfg.Include) == 0 {
		return true
	}
	return matchesAnyPattern(cfg.Include, remoteName, exposed)
}

func matchesAnyPattern(patterns []string, names ...string) bool {
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		for _, name := range names {
			if pattern == name {
				return true
			}
			if ok, err := path.Match(pattern, name); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// watch reconnects a server whose session terminated unexpectedly. Sessions
// closed deliberately (manager Close or replacement) return nil from Wait and
// are left alone.
func (m *Manager) watch(conn *serverConn) {
	if conn == nil || conn.session == nil {
		return
	}
	if err := conn.session.Wait(); err == nil {
		return
	}
	m.mu.Lock()
	closed := m.closed
	current := m.servers[conn.cfg.Name] == conn
	if current && !closed {
		// Mark the connection dead so an on-demand StartServer can dial a
		// replacement instead of reporting success for a stale session.
		conn.dead = true
	}
	m.mu.Unlock()
	if closed || !current {
		return
	}
	m.reconnect(conn.cfg)
	m.maybeDropLazyConn(conn)
}

// dropConn removes a dead connection only when it is still the one registered
// under its name, so a concurrent successful ConnectServer is never undone.
func (m *Manager) dropConn(conn *serverConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.servers[conn.cfg.Name] != conn {
		return
	}
	delete(m.servers, conn.cfg.Name)
	m.rebuildLocked()
}

// reconnect retries cfg with exponential backoff until it succeeds, the
// manager closes, or the attempt budget is exhausted. Each attempt is bounded
// by reconnectTimeout: a server that accepts the connection and then hangs
// must not pin the watcher goroutine forever.
func (m *Manager) reconnect(cfg ServerConfig) {
	backoff := m.reconnectBase
	if backoff <= 0 {
		backoff = time.Second
	}
	timeout := m.reconnectTimeout
	if timeout <= 0 {
		timeout = defaultReconnectTimeout
	}
	for attempt := 0; attempt < 6; attempt++ {
		if !m.sleepReconnect(backoff) {
			return
		}
		m.mu.RLock()
		closed := m.closed
		m.mu.RUnlock()
		if closed {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		err := m.ConnectServer(ctx, cfg)
		cancel()
		if err == nil {
			return
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// sleepReconnect waits d unless the manager closes first; it reports whether
// the full wait completed.
func (m *Manager) sleepReconnect(d time.Duration) bool {
	m.mu.RLock()
	done := m.done
	closed := m.closed
	m.mu.RUnlock()
	if closed {
		return false
	}
	if done == nil {
		time.Sleep(d)
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
		return false
	case <-timer.C:
		return true
	}
}

func transportFor(cfg ServerConfig, env EnvResolver) (sdk.Transport, error) {
	transport := strings.ToLower(strings.TrimSpace(cfg.Transport))
	if transport == "" {
		switch {
		case cfg.Command != "":
			transport = "stdio"
		case cfg.URL != "":
			transport = "http"
		}
	}
	switch transport {
	case "stdio":
		if strings.TrimSpace(cfg.Command) == "" {
			return nil, errors.New("stdio transport requires a command")
		}
		cmd := exec.Command(cfg.Command, cfg.Args...)
		base := os.Environ()
		if env != nil {
			base = env.ChildEnv(base)
		}
		cmd.Env = mergedEnv(base, cfg.Env)
		return &sdk.CommandTransport{Command: cmd}, nil
	case "http", "streamable-http", "streamable":
		rawURL := strings.TrimSpace(cfg.URL)
		if rawURL == "" {
			return nil, errors.New("http transport requires a url")
		}
		if u, err := url.Parse(rawURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("http transport requires a valid http(s) url: %q", cfg.URL)
		}
		httpClient := http.DefaultClient
		if len(cfg.Headers) > 0 {
			httpClient = &http.Client{
				Transport: &headerTransport{base: http.DefaultTransport, headers: cfg.Headers},
			}
		}
		transport := &sdk.StreamableClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: httpClient,
		}
		if cfg.OAuth != nil {
			handler, err := newOAuthHandler(cfg.Name, cfg)
			if err != nil {
				return nil, err
			}
			transport.OAuthHandler = handler
		}
		return transport, nil
	default:
		return nil, fmt.Errorf("unsupported transport %q (use \"stdio\" or \"http\")", cfg.Transport)
	}
}

// headerTransport injects configured headers into every HTTP request.
type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range h.headers {
		clone.Header.Set(k, v)
	}
	// A context bearer (the current turn's own user token) replaces the
	// configured Authorization header — but only where one was configured:
	// the override never introduces credentials into a server that had none.
	if tok, ok := BearerFromContext(req.Context()); ok {
		for k := range h.headers {
			if strings.EqualFold(k, "Authorization") {
				clone.Header.Set(k, "Bearer "+tok)
				break
			}
		}
	}
	base := h.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// mergedEnv merges extra into base, with extra taking precedence.
func mergedEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	values := make(map[string]string, len(base)+len(extra))
	order := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, seen := values[key]; !seen {
			order = append(order, key)
		}
		values[key] = value
	}
	for key, value := range extra {
		if _, seen := values[key]; !seen {
			order = append(order, key)
		}
		values[key] = value
	}
	out := make([]string, 0, len(order))
	for _, key := range order {
		out = append(out, key+"="+values[key])
	}
	return out
}

// toolName builds the exposed tool name: mcp_<server>_<tool>, with every
// non-alphanumeric character replaced by an underscore.
func toolName(server, tool string) string {
	return "mcp_" + sanitizeName(server) + "_" + sanitizeName(tool)
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

// schemaMap normalizes the SDK's any-typed input schema to map[string]any.
func schemaMap(schema any) map[string]any {
	switch s := schema.(type) {
	case nil:
		return map[string]any{"type": "object"}
	case map[string]any:
		if s != nil {
			return s
		}
	case json.RawMessage:
		var m map[string]any
		if err := json.Unmarshal(s, &m); err == nil && m != nil {
			return m
		}
	default:
		encoded, err := json.Marshal(s)
		if err == nil {
			var m map[string]any
			if err := json.Unmarshal(encoded, &m); err == nil && m != nil {
				return m
			}
		}
	}
	return map[string]any{"type": "object"}
}

// remoteTool adapts an MCP server tool to the tools.Tool interface.
type remoteTool struct {
	name        string
	description string
	schema      map[string]any
	readOnly    bool
	// requireUserBearer rejects calls that do not carry a per-request user
	// bearer (mcp_servers.<name>.require_user_bearer), so the shared service
	// Authorization is never used for those tools.
	requireUserBearer bool
	server            string
	remoteName        string
	manager           *Manager
}

func (t *remoteTool) Name() string                     { return t.name }
func (t *remoteTool) Description() string              { return t.description }
func (t *remoteTool) ParametersSchema() map[string]any { return t.schema }
func (t *remoteTool) IsReadOnly() bool                 { return t.readOnly }

// errUserBearerRequired is returned when a tool restricted by
// require_user_bearer is called without a per-request user token.
var errUserBearerRequired = errors.New("此工具需要先綁定網站帳號（每次呼叫帶使用者本人權杖）才能使用，不能用共用服務金鑰呼叫；請先登入並連結網站帳號後再試")

// checkUserBearer enforces require_user_bearer against the call context.
func checkUserBearer(ctx context.Context) error {
	if tok, ok := BearerFromContext(ctx); ok && strings.TrimSpace(tok) != "" {
		return nil
	}
	return errUserBearerRequired
}

// Execute implements tools.Tool. It resolves the tool's current session
// through the manager, so a background reconnect replaces the session under
// existing tool values.
func (t *remoteTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if t.requireUserBearer {
		if err := checkUserBearer(ctx); err != nil {
			return "", err
		}
	}
	return t.manager.callTool(ctx, t.name, args)
}

// ToolInfo describes one discovered MCP tool.
type ToolInfo struct {
	Name        string
	Server      string
	RemoteName  string
	Description string
	ReadOnly    bool
	// Lazy marks a tool belonging to a lazy server; Cached marks metadata
	// read from the validated on-disk schema cache (the server is not
	// running). CachedAt is that cache's fetch time.
	Lazy     bool
	Cached   bool
	CachedAt time.Time
}

// ToolInfos returns the discovered tools sorted by exposed name.
func (m *Manager) ToolInfos() []ToolInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	infos := make([]ToolInfo, 0, len(m.tools))
	for _, t := range m.tools {
		if rt, ok := t.(*remoteTool); ok {
			infos = append(infos, ToolInfo{
				Name:        rt.name,
				Server:      rt.server,
				RemoteName:  rt.remoteName,
				Description: rt.description,
				ReadOnly:    rt.readOnly,
			})
		}
	}
	return infos
}

// DescribeTool returns the full description and input schema of an exposed
// tool name. Live tools win; for a lazy server that is not connected, a
// validated cache entry is returned instead (marked Cached). Once the server
// is connected, live truth is authoritative and a missing tool is "unknown".
//
// The lock is released around cache loading: ensureLazyCache takes m.mu for
// writing, and a whole-body RLock would deadlock every cached describe.
func (m *Manager) DescribeTool(name string) (ToolInfo, map[string]any, bool) {
	m.mu.RLock()
	for _, t := range m.tools {
		rt, ok := t.(*remoteTool)
		if !ok || rt.name != name {
			continue
		}
		info := ToolInfo{
			Name:        rt.name,
			Server:      rt.server,
			RemoteName:  rt.remoteName,
			Description: rt.description,
			ReadOnly:    rt.readOnly,
		}
		schema := rt.schema
		m.mu.RUnlock()
		return info, schema, true
	}
	m.mu.RUnlock()

	server, _, kind := m.lazyServerForTool(name)
	if kind != lazyLookupPrefix && kind != lazyLookupCache {
		return ToolInfo{}, nil, false
	}
	m.ensureLazyCache(server)
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, connected := m.servers[server]; connected {
		// Live truth is authoritative; the tool is absent there.
		return ToolInfo{}, nil, false
	}
	ls := m.lazy[server]
	if ls == nil {
		return ToolInfo{}, nil, false
	}
	for _, tool := range ls.cachedTools {
		if tool.Name != name {
			continue
		}
		return ToolInfo{
			Name:        tool.Name,
			Server:      server,
			RemoteName:  tool.RemoteName,
			Description: tool.Description,
			ReadOnly:    tool.ReadOnly,
			Lazy:        true,
			Cached:      true,
			CachedAt:    ls.cachedAt,
		}, tool.Schema, true
	}
	return ToolInfo{}, nil, false
}

// CallTool executes an exposed MCP tool by name.
func (m *Manager) CallTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	return m.callTool(ctx, name, args)
}

// callTool executes an exposed tool. A live tool always wins; otherwise the
// owning lazy server is resolved (unique prefix, or a unique validated cache
// entry when several prefixes match) and started, after which the remote name
// is resolved against the freshly discovered live tools — cached metadata is
// never used for execution.
func (m *Manager) callTool(ctx context.Context, exposedName string, args json.RawMessage) (string, error) {
	if out, err, ok := m.tryCallLive(ctx, exposedName, args); ok {
		return out, err
	}
	server, matches, kind := m.lazyServerForTool(exposedName)
	switch kind {
	case lazyLookupNone:
		return "", fmt.Errorf("mcp tool %q: server is not connected", exposedName)
	case lazyLookupAmbiguous:
		return "", fmt.Errorf("mcp tool %q: server is ambiguous (matches %s); use mcp_search with the server name to start it, or mcp_describe the tool", exposedName, strings.Join(matches, ", "))
	default:
		if err := m.StartServer(ctx, server); err != nil {
			return "", fmt.Errorf("mcp tool %q: starting server %q: %w", exposedName, server, err)
		}
		if out, err, ok := m.tryCallLive(ctx, exposedName, args); ok {
			return out, err
		}
		return "", fmt.Errorf("mcp tool %q: server %q is connected but no longer advertises this tool; run mcp_search again", exposedName, server)
	}
}

// callSession performs one MCP tool call and renders its result. Binary
// content (images, audio, resources) is saved under mediaDir and reduced to
// a text marker: the transcript never carries base64.
func callSession(ctx context.Context, session *sdk.ClientSession, exposedName, server, remoteName string, args json.RawMessage, mediaDir string) (string, error) {
	var arguments any
	if trimmed := bytes.TrimSpace(args); len(trimmed) > 0 && string(trimmed) != "null" {
		arguments = json.RawMessage(trimmed)
	}
	res, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name:      remoteName,
		Arguments: arguments,
	})
	if err != nil {
		return "", fmt.Errorf("mcp tool %q (%s): %w", exposedName, server, err)
	}

	out := renderMCPContent(res.Content, mediaDir)
	if out == "" && res.StructuredContent != nil {
		if encoded, err := json.Marshal(res.StructuredContent); err == nil {
			out = string(encoded)
		}
	}
	if res.IsError {
		if strings.TrimSpace(out) == "" {
			out = "(no error detail)"
		}
		return out, fmt.Errorf("mcp tool %q reported an error: %s", exposedName, strings.TrimSpace(out))
	}
	return out, nil
}
