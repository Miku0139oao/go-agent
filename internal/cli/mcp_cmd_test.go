package cli

import (
	"context"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Miku0139oao/go-agent/internal/config"
	agentmcp "github.com/Miku0139oao/go-agent/internal/mcp"
	"github.com/Miku0139oao/go-agent/internal/mcpserve"
)

func TestMCPServeCommandRegistered(t *testing.T) {
	root := NewRootCmd()
	cmd, _, err := root.Find([]string{"mcp", "serve"})
	if err != nil {
		t.Fatalf("find mcp serve: %v", err)
	}
	if cmd.Name() != "serve" {
		t.Fatalf("resolved command %q, want serve", cmd.Name())
	}
	if cmd.Flags().Lookup("check") == nil {
		t.Fatal("mcp serve has no --check flag")
	}
}

func TestResolveMCPServeTokens(t *testing.T) {
	cfg := &config.Config{MCPServe: config.MCPServeConfig{Clients: map[string]config.MCPServeClient{
		"web": {TokenEnv: "WEB_GUEST_TOKEN"},
	}}}
	rt := &Runtime{Cfg: cfg, Env: config.NewEnvResolverWithProc(
		map[string]string{"WEB_GUEST_TOKEN": "s3cr3t-value"},
		func(string) (string, bool) { return "", false },
	)}
	tokens, err := resolveMCPServeTokens(rt)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if tokens["web"] != "s3cr3t-value" {
		t.Fatalf("token = %q, want the resolved value", tokens["web"])
	}

	missing := &config.Config{MCPServe: config.MCPServeConfig{Clients: map[string]config.MCPServeClient{
		"web": {TokenEnv: "MISSING_GUEST_TOKEN"},
	}}}
	rt = &Runtime{Cfg: missing, Env: config.NewEnvResolverWithProc(nil, func(string) (string, bool) { return "", false })}
	_, err = resolveMCPServeTokens(rt)
	if err == nil || !strings.Contains(err.Error(), "MISSING_GUEST_TOKEN") {
		t.Fatalf("missing env err = %v, want the variable name", err)
	}

	if _, err := resolveMCPServeTokens(&Runtime{Cfg: &config.Config{}}); err == nil {
		t.Fatal("resolve accepted a config without clients")
	}
	empty := &config.Config{MCPServe: config.MCPServeConfig{Clients: map[string]config.MCPServeClient{
		"web": {},
	}}}
	if _, err := resolveMCPServeTokens(&Runtime{Cfg: empty}); err == nil || !strings.Contains(err.Error(), "token_env") {
		t.Fatalf("empty token_env err = %v", err)
	}
}

func boolPtr(v bool) *bool { return &v }

// fakeMCPManager connects one in-memory MCP server exposing a single tool and
// returns the manager plus the exposed tool names. readOnly controls whether
// the tool carries the readOnlyHint annotation the guest surface requires.
func fakeMCPManager(t *testing.T, serverName, toolName string, readOnly bool) (*agentmcp.Manager, []string) {
	t.Helper()
	sdk := sdkmcp.NewServer(&sdkmcp.Implementation{Name: serverName, Version: "1"}, nil)
	tool := &sdkmcp.Tool{Name: toolName, Description: "test echo"}
	if readOnly {
		tool.Annotations = &sdkmcp.ToolAnnotations{ReadOnlyHint: true}
	}
	sdkmcp.AddTool(sdk, tool,
		func(context.Context, *sdkmcp.CallToolRequest, struct{}) (*sdkmcp.CallToolResult, struct{}, error) {
			return &sdkmcp.CallToolResult{}, struct{}{}, nil
		})
	st, ct := sdkmcp.NewInMemoryTransports()
	go func() {
		ss, err := sdk.Connect(context.Background(), st, nil)
		if err == nil {
			_ = ss.Wait()
		}
	}()
	mgr := agentmcp.NewManager()
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.ConnectTransport(context.Background(), serverName, ct); err != nil {
		t.Fatalf("connect fake MCP server: %v", err)
	}
	names := make([]string, 0, 1)
	for _, tl := range mgr.Tools() {
		names = append(names, tl.Name())
	}
	if len(names) != 1 {
		t.Fatalf("fake server exposed %v, want one tool", names)
	}
	return mgr, names
}

func guestConfig(enabled []string) *config.Config {
	off := false
	return &config.Config{
		Provider: "custom",
		Model:    "deepseek-v4.1-flash",
		MCP:      config.MCPConfig{LazyTools: &off},
		MCPServers: map[string]config.MCPServerConfig{
			"fake": {Transport: "http", URL: "http://127.0.0.1:1", Include: []string{"*"}},
		},
		Tools: config.ToolsConfig{Enabled: enabled},
	}
}

func TestValidateGuestRuntime(t *testing.T) {
	mgr, names := fakeMCPManager(t, "fake", "echo_tool", true)
	settings := mcpserve.Settings{MaxMessageChars: 100}

	rt := &Runtime{Cfg: guestConfig(names), MCP: mgr}
	if err := validateGuestRuntime(rt, settings); err != nil {
		t.Fatalf("valid guest runtime refused: %v", err)
	}

	cases := []struct {
		name    string
		mutate  func(*config.Config)
		wantErr string
	}{
		{
			name:    "missing advertised tool",
			mutate:  func(c *config.Config) { c.Tools.Enabled = append(c.Tools.Enabled, "mcp_fake_absent") },
			wantErr: "not advertised",
		},
		{
			name: "lazy tools enabled",
			mutate: func(c *config.Config) {
				on := true
				c.MCP.LazyTools = &on
			},
			wantErr: "lazy_tools",
		},
		{
			name:    "no mcp servers",
			mutate:  func(c *config.Config) { c.MCPServers = nil },
			wantErr: "no mcp_servers",
		},
		{
			name:    "empty include",
			mutate:  func(c *config.Config) { c.MCPServers["fake"] = config.MCPServerConfig{Enabled: boolPtr(true)} },
			wantErr: "include must be a non-empty",
		},
		{
			name: "disabled server",
			mutate: func(c *config.Config) {
				c.MCPServers["fake"] = config.MCPServerConfig{Enabled: boolPtr(false), Include: []string{"*"}}
			},
			wantErr: "disabled",
		},
		{
			name:    "empty allow-list",
			mutate:  func(c *config.Config) { c.Tools.Enabled = nil },
			wantErr: "tools.enabled",
		},
		{
			name:    "non-mcp tool",
			mutate:  func(c *config.Config) { c.Tools.Enabled = append(c.Tools.Enabled, "terminal") },
			wantErr: "not an mcp_ tool",
		},
		{
			name:    "meta tool",
			mutate:  func(c *config.Config) { c.Tools.Enabled = append(c.Tools.Enabled, "mcp_search") },
			wantErr: "lazy meta tool",
		},
		{
			name:    "enabled and disabled",
			mutate:  func(c *config.Config) { c.Tools.Disabled = append(c.Tools.Disabled, names[0]) },
			wantErr: "both enabled and disabled",
		},
		{
			name:    "subagents enabled",
			mutate:  func(c *config.Config) { c.Subagent.MaxDepth = 1 },
			wantErr: "subagent.max_depth",
		},
	}
	for _, tc := range cases {
		cfg := guestConfig(append([]string(nil), names...))
		tc.mutate(cfg)
		err := validateGuestRuntime(&Runtime{Cfg: cfg, MCP: mgr}, settings)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%s: err = %v, want containing %q", tc.name, err, tc.wantErr)
		}
	}

	// Lazy servers bypass the allow-list through mcp_call, so they are
	// refused even though the concrete tools are enabled.
	lazyMgr, lazyNames := fakeMCPManager(t, "other", "tool", true)
	lazyMgr.AddLazy([]agentmcp.ServerConfig{{Name: "lazy"}})
	err := validateGuestRuntime(&Runtime{Cfg: guestConfig(lazyNames), MCP: lazyMgr}, settings)
	if err == nil || !strings.Contains(err.Error(), "lazy: true") {
		t.Fatalf("lazy server err = %v", err)
	}

	// A tool whose server does not declare readOnlyHint counts as mutating
	// and must be refused, as must one the server never annotated at all.
	mutMgr, mutNames := fakeMCPManager(t, "fake", "write_tool", false)
	err = validateGuestRuntime(&Runtime{Cfg: guestConfig(mutNames), MCP: mutMgr}, settings)
	if err == nil || !strings.Contains(err.Error(), "not marked read-only") {
		t.Fatalf("unannotated tool err = %v", err)
	}
}
