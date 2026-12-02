package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Profile routing (§2): a gateway process can serve several profile homes.
// The base home's config carries the route table; a chat matches at most one
// enabled route, and a route selects the profile whose runtime serves it.
// Everything here is inert until the gateway resolves routes.

const (
	// OnUnmatchedDeny drops a message whose chat matches no enabled route.
	OnUnmatchedDeny = "deny"
	// OnUnmatchedPrimary sends unmatched chats back to the primary home
	// (Hermes-style fallback).
	OnUnmatchedPrimary = "primary"

	// PlatformWhatsApp and PlatformDiscord are the only route platforms.
	PlatformWhatsApp = "whatsapp"
	PlatformDiscord  = "discord"

	// DefaultIdleTimeoutMinutes is the scale_to_zero idle timeout; 0 (set
	// explicitly) means profiles are never unloaded.
	DefaultIdleTimeoutMinutes = 15
	// DefaultMaxResidentProfiles bounds how many profile runtimes stay loaded.
	DefaultMaxResidentProfiles = 4
	// MinResidentProfiles and MaxResidentProfiles bound max_resident_profiles.
	MinResidentProfiles = 1
	MaxResidentProfiles = 16
	// MaxProfileRoutes bounds the route table.
	MaxProfileRoutes = 256

	// maxRouteIDLen bounds one route discriminator value.
	maxRouteIDLen = 128

	// routeNameHint documents the recommended route name shape; names are
	// only required to be non-empty and unique.
	routeNameHint = "a slug like owner-whatsapp"
)

var routeNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ProfileRoutingConfig tunes route resolution.
type ProfileRoutingConfig struct {
	// OnUnmatched is "deny" (the default when enabled routes exist) or
	// "primary". Without enabled routes it has no effect.
	OnUnmatched string `yaml:"on_unmatched"`
	// AllowLocalUnsandboxedProfiles lets a routed profile run with the local
	// exec backend. Off by default: the profile shares the host process, and
	// local terminal/process tools can read the primary home's credentials.
	AllowLocalUnsandboxedProfiles bool `yaml:"allow_local_unsandboxed_profiles"`
}

// RouteID is a route discriminator value (a platform chat or user ID). YAML
// scalars of type string or integer are accepted; every other type is
// recorded as a parse error that never matches, so one bad entry cannot make
// every CLI command fail to load the config.
type RouteID string

// String returns the ID as written.
func (id RouteID) String() string { return string(id) }

// ProfileRoute maps one chat or user on one platform to a profile home.
type ProfileRoute struct {
	Name     string  `yaml:"name"`
	Platform string  `yaml:"platform"`
	Profile  string  `yaml:"profile"`
	ChatID   RouteID `yaml:"chat_id,omitempty"`
	UserID   RouteID `yaml:"user_id,omitempty"`
	Enabled  *bool   `yaml:"enabled,omitempty"`

	// parseErrs records decode problems (a non-scalar chat_id, control
	// characters, over-long values). They do not fail config.Load; gateway
	// startup turns them into a fatal validation error.
	parseErrs []string
}

// UnmarshalYAML decodes a route, accepting string or integer discriminators
// and recording other shapes in parseErrs instead of failing the load.
func (r *ProfileRoute) UnmarshalYAML(node *yaml.Node) error {
	type rawRoute struct {
		Name     string    `yaml:"name"`
		Platform string    `yaml:"platform"`
		Profile  string    `yaml:"profile"`
		ChatID   yaml.Node `yaml:"chat_id"`
		UserID   yaml.Node `yaml:"user_id"`
		Enabled  *bool     `yaml:"enabled"`
	}
	var raw rawRoute
	if err := node.Decode(&raw); err != nil {
		return err
	}
	*r = ProfileRoute{
		Name:     strings.TrimSpace(raw.Name),
		Platform: strings.TrimSpace(raw.Platform),
		Profile:  strings.TrimSpace(raw.Profile),
		Enabled:  raw.Enabled,
	}
	var errs []string
	if v, err := decodeRouteID(&raw.ChatID); err != nil {
		errs = append(errs, "chat_id: "+err.Error())
	} else {
		r.ChatID = v
	}
	if v, err := decodeRouteID(&raw.UserID); err != nil {
		errs = append(errs, "user_id: "+err.Error())
	} else {
		r.UserID = v
	}
	r.parseErrs = errs
	return nil
}

// decodeRouteID extracts one discriminator from its YAML node.
func decodeRouteID(n *yaml.Node) (RouteID, error) {
	if n == nil || n.Kind == 0 {
		return "", nil
	}
	switch n.Kind {
	case yaml.ScalarNode:
		switch n.Tag {
		case "!!null":
			return "", nil
		case "!!str", "!!int":
			value := strings.TrimSpace(n.Value)
			if value == "" {
				return "", nil
			}
			if len(value) > maxRouteIDLen {
				return "", fmt.Errorf("value is %d characters, the limit is %d", len(value), maxRouteIDLen)
			}
			for _, c := range value {
				if c == 0 || (unicode.IsControl(c) && c != '\t') {
					return "", fmt.Errorf("value contains a control character")
				}
			}
			return RouteID(value), nil
		default:
			return "", fmt.Errorf("value %q is a %s, not a string or integer", n.Value, n.Tag)
		}
	default:
		return "", fmt.Errorf("value must be a string or integer scalar, not a %s", yamlKindName(n.Kind))
	}
}

// yamlKindName names a YAML node kind for error messages.
func yamlKindName(kind yaml.Kind) string {
	switch kind {
	case yaml.DocumentNode:
		return "document"
	case yaml.SequenceNode:
		return "sequence"
	case yaml.MappingNode:
		return "map"
	case yaml.AliasNode:
		return "alias"
	case yaml.ScalarNode:
		return "scalar"
	default:
		return "unknown value"
	}
}

// IsEnabled reports whether the route participates in matching; an unset
// enabled means true.
func (r ProfileRoute) IsEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// ParseErrors returns the decode problems recorded for this route.
func (r ProfileRoute) ParseErrors() []string {
	return append([]string(nil), r.parseErrs...)
}

// ScaleToZeroConfig tunes lazy profile loading and idle unloading.
type ScaleToZeroConfig struct {
	// IdleTimeoutMinutes unloads a profile after this many idle minutes. An
	// absent key means DefaultIdleTimeoutMinutes; an explicit 0 means
	// profiles are never unloaded.
	IdleTimeoutMinutes int `yaml:"idle_timeout_minutes"`
	// MaxResidentProfiles caps resident profile runtimes
	// (MinResidentProfiles..MaxResidentProfiles; zero selects the default).
	MaxResidentProfiles int `yaml:"max_resident_profiles"`

	// idleTimeoutSet records whether idle_timeout_minutes was present, so an
	// explicit 0 (never unload) differs from the absent key (default).
	idleTimeoutSet bool
}

// UnmarshalYAML decodes the block while recording whether the idle timeout was
// set explicitly.
func (c *ScaleToZeroConfig) UnmarshalYAML(node *yaml.Node) error {
	type rawScale struct {
		IdleTimeoutMinutes  *int `yaml:"idle_timeout_minutes"`
		MaxResidentProfiles int  `yaml:"max_resident_profiles"`
	}
	var raw rawScale
	if err := node.Decode(&raw); err != nil {
		return err
	}
	c.MaxResidentProfiles = raw.MaxResidentProfiles
	if raw.IdleTimeoutMinutes != nil {
		c.IdleTimeoutMinutes = *raw.IdleTimeoutMinutes
		c.idleTimeoutSet = true
	} else {
		c.IdleTimeoutMinutes = 0
		c.idleTimeoutSet = false
	}
	return nil
}

// EffectiveIdleTimeout returns the configured idle timeout. An absent key
// selects DefaultIdleTimeoutMinutes; an explicit 0 means profiles are never
// unloaded (zero duration). Validation rejects negative values.
func (c ScaleToZeroConfig) EffectiveIdleTimeout() time.Duration {
	if !c.idleTimeoutSet {
		return DefaultIdleTimeoutMinutes * time.Minute
	}
	if c.IdleTimeoutMinutes <= 0 {
		return 0
	}
	return time.Duration(c.IdleTimeoutMinutes) * time.Minute
}

// EffectiveMaxResident returns the configured resident profile cap, with the
// default applied.
func (c ScaleToZeroConfig) EffectiveMaxResident() int {
	if c.MaxResidentProfiles == 0 {
		return DefaultMaxResidentProfiles
	}
	return c.MaxResidentProfiles
}

// MultiplexProfilesEnabled reports whether profile routing is on. Unset means
// on; an explicit false is the operator's kill switch and disables every
// route.
func (g *GatewayConfig) MultiplexProfilesEnabled() bool {
	return g == nil || g.MultiplexProfiles == nil || *g.MultiplexProfiles
}

// EffectiveOnUnmatched returns the unmatched-chat policy: the configured
// value, or deny when unset.
func (c ProfileRoutingConfig) EffectiveOnUnmatched() string {
	switch v := strings.ToLower(strings.TrimSpace(c.OnUnmatched)); v {
	case "":
		return OnUnmatchedDeny
	default:
		return v
	}
}

// ValidateProfileRoutes is the gateway-startup validation for the route table
// (§2.3). Decode problems recorded at load time become errors here; malformed
// tables are fatal so a bad route cannot silently reroute chats. It does not
// check that profile homes exist — a missing home only invalidates its own
// route at match time (see ProfileRouteHomesMissing).
func ValidateProfileRoutes(baseHome string, routes []ProfileRoute) error {
	if len(routes) > MaxProfileRoutes {
		return fmt.Errorf("config: %d profile routes exceed the %d-route limit", len(routes), MaxProfileRoutes)
	}
	names := make(map[string]bool, len(routes))
	enabled := make(map[string]bool, len(routes))
	for i, route := range routes {
		label := route.Name
		if label == "" {
			label = fmt.Sprintf("#%d", i+1)
		}
		if route.Name == "" {
			return fmt.Errorf("config: profile route %s: name is required", label)
		}
		if !routeNamePattern.MatchString(route.Name) {
			return fmt.Errorf("config: profile route %q: invalid name (want %s)", route.Name, routeNameHint)
		}
		if names[route.Name] {
			return fmt.Errorf("config: profile route name %q is used more than once", route.Name)
		}
		names[route.Name] = true
		if errs := route.ParseErrors(); len(errs) > 0 {
			return fmt.Errorf("config: profile route %q: %s", route.Name, strings.Join(errs, "; "))
		}
		switch platform := strings.ToLower(strings.TrimSpace(route.Platform)); platform {
		case PlatformWhatsApp, PlatformDiscord:
		case "":
			return fmt.Errorf("config: profile route %q: platform is required", route.Name)
		default:
			return fmt.Errorf("config: profile route %q: unsupported platform %q (want whatsapp or discord)", route.Name, route.Platform)
		}
		if err := ValidateProfileName(route.Profile); err != nil {
			return fmt.Errorf("config: profile route %q: %w", route.Name, err)
		}
		hasChat := route.ChatID != ""
		hasUser := route.UserID != ""
		if hasChat == hasUser {
			return fmt.Errorf("config: profile route %q: exactly one of chat_id or user_id is required", route.Name)
		}
		if !route.IsEnabled() {
			continue
		}
		field, value := "chat", route.ChatID
		if hasUser {
			field, value = "user", route.UserID
		}
		key := strings.ToLower(strings.TrimSpace(route.Platform)) + "\x00" + field + "\x00" + string(value)
		if enabled[key] {
			return fmt.Errorf("config: profile route %q duplicates an enabled route for the same %s_id %q", route.Name, field, value)
		}
		enabled[key] = true
	}
	return nil
}

// ProfileRouteHomesMissing returns one human-readable line per route whose
// profile home does not exist (or is not a directory). Startup logs these and
// keeps running: the route fails closed at match time.
func ProfileRouteHomesMissing(baseHome string, routes []ProfileRoute) []string {
	var missing []string
	for _, route := range routes {
		if !route.IsEnabled() {
			continue
		}
		name := strings.TrimSpace(route.Profile)
		if name == "" {
			continue
		}
		if err := ValidateProfileName(name); err != nil {
			missing = append(missing, fmt.Sprintf("route %q: %v", route.Name, err))
			continue
		}
		if name == DefaultProfileName {
			continue
		}
		home := filepath.Join(baseHome, ProfilesDirName, name)
		info, err := os.Stat(home)
		if err != nil || !info.IsDir() {
			missing = append(missing, fmt.Sprintf("route %q: profile home %s is missing; the route will fail closed", route.Name, home))
		}
	}
	return missing
}

// ValidateProfileRouting validates the unmatched policy and scale_to_zero
// bounds. Like ValidateProfileRoutes it is called only by gateway start.
func ValidateProfileRouting(gw GatewayConfig) error {
	switch v := strings.ToLower(strings.TrimSpace(gw.ProfileRouting.OnUnmatched)); v {
	case "", OnUnmatchedDeny, OnUnmatchedPrimary:
	default:
		return fmt.Errorf("config: gateway.profile_routing.on_unmatched = %q (want deny or primary)", gw.ProfileRouting.OnUnmatched)
	}
	if gw.ScaleToZero.IdleTimeoutMinutes < 0 {
		return fmt.Errorf("config: gateway.scale_to_zero.idle_timeout_minutes = %d (must be >= 0)", gw.ScaleToZero.IdleTimeoutMinutes)
	}
	if n := gw.ScaleToZero.MaxResidentProfiles; n != 0 && (n < MinResidentProfiles || n > MaxResidentProfiles) {
		return fmt.Errorf("config: gateway.scale_to_zero.max_resident_profiles = %d (want %d..%d)",
			n, MinResidentProfiles, MaxResidentProfiles)
	}
	return nil
}
