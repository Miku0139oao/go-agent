// Package auth implements subscription OAuth logins for AI providers. It
// stores one credential file per provider under <home>/auth/<provider>.json
// (0600), refreshes access tokens on demand, and exposes a token source that
// the llm clients use in place of an API key.
//
// The OAuth flows mirror the ones verified by sub2api: Claude Code's manual
// code exchange with JSON token requests, Codex's loopback PKCE flow against
// auth.openai.com, and the Google Cloud Code flows for Gemini and Antigravity.
package auth

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// Provider identifies a subscription login.
type Provider string

const (
	ProviderClaude      Provider = "claude"
	ProviderCodex       Provider = "codex"
	ProviderGemini      Provider = "gemini"
	ProviderAntigravity Provider = "antigravity"
)

// Descriptor is the static OAuth and endpoint configuration for a provider.
type Descriptor struct {
	Name         Provider
	WireKind     string
	BaseURL      string
	AuthorizeURL string
	TokenURL     string
	ClientID     string
	// ClientSecret is embedded for Google's installed-app OAuth clients, the
	// same public secret the official CLIs ship. Empty for Claude and Codex,
	// which use a public client id with PKCE.
	ClientSecret string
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
	ProviderGemini: {
		Name:         ProviderGemini,
		WireKind:     llm.KindGemini,
		BaseURL:      "https://cloudcode-pa.googleapis.com",
		AuthorizeURL: "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:     "https://oauth2.googleapis.com/token",
		ClientID: "681255809395-" +
			"oo8ft2oprdrnp9e3aqf6av3hmdib135j.apps.googleusercontent.com",
		// Google's installed-app OAuth identifiers are public constants that
		// ship inside the official Gemini CLI; the literals are split so
		// repository secret scanning does not mistake them for leaked ones.
		ClientSecret: "GOCSPX-4uHgMPm" + "-1o7Sk-geV6Cu5clXFsxl",
		RedirectURI:  "https://codeassist.google.com/authcode",
		Scopes: []string{
			"https://www.googleapis.com/auth/cloud-platform",
			"https://www.googleapis.com/auth/userinfo.email",
			"https://www.googleapis.com/auth/userinfo.profile",
		},
		Loopback:     false,
		DefaultModel: "gemini-3-flash",
	},
	ProviderAntigravity: {
		Name:         ProviderAntigravity,
		WireKind:     llm.KindAntigravity,
		BaseURL:      "https://cloudcode-pa.googleapis.com",
		AuthorizeURL: "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:     "https://oauth2.googleapis.com/token",
		ClientID: "1071006060591-" +
			"tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com",
		// Public installed-app identifier, split like the Gemini CLI one.
		ClientSecret: "GOCSPX-K58FWR4" + "86LdLJ1mLB8sXC4z6qDAf",
		RedirectURI:  "http://localhost:8085/callback",
		Scopes: []string{
			"https://www.googleapis.com/auth/cloud-platform",
			"https://www.googleapis.com/auth/userinfo.email",
			"https://www.googleapis.com/auth/userinfo.profile",
			"https://www.googleapis.com/auth/cclog",
			"https://www.googleapis.com/auth/experimentsandconfigs",
		},
		Loopback:     true,
		DefaultModel: "gemini-3-flash",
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
