// Package tools provides the core tool abstractions for go-agent.
package tools

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
)

// Tool is the fundamental capability an agent can invoke.
type Tool interface {
	// Name is the stable identifier used by the model and registry.
	Name() string
	// Description tells the model what the tool does.
	Description() string
	// ParametersSchema returns a JSON Schema object (map) describing the args.
	ParametersSchema() map[string]any
	// Execute runs the tool and returns a textual result.
	Execute(ctx context.Context, args json.RawMessage) (string, error)
}

// ReadOnlyTool is an optional marker interface for tools that never mutate
// their environment. It is used e.g. to allow read-only subagents.
type ReadOnlyTool interface {
	IsReadOnly() bool
}

// IsReadOnly reports whether t declares itself read-only.
func IsReadOnly(t Tool) bool {
	if ro, ok := t.(ReadOnlyTool); ok {
		return ro.IsReadOnly()
	}
	return false
}

// Registry holds a set of tools keyed by name. It is safe for concurrent use.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

// NewRegistry creates an empty registry.
func NewRegistry() *Registry {
	return &Registry{tools: make(map[string]Tool)}
}

// Register adds or replaces a tool.
func (r *Registry) Register(t Tool) {
	if t == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Name()] = t
}

// Unregister removes a tool by name. It is a no-op if absent.
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, name)
}

// Get returns the tool with the given name.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// List returns all tools sorted deterministically by name. Sorting keeps
// prompt/tool-definition ordering stable, which is important for prompt
// caching.
func (r *Registry) List() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Tool, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// Names returns all registered tool names, sorted.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.tools))
	for name := range r.tools {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// CloneFiltered returns a new registry containing a copy of all tools except
// those whose names appear in exclude. It is used to give subagents a
// restricted tool set without mutating the parent registry.
func (r *Registry) CloneFiltered(exclude ...string) *Registry {
	skip := make(map[string]struct{}, len(exclude))
	for _, e := range exclude {
		skip[e] = struct{}{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	clone := NewRegistry()
	for name, t := range r.tools {
		if _, excluded := skip[name]; excluded {
			continue
		}
		clone.tools[name] = t
	}
	return clone
}

// CloneAllowed returns a new registry containing only the named tools. An
// empty allow list returns an empty registry (callers treat an unset list as
// "everything", not this). It is used to give subagents the operator's
// configured tool subset without mutating the parent registry.
func (r *Registry) CloneAllowed(names ...string) *Registry {
	allow := make(map[string]struct{}, len(names))
	for _, n := range names {
		allow[strings.TrimSpace(n)] = struct{}{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	clone := NewRegistry()
	for name, t := range r.tools {
		if _, ok := allow[name]; ok {
			clone.tools[name] = t
		}
	}
	return clone
}

// WorkDirAware is implemented by tools that can be re-rooted at another
// workspace. Delegated children running in an isolated Git worktree use this to
// point read/write/patch/search/terminal/run_go at the worktree.
type WorkDirAware interface {
	WithWorkDir(dir string) Tool
}

// ConfinedWorkDirAware is implemented by path-taking tools that can be both
// re-rooted and confined to their root, so an isolated child cannot read or
// write through absolute paths or ".." escapes.
type ConfinedWorkDirAware interface {
	WithConfinedWorkDir(dir string) Tool
}

// CloneWithWorkDir clones the registry, re-rooting every WorkDirAware tool at
// workDir. Tools that are not work-dir bound are shared.
func (r *Registry) CloneWithWorkDir(workDir string) *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	clone := NewRegistry()
	for name, t := range r.tools {
		if aware, ok := t.(WorkDirAware); ok {
			clone.tools[name] = aware.WithWorkDir(workDir)
			continue
		}
		clone.tools[name] = t
	}
	return clone
}

// CloneConfinedWithWorkDir clones the registry like CloneWithWorkDir, but
// path-taking tools are additionally confined to workDir: absolute paths and
// anything that resolves outside the root are rejected. It is used for
// worktree-isolated subagents, whose writes must never leak into the parent
// repository or the host filesystem.
func (r *Registry) CloneConfinedWithWorkDir(workDir string) *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	clone := NewRegistry()
	for name, t := range r.tools {
		if aware, ok := t.(ConfinedWorkDirAware); ok {
			clone.tools[name] = aware.WithConfinedWorkDir(workDir)
			continue
		}
		if aware, ok := t.(WorkDirAware); ok {
			clone.tools[name] = aware.WithWorkDir(workDir)
			continue
		}
		clone.tools[name] = t
	}
	return clone
}

// Len returns the number of registered tools.
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.tools)
}
