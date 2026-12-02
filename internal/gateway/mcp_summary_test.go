package gateway

import (
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/mcp"
)

// fakeMCPInspector is a hand-built MCPInspector for /mcp tests.
type fakeMCPInspector struct {
	servers []string
	lazy    []string
	tools   []mcp.ToolInfo
	search  []mcp.ToolInfo
}

func (f fakeMCPInspector) ServerNames() []string           { return f.servers }
func (f fakeMCPInspector) LazyServerNames() []string       { return f.lazy }
func (f fakeMCPInspector) ToolInfos() []mcp.ToolInfo       { return f.tools }
func (f fakeMCPInspector) SearchToolInfos() []mcp.ToolInfo { return f.search }

// mcpTestConfig builds a config whose MCP servers merge with the fake's state:
// fs is a plain enabled server, github a lazy one, old a disabled one.
func mcpTestConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.MCPServers = map[string]config.MCPServerConfig{
		"fs":     {},
		"github": {Lazy: true},
		"old":    {Enabled: boolPtr(false)},
	}
	return cfg
}

func boolPtr(v bool) *bool { return &v }

// newMCPTestRouter builds a router with no store dependencies; /mcp never
// touches sessions or the store.
func newMCPTestRouter(inspector MCPInspector) (*Router, *mockAdapter) {
	adapter := newMockAdapter("discord")
	r := NewRouter(RouterConfig{
		Resources: Resources{
			Config: mcpTestConfig(),
			MCP:    inspector,
		},
	})
	r.RegisterAdapter(adapter)
	return r, adapter
}

// TestRouterMCPNotConfigured pins the nil-dependency answer.
func TestRouterMCPNotConfigured(t *testing.T) {
	r, adapter := newMCPTestRouter(nil)
	sendMessage(t, r, adapter, "chat-1", "user-1", "/mcp")
	if got := adapter.lastText(); got != "MCP is not configured." {
		t.Fatalf("/mcp without an inspector = %q", got)
	}
}

// TestRouterMCPListing pins the merged listing: connected servers show live
// tool counts, lazy servers show cached tool counts, and configured-but-off
// servers are called out instead of silently disappearing.
func TestRouterMCPListing(t *testing.T) {
	inspector := fakeMCPInspector{
		servers: []string{"fs"},
		lazy:    []string{"github"},
		tools: []mcp.ToolInfo{
			{Name: "mcp_fs_read_file", Server: "fs", Description: "Read a file"},
			{Name: "mcp_fs_write_file", Server: "fs", Description: "Write a file", ReadOnly: false},
		},
		search: []mcp.ToolInfo{
			{Name: "mcp_fs_read_file", Server: "fs"},
			{Name: "mcp_fs_write_file", Server: "fs"},
			{Name: "mcp_github_search_issues", Server: "github", Cached: true},
		},
	}
	r, adapter := newMCPTestRouter(inspector)
	sendMessage(t, r, adapter, "chat-1", "user-1", "/mcp")
	got := adapter.lastText()
	for _, want := range []string{
		"MCP servers: 1 connected, 1 lazy, 1 not connected",
		"(1 disabled)",
		"- fs: connected — 2 tools",
		"- github: lazy, connects on first use — 1 tool cached",
		"- old: disabled in config",
		"Send /mcp <server> for one server's tools.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("/mcp output missing %q:\n%s", want, got)
		}
	}
}

// TestRouterMCPDetail pins the per-server view for live, cached and unknown
// servers.
func TestRouterMCPDetail(t *testing.T) {
	inspector := fakeMCPInspector{
		servers: []string{"fs"},
		lazy:    []string{"github"},
		tools: []mcp.ToolInfo{
			{Name: "mcp_fs_read_file", Server: "fs", Description: "Read a file\nSecond line is not shown", ReadOnly: true},
		},
		search: []mcp.ToolInfo{
			{Name: "mcp_fs_read_file", Server: "fs"},
			{Name: "mcp_github_search_issues", Server: "github", Cached: true, Description: "Search issues"},
		},
	}
	r, adapter := newMCPTestRouter(inspector)

	sendMessage(t, r, adapter, "chat-1", "user-1", "/mcp fs")
	got := adapter.lastText()
	if !strings.Contains(got, "MCP server fs: connected — 1 tool") {
		t.Fatalf("live detail header = %q", got)
	}
	if !strings.Contains(got, "mcp_fs_read_file (read-only): Read a file") {
		t.Fatalf("live detail tool = %q", got)
	}
	if strings.Contains(got, "Second line") {
		t.Fatalf("multi-line description leaked into the listing: %q", got)
	}

	sendMessage(t, r, adapter, "chat-1", "user-1", "/mcp github")
	got = adapter.lastText()
	if !strings.Contains(got, "MCP server github: lazy, connects on first use — 1 tool (cached schema)") {
		t.Fatalf("cached detail header = %q", got)
	}
	if !strings.Contains(got, "mcp_github_search_issues") {
		t.Fatalf("cached detail tool = %q", got)
	}

	sendMessage(t, r, adapter, "chat-1", "user-1", "/mcp nope")
	got = adapter.lastText()
	if !strings.Contains(got, "Unknown MCP server nope") || !strings.Contains(got, "fs") {
		t.Fatalf("unknown server reply = %q", got)
	}
}

// TestRouterMCPHelpMentionsCommand pins that /help advertises /mcp.
func TestRouterMCPHelpMentionsCommand(t *testing.T) {
	r, adapter := newMCPTestRouter(nil)
	sendMessage(t, r, adapter, "chat-1", "user-1", "/help")
	if got := adapter.lastText(); !strings.Contains(got, "/mcp") {
		t.Fatalf("/help does not mention /mcp:\n%s", got)
	}
}
