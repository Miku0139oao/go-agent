package config

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// isolateProfileEnv clears the profile override so tests never inherit the
// developer's own GO_AGENT_PROFILE.
func isolateProfileEnv(t *testing.T) {
	t.Helper()
	t.Setenv(EnvProfile, "")
}

func TestProfileValidateName(t *testing.T) {
	valid := []string{
		DefaultProfileName,
		"guest",
		"a",
		"0",
		"a1",
		"a-b",
		"a_b",
		"work-2026",
		strings.Repeat("a", 32),
	}
	for _, name := range valid {
		if err := ValidateProfileName(name); err != nil {
			t.Errorf("ValidateProfileName(%q) = %v, want nil", name, err)
		}
	}

	invalid := []string{
		"",
		"..",
		".",
		"a/b",
		`a\b`,
		"../escape",
		"A",
		"Guest",
		"a b",
		" a",
		"a ",
		"-a",
		"_a",
		"a.b",
		"a:b",
		"café",
		strings.Repeat("a", 33),
	}
	for _, name := range invalid {
		if err := ValidateProfileName(name); err == nil {
			t.Errorf("ValidateProfileName(%q) = nil, want error", name)
		}
	}
}

func TestProfileResolveHome(t *testing.T) {
	base := t.TempDir()
	isolateProfileEnv(t)

	name, home, err := ResolveProfileHome(base, "")
	if err != nil {
		t.Fatalf("ResolveProfileHome(default) error: %v", err)
	}
	if name != DefaultProfileName || home != base {
		t.Fatalf("ResolveProfileHome(default) = (%q, %q), want (%q, %q)",
			name, home, DefaultProfileName, base)
	}

	name, home, err = ResolveProfileHome(base, "guest")
	if err != nil {
		t.Fatalf("ResolveProfileHome(guest) error: %v", err)
	}
	wantHome := filepath.Join(base, ProfilesDirName, "guest")
	if name != "guest" || home != wantHome {
		t.Fatalf("ResolveProfileHome(guest) = (%q, %q), want (%q, %q)", name, home, "guest", wantHome)
	}

	if _, _, err := ResolveProfileHome(base, "Bad Name"); err == nil {
		t.Fatal("ResolveProfileHome with an invalid name succeeded, want error")
	}
	if _, _, err := ResolveProfileHome(base, "../escape"); err == nil {
		t.Fatal("ResolveProfileHome with a traversal name succeeded, want error")
	}

	// The recorded active profile is used when no explicit profile is given.
	if err := os.MkdirAll(filepath.Join(base, ProfilesDirName, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SetActiveProfile(base, "work"); err != nil {
		t.Fatalf("SetActiveProfile(work) error: %v", err)
	}
	name, home, err = ResolveProfileHome(base, "")
	if err != nil || name != "work" || home != filepath.Join(base, ProfilesDirName, "work") {
		t.Fatalf("ResolveProfileHome(active) = (%q, %q, %v)", name, home, err)
	}

	// An explicit profile beats the active one.
	name, _, err = ResolveProfileHome(base, "guest")
	if err != nil || name != "guest" {
		t.Fatalf("ResolveProfileHome(explicit) = (%q, %v), want guest", name, err)
	}
}

func TestProfileActiveAndSetActive(t *testing.T) {
	base := t.TempDir()
	isolateProfileEnv(t)

	if got := ActiveProfile(base); got != DefaultProfileName {
		t.Fatalf("ActiveProfile(empty) = %q, want %q", got, DefaultProfileName)
	}

	// A profile must exist before it can be made active.
	if err := SetActiveProfile(base, "missing"); err == nil {
		t.Fatal("SetActiveProfile for a missing profile succeeded, want error")
	}
	if err := SetActiveProfile(base, "../escape"); err == nil {
		t.Fatal("SetActiveProfile with a traversal name succeeded, want error")
	}
	if err := SetActiveProfile(base, "Guest"); err == nil {
		t.Fatal("SetActiveProfile with an uppercase name succeeded, want error")
	}

	profHome := filepath.Join(base, ProfilesDirName, "work")
	if err := os.MkdirAll(profHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SetActiveProfile(base, "work"); err != nil {
		t.Fatalf("SetActiveProfile(work) error: %v", err)
	}
	if got := ActiveProfile(base); got != "work" {
		t.Fatalf("ActiveProfile after set = %q, want work", got)
	}
	marker := filepath.Join(base, ActiveProfileFile)
	data, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(data)) != "work" {
		t.Fatalf("active profile marker = %q, err=%v", data, err)
	}

	// The environment variable wins over the marker.
	t.Setenv(EnvProfile, "guest")
	if got := ActiveProfile(base); got != "guest" {
		t.Fatalf("ActiveProfile with env = %q, want guest", got)
	}
	// An invalid environment value is ignored in favor of the marker.
	t.Setenv(EnvProfile, "BAD")
	if got := ActiveProfile(base); got != "work" {
		t.Fatalf("ActiveProfile with invalid env = %q, want work", got)
	}
	t.Setenv(EnvProfile, "")

	// A corrupted marker file falls back to default.
	if err := os.WriteFile(marker, []byte("not a profile!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ActiveProfile(base); got != DefaultProfileName {
		t.Fatalf("ActiveProfile with corrupted marker = %q, want default", got)
	}

	// Setting default removes the marker.
	if err := SetActiveProfile(base, "work"); err != nil {
		t.Fatal(err)
	}
	if err := SetActiveProfile(base, DefaultProfileName); err != nil {
		t.Fatalf("SetActiveProfile(default) error: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("active profile marker still exists after reset: %v", err)
	}
	if got := ActiveProfile(base); got != DefaultProfileName {
		t.Fatalf("ActiveProfile after reset = %q, want default", got)
	}
}

func TestProfileCreateDefaultPresetAndCopyEnv(t *testing.T) {
	base := t.TempDir()
	isolateProfileEnv(t)

	basePaths := NewPaths(base)
	baseCfg := DefaultConfig()
	baseCfg.Provider = "anthropic"
	baseCfg.Model = "claude-sonnet-4-5"
	baseCfg.BaseURL = "https://example.invalid/v1"
	baseCfg.APIKeyEnv = "MY_CUSTOM_KEY"
	baseCfg.Retry = RetryConfig{MaxRetries: 5, InitialBackoffMs: 100, MaxBackoffMs: 2000}
	baseCfg.Fallback = FallbackConfig{Provider: "openai", Model: "gpt-4o-mini", APIKeyEnv: "OPENAI_API_KEY"}
	if err := Save(basePaths.ConfigFile, baseCfg); err != nil {
		t.Fatal(err)
	}
	baseEnv := strings.Join([]string{
		"OPENAI_API_KEY=sk-openai",
		`ANTHROPIC_API_KEY="sk-anthropic"`,
		"OPENROUTER_API_KEY=sk-openrouter",
		"MY_CUSTOM_KEY=sk-custom",
		"DISCORD_BOT_TOKEN=discord-secret",
		"TAVILY_API_KEY=tavily-secret",
		"",
	}, "\n")
	if err := os.WriteFile(basePaths.EnvFile, []byte(baseEnv), 0o600); err != nil {
		t.Fatal(err)
	}

	info, err := CreateProfile(base, "work", CreateProfileOptions{CopyLLMEnv: true})
	if err != nil {
		t.Fatalf("CreateProfile(work) error: %v", err)
	}
	if info.Name != "work" || info.HomeDir != filepath.Join(base, ProfilesDirName, "work") {
		t.Fatalf("CreateProfile info = %+v", info)
	}
	if info.Active {
		t.Fatal("new profile reported as active")
	}
	if info.Provider != "anthropic" || info.Model != "claude-sonnet-4-5" {
		t.Fatalf("new profile did not inherit the LLM endpoint: %+v", info)
	}

	profPaths := NewPaths(info.HomeDir)
	for _, dir := range []string{profPaths.Home, profPaths.MemoriesDir, profPaths.SkillsDir} {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			t.Fatalf("profile directory %s missing: %v", dir, err)
		}
	}

	data, err := os.ReadFile(profPaths.ConfigFile)
	if err != nil {
		t.Fatalf("read profile config: %v", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse profile config: %v", err)
	}
	if cfg.Provider != "anthropic" || cfg.Model != "claude-sonnet-4-5" ||
		cfg.BaseURL != "https://example.invalid/v1" || cfg.APIKeyEnv != "MY_CUSTOM_KEY" {
		t.Fatalf("LLM settings not copied from base config: %+v", cfg)
	}
	if cfg.Retry != baseCfg.Retry {
		t.Fatalf("retry settings not copied: %+v", cfg.Retry)
	}
	if cfg.Fallback != baseCfg.Fallback {
		t.Fatalf("fallback settings not copied: %+v", cfg.Fallback)
	}
	// The default preset keeps the ordinary approval policy.
	if cfg.ApprovalMode != DefaultApprovalMode {
		t.Fatalf("default preset approval_mode = %q, want %q", cfg.ApprovalMode, DefaultApprovalMode)
	}

	envData, err := os.ReadFile(profPaths.EnvFile)
	if err != nil {
		t.Fatalf("read profile .env: %v", err)
	}
	envText := string(envData)
	for _, want := range []string{
		"OPENAI_API_KEY=sk-openai",
		"ANTHROPIC_API_KEY=sk-anthropic",
		"OPENROUTER_API_KEY=sk-openrouter",
		"MY_CUSTOM_KEY=sk-custom",
	} {
		if !strings.Contains(envText, want) {
			t.Fatalf("profile .env missing %q:\n%s", want, envText)
		}
	}
	for _, forbidden := range []string{"DISCORD_BOT_TOKEN", "discord-secret", "TAVILY_API_KEY", "tavily-secret"} {
		if strings.Contains(envText, forbidden) {
			t.Fatalf("profile .env leaked a gateway secret %q:\n%s", forbidden, envText)
		}
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(profPaths.EnvFile)
		if err != nil {
			t.Fatalf("stat profile .env: %v", err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("profile .env mode = %v, want 0600", st.Mode().Perm())
		}
	}
}

func TestProfileCreateGuestPreset(t *testing.T) {
	base := t.TempDir()
	isolateProfileEnv(t)

	basePaths := NewPaths(base)
	baseCfg := DefaultConfig()
	baseCfg.Provider = "openai"
	baseCfg.Model = "gpt-4o-mini"
	baseCfg.ApprovalMode = ApprovalYOLO
	baseCfg.Memory.BackgroundReview = true
	baseCfg.Gateway.Discord.Enabled = true
	baseCfg.Gateway.Discord.AllowedChannelIDs = []string{"1234567890"}
	baseCfg.Gateway.WhatsApp.Enabled = true
	baseCfg.Gateway.WhatsApp.AllowedPhones = []string{"+15551234567"}
	baseCfg.MCPServers = map[string]MCPServerConfig{
		"filesystem": {Command: "mcp-filesystem", Enabled: boolPtr(true)},
	}
	if err := Save(basePaths.ConfigFile, baseCfg); err != nil {
		t.Fatal(err)
	}
	baseEnv := "OPENAI_API_KEY=sk-openai\nDISCORD_BOT_TOKEN=discord-secret\n"
	if err := os.WriteFile(basePaths.EnvFile, []byte(baseEnv), 0o600); err != nil {
		t.Fatal(err)
	}

	// A profile named "guest" defaults to the guest preset without --preset.
	info, err := CreateProfile(base, "guest", CreateProfileOptions{CopyLLMEnv: true})
	if err != nil {
		t.Fatalf("CreateProfile(guest) error: %v", err)
	}
	if info.ApprovalMode != ApprovalDenyDangerous {
		t.Fatalf("guest approval mode = %q, want %q", info.ApprovalMode, ApprovalDenyDangerous)
	}
	if info.Provider != "openai" || info.Model != "gpt-4o-mini" {
		t.Fatalf("guest did not inherit the LLM endpoint: %+v", info)
	}

	profPaths := NewPaths(info.HomeDir)
	data, err := os.ReadFile(profPaths.ConfigFile)
	if err != nil {
		t.Fatalf("read guest config: %v", err)
	}
	// Parse into a zero Config so an absent field is visibly zero and the
	// hardening can be verified on disk rather than through Load's defaults.
	var raw Config
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse guest config: %v", err)
	}
	if raw.ApprovalMode != ApprovalDenyDangerous {
		t.Fatalf("guest approval_mode = %q", raw.ApprovalMode)
	}
	if raw.Memory.BackgroundReview {
		t.Fatal("guest background memory review is enabled")
	}
	if raw.Subagent.MaxDepth != 0 {
		t.Fatalf("guest subagent.max_depth = %d, want 0", raw.Subagent.MaxDepth)
	}
	if raw.Gateway.Discord.Enabled || raw.Gateway.WhatsApp.Enabled {
		t.Fatalf("guest gateway is enabled: %+v", raw.Gateway)
	}
	if raw.Gateway.Discord.TokenEnv != "" ||
		len(raw.Gateway.Discord.AllowedUserIDs) != 0 ||
		len(raw.Gateway.Discord.AllowedChannelIDs) != 0 ||
		len(raw.Gateway.WhatsApp.AllowedPhones) != 0 ||
		len(raw.Gateway.WhatsApp.AllowedJIDs) != 0 {
		t.Fatalf("guest gateway kept credentials or allowlists: %+v", raw.Gateway)
	}
	if len(raw.MCPServers) != 0 {
		t.Fatalf("guest kept MCP servers: %+v", raw.MCPServers)
	}

	soul, err := os.ReadFile(profPaths.SoulFile)
	if err != nil {
		t.Fatalf("read guest SOUL.md: %v", err)
	}
	if want := strings.TrimRight(GuestSoulPrompt, "\n") + "\n"; string(soul) != want {
		t.Fatalf("guest SOUL.md = %q, want %q", soul, want)
	}

	envData, err := os.ReadFile(profPaths.EnvFile)
	if err != nil {
		t.Fatalf("read guest .env: %v", err)
	}
	if !strings.Contains(string(envData), "OPENAI_API_KEY=sk-openai") {
		t.Fatalf("guest .env missing the LLM key:\n%s", envData)
	}
	if strings.Contains(string(envData), "DISCORD_BOT_TOKEN") || strings.Contains(string(envData), "discord-secret") {
		t.Fatalf("guest .env leaked the Discord bot token:\n%s", envData)
	}

	// The guest preset can be requested explicitly for any name.
	visitor, err := CreateProfile(base, "visitor", CreateProfileOptions{Preset: PresetGuest})
	if err != nil {
		t.Fatalf("CreateProfile(visitor, guest preset) error: %v", err)
	}
	if visitor.ApprovalMode != ApprovalDenyDangerous {
		t.Fatalf("explicit guest preset approval mode = %q", visitor.ApprovalMode)
	}
	// Without --copy-env a guest profile gets no .env at all.
	if _, err := os.Stat(NewPaths(visitor.HomeDir).EnvFile); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("guest .env exists without CopyLLMEnv: %v", err)
	}
}

func TestProfileCreateValidation(t *testing.T) {
	base := t.TempDir()
	isolateProfileEnv(t)

	if _, err := CreateProfile(base, DefaultProfileName, CreateProfileOptions{}); err == nil {
		t.Fatal("CreateProfile(default) succeeded, want error")
	}
	for _, name := range []string{"", "..", "a/b", "Bad Name", "UPPER"} {
		if _, err := CreateProfile(base, name, CreateProfileOptions{}); err == nil {
			t.Fatalf("CreateProfile(%q) succeeded, want error", name)
		}
	}
	if _, err := CreateProfile(base, "work", CreateProfileOptions{Preset: "yolo"}); err == nil {
		t.Fatal("CreateProfile with an invalid preset succeeded, want error")
	}

	if _, err := CreateProfile(base, "work", CreateProfileOptions{}); err != nil {
		t.Fatalf("CreateProfile(work) error: %v", err)
	}
	if _, err := CreateProfile(base, "work", CreateProfileOptions{}); err == nil {
		t.Fatal("duplicate CreateProfile succeeded, want error")
	}

	// A failed creation must not leave a directory behind.
	if _, err := CreateProfile(base, "broken", CreateProfileOptions{Preset: "bogus"}); err == nil {
		t.Fatal("CreateProfile with a bogus preset succeeded")
	}
	if _, err := os.Stat(filepath.Join(base, ProfilesDirName, "broken")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("rejected profile left a directory behind: %v", err)
	}
}

func TestProfileList(t *testing.T) {
	base := t.TempDir()
	isolateProfileEnv(t)

	baseCfg := DefaultConfig()
	baseCfg.Provider = "openai"
	baseCfg.Model = "base-model"
	if err := Save(NewPaths(base).ConfigFile, baseCfg); err != nil {
		t.Fatal(err)
	}

	infos, err := ListProfiles(base)
	if err != nil {
		t.Fatalf("ListProfiles(empty) error: %v", err)
	}
	if len(infos) != 1 || infos[0].Name != DefaultProfileName || infos[0].HomeDir != base {
		t.Fatalf("ListProfiles(empty) = %+v", infos)
	}
	if !infos[0].Active {
		t.Fatal("default profile not marked active")
	}

	if _, err := CreateProfile(base, "zeta", CreateProfileOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateProfile(base, "alpha", CreateProfileOptions{}); err != nil {
		t.Fatal(err)
	}
	// A bare directory without config.yaml must still be listed with defaults.
	if err := os.MkdirAll(filepath.Join(base, ProfilesDirName, "bare"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Stray files and invalid directory names are ignored.
	if err := os.WriteFile(filepath.Join(base, ProfilesDirName, "README.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, ProfilesDirName, "Bad Name"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Give zeta a distinct model so the listing proves config.yaml is read.
	zetaPaths := NewPaths(filepath.Join(base, ProfilesDirName, "zeta"))
	zetaCfg := DefaultConfig()
	zetaCfg.Model = "zeta-model"
	zetaCfg.ApprovalMode = ApprovalAskAll
	zetaCfg.Sandbox.Backend = "docker"
	if err := Save(zetaPaths.ConfigFile, zetaCfg); err != nil {
		t.Fatal(err)
	}

	if err := SetActiveProfile(base, "alpha"); err != nil {
		t.Fatal(err)
	}

	infos, err = ListProfiles(base)
	if err != nil {
		t.Fatalf("ListProfiles error: %v", err)
	}
	names := make([]string, len(infos))
	for i, info := range infos {
		names[i] = info.Name
	}
	want := []string{DefaultProfileName, "alpha", "bare", "zeta"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("ListProfiles order = %v, want %v", names, want)
	}

	byName := make(map[string]ProfileInfo, len(infos))
	for _, info := range infos {
		byName[info.Name] = info
	}
	if byName[DefaultProfileName].Active || !byName["alpha"].Active {
		t.Fatalf("active flags wrong: %+v", infos)
	}
	if byName[DefaultProfileName].Model != "base-model" {
		t.Fatalf("default model = %q", byName[DefaultProfileName].Model)
	}
	zeta := byName["zeta"]
	if zeta.Model != "zeta-model" || zeta.ApprovalMode != ApprovalAskAll || zeta.SandboxBackend != "docker" {
		t.Fatalf("zeta summary = %+v", zeta)
	}
	bare := byName["bare"]
	if bare.Model != DefaultModel || bare.ApprovalMode != DefaultApprovalMode || bare.SandboxBackend != "local" {
		t.Fatalf("bare summary = %+v", bare)
	}
	if bare.HomeDir != filepath.Join(base, ProfilesDirName, "bare") {
		t.Fatalf("bare home = %q", bare.HomeDir)
	}
}

func TestProfileDelete(t *testing.T) {
	base := t.TempDir()
	isolateProfileEnv(t)

	if err := DeleteProfile(base, DefaultProfileName, true); err == nil {
		t.Fatal("DeleteProfile(default) succeeded, want error")
	}
	for _, name := range []string{"../escape", "a/b", "Bad Name", ""} {
		if err := DeleteProfile(base, name, true); err == nil {
			t.Fatalf("DeleteProfile(%q) succeeded, want error", name)
		}
	}
	if err := DeleteProfile(base, "ghost", true); err == nil {
		t.Fatal("DeleteProfile(nonexistent) succeeded, want error")
	}

	if _, err := CreateProfile(base, "temp", CreateProfileOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := SetActiveProfile(base, "temp"); err != nil {
		t.Fatal(err)
	}

	// An active profile is protected without force.
	if err := DeleteProfile(base, "temp", false); err == nil {
		t.Fatal("DeleteProfile(active, no force) succeeded, want error")
	}
	if _, err := os.Stat(filepath.Join(base, ProfilesDirName, "temp")); err != nil {
		t.Fatalf("active profile vanished after a refused delete: %v", err)
	}

	// Force deletes it and resets the active choice.
	if err := DeleteProfile(base, "temp", true); err != nil {
		t.Fatalf("DeleteProfile(active, force) error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, ProfilesDirName, "temp")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("profile directory still exists: %v", err)
	}
	if got := ActiveProfile(base); got != DefaultProfileName {
		t.Fatalf("active profile after force delete = %q, want default", got)
	}

	// An inactive profile deletes without force.
	if _, err := CreateProfile(base, "spare", CreateProfileOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := DeleteProfile(base, "spare", false); err != nil {
		t.Fatalf("DeleteProfile(inactive) error: %v", err)
	}
	if err := DeleteProfile(base, "spare", false); err == nil {
		t.Fatal("second DeleteProfile(spare) succeeded, want error")
	}
}

// boolPtr returns a pointer to v.
func boolPtr(v bool) *bool {
	return &v
}

// Subscription OAuth credentials live in <home>/auth; a new profile without
// them cannot start on Gemini/Antigravity or another subscription provider.
func TestCreateProfileCopiesAuth(t *testing.T) {
	isolateProfileEnv(t)
	base := t.TempDir()
	basePaths := NewPaths(base)
	if err := basePaths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	token := []byte(`{"access_token":"subscription-secret"}`)
	src := filepath.Join(basePaths.AuthDir, "google.json")
	if err := os.WriteFile(src, token, 0o600); err != nil {
		t.Fatal(err)
	}

	info, err := CreateProfile(base, "sub", CreateProfileOptions{})
	if err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	dst := filepath.Join(NewPaths(info.HomeDir).AuthDir, "google.json")
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, token) {
		t.Fatalf("auth not copied: %v", err)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(dst)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("auth file mode = %v (%v), want 0600", st.Mode().Perm(), err)
		}
	}
}

// A profile whose inherited endpoint settings are invalid is refused before
// anything is written.
func TestCreateProfileRejectsInvalidInheritedConfig(t *testing.T) {
	isolateProfileEnv(t)
	base := t.TempDir()
	basePaths := NewPaths(base)
	if err := basePaths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	baseCfg := DefaultConfig()
	baseCfg.Fallback = FallbackConfig{Provider: "not-a-provider"}
	if err := Save(basePaths.ConfigFile, baseCfg); err != nil {
		t.Fatal(err)
	}

	if _, err := CreateProfile(base, "broken", CreateProfileOptions{}); err == nil ||
		!strings.Contains(err.Error(), "not-a-provider") {
		t.Fatalf("CreateProfile error = %v, want a validation failure", err)
	}
	if _, err := os.Stat(filepath.Join(base, ProfilesDirName, "broken")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed creation left a profile directory behind: %v", err)
	}
}
