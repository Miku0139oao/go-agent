// Package auth implements subscription OAuth logins for AI providers. It
// stores one credential file per provider under <home>/auth/<provider>.json
// (0600), refreshes access tokens on demand, and exposes a token source that
// the llm clients use in place of an API key.
//
// The OAuth flows mirror the ones verified by sub2api: Claude Code's manual
// code exchange with JSON token requests, and Codex's loopback PKCE flow
// against auth.openai.com.
package auth

import (
	"fmt"
	"sort"
	"strings"

	"go-agent/internal/llm"
)

// Provider identifies a subscription login.
type Provider string

const (
	ProviderClaude Provider = "claude"
	ProviderCodex  Provider = "codex"
)

// Descriptor is the static OAuth and endpoint configuration for a provider.
type Descriptor struct {
	Name         Provider
	WireKind     string
	BaseURL      string
	AuthorizeURL string
	TokenURL     string
	ClientID     string
	RedirectURI  string
	Scopes       []string
	// Loopback reports whether the redirect is a local HTTP callback that
	// `go-agent login` can capture automatically. Claude's client only
	// supports its hosted callback page, so its code is pasted into the
	// terminal instead.
	Loopback bool
	// DefaultModel is a sensible starting model when the user adopts this
	// subscription.
	DefaultModel string
}

// providers holds the supported subscription descriptors. Client IDs and
// endpoints are the public ones used by the corresponding official CLIs and
// cross-checked against sub2api's implementation.
var providers = map[Provider]Descriptor{
	ProviderClaude: {
		Name:         ProviderClaude,
		WireKind:     llm.KindAnthropic,
		BaseURL:      "https://api.anthropic.com",
		AuthorizeURL: "https://claude.com/cai/oauth/authorize",
		TokenURL:     "https://platform.claude.com/v1/oauth/token",
		ClientID:     "9d1c250a-e61b-44d9-88ed-5944d1962f5e",
		RedirectURI:  "https://platform.claude.com/oauth/code/callback",
		Scopes: []string{
			"org:create_api_key",
			"user:profile",
			"user:inference",
			"user:sessions:claude_code",
			"user:mcp_servers",
			"user:file_upload",
		},
		Loopback:     false,
		DefaultModel: "claude-sonnet-4-5",
	},
	ProviderCodex: {
		Name:         ProviderCodex,
		WireKind:     llm.KindCodex,
		BaseURL:      "https://chatgpt.com/backend-api/codex",
		AuthorizeURL: "https://auth.openai.com/oauth/authorize",
		TokenURL:     "https://auth.openai.com/oauth/token",
		ClientID:     "app_EMoamEEZ73f0CkXaXp7hrann",
		RedirectURI:  "http://localhost:1455/auth/callback",
		Scopes:       []string{"openid", "profile", "email", "offline_access"},
		Loopback:     true,
		DefaultModel: "gpt-5.3-codex",
	},
}

// Lookup returns the descriptor for a provider name (case-insensitive).
func Lookup(name string) (Descriptor, bool) {
	desc, ok := providers[Provider(strings.ToLower(strings.TrimSpace(name)))]
	return desc, ok
}

// Names returns the supported provider names, sorted.
func Names() []string {
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, string(name))
	}
	sort.Strings(names)
	return names
}

// NormalizeProvider returns the canonical provider name, or "" when the name
// is not supported.
func NormalizeProvider(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if _, ok := providers[Provider(n)]; !ok {
		return ""
	}
	return n
}

// unknownProviderError builds the shared unsupported-provider error.
func unknownProviderError(name string) error {
	return fmt.Errorf("auth: unsupported provider %q (supported: %s)",
		name, strings.Join(Names(), ", "))
}
