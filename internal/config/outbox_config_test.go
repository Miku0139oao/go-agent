package config

import (
	"strings"
	"testing"
)

// TestOutboxConfigDefaults pins the documented gateway.outbox defaults and
// the nil-Enabled-means-on rule.
func TestOutboxConfigDefaults(t *testing.T) {
	cfg := DefaultConfig()
	ob := cfg.Gateway.Outbox
	if !ob.IsEnabled() {
		t.Fatal("outbox must default to enabled")
	}
	if ob.PollSecs != 5 || ob.RetrySecs != 30 || ob.MaxBackoffSecs != 1800 ||
		ob.MaxAttempts != 8 || ob.MaxAgeHours != 24 {
		t.Fatalf("outbox defaults = %+v", ob)
	}
	if cfg.Auxiliary.BTW.Configured() {
		t.Fatal("auxiliary.btw must default to empty")
	}
	if !strings.Contains(DefaultYAML(), "gateway.outbox") {
		t.Fatal("DefaultYAML does not document gateway.outbox")
	}
	if !strings.Contains(DefaultYAML(), "auxiliary.btw") {
		t.Fatal("DefaultYAML does not document auxiliary.btw")
	}
}

// TestOutboxConfigValidate pins the bounds: negative values always fail,
// inconsistent backoff bounds fail while enabled, zeros mean "default" (the
// gateway clamps them), and disabling relaxes the relational checks.
func TestOutboxConfigValidate(t *testing.T) {
	base := func() Config { return *DefaultConfig() }

	bad := func(name string, mutate func(*Config)) {
		t.Helper()
		cfg := base()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Fatalf("%s: Validate accepted the config", name)
		}
	}
	bad("backoff below retry", func(c *Config) {
		c.Gateway.Outbox.RetrySecs = 60
		c.Gateway.Outbox.MaxBackoffSecs = 30
	})
	bad("negative poll", func(c *Config) { c.Gateway.Outbox.PollSecs = -1 })
	bad("negative retry", func(c *Config) { c.Gateway.Outbox.RetrySecs = -1 })

	// Zero numerics are legal (they mean "default", e.g. the guest preset
	// resets the gateway section wholesale).
	cfg := base()
	cfg.Gateway.Outbox = OutboxConfig{}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("zero outbox rejected: %v", err)
	}
	// Disabled relaxes the relational check...
	disabled := false
	cfg.Gateway.Outbox = OutboxConfig{Enabled: &disabled, RetrySecs: 60, MaxBackoffSecs: 30}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("disabled inconsistent outbox rejected: %v", err)
	}
	// ...but never negative values.
	cfg.Gateway.Outbox = OutboxConfig{Enabled: &disabled, PollSecs: -1}
	if err := cfg.Validate(); err == nil {
		t.Fatal("negative poll accepted while disabled")
	}

	// An invalid auxiliary.btw provider is rejected like the other roles.
	cfg = base()
	cfg.Auxiliary.BTW.Provider = "nope"
	if err := cfg.Validate(); err == nil {
		t.Fatal("invalid auxiliary.btw.provider accepted")
	}
}

// TestOutboxConfigSetGetRoundTrip pins config-set/get for the new keys,
// including the *bool enabled pointer and auxiliary.btw.model.
func TestOutboxConfigSetGetRoundTrip(t *testing.T) {
	cfg := DefaultConfig()
	if err := SetField(cfg, "gateway.outbox.max_attempts", "3"); err != nil {
		t.Fatalf("SetField max_attempts: %v", err)
	}
	if got, err := GetField(cfg, "gateway.outbox.max_attempts"); err != nil || got != "3" {
		t.Fatalf("GetField max_attempts = %q, %v", got, err)
	}
	if err := SetField(cfg, "gateway.outbox.enabled", "false"); err != nil {
		t.Fatalf("SetField enabled: %v", err)
	}
	if got, err := GetField(cfg, "gateway.outbox.enabled"); err != nil || got != "false" {
		t.Fatalf("GetField enabled = %q, %v", got, err)
	}
	if cfg.Gateway.Outbox.IsEnabled() {
		t.Fatal("enabled=false did not disable the outbox")
	}
	if err := SetField(cfg, "auxiliary.btw.model", "deepseek-chat"); err != nil {
		t.Fatalf("SetField btw.model: %v", err)
	}
	if got, err := GetField(cfg, "auxiliary.btw.model"); err != nil || got != "deepseek-chat" {
		t.Fatalf("GetField btw.model = %q, %v", got, err)
	}
}

// TestOutboxConfigStrictDecode verifies the strict YAML decoder accepts the
// new keys and reaches applyDefaults.
func TestOutboxConfigStrictDecode(t *testing.T) {
	var decoded Config
	src := "gateway:\n  outbox:\n    enabled: false\n    retry_secs: 60\nauxiliary:\n  btw:\n    model: m1\n"
	if err := decodeConfigYAML([]byte(src), &decoded); err != nil {
		t.Fatalf("strict decode: %v", err)
	}
	decoded.applyDefaults()
	if decoded.Gateway.Outbox.IsEnabled() {
		t.Fatal("decoded enabled=false ignored")
	}
	if decoded.Gateway.Outbox.RetrySecs != 60 {
		t.Fatalf("retry_secs = %d, want 60", decoded.Gateway.Outbox.RetrySecs)
	}
	// Zero fields gain defaults.
	if decoded.Gateway.Outbox.PollSecs != 5 || decoded.Gateway.Outbox.MaxAttempts != 8 {
		t.Fatalf("defaults not applied: %+v", decoded.Gateway.Outbox)
	}
	if decoded.Auxiliary.BTW.Model != "m1" {
		t.Fatalf("auxiliary.btw.model = %q", decoded.Auxiliary.BTW.Model)
	}
}
