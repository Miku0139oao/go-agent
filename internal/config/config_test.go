package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/hooks"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"gopkg.in/yaml.v3"
)

// preserveEnv snapshots keys and restores them when the test ends, so tests
// that touch the process environment stay isolated. (Loading a home never
// mutates the process environment; only explicit t.Setenv calls do.)
func preserveEnv(t *testing.T, keys ...string) {
	t.Helper()
	for _, key := range keys {
		key := key
		if v, ok := os.LookupEnv(key); ok {
			t.Cleanup(func() { _ = os.Setenv(key, v) })
		} else {
			t.Cleanup(func() { _ = os.Unsetenv(key) })
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestResolveHomeDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(EnvHome, dir)
	if got := ResolveHomeDir(); got != dir {
		t.Fatalf("ResolveHomeDir() = %q, want %q", got, dir)
	}

	// A blank override falls back to ~/.go-agent.
	t.Setenv(EnvHome, "   ")
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no user home: %v", err)
	}
	want := filepath.Join(userHome, DefaultHomeDirName)
	if got := ResolveHomeDir(); got != want {
		t.Fatalf("ResolveHomeDir() = %q, want %q", got, want)
	}
}

func TestNewPathsAndEnsureDirs(t *testing.T) {
	home := filepath.Join(t.TempDir(), "nested", "home")
	p := NewPaths(home)
	if p.Home != home {
		t.Fatalf("Home = %q", p.Home)
	}
	want := map[string]string{
		"ConfigFile":  filepath.Join(home, "config.yaml"),
		"EnvFile":     filepath.Join(home, ".env"),
		"StateDB":     filepath.Join(home, "state.db"),
		"WhatsAppDB":  filepath.Join(home, "whatsapp.db"),
		"SoulFile":    filepath.Join(home, "SOUL.md"),
		"MemoriesDir": filepath.Join(home, "memories"),
		"SkillsDir":   filepath.Join(home, "skills"),
	}
	got := map[string]string{
		"ConfigFile":  p.ConfigFile,
		"EnvFile":     p.EnvFile,
		"StateDB":     p.StateDB,
		"WhatsAppDB":  p.WhatsAppDB,
		"SoulFile":    p.SoulFile,
		"MemoriesDir": p.MemoriesDir,
		"SkillsDir":   p.SkillsDir,
	}
	for name, wantPath := range want {
		if got[name] != wantPath {
			t.Errorf("%s = %q, want %q", name, got[name], wantPath)
		}
	}

	if err := p.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	for _, dir := range []string{home, p.MemoriesDir, p.SkillsDir} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("%s not created: %v", dir, err)
		}
	}
	if err := p.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs second call: %v", err)
	}

	if got := NewPaths("").Home; got != DefaultHomeDirName {
		t.Fatalf("NewPaths(\"\").Home = %q", got)
	}
}

func TestLoadEnvFileMap(t *testing.T) {
	const (
		keyA = "GO_AGENT_TEST_ENV_A"
		keyB = "GO_AGENT_TEST_ENV_B"
		keyC = "GO_AGENT_TEST_ENV_C"
		keyD = "GO_AGENT_TEST_ENV_D"
		keyE = "GO_AGENT_TEST_ENV_E"
		keyF = "GO_AGENT_TEST_ENV_F"
		keyG = "GO_AGENT_TEST_ENV_G"
		keyH = "GO_AGENT_TEST_ENV_H"
		keyI = "GO_AGENT_TEST_ENV_I"
		keyJ = "GO_AGENT_TEST_ENV_J"
		keyK = "GO_AGENT_TEST_ENV_K"
	)
	preserveEnv(t, keyA, keyB, keyC, keyD, keyE, keyF, keyG, keyH, keyI, keyJ, keyK)
	t.Setenv(keyK, "process-wins")

	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := strings.Join([]string{
		"# a comment",
		"",
		keyA + "=from-file",
		`export ` + keyB + `="quoted value"`,
		keyC + "='single quoted'",
		"   " + keyD + " = spaced value   ",
		keyE + "=",
		`GO_AGENT_TEST_ENV_F="a\"b"`,
		keyG + "=has=equals",
		keyH + "=line1\r",
		keyI + "=line2",
		"not a statement",
		"export  " + keyJ + "=tabbed",
		keyK + "=from-file",
	}, "\n")
	writeFile(t, path, content)

	values, err := LoadEnvFileMap(path)
	if err != nil {
		t.Fatalf("LoadEnvFileMap: %v", err)
	}

	wantFile := map[string]string{
		keyA: "from-file",
		keyB: "quoted value",
		keyC: "single quoted",
		keyD: "spaced value",
		keyE: "",
		keyF: `a"b`,
		keyG: "has=equals",
		keyH: "line1",
		keyI: "line2",
		keyJ: "tabbed",
		keyK: "from-file",
	}
	for key, wantValue := range wantFile {
		if got := values[key]; got != wantValue {
			t.Errorf("file map %s = %q, want %q", key, got, wantValue)
		}
	}
	// Loading is pure parsing: nothing enters the process environment.
	for _, key := range []string{keyA, keyB, keyC, keyD, keyE, keyF, keyG, keyH, keyI, keyJ} {
		if got, ok := os.LookupEnv(key); ok {
			t.Errorf("%s leaked into the process environment as %q", key, got)
		}
	}

	// The resolver prefers the process value but still exposes the file value.
	resolver := NewEnvResolver(values)
	if got := resolver.Get(keyK); got != "process-wins" {
		t.Errorf("resolver %s = %q, want the process value", keyK, got)
	}
	if got := resolver.Get(keyA); got != "from-file" {
		t.Errorf("resolver %s = %q, want the file value", keyA, got)
	}
	if _, ok := resolver.Lookup("GO_AGENT_TEST_ENV_ABSENT"); ok {
		t.Error("resolver resolved an absent key")
	}
}

func TestLoadEnvFileMapMissingAndEmpty(t *testing.T) {
	values, err := LoadEnvFileMap(filepath.Join(t.TempDir(), "does-not-exist"))
	if err != nil {
		t.Fatalf("missing file should be nil, got %v", err)
	}
	if len(values) != 0 {
		t.Fatalf("missing file returned %d values", len(values))
	}
	if _, err := LoadEnvFileMap(""); err != nil {
		t.Fatalf("empty path should be nil, got %v", err)
	}
}

func TestExpandEnvString(t *testing.T) {
	t.Setenv("GO_AGENT_TEST_EXPAND", "world")
	got := ExpandEnvString("hello $GO_AGENT_TEST_EXPAND and ${GO_AGENT_TEST_EXPAND}")
	if want := "hello world and world"; got != want {
		t.Fatalf("ExpandEnvString = %q, want %q", got, want)
	}
}

func TestExpandEnvMap(t *testing.T) {
	if got := ExpandEnvMap(nil); got != nil {
		t.Fatalf("ExpandEnvMap(nil) = %v, want nil", got)
	}

	t.Setenv("GO_AGENT_TEST_PORT", "8080")
	in := map[string]string{
		"HOST":    "example.com",
		"BASE":    "http://${HOST}",
		"URL":     "${BASE}:${GO_AGENT_TEST_PORT}",
		"PLAIN":   "no refs",
		"CYCLE_A": "${CYCLE_B}",
		"CYCLE_B": "${CYCLE_A}",
	}
	out := ExpandEnvMap(in)
	if out["BASE"] != "http://example.com" {
		t.Errorf("BASE = %q", out["BASE"])
	}
	if out["URL"] != "http://example.com:8080" {
		t.Errorf("URL = %q", out["URL"])
	}
	if out["PLAIN"] != "no refs" {
		t.Errorf("PLAIN = %q", out["PLAIN"])
	}
	// Cycles terminate and leave a reference behind instead of looping.
	if !strings.Contains(out["CYCLE_A"], "${CYCLE_") {
		t.Errorf("CYCLE_A = %q, want an unresolved reference", out["CYCLE_A"])
	}
	// The input map is not mutated.
	if in["URL"] != "${BASE}:${GO_AGENT_TEST_PORT}" {
		t.Errorf("input map mutated: %q", in["URL"])
	}
}

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Provider != "openai" || cfg.Model != "gpt-4o" {
		t.Fatalf("provider/model = %q/%q", cfg.Provider, cfg.Model)
	}
	if cfg.BaseURL != "" || cfg.APIKeyEnv != "" || cfg.SummaryModel != "" {
		t.Fatalf("optional strings should be empty: %+v", cfg)
	}
	if cfg.ContextWindow != 128000 || cfg.MaxTokens != 8192 {
		t.Fatalf("context/max tokens = %d/%d", cfg.ContextWindow, cfg.MaxTokens)
	}
	if cfg.CompressThreshold != 0.65 {
		t.Fatalf("compress threshold = %v", cfg.CompressThreshold)
	}
	if cfg.ApprovalMode != "ask" || cfg.MaxIterations != DefaultMaxIterations {
		t.Fatalf("approval/max iterations = %q/%d", cfg.ApprovalMode, cfg.MaxIterations)
	}
	if cfg.IdleTimeoutSeconds != 120 {
		t.Fatalf("idle timeout = %d, want 120", cfg.IdleTimeoutSeconds)
	}
	if cfg.Compression.ProtectLastN != 12 {
		t.Fatalf("protect_last_n = %d, want 12", cfg.Compression.ProtectLastN)
	}
	if !cfg.MCP.Lazy() {
		t.Fatal("lazy MCP tools should be enabled by default")
	}
	if cfg.Budget.OnExceed != BudgetPause || cfg.Budget.DailyUSDLimit != 0 || cfg.Budget.SessionUSDLimit != 0 {
		t.Fatalf("budget defaults = %+v", cfg.Budget)
	}
	if cfg.Memory.MemoryCharLimit != 2200 || cfg.Memory.UserCharLimit != 1375 || cfg.Memory.NudgeTurns != 10 {
		t.Fatalf("memory defaults = %+v", cfg.Memory)
	}
	if cfg.Subagent.MaxConcurrent != 3 || cfg.Subagent.MaxDepth != 1 || cfg.Subagent.MaxIterations != DefaultSubagentMaxIterations {
		t.Fatalf("subagent defaults = %+v", cfg.Subagent)
	}
	if cfg.Web.SearchProvider != "auto" || cfg.Web.MaxExtractChars != 16000 {
		t.Fatalf("web defaults = %+v", cfg.Web)
	}
	if cfg.MCPServers == nil {
		t.Fatal("MCPServers should be an initialized (possibly empty) map")
	}
	if cfg.Gateway.Discord.TokenEnv != "DISCORD_BOT_TOKEN" {
		t.Fatalf("discord token env = %q", cfg.Gateway.Discord.TokenEnv)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults should validate: %v", err)
	}
}

func TestDefaultYAML(t *testing.T) {
	text := DefaultYAML()
	if !strings.Contains(text, "# go-agent configuration") {
		t.Fatalf("missing header: %q", text)
	}
	var cfg Config
	if err := yaml.Unmarshal([]byte(text), &cfg); err != nil {
		t.Fatalf("DefaultYAML is not valid YAML: %v", err)
	}
	cfg.applyDefaults()
	def := DefaultConfig()
	if cfg.Provider != def.Provider || cfg.Model != def.Model {
		t.Fatalf("provider/model = %q/%q", cfg.Provider, cfg.Model)
	}
	if cfg.ContextWindow != def.ContextWindow || cfg.MaxTokens != def.MaxTokens {
		t.Fatalf("context/max tokens = %d/%d", cfg.ContextWindow, cfg.MaxTokens)
	}
	if cfg.Memory.NudgeTurns != def.Memory.NudgeTurns {
		t.Fatalf("nudges = %d", cfg.Memory.NudgeTurns)
	}
	if cfg.Gateway.Discord.TokenEnv != def.Gateway.Discord.TokenEnv {
		t.Fatalf("discord token env = %q", cfg.Gateway.Discord.TokenEnv)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultYAML should validate: %v", err)
	}
}

func TestLoadDefaults(t *testing.T) {
	home := t.TempDir()
	cfg, paths, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if paths.Home != home {
		t.Fatalf("paths.Home = %q", paths.Home)
	}
	if cfg.Provider != DefaultProvider || cfg.Model != DefaultModel {
		t.Fatalf("provider/model = %q/%q", cfg.Provider, cfg.Model)
	}
	if cfg.Memory.MemoryCharLimit != DefaultMemoryCharLimit {
		t.Fatalf("memory limit = %d", cfg.Memory.MemoryCharLimit)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("loaded defaults invalid: %v", err)
	}
}

func TestLoadMergesPartialConfigAndEnv(t *testing.T) {
	const key = "GO_AGENT_TEST_LOAD_KEY"
	preserveEnv(t, key)
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".env"), key+"=secret-key\n")
	writeFile(t, filepath.Join(home, "config.yaml"), `
model: test-model
api_key_env: GO_AGENT_TEST_LOAD_KEY
compress_threshold: 0.5
memory:
  nudge_turns: 3
skills:
  extra_dirs:
    - /opt/skills
mcp_servers:
  fs:
    command: npx
    args: ["-y", "server-fs"]
    enabled: false
    include: ["read_*"]
    exclude: ["delete_*"]
  remote:
    transport: http
    url: https://mcp.example.com/mcp
    oauth:
      client_id: go-agent-client
      client_secret_env: MCP_REMOTE_SECRET
      scopes: [mcp.read]
      redirect_url: http://127.0.0.1:9876/callback
mcp:
  lazy_tools: false
auxiliary:
  compression: { provider: "openai", model: "gpt-4o-mini" }
  title: { model: "gpt-4o-mini" }
  review: { provider: "anthropic", model: "claude-haiku-4-5" }
budget:
  daily_usd_limit: 5
  session_usd_limit: 1.5
  on_exceed: warn
  prices:
    my-model: { input_per_mtok: 1, output_per_mtok: 2 }
gateway:
  discord:
    enabled: true
    allowed_user_ids: ["123"]
    allowed_channel_ids: ["456"]
    free_response_channel_ids: ["789"]
`)

	cfg, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Model != "test-model" {
		t.Fatalf("model = %q", cfg.Model)
	}
	if cfg.Provider != DefaultProvider || cfg.ContextWindow != DefaultContextWindow {
		t.Fatalf("defaults not merged: %+v", cfg)
	}
	if cfg.CompressThreshold != 0.5 {
		t.Fatalf("threshold = %v", cfg.CompressThreshold)
	}
	if cfg.Memory.NudgeTurns != 3 || cfg.Memory.MemoryCharLimit != DefaultMemoryCharLimit {
		t.Fatalf("memory = %+v", cfg.Memory)
	}
	if len(cfg.Skills.ExtraDirs) != 1 || cfg.Skills.ExtraDirs[0] != "/opt/skills" {
		t.Fatalf("skills = %+v", cfg.Skills)
	}
	srv, ok := cfg.MCPServers["fs"]
	if !ok {
		t.Fatal("mcp server fs missing")
	}
	if srv.IsEnabled() {
		t.Fatal("fs should be disabled")
	}
	if srv.Command != "npx" || len(srv.Args) != 2 {
		t.Fatalf("mcp server = %+v", srv)
	}
	if len(srv.Include) != 1 || srv.Include[0] != "read_*" || len(srv.Exclude) != 1 || srv.Exclude[0] != "delete_*" {
		t.Fatalf("mcp server filters = %+v", srv)
	}
	remote, ok := cfg.MCPServers["remote"]
	if !ok {
		t.Fatal("mcp server remote missing")
	}
	if remote.OAuth == nil {
		t.Fatal("remote oauth config missing")
	}
	if remote.OAuth.ClientID != "go-agent-client" ||
		remote.OAuth.ClientSecretEnv != "MCP_REMOTE_SECRET" ||
		len(remote.OAuth.Scopes) != 1 || remote.OAuth.Scopes[0] != "mcp.read" ||
		remote.OAuth.RedirectURL != "http://127.0.0.1:9876/callback" {
		t.Fatalf("remote oauth = %+v", remote.OAuth)
	}
	if cfg.MCP.Lazy() {
		t.Fatal("mcp.lazy_tools: false was not honoured")
	}
	if cfg.Auxiliary.Compression.Provider != "openai" || cfg.Auxiliary.Compression.Model != "gpt-4o-mini" {
		t.Fatalf("auxiliary compression = %+v", cfg.Auxiliary.Compression)
	}
	if cfg.Auxiliary.Title.Provider != "" || cfg.Auxiliary.Title.Model != "gpt-4o-mini" {
		t.Fatalf("auxiliary title = %+v", cfg.Auxiliary.Title)
	}
	if !cfg.Auxiliary.Review.Configured() || cfg.Auxiliary.Review.Provider != "anthropic" {
		t.Fatalf("auxiliary review = %+v", cfg.Auxiliary.Review)
	}
	if cfg.Budget.DailyUSDLimit != 5 || cfg.Budget.SessionUSDLimit != 1.5 || cfg.Budget.OnExceed != BudgetWarn {
		t.Fatalf("budget = %+v", cfg.Budget)
	}
	if price, ok := cfg.Budget.Prices["my-model"]; !ok || price.InputPerMTok != 1 || price.OutputPerMTok != 2 {
		t.Fatalf("budget prices = %+v", cfg.Budget.Prices)
	}
	if !cfg.Gateway.Discord.Enabled || len(cfg.Gateway.Discord.AllowedUserIDs) != 1 {
		t.Fatalf("gateway = %+v", cfg.Gateway)
	}
	if got := cfg.Gateway.Discord.AllowedChannelIDs; len(got) != 1 || got[0] != "456" {
		t.Fatalf("allowed_channel_ids = %v", got)
	}
	if got := cfg.Gateway.Discord.FreeResponseChannelIDs; len(got) != 1 || got[0] != "789" {
		t.Fatalf("free_response_channel_ids = %v", got)
	}
	if cfg.Gateway.Discord.TokenEnv != DefaultDiscordTokenEnv {
		t.Fatalf("token env = %q", cfg.Gateway.Discord.TokenEnv)
	}
	if got := cfg.ResolveAPIKey(); got != "secret-key" {
		t.Fatalf("ResolveAPIKey = %q", got)
	}
}

func TestLoadRejectsInvalidConfig(t *testing.T) {
	cases := map[string]string{
		"bad yaml":        "provider: [unclosed\n",
		"bad approval":    "approval_mode: sometimes\n",
		"bad threshold":   "compress_threshold: 2.0\n",
		"bad max tokens":  "max_tokens: -5\n",
		"bad memory size": "memory:\n  memory_char_limit: -1\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			writeFile(t, filepath.Join(home, "config.yaml"), content)
			if _, _, err := Load(home); err == nil {
				t.Fatalf("Load accepted invalid config %q", content)
			}
		})
	}
}

func TestSaveRoundTrip(t *testing.T) {
	home := t.TempDir()
	paths := NewPaths(home)

	cfg := DefaultConfig()
	cfg.Model = "saved-model"
	cfg.ApprovalMode = "yolo"
	cfg.Memory.NudgeTurns = 4
	cfg.Gateway.Discord.Enabled = true
	cfg.Gateway.Discord.AllowedUserIDs = []string{"42", "43"}
	cfg.MCPServers["demo"] = MCPServerConfig{Command: "demo-server", URL: "http://localhost:9000"}

	if err := Save(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(paths.ConfigFile)
	if err != nil || info.Size() == 0 {
		t.Fatalf("saved file missing or empty: %v", err)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}

	loaded, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Model != "saved-model" || loaded.ApprovalMode != "yolo" {
		t.Fatalf("loaded = %+v", loaded)
	}
	if loaded.Memory.NudgeTurns != 4 {
		t.Fatalf("nudges = %d", loaded.Memory.NudgeTurns)
	}
	if !loaded.Gateway.Discord.Enabled || len(loaded.Gateway.Discord.AllowedUserIDs) != 2 {
		t.Fatalf("discord = %+v", loaded.Gateway.Discord)
	}
	demo, ok := loaded.MCPServers["demo"]
	if !ok || demo.Command != "demo-server" || demo.URL != "http://localhost:9000" {
		t.Fatalf("mcp demo = %+v (ok=%v)", demo, ok)
	}

	// Saving again atomically replaces the previous file.
	loaded.Model = "second-model"
	if err := Save(paths.ConfigFile, loaded); err != nil {
		t.Fatalf("Save second time: %v", err)
	}
	again, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load second time: %v", err)
	}
	if again.Model != "second-model" {
		t.Fatalf("model after overwrite = %q", again.Model)
	}
}

func TestSaveCreatesParentDirsAndValidatesInput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "config.yaml")
	if err := Save(path, DefaultConfig()); err != nil {
		t.Fatalf("Save nested: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("nested config not written: %v", err)
	}
	if err := Save(path, nil); err == nil {
		t.Fatal("Save(nil) should fail")
	}
	if err := Save("  ", DefaultConfig()); err == nil {
		t.Fatal("Save(empty path) should fail")
	}
}

func TestResolveAPIKey(t *testing.T) {
	const explicitKey = "GO_AGENT_TEST_API_KEY"
	tests := []struct {
		name      string
		provider  string
		apiKeyEnv string
		values    map[string]string
		want      string
	}{
		{
			name:     "anthropic conventional",
			provider: "anthropic",
			values:   map[string]string{"ANTHROPIC_API_KEY": "sk-ant"},
			want:     "sk-ant",
		},
		{
			name:     "anthropic ignores openai",
			provider: "anthropic",
			values:   map[string]string{"OPENAI_API_KEY": "sk-openai"},
			want:     "",
		},
		{
			name:     "claude alias uses the anthropic key",
			provider: "claude",
			values:   map[string]string{"ANTHROPIC_API_KEY": "sk-ant", "OPENAI_API_KEY": "sk-openai"},
			want:     "sk-ant",
		},
		{
			name:     "claude alias never reads the openai key",
			provider: "claude",
			values:   map[string]string{"OPENAI_API_KEY": "sk-openai"},
			want:     "",
		},
		{
			name:     "openai prefers openai key",
			provider: "openai",
			values:   map[string]string{"OPENAI_API_KEY": "sk-openai", "OPENROUTER_API_KEY": "sk-or"},
			want:     "sk-openai",
		},
		{
			name:     "openai falls back to openrouter",
			provider: "openai",
			values:   map[string]string{"OPENROUTER_API_KEY": "sk-or"},
			want:     "sk-or",
		},
		{
			name:     "openrouter prefers openrouter key",
			provider: "openrouter",
			values:   map[string]string{"OPENAI_API_KEY": "sk-openai", "OPENROUTER_API_KEY": "sk-or"},
			want:     "sk-or",
		},
		{
			name:      "explicit env wins",
			provider:  "openai",
			apiKeyEnv: explicitKey,
			values:    map[string]string{"OPENAI_API_KEY": "sk-openai", explicitKey: "sk-explicit"},
			want:      "sk-explicit",
		},
		{
			name:      "empty explicit env falls back",
			provider:  "openai",
			apiKeyEnv: explicitKey,
			values:    map[string]string{"OPENAI_API_KEY": "sk-openai"},
			want:      "sk-openai",
		},
		{
			name:     "nothing set",
			provider: "openai",
			want:     "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_API_KEY", "")
			t.Setenv("OPENAI_API_KEY", "")
			t.Setenv("OPENROUTER_API_KEY", "")
			t.Setenv(explicitKey, "")
			for key, value := range tc.values {
				t.Setenv(key, value)
			}
			cfg := DefaultConfig()
			cfg.Provider = tc.provider
			cfg.APIKeyEnv = tc.apiKeyEnv
			if got := cfg.ResolveAPIKey(); got != tc.want {
				t.Fatalf("ResolveAPIKey() = %q, want %q", got, tc.want)
			}
		})
	}

	var nilCfg *Config
	if got := nilCfg.ResolveAPIKey(); got != "" {
		t.Fatalf("nil config key = %q", got)
	}
}

func TestSetFieldAndGetField(t *testing.T) {
	cfg := DefaultConfig()
	cases := []struct{ path, value, want string }{
		{"model", "claude-sonnet-5", "claude-sonnet-5"},
		{"provider", "anthropic", "anthropic"},
		{"base_url", "http://localhost:11434/v1", "http://localhost:11434/v1"},
		{"context_window", "64000", "64000"},
		{"max_tokens", "4096", "4096"},
		{"compress_threshold", "0.5", "0.5"},
		{"summary_model", "small-model", "small-model"},
		{"approval_mode", "YOLO", "yolo"},
		{"max_iterations", "10", "10"},
		{"memory.memory_char_limit", "3000", "3000"},
		{"memory.nudge_turns", "5", "5"},
		{"subagent.max_depth", "2", "2"},
		{"web.search_provider", "brave", "brave"},
		{"web.max_extract_chars", "9000", "9000"},
		{"skills.extra_dirs", "a, b , c", "a,b,c"},
		{"skills.disabled", "", ""},
		{"gateway.whatsapp.enabled", "true", "true"},
		{"gateway.whatsapp.allowed_phones", "+1,+2", "+1,+2"},
		{"gateway.discord.enabled", "true", "true"},
		{"gateway.discord.token_env", "MY_DISCORD_TOKEN", "MY_DISCORD_TOKEN"},
		{"gateway.mid_turn", "QUEUE", "queue"},
		{"mcp_servers.fs.command", "npx", "npx"},
		{"mcp_servers.fs.args", "-y,server-fs", "-y,server-fs"},
		{"mcp_servers.fs.enabled", "false", "false"},
		{"mcp_servers.fs.headers.Authorization", "Bearer t", "Bearer t"},
		{"MEMORY.NudgeTurns", "7", "7"},
	}
	for _, tc := range cases {
		if err := SetField(cfg, tc.path, tc.value); err != nil {
			t.Fatalf("SetField(%q, %q): %v", tc.path, tc.value, err)
		}
		got, err := GetField(cfg, tc.path)
		if err != nil {
			t.Fatalf("GetField(%q): %v", tc.path, err)
		}
		if got != tc.want {
			t.Fatalf("GetField(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}

	if cfg.Memory.NudgeTurns != 7 {
		t.Fatalf("nudges = %d", cfg.Memory.NudgeTurns)
	}
	if cfg.ApprovalMode != "yolo" {
		t.Fatalf("approval mode = %q", cfg.ApprovalMode)
	}
	if got := cfg.Skills.ExtraDirs; len(got) != 3 || got[0] != "a" || got[2] != "c" {
		t.Fatalf("extra dirs = %#v", got)
	}
	fs := cfg.MCPServers["fs"]
	if fs.IsEnabled() {
		t.Fatal("fs should be disabled")
	}
	if fs.Headers["Authorization"] != "Bearer t" {
		t.Fatalf("headers = %#v", fs.Headers)
	}
	if len(fs.Args) != 2 {
		t.Fatalf("args = %#v", fs.Args)
	}
	if cfg.Gateway.Discord.TokenEnv != "MY_DISCORD_TOKEN" {
		t.Fatalf("discord token env = %q", cfg.Gateway.Discord.TokenEnv)
	}
}

func TestSetFieldErrors(t *testing.T) {
	cfg := DefaultConfig()
	if err := SetField(nil, "model", "x"); err == nil {
		t.Fatal("nil config should fail")
	}
	errCases := []struct{ path, value string }{
		{"", "x"},
		{"..", "x"},
		{"nope", "x"},
		{"memory.nope", "x"},
		{"context_window", "abc"},
		{"gateway.discord.enabled", "maybe"},
		{"gateway.mid_turn", "sometimes"},
		{"approval_mode", "sometimes"},
		{"compress_threshold", "2"},
		{"compress_threshold", "abc"},
		{"memory", "x"},
		{"mcp_servers", "x"},
	}
	for _, tc := range errCases {
		if err := SetField(cfg, tc.path, tc.value); err == nil {
			t.Fatalf("SetField(%q, %q) should fail", tc.path, tc.value)
		}
	}
	if cfg.ApprovalMode != DefaultApprovalMode {
		t.Fatalf("approval mode changed on error: %q", cfg.ApprovalMode)
	}
	if cfg.CompressThreshold != DefaultCompressThreshold {
		t.Fatalf("threshold changed on error: %v", cfg.CompressThreshold)
	}
}

func TestGetFieldErrors(t *testing.T) {
	cfg := DefaultConfig()
	errCases := []string{
		"",
		"..",
		"nope",
		"memory.nope",
		"memory",
		"mcp_servers",
		"mcp_servers.absent.url",
	}
	for _, path := range errCases {
		if _, err := GetField(cfg, path); err == nil {
			t.Fatalf("GetField(%q) should fail", path)
		}
	}
	if _, err := GetField(nil, "model"); err == nil {
		t.Fatal("nil config should fail")
	}
	if got, err := GetField(cfg, "gateway.discord.token_env"); err != nil || got != DefaultDiscordTokenEnv {
		t.Fatalf("token env = %q, %v", got, err)
	}
}

func TestMCPIsEnabled(t *testing.T) {
	on := true
	off := false
	cases := []struct {
		srv  MCPServerConfig
		want bool
	}{
		{MCPServerConfig{}, true},
		{MCPServerConfig{Enabled: &on}, true},
		{MCPServerConfig{Enabled: &off}, false},
	}
	for _, tc := range cases {
		if got := tc.srv.IsEnabled(); got != tc.want {
			t.Fatalf("IsEnabled() = %v, want %v for %+v", got, tc.want, tc.srv)
		}
	}
}

func TestValidate(t *testing.T) {
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
	var nilCfg *Config
	if err := nilCfg.Validate(); err == nil {
		t.Fatal("nil config should be invalid")
	}

	mutate := []func(c *Config){
		func(c *Config) { c.Provider = " " },
		func(c *Config) { c.ApprovalMode = "always" },
		func(c *Config) { c.CompressThreshold = 0 },
		func(c *Config) { c.CompressThreshold = 1.01 },
		func(c *Config) { c.ContextWindow = 0 },
		func(c *Config) { c.MaxTokens = -1 },
		func(c *Config) { c.MaxIterations = 0 },
		func(c *Config) { c.Memory.MemoryCharLimit = 0 },
		func(c *Config) { c.Memory.UserCharLimit = 0 },
		func(c *Config) { c.Memory.NudgeTurns = 0 },
		func(c *Config) { c.Subagent.MaxConcurrent = 0 },
		func(c *Config) { c.Subagent.MaxDepth = -1 },
		func(c *Config) { c.Subagent.MaxIterations = 0 },
		func(c *Config) { c.Web.MaxExtractChars = 0 },
		func(c *Config) { c.Auxiliary.Title.Provider = "nope" },
		func(c *Config) { c.Auxiliary.Compression.Provider = "nope" },
		func(c *Config) { c.Budget.OnExceed = "explode" },
		func(c *Config) { c.Budget.DailyUSDLimit = -1 },
		func(c *Config) { c.Budget.Prices = map[string]PriceConfig{"x": {InputPerMTok: -1}} },
	}
	for i, mutateFn := range mutate {
		cfg := DefaultConfig()
		mutateFn(cfg)
		if err := cfg.Validate(); err == nil {
			t.Fatalf("mutation %d should be invalid: %+v", i, cfg)
		}
	}
}

func TestValidateSandboxExtraArgs(t *testing.T) {
	base := DefaultConfig()
	base.Sandbox.Backend = "docker"

	blocked := []string{
		"--privileged",
		"--volume=/:/host",
		"--network=host",
		"-v/:/host",
		"-u0",
		"-ditv/:/host",
		"-m16g",
	}
	for _, arg := range blocked {
		cfg := *base
		cfg.Sandbox.ExtraArgs = []string{arg}
		err := cfg.Validate()
		if err == nil {
			t.Errorf("Validate() with extra_args %q = nil, want error", arg)
		} else if !strings.Contains(err.Error(), arg) {
			t.Errorf("Validate() error %q does not mention %q", err, arg)
		}
	}

	allowed := []string{"-eFOO=bar", "-p8080:80", "--cap-drop=ALL", "--env=USER=root", "--privileged=false"}
	for _, arg := range allowed {
		cfg := *base
		cfg.Sandbox.ExtraArgs = []string{"--env", "FOO=bar", arg}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate() with extra_args %q = %v, want nil", arg, err)
		}
	}
}

func TestValidateAcceptsEveryApprovalMode(t *testing.T) {
	for _, mode := range []string{ApprovalAsk, ApprovalAskAll, ApprovalDenyDangerous, ApprovalYOLO} {
		cfg := DefaultConfig()
		cfg.ApprovalMode = mode
		if err := cfg.Validate(); err != nil {
			t.Fatalf("approval mode %q should be valid: %v", mode, err)
		}
	}
	if ApprovalAskAll != "ask-all" {
		t.Fatalf("ApprovalAskAll = %q, want %q", ApprovalAskAll, "ask-all")
	}
}

func TestLoadAskAllApprovalMode(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, "config.yaml"), "approval_mode: ask-all\n")
	cfg, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load with ask-all: %v", err)
	}
	if cfg.ApprovalMode != ApprovalAskAll {
		t.Fatalf("approval mode = %q, want %q", cfg.ApprovalMode, ApprovalAskAll)
	}
}

func TestLoadPreservesProviderAliases(t *testing.T) {
	// internal/llm understands several OpenAI-compatible provider kinds; the
	// config layer must not reject them.
	for _, provider := range []string{"openai", "anthropic", "openrouter", "ollama", "lmstudio", "custom"} {
		home := t.TempDir()
		writeFile(t, filepath.Join(home, "config.yaml"), "provider: "+provider+"\n")
		cfg, _, err := Load(home)
		if err != nil {
			t.Fatalf("provider %q rejected: %v", provider, err)
		}
		if cfg.Provider != provider {
			t.Fatalf("provider = %q, want %q", cfg.Provider, provider)
		}
	}
}

func TestRetryAndFallbackDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Retry.MaxRetries != DefaultRetryMaxRetries {
		t.Fatalf("retry.max_retries = %d, want %d", cfg.Retry.MaxRetries, DefaultRetryMaxRetries)
	}
	if cfg.Retry.InitialBackoffMs != DefaultRetryInitialBackoffMs {
		t.Fatalf("retry.initial_backoff_ms = %d, want %d", cfg.Retry.InitialBackoffMs, DefaultRetryInitialBackoffMs)
	}
	if cfg.Retry.MaxBackoffMs != DefaultRetryMaxBackoffMs {
		t.Fatalf("retry.max_backoff_ms = %d, want %d", cfg.Retry.MaxBackoffMs, DefaultRetryMaxBackoffMs)
	}
	if cfg.Fallback.Enabled() {
		t.Fatalf("fallback should be disabled by default: %+v", cfg.Fallback)
	}
	if cfg.Fallback.Provider != "" || cfg.Fallback.Model != "" || cfg.Fallback.BaseURL != "" || cfg.Fallback.APIKeyEnv != "" {
		t.Fatalf("fallback should be empty by default: %+v", cfg.Fallback)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults should validate: %v", err)
	}

	text := DefaultYAML()
	for _, needle := range []string{"retry:", "max_retries", "initial_backoff_ms", "max_backoff_ms", "fallback:"} {
		if !strings.Contains(text, needle) {
			t.Fatalf("DefaultYAML missing %q:\n%s", needle, text)
		}
	}
}

func TestLoadRetryAndFallback(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, "config.yaml"), `
retry:
  max_retries: 5
  initial_backoff_ms: 100
fallback:
  provider: anthropic
  model: claude-sonnet-5
  base_url: https://api.anthropic.com
  api_key_env: GO_AGENT_TEST_FALLBACK_KEY
`)

	cfg, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Retry.MaxRetries != 5 || cfg.Retry.InitialBackoffMs != 100 {
		t.Fatalf("retry = %+v", cfg.Retry)
	}
	if cfg.Retry.MaxBackoffMs != DefaultRetryMaxBackoffMs {
		t.Fatalf("retry.max_backoff_ms default lost: %d", cfg.Retry.MaxBackoffMs)
	}
	if !cfg.Fallback.Enabled() {
		t.Fatalf("fallback should be enabled: %+v", cfg.Fallback)
	}
	if cfg.Fallback.Provider != "anthropic" || cfg.Fallback.Model != "claude-sonnet-5" ||
		cfg.Fallback.BaseURL != "https://api.anthropic.com" ||
		cfg.Fallback.APIKeyEnv != "GO_AGENT_TEST_FALLBACK_KEY" {
		t.Fatalf("fallback = %+v", cfg.Fallback)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	// An explicit max_retries of zero disables retries and survives Load.
	home = t.TempDir()
	writeFile(t, filepath.Join(home, "config.yaml"), "retry:\n  max_retries: 0\n")
	cfg, _, err = Load(home)
	if err != nil {
		t.Fatalf("Load with zero retries: %v", err)
	}
	if cfg.Retry.MaxRetries != 0 {
		t.Fatalf("retry.max_retries = %d, want 0 (disabled)", cfg.Retry.MaxRetries)
	}
	if cfg.Retry.InitialBackoffMs != DefaultRetryInitialBackoffMs || cfg.Retry.MaxBackoffMs != DefaultRetryMaxBackoffMs {
		t.Fatalf("backoff defaults not applied: %+v", cfg.Retry)
	}
}

func TestValidateRetryAndFallback(t *testing.T) {
	mutate := []func(c *Config){
		func(c *Config) { c.Retry.MaxRetries = -1 },
		func(c *Config) { c.Retry.InitialBackoffMs = -1 },
		func(c *Config) { c.Retry.MaxBackoffMs = -1 },
		func(c *Config) { c.Fallback.Provider = "unknown-provider" },
	}
	for i, mutateFn := range mutate {
		cfg := DefaultConfig()
		mutateFn(cfg)
		if err := cfg.Validate(); err == nil {
			t.Fatalf("mutation %d should be invalid: %+v", i, cfg)
		}
	}

	valid := DefaultConfig()
	valid.Retry = RetryConfig{} // zero disables retries, still valid
	if err := valid.Validate(); err != nil {
		t.Fatalf("zero retry should be valid: %v", err)
	}
	for _, provider := range []string{"openai", "Anthropic", " openrouter ", "ollama", "lmstudio", "custom"} {
		cfg := DefaultConfig()
		cfg.Fallback.Provider = provider
		cfg.Fallback.Model = "some-model"
		if err := cfg.Validate(); err != nil {
			t.Fatalf("fallback provider %q rejected: %v", provider, err)
		}
	}
}

func TestSetFieldRetryAndFallback(t *testing.T) {
	cfg := DefaultConfig()
	cases := []struct{ path, value, want string }{
		{"retry.max_retries", "0", "0"},
		{"retry.initial_backoff_ms", "750", "750"},
		{"retry.max_backoff_ms", "30000", "30000"},
		{"fallback.provider", "anthropic", "anthropic"},
		{"fallback.model", "claude-sonnet-5", "claude-sonnet-5"},
		{"fallback.base_url", "https://api.example.com", "https://api.example.com"},
		{"fallback.api_key_env", "FALLBACK_KEY", "FALLBACK_KEY"},
	}
	for _, tc := range cases {
		if err := SetField(cfg, tc.path, tc.value); err != nil {
			t.Fatalf("SetField(%q, %q): %v", tc.path, tc.value, err)
		}
		got, err := GetField(cfg, tc.path)
		if err != nil {
			t.Fatalf("GetField(%q): %v", tc.path, err)
		}
		if got != tc.want {
			t.Fatalf("GetField(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
	if cfg.Retry.MaxRetries != 0 || cfg.Retry.InitialBackoffMs != 750 || cfg.Retry.MaxBackoffMs != 30000 {
		t.Fatalf("retry struct = %+v", cfg.Retry)
	}
	if cfg.Fallback != (FallbackConfig{
		Provider:  "anthropic",
		Model:     "claude-sonnet-5",
		BaseURL:   "https://api.example.com",
		APIKeyEnv: "FALLBACK_KEY",
	}) {
		t.Fatalf("fallback struct = %+v", cfg.Fallback)
	}

	// Errors for malformed paths and values.
	for _, tc := range []struct{ path, value string }{
		{"retry.max_retries", "many"},
		{"fallback.nope", "x"},
		{"retry", "x"},
	} {
		if err := SetField(cfg, tc.path, tc.value); err == nil {
			t.Fatalf("SetField(%q, %q) should fail", tc.path, tc.value)
		}
	}
}

func TestFallbackEnabledAndResolveAPIKey(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		{"", false},
		{"   ", false},
		{"claude-sonnet-5", true},
	}
	for _, tc := range cases {
		if got := (FallbackConfig{Model: tc.model}).Enabled(); got != tc.want {
			t.Fatalf("Enabled(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}

	const explicitKey = "GO_AGENT_TEST_FALLBACK_API_KEY"
	t.Setenv(explicitKey, "explicit-fallback-key")
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-conventional")
	t.Setenv("OPENAI_API_KEY", "openai-conventional")
	t.Setenv("OPENROUTER_API_KEY", "")

	if got := (FallbackConfig{APIKeyEnv: explicitKey, Provider: "anthropic"}).ResolveAPIKey(nil, "openai"); got != "explicit-fallback-key" {
		t.Fatalf("explicit fallback key = %q", got)
	}
	if got := (FallbackConfig{Provider: "anthropic"}).ResolveAPIKey(nil, "openai"); got != "anthropic-conventional" {
		t.Fatalf("anthropic conventional key = %q", got)
	}
	if got := (FallbackConfig{}).ResolveAPIKey(nil, "openai"); got != "openai-conventional" {
		t.Fatalf("default provider key = %q", got)
	}
	if got := (FallbackConfig{}).ResolveAPIKey(nil, "openrouter"); got != "openai-conventional" {
		t.Fatalf("openrouter fallback key = %q", got)
	}
}

func TestLoadEnvFileRegistersSecrets(t *testing.T) {
	const key = "GO_AGENT_TEST_REDACT_SECRET"
	preserveEnv(t, key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unsetenv: %v", err)
	}
	const value = "supersecretvalue-c0ffee"

	path := filepath.Join(t.TempDir(), ".env")
	writeFile(t, path, key+"="+value+"\n")
	values, err := LoadEnvFileMap(path)
	if err != nil {
		t.Fatalf("LoadEnvFileMap: %v", err)
	}
	// Parsing never mutates the process environment...
	if _, ok := os.LookupEnv(key); ok {
		t.Fatalf("%s leaked into the process environment", key)
	}
	// ...but the file value is still registered with the redactor.
	if got := values[key]; got != value {
		t.Fatalf("parsed %s = %q, want %q", key, got, value)
	}

	logged := "connecting with " + value + " now"
	redacted := redact.Default().Redact(logged)
	if strings.Contains(redacted, value) {
		t.Fatalf(".env secret leaked through redaction: %q", redacted)
	}
	if !strings.Contains(redacted, redact.Placeholder) {
		t.Fatalf("placeholder missing: %q", redacted)
	}

	// A key already present in the process environment keeps its process value
	// in the resolver, and the file value is still registered for redaction.
	const presetKey = "GO_AGENT_TEST_REDACT_PRESET"
	preserveEnv(t, presetKey)
	t.Setenv(presetKey, "process-value-12345")
	writeFile(t, path, presetKey+"=file-value-67890\n")
	values, err = LoadEnvFileMap(path)
	if err != nil {
		t.Fatalf("LoadEnvFileMap preset: %v", err)
	}
	if got := os.Getenv(presetKey); got != "process-value-12345" {
		t.Fatalf("process env overwritten: %q", got)
	}
	if got := NewEnvResolver(values).Get(presetKey); got != "process-value-12345" {
		t.Fatalf("resolver honored the file over the process value: %q", got)
	}
	if got := redact.Default().Redact("x file-value-67890 y"); strings.Contains(got, "file-value-67890") {
		t.Fatalf("file value for existing key was not registered: %q", got)
	}
}

func TestErrorsAreWrapped(t *testing.T) {
	// Load must surface unreadable config files rather than silently using
	// defaults. A directory in place of config.yaml triggers a read error.
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "config.yaml"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	_, _, err := Load(home)
	if err == nil {
		t.Fatal("Load should fail when config.yaml is a directory")
	}
	if !errors.Is(err, os.ErrInvalid) && !strings.Contains(err.Error(), "config") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateGeminiRequiresSubscription(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Provider = "gemini"
	cfg.Model = "gemini-2.5-pro"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "auth.mode: subscription") {
		t.Fatalf("api_key-mode gemini error = %v", err)
	}

	cfg.Auth = AuthConfig{Mode: AuthModeSubscription, Provider: "gemini"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("subscription-mode gemini: %v", err)
	}

	cfg.Auth.Provider = "claude"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "auth.provider") {
		t.Fatalf("mismatched auth.provider error = %v", err)
	}
}

func TestValidateHooks(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Hooks.OnToolBefore = hooks.HookConfig{Webhook: "http://example.com/hook"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("plain-http webhook error = %v", err)
	}

	cfg.Hooks.OnToolBefore = hooks.HookConfig{}
	cfg.Hooks.OnCronFail = hooks.HookConfig{Webhook: "https://hooks.example.com/cron"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "secret_env") {
		t.Fatalf("unsigned webhook error = %v", err)
	}

	cfg.Hooks.OnToolBefore = hooks.HookConfig{Command: "check", TimeoutSeconds: 5}
	cfg.Hooks.OnCronFail = hooks.HookConfig{Webhook: "https://hooks.example.com/cron", SecretEnv: "CRON_HOOK_SECRET"}
	cfg.Hooks.OnSessionCompress = hooks.HookConfig{Command: "notify-compress"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid hooks: %v", err)
	}
}

func TestHooksYAMLRoundTrip(t *testing.T) {
	cfg := DefaultConfig()
	raw := "hooks:\n" +
		"  on_tool_after:\n" +
		"    command: notify\n" +
		"    args: [\"--json\"]\n" +
		"    timeout_seconds: 30\n" +
		"  on_budget_exceed:\n" +
		"    webhook: https://hooks.example.com/budget\n" +
		"    secret_env: BUDGET_HOOK_SECRET\n" +
		"  on_session_compress:\n" +
		"    webhook: https://hooks.example.com/compress\n" +
		"    secret_env: COMPRESS_HOOK_SECRET\n"
	if err := yaml.Unmarshal([]byte(raw), cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	after := cfg.Hooks.OnToolAfter
	if after.Command != "notify" || len(after.Args) != 1 || after.Args[0] != "--json" || after.TimeoutSeconds != 30 {
		t.Fatalf("on_tool_after = %+v", after)
	}
	if cfg.Hooks.OnBudgetExceed.Webhook != "https://hooks.example.com/budget" ||
		cfg.Hooks.OnBudgetExceed.SecretEnv != "BUDGET_HOOK_SECRET" {
		t.Fatalf("on_budget_exceed = %+v", cfg.Hooks.OnBudgetExceed)
	}
	if cfg.Hooks.OnSessionCompress.Webhook != "https://hooks.example.com/compress" ||
		cfg.Hooks.OnSessionCompress.SecretEnv != "COMPRESS_HOOK_SECRET" {
		t.Fatalf("on_session_compress = %+v", cfg.Hooks.OnSessionCompress)
	}
}

func TestIsLoopbackListen(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:8069", true},
		{"localhost:8069", true},
		{"[::1]:8069", true},
		{"0.0.0.0:8069", false},
		{":8069", false},
		{"192.168.1.5:8069", false},
		{"127.0.0.1", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsLoopbackListen(tc.addr); got != tc.want {
			t.Errorf("IsLoopbackListen(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestServerConfigValidate(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Server.Listen != DefaultServerListen {
		t.Fatalf("default server.listen = %q", cfg.Server.Listen)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default server config: %v", err)
	}

	cfg.Server.Listen = "0.0.0.0:8069"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "bearer_token_env") {
		t.Fatalf("non-loopback without token = %v, want a bearer_token_env error", err)
	}
	cfg.Server.BearerTokenEnv = "GO_AGENT_SERVER_TOKEN"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("non-loopback with token env: %v", err)
	}

	cfg.Server.Listen = "not-an-address"
	if err := cfg.Validate(); err == nil {
		t.Fatal("invalid server.listen was accepted")
	}
}

func TestCacheKeyValidationAndSetField(t *testing.T) {
	for _, tc := range []struct {
		value string
		ok    bool
	}{
		{"", true},
		{"off", true},
		{"auto", true},
		{"AUTO", true},
		{"on", false},
		{"always", false},
	} {
		cfg := DefaultConfig()
		cfg.CacheKey = tc.value
		err := cfg.Validate()
		if tc.ok && err != nil {
			t.Fatalf("cache_key %q rejected: %v", tc.value, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("cache_key %q accepted", tc.value)
		}
	}

	cfg := DefaultConfig()
	if err := SetField(cfg, "cache_key", "AUTO"); err != nil {
		t.Fatalf("SetField(auto): %v", err)
	}
	if cfg.CacheKey != "auto" {
		t.Fatalf("SetField stored %q, want auto", cfg.CacheKey)
	}
	if err := SetField(cfg, "cache_key", "off"); err != nil {
		t.Fatalf("SetField(off): %v", err)
	}
	if err := SetField(cfg, "cache_key", "sometimes"); err == nil {
		t.Fatal("SetField accepted an invalid cache_key")
	}
}

func TestCacheTTLValidationAndSetField(t *testing.T) {
	for _, tc := range []struct {
		value string
		ok    bool
	}{
		{"", true},
		{"auto", true},
		{"5m", true},
		{"1h", true},
		{"OFF", true},
		{"10m", false},
		{"forever", false},
	} {
		cfg := DefaultConfig()
		cfg.CacheTTL = tc.value
		err := cfg.Validate()
		if tc.ok && err != nil {
			t.Fatalf("cache_ttl %q rejected: %v", tc.value, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("cache_ttl %q accepted", tc.value)
		}
	}

	cfg := DefaultConfig()
	if err := SetField(cfg, "cache_ttl", "1H"); err != nil {
		t.Fatalf("SetField(1h): %v", err)
	}
	if cfg.CacheTTL != "1h" {
		t.Fatalf("SetField stored %q, want 1h", cfg.CacheTTL)
	}
	if err := SetField(cfg, "cache_ttl", ""); err != nil {
		t.Fatalf("SetField(empty): %v", err)
	}
	if cfg.CacheTTL != "auto" {
		t.Fatalf("SetField(empty) stored %q, want auto", cfg.CacheTTL)
	}
	if err := SetField(cfg, "cache_ttl", "2h"); err == nil {
		t.Fatal("SetField accepted an invalid cache_ttl")
	}
}

// TestSetFieldScriptBridgeNetwork pins the leaf-name collision: "network" is
// normally the security policy, but tools.script_bridge.network is a plain
// bool and must reach its own field.
func TestSetFieldScriptBridgeNetwork(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Security.Network = NetworkAllowed
	if err := SetField(cfg, "tools.script_bridge.network", "true"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if !cfg.Tools.ScriptBridge.Network {
		t.Fatal("script bridge network not set")
	}
	if cfg.Security.Network != NetworkAllowed {
		t.Fatalf("security.network mutated to %q", cfg.Security.Network)
	}
	if got, err := GetField(cfg, "tools.script_bridge.network"); err != nil || got != "true" {
		t.Fatalf("GetField = %q, %v", got, err)
	}

	// The security policy still validates its own vocabulary.
	if err := SetField(cfg, "security.network", "off"); err != nil {
		t.Fatalf("security.network: %v", err)
	}
	if cfg.Security.Network != NetworkOff {
		t.Fatalf("security.network = %q", cfg.Security.Network)
	}
	if err := SetField(cfg, "security.network", "sometimes"); err == nil {
		t.Fatal("invalid security.network accepted")
	}
	// And the bridge key still rejects non-bools.
	if err := SetField(cfg, "tools.script_bridge.network", "allowed"); err == nil {
		t.Fatal("non-bool script_bridge.network accepted")
	}
}

// TestSetFieldNetworkLeafSpellings pins the full fix for the "network" leaf
// collision: every accepted spelling of the bridge bool resolves, the same
// spellings read back through GetField, and the sibling sandbox.network leaf
// is not rewritten by the security vocabulary.
func TestSetFieldNetworkLeafSpellings(t *testing.T) {
	for _, path := range []string{
		"tools.script_bridge.network",
		"tools.script-bridge.network",
		"tools.ScriptBridge.Network",
	} {
		cfg := DefaultConfig()
		if err := SetField(cfg, path, "true"); err != nil {
			t.Fatalf("SetField(%q): %v", path, err)
		}
		if !cfg.Tools.ScriptBridge.Network {
			t.Fatalf("SetField(%q) did not set the bridge bool", path)
		}
		if got, err := GetField(cfg, path); err != nil || got != "true" {
			t.Fatalf("GetField(%q) = %q, %v", path, got, err)
		}
	}

	// sandbox.network takes docker --network names, not the security policy.
	cfg := DefaultConfig()
	if err := SetField(cfg, "sandbox.network", "none"); err != nil {
		t.Fatalf("sandbox.network: %v", err)
	}
	if cfg.Sandbox.Network != "none" {
		t.Fatalf("sandbox.network = %q, want none", cfg.Sandbox.Network)
	}
	if cfg.Security.Network != NetworkAllowed {
		t.Fatalf("security.network mutated to %q", cfg.Security.Network)
	}
}

func TestGuardrailsConfig(t *testing.T) {
	want := GuardrailsConfig{
		ExactWarn: 2, ExactBlock: 5,
		SameToolWarn: 3, SameToolHalt: 8,
		NoProgressWarn: 2, NoProgressBlock: 5,
		MaxWebSearchPerTurn: 50, MaxDelegateTaskPerTurn: 50,
	}
	if got := DefaultConfig().Guardrails; got != want {
		t.Fatalf("DefaultConfig().Guardrails = %+v, want %+v", got, want)
	}

	// The documented keys decode under the strict decoder, and a partial
	// section keeps the defaults for the fields it omits.
	cfg := DefaultConfig()
	if err := decodeConfigYAML([]byte("guardrails:\n  exact_warn: 4\n  exact_block: 9\n  max_web_search_per_turn: 10\n"), cfg); err != nil {
		t.Fatalf("decode guardrails: %v", err)
	}
	if cfg.Guardrails.ExactWarn != 4 || cfg.Guardrails.ExactBlock != 9 || cfg.Guardrails.MaxWebSearchPerTurn != 10 {
		t.Fatalf("decoded guardrails = %+v", cfg.Guardrails)
	}
	if cfg.Guardrails.SameToolWarn != 3 || cfg.Guardrails.MaxDelegateTaskPerTurn != 50 {
		t.Fatalf("omitted fields lost their defaults: %+v", cfg.Guardrails)
	}

	// A misspelled key still fails closed.
	if err := decodeConfigYAML([]byte("guardrails:\n  exact_warns: 4\n"), DefaultConfig()); err == nil {
		t.Fatal("misspelled guardrails key was accepted")
	}

	// Validation rejects negatives and inverted warn/block pairs.
	for name, mutate := range map[string]func(*Config){
		"negative warn":        func(c *Config) { c.Guardrails.ExactWarn = -1 },
		"block below warn":     func(c *Config) { c.Guardrails.ExactBlock = 1 },
		"halt below warn":      func(c *Config) { c.Guardrails.SameToolHalt = 2 },
		"no-progress inverted": func(c *Config) { c.Guardrails.NoProgressBlock = 1 },
		"negative cap":         func(c *Config) { c.Guardrails.MaxWebSearchPerTurn = -1 },
	} {
		bad := DefaultConfig()
		mutate(bad)
		if err := bad.Validate(); err == nil {
			t.Fatalf("%s: Validate accepted an invalid guardrails section", name)
		}
	}

	// config set/get work through the reflection path.
	cfg = DefaultConfig()
	if err := SetField(cfg, "guardrails.exact_warn", "4"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if got, err := GetField(cfg, "guardrails.exact_warn"); err != nil || got != "4" {
		t.Fatalf("GetField = %q, %v", got, err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate after SetField: %v", err)
	}
}

func TestSyntaxCheckConfig(t *testing.T) {
	if !DefaultConfig().Tools.SyntaxCheckEnabled() {
		t.Fatal("syntax check is disabled by default")
	}
	cfg := DefaultConfig()
	if err := decodeConfigYAML([]byte("tools:\n  syntax_check: false\n"), cfg); err != nil {
		t.Fatalf("decode tools.syntax_check: %v", err)
	}
	if cfg.Tools.SyntaxCheckEnabled() {
		t.Fatal("explicit tools.syntax_check=false was ignored")
	}

	cfg = DefaultConfig()
	if err := SetField(cfg, "tools.syntax_check", "false"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if cfg.Tools.SyntaxCheckEnabled() {
		t.Fatal("SetField did not disable the syntax check")
	}
	if got, err := GetField(cfg, "tools.syntax_check"); err != nil || got != "false" {
		t.Fatalf("GetField = %q, %v", got, err)
	}

	// DefaultYAML must round-trip under the strict decoder.
	if err := decodeConfigYAML([]byte(DefaultYAML()), DefaultConfig()); err != nil {
		t.Fatalf("DefaultYAML does not round-trip: %v", err)
	}
}

func TestMCPServerLazyConfig(t *testing.T) {
	cfg := DefaultConfig()
	data := []byte("mcp_servers:\n  fs:\n    command: x\n    lazy: true\n  eager:\n    command: y\n")
	if err := decodeConfigYAML(data, cfg); err != nil {
		t.Fatalf("decode mcp_servers: %v", err)
	}
	if !cfg.MCPServers["fs"].Lazy {
		t.Fatal("lazy: true did not parse")
	}
	if cfg.MCPServers["eager"].Lazy {
		t.Fatal("omitted lazy field is not false")
	}
	// The strict decoder still rejects a typo instead of silently ignoring it.
	if err := decodeConfigYAML([]byte("mcp_servers:\n  fs:\n    command: x\n    lazyy: true\n"), DefaultConfig()); err == nil {
		t.Fatal("misspelled lazy key was accepted")
	}

	set := DefaultConfig()
	if err := SetField(set, "mcp_servers.fs.lazy", "true"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if !set.MCPServers["fs"].Lazy {
		t.Fatal("SetField did not set mcp_servers.fs.lazy")
	}
	if got, err := GetField(set, "mcp_servers.fs.lazy"); err != nil || got != "true" {
		t.Fatalf("GetField = %q, %v", got, err)
	}
}

func TestPathsMCPCacheDir(t *testing.T) {
	home := t.TempDir()
	paths := NewPaths(home)
	if want := filepath.Join(home, "mcp_cache"); paths.MCPCacheDir != want {
		t.Fatalf("MCPCacheDir = %q, want %q", paths.MCPCacheDir, want)
	}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	info, err := os.Stat(paths.MCPCacheDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("MCPCacheDir not created: %v", err)
	}
}

func TestRetentionConfig(t *testing.T) {
	def := DefaultConfig().Retention
	want := RetentionConfig{
		Enabled:          false,
		IntervalHours:    24,
		ArchiveAfterDays: 30,
		PruneAfterDays:   90,
		CheckpointDays:   7,
		SpillDays:        7,
		CronRunDays:      30,
		Vacuum:           "auto",
		VacuumMinFreedMB: 32,
	}
	if def != want {
		t.Fatalf("default retention = %+v, want %+v", def, want)
	}

	// The documented keys decode through the strict decoder (yaml tags).
	doc := "retention:\n" +
		"  enabled: true\n" +
		"  interval_hours: 12\n" +
		"  archive_after_days: -1\n" +
		"  prune_after_days: 45\n" +
		"  max_sessions: 500\n" +
		"  checkpoint_days: 3\n" +
		"  spill_days: 2\n" +
		"  cron_run_days: 14\n" +
		"  vacuum: always\n" +
		"  vacuum_min_freed_mb: 64\n"
	cfg := DefaultConfig()
	if err := decodeConfigYAML([]byte(doc), cfg); err != nil {
		t.Fatalf("decode retention: %v", err)
	}
	if !cfg.Retention.Enabled || cfg.Retention.IntervalHours != 12 ||
		cfg.Retention.ArchiveAfterDays != -1 || cfg.Retention.PruneAfterDays != 45 ||
		cfg.Retention.MaxSessions != 500 || cfg.Retention.CheckpointDays != 3 ||
		cfg.Retention.SpillDays != 2 || cfg.Retention.CronRunDays != 14 ||
		cfg.Retention.Vacuum != "always" || cfg.Retention.VacuumMinFreedMB != 64 {
		t.Fatalf("decoded retention = %+v", cfg.Retention)
	}
	if err := decodeConfigYAML([]byte("retention:\n  intervalhour: 1\n"), DefaultConfig()); err == nil {
		t.Fatal("misspelled retention key was accepted")
	}

	// Zero means default; negatives disable and are preserved.
	zeroed := DefaultConfig()
	zeroed.Retention = RetentionConfig{Enabled: true}
	zeroed.applyDefaults()
	if zeroed.Retention.IntervalHours != 24 || zeroed.Retention.ArchiveAfterDays != 30 ||
		zeroed.Retention.PruneAfterDays != 90 || zeroed.Retention.CheckpointDays != 7 ||
		zeroed.Retention.SpillDays != 7 || zeroed.Retention.CronRunDays != 30 ||
		zeroed.Retention.Vacuum != "auto" || zeroed.Retention.VacuumMinFreedMB != 32 {
		t.Fatalf("applyDefaults retention = %+v", zeroed.Retention)
	}
	if !zeroed.Retention.Enabled {
		t.Fatal("applyDefaults cleared retention.enabled")
	}
	negative := DefaultConfig()
	negative.Retention.ArchiveAfterDays = -1
	negative.Retention.PruneAfterDays = -1
	negative.applyDefaults()
	if negative.Retention.ArchiveAfterDays != -1 || negative.Retention.PruneAfterDays != -1 {
		t.Fatalf("negative day counts were defaulted: %+v", negative.Retention)
	}

	// Validation.
	for _, bad := range []RetentionConfig{
		{Vacuum: "sometimes"},
		{IntervalHours: -1},
		{MaxSessions: -1},
		{VacuumMinFreedMB: -1},
		{ArchiveAfterDays: -2},
		{PruneAfterDays: -2},
		{CheckpointDays: -2},
		{SpillDays: -2},
		{CronRunDays: -2},
	} {
		cfg := DefaultConfig()
		cfg.Retention = bad
		if err := cfg.Validate(); err == nil {
			t.Fatalf("Validate accepted %+v", bad)
		}
	}
	valid := DefaultConfig()
	valid.Retention = RetentionConfig{Enabled: true, ArchiveAfterDays: -1, PruneAfterDays: -1, CheckpointDays: -1, SpillDays: -1, CronRunDays: -1, Vacuum: "never"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate rejected negative disables: %v", err)
	}

	// config set/get through reflection uses the yaml tags.
	set := DefaultConfig()
	if err := SetField(set, "retention.prune_after_days", "45"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if set.Retention.PruneAfterDays != 45 {
		t.Fatalf("SetField retention = %+v", set.Retention)
	}
	if got, err := GetField(set, "retention.vacuum"); err != nil || got != "auto" {
		t.Fatalf("GetField = %q, %v", got, err)
	}

	// DefaultYAML documents the section with the documented key names.
	yamlText := DefaultYAML()
	for _, key := range []string{"retention:", "prune_after_days:", "vacuum_min_freed_mb: 32", "interval_hours: 24"} {
		if !strings.Contains(yamlText, key) {
			t.Fatalf("DefaultYAML missing %q", key)
		}
	}
}

func TestCredentialsConfig(t *testing.T) {
	def := DefaultConfig().Credentials
	if def.AuthCooldownSeconds != 600 || def.RateLimitCooldownSeconds != 60 {
		t.Fatalf("default credentials = %+v", def)
	}

	// The documented block decodes through the strict decoder (yaml tags).
	doc := "credentials:\n" +
		"  auth_cooldown_seconds: 120\n" +
		"  rate_limit_cooldown_seconds: 30\n" +
		"  providers:\n" +
		"    openai:\n" +
		"      - env: OPENAI_API_KEY_1\n" +
		"      - env: OPENAI_API_KEY_2\n" +
		"        base_url: https://api2.example.com/v1\n" +
		"    anthropic:\n" +
		"      - env: ANTHROPIC_API_KEY_WORK\n"
	cfg := DefaultConfig()
	if err := decodeConfigYAML([]byte(doc), cfg); err != nil {
		t.Fatalf("decode credentials: %v", err)
	}
	openai := cfg.Credentials.Providers["openai"]
	if len(openai) != 2 || openai[0].Env != "OPENAI_API_KEY_1" ||
		openai[1].Env != "OPENAI_API_KEY_2" || openai[1].BaseURL != "https://api2.example.com/v1" {
		t.Fatalf("decoded openai pool = %+v", openai)
	}
	anthropic := cfg.Credentials.Providers["anthropic"]
	if len(anthropic) != 1 || anthropic[0].Env != "ANTHROPIC_API_KEY_WORK" {
		t.Fatalf("decoded anthropic pool = %+v", anthropic)
	}
	if err := decodeConfigYAML([]byte("credentials:\n  auth_cooldown: 5\n"), DefaultConfig()); err == nil {
		t.Fatal("misspelled credentials key was accepted")
	}

	// applyDefaults: zero -> default, negatives preserved, kinds lowercased.
	zeroed := DefaultConfig()
	zeroed.Credentials = CredentialsConfig{
		Providers: map[string][]CredentialConfig{"OpenAI": {{Env: " OPENAI_API_KEY_1 "}}},
	}
	zeroed.applyDefaults()
	if zeroed.Credentials.AuthCooldownSeconds != 600 || zeroed.Credentials.RateLimitCooldownSeconds != 60 {
		t.Fatalf("applyDefaults credentials = %+v", zeroed.Credentials)
	}
	entries := zeroed.Credentials.Providers["openai"]
	if len(entries) != 1 || entries[0].Env != "OPENAI_API_KEY_1" {
		t.Fatalf("normalized pool = %+v", zeroed.Credentials.Providers)
	}
	negative := DefaultConfig()
	negative.Credentials.AuthCooldownSeconds = -1
	negative.applyDefaults()
	if negative.Credentials.AuthCooldownSeconds != -1 {
		t.Fatalf("applyDefaults masked a negative cooldown: %+v", negative.Credentials)
	}
	if err := negative.Validate(); err == nil {
		t.Fatal("negative auth cooldown accepted")
	}

	for _, bad := range []CredentialsConfig{
		{Providers: map[string][]CredentialConfig{"nope": {{Env: "SOME_KEY"}}}},
		{Providers: map[string][]CredentialConfig{"openai": {{Env: ""}}}},
		{Providers: map[string][]CredentialConfig{"openai": {{Env: "1BAD"}}}},
		{Providers: map[string][]CredentialConfig{"openai": {{Env: "BAD-NAME"}}}},
		{Providers: map[string][]CredentialConfig{"openai": {{Env: "DUP"}, {Env: "DUP"}}}},
		{Providers: map[string][]CredentialConfig{"openai": {{Env: "OK", BaseURL: "ftp://example.com"}}}},
		{Providers: map[string][]CredentialConfig{"openai": {{Env: "OK", BaseURL: "not a url"}}}},
		{AuthCooldownSeconds: -1},
		{RateLimitCooldownSeconds: -1},
	} {
		probe := DefaultConfig()
		probe.Credentials = bad
		if err := probe.Validate(); err == nil {
			t.Fatalf("invalid credentials accepted: %+v", bad)
		}
	}

	// Pool keys are registered for redaction (labels only are ever logged).
	const poolEnv = "GO_AGENT_TEST_POOL_SECRET"
	t.Setenv(poolEnv, "pool-secret-value-77")
	reg := DefaultConfig()
	reg.Credentials.Providers = map[string][]CredentialConfig{"openai": {{Env: poolEnv}}}
	reg.registerActiveSecrets()
	if got := redact.Default().Redact("x pool-secret-value-77 y"); strings.Contains(got, "pool-secret-value-77") {
		t.Fatalf("pool secret was not registered for redaction: %q", got)
	}
}

func TestFallbackProvidersConfig(t *testing.T) {
	doc := "fallback_providers:\n" +
		"  - provider: openrouter\n" +
		"    model: deepseek/deepseek-v3.2\n" +
		"    api_key_env: OPENROUTER_API_KEY\n" +
		"    reasons: [rate_limit, auth]\n" +
		"  - provider: anthropic\n" +
		"    model: claude-sonnet-4-5\n" +
		"    base_url: https://proxy.example.com\n"
	cfg := DefaultConfig()
	if err := decodeConfigYAML([]byte(doc), cfg); err != nil {
		t.Fatalf("decode fallback_providers: %v", err)
	}
	if len(cfg.FallbackProviders) != 2 {
		t.Fatalf("decoded chain = %+v", cfg.FallbackProviders)
	}
	first := cfg.FallbackProviders[0]
	if first.Provider != "openrouter" || first.Model != "deepseek/deepseek-v3.2" ||
		first.APIKeyEnv != "OPENROUTER_API_KEY" ||
		len(first.Reasons) != 2 || first.Reasons[0] != "rate_limit" || first.Reasons[1] != "auth" {
		t.Fatalf("first entry = %+v", first)
	}
	if got := cfg.FallbackProviders[1].BaseURL; got != "https://proxy.example.com" {
		t.Fatalf("second entry base_url = %q", got)
	}
	if err := decodeConfigYAML([]byte("fallback_provider:\n  - provider: openai\n"), DefaultConfig()); err == nil {
		t.Fatal("misspelled fallback_providers key was accepted")
	}

	// applyDefaults normalizes case and whitespace.
	normalized := DefaultConfig()
	normalized.FallbackProviders = []FallbackProviderConfig{{Provider: " OpenRouter ", Model: " m ", Reasons: []string{"AUTH"}}}
	normalized.applyDefaults()
	if fb := normalized.FallbackProviders[0]; fb.Provider != "openrouter" || fb.Model != "m" || fb.Reasons[0] != "auth" {
		t.Fatalf("normalized entry = %+v", fb)
	}

	for _, bad := range []FallbackProviderConfig{
		{Provider: "nope", Model: "m"},
		{Provider: "openai", Model: ""},
		{Provider: "openai", Model: "m", Reasons: []string{"weird"}},
		{Provider: "openai", Model: "m", Reasons: []string{""}},
		{Provider: "openai", Model: "m", APIKeyEnv: "BAD NAME"},
		{Provider: "openai", Model: "m", BaseURL: "ftp://example.com"},
	} {
		probe := DefaultConfig()
		probe.FallbackProviders = []FallbackProviderConfig{bad}
		if err := probe.Validate(); err == nil {
			t.Fatalf("invalid fallback entry accepted: %+v", bad)
		}
	}
	valid := DefaultConfig()
	valid.FallbackProviders = []FallbackProviderConfig{
		{Provider: "openrouter", Model: "m", Reasons: []string{"rate_limit", "auth"}},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid fallback entry rejected: %v", err)
	}

	// Fallback keys are registered for redaction.
	const fbEnv = "GO_AGENT_TEST_FALLBACK_SECRET"
	t.Setenv(fbEnv, "fallback-secret-value-88")
	reg := DefaultConfig()
	reg.FallbackProviders = []FallbackProviderConfig{{Provider: "openrouter", Model: "m", APIKeyEnv: fbEnv}}
	reg.registerActiveSecrets()
	if got := redact.Default().Redact("x fallback-secret-value-88 y"); strings.Contains(got, "fallback-secret-value-88") {
		t.Fatalf("fallback secret was not registered for redaction: %q", got)
	}

	// DefaultYAML documents both new sections.
	yamlText := DefaultYAML()
	for _, key := range []string{"credentials:", "fallback_providers is the ordered chain", "rate_limit_cooldown_seconds"} {
		if !strings.Contains(yamlText, key) {
			t.Fatalf("DefaultYAML missing %q", key)
		}
	}
}

func TestCurateAndCursorRulesConfig(t *testing.T) {
	def := DefaultConfig()
	if def.Skills.Curate.OnStartup || def.Skills.Curate.IdleMinutes != 0 || def.Context.LoadCursorRules {
		t.Fatalf("new keys not off by default: curate=%+v context=%+v", def.Skills.Curate, def.Context)
	}

	doc := "skills:\n" +
		"  curate:\n" +
		"    on_startup: true\n" +
		"    idle_minutes: 15\n" +
		"context:\n" +
		"  load_cursorrules: true\n"
	cfg := DefaultConfig()
	if err := decodeConfigYAML([]byte(doc), cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !cfg.Skills.Curate.OnStartup || cfg.Skills.Curate.IdleMinutes != 15 || !cfg.Context.LoadCursorRules {
		t.Fatalf("decoded config = curate %+v context %+v", cfg.Skills.Curate, cfg.Context)
	}
	if err := decodeConfigYAML([]byte("skills:\n  curate:\n    idle_minute: 5\n"), DefaultConfig()); err == nil {
		t.Fatal("misspelled skills.curate key was accepted")
	}
	if err := decodeConfigYAML([]byte("context:\n  load_cursorrule: true\n"), DefaultConfig()); err == nil {
		t.Fatal("misspelled context key was accepted")
	}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	bad := DefaultConfig()
	bad.Skills.Curate.IdleMinutes = -1
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "idle_minutes") {
		t.Fatalf("negative idle_minutes err = %v", err)
	}

	if err := SetField(cfg, "skills.curate.idle_minutes", "30"); err != nil {
		t.Fatalf("SetField idle_minutes: %v", err)
	}
	if err := SetField(cfg, "skills.curate.on_startup", "false"); err != nil {
		t.Fatalf("SetField on_startup: %v", err)
	}
	if err := SetField(cfg, "context.load_cursorrules", "false"); err != nil {
		t.Fatalf("SetField load_cursorrules: %v", err)
	}
	if cfg.Skills.Curate.IdleMinutes != 30 || cfg.Skills.Curate.OnStartup || cfg.Context.LoadCursorRules {
		t.Fatalf("SetField did not apply: curate %+v context %+v", cfg.Skills.Curate, cfg.Context)
	}
	got, err := GetField(cfg, "skills.curate.idle_minutes")
	if err != nil || got != "30" {
		t.Fatalf("GetField idle_minutes = %q, %v", got, err)
	}

	yamlText := DefaultYAML()
	for _, key := range []string{"skills.curate optionally runs", "context.load_cursorrules"} {
		if !strings.Contains(yamlText, key) {
			t.Fatalf("DefaultYAML missing %q", key)
		}
	}
}
