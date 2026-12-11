package cli

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// namedTool is a minimal tools.Tool for registry-filter tests.
type namedTool string

func (n namedTool) Name() string                                             { return string(n) }
func (n namedTool) Description() string                                      { return "test tool" }
func (n namedTool) ParametersSchema() map[string]any                         { return map[string]any{"type": "object"} }
func (n namedTool) Execute(context.Context, json.RawMessage) (string, error) { return "", nil }

func TestWithoutToolsDropsSharedMCPTools(t *testing.T) {
	extras := []tools.Tool{
		namedTool("mcp_shop_search"),
		namedTool("mcp_shop_admin"),
		namedTool("cronjob_manage"),
	}
	got := withoutTools(extras, []tools.Tool{namedTool("mcp_shop_search"), namedTool("mcp_shop_admin")})
	if len(got) != 1 || got[0].Name() != "cronjob_manage" {
		t.Fatalf("withoutTools = %v, want only cronjob_manage", names(got))
	}
}

func TestWithoutToolsEmptyDropKeepsEverything(t *testing.T) {
	extras := []tools.Tool{namedTool("mcp_a"), namedTool("mcp_b")}
	if got := withoutTools(extras, nil); len(got) != 2 {
		t.Fatalf("withoutTools(nil) = %v", names(got))
	}
}

func names(list []tools.Tool) []string {
	out := make([]string, 0, len(list))
	for _, t := range list {
		out = append(out, t.Name())
	}
	return out
}
