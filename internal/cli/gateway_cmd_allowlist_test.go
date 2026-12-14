package cli

import (
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// TestValidateGatewayToolAllowList pins that naming concrete MCP tools in
// tools.enabled while MCP exposure is lazy is rejected at gateway startup —
// otherwise the allow-list silently strips every MCP tool — while eager mode,
// non-MCP allow-lists and meta tools stay valid.
func TestValidateGatewayToolAllowList(t *testing.T) {
	lazy := config.DefaultConfig() // mcp.lazy_tools defaults to true
	lazy.Tools.Enabled = []string{"mcp_shop_tos_search", "send_media"}
	if err := validateGatewayToolAllowList(lazy); err == nil || !strings.Contains(err.Error(), "mcp.lazy_tools") {
		t.Fatalf("lazy + concrete MCP allow-list err = %v, want mcp.lazy_tools error", err)
	}

	// Meta tools are the lazy surface itself; no error.
	meta := config.DefaultConfig()
	meta.Tools.Enabled = []string{"mcp_search", "mcp_call", "send_media"}
	if err := validateGatewayToolAllowList(meta); err != nil {
		t.Fatalf("lazy + meta allow-list rejected: %v", err)
	}

	// tools.enabled without MCP names is fine even when lazy.
	nonMCP := config.DefaultConfig()
	nonMCP.Tools.Enabled = []string{"send_media", "terminal"}
	if err := validateGatewayToolAllowList(nonMCP); err != nil {
		t.Fatalf("lazy + non-MCP allow-list rejected: %v", err)
	}

	// Eager mode exposes concrete tools directly.
	eager := config.DefaultConfig()
	off := false
	eager.MCP.LazyTools = &off
	eager.Tools.Enabled = []string{"mcp_shop_tos_search", "send_media"}
	if err := validateGatewayToolAllowList(eager); err != nil {
		t.Fatalf("eager + concrete MCP allow-list rejected: %v", err)
	}

	// A single lazy server also hides concrete tools behind meta tools.
	lazyServer := config.DefaultConfig()
	lazyServer.MCP.LazyTools = &off
	lazyServer.MCPServers = map[string]config.MCPServerConfig{
		"shop": {Lazy: true},
	}
	lazyServer.Tools.Enabled = []string{"mcp_shop_tos_search"}
	if err := validateGatewayToolAllowList(lazyServer); err == nil {
		t.Fatal("lazy mcp_servers entry + concrete allow-list accepted")
	}

	// No enabled list means no restriction; nil config is safe.
	if err := validateGatewayToolAllowList(config.DefaultConfig()); err != nil {
		t.Fatalf("default config rejected: %v", err)
	}
	if err := validateGatewayToolAllowList(nil); err != nil {
		t.Fatalf("nil config rejected: %v", err)
	}
}
