// Package config loads go-agent's runtime configuration. Configuration lives
// in a home directory (default ~/.go-agent, overridable with GO_AGENT_HOME):
//
//	config.yaml   provider/model/agent settings
//	.env          secrets (API keys, bot tokens)
//	state.db      sessions and messages
//	whatsapp.db   WhatsApp session keys
//	SOUL.md       agent personality
//	memories/     MEMORY.md and USER.md
//	skills/       user-installed skills
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnvHome is the environment variable that overrides the go-agent home
// directory.
const EnvHome = "GO_AGENT_HOME"

// DefaultHomeDirName is the home directory created under the user's home.
const DefaultHomeDirName = ".go-agent"

// ResolveHomeDir returns the go-agent home directory: $GO_AGENT_HOME when set
// to a non-empty value, otherwise ~/.go-agent.
func ResolveHomeDir() string {
	if dir := strings.TrimSpace(os.Getenv(EnvHome)); dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, DefaultHomeDirName)
	}
	return DefaultHomeDirName
}

// Paths holds the well-known files and directories under the go-agent home.
type Paths struct {
	Home        string
	ConfigFile  string
	EnvFile     string
	StateDB     string
	WhatsAppDB  string
	SoulFile    string
	MemoriesDir string
	SkillsDir   string
	// TmpDir holds runtime artifacts such as spilled tool output.
	TmpDir string
	// AuthDir holds subscription OAuth credentials (0700, one file per
	// provider at 0600).
	AuthDir string
	// MCPCacheDir caches discovered MCP tool schemas (one validated JSON file
	// per server, 0700).
	MCPCacheDir string
}

// NewPaths derives the standard layout rooted at homeDir.
func NewPaths(homeDir string) Paths {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		home = DefaultHomeDirName
	}
	return Paths{
		Home:        home,
		ConfigFile:  filepath.Join(home, "config.yaml"),
		EnvFile:     filepath.Join(home, ".env"),
		StateDB:     filepath.Join(home, "state.db"),
		WhatsAppDB:  filepath.Join(home, "whatsapp.db"),
		SoulFile:    filepath.Join(home, "SOUL.md"),
		MemoriesDir: filepath.Join(home, "memories"),
		SkillsDir:   filepath.Join(home, "skills"),
		TmpDir:      filepath.Join(home, "tmp"),
		AuthDir:     filepath.Join(home, "auth"),
		MCPCacheDir: filepath.Join(home, "mcp_cache"),
	}
}

// EnsureDirs creates every directory a Paths value needs. It is idempotent and
// safe to call on an already-populated home directory.
func (p Paths) EnsureDirs() error {
	dirs := []string{
		p.Home,
		filepath.Dir(p.ConfigFile),
		filepath.Dir(p.EnvFile),
		filepath.Dir(p.StateDB),
		filepath.Dir(p.WhatsAppDB),
		filepath.Dir(p.SoulFile),
		p.MemoriesDir,
		p.SkillsDir,
		p.TmpDir,
	}
	seen := make(map[string]struct{}, len(dirs))
	for _, dir := range dirs {
		if dir == "" || dir == "." {
			continue
		}
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("config: create %s: %w", dir, err)
		}
	}
	// Credentials deserve tighter permissions than the rest of the home.
	if p.AuthDir != "" && p.AuthDir != "." {
		if err := os.MkdirAll(p.AuthDir, 0o700); err != nil {
			return fmt.Errorf("config: create %s: %w", p.AuthDir, err)
		}
		_ = os.Chmod(p.AuthDir, 0o700) // best-effort on Windows
	}
	// The MCP schema cache contains no credentials, but the agent can read it,
	// so keep the tight permissions that make tampering less likely.
	if p.MCPCacheDir != "" && p.MCPCacheDir != "." {
		if err := os.MkdirAll(p.MCPCacheDir, 0o700); err != nil {
			return fmt.Errorf("config: create %s: %w", p.MCPCacheDir, err)
		}
		_ = os.Chmod(p.MCPCacheDir, 0o700) // best-effort on Windows
	}
	return nil
}
