package config

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"text/template"
)

// Inbound webhook defaults.
const (
	// DefaultWebhookListen binds the webhook endpoint to loopback only.
	DefaultWebhookListen = "127.0.0.1:8787"
	// DefaultWebhookMaxBodyBytes caps one request body at 1 MiB.
	DefaultWebhookMaxBodyBytes = 1 << 20
	// DefaultWebhookRateLimitPerMinute allows 30 accepted events per hook per
	// minute.
	DefaultWebhookRateLimitPerMinute = 30
	// DefaultWebhookTimestampSkewSeconds accepts ±5 minutes of clock skew.
	DefaultWebhookTimestampSkewSeconds = 300
	// DefaultWebhookMaxPayloadBytes caps the payload injected into the prompt.
	DefaultWebhookMaxPayloadBytes = 64 * 1024
	// DefaultWebhookApprovalMode refuses dangerous commands by default.
	DefaultWebhookApprovalMode = ApprovalDenyDangerous
)

// webhookNamePattern is the allowed hook name shape: names appear in the URL
// path and in session sources.
var webhookNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// WebhookConfig configures the optional inbound webhook endpoint
// (POST /hooks/{name}). It complements cron: events trigger agent turns.
type WebhookConfig struct {
	// Enabled turns the endpoint on for `go-agent gateway start`.
	Enabled bool `yaml:"enabled"`
	// Listen is the TCP address the endpoint binds. Non-loopback addresses
	// require BearerTokenEnv.
	Listen string `yaml:"listen"`
	// BearerTokenEnv names the environment variable holding an optional
	// bearer token every request must present in addition to its HMAC
	// signature. Required when Listen is not loopback.
	BearerTokenEnv string `yaml:"bearer_token_env,omitempty"`
	// MaxBodyBytes caps one request body; per-hook settings may only lower it.
	MaxBodyBytes int64 `yaml:"max_body_bytes"`
	// RateLimitPerMinute caps accepted events per hook in a fixed 60s window
	// (0 means the default).
	RateLimitPerMinute int `yaml:"rate_limit_per_minute"`
	// TimestampSkewSeconds is the accepted ± clock skew for
	// X-Webhook-Timestamp (0 means the default).
	TimestampSkewSeconds int `yaml:"timestamp_skew_seconds"`
	// Hooks defines the individual endpoints.
	Hooks []WebhookHookConfig `yaml:"hooks"`
}

// WebhookHookConfig configures one hook endpoint.
type WebhookHookConfig struct {
	// Name is the URL segment: /hooks/<name>.
	Name string `yaml:"name"`
	// SecretEnv names the environment variable holding the HMAC secret.
	SecretEnv string `yaml:"secret_env"`
	// Prompt is the text/template rendered with the event fields; its output
	// becomes the agent turn's user message.
	Prompt string `yaml:"prompt"`
	// DeliverTo optionally pushes the result to "platform:target".
	DeliverTo string `yaml:"deliver_to,omitempty"`
	// ApprovalMode is "deny-dangerous" (default) or "yolo".
	ApprovalMode string `yaml:"approval_mode,omitempty"`
	// MaxBodyBytes optionally overrides the global body cap for this hook.
	MaxBodyBytes int64 `yaml:"max_body_bytes,omitempty"`
	// MaxPayloadBytes optionally caps the payload injected into the prompt.
	MaxPayloadBytes int `yaml:"max_payload_bytes,omitempty"`
	// Enabled defaults to true when nil.
	Enabled *bool `yaml:"enabled,omitempty"`
}

// DefaultWebhookConfig returns the safe defaults. DefaultConfig uses it so a
// direct DefaultConfig().Validate() call succeeds without applyDefaults.
func DefaultWebhookConfig() WebhookConfig {
	return WebhookConfig{
		Listen:               DefaultWebhookListen,
		MaxBodyBytes:         DefaultWebhookMaxBodyBytes,
		RateLimitPerMinute:   DefaultWebhookRateLimitPerMinute,
		TimestampSkewSeconds: DefaultWebhookTimestampSkewSeconds,
	}
}

// applyDefaults fills zero fields with their defaults. Negative values are
// preserved so validate rejects them.
func (w *WebhookConfig) applyDefaults() {
	if strings.TrimSpace(w.Listen) == "" {
		w.Listen = DefaultWebhookListen
	}
	if w.MaxBodyBytes == 0 {
		w.MaxBodyBytes = DefaultWebhookMaxBodyBytes
	}
	if w.RateLimitPerMinute == 0 {
		w.RateLimitPerMinute = DefaultWebhookRateLimitPerMinute
	}
	if w.TimestampSkewSeconds == 0 {
		w.TimestampSkewSeconds = DefaultWebhookTimestampSkewSeconds
	}
	for i := range w.Hooks {
		hook := &w.Hooks[i]
		hook.ApprovalMode = strings.ToLower(strings.TrimSpace(hook.ApprovalMode))
		if hook.ApprovalMode == "" {
			hook.ApprovalMode = DefaultWebhookApprovalMode
		}
		if hook.MaxPayloadBytes == 0 {
			hook.MaxPayloadBytes = DefaultWebhookMaxPayloadBytes
		}
		if hook.MaxBodyBytes == 0 {
			hook.MaxBodyBytes = w.MaxBodyBytes
		}
	}
}

// validate checks the webhook settings. It deliberately tolerates zero values
// (they mean "use defaults") because existing tests call DefaultConfig().
// Secret environment values are not read here: config load, `config init` and
// `gateway status` must work without the secrets present.
func (w WebhookConfig) validate() error {
	listen := strings.TrimSpace(w.Listen)
	if listen != "" {
		_, port, err := net.SplitHostPort(listen)
		if err != nil {
			return fmt.Errorf("config: invalid webhook.listen %q (want host:port): %w", listen, err)
		}
		if _, err := strconv.Atoi(port); err != nil {
			return fmt.Errorf("config: invalid webhook.listen port %q", port)
		}
		if !IsLoopbackListen(listen) && strings.TrimSpace(w.BearerTokenEnv) == "" {
			return fmt.Errorf("config: webhook.listen %q is not loopback; set webhook.bearer_token_env", listen)
		}
	}
	if w.MaxBodyBytes < 0 {
		return fmt.Errorf("config: webhook.max_body_bytes must not be negative, got %d", w.MaxBodyBytes)
	}
	if w.RateLimitPerMinute < 0 {
		return fmt.Errorf("config: webhook.rate_limit_per_minute must not be negative, got %d", w.RateLimitPerMinute)
	}
	if w.TimestampSkewSeconds < 0 {
		return fmt.Errorf("config: webhook.timestamp_skew_seconds must not be negative, got %d", w.TimestampSkewSeconds)
	}

	seen := make(map[string]struct{}, len(w.Hooks))
	for i, hook := range w.Hooks {
		name := strings.TrimSpace(hook.Name)
		if name == "" {
			return fmt.Errorf("config: webhook.hooks[%d].name must not be empty", i)
		}
		if !webhookNamePattern.MatchString(name) {
			return fmt.Errorf("config: webhook hook %q: name must match %s", name, webhookNamePattern)
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			return fmt.Errorf("config: duplicate webhook hook name %q", name)
		}
		seen[key] = struct{}{}

		enabled := hook.Enabled == nil || *hook.Enabled
		if enabled && strings.TrimSpace(hook.SecretEnv) == "" {
			return fmt.Errorf("config: webhook hook %q: secret_env must not be empty", name)
		}
		if strings.TrimSpace(hook.Prompt) == "" {
			return fmt.Errorf("config: webhook hook %q: prompt must not be empty", name)
		}
		if _, err := template.New(name).Parse(hook.Prompt); err != nil {
			return fmt.Errorf("config: webhook hook %q: invalid prompt template: %w", name, err)
		}
		if deliverTo := strings.TrimSpace(hook.DeliverTo); deliverTo != "" {
			platform, target, ok := strings.Cut(deliverTo, ":")
			platform = strings.ToLower(strings.TrimSpace(platform))
			if !ok || platform == "" || strings.TrimSpace(target) == "" {
				return fmt.Errorf("config: webhook hook %q: deliver_to must be platform:target, got %q", name, hook.DeliverTo)
			}
			switch platform {
			case "discord", "whatsapp":
			default:
				return fmt.Errorf("config: webhook hook %q: unsupported deliver_to platform %q (want discord or whatsapp)", name, platform)
			}
		}
		switch strings.ToLower(strings.TrimSpace(hook.ApprovalMode)) {
		case "", ApprovalDenyDangerous, ApprovalYOLO:
		default:
			return fmt.Errorf("config: webhook hook %q: invalid approval_mode %q (want %s or %s)",
				name, hook.ApprovalMode, ApprovalDenyDangerous, ApprovalYOLO)
		}
		if hook.MaxBodyBytes < 0 {
			return fmt.Errorf("config: webhook hook %q: max_body_bytes must not be negative, got %d", name, hook.MaxBodyBytes)
		}
		if hook.MaxPayloadBytes < 0 {
			return fmt.Errorf("config: webhook hook %q: max_payload_bytes must not be negative, got %d", name, hook.MaxPayloadBytes)
		}
	}
	return nil
}
