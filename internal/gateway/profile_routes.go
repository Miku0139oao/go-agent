package gateway

import (
	"context"
	"errors"
	"sort"
	"strings"

	"go.mau.fi/whatsmeow/types"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// ErrRouteUnmatched reports that the chat matched no enabled profile route and
// the unmatched policy is "deny": the message is dropped without a reply (the
// router logs a warning). It is deliberately distinct from ErrProfileUnavailable
// so an unmatched chat never gets the "profile unavailable" notice meant for a
// broken route.
var ErrRouteUnmatched = errors.New("no profile route matches this chat")

// ErrProfileUnavailable wraps every failure to serve a matched route: the
// profile home is missing, locked by another process, over capacity, has no
// sandbox, or failed to load. The router never falls back to the primary home;
// it logs the cause and tells the chat, rate-limited, to contact the operator.
var ErrProfileUnavailable = errors.New("the routed profile is unavailable")

// profileCommandsNeedingResources lists the slash commands that must resolve a
// profile before they run (§3.6). Everything else — /stop, /steer, /help,
// /yolo, /effort and the approval replies — answers immediately, even while a
// profile is cold-loading or unavailable.
var profileCommandsNeedingResources = map[string]bool{
	"/status":   true,
	"/model":    true,
	"/new":      true,
	"/reset":    true,
	"/compress": true,
	"/skills":   true,
	"/memory":   true,
	"/mcp":      true,
	"/skill":    true,
	"/btw":      true,
	"/clear":    true,
	"/undo":     true,
	"/export":   true,
	"/retry":    true,
}

// commandNeedsProfileResources reports whether the slash command (lowercased,
// with leading slash) must resolve its chat's profile first.
func commandNeedsProfileResources(cmd string) bool {
	return profileCommandsNeedingResources[strings.ToLower(strings.TrimSpace(cmd))]
}

// RouteIdentity is one inbound event's routing identity (§3.1): the platform
// plus candidate IDs for the chat and the sender, most actual first. Adapters
// fill IncomingMessage.RouteChatIDs/RouteUserIDs at the event site, where the
// LID store and SenderAlt are still available; the Router falls back to
// Target.ChatID/Target.UserID when a candidate list is empty.
type RouteIdentity struct {
	Platform string
	ChatIDs  []string
	UserIDs  []string
}

// ProfileResolver resolves a chat identity to the resources of the profile
// that should serve it. The gateway never owns route strings or profile
// loading; it calls the resolver before ensureRunner and holds the returned
// lease for the whole message (including its turn).
type ProfileResolver interface {
	// ForChat returns the resources for id and a release function for the
	// lease. A nil resources with a nil error means no route matched and the
	// caller applies its unmatched policy; a non-nil error is already the
	// user-facing classification (unavailable, locked, ...).
	ForChat(ctx context.Context, id RouteIdentity) (res *Resources, release func(), err error)
}

// RouteIdentityFromMessage builds the routing identity for one inbound
// message from the adapter's route candidates, falling back to the message
// target when an adapter supplied none.
func RouteIdentityFromMessage(platform string, msg IncomingMessage) RouteIdentity {
	id := RouteIdentity{Platform: strings.TrimSpace(platform)}
	if id.Platform == "" {
		id.Platform = strings.TrimSpace(msg.Target.Platform)
	}
	id.ChatIDs = trimRouteIDs(msg.RouteChatIDs)
	if len(id.ChatIDs) == 0 {
		if chat := strings.TrimSpace(msg.Target.ChatID); chat != "" {
			id.ChatIDs = []string{chat}
		}
	}
	id.UserIDs = trimRouteIDs(msg.RouteUserIDs)
	if len(id.UserIDs) == 0 {
		if user := strings.TrimSpace(msg.Target.UserID); user != "" {
			id.UserIDs = []string{user}
		}
	}
	return id
}

// trimRouteIDs trims and drops empty candidate IDs, preserving order.
func trimRouteIDs(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// routeKind classifies one compiled discriminator value. The namespace rules
// (§3.2) live here: a bare number or phone JID route only matches phone
// (PN) candidates, a @lid route only LID candidates, and any other server
// (groups, broadcasts, newsletters) matches exactly.
type routeKind int

const (
	// routeNever marks a value that can never match (defensive: validation
	// rejects these at gateway startup).
	routeNever routeKind = iota
	// routePhone matches phone-number (s.whatsapp.net) candidates, including
	// bare-digit routes. LID digits never count as phone numbers.
	routePhone
	// routeLID matches LID (@lid) candidates.
	routeLID
	// routeExact matches user and server exactly (groups, broadcasts, ...).
	routeExact
	// routeDiscord matches a Discord ID string exactly.
	routeDiscord
)

// compiledRoute is one enabled route in matching form.
type compiledRoute struct {
	platform string
	profile  string
	// user is true for user_id routes, false for chat_id routes.
	user  bool
	kind  routeKind
	jid   types.JID // routePhone / routeLID / routeExact
	text  string    // routeDiscord
	order int       // declaration order, the stable tie-break
}

// specificity is §3.4's rank: a user route (16) outranks a chat route (4).
func (r compiledRoute) specificity() int {
	if r.user {
		return 16
	}
	return 4
}

// matches reports whether one candidate ID satisfies the route.
func (r compiledRoute) matches(candidate string) bool {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false
	}
	if r.kind == routeDiscord {
		return candidate == r.text
	}
	cand, ok := normalizeWhatsAppJID(candidate)
	if !ok {
		return false
	}
	switch r.kind {
	case routePhone:
		return isPhoneJID(cand) && cand.User == r.jid.User
	case routeLID:
		return cand.Server == types.HiddenUserServer && cand.User == r.jid.User
	case routeExact:
		return sameJID(cand, r.jid)
	default:
		return false
	}
}

// matchesAny reports whether any candidate satisfies the route.
func (r compiledRoute) matchesAny(candidates []string) bool {
	for _, candidate := range candidates {
		if r.matches(candidate) {
			return true
		}
	}
	return false
}

// ProfileRouteTable is the immutable, compiled route table for one gateway
// process. It is built once at startup; a nil table matches nothing.
type ProfileRouteTable struct {
	entries     []compiledRoute
	onUnmatched string
}

// NewProfileRouteTable compiles the enabled routes. Disabled and unparseable
// routes are skipped (validation reports the latter at startup). Entries are
// ordered by specificity, then by declaration order.
func NewProfileRouteTable(routes []config.ProfileRoute, onUnmatched string) *ProfileRouteTable {
	table := &ProfileRouteTable{onUnmatched: strings.ToLower(strings.TrimSpace(onUnmatched))}
	if table.onUnmatched == "" {
		table.onUnmatched = config.OnUnmatchedDeny
	}
	for _, route := range routes {
		if !route.IsEnabled() {
			continue
		}
		platform := strings.ToLower(strings.TrimSpace(route.Platform))
		if platform != config.PlatformWhatsApp && platform != config.PlatformDiscord {
			continue
		}
		entry := compiledRoute{
			platform: platform,
			profile:  strings.TrimSpace(route.Profile),
			user:     route.UserID != "",
			order:    len(table.entries),
		}
		raw := string(route.ChatID)
		if entry.user {
			raw = string(route.UserID)
		}
		raw = strings.TrimSpace(raw)
		if raw == "" || entry.profile == "" {
			continue
		}
		if platform == config.PlatformDiscord {
			entry.kind = routeDiscord
			entry.text = raw
		} else {
			entry.kind, entry.jid = compileWhatsAppRouteID(raw)
		}
		table.entries = append(table.entries, entry)
	}
	sort.SliceStable(table.entries, func(i, j int) bool {
		return table.entries[i].specificity() > table.entries[j].specificity()
	})
	return table
}

// compileWhatsAppRouteID classifies one configured WhatsApp route value.
func compileWhatsAppRouteID(raw string) (routeKind, types.JID) {
	if !strings.Contains(raw, "@") {
		// Bare digits are a phone number; anything else can never match.
		jid, ok := normalizeWhatsAppJID(raw)
		if !ok || !numericUser(jid.User) {
			return routeNever, types.JID{}
		}
		return routePhone, jid
	}
	jid, ok := normalizeWhatsAppJID(raw)
	if !ok {
		return routeNever, types.JID{}
	}
	switch jid.Server {
	case types.DefaultUserServer:
		if !numericUser(jid.User) {
			return routeNever, types.JID{}
		}
		return routePhone, jid
	case types.HiddenUserServer:
		return routeLID, jid
	default:
		// Groups, broadcasts, newsletters and anything else match exactly;
		// they are never expanded into member identities.
		return routeExact, jid
	}
}

// Match returns the profile of the most specific enabled route the identity
// satisfies. Declaration order breaks ties; a nil table never matches.
func (t *ProfileRouteTable) Match(id RouteIdentity) (profile string, ok bool) {
	if t == nil || len(t.entries) == 0 {
		return "", false
	}
	platform := strings.ToLower(strings.TrimSpace(id.Platform))
	for _, entry := range t.entries {
		if entry.platform != platform {
			continue
		}
		candidates := id.ChatIDs
		if entry.user {
			candidates = id.UserIDs
		}
		if entry.matchesAny(candidates) {
			return entry.profile, true
		}
	}
	return "", false
}

// HasEnabled reports whether the table has any enabled route.
func (t *ProfileRouteTable) HasEnabled() bool {
	return t != nil && len(t.entries) > 0
}

// RouteCount returns the number of enabled compiled routes.
func (t *ProfileRouteTable) RouteCount() int {
	if t == nil {
		return 0
	}
	return len(t.entries)
}

// OnUnmatched returns the unmatched-chat policy ("deny" or "primary").
func (t *ProfileRouteTable) OnUnmatched() string {
	if t == nil || t.onUnmatched == "" {
		return config.OnUnmatchedDeny
	}
	return t.onUnmatched
}
