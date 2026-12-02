package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/mcp"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// extraToolNames collects the names of the extras for assertions.
func extraToolNames(extras []tools.Tool) map[string]bool {
	names := make(map[string]bool, len(extras))
	for _, tool := range extras {
		names[tool.Name()] = true
	}
	return names
}

func wantExtraNames(t *testing.T, extras []tools.Tool, want ...string) {
	t.Helper()
	names := extraToolNames(extras)
	for _, name := range want {
		if !names[name] {
			t.Fatalf("extra tools %v are missing %q", names, name)
		}
	}
}

func TestExtraToolsMetaForLazyServers(t *testing.T) {
	t.Run("lazy server forces meta tools even with lazy_tools false", func(t *testing.T) {
		cfg := config.DefaultConfig()
		off := false
		cfg.MCP.LazyTools = &off
		cfg.MCPServers = map[string]config.MCPServerConfig{
			"fs": {Command: "fake", Lazy: true},
		}
		rt := &Runtime{Cfg: cfg, MCP: mcp.NewManager()}
		defer rt.MCP.Close()
		rt.connectMCP(context.Background())

		wantExtraNames(t, rt.ExtraTools(false), "mcp_search", "mcp_describe", "mcp_call")
	})

	t.Run("no lazy servers keeps eager direct mode", func(t *testing.T) {
		cfg := config.DefaultConfig()
		off := false
		cfg.MCP.LazyTools = &off
		cfg.MCPServers = map[string]config.MCPServerConfig{}
		rt := &Runtime{Cfg: cfg, MCP: mcp.NewManager()}
		defer rt.MCP.Close()
		rt.connectMCP(context.Background())

		names := extraToolNames(rt.ExtraTools(false))
		for _, meta := range []string{"mcp_search", "mcp_describe", "mcp_call"} {
			if names[meta] {
				t.Fatalf("eager direct mode exposed meta tool %q", meta)
			}
		}
	})

	t.Run("nil Cfg fail-safe is meta only", func(t *testing.T) {
		rt := &Runtime{MCP: mcp.NewManager()}
		defer rt.MCP.Close()
		rt.MCP.AddLazy([]mcp.ServerConfig{{Name: "fs", Command: "fake"}})
		wantExtraNames(t, rt.ExtraTools(false), "mcp_search", "mcp_describe", "mcp_call")
	})

	t.Run("default config exposes meta tools", func(t *testing.T) {
		cfg := config.DefaultConfig()
		rt := &Runtime{Cfg: cfg, MCP: mcp.NewManager()}
		defer rt.MCP.Close()
		wantExtraNames(t, rt.ExtraTools(false), "mcp_search", "mcp_describe", "mcp_call")
	})
}

func TestConnectMCPSkipsNetworkLazy(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Security.Network = config.NetworkOff
	cfg.MCPServers = map[string]config.MCPServerConfig{
		"remote": {Transport: "http", URL: "https://example.invalid/mcp", Lazy: true},
		"local":  {Command: "fake", Lazy: true},
	}
	rt := &Runtime{Cfg: cfg, MCP: mcp.NewManager(), Paths: config.Paths{Home: t.TempDir()}}
	defer rt.MCP.Close()
	// NewRuntime installs the same policy before connectMCP (runtime.go).
	rt.MCP.SetDenyNetwork(cfg.Security.NetworkOff())

	rt.connectMCP(context.Background())

	// The network lazy server is refused outright (warning), never registered.
	if names := rt.MCP.LazyServerNames(); len(names) != 1 || names[0] != "local" {
		t.Fatalf("LazyServerNames = %v, want [local]", names)
	}
	warnings := strings.Join(rt.WarningsSnapshot(), "\n")
	if !strings.Contains(warnings, `mcp server "remote" skipped`) || !strings.Contains(warnings, "security.network is off") {
		t.Fatalf("missing network-off warning:\n%s", warnings)
	}

	// Even a direct StartServer on a network transport fails closed without a
	// dial attempt (the deny gate lives in Manager.dial).
	rt.MCP.AddLazy([]mcp.ServerConfig{{Name: "probe", Transport: "http", URL: "https://example.invalid/mcp"}})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := rt.MCP.StartServer(ctx, "probe")
	if err == nil || !strings.Contains(err.Error(), "security.network is off") {
		t.Fatalf("StartServer(probe) = %v, want network-off refusal", err)
	}
}
