package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// EventType discriminates Event payloads.
type EventType string

const (
	// EventTextDelta carries a fragment of assistant text.
	EventTextDelta EventType = "text_delta"
	// EventThinkingDelta carries a fragment of assistant reasoning.
	EventThinkingDelta EventType = "thinking_delta"
	// EventToolStart announces that a tool call is starting.
	EventToolStart EventType = "tool_start"
	// EventToolEnd reports a finished tool call.
	EventToolEnd EventType = "tool_end"
	// EventCompressed reports a context-compression pass.
	EventCompressed EventType = "compressed"
	// EventUsage reports token accounting for one model call.
	EventUsage EventType = "usage"
	// EventNotice is an informational message for the user (nudges, retries).
	EventNotice EventType = "notice"
	// EventDone marks the end of a turn and carries the final text.
	EventDone EventType = "done"
	// EventError reports a failure.
	EventError EventType = "error"
)

// Event is one streaming update from a session turn.
type Event struct {
	Type         EventType
	Text         string
	ToolCallID   string
	ToolName     string
	ToolArgs     string
	ToolOutput   string
	ToolErr      error
	ToolDuration time.Duration
	Usage        *llm.Usage
	// PromptTokens is the effective prompt size the provider reported for
	// this call (input plus cache reads/writes where the provider bills them
	// separately). It is the current context size, not a session total.
	PromptTokens int
	Err          error
}

// EventSink receives streaming events. It must be safe for the caller's use;
// the loop invokes it synchronously from the calling goroutine.
type EventSink func(Event)

// emit delivers ev to sink when sink is non-nil.
func emit(sink EventSink, ev Event) {
	if sink != nil {
		sink(ev)
	}
}

// TurnResult reports what one RunTurn did.
type TurnResult struct {
	// FinalText is the last assistant message's text.
	FinalText string
	// Thinking is the concatenated reasoning across iterations.
	Thinking string
	// ToolCallsExecuted counts tool invocations.
	ToolCallsExecuted int
	// Iterations counts model calls.
	Iterations int
	// Usage is the summed token usage across iterations.
	Usage llm.Usage
	// Compressed reports whether compression ran during the turn.
	Compressed bool
	// Truncated reports that the turn exhausted its iteration budget and
	// FinalText is the model's partial wrap-up rather than a normal answer.
	Truncated bool
}

// SessionStats summarizes a session for status displays.
type SessionStats struct {
	SessionID       string  `json:"session_id"`
	Source          string  `json:"source"`
	Provider        string  `json:"provider"`
	Model           string  `json:"model"`
	ActiveMessages  int     `json:"active_messages"`
	InputTokens     int     `json:"input_tokens"`
	OutputTokens    int     `json:"output_tokens"`
	CacheReadTokens int     `json:"cache_read_tokens"`
	CacheHitRate    float64 `json:"cache_hit_rate"`
	// PromptTokens is the provider-reported prompt size of the most recent
	// model call: the live context occupancy.
	PromptTokens int `json:"prompt_tokens"`
}

// ---------------------------------------------------------------------------
// standard registry
// ---------------------------------------------------------------------------

// StandardRegistryOpts selects which standard tools a runner exposes.
type StandardRegistryOpts struct {
	// WorkDir roots the filesystem and terminal tools.
	WorkDir string
	// Guard gates terminal commands. A nil guard uses deny-dangerous mode.
	Guard *tools.CommandGuard
	// ProcessManager, when non-nil, enables process_manage for background jobs.
	ProcessManager *tools.ProcessManager
	// Memory, SkillsLoader and SkillsManager enable the learning tools.
	Memory        *memory.Store
	SkillsLoader  *skills.Loader
	SkillsManager *skills.Manager
	// Store and ExcludeSessionID enable session_search. When Store is nil the
	// tool is omitted.
	Store            *store.Store
	ExcludeSessionID func() string
	// SessionSearcher, when non-nil, upgrades session_search to hybrid
	// (full-text plus semantic recall). Warn receives its non-fatal problems.
	SessionSearcher tools.SessionSearcher
	Warn            func(string)
	// EnableWeb adds web_search and web_extract (network access).
	EnableWeb bool
	// DenyNetwork applies the security.network=off policy to the guard:
	// network-reaching commands are classified as dangerous.
	DenyNetwork bool
	// WebSearchBackend selects the web_search backend ("auto", "tavily",
	// "brave", "duckduckgo"). Empty means "auto".
	WebSearchBackend string
	// WebMaxExtractChars overrides the default/max character limit for web_extract when > 0.
	WebMaxExtractChars int
	// EnableRunGo adds the run_go script tool when a Go toolchain is present.
	EnableRunGo bool
	// ScriptBridgeNetwork exposes web_search/web_extract to run_go scripts
	// through the generated agentBridge stub (tools.script_bridge.network).
	// read_file/search_files are always bridgeable in local mode; a nil or
	// sandbox backend disables the bridge entirely.
	ScriptBridgeNetwork bool
	// Backend, when non-nil, routes terminal (and run_go backend) execution
	// through a sandbox such as Docker.
	Backend tools.ExecBackend
	// Env supplies the runtime environment (process env plus the home's .env)
	// to tools that spawn child processes or read credential variables. Nil
	// means the bare process environment.
	Env tools.EnvResolver
	// AllowUnconfinedFileTools keeps the host file tools registered when the
	// backend does not see the host workspace (SSH). It is an explicit
	// informed opt-in: the tools stay confined to the local workDir but they
	// operate on the local host, not the remote. run_go stays unavailable
	// regardless (its bridge is local-only).
	AllowUnconfinedFileTools bool
	// MemoryWriter, when non-nil, backs the memory tool instead of Memory
	// (e.g. a staged writer under memory.write_approval).
	MemoryWriter tools.MemoryStore
	// OnSkillUse, when non-nil, receives the name of every skill loaded through
	// skill_view so callers can record curator usage metadata.
	OnSkillUse func(name string)
	// SkillProtection reports the user's pin/lock state so skill_manage can
	// refuse agent mutations of protected skills. When nil and Store is set,
	// BuildStandardRegistry derives it from Store.SkillProtection.
	SkillProtection func(ctx context.Context, name string) (pinned, locked bool, err error)
	// Extra are additional tools (MCP servers, cron management, ...).
	Extra []tools.Tool
	// Delegate, when non-nil, enables delegate_task.
	Delegate      tools.DelegateFunc
	MaxConcurrent int
	// SubagentCallDepth, when > 0, reports that this registry belongs to a
	// subagent at that depth; delegate_task is not registered.
	SubagentCallDepth int
	// AllowedTools, when non-nil, is the complete tool allow-list for this
	// registry: tools not named here are omitted (fail closed). An empty,
	// non-nil slice means no tools. nil disables allow-list filtering.
	AllowedTools []string
	// DisallowedTools removes these tool names after the allow-list filter.
	// It is how tools.disabled applies when tools.enabled is empty (AllowList
	// returns nil then, because MCP tool names are dynamic).
	DisallowedTools []string
	// FileSafety carries the protected-instruction settings for the file
	// tools. The zero value keeps the always-ask gate on.
	FileSafety tools.FileSafetyOptions
	// DisableSyntaxCheck turns off the post-write Go syntax warning for
	// write_file and patch (tools.syntax_check=false). Zero means enabled.
	DisableSyntaxCheck bool
}

// warnf reports a non-fatal registry warning. A nil Warn (the NewSessionRunner
// default registry and the gateway registry leave it nil) falls back to the
// standard logger, so a capability gate can never panic session creation.
func warnf(warn func(string), format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if warn != nil {
		warn(msg)
		return
	}
	log.Printf("go-agent: %s", msg)
}

// BuildStandardRegistry wires the core tool set plus the learning tools and any
// extras into a fresh registry. Tool order is deterministic (the registry sorts
// by name), which keeps the frozen tool-definition list stable.
func BuildStandardRegistry(opts StandardRegistryOpts) *tools.Registry {
	r := tools.NewRegistry()

	guard := opts.Guard
	if guard == nil {
		guard = tools.NewCommandGuard(tools.ApprovalDenyDangerous, nil)
	}
	if opts.DenyNetwork {
		guard.SetDenyNetwork(true)
	}
	terminal := tools.NewTerminalTool(opts.WorkDir, guard)
	terminal.SetEnv(opts.Env)
	if opts.Backend != nil {
		terminal.SetBackend(opts.Backend)
	}
	r.Register(terminal)
	// process_manage always executes directly on the host; omit it whenever a
	// sandbox backend is configured so host execution cannot bypass the sandbox.
	if opts.ProcessManager != nil && opts.Backend == nil {
		opts.ProcessManager.SetEnv(opts.Env)
		r.Register(tools.NewProcessManageTool(opts.ProcessManager))
	}
	// File tools read and write the local host directly: file I/O does not go
	// through the ExecBackend yet (audit #9). A backend that does not see the
	// host workspace (SSH) therefore omits them unless the operator explicitly
	// opted in to the local, non-confined tools.
	hostFS := tools.BackendSeesHostWorkspace(opts.Backend) || opts.AllowUnconfinedFileTools
	if hostFS {
		r.Register(tools.NewReadFileTool(opts.WorkDir))
		r.Register(tools.NewWriteFileTool(opts.WorkDir))
		r.Register(tools.NewPatchFileTool(opts.WorkDir))
		r.Register(tools.NewSearchFilesTool(opts.WorkDir))
	} else {
		warnf(opts.Warn, "file tools (read_file, write_file, patch, search_files) are disabled: the execution backend does not see the local workspace and file I/O does not run through it yet (audit #9); set sandbox.ssh.allow_unconfined_file_tools to keep the LOCAL tools, which are not the remote files and not a confinement boundary")
	}
	// The file tools share the session guard: credential paths are refused,
	// and instruction-file writes require human approval in every mode. With
	// a sandbox backend configured they are also confined to the mount root:
	// the backend only mounts workDir, so anything else would be host-side
	// files the container cannot see.
	for _, name := range []string{"read_file", "write_file", "patch", "search_files"} {
		if t, ok := r.Get(name); ok {
			if gated, ok := t.(interface{ SetGuard(*tools.CommandGuard) }); ok {
				gated.SetGuard(guard)
			}
			if configured, ok := t.(interface{ SetFileSafety(tools.FileSafetyOptions) }); ok {
				configured.SetFileSafety(opts.FileSafety)
			}
			if sandboxed, ok := t.(interface{ SetSandboxed(bool) }); ok {
				sandboxed.SetSandboxed(opts.Backend != nil)
			}
			if checker, ok := t.(interface{ SetSyntaxCheck(bool) }); ok {
				checker.SetSyntaxCheck(!opts.DisableSyntaxCheck)
			}
		}
	}
	var runGo *tools.RunGoTool
	// run_go stages the generated script on the local disk and, when a bridge
	// is enabled, talks to a loopback listener: neither works on a backend that
	// does not see the host workspace (SSH). The AllowUnconfinedFileTools
	// override deliberately does not apply.
	if opts.EnableRunGo && tools.HasGoToolchain() && tools.BackendSeesHostWorkspace(opts.Backend) {
		runGo = tools.NewRunGoTool(opts.WorkDir, guard)
		runGo.SetEnv(opts.Env)
		if opts.Backend != nil {
			runGo.SetBackend(opts.Backend)
		}
		r.Register(runGo)
	}

	if opts.EnableWeb {
		search := tools.NewWebSearchTool()
		search.Env = opts.Env
		if backend := strings.TrimSpace(opts.WebSearchBackend); backend != "" {
			search.Backend = backend
		}
		r.Register(search)
		extract := tools.NewWebExtractTool()
		extract.DefaultMaxChars = opts.WebMaxExtractChars
		r.Register(extract)
	}
	var memBackend tools.MemoryStore
	if opts.MemoryWriter != nil {
		memBackend = opts.MemoryWriter
	} else if opts.Memory != nil {
		memBackend = opts.Memory
	}
	if memBackend != nil {
		r.Register(tools.NewMemoryTool(memBackend))
	}
	if opts.SkillsLoader != nil {
		r.Register(tools.NewSkillsListTool(opts.SkillsLoader))
		view := tools.NewSkillViewTool(opts.SkillsLoader)
		view.OnUse = opts.OnSkillUse
		r.Register(view)
	}
	if opts.SkillsManager != nil {
		manage := tools.NewSkillManageTool(opts.SkillsManager)
		manage.Protection = opts.SkillProtection
		if manage.Protection == nil && opts.Store != nil {
			st := opts.Store
			manage.Protection = func(ctx context.Context, name string) (bool, bool, error) {
				return st.SkillProtection(ctx, name)
			}
		}
		r.Register(manage)
	}
	if opts.Store != nil {
		searchTool := tools.NewSessionSearchTool(opts.Store, opts.ExcludeSessionID)
		if opts.SessionSearcher != nil {
			searchTool.SetSearcher(opts.SessionSearcher, opts.Warn)
		}
		r.Register(searchTool)
	}
	for _, t := range opts.Extra {
		r.Register(t)
	}
	if opts.Delegate != nil && opts.SubagentCallDepth == 0 {
		r.Register(tools.NewDelegateTool(opts.Delegate, opts.MaxConcurrent))
	}
	if opts.AllowedTools != nil {
		allowed := make(map[string]bool, len(opts.AllowedTools))
		for _, name := range opts.AllowedTools {
			allowed[name] = true
		}
		for _, name := range r.Names() {
			if !allowed[name] {
				r.Unregister(name)
			}
		}
	}
	if len(opts.DisallowedTools) > 0 {
		disallowed := make(map[string]bool, len(opts.DisallowedTools))
		for _, name := range opts.DisallowedTools {
			disallowed[name] = true
		}
		for _, name := range r.Names() {
			if disallowed[name] {
				r.Unregister(name)
			}
		}
	}
	if runGo != nil {
		// The bridge allow-list is the intersection of the session's surviving
		// registry (including any tools.enabled/disabled or webhook/cron tool
		// filter above) and the fixed read-only surface. SetScriptBridge
		// re-verifies IsReadOnly and drops everything outside
		// read_file/search_files plus the web pair when the operator opted in.
		candidates := make([]tools.Tool, 0, 4)
		for _, name := range []string{"read_file", "search_files", "web_search", "web_extract"} {
			if candidate, ok := r.Get(name); ok {
				candidates = append(candidates, candidate)
			}
		}
		runGo.SetScriptBridge(candidates, opts.ScriptBridgeNetwork && !opts.DenyNetwork)
	}
	return r
}

// sortedToolDefs snapshots a registry's tools as provider tool definitions in
// deterministic name order. This slice is frozen for a session's lifetime.
func sortedToolDefs(r *tools.Registry) []llm.ToolDef {
	if r == nil {
		return nil
	}
	list := r.List()
	defs := make([]llm.ToolDef, 0, len(list))
	for _, t := range list {
		defs = append(defs, llm.ToolDef{
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  t.ParametersSchema(),
		})
	}
	sort.SliceStable(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })
	return defs
}

// marshalToolCalls renders tool calls for the tool_calls_json column. It
// returns "" when there are none.
func marshalToolCalls(calls []llm.ToolCall) (string, error) {
	if len(calls) == 0 {
		return "", nil
	}
	data, err := json.Marshal(calls)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// canonicalToolArgs renders args for display: whitespace is compacted but the
// payload keeps its original key order and UTF-8 (no HTML-escaping round trip,
// no byte truncation; display width is the renderer's job). Invalid JSON is
// returned trimmed and unchanged so partial calls stay inspectable.
func canonicalToolArgs(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if !json.Valid([]byte(trimmed)) {
		return trimmed
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(trimmed)); err != nil {
		return trimmed
	}
	return buf.String()
}
