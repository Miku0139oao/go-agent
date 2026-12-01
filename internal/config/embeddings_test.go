package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

func TestEmbeddingsDefaults(t *testing.T) {
	cfg := DefaultConfig()
	e := cfg.Embeddings
	if e.Enabled {
		t.Fatal("embeddings should be disabled by default")
	}
	if e.BaseURL != DefaultEmbeddingsBaseURL || e.APIKeyEnv != DefaultEmbeddingsAPIKeyEnv ||
		e.Model != DefaultEmbeddingsModel {
		t.Fatalf("embeddings endpoint defaults = %+v", e)
	}
	if e.Dimensions != 0 || e.PricePerMTok != 0 {
		t.Fatalf("dimensions/price should default to 0: %+v", e)
	}
	if e.TimeoutSecs != 5 || e.BatchSize != 32 || e.TopN != 50 || e.RRFK != 60 ||
		e.MaxScan != 5000 || e.IndexEverySecs != 15 {
		t.Fatalf("embeddings sizing defaults = %+v", e)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults should validate: %v", err)
	}
}

func TestEmbeddingsYAMLLoad(t *testing.T) {
	home := t.TempDir()
	paths := NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	yaml := `provider: openai
model: gpt-4o
embeddings:
  enabled: true
  base_url: http://127.0.0.1:9999/v1
  api_key_env: LOCAL_EMBED_KEY
  model: nomic-embed-text
  dimensions: 512
  timeout_seconds: 3
  batch_size: 16
  top_n: 40
  rrf_k: 30
  max_scan: 1000
  index_interval_seconds: 60
  price_input_per_mtok: 0.02
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := EmbeddingsConfig{
		Enabled: true, BaseURL: "http://127.0.0.1:9999/v1", APIKeyEnv: "LOCAL_EMBED_KEY",
		Model: "nomic-embed-text", Dimensions: 512, TimeoutSecs: 3, BatchSize: 16,
		TopN: 40, RRFK: 30, MaxScan: 1000, IndexEverySecs: 60, PricePerMTok: 0.02,
	}
	if cfg.Embeddings != want {
		t.Fatalf("loaded embeddings = %+v, want %+v", cfg.Embeddings, want)
	}

	// A partial block inherits the defaults for absent fields.
	yaml = "provider: openai\nmodel: gpt-4o\nembeddings:\n  enabled: true\n  dimensions: 256\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _, err = Load(home)
	if err != nil {
		t.Fatalf("Load partial: %v", err)
	}
	def := DefaultConfig().Embeddings
	if cfg.Embeddings.Dimensions != 256 {
		t.Fatalf("dimensions = %d", cfg.Embeddings.Dimensions)
	}
	if cfg.Embeddings.BaseURL != def.BaseURL || cfg.Embeddings.BatchSize != def.BatchSize ||
		cfg.Embeddings.MaxScan != def.MaxScan || cfg.Embeddings.TimeoutSecs != def.TimeoutSecs {
		t.Fatalf("partial embeddings = %+v", cfg.Embeddings)
	}
}

func TestEmbeddingsValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*EmbeddingsConfig)
		ok     bool
	}{
		{"disabled with zero-ish fields", func(*EmbeddingsConfig) {}, true},
		{"enabled valid", func(e *EmbeddingsConfig) { e.Enabled = true }, true},
		{"enabled ftp scheme", func(e *EmbeddingsConfig) { e.Enabled = true; e.BaseURL = "ftp://example.com" }, false},
		{"enabled malformed url", func(e *EmbeddingsConfig) { e.Enabled = true; e.BaseURL = "not a url" }, false},
		{"enabled empty host", func(e *EmbeddingsConfig) { e.Enabled = true; e.BaseURL = "https://" }, false},
		{"enabled empty key env", func(e *EmbeddingsConfig) { e.Enabled = true; e.APIKeyEnv = "" }, false},
		{"enabled empty model", func(e *EmbeddingsConfig) { e.Enabled = true; e.Model = "" }, false},
		{"negative dimensions", func(e *EmbeddingsConfig) { e.Dimensions = -1 }, false},
		{"batch size 65", func(e *EmbeddingsConfig) { e.BatchSize = 65 }, false},
		{"zero batch size", func(e *EmbeddingsConfig) { e.BatchSize = 0 }, false},
		{"top n 201", func(e *EmbeddingsConfig) { e.TopN = 201 }, false},
		{"top n 0", func(e *EmbeddingsConfig) { e.TopN = 0 }, false},
		{"rrf k 0", func(e *EmbeddingsConfig) { e.RRFK = 0 }, false},
		{"max scan 0", func(e *EmbeddingsConfig) { e.MaxScan = 0 }, false},
		{"max scan 200001", func(e *EmbeddingsConfig) { e.MaxScan = 200001 }, false},
		{"timeout 0", func(e *EmbeddingsConfig) { e.TimeoutSecs = 0 }, false},
		{"interval 0", func(e *EmbeddingsConfig) { e.IndexEverySecs = 0 }, false},
		{"negative price", func(e *EmbeddingsConfig) { e.PricePerMTok = -0.5 }, false},
		{"zero dimensions is legal", func(e *EmbeddingsConfig) { e.Dimensions = 0 }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg.Embeddings)
			err := cfg.Validate()
			if tc.ok && err != nil {
				t.Fatalf("Validate rejected a valid config: %v", err)
			}
			if !tc.ok {
				if err == nil {
					t.Fatal("Validate accepted an invalid config")
				}
				if !strings.HasPrefix(err.Error(), "config:") {
					t.Fatalf("error lacks the config: prefix: %v", err)
				}
			}
		})
	}
}

func TestEmbeddingsSetFieldRoundTrip(t *testing.T) {
	cfg := DefaultConfig()
	if err := SetField(cfg, "embeddings.enabled", "true"); err != nil {
		t.Fatalf("SetField enabled: %v", err)
	}
	if got, err := GetField(cfg, "embeddings.enabled"); err != nil || got != "true" {
		t.Fatalf("GetField enabled = %q, %v", got, err)
	}
	if err := SetField(cfg, "embeddings.batch_size", "48"); err != nil {
		t.Fatalf("SetField batch_size: %v", err)
	}
	if err := SetField(cfg, "embeddings.dimensions", "1536"); err != nil {
		t.Fatalf("SetField dimensions: %v", err)
	}
	if err := SetField(cfg, "embeddings.price_input_per_mtok", "0.02"); err != nil {
		t.Fatalf("SetField price: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config set values should validate: %v", err)
	}

	// config set bypasses applyDefaults, so an explicit zero must be rejected.
	if err := SetField(cfg, "embeddings.batch_size", "0"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("batch_size 0 accepted after config set")
	}
}

func TestEmbeddingsDefaultYAMLContainsNoSecret(t *testing.T) {
	text := DefaultYAML()
	for _, needle := range []string{"embeddings:", "base_url", "api_key_env", "max_scan", "message text", "disabled by default"} {
		if !strings.Contains(text, needle) {
			t.Fatalf("DefaultYAML missing %q:\n%s", needle, text)
		}
	}
	var parsed Config
	if err := yaml.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("DefaultYAML is not valid YAML: %v", err)
	}
	parsed.applyDefaults()
	if parsed.Embeddings != DefaultConfig().Embeddings {
		t.Fatalf("DefaultYAML embeddings = %+v", parsed.Embeddings)
	}
	// The template never carries a key value, only the env variable name.
	if strings.Contains(text, "api_key: ") || strings.Contains(text, "sk-proj-") || strings.Contains(text, "sk-ant-") {
		t.Fatalf("DefaultYAML appears to embed a secret:\n%s", text)
	}
}

func TestEmbeddingsRegisterActiveSecrets(t *testing.T) {
	const envName = "GO_AGENT_TEST_EMBED_SECRET"
	const secret = "emb-secret-value-12345"
	t.Setenv(envName, secret)
	cfg := DefaultConfig()
	cfg.Embeddings.APIKeyEnv = envName
	cfg.registerActiveSecrets()
	// RegisterSecret is process-wide; redaction proves it took effect.
	redacted := redact.Redact("key=" + secret)
	if strings.Contains(redacted, secret) {
		t.Fatalf("embeddings key was not registered for redaction: %q", redacted)
	}
}
