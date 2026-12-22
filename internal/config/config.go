package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Miku0139oao/go-agent/internal/hooks"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/sandboxflags"
)

// Defaults applied by DefaultConfig and by Load when a field is unset.
const (
	DefaultProvider          = "openai"
	DefaultModel             = "gpt-4o"
	DefaultContextWindow     = 128000
	DefaultMaxTokens         = 8192
	DefaultCompressThreshold = 0.65
	DefaultApprovalMode      = "ask"
	// DefaultMaxIterations bounds one turn's ReAct iterations. It is deliberately
	// generous, matching interactive coding agents (Claude Code et al.) where a
	// single request routinely runs dozens of tool calls: stalling is detected
	// separately (see agent.defaultStallRepeats and the tool-loop guardrails),
	// so a low cap only truncates legitimate multi-file work mid-way and forces
	// the model to stop and ask to continue. The cap is a runaway backstop, not
	// a work budget.
	DefaultMaxIterations = 300
	// DefaultIdleTimeoutSeconds aborts a model stream that produces no events
	// for this long.
	DefaultIdleTimeoutSeconds = 120
	// DefaultProtectLastN is how many trailing messages compression keeps
	// verbatim.
	DefaultProtectLastN          = 12
	DefaultMemoryCharLimit       = 2200
	DefaultUserCharLimit         = 1375
	DefaultNudgeTurns            = 10
	DefaultMaxConcurrentSubagent = 3
	DefaultMaxSubagentDepth      = 1
	DefaultSubagentMaxIterations = 80
	DefaultSearchProvider        = "auto"
	DefaultMaxExtractChars       = 16000
	// DefaultCronRawOutputLimit caps the output of a raw-delivered cron run
	// (cron.raw_output_limit), in runes.
	DefaultCronRawOutputLimit    = 20000
	DefaultDiscordTokenEnv       = "DISCORD_BOT_TOKEN"
	DefaultRetryMaxRetries       = 3
	DefaultRetryInitialBackoffMs = 500
	DefaultRetryMaxBackoffMs     = 15000
	// DefaultSTTBaseURL points at the OpenAI transcription endpoint; Groq is
	// https://api.groq.com/openai/v1 (model whisper-large-v3).
	DefaultSTTBaseURL   = "https://api.openai.com/v1"
	DefaultSTTAPIKeyEnv = "OPENAI_API_KEY"
	DefaultSTTModel     = "whisper-1"
	// DefaultServerListen binds the optional dashboard to loopback only.
	DefaultServerListen = "127.0.0.1:8069"
	// Embedding defaults: an OpenAI-compatible /embeddings endpoint, batched
	// conservatively, fused with full-text results over a bounded vector scan.
	DefaultEmbeddingsBaseURL   = "https://api.openai.com/v1"
	DefaultEmbeddingsAPIKeyEnv = "OPENAI_API_KEY"
	DefaultEmbeddingsModel     = "text-embedding-3-small"
)

// Authentication modes for the main provider.
const (
	// AuthModeAPIKey authenticates with an API key from the environment.
	AuthModeAPIKey = "api_key"
	// AuthModeSubscription uses OAuth credentials stored by `go-agent login`
	// under <home>/auth/<provider>.json.
	AuthModeSubscription = "subscription"
)

// subscriptionAuthProviders are the subscription login providers go-agent
// understands.
var subscriptionAuthProviders = map[string]struct{}{
	"claude":      {},
	"codex":       {},
	"gemini":      {},
	"antigravity": {},
}

// Approval modes understood by the command guard:
//
//	"ask"            safe commands run immediately; dangerous commands prompt.
//	"ask-all"        every command prompts, safe or dangerous.
//	"deny-dangerous" safe commands run; dangerous commands are refused.
//	"yolo"           every command runs without prompting.
//	"plan"           read-only planning: files and side effects are refused.
const (
	ApprovalAsk           = "ask"
	ApprovalAskAll        = "ask-all"
	ApprovalYOLO          = "yolo"
	ApprovalDenyDangerous = "deny-dangerous"
	ApprovalPlan          = "plan"
)

var validApprovalModes = map[string]struct{}{
	ApprovalAsk:           {},
	ApprovalAskAll:        {},
	ApprovalYOLO:          {},
	ApprovalDenyDangerous: {},
	ApprovalPlan:          {},
}

// knownProviders are the provider names the chat backend understands. The
// primary provider is not restricted to this set (a custom gateway is fine),
// but a configured fallback provider must be one the backend can build.
var knownProviders = map[string]struct{}{
	"openai":           {},
	"anthropic":        {},
	"openrouter":       {},
	"ollama":           {},
	"lmstudio":         {},
	"custom":           {},
	"openai-responses": {},
	"codex":            {},
	"gemini":           {},
	"antigravity":      {},
}

// Config is the root of config.yaml.
type Config struct {
	// Provider selects the chat backend: "openai" or "anthropic". The
	// OpenAI-compatible aliases understood by internal/llm (openrouter,
	// ollama, lmstudio, custom) are also accepted.
	Provider string `yaml:"provider"`
	// Model is the main model identifier.
	Model string `yaml:"model"`
	// BaseURL optionally overrides the provider endpoint (OpenRouter, Ollama,
	// a local gateway, ...).
	BaseURL string `yaml:"base_url"`
	// CacheKey controls the OpenAI-compatible prompt_cache_key request field:
	// "off" (the default, also "") omits it; "auto" sends a stable
	// profile+provider+model key so the provider routes every session of the
	// same configuration to the same cache, letting a new session reuse the
	// prefix the previous one wrote. The value is never the session id.
	CacheKey string `yaml:"cache_key"`
	// CacheTTL selects Anthropic prompt-cache retention: "auto" (the default,
	// also "") keeps the provider's 5-minute ephemeral cache, "5m" is explicit,
	// "1h" requests the extended retention (write price is higher, but human
	// sessions often pause past five minutes), and "off" disables cache writes
	// for interactive requests. One-shot requests (titles, summaries, vision)
	// never write cache regardless.
	CacheTTL string `yaml:"cache_ttl"`
	// APIKeyEnv optionally names the environment variable that holds the API
	// key. When empty, ResolveAPIKey consults the provider's conventional
	// variables.
	APIKeyEnv string `yaml:"api_key_env"`
	// ContextWindow is the model context size in tokens, used to decide when
	// to compress history.
	ContextWindow int `yaml:"context_window"`
	// ContextWindowOverrides maps "provider:model", "provider/model" or a
	// bare model name to a context size in tokens. It wins over the built-in
	// known-model table and ContextWindow. Matching is case-insensitive.
	ContextWindowOverrides map[string]int `yaml:"context_window_overrides,omitempty"`
	// MaxTokens caps a single completion.
	MaxTokens int `yaml:"max_tokens"`
	// CompressThreshold triggers history compression once the estimated
	// context usage exceeds this fraction of ContextWindow (0, 1].
	CompressThreshold float64 `yaml:"compress_threshold"`
	// SummaryModel optionally overrides Model for compression summaries.
	SummaryModel string `yaml:"summary_model"`
	// ApprovalMode is one of "ask", "ask-all", "deny-dangerous", "yolo" or
	// "plan" (read-only planning).
	ApprovalMode string `yaml:"approval_mode"`
	// ReasoningEffort optionally tunes thinking/reasoning effort ("off",
	// "low", "medium", "high", "xhigh", "max"). Empty leaves the model
	// default.
	ReasoningEffort string `yaml:"reasoning_effort,omitempty"`
	// MaxIterations caps tool-calling iterations per user turn.
	MaxIterations int `yaml:"max_iterations"`
	// IdleTimeoutSeconds aborts a model stream that emits no events for this
	// long. Zero selects the default; a negative value disables the watchdog.
	IdleTimeoutSeconds int `yaml:"idle_timeout_seconds"`

	Compression CompressionConfig `yaml:"compression"`

	Memory   MemoryConfig   `yaml:"memory"`
	Skills   SkillsConfig   `yaml:"skills"`
	Subagent SubagentConfig `yaml:"subagent"`
	Web      WebConfig      `yaml:"web"`
	// Context controls optional extra context sources for the system prompt.
	Context ContextConfig `yaml:"context"`
	// Security configures the network policy (policy, not a sandbox).
	Security SecurityConfig `yaml:"security"`
	// Tools selects which tools sessions expose. The zero value means the
	// default set with all booleans' historical defaults.
	Tools ToolsConfig `yaml:"tools"`
	// Cron configures what agent-created scheduled jobs may do.
	Cron CronConfig `yaml:"cron"`
	// Sandbox configures optional container isolation for terminal commands.
	Sandbox SandboxConfig `yaml:"sandbox"`
	// MCPServers declares external MCP servers keyed by name.
	MCPServers map[string]MCPServerConfig `yaml:"mcp_servers"`
	// MCP tunes how discovered MCP tools are exposed to the model.
	MCP MCPConfig `yaml:"mcp"`
	// MCPServe configures `go-agent mcp serve`, the guest-facing MCP server a
	// website backend calls (bearer-authenticated, quota-limited).
	MCPServe MCPServeConfig `yaml:"mcp_serve"`
	// Auxiliary routes background tasks (compression summaries, session
	// titles, learning reviews) to cheaper provider/model pairs.
	Auxiliary AuxiliaryConfig `yaml:"auxiliary"`
	// Budget enforces daily/session USD spending limits.
	Budget  BudgetConfig  `yaml:"budget"`
	Gateway GatewayConfig `yaml:"gateway"`
	// STT transcribes voice/audio attachments received through gateways.
	STT STTConfig `yaml:"stt"`
	// Embeddings enables semantic recall over session history. Disabled by
	// default because message text is sent to an external endpoint.
	Embeddings EmbeddingsConfig `yaml:"embeddings"`
	// Server configures the optional read-only local dashboard (`go-agent
	// serve`).
	Server ServerConfig `yaml:"server"`
	// Webhook configures the optional inbound webhook endpoint
	// (POST /hooks/{name}) run by the gateway.
	Webhook WebhookConfig `yaml:"webhook"`
	// Auth selects how the main provider authenticates: an API key (default)
	// or a subscription OAuth login stored under <home>/auth/.
	Auth AuthConfig `yaml:"auth"`
	// Retry controls backoff for transient LLM request failures.
	Retry RetryConfig `yaml:"retry"`
	// Fallback selects an alternate provider/model when the primary fails.
	// It is disabled (and ignored) while Model is empty.
	Fallback FallbackConfig `yaml:"fallback"`
	// Credentials configures ordered API-key pools per provider kind. It is
	// ignored in subscription auth mode and inert for unknown provider kinds.
	Credentials CredentialsConfig `yaml:"credentials"`
	// FallbackProviders is the ordered fallback chain, tried after primary
	// retries are exhausted. When non-empty it wins over legacy Fallback.
	FallbackProviders []FallbackProviderConfig `yaml:"fallback_providers"`
	// Guardrails tunes the tool-loop guardrail controller (repeat/stall
	// detection and per-turn tool caps). Zero fields keep the built-in
	// defaults, so an absent section is exactly the historical behavior.
	Guardrails GuardrailsConfig `yaml:"guardrails"`
	// Retention controls automatic session and disk-artifact housekeeping.
	// Disabled by default; manual pruning is available via `sessions prune`.
	Retention RetentionConfig `yaml:"retention"`
	// Hooks run external commands or webhooks on lifecycle events: before and
	// after tool calls, cron failures and budget breaches.
	Hooks hooks.Config `yaml:"hooks"`
	// Env resolves $VAR references and credentials for this home: the parsed
	// .env file plus the process environment. It is not serialized; config.Load
	// always sets it, and a nil resolver behaves like the bare process
	// environment (tests, zero-valued Configs).
	Env *EnvResolver `yaml:"-"`
}

// CompressionConfig controls safe context compression.
type CompressionConfig struct {
	// ProtectLastN is how many trailing messages a compression pass never
	// rewrites. Tool-call/tool-result pairs are always kept together even when
	// the boundary has to slide.
	ProtectLastN int `yaml:"protect_last_n"`
	// PrepareAhead, when enabled, starts a summarization in the background once
	// the prompt reaches 88% of the compression trigger, so the eventual pass
	// can splice a ready summary instead of waiting on the summarizer. It
	// sends the same span to the same summarizer the inline pass would use and
	// is off by default.
	PrepareAhead bool `yaml:"prepare_ahead"`
}

// knownContextWindows maps lowercase model-name prefixes to their documented
// context sizes. Only confident entries live here; unknown models fall through
// to the configured default, and the agent's overflow recovery covers the rest.
var knownContextWindows = []struct {
	prefix string
	window int
}{
	{"claude-", 200_000},
	{"gpt-4.1", 1_047_576},
	{"gpt-4o", 128_000},
	{"gpt-4-turbo", 128_000},
	{"gpt-5", 400_000},
	{"o1", 200_000},
	{"o3", 200_000},
	{"o4", 200_000},
	{"deepseek", 128_000},
	{"gemini-", 1_048_576},
	{"qwen", 131_072},
	{"llama", 131_072},
}

// ContextWindowFor resolves the context window for a provider/model pair:
// explicit overrides first, then the known-model table, then the configured
// default.
func (c Config) ContextWindowFor(provider, model string) int {
	p := strings.ToLower(strings.TrimSpace(provider))
	m := strings.ToLower(strings.TrimSpace(model))
	if len(c.ContextWindowOverrides) > 0 && m != "" {
		for _, key := range []string{p + ":" + m, p + "/" + m, m} {
			if p == "" && (strings.HasPrefix(key, ":") || strings.HasPrefix(key, "/")) {
				continue
			}
			if v, ok := c.ContextWindowOverrides[key]; ok && v > 0 {
				return v
			}
		}
		for k, v := range c.ContextWindowOverrides {
			lk := strings.ToLower(strings.TrimSpace(k))
			if v <= 0 {
				continue
			}
			if (p != "" && (lk == p+":"+m || lk == p+"/"+m)) || lk == m {
				return v
			}
		}
	}
	for _, entry := range knownContextWindows {
		if m != "" && strings.HasPrefix(m, entry.prefix) {
			return entry.window
		}
	}
	if c.ContextWindow > 0 {
		return c.ContextWindow
	}
	return DefaultContextWindow
}

// ToolsConfig selects the tool surface sessions expose. The zero value is the
// default: every standard tool, subject to the pre-existing switches
// (web.enabled, security.network, subagent.max_depth, availability).
type ToolsConfig struct {
	// Enabled, when non-empty, restricts every session to exactly these tool
	// names. Unknown names are rejected by Validate (fail closed).
	Enabled []string `yaml:"enabled,omitempty"`
	// Disabled removes these tool names from whatever set would otherwise be
	// exposed. Unknown names are rejected by Validate.
	Disabled []string `yaml:"disabled,omitempty"`
	// Webhook restricts inbound webhook sessions to this tool set. nil means
	// the webhook-safe preset: web_search, web_extract, vision_analyze and
	// session_search (read-only tools; webhook payloads are untrusted).
	Webhook []string `yaml:"webhook,omitempty"`
	// Cron restricts cron-job sessions to this tool set. nil means the cron
	// preset: like standard minus cronjob_manage (see cron.allow_agent_scheduling
	// for re-enabling it).
	Cron []string `yaml:"cron,omitempty"`
	// ScriptBridge controls the read-only tool bridge available inside run_go
	// programs (agentBridge).
	ScriptBridge ScriptBridgeConfig `yaml:"script_bridge"`
	// SyntaxCheck warns when write_file or patch leaves a .go file that does
	// not parse. The check runs in-process (go/parser), never a host
	// toolchain; a warning never blocks or reverts the write. Nil (unset)
	// means enabled.
	SyntaxCheck *bool `yaml:"syntax_check,omitempty"`
}

// SyntaxCheckEnabled reports whether the post-write Go syntax check runs. The
// zero value (nil) keeps it enabled.
func (t ToolsConfig) SyntaxCheckEnabled() bool {
	return t.SyntaxCheck == nil || *t.SyntaxCheck
}

// Allows reports whether name survives the global tools.enabled/disabled
// switches. tools.disabled always wins; when tools.enabled is empty every name
// is allowed unless disabled.
func (t ToolsConfig) Allows(name string) bool {
	for _, disabled := range t.Disabled {
		if disabled == name {
			return false
		}
	}
	if len(t.Enabled) == 0 {
		return true
	}
	for _, enabled := range t.Enabled {
		if enabled == name {
			return true
		}
	}
	return false
}

// AllowList returns the global tool allow-list derived from tools.enabled and
// tools.disabled, or nil when tools.enabled is empty (not enabled-restricted).
// Gateway sessions intersect their registry with this list; mcp serve applies
// the same enabled/disabled switches through resolvedAllowedTools.
//
// A nil result does NOT mean "nothing is disabled": when tools.disabled is set
// without tools.enabled, callers must still apply Disabled (ToolsConfig.Allows
// or agent.StandardRegistryOpts.DisallowedTools). Returning an allow-list of
// every known name would be impossible here because MCP tool names are dynamic.
func (t ToolsConfig) AllowList() []string {
	if len(t.Enabled) == 0 {
		return nil
	}
	allowed := make(map[string]bool, len(t.Enabled))
	for _, name := range t.Enabled {
		allowed[name] = true
	}
	for _, name := range t.Disabled {
		delete(allowed, name)
	}
	out := make([]string, 0, len(allowed))
	for name := range allowed {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ScriptBridgeConfig controls the run_go script bridge. The bridge always
// exposes read_file and search_files to a program that references agentBridge;
// Network additionally exposes the web tools.
type ScriptBridgeConfig struct {
	// Network, when true, lets run_go scripts call web_search and web_extract
	// through agentBridge. Any script that references agentBridge then requires
	// human approval in ask mode and is refused in deny-dangerous mode: the
	// script gains a network channel the Go classifier cannot inspect. Default
	// false.
	Network bool `yaml:"network"`
}

// CronConfig configures agent-created scheduled jobs.
type CronConfig struct {
	// AgentScheduling, when true, keeps cronjob_manage in cron-job sessions so
	// a scheduled run can create further jobs. Default false: a job cannot
	// spawn more jobs behind the user's back.
	AgentScheduling bool `yaml:"allow_agent_scheduling"`
	// AllowDangerousFromAgent, when true, lets the model create jobs with
	// allow_dangerous=true (a model-facing schema field by default). It is off
	// by default: otherwise a single tool call silently schedules unattended
	// YOLO runs. Humans enable dangerous jobs by editing config, not the model.
	AllowDangerousFromAgent bool `yaml:"allow_dangerous_from_agent"`
	// DeliverRaw makes raw delivery the default for jobs that leave their own
	// deliver_raw unset: the run's output is delivered verbatim (no "Scheduled
	// job ... finished" wrapper) and failures arrive as an explicit notice.
	// Default false. `cron add --deliver-raw` overrides it per job.
	DeliverRaw bool `yaml:"deliver_raw"`
	// RawOutputLimit caps a raw-delivered run's output, in runes. Zero (or
	// absent) means DefaultCronRawOutputLimit; wrapped runs keep their
	// 4000-rune summary limit.
	RawOutputLimit int `yaml:"raw_output_limit"`
}

// BuiltinToolNames is the set of standard tool names the registry may expose.
// The list is used to validate tools.enabled/disabled/webhook/cron fail-closed.
var BuiltinToolNames = []string{
	"terminal", "run_go", "process_manage", "read_file", "write_file",
	"patch", "search_files", "web_search", "web_extract", "memory",
	"skills_list", "skill_view", "skill_manage", "session_search",
	"mcp_search", "mcp_describe", "mcp_call",
	"vision_analyze", "delegate_task", "agent_manage", "cronjob_manage",
	"send_media", "send_message", "discord_manage", "whatsapp_manage",
}

// KnownToolName reports whether name is a standard tool or an MCP tool name
// (per-server MCP tools are dynamic, so any mcp_ prefixed name is accepted).
func KnownToolName(name string) bool {
	name = strings.TrimSpace(name)
	for _, known := range BuiltinToolNames {
		if name == known {
			return true
		}
	}
	return strings.HasPrefix(name, "mcp_")
}

// webhookSafeTools is the default tool set for inbound webhook sessions. The
// payload is untrusted third-party content, so only read-only lookup tools
// are exposed; state-changing tools are omitted.
var webhookSafeTools = []string{"web_search", "web_extract", "vision_analyze", "session_search"}

// WebhookToolNames returns the resolved webhook session tool allow-list.
func (c Config) WebhookToolNames() []string {
	if len(c.Tools.Webhook) > 0 {
		return c.Tools.Webhook
	}
	return webhookSafeTools
}

// CronToolNames returns the resolved cron session tool allow-list. When
// AgentScheduling is on, cronjob_manage stays available to the job.
func (c Config) CronToolNames() []string {
	if len(c.Tools.Cron) > 0 {
		out := make([]string, len(c.Tools.Cron))
		copy(out, c.Tools.Cron)
		return out
	}
	out := make([]string, 0, len(BuiltinToolNames))
	for _, name := range BuiltinToolNames {
		if name == "cronjob_manage" && !c.Cron.AgentScheduling {
			continue
		}
		out = append(out, name)
	}
	return out
}

// MemoryConfig bounds the curated memory files.
type MemoryConfig struct {
	MemoryCharLimit  int  `yaml:"memory_char_limit"`
	UserCharLimit    int  `yaml:"user_char_limit"`
	NudgeTurns       int  `yaml:"nudge_turns"`
	BackgroundReview bool `yaml:"background_review"`
	// WriteApproval stages background-reviewer memory writes under
	// <memories>/pending/ for review instead of applying them immediately.
	WriteApproval bool `yaml:"write_approval"`
}

// SandboxConfig configures the terminal execution backend ("local", "docker"
// or "ssh").
type SandboxConfig struct {
	Backend      string   `yaml:"backend"` // "local" (default), "docker" or "ssh"
	Image        string   `yaml:"image"`
	Network      string   `yaml:"network"`
	MountWorkDir *bool    `yaml:"mount_work_dir,omitempty"`
	ReadOnlyRoot *bool    `yaml:"read_only_root,omitempty"`
	MemoryLimit  string   `yaml:"memory_limit"`
	CPULimit     string   `yaml:"cpu_limit"`
	PIDsLimit    int      `yaml:"pids_limit"`
	Shell        string   `yaml:"shell"`
	DockerBinary string   `yaml:"docker_binary"`
	ExtraArgs    []string `yaml:"extra_args,omitempty"`
	// SSH configures sandbox.backend=ssh: terminal commands run on a remote
	// host over SSH. File tools are not routed through this backend (audit
	// #9), so they are disabled under SSH unless the explicit opt-in below is
	// set.
	SSH SSHConfig `yaml:"ssh"`
}

// SSHConfig configures the SSH execution backend. Host-key verification is
// mandatory and the private key must be unencrypted; there is no password or
// agent support in this cut.
type SSHConfig struct {
	Host string `yaml:"host"`
	// Port defaults to 22.
	Port int    `yaml:"port"`
	User string `yaml:"user"`
	// KeyPath names an unencrypted private key file. On POSIX systems it must
	// not be accessible by group or others (chmod 600).
	KeyPath string `yaml:"key_path"`
	// KnownHosts lists os.PathListSeparator-separated known_hosts files. At
	// least one is required: every host key is verified against them.
	KnownHosts string `yaml:"known_hosts"`
	// WorkDir is the remote working directory; empty means the login home.
	// The terminal tool's working_dir argument stays local and is rejected
	// under SSH.
	WorkDir string `yaml:"workdir"`
	// AllowUnconfinedFileTools keeps the local-host file tools (and
	// vision_analyze) registered under SSH. They operate on THIS host, not the
	// remote host, and are not a confinement boundary for the remote; defaults
	// false, which disables them until file I/O runs through the backend
	// (audit #9).
	AllowUnconfinedFileTools bool `yaml:"allow_unconfined_file_tools"`
}

// SkillsConfig controls skill discovery.
type SkillsConfig struct {
	ExtraDirs []string `yaml:"extra_dirs"`
	Disabled  []string `yaml:"disabled"`
	// WriteApproval stages background-reviewer skill writes under
	// <skills>/.pending/ for review instead of applying them immediately.
	WriteApproval bool `yaml:"write_approval"`
	// Curate configures optional background curation triggers. Both default
	// off; the manual `go-agent skills curate` command always works.
	Curate CurateConfig `yaml:"curate"`
}

// CurateConfig configures optional background curation passes. All triggers
// default off and every pass is single-flight and deterministic.
type CurateConfig struct {
	// OnStartup runs one deterministic curation pass after a long-lived front
	// end (TUI, gateway, ACP) starts.
	OnStartup bool `yaml:"on_startup"`
	// IdleMinutes runs one pass after this many minutes without user input
	// (TUI and plain REPL only). 0 disables the idle trigger.
	IdleMinutes int `yaml:"idle_minutes"`
}

// ContextConfig controls optional extra context sources for the system prompt.
type ContextConfig struct {
	// LoadCursorRules appends the nearest .cursorrules file (read-only,
	// 16 KiB cap) after the project-instructions section. Off by default;
	// enabling it changes the system prompt only for new sessions.
	LoadCursorRules bool `yaml:"load_cursorrules"`
}

// SubagentConfig bounds delegation.
type SubagentConfig struct {
	MaxConcurrent int `yaml:"max_concurrent"`
	MaxDepth      int `yaml:"max_depth"`
	MaxIterations int `yaml:"max_iterations"`
	// AllowedTools, when non-empty, is the only tool surface delegated
	// children may use. Empty keeps the inherited session surface minus the
	// fixed exclusions (memory, cron, process, agent management, send_media).
	AllowedTools []string `yaml:"allowed_tools,omitempty"`
}

// WebConfig controls web search and extraction.
type WebConfig struct {
	// Enabled exposes web_search and web_extract. Nil means enabled; explicit
	// false keeps the agent offline-capable only through the terminal.
	Enabled *bool `yaml:"enabled,omitempty"`
	// SearchProvider selects the web_search backend: "auto" (default; Tavily
	// when TAVILY_API_KEY is set, else Brave when BRAVE_API_KEY is set, else
	// DuckDuckGo), "tavily", "brave" or "duckduckgo".
	SearchProvider  string `yaml:"search_provider"`
	MaxExtractChars int    `yaml:"max_extract_chars"`
}

// IsEnabled reports whether the web tools are exposed. The zero value (nil)
// keeps them on for backward compatibility.
func (w WebConfig) IsEnabled() bool {
	return w.Enabled == nil || *w.Enabled
}

// Network policy values understood by SecurityConfig.
const (
	// NetworkAllowed lets the agent use the network; the default.
	NetworkAllowed = "allowed"
	// NetworkOff denies the agent the network: web tools are not registered,
	// the system prompt says so, and terminal commands that reach the network
	// are treated as dangerous. It is a guardrail, not a sandbox; only the
	// Docker sandbox with sandbox.network=none provides hard isolation.
	NetworkOff = "off"
)

// SecurityConfig configures the agent's network policy.
type SecurityConfig struct {
	// Network is "allowed" (default) or "off". Empty means allowed.
	Network string `yaml:"network,omitempty"`
	// DenyCommands are command globs that are refused in every approval mode,
	// including yolo and always-approve; they run before any mode logic, and
	// an "allow always" decision cannot lift them. Each pattern matches the
	// whole command after whitespace normalization, case-insensitively, with
	// * (any run) and ? (one character). A match means "never run this".
	DenyCommands []string `yaml:"deny_commands,omitempty"`
	// AllowCommands are command globs that run without approval: in "ask"
	// mode a match skips the prompt even when the command is classified
	// dangerous, and in "deny-dangerous" a match runs instead of being
	// refused. Matching is identical to deny_commands (whole command,
	// whitespace-normalized, case-insensitive, * and ?). An entry can never
	// lift the hardline floor, security.network=off, security.deny_commands
	// or plan mode, and ask-all still asks about every command. Every grant
	// is logged with the matched pattern; "*" is equivalent to yolo. Sign
	// exact Go sources for run_go with security.allow_go_code.
	AllowCommands []string `yaml:"allow_commands,omitempty"`
	// AllowGoCode are exact run_go source digests ("sha256:<64 hex>", as
	// printed by `go-agent security allow-code <file.go>`) that run without
	// approval in ask and deny-dangerous modes. No globs: the digest pins the
	// exact source (CRLF normalized to LF, outer whitespace trimmed). ask-all
	// still asks, plan mode still refuses, and security.network=off still
	// withholds the script bridge's web tools.
	AllowGoCode []string `yaml:"allow_go_code,omitempty"`
	// AllowGoRisks pre-approves run_go risk categories (see
	// ValidGoRiskCategories) for agent-written sources that the classifier
	// marks dangerous. Every category present in the source must be listed,
	// so a script that writes and deletes still needs file-delete approval.
	// The network category is never honored while security.network=off.
	// file-write has no path confinement: an approved script can write
	// anywhere the agent's user can, including configuration files.
	AllowGoRisks []string `yaml:"allow_go_risks,omitempty"`
	// ProtectedInstructionFiles gates agent writes to files that steer future
	// turns (AGENTS.md, CLAUDE.md, .go-agent.md, SOUL.md, .cursorrules): when
	// not disabled, the write always requires human approval, even in yolo
	// mode, and is refused when no approval channel exists. nil means enabled
	// (the default).
	ProtectedInstructionFiles *bool `yaml:"protected_instruction_files,omitempty"`
	// ProtectedInstructionExtraPatterns are extra basename globs (* and ?) to
	// treat as instruction files (case-insensitive), e.g. "REVIEW.md".
	ProtectedInstructionExtraPatterns []string `yaml:"protected_instruction_extra_patterns,omitempty"`
}

// ProtectInstructionFiles reports whether instruction-file writes require
// approval. The zero value (nil) means enabled.
func (c SecurityConfig) ProtectInstructionFilesEnabled() bool {
	return c.ProtectedInstructionFiles == nil || *c.ProtectedInstructionFiles
}

// NetworkOff reports whether the session must treat the network as denied.
func (s SecurityConfig) NetworkOff() bool {
	return strings.EqualFold(strings.TrimSpace(s.Network), NetworkOff)
}

// SecurityAllowlistSummary describes the configured approval allowlist in one
// line, or "" when every list is empty. Entry points log it once at startup
// so an armed allowlist is never silent.
func (c *Config) SecurityAllowlistSummary() string {
	if c == nil {
		return ""
	}
	counts := make([]string, 0, 3)
	if n := len(c.Security.AllowCommands); n > 0 {
		counts = append(counts, fmt.Sprintf("%d command pattern(s)", n))
	}
	if n := len(c.Security.AllowGoCode); n > 0 {
		counts = append(counts, fmt.Sprintf("%d signed Go source hash(es)", n))
	}
	if n := len(c.Security.AllowGoRisks); n > 0 {
		counts = append(counts, fmt.Sprintf("%d Go risk category(ies): %s", n, strings.Join(c.Security.AllowGoRisks, ", ")))
	}
	if len(counts) == 0 {
		return ""
	}
	return "approval allowlist active: " + strings.Join(counts, "; ") +
		"; matching actions run without approval (security.allow_commands / security.allow_go_code / security.allow_go_risks)"
}

// RetryConfig controls retry/backoff for LLM requests.
//
// MaxRetries is the number of retries after the initial attempt; zero
// disables retries entirely. InitialBackoffMs is the first delay before a
// retry and MaxBackoffMs caps the exponential growth.
type RetryConfig struct {
	MaxRetries       int `yaml:"max_retries"`
	InitialBackoffMs int `yaml:"initial_backoff_ms"`
	MaxBackoffMs     int `yaml:"max_backoff_ms"`
}

// FallbackConfig names an alternate provider/model used when the primary
// provider fails after its retries. An empty Model disables the fallback.
type FallbackConfig struct {
	Provider  string `yaml:"provider,omitempty"`
	Model     string `yaml:"model,omitempty"`
	BaseURL   string `yaml:"base_url,omitempty"`
	APIKeyEnv string `yaml:"api_key_env,omitempty"`
}

// Enabled reports whether a fallback model was configured. Without a model
// the fallback is inert no matter which other fields are set.
func (f FallbackConfig) Enabled() bool {
	return strings.TrimSpace(f.Model) != ""
}

// ResolveAPIKey returns the API key for the fallback provider.
//
// An explicit APIKeyEnv wins when it names a non-empty environment variable.
// Otherwise the fallback provider's conventional variables are consulted,
// where an empty fallback Provider means defaultProvider — normally the
// primary provider, whose key is already in the environment. env carries the
// home's .env resolver (nil means process environment only).
func (f FallbackConfig) ResolveAPIKey(env *EnvResolver, defaultProvider string) string {
	provider := strings.TrimSpace(f.Provider)
	if provider == "" {
		provider = strings.TrimSpace(defaultProvider)
	}
	return resolveAPIKeyFromEnv(env, f.APIKeyEnv, provider)
}

// CredentialConfig is one API key slot in a provider's ordered pool. Only the
// name of an environment variable is accepted; inline secrets belong in .env.
type CredentialConfig struct {
	Env string `yaml:"env"`
	// BaseURL optionally gives this key its own endpoint.
	BaseURL string `yaml:"base_url,omitempty"`
}

// CredentialsConfig configures per-provider ordered API-key pools. Pools are
// ignored in subscription auth mode, where one OAuth credential serves every
// request.
type CredentialsConfig struct {
	// AuthCooldownSeconds rests a key after a 401/403; zero means 600.
	AuthCooldownSeconds int `yaml:"auth_cooldown_seconds"`
	// RateLimitCooldownSeconds rests a key after a 429 (a larger Retry-After
	// wins); zero means 60.
	RateLimitCooldownSeconds int                           `yaml:"rate_limit_cooldown_seconds"`
	Providers                map[string][]CredentialConfig `yaml:"providers,omitempty"`
}

// FallbackProviderConfig is one entry of the ordered fallback chain. Model is
// required; Reasons restricts which failures route to this provider (empty
// means the default transient set; "auth" must be listed explicitly).
type FallbackProviderConfig struct {
	Provider  string   `yaml:"provider"`
	Model     string   `yaml:"model"`
	BaseURL   string   `yaml:"base_url,omitempty"`
	APIKeyEnv string   `yaml:"api_key_env,omitempty"`
	Reasons   []string `yaml:"reasons,omitempty"`
}

// GuardrailsConfig tunes the tool-loop guardrail controller. Every zero field
// keeps the built-in default (the historical constants), so omitting the
// section reproduces the previous behavior exactly.
type GuardrailsConfig struct {
	// ExactWarn/ExactBlock bound identical calls that keep failing the same
	// way; the warn threshold injects guidance, the block threshold skips the
	// call with an explanatory tool result.
	ExactWarn  int `yaml:"exact_warn"`
	ExactBlock int `yaml:"exact_block"`
	// SameToolWarn/SameToolHalt bound consecutive failures of one tool; the
	// halt threshold aborts the turn.
	SameToolWarn int `yaml:"same_tool_warn"`
	SameToolHalt int `yaml:"same_tool_halt"`
	// NoProgressWarn/NoProgressBlock bound idempotent read-only calls that
	// keep returning the same unchanged result.
	NoProgressWarn  int `yaml:"no_progress_warn"`
	NoProgressBlock int `yaml:"no_progress_block"`
	// MaxWebSearchPerTurn and MaxDelegateTaskPerTurn cap executed calls of
	// that tool per user turn; zero means the default of 50.
	MaxWebSearchPerTurn    int `yaml:"max_web_search_per_turn"`
	MaxDelegateTaskPerTurn int `yaml:"max_delegate_task_per_turn"`
}

// validate rejects negative guardrail values and inverted warn/block pairs.
// Zero means "use the built-in default" and is always accepted.
func (g GuardrailsConfig) validate() error {
	for _, field := range []struct {
		key   string
		value int
	}{
		{"guardrails.exact_warn", g.ExactWarn},
		{"guardrails.exact_block", g.ExactBlock},
		{"guardrails.same_tool_warn", g.SameToolWarn},
		{"guardrails.same_tool_halt", g.SameToolHalt},
		{"guardrails.no_progress_warn", g.NoProgressWarn},
		{"guardrails.no_progress_block", g.NoProgressBlock},
		{"guardrails.max_web_search_per_turn", g.MaxWebSearchPerTurn},
		{"guardrails.max_delegate_task_per_turn", g.MaxDelegateTaskPerTurn},
	} {
		if field.value < 0 {
			return fmt.Errorf("config: %s must not be negative, got %d", field.key, field.value)
		}
	}
	for _, pair := range []struct {
		warnKey, blockKey string
		warn, block       int
	}{
		{"guardrails.exact_warn", "guardrails.exact_block", g.ExactWarn, g.ExactBlock},
		{"guardrails.same_tool_warn", "guardrails.same_tool_halt", g.SameToolWarn, g.SameToolHalt},
		{"guardrails.no_progress_warn", "guardrails.no_progress_block", g.NoProgressWarn, g.NoProgressBlock},
	} {
		if pair.warn > 0 && pair.block > 0 && pair.block < pair.warn {
			return fmt.Errorf("config: %s (%d) must not be smaller than %s (%d)",
				pair.blockKey, pair.block, pair.warnKey, pair.warn)
		}
	}
	return nil
}

// RetentionConfig controls automatic session/file retention. It is disabled by
// default: the gateway housekeeping sweep only runs when Enabled is true, and a
// manual `go-agent sessions prune` always asks for confirmation. Zero values
// mean "use the built-in default"; negative day counts disable that sweep.
type RetentionConfig struct {
	// Enabled turns on the gateway housekeeping sweep.
	Enabled bool `yaml:"enabled"`
	// IntervalHours is the sweep cadence in hours; zero means 24.
	IntervalHours int `yaml:"interval_hours"`
	// ArchiveAfterDays archives sessions idle for that many days; zero means
	// 30, negative disables archiving.
	ArchiveAfterDays int `yaml:"archive_after_days"`
	// PruneAfterDays deletes sessions idle for that many days; zero means 90,
	// negative disables automatic deletion entirely.
	PruneAfterDays int `yaml:"prune_after_days"`
	// MaxSessions caps the number of sessions; sessions beyond the newest N
	// that are already archived are pruned. Zero means no cap.
	MaxSessions int `yaml:"max_sessions"`
	// CheckpointDays deletes rollback snapshots older than that many days;
	// zero means 7, negative disables.
	CheckpointDays int `yaml:"checkpoint_days"`
	// SpillDays deletes spilled tool-output logs older than that many days;
	// zero means 7, negative disables.
	SpillDays int `yaml:"spill_days"`
	// CronRunDays deletes cron run history older than that many days; zero
	// means 30, negative disables.
	CronRunDays int `yaml:"cron_run_days"`
	// Vacuum is "auto", "always" or "never"; empty means "auto".
	Vacuum string `yaml:"vacuum"`
	// VacuumMinFreedMB is the freelist threshold for Vacuum=auto; zero means
	// 32 MiB.
	VacuumMinFreedMB int `yaml:"vacuum_min_freed_mb"`
}

// validate rejects impossible retention settings. Zero keeps the built-in
// default and is accepted; day counts must be -1 or greater.
func (r RetentionConfig) validate() error {
	switch strings.ToLower(strings.TrimSpace(r.Vacuum)) {
	case "", "auto", "always", "never":
	default:
		return fmt.Errorf("config: retention.vacuum must be auto, always or never, got %q", r.Vacuum)
	}
	if r.IntervalHours < 0 {
		return fmt.Errorf("config: retention.interval_hours must not be negative, got %d", r.IntervalHours)
	}
	if r.MaxSessions < 0 {
		return fmt.Errorf("config: retention.max_sessions must not be negative, got %d", r.MaxSessions)
	}
	if r.VacuumMinFreedMB < 0 {
		return fmt.Errorf("config: retention.vacuum_min_freed_mb must not be negative, got %d", r.VacuumMinFreedMB)
	}
	for _, field := range []struct {
		key   string
		value int
	}{
		{"retention.archive_after_days", r.ArchiveAfterDays},
		{"retention.prune_after_days", r.PruneAfterDays},
		{"retention.checkpoint_days", r.CheckpointDays},
		{"retention.spill_days", r.SpillDays},
		{"retention.cron_run_days", r.CronRunDays},
	} {
		if field.value < -1 {
			return fmt.Errorf("config: %s must be -1 or greater, got %d", field.key, field.value)
		}
	}
	return nil
}

// envNamePattern matches a POSIX-style environment variable name. Credential
// entries may only reference variables; inline secrets never appear in YAML.
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validFallbackReasons is the set of reason keys accepted in fallback_providers.
var validFallbackReasons = map[string]struct{}{
	"rate_limit": {},
	"overloaded": {},
	"server":     {},
	"transport":  {},
	"timeout":    {},
	"setup":      {},
	"auth":       {},
}

// validate rejects impossible credential-pool settings: unknown provider
// kinds, malformed environment variable names, duplicate keys and bad URLs.
func (c CredentialsConfig) validate() error {
	if c.AuthCooldownSeconds < 0 {
		return fmt.Errorf("config: credentials.auth_cooldown_seconds must not be negative, got %d", c.AuthCooldownSeconds)
	}
	if c.RateLimitCooldownSeconds < 0 {
		return fmt.Errorf("config: credentials.rate_limit_cooldown_seconds must not be negative, got %d", c.RateLimitCooldownSeconds)
	}
	for kind, entries := range c.Providers {
		normalizedKind := strings.ToLower(strings.TrimSpace(kind))
		if _, ok := knownProviders[normalizedKind]; !ok {
			return fmt.Errorf("config: credentials.providers names unknown provider %q", kind)
		}
		seen := map[string]struct{}{}
		for i, entry := range entries {
			env := strings.TrimSpace(entry.Env)
			if env == "" {
				return fmt.Errorf("config: credentials.providers.%s[%d].env must not be empty", kind, i)
			}
			if !envNamePattern.MatchString(env) {
				return fmt.Errorf("config: credentials.providers.%s[%d].env %q is not a valid environment variable name", kind, i, entry.Env)
			}
			if _, dup := seen[env]; dup {
				return fmt.Errorf("config: credentials.providers.%s lists %s twice", kind, env)
			}
			seen[env] = struct{}{}
			if err := validateOptionalBaseURL(fmt.Sprintf("credentials.providers.%s[%d].base_url", kind, i), entry.BaseURL); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateFallbackProviders rejects malformed ordered fallback chain entries.
func (c *Config) validateFallbackProviders() error {
	for i, fb := range c.FallbackProviders {
		kind := strings.ToLower(strings.TrimSpace(fb.Provider))
		if _, ok := knownProviders[kind]; !ok {
			return fmt.Errorf("config: fallback_providers[%d].provider %q is not a known provider", i, fb.Provider)
		}
		if strings.TrimSpace(fb.Model) == "" {
			return fmt.Errorf("config: fallback_providers[%d].model must not be empty", i)
		}
		if err := validateOptionalBaseURL(fmt.Sprintf("fallback_providers[%d].base_url", i), fb.BaseURL); err != nil {
			return err
		}
		if env := strings.TrimSpace(fb.APIKeyEnv); env != "" && !envNamePattern.MatchString(env) {
			return fmt.Errorf("config: fallback_providers[%d].api_key_env %q is not a valid environment variable name", i, fb.APIKeyEnv)
		}
		for _, reason := range fb.Reasons {
			key := strings.ToLower(strings.TrimSpace(reason))
			if key == "" {
				return fmt.Errorf("config: fallback_providers[%d].reasons contains an empty entry", i)
			}
			if _, ok := validFallbackReasons[key]; !ok {
				return fmt.Errorf("config: fallback_providers[%d].reasons contains unknown reason %q", i, reason)
			}
		}
	}
	return nil
}

// validateOptionalBaseURL accepts empty or an absolute http(s) URL.
func validateOptionalBaseURL(key, raw string) error {
	base := strings.TrimSpace(raw)
	if base == "" {
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("config: invalid %s %q", key, raw)
	}
	return nil
}

// MCPServerConfig describes one Model Context Protocol server.
type MCPServerConfig struct {
	// Transport is "stdio", "sse" or "http" (empty means "stdio").
	Transport string            `yaml:"transport"`
	Command   string            `yaml:"command"`
	Args      []string          `yaml:"args"`
	Env       map[string]string `yaml:"env"`
	URL       string            `yaml:"url"`
	Headers   map[string]string `yaml:"headers"`
	// Include and Exclude filter discovered tools by glob (path.Match),
	// matched against the remote tool name or the exposed
	// mcp_<server>_<tool> name. Exclude wins; empty Include allows all.
	Include []string `yaml:"include"`
	Exclude []string `yaml:"exclude"`
	// RequireUserBearer lists remote tool names (or exposed
	// mcp_<server>_<tool> names / globs) that may only run when the call
	// carries a per-request user bearer (a gateway turn from a linked user).
	// Calls that would fall back to the server's shared configured
	// Authorization are rejected client-side, so a shared service credential
	// can never write into (or read back from) one account on behalf of every
	// guest. Matched like Include/Exclude.
	RequireUserBearer []string `yaml:"require_user_bearer,omitempty"`
	// Enabled defaults to true when omitted.
	Enabled *bool `yaml:"enabled"`
	// Lazy defers connecting this server until a session first uses one of
	// its tools (mcp_call, or an exact-name mcp_search). Default false: every
	// enabled server connects in the background at startup, as before. A lazy
	// server's tools are always surfaced through the mcp_search/mcp_describe/
	// mcp_call meta tools, even when mcp.lazy_tools is false.
	Lazy bool `yaml:"lazy"`
	// OAuth enables the OAuth 2.1 authorization-code (PKCE) flow for a remote
	// streamable HTTP server. Tokens are cached in <home>/mcp_tokens.json.
	OAuth *MCPOAuthConfig `yaml:"oauth,omitempty"`
}

// MCPOAuthConfig configures OAuth 2.1 for one remote MCP server.
type MCPOAuthConfig struct {
	// ClientID and ClientSecretEnv describe a pre-registered client. An empty
	// ClientID uses OAuth 2.0 dynamic client registration instead.
	ClientID string `yaml:"client_id,omitempty"`
	// ClientSecretEnv names the environment variable holding the client
	// secret. The secret itself never belongs in config.yaml.
	ClientSecretEnv string `yaml:"client_secret_env,omitempty"`
	// Scopes optionally overrides the scopes advertised by the server.
	Scopes []string `yaml:"scopes,omitempty"`
	// RedirectURL overrides the default loopback callback URL
	// (http://127.0.0.1:<port>/callback).
	RedirectURL string `yaml:"redirect_url,omitempty"`
}

// MCPConfig tunes how MCP tools are exposed.
type MCPConfig struct {
	// LazyTools exposes MCP tools through the mcp_search/mcp_describe/
	// mcp_call meta tools instead of putting every discovered tool definition
	// in the prompt. Nil (unset) means enabled.
	LazyTools *bool `yaml:"lazy_tools,omitempty"`
}

// Lazy reports whether lazy MCP tool exposure is enabled (the default).
func (c MCPConfig) Lazy() bool {
	return c.LazyTools == nil || *c.LazyTools
}

// MCPServeConfig configures `go-agent mcp serve`: the guest-facing MCP server
// a website backend calls. Every field has a safe default (see
// internal/mcpserve); the feature is off unless the command runs.
type MCPServeConfig struct {
	// Listen is the TCP address the server binds. Default 127.0.0.1:8071.
	Listen string `yaml:"listen,omitempty"`
	// AllowExternal must be true for a non-loopback Listen address; it is the
	// explicit opt-in to exposing the guest server beyond localhost.
	AllowExternal bool `yaml:"allow_external,omitempty"`
	// Clients maps a caller name to the environment variable holding its
	// bearer token. Token values never live in config.yaml.
	Clients map[string]MCPServeClient `yaml:"clients,omitempty"`
	// Limits bounds per-visitor and global usage.
	Limits MCPServeLimits `yaml:"limits,omitempty"`
	// Turn bounds one agent turn.
	Turn MCPServeTurn `yaml:"turn,omitempty"`
	// Memory bounds the conversation history a visitor's turn sees.
	Memory MCPServeMemory `yaml:"memory,omitempty"`
	// MaxMessageChars caps one inbound message (default 4000 runes).
	MaxMessageChars int `yaml:"max_message_chars,omitempty"`
	// WebUI configures the optional browser-facing API port (chat + tool
	// playground endpoints) consumed by the integrating site's own page.
	// Disabled by default; the MCP endpoint is unaffected.
	WebUI MCPServeWebUI `yaml:"webui,omitempty"`
}

// MCPServeWebUI configures the browser-facing API port served by
// `go-agent mcp serve`: JSON/SSE endpoints (identity, chat turns and a tool
// playground) that the integrating site's own page calls through its origin.
// The UI itself belongs to that site; this repository only exposes the API.
// The port is off unless Enabled is true, and /mcp and /healthz behave
// identically either way.
type MCPServeWebUI struct {
	// Enabled serves the web UI API at /api/* on the same listener.
	Enabled bool `yaml:"enabled,omitempty"`
	// LoginURL is the integrating site's sign-in page, offered to visitors who
	// are not signed in. Optional; omit to hide the sign-in affordance.
	LoginURL string `yaml:"login_url,omitempty"`
	// AllowAnonymous lets visitors use the page without the site's session
	// cookie. Anonymous visitors are keyed by a per-browser cookie and should
	// get a much smaller quota than signed-in members.
	AllowAnonymous bool `yaml:"allow_anonymous,omitempty"`
	// AnonymousPerDay and MemberPerDay override limits.per_guest_per_day for
	// anonymous visitors and signed-in members respectively. AnonymousPerDay's
	// default is 3; MemberPerDay's default (0) inherits the shared limit; a
	// negative value disables that per-visitor daily limit.
	AnonymousPerDay int `yaml:"anonymous_per_day,omitempty"`
	MemberPerDay    int `yaml:"member_per_day,omitempty"`
	// AnonymousPerIPPerDay and MemberPerIPPerDay cap requests per client IP
	// per UTC day, keyed independently of the visitor cookie and of accounts:
	// rotating the cookie or registering fresh accounts must not reset them.
	// 0 disables the cap. Keep the anonymous cap well above the per-visitor
	// quota so shared addresses (households, CGNAT) only see it under abuse.
	AnonymousPerIPPerDay int `yaml:"anonymous_per_ip_per_day,omitempty"`
	MemberPerIPPerDay    int `yaml:"member_per_ip_per_day,omitempty"`
	// IPPerMinute bounds requests per client address per minute across the
	// pre-identity session-check gates (default 60; negative disables). It is
	// deliberately more generous than limits.per_guest_per_minute because one
	// address may front a whole household, campus or carrier NAT.
	IPPerMinute int `yaml:"ip_per_minute,omitempty"`
	// ClientIPHeader names the trusted proxy header carrying the visitor
	// address; it is only honoured when the connection itself comes from
	// loopback (default X-Forwarded-For; the Caddy front overwrites it with
	// the resolved client address).
	ClientIPHeader string `yaml:"client_ip_header,omitempty"`
	// AllowAnonymousPlayground lets visitors without a session use the tool
	// playground. Off by default: anonymous playground calls run on the
	// service credentials, which would otherwise be a free data API.
	AllowAnonymousPlayground bool `yaml:"allow_anonymous_playground,omitempty"`
	// InternalURL is the integrating site's internal event sink (its
	// /internal/* endpoints, e.g. feedback and hot-question forwarding).
	// Defaults to the co-located http://127.0.0.1:18080. Forwarding is enabled
	// only when InternalTokenEnv resolves to a token; the endpoints are
	// loopback-only on the site's side and never exposed through the proxy.
	InternalURL string `yaml:"internal_url,omitempty"`
	// InternalTokenEnv names the environment variable holding the machine
	// token sent as X-Internal-Token to the internal endpoints (default
	// TOS_INTERNAL_TOKEN). The value is read at startup from the environment
	// or the profile's .env; without it, feedback forwarding answers 502 and
	// question forwarding is skipped.
	InternalTokenEnv string `yaml:"internal_token_env,omitempty"`
	// Auth verifies the integrating site's session cookie and resolves the
	// signed-in user. The page never sees or stores a credential.
	Auth MCPServeWebUIAuth `yaml:"auth,omitempty"`
}

// MCPServeWebUIAuth configures the session-cookie check against the
// integrating site. The browser must send the site's session cookie to this
// host, which for a sibling subdomain means the cookie is set with
// Domain=.example.com (host-only cookies are invisible to other subdomains).
type MCPServeWebUIAuth struct {
	// CheckURL is the site's session-check endpoint. The visitor's cookies are
	// forwarded there; an HTTP 200 with a JSON body containing the user id
	// field means signed in, anything else means anonymous or signed out.
	CheckURL string `yaml:"check_url,omitempty"`
	// Cookies names which cookies to forward (default: the browser's whole
	// Cookie header except this API's own visitor cookie).
	Cookies []string `yaml:"cookies,omitempty"`
	// UserIDField is the JSON field carrying the user id (default "user_id").
	// String and numeric values are accepted. The id is hashed before storage;
	// the raw value never appears in session keys, quota rows or logs.
	UserIDField string `yaml:"user_id_field,omitempty"`
	// NameField is an optional JSON field with a display name shown in the
	// page header ("signed in as …"). Never persisted.
	NameField string `yaml:"name_field,omitempty"`
	// MCPTokenField is the JSON field carrying a short-lived MCP credential
	// (default "mcp_token"; set to "-" to disable). When present, signed-in
	// visitors' turns and playground calls use that token against the MCP
	// servers, so the site's own per-token quotas and tool visibility apply;
	// the visitor's tool set replaces the profile's shared MCP tools for that
	// session. Successful checks are cached until the token's expiry (see
	// MCPTokenExpiresField), so the check endpoint is not hit on every request.
	MCPTokenField string `yaml:"mcp_token_field,omitempty"`
	// MCPTokenExpiresField is the JSON field carrying the credential's RFC 3339
	// expiry (default "mcp_token_expires_at"; set to "-" to disable). It bounds
	// the identity cache for token-bearing checks; without it, cache_seconds
	// applies.
	MCPTokenExpiresField string `yaml:"mcp_token_expires_field,omitempty"`
	// CacheSeconds caches a successful check per cookie value (default 60;
	// negative disables). Token-bearing checks are cached until 30 seconds
	// before their expiry instead.
	CacheSeconds int `yaml:"cache_seconds,omitempty"`
	// RoleField is the JSON field carrying the account role (default "role").
	// The admin debug endpoint (POST /api/admin/ask) requires "admin".
	RoleField string `yaml:"role_field,omitempty"`
}

// MCPServeClient names the environment variable holding one caller's token.
type MCPServeClient struct {
	TokenEnv string `yaml:"token_env"`
}

// MCPServeLimits bounds guest usage. Zero values take the defaults
// (per_guest_per_day 20, per_guest_per_minute 10, global_per_day 200,
// per_guest_concurrency 1, pro_concurrency 3, global_concurrency 4); negative
// disables a limit.
type MCPServeLimits struct {
	PerGuestPerDay      int `yaml:"per_guest_per_day,omitempty"`
	PerGuestPerMinute   int `yaml:"per_guest_per_minute,omitempty"`
	GlobalPerDay        int `yaml:"global_per_day,omitempty"`
	PerGuestConcurrency int `yaml:"per_guest_concurrency,omitempty"`
	// ProConcurrency overrides PerGuestConcurrency for signed-in members whose
	// site plan is "pro", so paid accounts can run several turns at once. Zero
	// derives from PerGuestConcurrency: max(per_guest_concurrency, 3), or the
	// same negative (disabled) value; negative disables the Pro cap.
	ProConcurrency    int `yaml:"pro_concurrency,omitempty"`
	GlobalConcurrency int `yaml:"global_concurrency,omitempty"`
}

// MCPServeTurn bounds a single guest turn.
type MCPServeTurn struct {
	// TimeoutSeconds caps the whole turn (default 90; values < 1 take the
	// default — a guest turn is never unbounded).
	TimeoutSeconds int `yaml:"timeout_seconds,omitempty"`
	// MaxIterations caps model calls per turn (default 10).
	MaxIterations int `yaml:"max_iterations,omitempty"`
}

// MCPServeMemory bounds the conversation history sent to the model.
type MCPServeMemory struct {
	// MaxMessages caps active messages per conversation (default 20).
	MaxMessages int `yaml:"max_messages,omitempty"`
	// MaxChars caps the summed content+tool-call size (default 8000).
	MaxChars int `yaml:"max_chars,omitempty"`
	// IdleResetHours starts a fresh memory after this much inactivity
	// (default 24); a negative value keeps the conversation forever.
	IdleResetHours int `yaml:"idle_reset_hours,omitempty"`
}

// AuxModelConfig overrides the provider and/or model for one auxiliary task.
// Empty fields fall back to the main provider/model; compression additionally
// falls back to summary_model.
type AuxModelConfig struct {
	Provider string `yaml:"provider,omitempty"`
	Model    string `yaml:"model,omitempty"`
}

// Configured reports whether either field is set.
func (c AuxModelConfig) Configured() bool {
	return strings.TrimSpace(c.Provider) != "" || strings.TrimSpace(c.Model) != ""
}

// AuxiliaryConfig routes background tasks to cheaper models.
type AuxiliaryConfig struct {
	Compression AuxModelConfig `yaml:"compression"`
	Title       AuxModelConfig `yaml:"title"`
	Review      AuxModelConfig `yaml:"review"`
	// BTW routes the /btw side-question command. Unlike the background roles,
	// setting it sends recent chat text to that provider instead of the main
	// one.
	BTW AuxModelConfig `yaml:"btw"`
}

// Budget on_exceed modes.
const (
	// BudgetPause refuses further API calls once a limit is reached.
	BudgetPause = "pause"
	// BudgetWarn only warns and keeps working.
	BudgetWarn = "warn"
)

// BudgetConfig caps token spending in USD.
type BudgetConfig struct {
	// DailyUSDLimit caps spending per local calendar day; 0 disables it.
	DailyUSDLimit float64 `yaml:"daily_usd_limit"`
	// SessionUSDLimit caps spending per session; 0 disables it.
	SessionUSDLimit float64 `yaml:"session_usd_limit"`
	// OnExceed is "pause" (default) or "warn".
	OnExceed string `yaml:"on_exceed"`
	// Prices overrides or supplies model prices (USD per million tokens),
	// keyed by model prefix.
	Prices map[string]PriceConfig `yaml:"prices"`
}

// PriceConfig is a model price in USD per million tokens. Zero cache prices
// derive from the input price (10% read, 125% write).
type PriceConfig struct {
	InputPerMTok      float64 `yaml:"input_per_mtok"`
	OutputPerMTok     float64 `yaml:"output_per_mtok"`
	CacheReadPerMTok  float64 `yaml:"cache_read_per_mtok"`
	CacheWritePerMTok float64 `yaml:"cache_write_per_mtok"`
}

// IsEnabled reports whether the server should be started. A nil Enabled
// pointer means "enabled by default".
func (c MCPServerConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// GatewayConfig groups the messaging gateway settings.
type GatewayConfig struct {
	WhatsApp WhatsAppConfig `yaml:"whatsapp"`
	Discord  DiscordConfig  `yaml:"discord"`
	// MidTurn controls what an ordinary message does while a turn is already
	// running in the same chat: "steer" (default) injects it into the active
	// turn, matching the TUI; "queue" waits for the next turn and replies with
	// the queue position. Only the user who started the turn may steer it.
	MidTurn string `yaml:"mid_turn"`
	// SessionResetSeconds starts a fresh session once a chat's conversation
	// has been inactive for this long: the first message after the window
	// begins a new session instead of resuming the old one. 0 (the default)
	// keeps conversations continuous until /new, matching previous behavior.
	// The check uses the stored session's last activity, so it holds across
	// gateway restarts too. Read-only commands (/status, /export, /skills, …)
	// keep acting on the existing session without resetting it; commands that
	// act on the session (/model, /effort) refresh its activity so the change
	// they just made survives. A reset is deferred while background subagent
	// jobs are still running in the session.
	SessionResetSeconds int `yaml:"session_reset_seconds"`
	// Outbox persists final answers and cron/webhook deliveries and retries
	// them across restarts.
	Outbox OutboxConfig `yaml:"outbox"`
	// SendTargets lists the destinations the agent's send_message tool may
	// address beyond the chat a session is talking in. Each entry is either a
	// "platform:chat_id" scalar or a mapping with platform, chat_id and
	// optional label/use_for hints (see SendTargetConfig). The current chat
	// is always allowed; every other destination must appear here. Cron agent
	// runs have no current chat, so they can send only to these targets.
	SendTargets []SendTargetConfig `yaml:"send_targets,omitempty"`

	// MultiplexProfiles enables profile routing: chats matched by
	// profile_routes are served by that profile's own home. Unset means on;
	// an explicit false is the operator's kill switch and ignores every route.
	// With no routes it has no effect at all.
	MultiplexProfiles *bool `yaml:"multiplex_profiles,omitempty"`
	// ProfileRouting tunes how chats that match no route are treated and
	// whether a routed profile may run unsandboxed.
	ProfileRouting ProfileRoutingConfig `yaml:"profile_routing,omitempty"`
	// ProfileRoutes maps chats or users on a platform to profile homes. The
	// table is validated only at gateway startup (ValidateProfileRoutes).
	ProfileRoutes []ProfileRoute `yaml:"profile_routes,omitempty"`
	// ScaleToZero tunes lazy profile loading and idle unloading.
	ScaleToZero ScaleToZeroConfig `yaml:"scale_to_zero,omitempty"`
}

// SendTargetConfig is one gateway.send_targets destination. In YAML it may be
// written as a plain "platform:chat_id" scalar or as a mapping:
//
//	gateway:
//	  send_targets:
//	    - "discord:123456789012345678"
//	    - platform: whatsapp
//	      chat_id: 886912345678@s.whatsapp.net
//	      label: 我自己
//	      use_for: personal reminders and anything private
//
// Label is a short human name the model can address with the send_message
// tool's "to" argument; UseFor tells the model when the destination is the
// right one, so platform/chat choice is a semantic decision rather than an ID
// lookup.
type SendTargetConfig struct {
	Platform string `yaml:"platform"`
	ChatID   string `yaml:"chat_id"`
	Label    string `yaml:"label,omitempty"`
	UseFor   string `yaml:"use_for,omitempty"`
}

// UnmarshalYAML accepts the scalar form ("discord:123") as well as the mapping
// form. The mapping is validated strictly here: yaml.Node.Decode builds a
// fresh decoder without the config's KnownFields setting, so unknown keys are
// rejected explicitly instead of being silently dropped.
func (t *SendTargetConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		platform, chatID, ok := strings.Cut(strings.TrimSpace(s), ":")
		if !ok || strings.TrimSpace(platform) == "" || strings.TrimSpace(chatID) == "" {
			return fmt.Errorf("gateway.send_targets entry %q must be platform:chat_id", s)
		}
		t.Platform, t.ChatID = strings.TrimSpace(platform), strings.TrimSpace(chatID)
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return errors.New("gateway.send_targets entry must be a \"platform:chat_id\" string or a mapping with platform and chat_id")
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		switch node.Content[i].Value {
		case "platform", "chat_id", "label", "use_for":
		default:
			return fmt.Errorf("gateway.send_targets entry: unknown key %q", node.Content[i].Value)
		}
	}
	type plain SendTargetConfig
	var p plain
	if err := node.Decode(&p); err != nil {
		return err
	}
	*t = SendTargetConfig(p)
	return nil
}

// OutboxConfig controls the gateway delivery outbox. Zero values select the
// defaults; Enabled is a pointer so an absent key means "on".
type OutboxConfig struct {
	// Enabled turns persistence and retry on. nil means enabled.
	Enabled *bool `yaml:"enabled,omitempty"`
	// PollSecs is the retry worker tick.
	PollSecs int `yaml:"poll_secs"`
	// RetrySecs is the base retry backoff; it doubles per attempt.
	RetrySecs int `yaml:"retry_secs"`
	// MaxBackoffSecs caps the backoff.
	MaxBackoffSecs int `yaml:"max_backoff_secs"`
	// MaxAttempts makes a row terminal after this many claimed attempts.
	MaxAttempts int `yaml:"max_attempts"`
	// MaxAgeHours bounds pending/live rows and the retention of terminal rows.
	MaxAgeHours int `yaml:"max_age_hours"`
}

// IsEnabled reports whether the outbox is on. A nil Enabled pointer means
// "enabled by default".
func (c OutboxConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// validate rejects negative values always and, when the outbox is enabled,
// inconsistent backoff bounds. Zero numerics mean "use the default" (normally
// filled by applyDefaults; the gateway also clamps hand-built configs), so
// only explicit positive values participate in the relational checks.
func (c OutboxConfig) validate() error {
	if c.PollSecs < 0 || c.RetrySecs < 0 || c.MaxBackoffSecs < 0 || c.MaxAttempts < 0 || c.MaxAgeHours < 0 {
		return errors.New("config: gateway.outbox values must not be negative")
	}
	if !c.IsEnabled() {
		return nil
	}
	if c.RetrySecs > 0 && c.MaxBackoffSecs > 0 && c.MaxBackoffSecs < c.RetrySecs {
		return fmt.Errorf("config: gateway.outbox.max_backoff_secs (%d) must be >= retry_secs (%d)", c.MaxBackoffSecs, c.RetrySecs)
	}
	return nil
}

// WhatsAppConfig controls the WhatsApp gateway.
type WhatsAppConfig struct {
	Enabled       bool     `yaml:"enabled"`
	AllowedPhones []string `yaml:"allowed_phones"`
	AllowedJIDs   []string `yaml:"allowed_jids"`
	AllowSelfChat bool     `yaml:"allow_self_chat"`
}

// DiscordConfig controls the Discord gateway.
type DiscordConfig struct {
	Enabled        bool     `yaml:"enabled"`
	TokenEnv       string   `yaml:"token_env"`
	AllowedUserIDs []string `yaml:"allowed_user_ids"`
	// AllowedChannelIDs restricts the bot to these guild channels: when the
	// list is non-empty, messages from any other guild channel are ignored,
	// even ones that mention the bot. Empty means no restriction. DMs are
	// never restricted. Entries of FreeResponseChannelIDs are implicitly
	// allowed.
	AllowedChannelIDs []string `yaml:"allowed_channel_ids"`
	// FreeResponseChannelIDs lists guild channels where a message from an
	// allowed user is answered without being addressed. Everywhere else a
	// guild message must @mention the bot or reply directly to one of its
	// messages. DMs from allowed users are always answered.
	FreeResponseChannelIDs []string `yaml:"free_response_channel_ids"`
	// CatchUp makes the adapter fetch and answer the newest messages of each
	// chat it has already seen that arrived while the bot was offline, so a
	// disconnected or restarted gateway does not silently ignore them. It is
	// a pointer so an absent key means "on", matching gateway.outbox.
	CatchUp *bool `yaml:"catch_up,omitempty"`
	// SlashCommands makes the adapter publish the gateway's commands as
	// native Discord application commands (so they appear in Discord's "/"
	// picker) and answer interaction events. It is a pointer so an absent key
	// means "on", matching catch_up.
	SlashCommands *bool `yaml:"slash_commands,omitempty"`
	// ThreadMentions makes the adapter answer a guild mention (or a reply to
	// one of its messages) by opening a public thread on the user's message
	// and holding the conversation — and its session — there, keeping busy
	// channels clean. Messages posted in a thread the bot created count as
	// addressed without another @mention. When the bot lacks the Create
	// Public Threads permission or the channel cannot host threads, the
	// answer falls back to the channel itself. DMs, free-response channels
	// and server commands are unaffected.
	ThreadMentions bool `yaml:"thread_mentions,omitempty"`
	// AccessMode selects who may use the bot: "allowlist" (default) admits the
	// users in AllowedUserIDs; "guild" admits every member of GuildID, so a
	// community server can self-serve without editing the config per member.
	// Guild mode checks membership at message time through one cached REST
	// lookup and fails closed when Discord cannot answer.
	AccessMode string `yaml:"access_mode,omitempty"`
	// GuildID is the Discord server served in guild access mode.
	GuildID string `yaml:"guild_id,omitempty"`
	// LiveStyle selects how the live progress message renders: "detailed"
	// (default; tool names, arguments and steering lines) or "minimal"
	// (humanized progress labels with the tool trace hidden, for public
	// channels).
	LiveStyle string `yaml:"live_style,omitempty"`
	// PublicCommands registers only the member-facing command set (help, new,
	// reset, stop, status plus the tos ask/card/stage/counter/extreme/admin
	// commands) instead of every operator command.
	PublicCommands bool `yaml:"public_commands,omitempty"`
	// TOSBaseURL is the tos-mcpd origin (e.g. http://127.0.0.1:18080) used for
	// the Discord identity bridge and direct slash-command queries. Empty
	// disables the integration: the adapter keeps its plain allowlist
	// behaviour and no quota accounting runs. The integration is compiled in
	// only with `-tags tos`; a default build refuses to start with it set.
	TOSBaseURL string `yaml:"tos_base_url,omitempty"`
	// TOSInternalTokenEnv names the env var holding the internal bridge token
	// (TOS_INTERNAL_TOKEN in tos-mcpd). Defaults to TOS_INTERNAL_TOKEN.
	TOSInternalTokenEnv string `yaml:"tos_internal_token_env,omitempty"`
	// TOSServiceTokenEnv names the env var holding a read-only MCP token used
	// by the query commands when the caller has not linked an account.
	// Defaults to TOS_SERVICE_TOKEN.
	TOSServiceTokenEnv string `yaml:"tos_service_token_env,omitempty"`
	// AnonymousPerDay and MemberPerDay cap Discord chat turns per UTC day for
	// unlinked and linked users of the tos integration (tos_base_url set).
	// Zero means the defaults (3 and 20); -1 disables the per-user cap.
	// Deployments without tos_base_url are not capped at all.
	AnonymousPerDay int `yaml:"anonymous_per_day,omitempty"`
	MemberPerDay    int `yaml:"member_per_day,omitempty"`
	// LoginURL is shown when a guest runs out of quota, so they can link a
	// website account. Empty omits the hint.
	LoginURL string `yaml:"login_url,omitempty"`
	// AdminChannelID receives /admin announce posts and operator notices.
	AdminChannelID string `yaml:"admin_channel_id,omitempty"`
	// LinkedRoleID is a Discord role kept in sync with website account
	// linkage: guild members whose active tos-ai.app account is linked to
	// their Discord ID get the role, everyone else has it removed, so channel
	// overwrites can gate a channel to registered users. Empty disables the
	// sync. Requires tos_base_url, the internal bridge token and guild_id.
	LinkedRoleID string `yaml:"linked_role_id,omitempty"`
}

// GuildAccess reports whether guild membership is the entry gate. A guild
// mode without a guild ID falls back to the allowlist (deny by default).
func (c DiscordConfig) GuildAccess() bool {
	return strings.EqualFold(strings.TrimSpace(c.AccessMode), "guild") && strings.TrimSpace(c.GuildID) != ""
}

// MinimalLive reports whether the live progress message uses the public,
// tool-trace-free rendering.
func (c DiscordConfig) MinimalLive() bool {
	return strings.EqualFold(strings.TrimSpace(c.LiveStyle), "minimal")
}

// AnonymousDailyLimit is the per-day chat turn cap for unlinked users.
func (c DiscordConfig) AnonymousDailyLimit() int {
	if c.AnonymousPerDay == 0 {
		return 3
	}
	return c.AnonymousPerDay
}

// MemberDailyLimit is the per-day chat turn cap for linked users whose plan
// and role mappings do not set one.
func (c DiscordConfig) MemberDailyLimit() int {
	if c.MemberPerDay == 0 {
		return 20
	}
	return c.MemberPerDay
}

// CatchUpEnabled reports whether offline catch-up is on. A nil pointer means
// "enabled by default".
func (c DiscordConfig) CatchUpEnabled() bool {
	return c.CatchUp == nil || *c.CatchUp
}

// SlashCommandsEnabled reports whether the adapter registers native Discord
// application commands. A nil pointer means "enabled by default".
func (c DiscordConfig) SlashCommandsEnabled() bool {
	return c.SlashCommands == nil || *c.SlashCommands
}

// STTConfig configures speech-to-text for voice messages received through
// WhatsApp and Discord. The endpoint must be OpenAI-Whisper compatible.
type STTConfig struct {
	// Enabled turns transcription of incoming voice/audio attachments on.
	Enabled bool `yaml:"enabled"`
	// BaseURL is the API root (OpenAI, Groq, or a compatible server) or the
	// full /audio/transcriptions endpoint.
	BaseURL string `yaml:"base_url,omitempty"`
	// APIKeyEnv names the environment variable holding the API key.
	APIKeyEnv string `yaml:"api_key_env,omitempty"`
	// Model is the transcription model, e.g. whisper-1 or whisper-large-v3.
	Model string `yaml:"model,omitempty"`
	// Language is an optional ISO-639-1 hint such as "zh".
	Language string `yaml:"language,omitempty"`
}

// EmbeddingsConfig enables semantic recall over session history through an
// OpenAI-compatible /embeddings endpoint. Disabled by default because it sends
// message text to an external service.
type EmbeddingsConfig struct {
	Enabled        bool    `yaml:"enabled"`
	BaseURL        string  `yaml:"base_url"`
	APIKeyEnv      string  `yaml:"api_key_env"`
	Model          string  `yaml:"model"`
	Dimensions     int     `yaml:"dimensions"` // 0 = provider default
	TimeoutSecs    int     `yaml:"timeout_seconds"`
	BatchSize      int     `yaml:"batch_size"` // 1..64
	TopN           int     `yaml:"top_n"`      // FTS and vector each take top N, 1..200
	RRFK           int     `yaml:"rrf_k"`      // default 60
	MaxScan        int     `yaml:"max_scan"`   // vector scan cap, default 5000
	IndexEverySecs int     `yaml:"index_interval_seconds"`
	PricePerMTok   float64 `yaml:"price_input_per_mtok"` // 0 = no cost estimate
}

// ServerConfig configures the optional read-only dashboard served by
// `go-agent serve`. The default binds loopback only; any other listen address
// requires a bearer token.
type ServerConfig struct {
	// Listen is the TCP address the dashboard binds, e.g. "127.0.0.1:8069".
	Listen string `yaml:"listen"`
	// BearerTokenEnv names the environment variable holding the bearer token.
	// It is required when Listen is not a loopback address; the token value
	// itself never belongs in config.yaml.
	BearerTokenEnv string `yaml:"bearer_token_env,omitempty"`
}

// IsLoopbackListen reports whether a host:port listen address binds only the
// loopback interface. An empty host (":8069") binds every interface and is
// therefore not loopback.
func IsLoopbackListen(listen string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validate checks the dashboard listen address and its auth requirement.
func (s ServerConfig) validate() error {
	listen := strings.TrimSpace(s.Listen)
	if listen == "" {
		return errors.New("config: server.listen must not be empty")
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("config: invalid server.listen %q (want host:port): %w", listen, err)
	}
	if _, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("config: invalid server.listen port %q", port)
	}
	if !IsLoopbackListen(listen) && strings.TrimSpace(s.BearerTokenEnv) == "" {
		return fmt.Errorf("config: server.listen %q is not loopback; set server.bearer_token_env so the dashboard requires a bearer token", listen)
	}
	return nil
}

// AuthConfig selects the main provider's authentication mode.
type AuthConfig struct {
	// Mode is "api_key" (default) or "subscription".
	Mode string `yaml:"mode,omitempty"`
	// Provider names the subscription account to use: claude, codex, gemini
	// or antigravity. Required when Mode is "subscription".
	Provider string `yaml:"provider,omitempty"`
}

// DefaultConfig returns a fully populated configuration.
func DefaultConfig() *Config {
	return &Config{
		Provider:           DefaultProvider,
		Model:              DefaultModel,
		ContextWindow:      DefaultContextWindow,
		MaxTokens:          DefaultMaxTokens,
		CompressThreshold:  DefaultCompressThreshold,
		ApprovalMode:       DefaultApprovalMode,
		MaxIterations:      DefaultMaxIterations,
		IdleTimeoutSeconds: DefaultIdleTimeoutSeconds,
		Compression: CompressionConfig{
			ProtectLastN: DefaultProtectLastN,
		},
		Budget: BudgetConfig{OnExceed: BudgetPause},
		Memory: MemoryConfig{
			MemoryCharLimit: DefaultMemoryCharLimit,
			UserCharLimit:   DefaultUserCharLimit,
			NudgeTurns:      DefaultNudgeTurns,
		},
		Skills: SkillsConfig{},
		Cron:   CronConfig{RawOutputLimit: DefaultCronRawOutputLimit},
		Subagent: SubagentConfig{
			MaxConcurrent: DefaultMaxConcurrentSubagent,
			MaxDepth:      DefaultMaxSubagentDepth,
			MaxIterations: DefaultSubagentMaxIterations,
		},
		Web: WebConfig{
			SearchProvider:  DefaultSearchProvider,
			MaxExtractChars: DefaultMaxExtractChars,
		},
		Security: SecurityConfig{Network: NetworkAllowed},
		Sandbox: SandboxConfig{
			Backend:      "local",
			Image:        "alpine:3.20",
			Network:      "none",
			MemoryLimit:  "512m",
			CPULimit:     "1.0",
			PIDsLimit:    128,
			Shell:        "sh",
			DockerBinary: "docker",
			SSH:          SSHConfig{Port: 22},
		},
		MCPServers: map[string]MCPServerConfig{},
		Gateway: GatewayConfig{
			Discord: DiscordConfig{TokenEnv: DefaultDiscordTokenEnv},
			MidTurn: "steer",
			Outbox: OutboxConfig{
				PollSecs:       5,
				RetrySecs:      30,
				MaxBackoffSecs: 1800,
				MaxAttempts:    8,
				MaxAgeHours:    24,
			},
		},
		STT: STTConfig{
			BaseURL:   DefaultSTTBaseURL,
			APIKeyEnv: DefaultSTTAPIKeyEnv,
			Model:     DefaultSTTModel,
		},
		Embeddings: EmbeddingsConfig{
			BaseURL:        DefaultEmbeddingsBaseURL,
			APIKeyEnv:      DefaultEmbeddingsAPIKeyEnv,
			Model:          DefaultEmbeddingsModel,
			TimeoutSecs:    5,
			BatchSize:      32,
			TopN:           50,
			RRFK:           60,
			MaxScan:        5000,
			IndexEverySecs: 15,
			PricePerMTok:   0,
		},
		Server:  ServerConfig{Listen: DefaultServerListen},
		Webhook: DefaultWebhookConfig(),
		Auth:    AuthConfig{Mode: AuthModeAPIKey},
		Retry: RetryConfig{
			MaxRetries:       DefaultRetryMaxRetries,
			InitialBackoffMs: DefaultRetryInitialBackoffMs,
			MaxBackoffMs:     DefaultRetryMaxBackoffMs,
		},
		Credentials: CredentialsConfig{
			AuthCooldownSeconds:      600,
			RateLimitCooldownSeconds: 60,
		},
		Guardrails: GuardrailsConfig{
			ExactWarn:              2,
			ExactBlock:             5,
			SameToolWarn:           3,
			SameToolHalt:           8,
			NoProgressWarn:         2,
			NoProgressBlock:        5,
			MaxWebSearchPerTurn:    50,
			MaxDelegateTaskPerTurn: 50,
		},
		Retention: RetentionConfig{
			Enabled:          false,
			IntervalHours:    24,
			ArchiveAfterDays: 30,
			PruneAfterDays:   90,
			CheckpointDays:   7,
			SpillDays:        7,
			CronRunDays:      30,
			Vacuum:           "auto",
			VacuumMinFreedMB: 32,
		},
	}
}

// Load reads homeDir/.env and homeDir/config.yaml, merging both over the
// defaults. A missing config file yields the defaults. Load does not create
// directories; call NewPaths(homeDir).EnsureDirs first when the home may not
// exist yet.
//
// Loading never mutates the process environment: the .env file is parsed into
// an EnvResolver stored on the returned Config, so several homes can be loaded
// in one process without leaking values between them.
func Load(homeDir string) (*Config, Paths, error) {
	paths := NewPaths(homeDir)
	fileEnv, err := LoadEnvFileMap(paths.EnvFile)
	if err != nil {
		return nil, paths, fmt.Errorf("config: load %s: %w", paths.EnvFile, err)
	}

	cfg := DefaultConfig()
	cfg.Env = NewEnvResolver(fileEnv)
	data, err := os.ReadFile(paths.ConfigFile)
	switch {
	case err == nil:
		if err := decodeConfigYAML(data, cfg); err != nil {
			return nil, paths, fmt.Errorf("config: parse %s: %w", paths.ConfigFile, err)
		}
	case errors.Is(err, fs.ErrNotExist):
		// No config file: defaults apply.
	default:
		return nil, paths, fmt.Errorf("config: read %s: %w", paths.ConfigFile, err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, paths, err
	}
	cfg.registerActiveSecrets()
	return cfg, paths, nil
}

// decodeConfigYAML decodes config.yaml strictly: unknown keys (a misspelled
// "web.enabled" or a removed option) are an error instead of being silently
// ignored. Strictness is a deliberate change: a config that "worked" only
// because a key was dropped must now be corrected. Set
// GO_AGENT_CONFIG_LENIENT=1 to restore the old lenient behavior.
func decodeConfigYAML(data []byte, cfg *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(!lenientConfigEnv(cfg.Env))
	return dec.Decode(cfg)
}

func lenientConfigEnv(env *EnvResolver) bool {
	switch strings.ToLower(strings.TrimSpace(env.Get("GO_AGENT_CONFIG_LENIENT"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// envGet resolves one environment variable for this config: the home's
// resolver when present (process first, then .env), else the bare process
// environment.
func (c *Config) envGet(key string) string {
	if c == nil || key == "" {
		return ""
	}
	if c.Env != nil {
		return c.Env.Get(key)
	}
	return os.Getenv(key)
}

// registerActiveSecrets ensures configured credentials are registered for
// redaction, including .env-only values that never enter the process
// environment: every lookup goes through the config's EnvResolver.
func (c *Config) registerActiveSecrets() {
	if c == nil {
		return
	}
	for _, secret := range []string{
		c.ResolveAPIKey(),
		c.Fallback.ResolveAPIKey(c.Env, c.Provider),
		c.envGet(c.Gateway.Discord.TokenEnv),
		c.envGet("TAVILY_API_KEY"),
		c.envGet("BRAVE_API_KEY"),
		c.envGet(c.Webhook.BearerTokenEnv),
		c.envGet(strings.TrimSpace(c.Embeddings.APIKeyEnv)),
	} {
		redact.RegisterSecret(strings.TrimSpace(secret))
	}
	for _, hook := range c.Webhook.Hooks {
		redact.RegisterSecret(strings.TrimSpace(c.envGet(hook.SecretEnv)))
	}
	// Outbound hook webhooks are HMAC-signed; their shared secrets must be
	// redacted from logs and tool output like every other credential.
	for _, hook := range []hooks.HookConfig{
		c.Hooks.OnToolBefore,
		c.Hooks.OnToolAfter,
		c.Hooks.OnCronFail,
		c.Hooks.OnBudgetExceed,
		c.Hooks.OnSessionCompress,
	} {
		redact.RegisterSecret(strings.TrimSpace(c.envGet(hook.SecretEnv)))
	}
	for _, entries := range c.Credentials.Providers {
		for _, entry := range entries {
			redact.RegisterSecret(strings.TrimSpace(c.envGet(entry.Env)))
		}
	}
	for _, fb := range c.FallbackProviders {
		redact.RegisterSecret(fb.ResolveAPIKey(c.Env))
	}
	// The SSH private key never leaves the process; registering its path keeps
	// the path itself out of logs and tool output too.
	redact.RegisterSecret(strings.TrimSpace(c.Sandbox.SSH.KeyPath))
}

// ResolveAPIKey returns the API key for one ordered fallback entry, honoring
// an explicit api_key_env and otherwise the provider's conventional variable.
// env carries the home's .env resolver (nil means process environment only).
func (f FallbackProviderConfig) ResolveAPIKey(env *EnvResolver) string {
	return resolveAPIKeyFromEnv(env, f.APIKeyEnv, f.Provider)
}

// applyDefaults fills every zero/empty field with its default. Fields are
// filled after YAML decoding so partial config files remain valid.
func (c *Config) applyDefaults() {
	d := DefaultConfig()
	if strings.TrimSpace(c.Provider) == "" {
		c.Provider = d.Provider
	}
	c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
	if strings.TrimSpace(c.Model) == "" {
		c.Model = d.Model
	}
	// Numeric fields default only when exactly zero: a negative value was
	// explicitly supplied and must fail Validate instead of being masked.
	if c.ContextWindow == 0 {
		c.ContextWindow = d.ContextWindow
	}
	if c.MaxTokens == 0 {
		c.MaxTokens = d.MaxTokens
	}
	if c.CompressThreshold == 0 {
		c.CompressThreshold = d.CompressThreshold
	}
	if strings.TrimSpace(c.ApprovalMode) == "" {
		c.ApprovalMode = d.ApprovalMode
	}
	c.ApprovalMode = strings.ToLower(strings.TrimSpace(c.ApprovalMode))
	if c.MaxIterations == 0 {
		c.MaxIterations = d.MaxIterations
	}
	if c.IdleTimeoutSeconds == 0 {
		c.IdleTimeoutSeconds = d.IdleTimeoutSeconds
	}
	if c.Compression.ProtectLastN == 0 {
		c.Compression.ProtectLastN = d.Compression.ProtectLastN
	}
	if strings.TrimSpace(c.Budget.OnExceed) == "" {
		c.Budget.OnExceed = d.Budget.OnExceed
	}
	if c.Memory.MemoryCharLimit == 0 {
		c.Memory.MemoryCharLimit = d.Memory.MemoryCharLimit
	}
	if c.Memory.UserCharLimit == 0 {
		c.Memory.UserCharLimit = d.Memory.UserCharLimit
	}
	if c.Memory.NudgeTurns == 0 {
		c.Memory.NudgeTurns = d.Memory.NudgeTurns
	}
	if c.Subagent.MaxConcurrent == 0 {
		c.Subagent.MaxConcurrent = d.Subagent.MaxConcurrent
	}
	// Subagent.MaxDepth is deliberately NOT defaulted when 0: explicit 0
	// disables subagents (e.g. guest profile), while absent fields already
	// inherit DefaultMaxSubagentDepth from DefaultConfig().
	if c.Subagent.MaxIterations == 0 {
		c.Subagent.MaxIterations = d.Subagent.MaxIterations
	}
	// Cron raw delivery: only the cap has a numeric default. DeliverRaw's zero
	// value (false) is the documented default and is never overridden.
	if c.Cron.RawOutputLimit == 0 {
		c.Cron.RawOutputLimit = d.Cron.RawOutputLimit
	}
	if strings.TrimSpace(c.Web.SearchProvider) == "" {
		c.Web.SearchProvider = d.Web.SearchProvider
	}
	if c.Web.MaxExtractChars == 0 {
		c.Web.MaxExtractChars = d.Web.MaxExtractChars
	}
	if strings.TrimSpace(c.Security.Network) == "" {
		c.Security.Network = d.Security.Network
	}
	if c.MCPServers == nil {
		c.MCPServers = map[string]MCPServerConfig{}
	}
	if strings.TrimSpace(c.Gateway.Discord.TokenEnv) == "" {
		c.Gateway.Discord.TokenEnv = d.Gateway.Discord.TokenEnv
	}
	// Gateway outbox: zero numeric fields take the documented defaults. The
	// Enabled pointer is never defaulted: nil already means "on".
	if c.Gateway.Outbox.PollSecs == 0 {
		c.Gateway.Outbox.PollSecs = d.Gateway.Outbox.PollSecs
	}
	if c.Gateway.Outbox.RetrySecs == 0 {
		c.Gateway.Outbox.RetrySecs = d.Gateway.Outbox.RetrySecs
	}
	if c.Gateway.Outbox.MaxBackoffSecs == 0 {
		c.Gateway.Outbox.MaxBackoffSecs = d.Gateway.Outbox.MaxBackoffSecs
	}
	if c.Gateway.Outbox.MaxAttempts == 0 {
		c.Gateway.Outbox.MaxAttempts = d.Gateway.Outbox.MaxAttempts
	}
	if c.Gateway.Outbox.MaxAgeHours == 0 {
		c.Gateway.Outbox.MaxAgeHours = d.Gateway.Outbox.MaxAgeHours
	}
	if strings.TrimSpace(c.STT.BaseURL) == "" {
		c.STT.BaseURL = d.STT.BaseURL
	}
	if strings.TrimSpace(c.STT.APIKeyEnv) == "" {
		c.STT.APIKeyEnv = d.STT.APIKeyEnv
	}
	if strings.TrimSpace(c.STT.Model) == "" {
		c.STT.Model = d.STT.Model
	}
	c.STT.Language = strings.TrimSpace(c.STT.Language)
	// Embeddings: Enabled, Dimensions and PricePerMTok treat zero as a legal
	// value, so only the scheduling and sizing fields fall back to defaults.
	if strings.TrimSpace(c.Embeddings.BaseURL) == "" {
		c.Embeddings.BaseURL = d.Embeddings.BaseURL
	}
	if strings.TrimSpace(c.Embeddings.APIKeyEnv) == "" {
		c.Embeddings.APIKeyEnv = d.Embeddings.APIKeyEnv
	}
	if strings.TrimSpace(c.Embeddings.Model) == "" {
		c.Embeddings.Model = d.Embeddings.Model
	}
	if c.Embeddings.TimeoutSecs == 0 {
		c.Embeddings.TimeoutSecs = d.Embeddings.TimeoutSecs
	}
	if c.Embeddings.BatchSize == 0 {
		c.Embeddings.BatchSize = d.Embeddings.BatchSize
	}
	if c.Embeddings.TopN == 0 {
		c.Embeddings.TopN = d.Embeddings.TopN
	}
	if c.Embeddings.RRFK == 0 {
		c.Embeddings.RRFK = d.Embeddings.RRFK
	}
	if c.Embeddings.MaxScan == 0 {
		c.Embeddings.MaxScan = d.Embeddings.MaxScan
	}
	if c.Embeddings.IndexEverySecs == 0 {
		c.Embeddings.IndexEverySecs = d.Embeddings.IndexEverySecs
	}
	if strings.TrimSpace(c.Server.Listen) == "" {
		c.Server.Listen = d.Server.Listen
	}
	c.Webhook.applyDefaults()
	if strings.TrimSpace(c.Auth.Mode) == "" {
		c.Auth.Mode = d.Auth.Mode
	}
	c.Auth.Mode = strings.ToLower(strings.TrimSpace(c.Auth.Mode))
	c.Auth.Provider = strings.ToLower(strings.TrimSpace(c.Auth.Provider))
	// A zero backoff is never meaningful, so those fields fall back to the
	// defaults. MaxRetries is deliberately not defaulted here: zero disables
	// retries and must stay distinguishable from an unset field. Load starts
	// from DefaultConfig, so an absent retry section still gets 3 retries.
	if c.Retry.InitialBackoffMs == 0 {
		c.Retry.InitialBackoffMs = d.Retry.InitialBackoffMs
	}
	if c.Retry.MaxBackoffMs == 0 {
		c.Retry.MaxBackoffMs = d.Retry.MaxBackoffMs
	}
	c.Security.DenyCommands = trimList(c.Security.DenyCommands)
	c.Security.AllowCommands = trimList(c.Security.AllowCommands)
	c.Security.AllowGoCode = normalizeGoCodeHashes(c.Security.AllowGoCode)
	c.Security.AllowGoRisks = normalizeGoRisks(c.Security.AllowGoRisks)
	c.Security.ProtectedInstructionExtraPatterns = trimList(c.Security.ProtectedInstructionExtraPatterns)
	c.Tools.Enabled = trimList(c.Tools.Enabled)
	c.Tools.Disabled = trimList(c.Tools.Disabled)
	c.Tools.Webhook = trimList(c.Tools.Webhook)
	c.Tools.Cron = trimList(c.Tools.Cron)
	c.ReasoningEffort = strings.ToLower(strings.TrimSpace(c.ReasoningEffort))
	if strings.TrimSpace(c.Sandbox.Backend) == "" {
		c.Sandbox.Backend = d.Sandbox.Backend
	}
	c.Sandbox.Backend = strings.ToLower(strings.TrimSpace(c.Sandbox.Backend))
	if strings.TrimSpace(c.Sandbox.Image) == "" {
		c.Sandbox.Image = d.Sandbox.Image
	}
	if strings.TrimSpace(c.Sandbox.Network) == "" {
		c.Sandbox.Network = d.Sandbox.Network
	}
	if strings.TrimSpace(c.Sandbox.MemoryLimit) == "" {
		c.Sandbox.MemoryLimit = d.Sandbox.MemoryLimit
	}
	if strings.TrimSpace(c.Sandbox.CPULimit) == "" {
		c.Sandbox.CPULimit = d.Sandbox.CPULimit
	}
	if c.Sandbox.PIDsLimit == 0 {
		c.Sandbox.PIDsLimit = d.Sandbox.PIDsLimit
	}
	if strings.TrimSpace(c.Sandbox.Shell) == "" {
		c.Sandbox.Shell = d.Sandbox.Shell
	}
	if strings.TrimSpace(c.Sandbox.DockerBinary) == "" {
		c.Sandbox.DockerBinary = d.Sandbox.DockerBinary
	}
	c.Sandbox.SSH.Host = strings.TrimSpace(c.Sandbox.SSH.Host)
	c.Sandbox.SSH.User = strings.TrimSpace(c.Sandbox.SSH.User)
	c.Sandbox.SSH.KeyPath = strings.TrimSpace(c.Sandbox.SSH.KeyPath)
	c.Sandbox.SSH.KnownHosts = strings.TrimSpace(c.Sandbox.SSH.KnownHosts)
	if c.Sandbox.SSH.Port == 0 {
		c.Sandbox.SSH.Port = d.Sandbox.SSH.Port
	}
	// Retention: zero means "use the default"; negative day counts disable a
	// sweep and are preserved. MaxSessions zero is a real value (no cap).
	if c.Retention.IntervalHours == 0 {
		c.Retention.IntervalHours = d.Retention.IntervalHours
	}
	if c.Retention.ArchiveAfterDays == 0 {
		c.Retention.ArchiveAfterDays = d.Retention.ArchiveAfterDays
	}
	if c.Retention.PruneAfterDays == 0 {
		c.Retention.PruneAfterDays = d.Retention.PruneAfterDays
	}
	if c.Retention.CheckpointDays == 0 {
		c.Retention.CheckpointDays = d.Retention.CheckpointDays
	}
	if c.Retention.SpillDays == 0 {
		c.Retention.SpillDays = d.Retention.SpillDays
	}
	if c.Retention.CronRunDays == 0 {
		c.Retention.CronRunDays = d.Retention.CronRunDays
	}
	if strings.TrimSpace(c.Retention.Vacuum) == "" {
		c.Retention.Vacuum = d.Retention.Vacuum
	}
	c.Retention.Vacuum = strings.ToLower(strings.TrimSpace(c.Retention.Vacuum))
	if c.Retention.VacuumMinFreedMB == 0 {
		c.Retention.VacuumMinFreedMB = d.Retention.VacuumMinFreedMB
	}
	// Credentials: zero cooldowns mean the documented defaults; negative
	// values are preserved so Validate rejects them. Provider kinds are
	// lowercased to match the runtime lookup, and entries are trimmed.
	if c.Credentials.AuthCooldownSeconds == 0 {
		c.Credentials.AuthCooldownSeconds = d.Credentials.AuthCooldownSeconds
	}
	if c.Credentials.RateLimitCooldownSeconds == 0 {
		c.Credentials.RateLimitCooldownSeconds = d.Credentials.RateLimitCooldownSeconds
	}
	if len(c.Credentials.Providers) > 0 {
		normalized := make(map[string][]CredentialConfig, len(c.Credentials.Providers))
		for kind, entries := range c.Credentials.Providers {
			key := strings.ToLower(strings.TrimSpace(kind))
			trimmed := make([]CredentialConfig, len(entries))
			for i, entry := range entries {
				entry.Env = strings.TrimSpace(entry.Env)
				entry.BaseURL = strings.TrimSpace(entry.BaseURL)
				trimmed[i] = entry
			}
			normalized[key] = append(normalized[key], trimmed...)
		}
		c.Credentials.Providers = normalized
	}
	for i := range c.FallbackProviders {
		fb := &c.FallbackProviders[i]
		fb.Provider = strings.ToLower(strings.TrimSpace(fb.Provider))
		fb.Model = strings.TrimSpace(fb.Model)
		fb.BaseURL = strings.TrimSpace(fb.BaseURL)
		fb.APIKeyEnv = strings.TrimSpace(fb.APIKeyEnv)
		// Reasons keep empty entries so Validate can reject them rather than
		// silently widening the set; unknown entries fail there too.
		for j, reason := range fb.Reasons {
			fb.Reasons[j] = strings.ToLower(strings.TrimSpace(reason))
		}
	}
}

// Validate reports settings that are out of range or unknown. It is called by
// Load and by SetField, so a Config returned from either is always valid.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config: nil config")
	}
	if strings.TrimSpace(c.Provider) == "" {
		return errors.New("config: provider must not be empty")
	}
	if _, ok := validApprovalModes[c.ApprovalMode]; !ok {
		return fmt.Errorf("config: invalid approval_mode %q (want %s, %s, %s, %s or %s)",
			c.ApprovalMode, ApprovalAsk, ApprovalAskAll, ApprovalDenyDangerous, ApprovalYOLO, ApprovalPlan)
	}
	switch strings.ToLower(strings.TrimSpace(c.CacheKey)) {
	case "", "off", "auto":
	default:
		return fmt.Errorf("config: invalid cache_key %q (want off or auto)", c.CacheKey)
	}
	switch strings.ToLower(strings.TrimSpace(c.CacheTTL)) {
	case "", "auto", "5m", "1h", "off":
	default:
		return fmt.Errorf("config: invalid cache_ttl %q (want auto, 5m, 1h or off)", c.CacheTTL)
	}
	if c.CompressThreshold <= 0 || c.CompressThreshold > 1 {
		return fmt.Errorf("config: compress_threshold must be in (0, 1], got %v", c.CompressThreshold)
	}
	if c.ContextWindow <= 0 {
		return fmt.Errorf("config: context_window must be positive, got %d", c.ContextWindow)
	}
	for key, v := range c.ContextWindowOverrides {
		if v <= 0 {
			return fmt.Errorf("config: context_window_overrides[%q] must be positive, got %d", key, v)
		}
	}
	if c.MaxTokens <= 0 {
		return fmt.Errorf("config: max_tokens must be positive, got %d", c.MaxTokens)
	}
	if c.MaxIterations <= 0 {
		return fmt.Errorf("config: max_iterations must be positive, got %d", c.MaxIterations)
	}
	if c.Compression.ProtectLastN < 0 {
		return fmt.Errorf("config: compression.protect_last_n must not be negative, got %d", c.Compression.ProtectLastN)
	}
	if c.Budget.DailyUSDLimit < 0 || c.Budget.SessionUSDLimit < 0 {
		return errors.New("config: budget limits must not be negative")
	}
	switch strings.ToLower(strings.TrimSpace(c.Budget.OnExceed)) {
	case BudgetPause, BudgetWarn:
	default:
		return fmt.Errorf("config: invalid budget.on_exceed %q (want pause or warn)", c.Budget.OnExceed)
	}
	for model, price := range c.Budget.Prices {
		if price.InputPerMTok < 0 || price.OutputPerMTok < 0 ||
			price.CacheReadPerMTok < 0 || price.CacheWritePerMTok < 0 {
			return fmt.Errorf("config: budget.prices[%q] must not be negative", model)
		}
	}
	if c.Memory.MemoryCharLimit <= 0 || c.Memory.UserCharLimit <= 0 {
		return errors.New("config: memory char limits must be positive")
	}
	if c.Memory.NudgeTurns <= 0 {
		return fmt.Errorf("config: memory.nudge_turns must be positive, got %d", c.Memory.NudgeTurns)
	}
	if c.Skills.Curate.IdleMinutes < 0 {
		return fmt.Errorf("config: skills.curate.idle_minutes must not be negative, got %d", c.Skills.Curate.IdleMinutes)
	}
	if c.Subagent.MaxConcurrent <= 0 {
		return fmt.Errorf("config: subagent.max_concurrent must be positive, got %d", c.Subagent.MaxConcurrent)
	}
	if c.Subagent.MaxDepth < 0 {
		return fmt.Errorf("config: subagent.max_depth must not be negative, got %d", c.Subagent.MaxDepth)
	}
	if c.Subagent.MaxIterations <= 0 {
		return fmt.Errorf("config: subagent.max_iterations must be positive, got %d", c.Subagent.MaxIterations)
	}
	if c.Cron.RawOutputLimit < 0 {
		return fmt.Errorf("config: cron.raw_output_limit must not be negative, got %d", c.Cron.RawOutputLimit)
	}
	if c.Web.MaxExtractChars <= 0 {
		return fmt.Errorf("config: web.max_extract_chars must be positive, got %d", c.Web.MaxExtractChars)
	}
	switch strings.ToLower(strings.TrimSpace(c.Web.SearchProvider)) {
	case "", "auto", "tavily", "brave", "duckduckgo":
	default:
		return fmt.Errorf("config: invalid web.search_provider %q (want auto, tavily, brave or duckduckgo)", c.Web.SearchProvider)
	}
	switch strings.ToLower(strings.TrimSpace(c.Security.Network)) {
	case "", NetworkAllowed, NetworkOff:
	default:
		return fmt.Errorf("config: invalid security.network %q (want allowed or off)", c.Security.Network)
	}
	known := KnownToolName
	for _, list := range []struct {
		key   string
		names []string
	}{
		{"tools.enabled", c.Tools.Enabled},
		{"tools.disabled", c.Tools.Disabled},
		{"tools.webhook", c.Tools.Webhook},
		{"tools.cron", c.Tools.Cron},
	} {
		for _, name := range list.names {
			if !known(name) {
				return fmt.Errorf("config: %s names unknown tool %q (fail closed; known tools: %s)",
					list.key, name, strings.Join(BuiltinToolNames, ", "))
			}
		}
	}
	for _, glob := range c.Security.DenyCommands {
		if strings.TrimSpace(glob) == "" {
			return errors.New("config: security.deny_commands contains an empty pattern")
		}
	}
	for _, glob := range c.Security.AllowCommands {
		if strings.TrimSpace(glob) == "" {
			return errors.New("config: security.allow_commands contains an empty pattern")
		}
		if strings.ContainsRune(glob, '\x00') {
			return errors.New("config: security.allow_commands contains a NUL byte")
		}
	}
	for _, hash := range c.Security.AllowGoCode {
		if !goCodeHashPattern.MatchString(strings.ToLower(strings.TrimSpace(hash))) {
			return fmt.Errorf("config: security.allow_go_code entry %q is not a sha256:<64 hex> digest (sign a file with `go-agent security allow-code <file.go>`)", hash)
		}
	}
	for _, category := range c.Security.AllowGoRisks {
		if !validGoRiskCategory(category) {
			return fmt.Errorf("config: security.allow_go_risks entry %q is not a risk category (want one of: %s)", category, strings.Join(ValidGoRiskCategories, ", "))
		}
	}
	if c.Retry.MaxRetries < 0 {
		return fmt.Errorf("config: retry.max_retries must not be negative, got %d", c.Retry.MaxRetries)
	}
	if c.Retry.InitialBackoffMs < 0 {
		return fmt.Errorf("config: retry.initial_backoff_ms must not be negative, got %d", c.Retry.InitialBackoffMs)
	}
	if c.Retry.MaxBackoffMs < 0 {
		return fmt.Errorf("config: retry.max_backoff_ms must not be negative, got %d", c.Retry.MaxBackoffMs)
	}
	if provider := strings.TrimSpace(c.Fallback.Provider); provider != "" {
		if _, ok := knownProviders[strings.ToLower(provider)]; !ok {
			return fmt.Errorf("config: invalid fallback.provider %q", c.Fallback.Provider)
		}
	}
	if err := c.Guardrails.validate(); err != nil {
		return err
	}
	if err := c.Retention.validate(); err != nil {
		return err
	}
	if err := c.Credentials.validate(); err != nil {
		return err
	}
	if err := c.validateFallbackProviders(); err != nil {
		return err
	}
	for role, aux := range map[string]AuxModelConfig{
		"compression": c.Auxiliary.Compression,
		"title":       c.Auxiliary.Title,
		"review":      c.Auxiliary.Review,
		"btw":         c.Auxiliary.BTW,
	} {
		if provider := strings.TrimSpace(aux.Provider); provider != "" {
			if _, ok := knownProviders[strings.ToLower(provider)]; !ok {
				return fmt.Errorf("config: invalid auxiliary.%s.provider %q", role, aux.Provider)
			}
		}
	}
	if err := c.Gateway.Outbox.validate(); err != nil {
		return err
	}
	labels := make(map[string]string, len(c.Gateway.SendTargets))
	for _, target := range c.Gateway.SendTargets {
		platform := strings.TrimSpace(target.Platform)
		chatID := strings.TrimSpace(target.ChatID)
		if platform == "" || chatID == "" {
			return fmt.Errorf("config: gateway.send_targets entries need both a platform and a chat_id (got %q and %q)", target.Platform, target.ChatID)
		}
		switch strings.ToLower(platform) {
		case "discord", "whatsapp":
		default:
			return fmt.Errorf("config: gateway.send_targets platform %q is unknown (want discord or whatsapp)", target.Platform)
		}
		label := strings.TrimSpace(target.Label)
		if label == "" {
			continue
		}
		lower := strings.ToLower(label)
		if prev, ok := labels[lower]; ok {
			return fmt.Errorf("config: gateway.send_targets label %q is used by both %s and %s:%s", label, prev, platform, chatID)
		}
		labels[lower] = platform + ":" + chatID
	}
	if c.Gateway.SessionResetSeconds < 0 {
		return errors.New("config: gateway.session_reset_seconds must not be negative")
	}
	switch strings.ToLower(strings.TrimSpace(c.ReasoningEffort)) {
	case "", "off", "low", "medium", "high", "xhigh", "max":
	default:
		return fmt.Errorf("config: invalid reasoning_effort %q (want off, low, medium, high, xhigh or max)", c.ReasoningEffort)
	}
	backend := strings.ToLower(strings.TrimSpace(c.Sandbox.Backend))
	switch backend {
	case "", "local":
	case "docker":
		img := strings.TrimSpace(c.Sandbox.Image)
		if img == "" || strings.HasPrefix(img, "-") {
			return fmt.Errorf("config: invalid sandbox.image %q", c.Sandbox.Image)
		}
		if strings.EqualFold(strings.TrimSpace(c.Sandbox.Network), "host") {
			return errors.New("config: sandbox.network \"host\" is not permitted")
		}
		for _, arg := range c.Sandbox.ExtraArgs {
			if err := validateSandboxExtraArg(arg); err != nil {
				return err
			}
		}
	case "ssh":
		ssh := c.Sandbox.SSH
		if strings.TrimSpace(ssh.Host) == "" {
			return errors.New("config: sandbox.ssh.host is required when sandbox.backend is ssh")
		}
		if strings.ContainsAny(ssh.Host, " \t\r\n") || strings.HasPrefix(ssh.Host, "-") || strings.Contains(ssh.Host, "@") {
			return fmt.Errorf("config: invalid sandbox.ssh.host %q", ssh.Host)
		}
		if strings.TrimSpace(ssh.User) == "" {
			return errors.New("config: sandbox.ssh.user is required when sandbox.backend is ssh")
		}
		if strings.ContainsAny(ssh.User, " \t\r\n") || strings.Contains(ssh.User, "@") {
			return fmt.Errorf("config: invalid sandbox.ssh.user %q", ssh.User)
		}
		if strings.TrimSpace(ssh.KeyPath) == "" {
			return errors.New("config: sandbox.ssh.key_path is required when sandbox.backend is ssh")
		}
		if strings.TrimSpace(ssh.KnownHosts) == "" {
			return errors.New("config: sandbox.ssh.known_hosts is required when sandbox.backend is ssh")
		}
		if ssh.Port != 0 && (ssh.Port < 1 || ssh.Port > 65535) {
			return fmt.Errorf("config: invalid sandbox.ssh.port %d", ssh.Port)
		}
		if strings.ContainsAny(ssh.WorkDir, "\x00\r\n") {
			return errors.New("config: sandbox.ssh.workdir must not contain NUL, CR or LF")
		}
		if c.Security.NetworkOff() {
			// Every SSH command dials the remote host, and the remote host's
			// egress is outside the local network policy.
			return errors.New("config: sandbox.backend=ssh cannot be combined with security.network=off")
		}
	default:
		return fmt.Errorf("config: invalid sandbox.backend %q (want local, docker or ssh)", c.Sandbox.Backend)
	}
	if c.Sandbox.SSH.AllowUnconfinedFileTools && backend != "ssh" {
		return errors.New("config: sandbox.ssh.allow_unconfined_file_tools is only meaningful with sandbox.backend=ssh")
	}
	if c.Sandbox.PIDsLimit < 0 {
		return fmt.Errorf("config: sandbox.pids_limit must not be negative, got %d", c.Sandbox.PIDsLimit)
	}
	if c.STT.Enabled {
		base := strings.TrimSpace(c.STT.BaseURL)
		u, err := url.Parse(base)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("config: invalid stt.base_url %q", c.STT.BaseURL)
		}
		if strings.TrimSpace(c.STT.APIKeyEnv) == "" {
			return errors.New("config: stt.api_key_env must not be empty when stt is enabled")
		}
		if strings.TrimSpace(c.STT.Model) == "" {
			return errors.New("config: stt.model must not be empty when stt is enabled")
		}
	}
	if c.Embeddings.Enabled {
		base := strings.TrimSpace(c.Embeddings.BaseURL)
		u, err := url.Parse(base)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("config: invalid embeddings.base_url %q", c.Embeddings.BaseURL)
		}
		if strings.TrimSpace(c.Embeddings.APIKeyEnv) == "" {
			return errors.New("config: embeddings.api_key_env must not be empty when embeddings are enabled")
		}
		if strings.TrimSpace(c.Embeddings.Model) == "" {
			return errors.New("config: embeddings.model must not be empty when embeddings are enabled")
		}
	}
	if c.Embeddings.Dimensions < 0 {
		return fmt.Errorf("config: embeddings.dimensions must not be negative, got %d", c.Embeddings.Dimensions)
	}
	if c.Embeddings.BatchSize < 1 || c.Embeddings.BatchSize > 64 {
		return fmt.Errorf("config: embeddings.batch_size must be in 1..64, got %d", c.Embeddings.BatchSize)
	}
	if c.Embeddings.TopN < 1 || c.Embeddings.TopN > 200 {
		return fmt.Errorf("config: embeddings.top_n must be in 1..200, got %d", c.Embeddings.TopN)
	}
	if c.Embeddings.RRFK <= 0 {
		return fmt.Errorf("config: embeddings.rrf_k must be positive, got %d", c.Embeddings.RRFK)
	}
	if c.Embeddings.MaxScan < 1 || c.Embeddings.MaxScan > 200000 {
		return fmt.Errorf("config: embeddings.max_scan must be in 1..200000, got %d", c.Embeddings.MaxScan)
	}
	if c.Embeddings.TimeoutSecs <= 0 {
		return fmt.Errorf("config: embeddings.timeout_seconds must be positive, got %d", c.Embeddings.TimeoutSecs)
	}
	if c.Embeddings.IndexEverySecs <= 0 {
		return fmt.Errorf("config: embeddings.index_interval_seconds must be positive, got %d", c.Embeddings.IndexEverySecs)
	}
	if c.Embeddings.PricePerMTok < 0 {
		return fmt.Errorf("config: embeddings.price_input_per_mtok must not be negative, got %v", c.Embeddings.PricePerMTok)
	}
	if err := c.Server.validate(); err != nil {
		return err
	}
	if err := c.Webhook.validate(); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(c.Auth.Mode)) {
	case "", AuthModeAPIKey:
	case AuthModeSubscription:
		provider := strings.ToLower(strings.TrimSpace(c.Auth.Provider))
		if provider == "" {
			return errors.New("config: auth.provider is required when auth.mode is subscription")
		}
		if _, ok := subscriptionAuthProviders[provider]; !ok {
			return fmt.Errorf("config: invalid auth.provider %q (want claude, codex, gemini or antigravity)", c.Auth.Provider)
		}
	default:
		return fmt.Errorf("config: invalid auth.mode %q (want api_key or subscription)", c.Auth.Mode)
	}
	// The Gemini and Antigravity wire endpoints accept subscription OAuth
	// tokens only; an API-key configuration would fail on every request.
	switch providerKind := strings.ToLower(strings.TrimSpace(c.Provider)); providerKind {
	case "gemini", "antigravity":
		if !strings.EqualFold(strings.TrimSpace(c.Auth.Mode), AuthModeSubscription) {
			return fmt.Errorf("config: provider %q requires auth.mode: subscription (run `go-agent login %s`)", c.Provider, providerKind)
		}
		if !strings.EqualFold(strings.TrimSpace(c.Auth.Provider), providerKind) {
			return fmt.Errorf("config: provider %q requires auth.provider: %s, got %q", c.Provider, providerKind, c.Auth.Provider)
		}
	}
	if err := c.Hooks.Validate(); err != nil {
		return err
	}
	return nil
}

// validateSandboxExtraArg blocks Docker flags that weaken container isolation.
func validateSandboxExtraArg(arg string) error {
	if flag, blocked := sandboxflags.Blocked(arg); blocked {
		return fmt.Errorf("config: sandbox.extra_args disallows %q (--%s weakens sandbox isolation)", arg, flag)
	}
	return nil
}

// ResolveAPIKey returns the API key for the configured provider.
//
// An explicit APIKeyEnv wins when it names a non-empty environment variable.
// Otherwise the provider's conventional variables are consulted:
// ANTHROPIC_API_KEY for "anthropic"; OPENROUTER_API_KEY then OPENAI_API_KEY
// for "openrouter"; OPENAI_API_KEY then OPENROUTER_API_KEY for everything
// else (openai and the OpenAI-compatible backends).
func (c *Config) ResolveAPIKey() string {
	if c == nil {
		return ""
	}
	return resolveAPIKeyFromEnv(c.Env, c.APIKeyEnv, c.Provider)
}

// resolveAPIKeyFromEnv returns the first non-empty value among the explicit
// APIKeyEnv variable (when named) and the provider's conventional variables.
// env resolves each name (process first, then the home's .env); nil falls back
// to the process environment.
func resolveAPIKeyFromEnv(env *EnvResolver, apiKeyEnv, provider string) string {
	get := func(name string) string {
		if env != nil {
			return env.Get(name)
		}
		return os.Getenv(name)
	}
	if name := strings.TrimSpace(apiKeyEnv); name != "" {
		if v := strings.TrimSpace(get(name)); v != "" {
			return v
		}
	}
	for _, name := range providerAPIKeyEnvNames(provider) {
		if v := strings.TrimSpace(get(name)); v != "" {
			return v
		}
	}
	return ""
}

// providerAPIKeyEnvNames lists the conventional API key variables for a
// provider, in preference order.
func providerAPIKeyEnvNames(provider string) []string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "anthropic", "claude":
		// "claude" is the Anthropic Messages API under its subscription-login
		// name (internal/llm aliases it); its key is an Anthropic key.
		return []string{"ANTHROPIC_API_KEY"}
	case "openrouter":
		return []string{"OPENROUTER_API_KEY", "OPENAI_API_KEY"}
	default:
		return []string{"OPENAI_API_KEY", "OPENROUTER_API_KEY"}
	}
}

// Save writes cfg to path as YAML. The write is atomic: data is written to a
// temporary file in the same directory and renamed into place, with a
// remove-and-retry fallback for Windows where an open destination can make
// rename fail. Parent directories are created as needed.
func Save(path string, cfg *Config) error {
	if cfg == nil {
		return errors.New("config: nil config")
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("config: empty save path")
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("config: marshal: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("config: create %s: %w", filepath.Dir(path), err)
	}
	return writeFileAtomic(path, data)
}

// writeFileAtomic writes data to path via a temp file + rename.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".go-agent-config-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("config: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("config: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("config: close temp file: %w", err)
	}
	if err := renameWithRetry(tmpName, path); err != nil {
		// The previous file is untouched: a failed replace must never leave
		// the user without their configuration.
		_ = os.Remove(tmpName)
		return fmt.Errorf("config: replace %s: %w", path, err)
	}
	return nil
}

// renameWithRetry renames from over to, retrying briefly with a growing pause.
// On Windows a transient hold (antivirus scanner, another reader) can make the
// replace fail for a moment. The destination is never removed here: if the
// final attempt fails, the caller keeps the previous file intact.
func renameWithRetry(from, to string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
	}
	return err
}

// DefaultYAML renders the built-in defaults as a commented YAML document,
// suitable for `go-agent config init` or for users to edit.
func DefaultYAML() string {
	data, err := yaml.Marshal(DefaultConfig())
	if err != nil {
		// Marshalling a struct of scalars, slices and maps cannot fail.
		return ""
	}
	var b strings.Builder
	b.WriteString("# go-agent configuration\n")
	b.WriteString("# Secrets belong in .env, never here.\n")
	b.WriteString("#\n")
	b.WriteString("# approval_mode controls how shell commands are gated:\n")
	b.WriteString("#   ask            safe commands run immediately; dangerous commands prompt (default)\n")
	b.WriteString("#   ask-all        every command prompts for approval, safe or dangerous\n")
	b.WriteString("#   deny-dangerous safe commands run; dangerous commands are refused\n")
	b.WriteString("#   yolo           every command runs without prompting\n")
	b.WriteString("#   plan           read-only planning: writes and side effects are refused\n\n")
	b.WriteString("# security.allow_commands lets specific commands run without approval (in\n")
	b.WriteString("# ask and deny-dangerous modes): the same globs as deny_commands (* and ?),\n")
	b.WriteString("# matched against the whole command. It never lifts the hardline floor, the\n")
	b.WriteString("# network policy, deny_commands or plan mode, and ask-all still asks. Every\n")
	b.WriteString("# grant is logged; \"*\" is equivalent to yolo. Sign exact Go sources for\n")
	b.WriteString("# run_go with `go-agent security allow-code <file.go>` (security.allow_go_code).\n")
	b.WriteString("# security.allow_go_risks pre-approves risk categories of agent-written\n")
	b.WriteString("# run_go sources: file-write, file-delete, process-exec, network, unsafe.\n")
	b.WriteString("# Every category the source contains must be listed. The network category\n")
	b.WriteString("# is never honored while security.network=off. file-write has no path\n")
	b.WriteString("# confinement: an approved script can write anywhere your user can.\n\n")
	b.WriteString("# retry controls backoff for transient LLM request failures.\n")
	b.WriteString("#   max_retries         retries after the first attempt (0 disables retries)\n")
	b.WriteString("#   initial_backoff_ms  first retry delay in milliseconds\n")
	b.WriteString("#   max_backoff_ms      cap for the exponential backoff\n\n")
	b.WriteString("# credentials configures ordered API-key pools per provider kind. Only\n")
	b.WriteString("# env var names are accepted; secrets belong in .env. Pools are ignored\n")
	b.WriteString("# in subscription auth mode. A rotation consumes retry budget, so a pool\n")
	b.WriteString("# needs retry.max_retries >= len(pool)-1 to try every key in one request.\n")
	b.WriteString("#   auth_cooldown_seconds        rest a key after 401/403 (0 = 600)\n")
	b.WriteString("#   rate_limit_cooldown_seconds  rest a key after 429 (0 = 60; Retry-After wins)\n")
	b.WriteString("#   providers.<kind>: [{env: NAME, base_url: optional}]\n\n")
	b.WriteString("# fallback_providers is the ordered chain tried after primary retries are\n")
	b.WriteString("# exhausted. When non-empty it wins over the legacy fallback section.\n")
	b.WriteString("# Each entry needs provider + model; reasons defaults to the transient set\n")
	b.WriteString("# (rate_limit, overloaded, server, transport, timeout, setup) and \"auth\"\n")
	b.WriteString("# must be listed explicitly to move traffic after a 401/403.\n\n")
	b.WriteString("# fallback selects an alternate provider/model when the primary fails.\n")
	b.WriteString("# Set fallback.model to enable it; leave it empty to disable fallback.\n")
	b.WriteString("# fallback.api_key_env names the environment variable holding its key;\n")
	b.WriteString("# when empty, the fallback provider's conventional variable is used.\n\n")
	b.WriteString("# guardrails tune the tool-loop guardrail controller. Zero keeps the\n")
	b.WriteString("# built-in default; the numbers below are those defaults.\n")
	b.WriteString("#   exact_warn/exact_block          identical calls that keep failing the same way\n")
	b.WriteString("#   same_tool_warn/same_tool_halt   consecutive failures of one tool (halt aborts the turn)\n")
	b.WriteString("#   no_progress_warn/no_progress_block  read-only calls returning the same result\n")
	b.WriteString("#   max_web_search_per_turn/max_delegate_task_per_turn  executed-call caps per turn\n\n")
	b.WriteString("# retention controls automatic session and disk-artifact housekeeping.\n")
	b.WriteString("# Disabled by default: the gateway sweep only runs when enabled is true.\n")
	b.WriteString("# A manual `go-agent sessions prune` always prints its plan first.\n")
	b.WriteString("#   interval_hours       gateway sweep cadence (0 = 24)\n")
	b.WriteString("#   archive_after_days   archive sessions idle this long (0 = 30, -1 disables)\n")
	b.WriteString("#   prune_after_days     delete sessions idle this long (0 = 90, -1 disables deletion)\n")
	b.WriteString("#   max_sessions         keep the newest N; older archived sessions are pruned (0 = no cap)\n")
	b.WriteString("#   checkpoint_days      delete rollback snapshots older than this (0 = 7, -1 disables)\n")
	b.WriteString("#   spill_days           delete spilled tool-output logs older than this (0 = 7, -1 disables)\n")
	b.WriteString("#   cron_run_days        delete cron run history older than this (0 = 30, -1 disables)\n")
	b.WriteString("#   vacuum               auto | always | never\n")
	b.WriteString("#   vacuum_min_freed_mb  auto vacuum threshold in MiB\n\n")
	b.WriteString("# server configures the optional read-only dashboard (`go-agent serve`).\n")
	b.WriteString("# listen defaults to loopback; a non-loopback address requires\n")
	b.WriteString("# bearer_token_env, naming the environment variable that holds the token.\n\n")
	b.WriteString("# webhook configures the optional inbound webhook endpoint\n")
	b.WriteString("# (POST /hooks/{name}) that `go-agent gateway start` serves. Listen defaults\n")
	b.WriteString("# to loopback; a non-loopback address requires bearer_token_env. Each hook\n")
	b.WriteString("# authenticates requests with HMAC-SHA256 using the secret named by its\n")
	b.WriteString("# secret_env variable; secrets belong in .env, never here.\n\n")
	b.WriteString("# web controls the web_search / web_extract tools.\n")
	b.WriteString("#   enabled          false removes both tools from the agent (default true)\n")
	b.WriteString("#   search_provider  auto | tavily | brave | duckduckgo (auto prefers a\n")
	b.WriteString("#                    keyed backend when TAVILY_API_KEY/BRAVE_API_KEY is set)\n")
	b.WriteString("#   max_extract_chars caps extracted page text\n\n")
	b.WriteString("# tools.syntax_check (default true) warns when write_file or patch leaves\n")
	b.WriteString("# a .go file that does not parse. The check is in-process (go/parser), is\n")
	b.WriteString("# syntax-only, and never reverts the write; set false to disable it.\n\n")
	b.WriteString("# compression.prepare_ahead (default false) starts a background\n")
	b.WriteString("# summarization once the prompt reaches 88% of the compression trigger,\n")
	b.WriteString("# so a later pass can splice the ready summary instead of waiting on\n")
	b.WriteString("# the summarizer. It uses the same summarizer model and records usage.\n\n")
	b.WriteString("# gateway.outbox persists final answers and cron/webhook deliveries and\n")
	b.WriteString("# retries them across restarts (at-least-once delivery).\n")
	b.WriteString("#   enabled          false disables persistence and retry (default true)\n")
	b.WriteString("#   poll_secs        retry worker tick (default 5)\n")
	b.WriteString("#   retry_secs       base retry backoff, doubling per attempt (default 30)\n")
	b.WriteString("#   max_backoff_secs cap for the exponential backoff (default 1800)\n")
	b.WriteString("#   max_attempts     row becomes terminal after this many attempts (default 8)\n")
	b.WriteString("#   max_age_hours    expiry and terminal-row retention (default 24)\n\n")
	b.WriteString("# gateway.send_targets lists the destinations the agent's send_message\n")
	b.WriteString("# tool may address beyond the chat it is talking in. Entries are either\n")
	b.WriteString("# platform:chat_id strings or mappings with an optional label (which the\n")
	b.WriteString("# model can address with to) and a use_for hint (when to pick it).\n")
	b.WriteString("# The current chat is always allowed; cron agent runs have no current\n")
	b.WriteString("# chat and can send only to these targets.\n")
	b.WriteString("#   - \"discord:123456789012345678\"\n")
	b.WriteString("#   - platform: whatsapp\n")
	b.WriteString("#     chat_id: 886912345678@s.whatsapp.net\n")
	b.WriteString("#     label: 我自己\n")
	b.WriteString("#     use_for: personal reminders\n\n")
	b.WriteString("# auxiliary.btw routes the /btw side-question command to another\n")
	b.WriteString("# provider/model. Setting it sends recent chat text to that provider;\n")
	b.WriteString("# empty fields fall back to the main provider/model.\n\n")
	b.WriteString("# skills.curate optionally runs the deterministic skills curator in the\n")
	b.WriteString("# background. Both triggers are off by default; `go-agent skills curate`\n")
	b.WriteString("# always works manually, and pinned/locked skills are never touched.\n")
	b.WriteString("#   on_startup    one pass after a long-lived front end starts\n")
	b.WriteString("#   idle_minutes  one pass after this many minutes without user input\n")
	b.WriteString("#                 (TUI/REPL only; 0 disables)\n\n")
	b.WriteString("# context.load_cursorrules (default false) appends the nearest\n")
	b.WriteString("# .cursorrules file after AGENTS.md/CLAUDE.md in the system prompt.\n")
	b.WriteString("# It is read-only and capped at 16 KiB; it affects new sessions only.\n\n")
	b.WriteString("# security.network is a network policy for the agent:\n")
	b.WriteString("#   allowed  (default) no extra restriction\n")
	b.WriteString("#   off      web tools are removed, the system prompt says there is no\n")
	b.WriteString("#            network, and terminal commands that reach the network\n")
	b.WriteString("#            (curl/wget/ssh/...) count as dangerous: ask prompts, and\n")
	b.WriteString("#            deny-dangerous refuses. This is a guardrail, not a sandbox;\n")
	b.WriteString("#            only sandbox.backend=docker + sandbox.network=none is hard\n")
	b.WriteString("#            isolation.\n\n")
	b.WriteString("# sandbox.backend runs terminal commands on this host (local), inside a\n")
	b.WriteString("# Docker container (docker), or on a remote host over SSH (ssh). SSH\n")
	b.WriteString("# needs sandbox.ssh.{host,user,key_path,known_hosts}; host-key\n")
	b.WriteString("# verification is mandatory, keys must be unencrypted (no passphrase or\n")
	b.WriteString("# agent), and it cannot be combined with security.network=off. Under SSH\n")
	b.WriteString("# the file tools are DISABLED by default (they would read this host, not\n")
	b.WriteString("# the remote; file I/O does not go through the backend yet), and\n")
	b.WriteString("# run_go/process_manage are unavailable; setting\n")
	b.WriteString("# sandbox.ssh.allow_unconfined_file_tools keeps the LOCAL tools, which is\n")
	b.WriteString("# an informed opt-in, not a confinement boundary. Cron scripts, hooks and\n")
	b.WriteString("# MCP servers still execute on this host.\n\n")
	b.WriteString("# embeddings enables semantic recall over session history (Hybrid search\n")
	b.WriteString("# in session_search) through an OpenAI-compatible /embeddings endpoint.\n")
	b.WriteString("# It is disabled by default: enabling it sends message text to that\n")
	b.WriteString("# external endpoint and incurs embedding cost on your API key.\n\n")
	b.WriteString("# context_window_overrides pins the context size for specific models when\n")
	b.WriteString("# the built-in table is wrong, e.g. \"custom:my-model\": 65536. Keys are\n")
	b.WriteString("# \"provider:model\", \"provider/model\" or a bare model name.\n\n")
	b.Write(data)
	return b.String()
}

// SetField sets a single configuration value addressed by a dotted path such
// as "model", "memory.nudge_turns", "gateway.discord.enabled" or
// "mcp_servers.filesystem.url". Unknown paths and unconvertible values are
// reported as errors. String slices accept comma-separated values and map
// entries can be addressed one key at a time.
func SetField(cfg *Config, dotPath, value string) error {
	if cfg == nil {
		return errors.New("config: nil config")
	}
	parts := splitDotPath(dotPath)
	if len(parts) == 0 {
		return fmt.Errorf("config: invalid path %q", dotPath)
	}
	leaf := strings.ToLower(parts[len(parts)-1])
	switch leaf {
	case "approval_mode", "approval-mode":
		normalized := strings.ToLower(strings.TrimSpace(value))
		if _, ok := validApprovalModes[normalized]; !ok {
			return fmt.Errorf("config: invalid approval_mode %q (want %s, %s, %s or %s)",
				value, ApprovalAsk, ApprovalAskAll, ApprovalDenyDangerous, ApprovalYOLO)
		}
		value = normalized
	case "compress_threshold", "compress-threshold":
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || f <= 0 || f > 1 {
			return fmt.Errorf("config: compress_threshold must be in (0, 1], got %q", value)
		}
	case "cache_key", "cache-key":
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" {
			normalized = "off"
		}
		if normalized != "off" && normalized != "auto" {
			return fmt.Errorf("config: invalid cache_key %q (want off or auto)", value)
		}
		value = normalized
	case "cache_ttl", "cache-ttl":
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" {
			normalized = "auto"
		}
		switch normalized {
		case "auto", "5m", "1h", "off":
		default:
			return fmt.Errorf("config: invalid cache_ttl %q (want auto, 5m, 1h or off)", value)
		}
		value = normalized
	case "search_provider", "search-provider":
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" {
			normalized = DefaultSearchProvider
		}
		switch normalized {
		case "auto", "tavily", "brave", "duckduckgo":
		default:
			return fmt.Errorf("config: invalid web.search_provider %q (want auto, tavily, brave or duckduckgo)", value)
		}
		value = normalized
	case "network":
		// The leaf "network" is only a policy vocabulary for security.network.
		// Sibling leaves (sandbox.network takes Docker network names,
		// tools.script_bridge.network is a bool) must reach their own fields
		// with their raw values instead.
		if !isConfigPath(parts, "security.network") {
			break
		}
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" {
			normalized = NetworkAllowed
		}
		if normalized != NetworkAllowed && normalized != NetworkOff {
			return fmt.Errorf("config: invalid security.network %q (want allowed or off)", value)
		}
		value = normalized
	case "mid_turn", "mid-turn":
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" {
			normalized = "steer"
		}
		if normalized != "steer" && normalized != "queue" {
			return fmt.Errorf("config: invalid gateway.mid_turn %q (want steer or queue)", value)
		}
		value = normalized
	}
	// leaf above is only the last path segment; these keys need the full path
	// to disambiguate (several sub-configs have an "enabled" leaf).
	full := strings.ToLower(strings.Join(parts, "."))
	switch full {
	case "tools.enabled":
		cfg.Tools.Enabled = splitList(value)
		return cfg.Validate()
	case "tools.disabled":
		cfg.Tools.Disabled = splitList(value)
		return cfg.Validate()
	case "tools.webhook":
		cfg.Tools.Webhook = splitList(value)
		return cfg.Validate()
	case "tools.cron":
		cfg.Tools.Cron = splitList(value)
		return cfg.Validate()
	case "security.deny_commands", "security.deny-commands", "deny_commands", "deny-commands":
		cfg.Security.DenyCommands = splitList(value)
		return nil
	case "security.allow_commands", "security.allow-commands", "allow_commands", "allow-commands":
		cfg.Security.AllowCommands = splitList(value)
		return cfg.Validate()
	case "security.allow_go_code", "security.allow-go-code", "allow_go_code", "allow-go-code":
		cfg.Security.AllowGoCode = normalizeGoCodeHashes(splitList(value))
		return cfg.Validate()
	case "security.allow_go_risks", "security.allow-go-risks", "allow_go_risks", "allow-go-risks":
		cfg.Security.AllowGoRisks = normalizeGoRisks(splitList(value))
		return cfg.Validate()
	case "tools.script_bridge.network", "tools.script-bridge.network", "tools.scriptbridge.network":
		// A plain bool sub-key; the leaf "network" normalizer must not treat
		// it as the security policy.
		b, err := strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("config: tools.script_bridge.network must be true or false, got %q", value)
		}
		cfg.Tools.ScriptBridge.Network = b
		return nil
	}
	if err := setPath(reflect.ValueOf(cfg).Elem(), parts, value); err != nil {
		return fmt.Errorf("config: set %q: %w", dotPath, err)
	}
	return nil
}

// GetField reads a single configuration value by dotted path and formats it
// as a string. String slices are joined with commas; booleans use true/false.
func GetField(cfg *Config, dotPath string) (string, error) {
	if cfg == nil {
		return "", errors.New("config: nil config")
	}
	parts := splitDotPath(dotPath)
	if len(parts) == 0 {
		return "", fmt.Errorf("config: invalid path %q", dotPath)
	}
	v, err := getPath(reflect.ValueOf(cfg).Elem(), parts)
	if err != nil {
		return "", fmt.Errorf("config: get %q: %w", dotPath, err)
	}
	return formatFieldValue(v)
}

// setPath descends v along parts and assigns value at the leaf.
func setPath(v reflect.Value, parts []string, value string) error {
	if len(parts) == 0 {
		return errors.New("empty path")
	}
	part := parts[0]
	rest := parts[1:]

	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		return setPath(v.Elem(), parts, value)

	case reflect.Struct:
		field, err := lookupStructField(v, part)
		if err != nil {
			return err
		}
		if len(rest) == 0 {
			if field.Kind() == reflect.Struct || field.Kind() == reflect.Map {
				return fmt.Errorf("%q is not a scalar field", part)
			}
			return assignScalar(field, value)
		}
		return setPath(field, rest, value)

	case reflect.Map:
		keyType := v.Type().Key()
		if keyType.Kind() != reflect.String {
			return fmt.Errorf("map key type %s is not supported", keyType)
		}
		elemType := v.Type().Elem()
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		// The key may span several segments because it may contain dots; see
		// mapKeySegments.
		n := mapKeySegments(parts, elemType, v)
		keyName := strings.Join(parts[:n], ".")
		key := reflect.ValueOf(keyName).Convert(keyType)
		rest = parts[n:]
		if len(rest) == 0 {
			// With nothing left, the map value itself is the leaf.
			if descendableValueType(elemType) {
				return fmt.Errorf("%q refers to a structured value; address one of its fields", keyName)
			}
			scalar := reflect.New(elemType).Elem()
			if err := assignScalar(scalar, value); err != nil {
				return err
			}
			v.SetMapIndex(key, scalar)
			return nil
		}
		if !descendableValueType(elemType) {
			return fmt.Errorf("cannot descend into %s value %q", elemType, keyName)
		}
		elem := reflect.New(elemType).Elem()
		if cur := v.MapIndex(key); cur.IsValid() {
			elem.Set(cur)
		}
		if err := setPath(elem, rest, value); err != nil {
			return err
		}
		v.SetMapIndex(key, elem)
		return nil

	default:
		return fmt.Errorf("cannot descend into %s at %q", v.Kind(), part)
	}
}

// getPath descends v along parts and returns the leaf value.
func getPath(v reflect.Value, parts []string) (reflect.Value, error) {
	if len(parts) == 0 {
		return v, nil
	}
	part := parts[0]
	rest := parts[1:]

	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return reflect.Value{}, fmt.Errorf("%q is unset", part)
		}
		return getPath(v.Elem(), parts)

	case reflect.Struct:
		field, err := lookupStructField(v, part)
		if err != nil {
			return reflect.Value{}, err
		}
		return getPath(field, rest)

	case reflect.Map:
		keyType := v.Type().Key()
		if keyType.Kind() != reflect.String {
			return reflect.Value{}, fmt.Errorf("map key type %s is not supported", keyType)
		}
		// The key may span several segments because it may contain dots; see
		// mapKeySegments. Resolve it before the nil check so the diagnostic
		// names the whole key.
		n := mapKeySegments(parts, v.Type().Elem(), v)
		keyName := strings.Join(parts[:n], ".")
		if v.IsNil() {
			return reflect.Value{}, fmt.Errorf("no entry %q", keyName)
		}
		entry := v.MapIndex(reflect.ValueOf(keyName).Convert(keyType))
		if !entry.IsValid() {
			return reflect.Value{}, fmt.Errorf("no entry %q", keyName)
		}
		return getPath(entry, parts[n:])

	default:
		return reflect.Value{}, fmt.Errorf("cannot descend into %s at %q", v.Kind(), part)
	}
}

// isConfigPath reports whether parts address want (case-insensitive), so a
// leaf-name rule can be scoped to one full path.
func isConfigPath(parts []string, want string) bool {
	return strings.EqualFold(strings.Join(parts, "."), want)
}

// lookupStructField resolves a field by Go name or YAML tag. Separators are
// ignored on both sides, so "script-bridge", "script_bridge" and "ScriptBridge"
// all address the same field and config get matches what config set accepted.
func lookupStructField(v reflect.Value, name string) (reflect.Value, error) {
	t := v.Type()
	canon := func(s string) string {
		s = strings.ToLower(s)
		s = strings.ReplaceAll(s, "_", "")
		return strings.ReplaceAll(s, "-", "")
	}
	want := canon(name)
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" {
			continue
		}
		tag, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if tag == "-" {
			continue
		}
		if canon(f.Name) == want || (tag != "" && canon(tag) == want) {
			return v.Field(i), nil
		}
	}
	return reflect.Value{}, fmt.Errorf("unknown field %q in %s", name, t.Name())
}

// assignScalar converts raw into fv's scalar, slice-of-string or *bool type.
func assignScalar(fv reflect.Value, raw string) error {
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(raw)
		return nil
	case reflect.Bool:
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("expected bool, got %q", raw)
		}
		fv.SetBool(b)
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return fmt.Errorf("expected integer, got %q", raw)
		}
		if fv.OverflowInt(n) {
			return fmt.Errorf("integer %d overflows %s", n, fv.Type())
		}
		fv.SetInt(n)
		return nil
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return fmt.Errorf("expected number, got %q", raw)
		}
		fv.SetFloat(f)
		return nil
	case reflect.Slice:
		if fv.Type().Elem().Kind() != reflect.String {
			return fmt.Errorf("unsupported slice type %s", fv.Type())
		}
		items := splitList(raw)
		out := reflect.MakeSlice(fv.Type(), len(items), len(items))
		for i, item := range items {
			out.Index(i).SetString(item)
		}
		fv.Set(out)
		return nil
	case reflect.Pointer:
		if fv.Type().Elem().Kind() != reflect.Bool {
			return fmt.Errorf("unsupported pointer type %s", fv.Type())
		}
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("expected bool, got %q", raw)
		}
		p := reflect.New(fv.Type().Elem())
		p.Elem().SetBool(b)
		fv.Set(p)
		return nil
	default:
		return fmt.Errorf("unsupported field type %s", fv.Type())
	}
}

// splitList splits a comma-separated list, trimming whitespace and dropping
// empty entries. A bare empty string yields an empty slice.
func splitList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// trimList returns names with whitespace trimmed and empty entries dropped,
// preserving order; nil stays nil so nil keeps its "unset" meaning.
func trimList(names []string) []string {
	if names == nil {
		return nil
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// goCodeHashPattern is the exact digest form security.allow_go_code accepts.
// Globs are deliberately unsupported: a digest pins one exact source.
var goCodeHashPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidGoRiskCategories are the accepted security.allow_go_risks values. They
// mirror the tools.GoRisk* constants in internal/tools (run_go.go); a test
// pins the two lists together.
var ValidGoRiskCategories = []string{"file-write", "file-delete", "process-exec", "network", "unsafe"}

// validGoRiskCategory reports whether category names a known run_go risk.
func validGoRiskCategory(category string) bool {
	category = strings.ToLower(strings.TrimSpace(category))
	for _, valid := range ValidGoRiskCategories {
		if category == valid {
			return true
		}
	}
	return false
}

// normalizeGoRisks lower-cases and de-duplicates security.allow_go_risks
// entries; Validate rejects unknown categories.
func normalizeGoRisks(risks []string) []string {
	if risks == nil {
		return nil
	}
	out := make([]string, 0, len(risks))
	seen := make(map[string]struct{}, len(risks))
	for _, risk := range risks {
		risk = strings.ToLower(strings.TrimSpace(risk))
		if risk == "" {
			continue
		}
		if _, dup := seen[risk]; dup {
			continue
		}
		seen[risk] = struct{}{}
		out = append(out, risk)
	}
	return out
}

// normalizeGoCodeHashes lower-cases and de-duplicates security.allow_go_code
// entries so lookups match regardless of case; Validate rejects malformed
// entries.
func normalizeGoCodeHashes(hashes []string) []string {
	if hashes == nil {
		return nil
	}
	out := make([]string, 0, len(hashes))
	seen := make(map[string]struct{}, len(hashes))
	for _, hash := range hashes {
		hash = strings.ToLower(strings.TrimSpace(hash))
		if hash == "" {
			continue
		}
		if _, dup := seen[hash]; dup {
			continue
		}
		seen[hash] = struct{}{}
		out = append(out, hash)
	}
	return out
}

// formatFieldValue renders a reflected leaf value for GetField.
func formatFieldValue(v reflect.Value) (string, error) {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return "", nil
		}
		return formatFieldValue(v.Elem())
	}
	switch v.Kind() {
	case reflect.String:
		return v.String(), nil
	case reflect.Bool:
		return strconv.FormatBool(v.Bool()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), nil
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'g', -1, 64), nil
	case reflect.Slice:
		if v.Type().Elem().Kind() != reflect.String {
			return "", fmt.Errorf("unsupported slice type %s", v.Type())
		}
		items := make([]string, v.Len())
		for i := range items {
			items[i] = v.Index(i).String()
		}
		return strings.Join(items, ","), nil
	default:
		return "", fmt.Errorf("unsupported field type %s", v.Type())
	}
}
