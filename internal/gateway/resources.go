package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/hooks"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// primaryProfileName is the name of the primary home's resources. Every chat
// that is not routed to a profile is served by them, and it is the profile
// usage rows of unrouted work are attributed to.
const primaryProfileName = "default"

// Resources is everything one home's runtime contributes to the gateway chats
// it serves: its configuration, stores, workspace and tool plumbing. The
// primary Router holds exactly one (Name "default"). A routed profile supplies
// its own, so that chat's sessions, skills, memory and usage records live in
// that profile's home instead of the primary one, and its turns run in that
// home's workspace.
type Resources struct {
	// Name identifies the home ("default" for the primary one). It is written
	// to usage rows as the profile.
	Name string
	// Config is the home's runtime configuration.
	Config *config.Config
	// Paths locates the home's files (soul, memories, skills, tmp).
	Paths config.Paths
	// Store persists sessions, messages and usage for this home.
	Store *store.Store
	// Memory provides the frozen MEMORY.md/USER.md snapshots.
	Memory *memory.Store
	// ReviewMemory, when non-nil, backs the background reviewer's memory tool.
	ReviewMemory tools.MemoryStore
	// SkillsLoader discovers skills on disk.
	SkillsLoader *skills.Loader
	// SkillsManager enables skill creation and patching tools.
	SkillsManager *skills.Manager
	// ReviewSkills, when non-nil, replaces SkillsManager for the background
	// reviewer.
	ReviewSkills *skills.Manager
	// WorkingDir roots the filesystem, terminal and media tools.
	WorkingDir string
	// ExtraTools are added to every session's registry (MCP tools, ...).
	ExtraTools []tools.Tool
	// ProviderFactory constructs a provider for a provider kind and model.
	// When nil the router builds providers from Config (primary only).
	ProviderFactory func(providerKind, model string) (llm.Provider, error)
	// BTWProvider, when non-nil, backs /btw with a dedicated provider.
	BTWProvider llm.Provider
	// BTWModel overrides the /btw model; empty uses the session/main model.
	BTWModel string
	// TypingInterval is how often SendTyping is called during a turn. A
	// non-positive value selects DefaultTypingInterval.
	TypingInterval time.Duration
	// StreamEditInterval throttles edits of the live progress message. A
	// non-positive value selects DefaultStreamEditInterval.
	StreamEditInterval time.Duration
	// Backend, when non-nil, routes terminal and run_go execution through a
	// sandbox such as Docker.
	Backend tools.ExecBackend
	// Env supplies the runtime environment to spawned tools.
	Env tools.EnvResolver
	// Hooks runs lifecycle hooks for every session's tool calls. Optional.
	Hooks *hooks.Runner
	// SessionSearcher, when non-nil, upgrades session_search to hybrid recall.
	SessionSearcher tools.SessionSearcher
	// MCP backs /mcp and the MCP tools. Optional; the router never closes it
	// (the runtime owns it).
	MCP MCPInspector
	// Logger receives non-fatal diagnostics. Optional.
	Logger *slog.Logger
}

// ProfileName is the name usage rows of this home are attributed to; a
// zero-value Resources counts as the primary home.
func (r *Resources) ProfileName() string {
	if r == nil || r.Name == "" {
		return primaryProfileName
	}
	return r.Name
}

// RouterConfig configures a Router: the primary home's Resources plus the
// primary-only delivery store and the optional profile resolver.
type RouterConfig struct {
	Resources
	// DeliveryStore persists outbox rows and inbound cursors. It defaults to
	// Resources.Store. Only the primary home ever holds outbox data, so a
	// routed profile's store never receives any.
	DeliveryStore *store.Store
	// Profiles resolves each inbound message to the profile that serves its
	// chat. Nil means profile routing is off (every chat is primary), which is
	// also what a gateway with no profile_routes configures.
	Profiles ProfileResolver
}

// resourcesFor returns the home bound to a chat, falling back to the primary
// resources for chats built before binding or zero-value chats in tests.
func (r *Router) resourcesFor(ch *chatState) *Resources {
	if ch != nil && ch.resources != nil {
		return ch.resources
	}
	return &r.primary
}

// configFor returns the resolved home's configuration with a defaults
// fallback, so a zero-value Router still works in tests.
func (r *Router) configFor(res *Resources) *config.Config {
	if res != nil && res.Config != nil {
		return res.Config
	}
	return config.DefaultConfig()
}

// factoryFor returns the provider factory for a home: the home's own when it
// carries one, the router's primary default otherwise.
func (r *Router) factoryFor(res *Resources) func(providerKind, model string) (llm.Provider, error) {
	if res != nil && res.ProviderFactory != nil {
		return res.ProviderFactory
	}
	if res == nil || res.ProfileName() == primaryProfileName {
		return r.factory
	}
	return func(providerKind, _ string) (llm.Provider, error) {
		return r.buildProvider(res, providerKind)
	}
}

// bindResources points the chat at res and rebuilds the per-home plumbing that
// depends on it: the approval guard (seeded from the home's approval mode,
// with a ceiling for every non-primary home) and its process manager. The chat
// must not be reachable by other goroutines yet, or ch.mu must be held; a
// rebind of a live chat retires the old runner first, which is the caller's
// job.
func (r *Router) bindResources(ch *chatState, res *Resources) {
	if ch == nil || res == nil {
		return
	}
	ch.resources = res
	ch.profileName = res.ProfileName()
	profileName := ch.profileName
	ch.profile.Store(&profileName)
	cfg := r.configFor(res)
	mode := approvalModeFromConfig(cfg.ApprovalMode)
	guard := tools.NewCommandGuard(mode, tools.ApprovalFunc(
		func(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
			adapter, ok := r.Adapter(ch.platform)
			if !ok {
				return tools.DecisionDeny, fmt.Errorf("no adapter registered for platform %q", ch.platform)
			}
			target := ch.currentTarget()
			if strings.TrimSpace(target.Platform) == "" {
				target.Platform = ch.platform
			}
			if strings.TrimSpace(target.ChatID) == "" {
				target.ChatID = ch.chatID
			}
			return adapter.RequestApproval(ctx, target, req)
		}))
	if res.ProfileName() != primaryProfileName {
		// A profile home's configured approval mode is the ceiling: the chat
		// may narrow the mode (/yolo off/ask/deny) but never widen it past
		// what the profile's own configuration allows. The primary home has
		// no ceiling.
		guard.SetModeCeiling(mode)
	}
	if cfg.Security.NetworkOff() {
		guard.SetDenyNetwork(true)
	}
	guard.SetDenyCommands(cfg.Security.DenyCommands)
	guard.SetAllowCommands(cfg.Security.AllowCommands)
	guard.SetAllowGoCode(cfg.Security.AllowGoCode)
	guard.SetAllowGoRisks(cfg.Security.AllowGoRisks)
	ch.guard = guard
	ch.procMgr = tools.NewProcessManager(res.WorkingDir, guard)
}
