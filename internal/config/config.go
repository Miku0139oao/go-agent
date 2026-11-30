package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Defaults applied by DefaultConfig and by Load when a field is unset.
const (
	DefaultProvider              = "openai"
	DefaultModel                 = "gpt-4o"
	DefaultContextWindow         = 128000
	DefaultMaxTokens             = 8192
	DefaultCompressThreshold     = 0.75
	DefaultApprovalMode          = "ask"
	DefaultMaxIterations         = 25
	DefaultMemoryCharLimit       = 2200
	DefaultUserCharLimit         = 1375
	DefaultNudgeTurns            = 10
	DefaultMaxConcurrentSubagent = 3
	DefaultMaxSubagentDepth      = 1
	DefaultSubagentMaxIterations = 15
	DefaultSearchProvider        = "auto"
	DefaultMaxExtractChars       = 16000
	DefaultDiscordTokenEnv       = "DISCORD_BOT_TOKEN"
)

// Approval modes understood by the command guard:
//
//	"ask"            safe commands run immediately; dangerous commands prompt.
//	"ask-all"        every command prompts, safe or dangerous.
//	"deny-dangerous" safe commands run; dangerous commands are refused.
//	"yolo"           every command runs without prompting.
const (
	ApprovalAsk           = "ask"
	ApprovalAskAll        = "ask-all"
	ApprovalYOLO          = "yolo"
	ApprovalDenyDangerous = "deny-dangerous"
)

var validApprovalModes = map[string]struct{}{
	ApprovalAsk:           {},
	ApprovalAskAll:        {},
	ApprovalYOLO:          {},
	ApprovalDenyDangerous: {},
}

// Config is the root of config.yaml.
type Config struct {
	// Provider selects the chat backend: "openai" or "anthropic". The
	// OpenAI-compatible aliases understood by internal/llm (openrouter,
	// ollama, lmstudio, custom) are also accepted.
	Provider string `yaml:"provider"`
	// Model is the main model identifier.
	Model string `yaml:"model"`
	// BaseURL optionally overrides the provider endpoint (OpenRouter, Ollama,
	// a local gateway, ...).
	BaseURL string `yaml:"base_url"`
	// APIKeyEnv optionally names the environment variable that holds the API
	// key. When empty, ResolveAPIKey consults the provider's conventional
	// variables.
	APIKeyEnv string `yaml:"api_key_env"`
	// ContextWindow is the model context size in tokens, used to decide when
	// to compress history.
	ContextWindow int `yaml:"context_window"`
	// MaxTokens caps a single completion.
	MaxTokens int `yaml:"max_tokens"`
	// CompressThreshold triggers history compression once the estimated
	// context usage exceeds this fraction of ContextWindow (0, 1].
	CompressThreshold float64 `yaml:"compress_threshold"`
	// SummaryModel optionally overrides Model for compression summaries.
	SummaryModel string `yaml:"summary_model"`
	// ApprovalMode is one of "ask", "ask-all", "deny-dangerous" or "yolo".
	ApprovalMode string `yaml:"approval_mode"`
	// MaxIterations caps tool-calling iterations per user turn.
	MaxIterations int `yaml:"max_iterations"`

	Memory   MemoryConfig   `yaml:"memory"`
	Skills   SkillsConfig   `yaml:"skills"`
	Subagent SubagentConfig `yaml:"subagent"`
	Web      WebConfig      `yaml:"web"`
	// MCPServers declares external MCP servers keyed by name.
	MCPServers map[string]MCPServerConfig `yaml:"mcp_servers"`
	Gateway    GatewayConfig              `yaml:"gateway"`
}

// MemoryConfig bounds the curated memory files.
type MemoryConfig struct {
	MemoryCharLimit int `yaml:"memory_char_limit"`
	UserCharLimit   int `yaml:"user_char_limit"`
	NudgeTurns      int `yaml:"nudge_turns"`
}

// SkillsConfig controls skill discovery.
type SkillsConfig struct {
	ExtraDirs []string `yaml:"extra_dirs"`
	Disabled  []string `yaml:"disabled"`
}

// SubagentConfig bounds delegation.
type SubagentConfig struct {
	MaxConcurrent int `yaml:"max_concurrent"`
	MaxDepth      int `yaml:"max_depth"`
	MaxIterations int `yaml:"max_iterations"`
}

// WebConfig controls web search and extraction.
type WebConfig struct {
	SearchProvider  string `yaml:"search_provider"`
	MaxExtractChars int    `yaml:"max_extract_chars"`
}

// MCPServerConfig describes one Model Context Protocol server.
type MCPServerConfig struct {
	// Transport is "stdio", "sse" or "http" (empty means "stdio").
	Transport string            `yaml:"transport"`
	Command   string            `yaml:"command"`
	Args      []string          `yaml:"args"`
	Env       map[string]string `yaml:"env"`
	URL       string            `yaml:"url"`
	Headers   map[string]string `yaml:"headers"`
	// Enabled defaults to true when omitted.
	Enabled *bool `yaml:"enabled"`
}

// IsEnabled reports whether the server should be started. A nil Enabled
// pointer means "enabled by default".
func (c MCPServerConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// GatewayConfig groups the messaging gateway settings.
type GatewayConfig struct {
	WhatsApp WhatsAppConfig `yaml:"whatsapp"`
	Discord  DiscordConfig  `yaml:"discord"`
}

// WhatsAppConfig controls the WhatsApp gateway.
type WhatsAppConfig struct {
	Enabled       bool     `yaml:"enabled"`
	AllowedPhones []string `yaml:"allowed_phones"`
	AllowedJIDs   []string `yaml:"allowed_jids"`
	AllowSelfChat bool     `yaml:"allow_self_chat"`
}

// DiscordConfig controls the Discord gateway.
type DiscordConfig struct {
	Enabled           bool     `yaml:"enabled"`
	TokenEnv          string   `yaml:"token_env"`
	AllowedUserIDs    []string `yaml:"allowed_user_ids"`
	AllowedChannelIDs []string `yaml:"allowed_channel_ids"`
}

// DefaultConfig returns a fully populated configuration.
func DefaultConfig() *Config {
	return &Config{
		Provider:          DefaultProvider,
		Model:             DefaultModel,
		ContextWindow:     DefaultContextWindow,
		MaxTokens:         DefaultMaxTokens,
		CompressThreshold: DefaultCompressThreshold,
		ApprovalMode:      DefaultApprovalMode,
		MaxIterations:     DefaultMaxIterations,
		Memory: MemoryConfig{
			MemoryCharLimit: DefaultMemoryCharLimit,
			UserCharLimit:   DefaultUserCharLimit,
			NudgeTurns:      DefaultNudgeTurns,
		},
		Skills: SkillsConfig{},
		Subagent: SubagentConfig{
			MaxConcurrent: DefaultMaxConcurrentSubagent,
			MaxDepth:      DefaultMaxSubagentDepth,
			MaxIterations: DefaultSubagentMaxIterations,
		},
		Web: WebConfig{
			SearchProvider:  DefaultSearchProvider,
			MaxExtractChars: DefaultMaxExtractChars,
		},
		MCPServers: map[string]MCPServerConfig{},
		Gateway: GatewayConfig{
			Discord: DiscordConfig{TokenEnv: DefaultDiscordTokenEnv},
		},
	}
}

// Load reads homeDir/.env (into the process environment) and
// homeDir/config.yaml, merging both over the defaults. A missing config file
// yields the defaults. Load does not create directories; call
// NewPaths(homeDir).EnsureDirs first when the home may not exist yet.
func Load(homeDir string) (*Config, Paths, error) {
	paths := NewPaths(homeDir)
	if err := LoadEnvFile(paths.EnvFile); err != nil {
		return nil, paths, fmt.Errorf("config: load %s: %w", paths.EnvFile, err)
	}

	cfg := DefaultConfig()
	data, err := os.ReadFile(paths.ConfigFile)
	switch {
	case err == nil:
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, paths, fmt.Errorf("config: parse %s: %w", paths.ConfigFile, err)
		}
	case errors.Is(err, fs.ErrNotExist):
		// No config file: defaults apply.
	default:
		return nil, paths, fmt.Errorf("config: read %s: %w", paths.ConfigFile, err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, paths, err
	}
	return cfg, paths, nil
}

// applyDefaults fills every zero/empty field with its default. Fields are
// filled after YAML decoding so partial config files remain valid.
func (c *Config) applyDefaults() {
	d := DefaultConfig()
	if strings.TrimSpace(c.Provider) == "" {
		c.Provider = d.Provider
	}
	c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
	if strings.TrimSpace(c.Model) == "" {
		c.Model = d.Model
	}
	// Numeric fields default only when exactly zero: a negative value was
	// explicitly supplied and must fail Validate instead of being masked.
	if c.ContextWindow == 0 {
		c.ContextWindow = d.ContextWindow
	}
	if c.MaxTokens == 0 {
		c.MaxTokens = d.MaxTokens
	}
	if c.CompressThreshold == 0 {
		c.CompressThreshold = d.CompressThreshold
	}
	if strings.TrimSpace(c.ApprovalMode) == "" {
		c.ApprovalMode = d.ApprovalMode
	}
	c.ApprovalMode = strings.ToLower(strings.TrimSpace(c.ApprovalMode))
	if c.MaxIterations == 0 {
		c.MaxIterations = d.MaxIterations
	}
	if c.Memory.MemoryCharLimit == 0 {
		c.Memory.MemoryCharLimit = d.Memory.MemoryCharLimit
	}
	if c.Memory.UserCharLimit == 0 {
		c.Memory.UserCharLimit = d.Memory.UserCharLimit
	}
	if c.Memory.NudgeTurns == 0 {
		c.Memory.NudgeTurns = d.Memory.NudgeTurns
	}
	if c.Subagent.MaxConcurrent == 0 {
		c.Subagent.MaxConcurrent = d.Subagent.MaxConcurrent
	}
	if c.Subagent.MaxDepth == 0 {
		c.Subagent.MaxDepth = d.Subagent.MaxDepth
	}
	if c.Subagent.MaxIterations == 0 {
		c.Subagent.MaxIterations = d.Subagent.MaxIterations
	}
	if strings.TrimSpace(c.Web.SearchProvider) == "" {
		c.Web.SearchProvider = d.Web.SearchProvider
	}
	if c.Web.MaxExtractChars == 0 {
		c.Web.MaxExtractChars = d.Web.MaxExtractChars
	}
	if c.MCPServers == nil {
		c.MCPServers = map[string]MCPServerConfig{}
	}
	if strings.TrimSpace(c.Gateway.Discord.TokenEnv) == "" {
		c.Gateway.Discord.TokenEnv = d.Gateway.Discord.TokenEnv
	}
}

// Validate reports settings that are out of range or unknown. It is called by
// Load and by SetField, so a Config returned from either is always valid.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config: nil config")
	}
	if strings.TrimSpace(c.Provider) == "" {
		return errors.New("config: provider must not be empty")
	}
	if _, ok := validApprovalModes[c.ApprovalMode]; !ok {
		return fmt.Errorf("config: invalid approval_mode %q (want %s, %s, %s or %s)",
			c.ApprovalMode, ApprovalAsk, ApprovalAskAll, ApprovalDenyDangerous, ApprovalYOLO)
	}
	if c.CompressThreshold <= 0 || c.CompressThreshold > 1 {
		return fmt.Errorf("config: compress_threshold must be in (0, 1], got %v", c.CompressThreshold)
	}
	if c.ContextWindow <= 0 {
		return fmt.Errorf("config: context_window must be positive, got %d", c.ContextWindow)
	}
	if c.MaxTokens <= 0 {
		return fmt.Errorf("config: max_tokens must be positive, got %d", c.MaxTokens)
	}
	if c.MaxIterations <= 0 {
		return fmt.Errorf("config: max_iterations must be positive, got %d", c.MaxIterations)
	}
	if c.Memory.MemoryCharLimit <= 0 || c.Memory.UserCharLimit <= 0 {
		return errors.New("config: memory char limits must be positive")
	}
	if c.Memory.NudgeTurns <= 0 {
		return fmt.Errorf("config: memory.nudge_turns must be positive, got %d", c.Memory.NudgeTurns)
	}
	if c.Subagent.MaxConcurrent <= 0 {
		return fmt.Errorf("config: subagent.max_concurrent must be positive, got %d", c.Subagent.MaxConcurrent)
	}
	if c.Subagent.MaxDepth < 0 {
		return fmt.Errorf("config: subagent.max_depth must not be negative, got %d", c.Subagent.MaxDepth)
	}
	if c.Subagent.MaxIterations <= 0 {
		return fmt.Errorf("config: subagent.max_iterations must be positive, got %d", c.Subagent.MaxIterations)
	}
	if c.Web.MaxExtractChars <= 0 {
		return fmt.Errorf("config: web.max_extract_chars must be positive, got %d", c.Web.MaxExtractChars)
	}
	return nil
}

// ResolveAPIKey returns the API key for the configured provider.
//
// An explicit APIKeyEnv wins when it names a non-empty environment variable.
// Otherwise the provider's conventional variables are consulted:
// ANTHROPIC_API_KEY for "anthropic"; OPENROUTER_API_KEY then OPENAI_API_KEY
// for "openrouter"; OPENAI_API_KEY then OPENROUTER_API_KEY for everything
// else (openai and the OpenAI-compatible backends).
func (c *Config) ResolveAPIKey() string {
	if c == nil {
		return ""
	}
	if name := strings.TrimSpace(c.APIKeyEnv); name != "" {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	var candidates []string
	switch strings.ToLower(strings.TrimSpace(c.Provider)) {
	case "anthropic":
		candidates = []string{"ANTHROPIC_API_KEY"}
	case "openrouter":
		candidates = []string{"OPENROUTER_API_KEY", "OPENAI_API_KEY"}
	default:
		candidates = []string{"OPENAI_API_KEY", "OPENROUTER_API_KEY"}
	}
	for _, name := range candidates {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

// Save writes cfg to path as YAML. The write is atomic: data is written to a
// temporary file in the same directory and renamed into place, with a
// remove-and-retry fallback for Windows where an open destination can make
// rename fail. Parent directories are created as needed.
func Save(path string, cfg *Config) error {
	if cfg == nil {
		return errors.New("config: nil config")
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("config: empty save path")
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("config: marshal: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("config: create %s: %w", filepath.Dir(path), err)
	}
	return writeFileAtomic(path, data)
}

// writeFileAtomic writes data to path via a temp file + rename.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".go-agent-config-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("config: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("config: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("config: close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		// Windows can refuse to replace a file that another process holds
		// open. Drop the destination and retry once; if that also fails the
		// original error is the useful one.
		if removeErr := os.Remove(path); removeErr == nil || errors.Is(removeErr, fs.ErrNotExist) {
			if retryErr := os.Rename(tmpName, path); retryErr == nil {
				return nil
			}
		}
		_ = os.Remove(tmpName)
		return fmt.Errorf("config: replace %s: %w", path, err)
	}
	return nil
}

// DefaultYAML renders the built-in defaults as a commented YAML document,
// suitable for `go-agent config init` or for users to edit.
func DefaultYAML() string {
	data, err := yaml.Marshal(DefaultConfig())
	if err != nil {
		// Marshalling a struct of scalars, slices and maps cannot fail.
		return ""
	}
	var b strings.Builder
	b.WriteString("# go-agent configuration\n")
	b.WriteString("# Secrets belong in .env, never here.\n")
	b.WriteString("#\n")
	b.WriteString("# approval_mode controls how shell commands are gated:\n")
	b.WriteString("#   ask            safe commands run immediately; dangerous commands prompt (default)\n")
	b.WriteString("#   ask-all        every command prompts for approval, safe or dangerous\n")
	b.WriteString("#   deny-dangerous safe commands run; dangerous commands are refused\n")
	b.WriteString("#   yolo           every command runs without prompting\n\n")
	b.Write(data)
	return b.String()
}

// SetField sets a single configuration value addressed by a dotted path such
// as "model", "memory.nudge_turns", "gateway.discord.enabled" or
// "mcp_servers.filesystem.url". Unknown paths and unconvertible values are
// reported as errors. String slices accept comma-separated values and map
// entries can be addressed one key at a time.
func SetField(cfg *Config, dotPath, value string) error {
	if cfg == nil {
		return errors.New("config: nil config")
	}
	parts := splitDotPath(dotPath)
	if len(parts) == 0 {
		return fmt.Errorf("config: invalid path %q", dotPath)
	}
	leaf := strings.ToLower(parts[len(parts)-1])
	switch leaf {
	case "approval_mode", "approval-mode":
		normalized := strings.ToLower(strings.TrimSpace(value))
		if _, ok := validApprovalModes[normalized]; !ok {
			return fmt.Errorf("config: invalid approval_mode %q (want %s, %s, %s or %s)",
				value, ApprovalAsk, ApprovalAskAll, ApprovalDenyDangerous, ApprovalYOLO)
		}
		value = normalized
	case "compress_threshold", "compress-threshold":
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || f <= 0 || f > 1 {
			return fmt.Errorf("config: compress_threshold must be in (0, 1], got %q", value)
		}
	}
	if err := setPath(reflect.ValueOf(cfg).Elem(), parts, value); err != nil {
		return fmt.Errorf("config: set %q: %w", dotPath, err)
	}
	return nil
}

// GetField reads a single configuration value by dotted path and formats it
// as a string. String slices are joined with commas; booleans use true/false.
func GetField(cfg *Config, dotPath string) (string, error) {
	if cfg == nil {
		return "", errors.New("config: nil config")
	}
	parts := splitDotPath(dotPath)
	if len(parts) == 0 {
		return "", fmt.Errorf("config: invalid path %q", dotPath)
	}
	v, err := getPath(reflect.ValueOf(cfg).Elem(), parts)
	if err != nil {
		return "", fmt.Errorf("config: get %q: %w", dotPath, err)
	}
	return formatFieldValue(v)
}

// splitDotPath splits a dotted path, returning nil for empty or malformed
// input.
func splitDotPath(path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	parts := strings.Split(path, ".")
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil
		}
		parts[i] = part
	}
	return parts
}

// setPath descends v along parts and assigns value at the leaf.
func setPath(v reflect.Value, parts []string, value string) error {
	if len(parts) == 0 {
		return errors.New("empty path")
	}
	part := parts[0]
	rest := parts[1:]

	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		return setPath(v.Elem(), parts, value)

	case reflect.Struct:
		field, err := lookupStructField(v, part)
		if err != nil {
			return err
		}
		if len(rest) == 0 {
			if field.Kind() == reflect.Struct || field.Kind() == reflect.Map {
				return fmt.Errorf("%q is not a scalar field", part)
			}
			return assignScalar(field, value)
		}
		return setPath(field, rest, value)

	case reflect.Map:
		keyType := v.Type().Key()
		if keyType.Kind() != reflect.String {
			return fmt.Errorf("map key type %s is not supported", keyType)
		}
		elemType := v.Type().Elem()
		// The next path element names the map key.
		key := reflect.ValueOf(part).Convert(keyType)
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		if len(rest) == 0 {
			// With nothing left, the map value itself is the leaf.
			if elemType.Kind() == reflect.Struct || elemType.Kind() == reflect.Map {
				return fmt.Errorf("%q refers to a structured value; address one of its fields", part)
			}
			scalar := reflect.New(elemType).Elem()
			if err := assignScalar(scalar, value); err != nil {
				return err
			}
			v.SetMapIndex(key, scalar)
			return nil
		}
		if elemType.Kind() != reflect.Struct {
			return fmt.Errorf("cannot descend into %s value %q", elemType, part)
		}
		elem := reflect.New(elemType).Elem()
		if cur := v.MapIndex(key); cur.IsValid() {
			elem.Set(cur)
		}
		if err := setPath(elem, rest, value); err != nil {
			return err
		}
		v.SetMapIndex(key, elem)
		return nil

	default:
		return fmt.Errorf("cannot descend into %s at %q", v.Kind(), part)
	}
}

// getPath descends v along parts and returns the leaf value.
func getPath(v reflect.Value, parts []string) (reflect.Value, error) {
	if len(parts) == 0 {
		return v, nil
	}
	part := parts[0]
	rest := parts[1:]

	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return reflect.Value{}, fmt.Errorf("%q is unset", part)
		}
		return getPath(v.Elem(), parts)

	case reflect.Struct:
		field, err := lookupStructField(v, part)
		if err != nil {
			return reflect.Value{}, err
		}
		return getPath(field, rest)

	case reflect.Map:
		keyType := v.Type().Key()
		if keyType.Kind() != reflect.String {
			return reflect.Value{}, fmt.Errorf("map key type %s is not supported", keyType)
		}
		if v.IsNil() {
			return reflect.Value{}, fmt.Errorf("no entry %q", part)
		}
		// The next path element names the map key.
		entry := v.MapIndex(reflect.ValueOf(part).Convert(keyType))
		if !entry.IsValid() {
			return reflect.Value{}, fmt.Errorf("no entry %q", part)
		}
		return getPath(entry, rest)

	default:
		return reflect.Value{}, fmt.Errorf("cannot descend into %s at %q", v.Kind(), part)
	}
}

// lookupStructField finds the exported field of struct v whose yaml tag or
// Go name matches name case-insensitively.
func lookupStructField(v reflect.Value, name string) (reflect.Value, error) {
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" {
			continue
		}
		tag, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if tag == "-" {
			continue
		}
		if strings.EqualFold(f.Name, name) || (tag != "" && strings.EqualFold(tag, name)) {
			return v.Field(i), nil
		}
	}
	return reflect.Value{}, fmt.Errorf("unknown field %q in %s", name, t.Name())
}

// assignScalar converts raw into fv's scalar, slice-of-string or *bool type.
func assignScalar(fv reflect.Value, raw string) error {
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(raw)
		return nil
	case reflect.Bool:
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("expected bool, got %q", raw)
		}
		fv.SetBool(b)
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return fmt.Errorf("expected integer, got %q", raw)
		}
		if fv.OverflowInt(n) {
			return fmt.Errorf("integer %d overflows %s", n, fv.Type())
		}
		fv.SetInt(n)
		return nil
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return fmt.Errorf("expected number, got %q", raw)
		}
		fv.SetFloat(f)
		return nil
	case reflect.Slice:
		if fv.Type().Elem().Kind() != reflect.String {
			return fmt.Errorf("unsupported slice type %s", fv.Type())
		}
		items := splitList(raw)
		out := reflect.MakeSlice(fv.Type(), len(items), len(items))
		for i, item := range items {
			out.Index(i).SetString(item)
		}
		fv.Set(out)
		return nil
	case reflect.Pointer:
		if fv.Type().Elem().Kind() != reflect.Bool {
			return fmt.Errorf("unsupported pointer type %s", fv.Type())
		}
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("expected bool, got %q", raw)
		}
		p := reflect.New(fv.Type().Elem())
		p.Elem().SetBool(b)
		fv.Set(p)
		return nil
	default:
		return fmt.Errorf("unsupported field type %s", fv.Type())
	}
}

// splitList splits a comma-separated list, trimming whitespace and dropping
// empty entries. A bare empty string yields an empty slice.
func splitList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// formatFieldValue renders a reflected leaf value for GetField.
func formatFieldValue(v reflect.Value) (string, error) {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return "", nil
		}
		return formatFieldValue(v.Elem())
	}
	switch v.Kind() {
	case reflect.String:
		return v.String(), nil
	case reflect.Bool:
		return strconv.FormatBool(v.Bool()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), nil
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'g', -1, 64), nil
	case reflect.Slice:
		if v.Type().Elem().Kind() != reflect.String {
			return "", fmt.Errorf("unsupported slice type %s", v.Type())
		}
		items := make([]string, v.Len())
		for i := range items {
			items[i] = v.Index(i).String()
		}
		return strings.Join(items, ","), nil
	default:
		return "", fmt.Errorf("unsupported field type %s", v.Type())
	}
}
