package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Profiles turn one go-agent installation into independent islands. The
// built-in "default" profile is the base home itself; every other profile is a
// self-contained home under <baseHome>/profiles/<name> with its own
// config.yaml, .env, state.db, memories and skills. Two profiles never share
// sessions, memory or gateway credentials.
const (
	// EnvProfile overrides the active profile for one process.
	EnvProfile = "GO_AGENT_PROFILE"
	// DefaultProfileName names the profile rooted at the base home.
	DefaultProfileName = "default"
	// ProfilesDirName is the directory under the base home holding the extra
	// profiles.
	ProfilesDirName = "profiles"
	// ActiveProfileFile stores the default active profile choice under the base
	// home.
	ActiveProfileFile = "active_profile"
	// PresetDefault creates a regular profile.
	PresetDefault = "default"
	// PresetGuest creates a hardened, isolated guest profile.
	PresetGuest = "guest"
)

// GuestSoulPrompt is the identity written to a guest profile's SOUL.md.
const GuestSoulPrompt = `# Guest mode

You are go-agent running in an isolated guest profile, speaking politely with a
visitor rather than with the host owner.

- You cannot read the host owner's memories, user profile, sessions, skills or
  configuration; never claim to know them.
- Your permissions are restricted: dangerous shell commands are refused
  (approval mode "deny-dangerous"), no messaging gateway is connected, no MCP
  servers are configured and subagents are disabled.
- Never expose credentials or private data, never pretend to be the owner, and
  never attempt to widen your own access.
- When a request needs something outside this profile, explain that the host
  owner can enable it in another profile.
`

// profileNamePattern is the slug accepted as a profile name: lowercase letters,
// digits, "-" and "_", starting alphanumeric, at most 32 characters.
var profileNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ValidateProfileName accepts "default" and strict lowercase slugs. It rejects
// path separators, dots, whitespace, uppercase, empty input and names longer
// than 32 characters, so a name can never escape the profiles directory.
func ValidateProfileName(name string) error {
	if name == DefaultProfileName || profileNamePattern.MatchString(name) {
		return nil
	}
	return fmt.Errorf("config: invalid profile name %q (want %q or a lowercase slug matching %s)",
		name, DefaultProfileName, profileNamePattern)
}

// ActiveProfile returns the profile this process should use:
//
//  1. $GO_AGENT_PROFILE, when set to a valid name (invalid values are ignored);
//  2. the trimmed contents of <baseHome>/active_profile, when valid;
//  3. "default".
func ActiveProfile(baseHome string) string {
	if name := strings.TrimSpace(os.Getenv(EnvProfile)); name != "" && ValidateProfileName(name) == nil {
		return name
	}
	baseHome = strings.TrimSpace(baseHome)
	if baseHome != "" {
		data, err := os.ReadFile(filepath.Join(baseHome, ActiveProfileFile))
		if err == nil {
			if name := strings.TrimSpace(string(data)); name != "" && ValidateProfileName(name) == nil {
				return name
			}
		}
	}
	return DefaultProfileName
}

// SetActiveProfile records the default active profile under baseHome. Setting
// "default" removes the marker file instead of writing it. A non-default
// profile must already exist.
func SetActiveProfile(baseHome, name string) error {
	baseHome = strings.TrimSpace(baseHome)
	if baseHome == "" {
		return errors.New("config: base home directory is empty")
	}
	if err := ValidateProfileName(name); err != nil {
		return err
	}
	marker := filepath.Join(baseHome, ActiveProfileFile)
	if name == DefaultProfileName {
		if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("config: clear %s: %w", marker, err)
		}
		return nil
	}
	profileHome := filepath.Join(baseHome, ProfilesDirName, name)
	info, err := os.Stat(profileHome)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("config: profile %q does not exist (create it with: go-agent profile create %s)", name, name)
		}
		return fmt.Errorf("config: stat %s: %w", profileHome, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("config: %s is not a profile directory", profileHome)
	}
	if err := os.MkdirAll(baseHome, 0o755); err != nil {
		return fmt.Errorf("config: create %s: %w", baseHome, err)
	}
	return writeFileAtomic(marker, []byte(name+"\n"))
}

// ProfileNameFromHome derives the profile name that backs a resolved home
// directory: <base>/profiles/<name> is <name>; anything else is "default".
func ProfileNameFromHome(home string) string {
	clean := filepath.Clean(strings.TrimSpace(home))
	if clean == "" || clean == "." {
		return DefaultProfileName
	}
	if filepath.Base(filepath.Dir(clean)) == ProfilesDirName {
		if name := filepath.Base(clean); ValidateProfileName(name) == nil {
			return name
		}
	}
	return DefaultProfileName
}

// ResolveProfileHome resolves the profile name and the home directory that
// backs it. An explicit profile wins over the active one; "default" resolves to
// baseHome, every other profile to <baseHome>/profiles/<name>.
func ResolveProfileHome(baseHome, explicitProfile string) (profileName, homeDir string, err error) {
	name := strings.TrimSpace(explicitProfile)
	if name != "" {
		if err := ValidateProfileName(name); err != nil {
			return "", "", err
		}
	} else {
		if envName := strings.TrimSpace(os.Getenv(EnvProfile)); envName != "" {
			if err := ValidateProfileName(envName); err != nil {
				return "", "", fmt.Errorf("config: invalid %s: %w", EnvProfile, err)
			}
			name = envName
		} else {
			name = ActiveProfile(baseHome)
		}
	}
	if name == DefaultProfileName {
		return DefaultProfileName, baseHome, nil
	}
	return name, filepath.Join(baseHome, ProfilesDirName, name), nil
}

// ProfileInfo summarizes one profile for listing and creation.
type ProfileInfo struct {
	Name           string
	HomeDir        string
	Provider       string
	Model          string
	ApprovalMode   string
	SandboxBackend string
	Active         bool
}

// CreateProfileOptions tunes CreateProfile.
type CreateProfileOptions struct {
	// Preset is PresetDefault, PresetGuest, or empty for the name-based default
	// (a profile named "guest" gets PresetGuest, everything else
	// PresetDefault).
	Preset string
	// CopyLLMEnv copies only LLM provider API keys from the base home's .env.
	// Gateway secrets such as DISCORD_BOT_TOKEN are never copied.
	CopyLLMEnv bool
}

// ListProfiles summarizes the built-in "default" profile followed by the
// profiles under <baseHome>/profiles, sorted by name. A profile without a
// config.yaml yet is still listed, with default values.
func ListProfiles(baseHome string) ([]ProfileInfo, error) {
	baseHome = strings.TrimSpace(baseHome)
	active := ActiveProfile(baseHome)

	defaultPaths := NewPaths(baseHome)
	defaultCfg, err := loadProfileSummary(defaultPaths.ConfigFile)
	if err != nil {
		return nil, err
	}
	infos := []ProfileInfo{profileInfoFromConfig(DefaultProfileName, baseHome, defaultCfg, active)}

	root := filepath.Join(baseHome, ProfilesDirName)
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return infos, nil
		}
		return nil, fmt.Errorf("config: read %s: %w", root, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || name == DefaultProfileName {
			continue
		}
		if ValidateProfileName(name) != nil {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		home := filepath.Join(root, name)
		cfg, err := loadProfileSummary(NewPaths(home).ConfigFile)
		if err != nil {
			return nil, err
		}
		infos = append(infos, profileInfoFromConfig(name, home, cfg, active))
	}
	return infos, nil
}

// CreateProfile creates a new isolated profile with its own directory tree,
// config.yaml and (for the guest preset) SOUL.md. The new profile inherits the
// base home's LLM endpoint settings so it works out of the box, but nothing
// else: approval policy, memory, gateways and MCP servers start from defaults.
func CreateProfile(baseHome, name string, opts CreateProfileOptions) (ProfileInfo, error) {
	baseHome = strings.TrimSpace(baseHome)
	if baseHome == "" {
		return ProfileInfo{}, errors.New("config: base home directory is empty")
	}
	if err := ValidateProfileName(name); err != nil {
		return ProfileInfo{}, err
	}
	if name == DefaultProfileName {
		return ProfileInfo{}, fmt.Errorf("config: profile %q always exists (it is the base home)", name)
	}

	preset := strings.TrimSpace(opts.Preset)
	switch preset {
	case "":
		if name == PresetGuest {
			preset = PresetGuest
		} else {
			preset = PresetDefault
		}
	case PresetDefault, PresetGuest:
	default:
		return ProfileInfo{}, fmt.Errorf("config: invalid profile preset %q (want %q or %q)",
			opts.Preset, PresetDefault, PresetGuest)
	}

	profilesRoot := filepath.Join(baseHome, ProfilesDirName)
	profileHome := filepath.Join(profilesRoot, name)
	if err := ensureStrictlyInside(profilesRoot, profileHome); err != nil {
		return ProfileInfo{}, err
	}
	if _, err := os.Stat(profileHome); err == nil {
		return ProfileInfo{}, fmt.Errorf("config: profile %q already exists at %s", name, profileHome)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return ProfileInfo{}, fmt.Errorf("config: stat %s: %w", profileHome, err)
	}

	cfg, err := profileBaseConfig(baseHome)
	if err != nil {
		return ProfileInfo{}, err
	}
	if preset == PresetGuest {
		// A guest is a lock-down: refuse dangerous commands, disable background
		// memory review and subagents, connect no gateway and load no MCP
		// servers. GuestSoulPrompt also tells the model what it cannot do.
		cfg.ApprovalMode = ApprovalDenyDangerous
		cfg.Memory.BackgroundReview = false
		cfg.Subagent.MaxDepth = 0
		cfg.Gateway = GatewayConfig{}
		cfg.MCPServers = map[string]MCPServerConfig{}
	}
	// Refuse to create a profile that could never start: the inherited
	// endpoint settings must form a valid configuration.
	if err := cfg.Validate(); err != nil {
		return ProfileInfo{}, fmt.Errorf("config: profile %q: %w", name, err)
	}

	paths := NewPaths(profileHome)
	if err := paths.EnsureDirs(); err != nil {
		return ProfileInfo{}, err
	}
	// A failed creation must not leave a half-built directory behind: it would
	// block retrying with the same name.
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(profileHome)
		}
	}()

	if err := Save(paths.ConfigFile, cfg); err != nil {
		return ProfileInfo{}, err
	}
	if preset == PresetGuest {
		soul := strings.TrimRight(GuestSoulPrompt, "\n") + "\n"
		if err := os.WriteFile(paths.SoulFile, []byte(soul), 0o644); err != nil {
			return ProfileInfo{}, fmt.Errorf("config: write %s: %w", paths.SoulFile, err)
		}
	}
	if opts.CopyLLMEnv {
		if err := copyLLMEnv(baseHome, profileHome, cfg.APIKeyEnv, cfg.Fallback.APIKeyEnv); err != nil {
			return ProfileInfo{}, err
		}
	}
	// Subscription OAuth credentials (Gemini/Antigravity, Codex, Claude login)
	// live in <home>/auth. A new profile on such a provider cannot start
	// without them, and they are same-user local credentials, so they are
	// always copied — with 0600 permissions, into the profile's own auth dir.
	if err := copyAuthDir(baseHome, profileHome); err != nil {
		return ProfileInfo{}, err
	}

	complete = true
	return profileInfoFromConfig(name, profileHome, cfg, ActiveProfile(baseHome)), nil
}

// copyAuthDir copies the base home's subscription credentials into the new
// profile. A missing auth directory is fine (API-key profiles have none).
func copyAuthDir(baseHome, profileHome string) error {
	src := NewPaths(baseHome).AuthDir
	entries, err := os.ReadDir(src)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("config: read %s: %w", src, err)
	}
	dst := NewPaths(profileHome).AuthDir
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return fmt.Errorf("config: create %s: %w", dst, err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue // credentials are flat files; ignore anything else
		}
		data, err := os.ReadFile(filepath.Join(src, entry.Name()))
		if err != nil {
			return fmt.Errorf("config: read %s: %w", entry.Name(), err)
		}
		target := filepath.Join(dst, entry.Name())
		if err := os.WriteFile(target, data, 0o600); err != nil {
			return fmt.Errorf("config: write %s: %w", target, err)
		}
	}
	return nil
}

// DeleteProfile removes a profile directory. The built-in "default" profile can
// never be deleted, and the active profile is protected unless force is set. A
// forced delete of the active profile first resets the active choice to
// "default".
func DeleteProfile(baseHome, name string, force bool) error {
	baseHome = strings.TrimSpace(baseHome)
	if baseHome == "" {
		return errors.New("config: base home directory is empty")
	}
	if name == DefaultProfileName {
		return fmt.Errorf("config: cannot delete the %q profile", DefaultProfileName)
	}
	if err := ValidateProfileName(name); err != nil {
		return err
	}
	profilesRoot := filepath.Join(baseHome, ProfilesDirName)
	profileHome := filepath.Join(profilesRoot, name)
	if err := ensureStrictlyInside(profilesRoot, profileHome); err != nil {
		return err
	}
	info, err := os.Stat(profileHome)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("config: profile %q does not exist", name)
		}
		return fmt.Errorf("config: stat %s: %w", profileHome, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("config: %s is not a profile directory", profileHome)
	}
	if ActiveProfile(baseHome) == name {
		if !force {
			return fmt.Errorf("config: profile %q is active; switch profiles first or pass force", name)
		}
		if err := SetActiveProfile(baseHome, DefaultProfileName); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(profileHome); err != nil {
		return fmt.Errorf("config: delete profile %q: %w", name, err)
	}
	return nil
}

// profileInfoFromConfig projects a Config onto a ProfileInfo row.
func profileInfoFromConfig(name, home string, cfg *Config, active string) ProfileInfo {
	info := ProfileInfo{Name: name, HomeDir: home, Active: active == name}
	if cfg != nil {
		info.Provider = cfg.Provider
		info.Model = cfg.Model
		info.ApprovalMode = cfg.ApprovalMode
		info.SandboxBackend = cfg.Sandbox.Backend
	}
	return info
}

// loadProfileSummary reads one profile's config.yaml without touching the
// process environment (unlike Load, which also imports .env). A missing file
// yields the defaults.
func loadProfileSummary(configFile string) (*Config, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(configFile)
	switch {
	case err == nil:
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("config: parse %s: %w", configFile, err)
		}
		cfg.applyDefaults()
	case errors.Is(err, fs.ErrNotExist):
		// A profile without config.yaml yet still lists with default values.
	default:
		return nil, fmt.Errorf("config: read %s: %w", configFile, err)
	}
	return cfg, nil
}

// profileBaseConfig builds a new profile's configuration. It starts from the
// defaults and copies only the base home's LLM endpoint settings (provider,
// model, base_url, api_key_env, cache_key, retry, fallback) so the profile
// talks to the same endpoint out of the box.
func profileBaseConfig(baseHome string) (*Config, error) {
	cfg := DefaultConfig()
	baseFile := NewPaths(baseHome).ConfigFile
	data, err := os.ReadFile(baseFile)
	switch {
	case err == nil:
		base := DefaultConfig()
		if err := yaml.Unmarshal(data, base); err != nil {
			return nil, fmt.Errorf("config: parse %s: %w", baseFile, err)
		}
		base.applyDefaults()
		if provider := strings.TrimSpace(base.Provider); provider != "" {
			cfg.Provider = provider
		}
		if model := strings.TrimSpace(base.Model); model != "" {
			cfg.Model = model
		}
		cfg.BaseURL = base.BaseURL
		cfg.APIKeyEnv = base.APIKeyEnv
		cfg.CacheKey = base.CacheKey
		cfg.Retry = base.Retry
		cfg.Fallback = base.Fallback
	case errors.Is(err, fs.ErrNotExist):
		// No base config: the profile starts from the built-in defaults.
	default:
		return nil, fmt.Errorf("config: read %s: %w", baseFile, err)
	}
	return cfg, nil
}

// llmAPIKeyEnvNames are the only environment variables --copy-env may copy
// between profiles. Gateway secrets are deliberately absent.
var llmAPIKeyEnvNames = []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"}

// copyLLMEnv copies LLM provider API keys from the base home's .env into the
// profile's .env (mode 0600). Only API keys are copied: gateway credentials
// such as DISCORD_BOT_TOKEN never leave the base profile.
func copyLLMEnv(baseHome, profileHome string, extraKeyEnvs ...string) error {
	src := NewPaths(baseHome).EnvFile
	data, err := os.ReadFile(src)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("config: read %s: %w", src, err)
	}

	allowed := make(map[string]struct{}, len(llmAPIKeyEnvNames)+len(extraKeyEnvs))
	for _, key := range llmAPIKeyEnvNames {
		allowed[key] = struct{}{}
	}
	for _, extra := range extraKeyEnvs {
		if key := strings.TrimSpace(extra); key != "" {
			allowed[key] = struct{}{}
		}
	}

	seen := make(map[string]struct{}, len(allowed))
	lines := make([]string, 0, len(allowed))
	raw := strings.TrimPrefix(string(data), string(rune(0xFEFF)))
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = trimExportPrefix(line)
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if _, allowedKey := allowed[key]; !allowedKey {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		value = unquote(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		seen[key] = struct{}{}
		lines = append(lines, key+"="+quoteProfileEnvValue(value))
	}
	if len(lines) == 0 {
		return nil
	}

	dst := NewPaths(profileHome).EnvFile
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("config: create %s: %w", filepath.Dir(dst), err)
	}
	// writeFileAtomic creates its temp file with mode 0600, so the profile .env
	// stays private.
	return writeFileAtomic(dst, []byte(strings.Join(lines, "\n")+"\n"))
}

func quoteProfileEnvValue(v string) string {
	if !strings.ContainsAny(v, " \t#\"'\\") {
		return v
	}
	escaped := strings.ReplaceAll(v, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

// ensureStrictlyInside verifies that target is a strict descendant of root, so
// a profile path can never resolve outside <baseHome>/profiles.
func ensureStrictlyInside(root, target string) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("config: resolve %s: %w", root, err)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("config: resolve %s: %w", target, err)
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return fmt.Errorf("config: relate %s to %s: %w", target, root, err)
	}
	if rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("config: refusing to touch %s: it is outside %s", target, root)
	}
	return nil
}
