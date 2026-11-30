package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"go-agent/internal/store"
)

// DefaultSessionSearchLimit is the default number of session_search hits.
const DefaultSessionSearchLimit = 8

// MaxSessionSearchLimit caps session_search results.
const MaxSessionSearchLimit = 25

// SessionSearchTool searches conversation history across every session,
// including messages hidden by context compression.
type SessionSearchTool struct {
	st               *store.Store
	excludeSessionFn func() string
}

// NewSessionSearchTool creates a session_search tool. excludeSessionFn, when
// non-nil, returns the current session ID to hide from results unless the
// model explicitly asks to include it.
func NewSessionSearchTool(st *store.Store, excludeSessionFn func() string) *SessionSearchTool {
	return &SessionSearchTool{st: st, excludeSessionFn: excludeSessionFn}
}

// Name implements Tool.
func (t *SessionSearchTool) Name() string { return "session_search" }

// Description implements Tool.
func (t *SessionSearchTool) Description() string {
	return "Search past conversation history across all sessions using full-text search, " +
		"including messages that were compressed out of the active context window. " +
		"Returns grouped snippets with session title, id, source, date and role."
}

// ParametersSchema implements Tool.
func (t *SessionSearchTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":           map[string]any{"type": "string", "description": "Search text (keywords or a phrase)."},
			"limit":           map[string]any{"type": "integer", "description": "Maximum hits (default 8, max 25)."},
			"include_current": map[string]any{"type": "boolean", "description": "Include hits from the current session. Default false."},
		},
		"required":             []string{"query"},
		"additionalProperties": false,
	}
}

// IsReadOnly implements ReadOnlyTool.
func (t *SessionSearchTool) IsReadOnly() bool { return true }

type sessionSearchArgs struct {
	Query          string `json:"query"`
	Limit          int    `json:"limit"`
	IncludeCurrent bool   `json:"include_current"`
}

// Execute implements Tool.
func (t *SessionSearchTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args sessionSearchArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("session_search: invalid arguments: %w", err)
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", errors.New("session_search: query is required")
	}
	if t.st == nil {
		return "", errors.New("session_search: store is not configured")
	}

	limit := args.Limit
	if limit <= 0 {
		limit = DefaultSessionSearchLimit
	}
	if limit > MaxSessionSearchLimit {
		limit = MaxSessionSearchLimit
	}

	exclude := ""
	if !args.IncludeCurrent && t.excludeSessionFn != nil {
		exclude = strings.TrimSpace(t.excludeSessionFn())
	}

	hits, err := t.st.SearchMessages(ctx, query, exclude, limit)
	if err != nil {
		return "", fmt.Errorf("session_search: %w", err)
	}
	if len(hits) == 0 {
		return fmt.Sprintf("No matches for %q.", query), nil
	}

	// Group hits by session while preserving first-seen (relevance) order.
	type group struct {
		first store.SearchHit
		hits  []store.SearchHit
	}
	order := make([]string, 0, len(hits))
	groups := make(map[string]*group, len(hits))
	for _, h := range hits {
		g, ok := groups[h.SessionID]
		if !ok {
			g = &group{first: h}
			groups[h.SessionID] = g
			order = append(order, h.SessionID)
		}
		g.hits = append(g.hits, h)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Found %d match(es) for %q.\n", len(hits), query)
	for _, id := range order {
		g := groups[id]
		title := strings.TrimSpace(g.first.SessionTitle)
		if title == "" {
			title = "(untitled)"
		}
		b.WriteString("\n## ")
		b.WriteString(title)
		fmt.Fprintf(&b, " (id: %s", id)
		if g.first.Source != "" {
			fmt.Fprintf(&b, ", source: %s", g.first.Source)
		}
		fmt.Fprintf(&b, ", date: %s)\n", g.first.CreatedAt.UTC().Format("2006-01-02"))
		for _, h := range g.hits {
			role := h.Role
			if role == "" {
				role = "unknown"
			}
			snippet := strings.Join(strings.Fields(h.Snippet), " ")
			fmt.Fprintf(&b, "- [%s] %s\n", role, snippet)
		}
	}
	return b.String(), nil
}
