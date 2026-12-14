package gateway

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// namedExtraTool is an extra tool with a configurable name, standing in for
// an MCP tool (mcp_<server>_<tool>) wired into the gateway registry.
type namedExtraTool string

func (n namedExtraTool) Name() string        { return string(n) }
func (n namedExtraTool) Description() string { return "test extra tool" }
func (n namedExtraTool) ParametersSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (n namedExtraTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "ok", nil
}

// TestGatewayToolsEnabledAllowList pins that tools.enabled restricts gateway
// sessions too: a chat limited to its MCP tools plus send_media gets exactly
// those, and terminal / file / web / vision / memory tools stay out.
func TestGatewayToolsEnabledAllowList(t *testing.T) {
	const mcpTool = "mcp_shop_tos_search"
	f := newRouterFixture(t, namedExtraTool(mcpTool))
	f.cfg.Tools.Enabled = []string{mcpTool, tools.SendMediaToolName}
	media := newMediaMockAdapter("discord")
	r := f.makeRouterWith(media, 0)
	sendMessage(t, r, media, "chat-allow", "user-1", "hello")

	reqs := f.provider.snapshotRequests()
	if len(reqs) == 0 {
		t.Fatal("no provider requests recorded")
	}
	names := toolsInRequest(reqs[0])
	for _, want := range []string{mcpTool, tools.SendMediaToolName} {
		if !names[want] {
			t.Fatalf("allowed tool %s missing from the request tool set: %v", want, names)
		}
	}
	for _, banned := range []string{
		"terminal", "read_file", "write_file", "patch_file", "search_files",
		"web_search", "web_extract", "memory", "session_search", "vision_analyze",
	} {
		if names[banned] {
			t.Fatalf("tool %s leaked past tools.enabled: %v", banned, names)
		}
	}
}

// TestGatewayWithoutToolsEnabledKeepsStandardTools guards the zero-value
// config: no tools.enabled means the full standard surface stays available.
func TestGatewayWithoutToolsEnabledKeepsStandardTools(t *testing.T) {
	f := newRouterFixture(t, namedExtraTool("mcp_shop_tos_search"))
	f.send("chat-default", "hello")
	reqs := f.provider.snapshotRequests()
	if len(reqs) == 0 {
		t.Fatal("no provider requests recorded")
	}
	names := toolsInRequest(reqs[0])
	for _, want := range []string{"terminal", "read_file", "web_search", "mcp_shop_tos_search"} {
		if !names[want] {
			t.Fatalf("default (unrestricted) tool set is missing %s: %v", want, names)
		}
	}
}
