// Package mcpserve implements the guest-facing MCP server behind
// `go-agent mcp serve`: a single read-only tool, guest_ask, that a shop
// website's backend calls on behalf of anonymous visitors.
//
// The server is deliberately small and defensive. It is stateless at the MCP
// layer (no Mcp-Session-Id); conversation continuity comes from the caller
// passing back a conversation_id that the server mints and binds to
// (client token, guest id). All identity arrives in HTTP headers, every
// request is authenticated with a per-client bearer token, and usage is
// bounded three ways: per-visitor daily quota (persisted), per-visitor rate
// and concurrency (in memory), and a global daily quota plus concurrency cap.
package mcpserve

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// Defaults mirror the documented config defaults; zero config values select
// them. A negative day/minute limit disables that limit.
const (
	DefaultListen             = "127.0.0.1:8071"
	DefaultPerGuestPerDay     = 20
	DefaultPerGuestPerMinute  = 10
	DefaultGlobalPerDay       = 200
	DefaultPerGuestConcurrent = 1
	// DefaultProConcurrency lets paid ("pro") members run more than one turn
	// at the same time while free members and anonymous visitors stay at
	// PerGuestConcurrency.
	DefaultProConcurrency = 3
	// DefaultGlobalConcurrent is at least DefaultProConcurrency plus a slot
	// for another visitor, so one Pro member's full cap is usable out of the
	// box. The global cap always bounds every plan.
	DefaultGlobalConcurrent = 4
	DefaultTimeoutSeconds   = 240
	DefaultMaxIterations    = 10
	DefaultMemoryMessages   = 20
	DefaultMemoryChars      = 8000
	DefaultMemoryIdleHours  = 24
	DefaultMaxMessageChars  = 4000
	// DefaultWebUICacheSeconds caches a successful identity-only session check
	// so every message does not pay an extra round trip to the site.
	DefaultWebUICacheSeconds = 60
	// DefaultWebUIAnonymousPerDay is the default daily message quota for
	// anonymous web UI visitors: barely enough to try the page.
	DefaultWebUIAnonymousPerDay = 3
	// DefaultWebUIPerIPPerMinute bounds one client address's pre-identity
	// session-check traffic. It is more generous than the per-visitor minute
	// limit because a household, school or carrier NAT shares one address.
	DefaultWebUIPerIPPerMinute = 60
	// DefaultWebUIClientIPHeader is the proxy header carrying the visitor
	// address; it is trusted only over a loopback connection.
	DefaultWebUIClientIPHeader = "X-Forwarded-For"
	// DefaultWebUIInternalURL is the co-located integrating site's internal
	// event sink for feedback and hot-question forwarding.
	DefaultWebUIInternalURL = "http://127.0.0.1:18080"
	// DefaultWebUIInternalTokenEnv names the environment variable carrying the
	// machine token for the internal endpoints.
	DefaultWebUIInternalTokenEnv = "TOS_INTERNAL_TOKEN"
)

// Limits bounds guest usage. A negative day/minute value disables that
// limit; a negative concurrency value disables that semaphore.
type Limits struct {
	PerGuestPerDay      int
	PerGuestPerMinute   int
	GlobalPerDay        int
	PerGuestConcurrency int
	// ProConcurrency replaces PerGuestConcurrency for signed-in members on the
	// site's "pro" plan. Zero derives from PerGuestConcurrency (see
	// resolveProConcurrency): it inherits a disabled or higher
	// PerGuestConcurrency and otherwise takes DefaultProConcurrency. Negative
	// disables the Pro per-visitor cap (unlimited; still bounded by
	// GlobalConcurrency).
	ProConcurrency    int
	GlobalConcurrency int
}

// resolveProConcurrency picks the effective Pro per-visitor concurrency cap.
// A non-zero pro override wins (negative disables the cap). An unset pro never
// leaves Pro members stricter than other visitors: it inherits a disabled
// (<= 0) or raised per_guest_concurrency, and otherwise takes
// DefaultProConcurrency.
func resolveProConcurrency(perGuest, pro int) int {
	if pro != 0 {
		return pro
	}
	if perGuest <= 0 || perGuest > DefaultProConcurrency {
		return perGuest
	}
	return DefaultProConcurrency
}

// TurnLimits bounds a single guest turn.
type TurnLimits struct {
	Timeout       time.Duration
	MaxIterations int
}

// MemoryLimits bounds the history a guest turn sees. The active window keeps
// at most MaxMessages messages and MaxChars characters of message content;
// trimming always happens on whole user-turn boundaries and always keeps the
// newest turn. A conversation untouched for IdleReset starts fresh (same
// conversation_id, new session); IdleReset <= 0 disables the idle reset.
type MemoryLimits struct {
	MaxMessages int
	MaxChars    int
	IdleReset   time.Duration
}

// WebUISettings is the normalized browser-UI API configuration. The API is
// served on the same listener as the MCP endpoint and is off by default; the
// page that calls it is owned by the integrating site.
type WebUISettings struct {
	Enabled         bool
	LoginURL        string
	AllowAnonymous  bool
	AnonymousPerDay int
	MemberPerDay    int
	// AnonymousPerIPPerDay and MemberPerIPPerDay cap requests per client IP
	// per UTC day, independent of the visitor cookie and of accounts; 0
	// disables the cap.
	AnonymousPerIPPerDay int
	MemberPerIPPerDay    int
	// IPPerMinute bounds one client address's pre-identity session-check
	// traffic (default 60; <= 0 disables).
	IPPerMinute int
	// ClientIPHeader names the proxy header carrying the visitor address
	// (default X-Forwarded-For). Only honoured when the connection arrives
	// over loopback, i.e. from the local reverse proxy.
	ClientIPHeader string
	// AllowAnonymousPlayground lets visitors without a session run tools on
	// the service credentials. Off by default (fail closed).
	AllowAnonymousPlayground bool
	// InternalURL is the integrating site's internal event sink (its
	// /internal/* endpoints). Defaults to DefaultWebUIInternalURL.
	InternalURL string
	// InternalTokenEnv names the environment variable holding the machine
	// token for the internal endpoints (default DefaultWebUIInternalTokenEnv).
	InternalTokenEnv string
	// InternalToken is the machine token itself, resolved by the caller at
	// startup from InternalTokenEnv. Empty disables feedback and
	// hot-question forwarding.
	InternalToken string
	Auth          WebUIAuthSettings
}

// WebUIAuthSettings verifies the integrating site's session cookie by
// forwarding it to CheckURL.
type WebUIAuthSettings struct {
	CheckURL      string
	Cookies       []string
	UserIDField   string
	NameField     string
	MCPTokenField string
	// RoleField names the JSON field carrying the account role (default
	// "role"). The admin debug endpoint requires "admin".
	RoleField string
	// ExpiryField names the JSON field carrying the MCP token's RFC 3339
	// expiry; it bounds the identity cache for token-bearing checks.
	ExpiryField string
	// Cache is the lifetime of a successful identity-only check (0 disables).
	// Token-bearing checks use min(expiry - 30s, Cache) when an expiry is
	// present, or Cache when it is not.
	Cache time.Duration
}

// Settings is the normalized runtime configuration derived from
// config.MCPServeConfig.
type Settings struct {
	Listen          string
	AllowExternal   bool
	Limits          Limits
	Turn            TurnLimits
	Memory          MemoryLimits
	MaxMessageChars int
	WebUI           WebUISettings
}

// SettingsFrom fills every unset field with its default. Negative day,
// minute and concurrency limits are preserved (they disable the limit).
func SettingsFrom(c config.MCPServeConfig) Settings {
	perGuestConcurrency := defaultInt(c.Limits.PerGuestConcurrency, DefaultPerGuestConcurrent)
	s := Settings{
		Listen:        strings.TrimSpace(c.Listen),
		AllowExternal: c.AllowExternal,
		Limits: Limits{
			PerGuestPerDay:      defaultInt(c.Limits.PerGuestPerDay, DefaultPerGuestPerDay),
			PerGuestPerMinute:   defaultInt(c.Limits.PerGuestPerMinute, DefaultPerGuestPerMinute),
			GlobalPerDay:        defaultInt(c.Limits.GlobalPerDay, DefaultGlobalPerDay),
			PerGuestConcurrency: perGuestConcurrency,
			ProConcurrency:      resolveProConcurrency(perGuestConcurrency, c.Limits.ProConcurrency),
			GlobalConcurrency:   defaultInt(c.Limits.GlobalConcurrency, DefaultGlobalConcurrent),
		},
		MaxMessageChars: defaultInt(c.MaxMessageChars, DefaultMaxMessageChars),
	}
	if s.Listen == "" {
		s.Listen = DefaultListen
	}
	timeout := defaultInt(c.Turn.TimeoutSeconds, DefaultTimeoutSeconds)
	if timeout < 1 {
		timeout = DefaultTimeoutSeconds
	}
	iterations := defaultInt(c.Turn.MaxIterations, DefaultMaxIterations)
	if iterations < 1 {
		iterations = DefaultMaxIterations
	}
	s.Turn = TurnLimits{Timeout: time.Duration(timeout) * time.Second, MaxIterations: iterations}
	s.Memory = MemoryLimits{
		MaxMessages: defaultInt(c.Memory.MaxMessages, DefaultMemoryMessages),
		MaxChars:    defaultInt(c.Memory.MaxChars, DefaultMemoryChars),
	}
	// 0 (unset) takes the 24h default; a negative value disables the idle
	// reset, so long-lived conversations are never cut over on time.
	idle := defaultInt(c.Memory.IdleResetHours, DefaultMemoryIdleHours)
	if idle > 0 {
		s.Memory.IdleReset = time.Duration(idle) * time.Hour
	}
	web := c.WebUI
	auth := web.Auth
	cache := time.Duration(defaultInt(auth.CacheSeconds, DefaultWebUICacheSeconds)) * time.Second
	if auth.CacheSeconds < 0 {
		cache = 0
	}
	cookies := make([]string, 0, len(auth.Cookies))
	for _, name := range auth.Cookies {
		if name = strings.TrimSpace(name); name != "" {
			cookies = append(cookies, name)
		}
	}
	userIDField := strings.TrimSpace(auth.UserIDField)
	if userIDField == "" {
		userIDField = "user_id"
	}
	roleField := strings.TrimSpace(auth.RoleField)
	if roleField == "" {
		roleField = "role"
	}
	mcpTokenField := strings.TrimSpace(auth.MCPTokenField)
	switch mcpTokenField {
	case "":
		mcpTokenField = "mcp_token"
	case "-":
		mcpTokenField = ""
	}
	expiryField := strings.TrimSpace(auth.MCPTokenExpiresField)
	switch expiryField {
	case "":
		expiryField = "mcp_token_expires_at"
	case "-":
		expiryField = ""
	}
	anonPerDay := web.AnonymousPerDay
	if anonPerDay == 0 {
		anonPerDay = DefaultWebUIAnonymousPerDay
	}
	ipPerMinute := web.IPPerMinute
	if ipPerMinute == 0 {
		ipPerMinute = DefaultWebUIPerIPPerMinute
	}
	clientIPHeader := strings.TrimSpace(web.ClientIPHeader)
	if clientIPHeader == "" {
		clientIPHeader = DefaultWebUIClientIPHeader
	}
	internalURL := strings.TrimSpace(web.InternalURL)
	if internalURL == "" {
		internalURL = DefaultWebUIInternalURL
	}
	internalTokenEnv := strings.TrimSpace(web.InternalTokenEnv)
	if internalTokenEnv == "" {
		internalTokenEnv = DefaultWebUIInternalTokenEnv
	}
	s.WebUI = WebUISettings{
		Enabled:                  web.Enabled,
		LoginURL:                 strings.TrimSpace(web.LoginURL),
		AllowAnonymous:           web.AllowAnonymous,
		AnonymousPerDay:          anonPerDay,
		MemberPerDay:             web.MemberPerDay,
		AnonymousPerIPPerDay:     web.AnonymousPerIPPerDay,
		MemberPerIPPerDay:        web.MemberPerIPPerDay,
		IPPerMinute:              ipPerMinute,
		ClientIPHeader:           clientIPHeader,
		AllowAnonymousPlayground: web.AllowAnonymousPlayground,
		InternalURL:              internalURL,
		InternalTokenEnv:         internalTokenEnv,
		Auth: WebUIAuthSettings{
			CheckURL:      strings.TrimSpace(auth.CheckURL),
			Cookies:       cookies,
			UserIDField:   userIDField,
			NameField:     strings.TrimSpace(auth.NameField),
			RoleField:     roleField,
			MCPTokenField: mcpTokenField,
			ExpiryField:   expiryField,
			Cache:         cache,
		},
	}
	return s
}

func defaultInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// ValidateListen normalizes and checks the listen address. A non-loopback
// bind requires the explicit allow_external opt-in because the application
// serves plain HTTP; external exposure must go through a TLS proxy.
func ValidateListen(listen string, allowExternal bool) (string, error) {
	listen = strings.TrimSpace(listen)
	if listen == "" {
		listen = DefaultListen
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("mcp serve: invalid listen address %q: %w", listen, err)
	}
	if port == "" {
		return "", fmt.Errorf("mcp serve: invalid listen address %q: missing port", listen)
	}
	if !isLoopbackHost(host) && !allowExternal {
		return "", fmt.Errorf("mcp serve: listen %s is not a loopback address; set mcp_serve.allow_external: true to expose the guest server (it serves plain HTTP and belongs behind a TLS proxy)", listen)
	}
	return listen, nil
}

// ValidateWebUI checks the webui block. It is a no-op when the page is
// disabled, so existing homes are unaffected.
func (s Settings) ValidateWebUI() error {
	w := s.WebUI
	if !w.Enabled {
		return nil
	}
	if w.Auth.CheckURL == "" && !w.AllowAnonymous {
		return errors.New("mcp serve: webui is enabled but no visitor could ever be identified: set mcp_serve.webui.auth.check_url and/or mcp_serve.webui.allow_anonymous: true")
	}
	for name, raw := range map[string]string{
		"mcp_serve.webui.auth.check_url": w.Auth.CheckURL,
		"mcp_serve.webui.login_url":      w.LoginURL,
		"mcp_serve.webui.internal_url":   w.InternalURL,
	} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("mcp serve: %s must be an absolute http(s) URL, got %q", name, raw)
		}
	}
	for _, name := range w.Auth.Cookies {
		if strings.ContainsAny(name, "=; \t") {
			return fmt.Errorf("mcp serve: mcp_serve.webui.auth.cookies entry %q is not a cookie name", name)
		}
	}
	for _, r := range w.ClientIPHeader {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return fmt.Errorf("mcp serve: mcp_serve.webui.client_ip_header %q is not an HTTP header name", w.ClientIPHeader)
		}
	}
	return nil
}

// isLoopbackHost treats empty, localhost and the loopback literals as local.
// An empty host means all interfaces, which is NOT loopback.
func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	switch host {
	case "localhost", "127.0.0.1", "::1", "::ffff:127.0.0.1":
		return true
	}
	return false
}
