// Package webhook serves inbound webhook events: it authenticates requests
// with HMAC-SHA256, renders the payload into a prompt through a per-hook
// template, runs one agent turn per event and records the outcome in
// webhook_runs. It complements cron (time-driven) with event-driven runs.
package webhook

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/template"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Defaults for the runtime configuration.
const (
	// DefaultMaxPayloadBytes caps the payload injected into a prompt.
	DefaultMaxPayloadBytes = config.DefaultWebhookMaxPayloadBytes
	// DefaultTurnTimeout bounds one webhook agent turn.
	DefaultTurnTimeout = 10 * time.Minute
)

// Config is the resolved runtime configuration: secrets were read from the
// environment and stay in memory only.
type Config struct {
	Listen             string
	MaxBodyBytes       int64
	TimestampSkew      time.Duration
	RateLimitPerMinute int
	BearerToken        string
	Hooks              []Hook
}

// Hook is one resolved and enabled webhook. ConfigFrom skips disabled hooks, so
// a disabled hook is indistinguishable from a missing one (404).
type Hook struct {
	Name            string
	Secret          []byte
	Prompt          *template.Template
	DeliverPlatform string // "" means no delivery
	DeliverTarget   string
	ApprovalMode    tools.ApprovalMode
	MaxBodyBytes    int64 // always > 0
	MaxPayloadBytes int   // always > 0
}

// Event is the template's safe view of one request: only whitelisted fields,
// never raw headers, so templates cannot read Authorization or signature
// values.
type Event struct {
	Hook        string
	ReceivedAt  time.Time
	ContentType string
	EventType   string // X-GitHub-Event / X-Event-Type
	DeliveryID  string // X-GitHub-Delivery / X-Webhook-ID
	Body        string // truncated to the hook's MaxPayloadBytes
	BodyBytes   int64
	Truncated   bool
}

// Result is the outcome of one run.
type Result struct {
	Status    string // "ok" | "silent" | "error"
	FinalText string // the model's final reply (delivery summary only)
	SessionID string
	Delivered bool
	Silent    bool
	Duration  time.Duration
	Err       error
}

// ConfigFrom converts YAML configuration into runtime configuration. Disabled
// hooks are skipped. Missing secrets, bad templates and bad deliver_to values
// are reported here. Zero limits fall back to the global value or the built-in
// default. env resolves secret_env values for this home's .env (nil means the
// process environment only).
func ConfigFrom(cfg config.WebhookConfig, env *config.EnvResolver) (Config, error) {
	out := Config{
		Listen:             strings.TrimSpace(cfg.Listen),
		MaxBodyBytes:       cfg.MaxBodyBytes,
		TimestampSkew:      time.Duration(cfg.TimestampSkewSeconds) * time.Second,
		RateLimitPerMinute: cfg.RateLimitPerMinute,
	}
	if out.Listen == "" {
		out.Listen = config.DefaultWebhookListen
	}
	if out.MaxBodyBytes <= 0 {
		out.MaxBodyBytes = config.DefaultWebhookMaxBodyBytes
	}
	if out.RateLimitPerMinute <= 0 {
		out.RateLimitPerMinute = config.DefaultWebhookRateLimitPerMinute
	}
	if out.TimestampSkew <= 0 {
		out.TimestampSkew = time.Duration(config.DefaultWebhookTimestampSkewSeconds) * time.Second
	}
	if !config.IsLoopbackListen(out.Listen) {
		if strings.TrimSpace(cfg.BearerTokenEnv) == "" {
			return Config{}, fmt.Errorf("webhook: listen %q is not loopback; set webhook.bearer_token_env", out.Listen)
		}
	}
	if envName := strings.TrimSpace(cfg.BearerTokenEnv); envName != "" {
		token := strings.TrimSpace(envGet(env, envName))
		if token == "" {
			return Config{}, fmt.Errorf("webhook: bearer token variable %s is not set", envName)
		}
		out.BearerToken = token
	}

	for _, hookCfg := range cfg.Hooks {
		if hookCfg.Enabled != nil && !*hookCfg.Enabled {
			continue
		}
		hook, err := hookFromConfig(hookCfg, out.MaxBodyBytes, env)
		if err != nil {
			return Config{}, err
		}
		out.Hooks = append(out.Hooks, hook)
	}
	return out, nil
}

// envGet resolves one variable through the home's resolver, falling back to
// the process environment.
func envGet(env *config.EnvResolver, key string) string {
	if env != nil {
		return env.Get(key)
	}
	return os.Getenv(key)
}

// hookFromConfig resolves one hook configuration.
func hookFromConfig(cfg config.WebhookHookConfig, globalMaxBody int64, env *config.EnvResolver) (Hook, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return Hook{}, errors.New("webhook: hook has an empty name")
	}
	secretEnv := strings.TrimSpace(cfg.SecretEnv)
	if secretEnv == "" {
		return Hook{}, fmt.Errorf("webhook: hook %q: secret_env is empty", name)
	}
	secret := strings.TrimSpace(envGet(env, secretEnv))
	if secret == "" {
		return Hook{}, fmt.Errorf("webhook: hook %q: secret variable %s is not set", name, secretEnv)
	}
	prompt, err := template.New(name).Parse(cfg.Prompt)
	if err != nil {
		return Hook{}, fmt.Errorf("webhook: hook %q: parse prompt template: %w", name, err)
	}

	hook := Hook{
		Name:            name,
		Secret:          []byte(secret),
		Prompt:          prompt,
		ApprovalMode:    tools.ApprovalMode(strings.ToLower(strings.TrimSpace(cfg.ApprovalMode))),
		MaxBodyBytes:    cfg.MaxBodyBytes,
		MaxPayloadBytes: cfg.MaxPayloadBytes,
	}
	switch hook.ApprovalMode {
	case tools.ApprovalYOLO:
	case "", tools.ApprovalDenyDangerous:
		hook.ApprovalMode = tools.ApprovalDenyDangerous
	default:
		return Hook{}, fmt.Errorf("webhook: hook %q: invalid approval_mode %q (want %s or %s)",
			name, cfg.ApprovalMode, tools.ApprovalDenyDangerous, tools.ApprovalYOLO)
	}
	if hook.MaxBodyBytes <= 0 {
		hook.MaxBodyBytes = globalMaxBody
	}
	if hook.MaxPayloadBytes <= 0 {
		hook.MaxPayloadBytes = DefaultMaxPayloadBytes
	}

	if deliverTo := strings.TrimSpace(cfg.DeliverTo); deliverTo != "" {
		platform, target, ok := strings.Cut(deliverTo, ":")
		platform = strings.ToLower(strings.TrimSpace(platform))
		target = strings.TrimSpace(target)
		if !ok || platform == "" || target == "" {
			return Hook{}, fmt.Errorf("webhook: hook %q: deliver_to must be platform:target, got %q", name, cfg.DeliverTo)
		}
		switch platform {
		case "discord", "whatsapp":
		default:
			return Hook{}, fmt.Errorf("webhook: hook %q: unsupported deliver_to platform %q", name, platform)
		}
		hook.DeliverPlatform = platform
		hook.DeliverTarget = target
	}
	return hook, nil
}

// truncatePayload clips body to max bytes on a UTF-8 boundary. It reports
// whether anything was dropped.
func truncatePayload(body []byte, max int) (string, bool) {
	if max <= 0 || len(body) <= max {
		return string(body), false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return string(body[:cut]) + "\n…[payload truncated]", true
}
