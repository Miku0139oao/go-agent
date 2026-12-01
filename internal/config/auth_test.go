package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAuthDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Auth.Mode != AuthModeAPIKey {
		t.Fatalf("auth.mode default = %q", cfg.Auth.Mode)
	}
}

func TestAuthValidation(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Auth.Mode = AuthModeSubscription
	if err := cfg.Validate(); err == nil {
		t.Fatal("subscription without a provider accepted")
	}
	cfg.Auth.Provider = "claude"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid subscription config rejected: %v", err)
	}
	cfg.Auth.Provider = "dropbox"
	if err := cfg.Validate(); err == nil {
		t.Fatal("unknown subscription provider accepted")
	}
	cfg.Auth.Provider = "claude"
	cfg.Auth.Mode = "carrier-pigeon"
	if err := cfg.Validate(); err == nil {
		t.Fatal("unknown auth mode accepted")
	}
}

func TestAuthYAMLLoad(t *testing.T) {
	home := t.TempDir()
	paths := NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	yaml := "provider: anthropic\nmodel: claude-sonnet-4-5\nauth:\n  mode: Subscription\n  provider: Claude\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, loaded, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Auth.Mode != AuthModeSubscription || cfg.Auth.Provider != "claude" {
		t.Fatalf("auth = %+v", cfg.Auth)
	}
	if loaded.AuthDir != filepath.Join(home, "auth") {
		t.Fatalf("auth dir = %q", loaded.AuthDir)
	}
	if info, err := os.Stat(loaded.AuthDir); err != nil || !info.IsDir() {
		t.Fatalf("auth dir missing: %v", err)
	}
}
