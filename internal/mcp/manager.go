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
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"go-agent/internal/tools"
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
}

type serverConn struct {
	cfg     ServerConfig
	client  *sdk.Client
	session *sdk.ClientSession
	tools   []tools.Tool
}

// Manager owns a set of MCP client sessions and the tools discovered from
// them. It is safe for concurrent use.
type Manager struct {
	mu      sync.RWMutex
	servers map[string]*serverConn
	tools   []tools.Tool
}

// NewManager creates an empty manager.
func NewManager() *Manager {
	return &Manager{servers: make(map[string]*serverConn)}
}

// ConnectAll connects every configured server. Failures are collected and
// returned; other servers are still connected.
func (m *Manager) ConnectAll(ctx context.Context, servers []ServerConfig) []error {
	var errs []error
	for _, cfg := range servers {
		if err := m.ConnectServer(ctx, cfg); err != nil {
			errs = append(errs, fmt.Errorf("mcp server %q: %w", cfg.Name, err))
		}
	}
	return errs
}

// ConnectServer connects one server, discovers its tools and registers them.
// An existing connection under the same name is closed and replaced.
func (m *Manager) ConnectServer(ctx context.Context, cfg ServerConfig) error {
	if strings.TrimSpace(cfg.Name) == "" {
		return errors.New("server name is required")
	}
	conn, err := m.dial(ctx, cfg)
	if err != nil {
		return err
	}

	m.mu.Lock()
	if old, ok := m.servers[cfg.Name]; ok && old.session != nil {
		_ = old.session.Close()
	}
	m.servers[cfg.Name] = conn
	m.rebuildLocked()
	m.mu.Unlock()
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

// Close closes every session and clears the manager.
func (m *Manager) Close() error {
	m.mu.Lock()
	conns := m.servers
	m.servers = make(map[string]*serverConn)
	m.tools = nil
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

func (m *Manager) dial(ctx context.Context, cfg ServerConfig) (*serverConn, error) {
	transport, err := transportFor(cfg)
	if err != nil {
		return nil, err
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
		conn.tools = append(conn.tools, &remoteTool{
			name:        toolName(cfg.Name, rt.Name),
			description: rt.Description,
			schema:      schemaMap(rt.InputSchema),
			readOnly:    rt.Annotations != nil && rt.Annotations.ReadOnlyHint,
			server:      cfg.Name,
			remoteName:  rt.Name,
			session:     session,
		})
	}
	return conn, nil
}

func transportFor(cfg ServerConfig) (sdk.Transport, error) {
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
		cmd.Env = mergedEnv(os.Environ(), cfg.Env)
		return &sdk.CommandTransport{Command: cmd}, nil
	case "http", "streamable-http", "streamable":
		if strings.TrimSpace(cfg.URL) == "" {
			return nil, errors.New("http transport requires a url")
		}
		httpClient := http.DefaultClient
		if len(cfg.Headers) > 0 {
			httpClient = &http.Client{
				Transport: &headerTransport{base: http.DefaultTransport, headers: cfg.Headers},
			}
		}
		return &sdk.StreamableClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: httpClient,
		}, nil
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
	server      string
	remoteName  string
	session     *sdk.ClientSession
}

func (t *remoteTool) Name() string                     { return t.name }
func (t *remoteTool) Description() string              { return t.description }
func (t *remoteTool) ParametersSchema() map[string]any { return t.schema }
func (t *remoteTool) IsReadOnly() bool                 { return t.readOnly }

// Execute implements tools.Tool.
func (t *remoteTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var arguments any
	if trimmed := bytes.TrimSpace(args); len(trimmed) > 0 && string(trimmed) != "null" {
		arguments = json.RawMessage(trimmed)
	}
	res, err := t.session.CallTool(ctx, &sdk.CallToolParams{
		Name:      t.remoteName,
		Arguments: arguments,
	})
	if err != nil {
		return "", fmt.Errorf("mcp tool %q (%s): %w", t.name, t.server, err)
	}

	var b strings.Builder
	for _, content := range res.Content {
		switch v := content.(type) {
		case *sdk.TextContent:
			b.WriteString(v.Text)
		default:
			fmt.Fprintf(&b, "[non-text content omitted: %T]", content)
		}
	}
	out := b.String()
	if out == "" && res.StructuredContent != nil {
		if encoded, err := json.Marshal(res.StructuredContent); err == nil {
			out = string(encoded)
		}
	}
	if res.IsError {
		if strings.TrimSpace(out) == "" {
			out = "(no error detail)"
		}
		return out, fmt.Errorf("mcp tool %q reported an error: %s", t.name, strings.TrimSpace(out))
	}
	return out, nil
}
