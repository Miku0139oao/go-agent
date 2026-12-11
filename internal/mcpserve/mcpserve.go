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
	"fmt"
	"net"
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
	DefaultGlobalConcurrent   = 2
	DefaultTimeoutSeconds     = 90
	DefaultMaxIterations      = 10
	DefaultMemoryMessages     = 20
	DefaultMemoryChars        = 8000
	DefaultMemoryIdleHours    = 24
	DefaultMaxMessageChars    = 4000
)

// Limits bounds guest usage. A negative day/minute value disables that
// limit; a negative concurrency value disables that semaphore.
type Limits struct {
	PerGuestPerDay      int
	PerGuestPerMinute   int
	GlobalPerDay        int
	PerGuestConcurrency int
	GlobalConcurrency   int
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

// Settings is the normalized runtime configuration derived from
// config.MCPServeConfig.
type Settings struct {
	Listen          string
	AllowExternal   bool
	Limits          Limits
	Turn            TurnLimits
	Memory          MemoryLimits
	MaxMessageChars int
}

// SettingsFrom fills every unset field with its default. Negative day,
// minute and concurrency limits are preserved (they disable the limit).
func SettingsFrom(c config.MCPServeConfig) Settings {
	s := Settings{
		Listen:        strings.TrimSpace(c.Listen),
		AllowExternal: c.AllowExternal,
		Limits: Limits{
			PerGuestPerDay:      defaultInt(c.Limits.PerGuestPerDay, DefaultPerGuestPerDay),
			PerGuestPerMinute:   defaultInt(c.Limits.PerGuestPerMinute, DefaultPerGuestPerMinute),
			GlobalPerDay:        defaultInt(c.Limits.GlobalPerDay, DefaultGlobalPerDay),
			PerGuestConcurrency: defaultInt(c.Limits.PerGuestConcurrency, DefaultPerGuestConcurrent),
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
