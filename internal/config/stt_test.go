package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSTTDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.STT.Enabled {
		t.Fatal("stt should be disabled by default")
	}
	if cfg.STT.BaseURL != DefaultSTTBaseURL || cfg.STT.APIKeyEnv != DefaultSTTAPIKeyEnv ||
		cfg.STT.Model != DefaultSTTModel {
		t.Fatalf("stt defaults = %+v", cfg.STT)
	}
}

func TestSTTValidation(t *testing.T) {
	cfg := DefaultConfig()
	cfg.STT.Enabled = true
	cfg.STT.BaseURL = "ftp://example.com"
	if err := cfg.Validate(); err == nil {
		t.Fatal("ftp base URL accepted")
	}
	cfg.STT.BaseURL = "not a url"
	if err := cfg.Validate(); err == nil {
		t.Fatal("malformed base URL accepted")
	}
	cfg.STT.BaseURL = "https://api.groq.com/openai/v1"
	cfg.STT.APIKeyEnv = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("empty api_key_env accepted while enabled")
	}
	cfg.STT.APIKeyEnv = "GROQ_API_KEY"
	cfg.STT.Model = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("empty model accepted while enabled")
	}
	cfg.STT.Model = "whisper-large-v3"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid stt config rejected: %v", err)
	}
}

func TestSTTYAMLLoad(t *testing.T) {
	home := t.TempDir()
	paths := NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	yaml := `provider: openai
model: gpt-4o
stt:
  enabled: true
  base_url: https://api.groq.com/openai/v1
  api_key_env: GROQ_API_KEY
  model: whisper-large-v3
  language: zh
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.STT.Enabled || cfg.STT.BaseURL != "https://api.groq.com/openai/v1" ||
		cfg.STT.APIKeyEnv != "GROQ_API_KEY" || cfg.STT.Model != "whisper-large-v3" ||
		cfg.STT.Language != "zh" {
		t.Fatalf("loaded stt = %+v", cfg.STT)
	}

	// Absent fields fall back to the defaults.
	yaml = "provider: openai\nmodel: gpt-4o\nstt:\n  enabled: true\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _, err = Load(home)
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if cfg.STT.BaseURL != DefaultSTTBaseURL || cfg.STT.APIKeyEnv != DefaultSTTAPIKeyEnv ||
		cfg.STT.Model != DefaultSTTModel {
		t.Fatalf("stt defaults not applied: %+v", cfg.STT)
	}
}
