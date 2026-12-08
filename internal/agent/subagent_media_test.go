package agent

import (
	"context"
	"encoding/json"
	"strings"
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
	base.Register(staticTool{name: tools.SendMessageToolName})
	base.Register(staticTool{name: "read_file"})

	runner := NewSubagentRunner(SubagentConfig{BaseRegistry: base, MaxDepth: 3}, 0)
	child := runner.childRegistry()
	if _, ok := child.Get(tools.SendMediaToolName); ok {
		t.Fatalf("child registry must exclude %s", tools.SendMediaToolName)
	}
	if _, ok := child.Get(tools.SendMessageToolName); ok {
		t.Fatalf("child registry must exclude %s", tools.SendMessageToolName)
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

// readOnlyStaticTool is a staticTool that reports read-only, so the run_go
// script bridge accepts it as a candidate.
type readOnlyStaticTool struct{ name string }

func (t readOnlyStaticTool) Name() string        { return t.name }
func (t readOnlyStaticTool) Description() string { return "read-only static test tool" }
func (t readOnlyStaticTool) ParametersSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t readOnlyStaticTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "", nil
}
func (t readOnlyStaticTool) IsReadOnly() bool { return true }

// TestSubagentAllowlistNarrowsRunGoBridge pins audit #5: a child allowlist
// that drops read_file / search_files / web tools must also remove them from
// the run_go script bridge, without mutating the parent's snapshot.
func TestSubagentAllowlistNarrowsRunGoBridge(t *testing.T) {
	dir := t.TempDir()
	base := tools.NewRegistry()
	readFile := readOnlyStaticTool{name: "read_file"}
	search := readOnlyStaticTool{name: "search_files"}
	web := readOnlyStaticTool{name: "web_search"}
	base.Register(readFile)
	base.Register(search)
	base.Register(web)
	runGo := tools.NewRunGoTool(dir, nil)
	runGo.SetScriptBridge([]tools.Tool{readFile, search, web}, true)
	base.Register(runGo)

	child := NewSubagentRunner(SubagentConfig{
		BaseRegistry: base,
		MaxDepth:     1,
		AllowedTools: []string{"run_go"},
	}, 0).childRegistry()
	childRunGo, ok := child.Get("run_go")
	if !ok {
		t.Fatal("run_go missing from the child registry")
	}
	if strings.Contains(childRunGo.Description(), "agentBridge") {
		t.Fatal("child run_go kept a script bridge although only run_go is allowlisted")
	}
	if !strings.Contains(runGo.Description(), "agentBridge.ReadFile") {
		t.Fatal("narrowing mutated the parent run_go bridge")
	}

	// A partially narrowed allowlist keeps what it grants and drops the rest;
	// the web bridge disappears with web_search.
	partial := NewSubagentRunner(SubagentConfig{
		BaseRegistry: base,
		MaxDepth:     1,
		AllowedTools: []string{"run_go", "read_file"},
	}, 0).childRegistry()
	partialRunGo, ok := partial.Get("run_go")
	if !ok {
		t.Fatal("run_go missing from the narrowed child registry")
	}
	if !strings.Contains(partialRunGo.Description(), "agentBridge.ReadFile") {
		t.Fatal("allowlisted read_file is not reachable through the bridge")
	}
	if strings.Contains(partialRunGo.Description(), "WebSearch") {
		t.Fatal("web bridge survived although web_search is not allowlisted")
	}
	if !strings.Contains(runGo.Description(), "WebSearch") {
		t.Fatal("narrowing mutated the parent run_go network bridge")
	}
}
