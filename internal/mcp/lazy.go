package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// lazySearchLimit caps one mcp_search result list.
const lazySearchLimit = 50

// NewLazyTools returns the meta tools that expose MCP servers without placing
// every discovered tool schema in the prompt: mcp_search, mcp_describe and
// mcp_call. Their definitions are static, so the session's frozen tool list
// stays cache-safe while servers connect in the background.
func NewLazyTools(m *Manager) []tools.Tool {
	return []tools.Tool{
		&lazySearchTool{manager: m},
		&lazyDescribeTool{manager: m},
		&lazyCallTool{manager: m},
	}
}

// lazySearchTool lists MCP tools matching a query.
type lazySearchTool struct{ manager *Manager }

func (t *lazySearchTool) Name() string { return "mcp_search" }

func (t *lazySearchTool) Description() string {
	return "Search the tools of connected MCP servers. MCP tool schemas are not in your tool list; " +
		"find a tool here, read its schema with mcp_describe, then run it with mcp_call."
}

func (t *lazySearchTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{
				"type":        "string",
				"description": "Case-insensitive text matched against tool names, servers and descriptions. Empty lists everything.",
			},
		},
		"additionalProperties": false,
	}
}

func (t *lazySearchTool) IsReadOnly() bool { return true }

func (t *lazySearchTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Query string `json:"query"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("mcp_search: invalid arguments: %w", err)
		}
	}

	servers := t.manager.ServerNames()
	if len(servers) == 0 {
		return "No MCP server is connected yet.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Connected MCP servers: %s\n", strings.Join(servers, ", "))

	query := strings.ToLower(strings.TrimSpace(args.Query))
	matched := 0
	for _, info := range t.manager.ToolInfos() {
		if query != "" &&
			!strings.Contains(strings.ToLower(info.Name), query) &&
			!strings.Contains(strings.ToLower(info.Server), query) &&
			!strings.Contains(strings.ToLower(info.Description), query) {
			continue
		}
		if matched == lazySearchLimit {
			b.WriteString("\n…more results omitted; narrow the query.\n")
			break
		}
		fmt.Fprintf(&b, "\n%s (server %s)\n  %s\n", info.Name, info.Server, firstLine(info.Description))
		matched++
	}
	if matched == 0 {
		fmt.Fprintf(&b, "\nNo MCP tool matches %q.", args.Query)
	} else {
		b.WriteString("\nUse mcp_describe {\"name\": ...} for the input schema, then mcp_call to run it.")
	}
	return b.String(), nil
}

// lazyDescribeTool shows one MCP tool's full schema.
type lazyDescribeTool struct{ manager *Manager }

func (t *lazyDescribeTool) Name() string { return "mcp_describe" }

func (t *lazyDescribeTool) Description() string {
	return "Show the full description and JSON input schema of one MCP tool found with mcp_search."
}

func (t *lazyDescribeTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "Exposed tool name, e.g. mcp_github_create_issue (see mcp_search).",
			},
		},
		"required":             []string{"name"},
		"additionalProperties": false,
	}
}

func (t *lazyDescribeTool) IsReadOnly() bool { return true }

func (t *lazyDescribeTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("mcp_describe: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return "", fmt.Errorf("mcp_describe: name is required")
	}
	info, schema, ok := t.manager.DescribeTool(name)
	if !ok {
		return "", fmt.Errorf("mcp_describe: unknown MCP tool %q (use mcp_search to find it)", name)
	}
	encoded, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		encoded = []byte("{}")
	}
	readOnly := ""
	if info.ReadOnly {
		readOnly = " (read-only)"
	}
	return fmt.Sprintf("%s — %s on server %q%s\n\n%s\n\nInput schema:\n%s",
		info.Name, info.RemoteName, info.Server, readOnly, strings.TrimSpace(info.Description), encoded), nil
}

// lazyCallTool runs one MCP tool by name.
type lazyCallTool struct{ manager *Manager }

func (t *lazyCallTool) Name() string { return "mcp_call" }

func (t *lazyCallTool) Description() string {
	return "Run one MCP tool discovered with mcp_search. Arguments must match the tool's input schema (see mcp_describe)."
}

func (t *lazyCallTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "Exposed tool name, e.g. mcp_github_create_issue.",
			},
			"arguments": map[string]any{
				"type":        "object",
				"description": "Tool arguments matching the tool's input schema; omit for tools that take none.",
			},
		},
		"required":             []string{"name"},
		"additionalProperties": false,
	}
}

func (t *lazyCallTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("mcp_call: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return "", fmt.Errorf("mcp_call: name is required")
	}
	return t.manager.CallTool(ctx, name, args.Arguments)
}

// firstLine returns the first non-empty line of s, clipped.
func firstLine(s string) string {
	line := strings.TrimSpace(s)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	if len(line) > 160 {
		line = line[:160] + "…"
	}
	if line == "" {
		return "(no description)"
	}
	return line
}
