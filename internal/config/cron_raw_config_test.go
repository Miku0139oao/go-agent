package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestCronRawConfigDefaults pins the zero-behavior-change defaults: raw
// delivery is off and the raw cap is the documented bound.
func TestCronRawConfigDefaults(t *testing.T) {
	cfg, _, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cron.DeliverRaw {
		t.Fatal("cron.deliver_raw defaults to true; want false")
	}
	// Pin the documented literal, not just "matches the constant": changing
	// the constant must fail this test.
	if cfg.Cron.RawOutputLimit != 20000 {
		t.Fatalf("cron.raw_output_limit = %d, want the documented 20000", cfg.Cron.RawOutputLimit)
	}
	if DefaultCronRawOutputLimit != 20000 {
		t.Fatalf("DefaultCronRawOutputLimit = %d, want the documented 20000", DefaultCronRawOutputLimit)
	}
}

// TestCronRawConfigYAMLAndSetField covers both the YAML keys and the
// `go-agent config set` reflection path the CLI uses.
func TestCronRawConfigYAMLAndSetField(t *testing.T) {
	home := t.TempDir()
	yaml := "cron:\n  deliver_raw: true\n  raw_output_limit: 32000\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	cfg, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Cron.DeliverRaw {
		t.Fatal("cron.deliver_raw did not decode")
	}
	if cfg.Cron.RawOutputLimit != 32000 {
		t.Fatalf("cron.raw_output_limit = %d, want 32000", cfg.Cron.RawOutputLimit)
	}

	if err := SetField(cfg, "cron.deliver_raw", "false"); err != nil {
		t.Fatalf("SetField(cron.deliver_raw): %v", err)
	}
	if cfg.Cron.DeliverRaw {
		t.Fatal("config set cron.deliver_raw false did not apply")
	}
	if err := SetField(cfg, "cron.raw_output_limit", "8000"); err != nil {
		t.Fatalf("SetField(cron.raw_output_limit): %v", err)
	}
	if cfg.Cron.RawOutputLimit != 8000 {
		t.Fatalf("config set cron.raw_output_limit = %d, want 8000", cfg.Cron.RawOutputLimit)
	}

	bad := DefaultConfig()
	bad.Cron.RawOutputLimit = -1
	if err := bad.Validate(); err == nil {
		t.Fatal("Validate accepted a negative cron.raw_output_limit")
	}
}
