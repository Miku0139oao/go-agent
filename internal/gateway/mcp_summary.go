package gateway

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/mcp"
)

// MCPInspector is the read-only view of MCP servers that the /mcp command
// needs. *mcp.Manager implements it; tests can substitute a fake. None of
// these methods dials a server: /mcp is answered from memory (live
// connections, the lazy-server registry and the on-disk schema cache), so a
// status query can never hang on a dead server.
type MCPInspector interface {
	ServerNames() []string
	LazyServerNames() []string
	ToolInfos() []mcp.ToolInfo
	SearchToolInfos() []mcp.ToolInfo
}

const (
	// mcpServerListLimit caps the /mcp server listing.
	mcpServerListLimit = 30
	// mcpToolListLimit caps the tools listed for one /mcp <server>; the rest
	// are summarized in one line so a large server cannot flood the chat.
	mcpToolListLimit = 30
	// mcpDescriptionRunes caps one tool description inside the listing.
	mcpDescriptionRunes = 120
)

// mcpServerView merges what the manager knows about a server with what the
// config declares. The merge matters because the manager only knows connected
// servers and registered lazy servers: an eager server whose startup connect
// failed is invisible there but still worth listing.
type mcpServerView struct {
	name       string
	lazy       bool
	connected  bool
	configured bool
	enabled    bool
	live       []mcp.ToolInfo
	cached     []mcp.ToolInfo
}

// stateLabel renders the one-line status of the server.
func (v mcpServerView) stateLabel() string {
	switch {
	case v.connected && v.lazy:
		return "connected (lazy)"
	case v.connected:
		return "connected"
	case v.lazy:
		return "lazy, connects on first use"
	case v.configured && !v.enabled:
		return "disabled in config"
	default:
		return "not connected"
	}
}

// mcpServerViews builds the merged server list for res's home, sorted by name.
func (r *Router) mcpServerViews(res *Resources) []mcpServerView {
	insp := res.MCP
	views := make(map[string]*mcpServerView)
	get := func(name string) *mcpServerView {
		view := views[name]
		if view == nil {
			view = &mcpServerView{name: name}
			views[name] = view
		}
		return view
	}
	if cfg := r.configFor(res); cfg != nil {
		for name, server := range cfg.MCPServers {
			view := get(name)
			view.configured = true
			view.enabled = server.IsEnabled()
			view.lazy = server.Lazy
		}
	}
	for _, name := range insp.ServerNames() {
		get(name).connected = true
	}
	for _, name := range insp.LazyServerNames() {
		get(name).lazy = true
	}
	for _, info := range insp.ToolInfos() {
		view := get(info.Server)
		view.live = append(view.live, info)
	}
	for _, info := range insp.SearchToolInfos() {
		view := get(info.Server)
		if info.Cached {
			view.cached = append(view.cached, info)
		}
	}
	out := make([]mcpServerView, 0, len(views))
	for _, view := range views {
		sort.Slice(view.live, func(i, j int) bool { return view.live[i].Name < view.live[j].Name })
		sort.Slice(view.cached, func(i, j int) bool { return view.cached[i].Name < view.cached[j].Name })
		out = append(out, *view)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// mcpSummary renders /mcp and /mcp <server> from the chat's bound home; a
// profile's server list is never merged with the primary one.
func (r *Router) mcpSummary(ch *chatState, args string) string {
	res := r.resourcesFor(ch)
	if res.MCP == nil {
		return "MCP is not configured."
	}
	views := r.mcpServerViews(res)
	if query := strings.TrimSpace(args); query != "" {
		return mcpServerDetail(views, query)
	}
	if len(views) == 0 {
		return "No MCP servers are configured."
	}

	var connected, lazyIdle, down, disabled int
	for _, view := range views {
		switch {
		case view.connected:
			connected++
		case view.lazy:
			lazyIdle++
		case view.configured && !view.enabled:
			disabled++
			down++
		default:
			down++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "MCP servers: %d connected, %d lazy, %d not connected", connected, lazyIdle, down)
	if disabled > 0 {
		fmt.Fprintf(&b, " (%d disabled)", disabled)
	}
	for i, view := range views {
		if i >= mcpServerListLimit {
			fmt.Fprintf(&b, "\n- … and %d more", len(views)-i)
			break
		}
		b.WriteString("\n- ")
		b.WriteString(view.name)
		b.WriteString(": ")
		b.WriteString(view.stateLabel())
		switch {
		case len(view.live) > 0:
			fmt.Fprintf(&b, " — %s", mcpToolCount(len(view.live)))
		case len(view.cached) > 0:
			fmt.Fprintf(&b, " — %s cached", mcpToolCount(len(view.cached)))
		}
	}
	b.WriteString("\nSend /mcp <server> for one server's tools.")
	return b.String()
}

// mcpServerDetail renders /mcp <server>.
func mcpServerDetail(views []mcpServerView, query string) string {
	var view *mcpServerView
	for i := range views {
		if strings.EqualFold(views[i].name, query) {
			view = &views[i]
			break
		}
	}
	if view == nil {
		names := make([]string, 0, len(views))
		for _, candidate := range views {
			names = append(names, candidate.name)
		}
		if len(names) == 0 {
			return "No MCP servers are configured."
		}
		return fmt.Sprintf("Unknown MCP server %s. Known servers: %s.", query, strings.Join(names, ", "))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "MCP server %s: %s", view.name, view.stateLabel())
	tools := view.live
	cached := false
	if len(tools) == 0 && len(view.cached) > 0 {
		tools = view.cached
		cached = true
	}
	if len(tools) > 0 {
		b.WriteString(" — ")
		b.WriteString(mcpToolCount(len(tools)))
		if cached {
			b.WriteString(" (cached schema)")
		}
	}
	for i, info := range tools {
		if i >= mcpToolListLimit {
			fmt.Fprintf(&b, "\n- … and %d more", len(tools)-i)
			break
		}
		b.WriteString("\n- ")
		b.WriteString(info.Name)
		if info.ReadOnly {
			b.WriteString(" (read-only)")
		}
		if desc := mcpShortDescription(info.Description); desc != "" {
			b.WriteString(": ")
			b.WriteString(desc)
		}
	}
	if len(tools) == 0 {
		switch {
		case view.connected:
			b.WriteString("\nThe server exposes no tools.")
		case view.lazy:
			b.WriteString("\nIt connects when one of its tools is first used.")
		case view.configured && !view.enabled:
			b.WriteString("\nIt is disabled in config.")
		default:
			b.WriteString("\nIt is not connected.")
		}
	}
	return b.String()
}

// mcpToolCount renders a tool count with correct pluralization.
func mcpToolCount(n int) string {
	if n == 1 {
		return "1 tool"
	}
	return fmt.Sprintf("%d tools", n)
}

// mcpShortDescription reduces a tool description to one short line.
func mcpShortDescription(desc string) string {
	desc = strings.TrimSpace(desc)
	if desc == "" {
		return ""
	}
	if i := strings.IndexByte(desc, '\n'); i >= 0 {
		desc = strings.TrimSpace(desc[:i])
	}
	runes := []rune(desc)
	if len(runes) > mcpDescriptionRunes {
		return string(runes[:mcpDescriptionRunes]) + "…"
	}
	return desc
}
