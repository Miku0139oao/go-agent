package webhook

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

func TestConfigFromResolvesDefaultsAndSecrets(t *testing.T) {
	t.Setenv("TEST_HOOK_SECRET", "secret-value")
	t.Setenv("TEST_WEBHOOK_BEARER", "token-value")

	cfg, err := ConfigFrom(config.WebhookConfig{
		Listen:               "127.0.0.1:8787",
		BearerTokenEnv:       "TEST_WEBHOOK_BEARER",
		MaxBodyBytes:         2048,
		RateLimitPerMinute:   10,
		TimestampSkewSeconds: 60,
		Hooks: []config.WebhookHookConfig{{
			Name:      "push",
			SecretEnv: "TEST_HOOK_SECRET",
			Prompt:    "payload {{.Body}}",
		}},
	}, nil)
	if err != nil {
		t.Fatalf("ConfigFrom: %v", err)
	}
	if cfg.BearerToken != "token-value" {
		t.Fatalf("bearer token = %q", cfg.BearerToken)
	}
	if cfg.MaxBodyBytes != 2048 || cfg.RateLimitPerMinute != 10 || cfg.TimestampSkew != time.Minute {
		t.Fatalf("global settings = %+v", cfg)
	}
	if len(cfg.Hooks) != 1 {
		t.Fatalf("hooks = %d", len(cfg.Hooks))
	}
	hook := cfg.Hooks[0]
	if string(hook.Secret) != "secret-value" {
		t.Fatalf("hook secret = %q", hook.Secret)
	}
	if hook.ApprovalMode != tools.ApprovalDenyDangerous {
		t.Fatalf("approval mode = %q", hook.ApprovalMode)
	}
	if hook.MaxBodyBytes != 2048 {
		t.Fatalf("hook body cap = %d, want the global value", hook.MaxBodyBytes)
	}
	if hook.MaxPayloadBytes != DefaultMaxPayloadBytes {
		t.Fatalf("hook payload cap = %d", hook.MaxPayloadBytes)
	}
}

func TestConfigFromZeroValuesUseDefaults(t *testing.T) {
	cfg, err := ConfigFrom(config.WebhookConfig{}, nil)
	if err != nil {
		t.Fatalf("ConfigFrom(zero): %v", err)
	}
	if cfg.Listen != config.DefaultWebhookListen {
		t.Fatalf("listen = %q", cfg.Listen)
	}
	if cfg.MaxBodyBytes != config.DefaultWebhookMaxBodyBytes ||
		cfg.RateLimitPerMinute != config.DefaultWebhookRateLimitPerMinute ||
		cfg.TimestampSkew != time.Duration(config.DefaultWebhookTimestampSkewSeconds)*time.Second {
		t.Fatalf("defaults = %+v", cfg)
	}
	if len(cfg.Hooks) != 0 {
		t.Fatalf("hooks = %d", len(cfg.Hooks))
	}
}

func TestConfigFromSkipsDisabledHooks(t *testing.T) {
	disabled := false
	cfg, err := ConfigFrom(config.WebhookConfig{
		Hooks: []config.WebhookHookConfig{{
			Name:    "off",
			Prompt:  "x",
			Enabled: &disabled,
		}},
	}, nil)
	if err != nil {
		t.Fatalf("ConfigFrom: %v", err)
	}
	if len(cfg.Hooks) != 0 {
		t.Fatalf("disabled hook was kept: %+v", cfg.Hooks)
	}
}

func TestConfigFromErrors(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.WebhookConfig
		want string
	}{
		{"missing hook secret", config.WebhookConfig{
			Hooks: []config.WebhookHookConfig{{Name: "a", SecretEnv: "TEST_MISSING_SECRET", Prompt: "x"}},
		}, "TEST_MISSING_SECRET"},
		{"missing bearer", config.WebhookConfig{
			Listen:         "0.0.0.0:8787",
			BearerTokenEnv: "TEST_MISSING_BEARER",
		}, "TEST_MISSING_BEARER"},
		{"non-loopback without bearer env", config.WebhookConfig{Listen: "0.0.0.0:8787"}, "bearer_token_env"},
		{"bad template", config.WebhookConfig{
			Hooks: []config.WebhookHookConfig{{Name: "a", SecretEnv: "PATH", Prompt: "{{if}}"}},
		}, "template"},
		{"bad deliver_to", config.WebhookConfig{
			Hooks: []config.WebhookHookConfig{{Name: "a", SecretEnv: "PATH", Prompt: "x", DeliverTo: "discord"}},
		}, "deliver_to"},
		{"bad approval mode", config.WebhookConfig{
			Hooks: []config.WebhookHookConfig{{Name: "a", SecretEnv: "PATH", Prompt: "x", ApprovalMode: "ask"}},
		}, "approval_mode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ConfigFrom(tc.cfg, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestConfigFromParsesDeliverTo(t *testing.T) {
	cfg, err := ConfigFrom(config.WebhookConfig{
		Hooks: []config.WebhookHookConfig{{
			Name: "push", SecretEnv: "PATH", Prompt: "x", DeliverTo: "WhatsApp:123@s.whatsapp.net",
		}},
	}, nil)
	if err != nil {
		t.Fatalf("ConfigFrom: %v", err)
	}
	if len(cfg.Hooks) != 1 {
		t.Fatalf("hooks = %d", len(cfg.Hooks))
	}
	hook := cfg.Hooks[0]
	if hook.DeliverPlatform != "whatsapp" || hook.DeliverTarget != "123@s.whatsapp.net" {
		t.Fatalf("deliver_to = %q/%q", hook.DeliverPlatform, hook.DeliverTarget)
	}
}

func TestTruncatePayload(t *testing.T) {
	body := []byte("hello world")
	if got, truncated := truncatePayload(body, 100); got != "hello world" || truncated {
		t.Fatalf("short payload = %q/%v", got, truncated)
	}

	// Cut on a UTF-8 boundary: "中" is 3 bytes, so a 4-byte budget keeps one
	// rune and backs off from the second.
	multibyte := []byte("中中")
	got, truncated := truncatePayload(multibyte, 4)
	if !truncated {
		t.Fatal("payload should be truncated")
	}
	if !strings.HasPrefix(got, "中") || !strings.HasSuffix(got, "[payload truncated]") {
		t.Fatalf("truncated payload = %q", got)
	}
	if strings.Contains(got, "�") {
		t.Fatalf("truncation split a rune: %q", got)
	}
	if !utf8.Valid([]byte(got)) {
		t.Fatalf("truncated payload is not valid UTF-8: %q", got)
	}
}
