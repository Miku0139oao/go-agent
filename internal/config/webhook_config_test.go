package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestWebhookDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Webhook.Listen != DefaultWebhookListen {
		t.Fatalf("listen = %q", cfg.Webhook.Listen)
	}
	if cfg.Webhook.MaxBodyBytes != DefaultWebhookMaxBodyBytes {
		t.Fatalf("max body = %d", cfg.Webhook.MaxBodyBytes)
	}
	if cfg.Webhook.RateLimitPerMinute != DefaultWebhookRateLimitPerMinute {
		t.Fatalf("rate limit = %d", cfg.Webhook.RateLimitPerMinute)
	}
	if cfg.Webhook.TimestampSkewSeconds != DefaultWebhookTimestampSkewSeconds {
		t.Fatalf("skew = %d", cfg.Webhook.TimestampSkewSeconds)
	}
	if cfg.Webhook.Enabled {
		t.Fatal("webhook must be disabled by default")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}

	// Zero values mean "use defaults" and must validate.
	var zero WebhookConfig
	if err := zero.validate(); err != nil {
		t.Fatalf("zero webhook config must validate: %v", err)
	}
}

func TestWebhookApplyDefaults(t *testing.T) {
	cfg := WebhookConfig{
		Hooks: []WebhookHookConfig{{Name: "h", SecretEnv: "S", Prompt: "hello"}},
	}
	cfg.applyDefaults()
	if cfg.Listen != DefaultWebhookListen || cfg.MaxBodyBytes != DefaultWebhookMaxBodyBytes {
		t.Fatalf("global defaults = %+v", cfg)
	}
	hook := cfg.Hooks[0]
	if hook.ApprovalMode != DefaultWebhookApprovalMode {
		t.Fatalf("approval mode = %q", hook.ApprovalMode)
	}
	if hook.MaxPayloadBytes != DefaultWebhookMaxPayloadBytes {
		t.Fatalf("max payload = %d", hook.MaxPayloadBytes)
	}
	if hook.MaxBodyBytes != DefaultWebhookMaxBodyBytes {
		t.Fatalf("hook max body = %d, want the global value", hook.MaxBodyBytes)
	}
	if hook.Enabled != nil {
		t.Fatalf("enabled = %v, want nil", *hook.Enabled)
	}
}

func TestWebhookValidate(t *testing.T) {
	valid := WebhookConfig{
		Listen: "127.0.0.1:8787",
		Hooks: []WebhookHookConfig{{
			Name: "github-push", SecretEnv: "SECRET", Prompt: "event {{.EventType}}",
			DeliverTo: "discord:123", ApprovalMode: "deny-dangerous",
		}},
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	disabledHook := valid
	disabledHook.Hooks = []WebhookHookConfig{{Name: "off", Prompt: "x", Enabled: boolPtr(false)}}
	if err := disabledHook.validate(); err != nil {
		t.Fatalf("disabled hook without secret rejected: %v", err)
	}

	cases := []struct {
		name string
		cfg  WebhookConfig
		want string
	}{
		{"duplicate names", WebhookConfig{Hooks: []WebhookHookConfig{
			{Name: "a", SecretEnv: "S", Prompt: "x"},
			{Name: "A", SecretEnv: "S", Prompt: "x"},
		}}, "duplicate"},
		{"bad name", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "bad name", SecretEnv: "S", Prompt: "x"}}}, "name must match"},
		{"empty name", WebhookConfig{Hooks: []WebhookHookConfig{{SecretEnv: "S", Prompt: "x"}}}, "name must not be empty"},
		{"missing secret env", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "a", Prompt: "x"}}}, "secret_env"},
		{"empty prompt", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "a", SecretEnv: "S"}}}, "prompt must not be empty"},
		{"bad template", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "a", SecretEnv: "S", Prompt: "{{if}}"}}}, "template"},
		{"bad deliver_to", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "a", SecretEnv: "S", Prompt: "x", DeliverTo: "discord"}}}, "deliver_to"},
		{"empty deliver target", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "a", SecretEnv: "S", Prompt: "x", DeliverTo: "discord:"}}}, "deliver_to"},
		{"bad deliver platform", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "a", SecretEnv: "S", Prompt: "x", DeliverTo: "slack:1"}}}, "unsupported"},
		{"bad approval mode", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "a", SecretEnv: "S", Prompt: "x", ApprovalMode: "ask"}}}, "approval_mode"},
		{"negative body cap", WebhookConfig{MaxBodyBytes: -1}, "max_body_bytes"},
		{"negative rate", WebhookConfig{RateLimitPerMinute: -1}, "rate_limit_per_minute"},
		{"negative skew", WebhookConfig{TimestampSkewSeconds: -1}, "timestamp_skew_seconds"},
		{"negative hook body cap", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "a", SecretEnv: "S", Prompt: "x", MaxBodyBytes: -1}}}, "max_body_bytes"},
		{"negative hook payload cap", WebhookConfig{Hooks: []WebhookHookConfig{{Name: "a", SecretEnv: "S", Prompt: "x", MaxPayloadBytes: -1}}}, "max_payload_bytes"},
		{"bad listen", WebhookConfig{Listen: "nope"}, "webhook.listen"},
		{"non-loopback without bearer", WebhookConfig{Listen: "0.0.0.0:8787"}, "bearer_token_env"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}

	withBearer := WebhookConfig{Listen: "0.0.0.0:8787", BearerTokenEnv: "WEBHOOK_TOKEN"}
	if err := withBearer.validate(); err != nil {
		t.Fatalf("non-loopback with bearer rejected: %v", err)
	}
}

func TestWebhookSetFieldAndDefaultYAML(t *testing.T) {
	cfg := DefaultConfig()
	if err := SetField(cfg, "webhook.enabled", "true"); err != nil {
		t.Fatalf("SetField(webhook.enabled): %v", err)
	}
	if !cfg.Webhook.Enabled {
		t.Fatal("webhook.enabled was not set")
	}
	if err := SetField(cfg, "webhook.rate_limit_per_minute", "60"); err != nil {
		t.Fatalf("SetField(webhook.rate_limit_per_minute): %v", err)
	}
	if got, err := GetField(cfg, "webhook.rate_limit_per_minute"); err != nil || got != "60" {
		t.Fatalf("GetField = %q/%v", got, err)
	}

	text := DefaultYAML()
	if !strings.Contains(text, "webhook:") || !strings.Contains(text, "secret_env") {
		t.Fatalf("DefaultYAML lacks the webhook section:\n%s", text)
	}
	var parsed Config
	if err := yaml.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("DefaultYAML is not valid YAML: %v", err)
	}
	parsed.applyDefaults()
	if parsed.Webhook.Listen != DefaultWebhookListen {
		t.Fatalf("round-tripped listen = %q", parsed.Webhook.Listen)
	}
	if err := parsed.Validate(); err != nil {
		t.Fatalf("round-tripped config must validate: %v", err)
	}
}
