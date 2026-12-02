package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// staticTool is a minimal named tool for registry tests.
type staticTool struct{ name string }

func (t staticTool) Name() string        { return t.name }
func (t staticTool) Description() string { return "static test tool" }
func (t staticTool) ParametersSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t staticTool) Execute(context.Context, json.RawMessage) (string, error) { return "", nil }

func TestSubagentRegistryExcludesSendMedia(t *testing.T) {
	base := tools.NewRegistry()
	base.Register(staticTool{name: tools.SendMediaToolName})
	base.Register(staticTool{name: "read_file"})

	runner := NewSubagentRunner(SubagentConfig{BaseRegistry: base, MaxDepth: 3}, 0)
	child := runner.childRegistry()
	if _, ok := child.Get(tools.SendMediaToolName); ok {
		t.Fatalf("child registry must exclude %s", tools.SendMediaToolName)
	}
	if _, ok := child.Get("read_file"); !ok {
		t.Fatal("child registry lost an ordinary tool")
	}
}

func TestSubagentRegistryWithoutMediaTool(t *testing.T) {
	base := tools.NewRegistry()
	base.Register(staticTool{name: "read_file"})
	child := NewSubagentRunner(SubagentConfig{BaseRegistry: base, MaxDepth: 1}, 0).childRegistry()
	if child == nil {
		t.Fatal("child registry is nil")
	}
	// A nil base registry must also yield a usable child registry.
	if child := NewSubagentRunner(SubagentConfig{MaxDepth: 2}, 0).childRegistry(); child == nil {
		t.Fatal("nil base registry produced no child registry")
	}
}

// TestSubagentAllowedToolsNarrowsInheritedSurface pins audit #32: an
// operator-configured allowlist restricts delegated children, and the fixed
// exclusions still win over an allowlisted name.
func TestSubagentAllowedToolsNarrowsInheritedSurface(t *testing.T) {
	base := tools.NewRegistry()
	base.Register(staticTool{name: "read_file"})
	base.Register(staticTool{name: "terminal"})
	base.Register(staticTool{name: "web_search"})
	base.Register(staticTool{name: tools.SendMediaToolName})

	child := NewSubagentRunner(SubagentConfig{
		BaseRegistry: base,
		MaxDepth:     1,
		AllowedTools: []string{"read_file", "web_search", tools.SendMediaToolName},
	}, 0).childRegistry()
	if _, ok := child.Get("read_file"); !ok {
		t.Fatal("allowlisted tool missing from the child registry")
	}
	if _, ok := child.Get("web_search"); !ok {
		t.Fatal("allowlisted web tool missing from the child registry")
	}
	if _, ok := child.Get("terminal"); ok {
		t.Fatal("non-allowlisted tool leaked into the child registry")
	}
	if _, ok := child.Get(tools.SendMediaToolName); ok {
		t.Fatal("fixed exclusion did not beat the allowlist")
	}
}
