package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func fingerprintTestConfig() ServerConfig {
	return ServerConfig{
		Name:    "fs",
		Command: "npx",
		Args:    []string{"-y", "server-filesystem", "/tmp"},
		Env:     map[string]string{"B_TOKEN": "secret-b", "A_TOKEN": "secret-a"},
		Headers: map[string]string{"Authorization": "Bearer hunter2"},
		Include: []string{"read_*"},
		Exclude: []string{"write_*"},
	}
}

func TestServerFingerprint(t *testing.T) {
	base := fingerprintTestConfig()
	other := fingerprintTestConfig()
	// Map iteration order must not matter.
	other.Env = map[string]string{"A_TOKEN": "secret-a", "B_TOKEN": "secret-b"}
	other.Headers = map[string]string{"Authorization": "Bearer hunter2"}
	if serverFingerprint(base) != serverFingerprint(other) {
		t.Fatal("fingerprint depends on map order")
	}

	changes := map[string]func(*ServerConfig){
		"command": func(c *ServerConfig) { c.Command = "node" },
		"args":    func(c *ServerConfig) { c.Args = append(c.Args, "--flag") },
		"url":     func(c *ServerConfig) { c.URL = "https://example.com/mcp" },
		"include": func(c *ServerConfig) { c.Include = []string{"*"} },
		"exclude": func(c *ServerConfig) { c.Exclude = nil },
		"env":     func(c *ServerConfig) { c.Env["A_TOKEN"] = "rotated" },
		"header":  func(c *ServerConfig) { c.Headers["Authorization"] = "Bearer rotated" },
	}
	baseline := serverFingerprint(base)
	for name, mutate := range changes {
		mutated := fingerprintTestConfig()
		mutate(&mutated)
		if got := serverFingerprint(mutated); got == baseline {
			t.Fatalf("%s change did not invalidate the fingerprint", name)
		}
	}
	// Fields that do not affect the tool surface do not invalidate.
	irrelevant := fingerprintTestConfig()
	irrelevant.TokenFile = "/elsewhere/tokens.json"
	if serverFingerprint(irrelevant) != baseline {
		t.Fatal("TokenFile changed the fingerprint")
	}

	// Secrets never appear in the fingerprint or in a stored file.
	dir := t.TempDir()
	cfg := fingerprintTestConfig()
	if err := storeSchemaCache(dir, cfg, []cachedTool{{Name: "mcp_fs_read_file", RemoteName: "read_file"}}, time.Now()); err != nil {
		t.Fatalf("store: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, cacheFileName(cfg.Name)))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-a", "secret-b", "hunter2"} {
		if strings.Contains(string(data), secret) || strings.Contains(serverFingerprint(cfg), secret) {
			t.Fatalf("cache exposes %q", secret)
		}
	}
}

func TestSchemaCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := fingerprintTestConfig()
	fetched := time.Now().UTC().Truncate(time.Second)
	entries := []cachedTool{
		{Name: "mcp_fs_read_file", RemoteName: "read_file", Description: "reads", Schema: map[string]any{"type": "object"}, ReadOnly: true},
		{Name: "mcp_fs_list", RemoteName: "list", Description: "lists", Schema: map[string]any{"type": "object"}},
	}
	if err := storeSchemaCache(dir, cfg, entries, fetched); err != nil {
		t.Fatalf("store: %v", err)
	}
	loaded, ok := loadSchemaCache(dir, cfg)
	if !ok {
		t.Fatal("cache did not load")
	}
	if loaded.Server != cfg.Name || !loaded.FetchedAt.Equal(fetched) || len(loaded.Tools) != 2 {
		t.Fatalf("loaded = %+v", loaded)
	}
	if loaded.Tools[0].Name != entries[0].Name || !loaded.Tools[0].ReadOnly || loaded.Tools[0].Schema["type"] != "object" {
		t.Fatalf("tool round-trip = %+v", loaded.Tools[0])
	}
	// No temp files survive a successful store.
	leftovers, err := filepath.Glob(filepath.Join(dir, ".schema-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("temp files left behind: %v (%v)", leftovers, err)
	}
}

func TestSchemaCacheRejects(t *testing.T) {
	cfg := fingerprintTestConfig()
	valid := func() schemaCacheFile {
		return schemaCacheFile{
			Version:     schemaCacheVersion,
			Server:      cfg.Name,
			Fingerprint: serverFingerprint(cfg),
			FetchedAt:   time.Now(),
			Tools:       []cachedTool{{Name: "mcp_fs_read_file", RemoteName: "read_file", Schema: map[string]any{"type": "object"}}},
		}
	}
	write := func(t *testing.T, dir string, file schemaCacheFile) {
		t.Helper()
		data, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, cacheFileName(cfg.Name)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cases := map[string]func(*schemaCacheFile){
		"wrong version":  func(f *schemaCacheFile) { f.Version = schemaCacheVersion + 1 },
		"wrong server":   func(f *schemaCacheFile) { f.Server = "other" },
		"fingerprint":    func(f *schemaCacheFile) { f.Fingerprint = strings.Repeat("0", 64) },
		"no prefix":      func(f *schemaCacheFile) { f.Tools[0].Name = "mcp_other_x" },
		"empty remote":   func(f *schemaCacheFile) { f.Tools[0].RemoteName = "" },
		"empty name":     func(f *schemaCacheFile) { f.Tools[0].Name = "" },
		"duplicate name": func(f *schemaCacheFile) { f.Tools = append(f.Tools, f.Tools[0]) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := valid()
			mutate(&file)
			write(t, dir, file)
			if _, ok := loadSchemaCache(dir, cfg); ok {
				t.Fatalf("%s: cache was trusted", name)
			}
		})
	}

	t.Run("corrupt json", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, cacheFileName(cfg.Name)), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := loadSchemaCache(dir, cfg); ok {
			t.Fatal("corrupt cache was trusted")
		}
	})
	t.Run("oversized", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, cacheFileName(cfg.Name)), []byte(strings.Repeat(" ", schemaCacheMaxBytes+1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := loadSchemaCache(dir, cfg); ok {
			t.Fatal("oversized cache was trusted")
		}
	})
	t.Run("wrong config", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, valid())
		changed := fingerprintTestConfig()
		changed.URL = "https://example.com/mcp"
		changed.Command = ""
		changed.Args = nil
		if _, ok := loadSchemaCache(dir, changed); ok {
			t.Fatal("cache survived a config fingerprint change")
		}
	})
	t.Run("nil schema substituted", func(t *testing.T) {
		dir := t.TempDir()
		file := valid()
		file.Tools[0].Schema = nil
		write(t, dir, file)
		loaded, ok := loadSchemaCache(dir, cfg)
		if !ok {
			t.Fatal("cache with a nil schema was rejected")
		}
		if loaded.Tools[0].Schema["type"] != "object" {
			t.Fatalf("nil schema not substituted: %+v", loaded.Tools[0].Schema)
		}
	})
}

func TestSchemaCacheAtomicReplace(t *testing.T) {
	dir := t.TempDir()
	cfg := fingerprintTestConfig()
	first := []cachedTool{{Name: "mcp_fs_read_file", RemoteName: "read_file", Schema: map[string]any{"type": "object"}}}
	if err := storeSchemaCache(dir, cfg, first, time.Now()); err != nil {
		t.Fatal(err)
	}
	second := []cachedTool{
		{Name: "mcp_fs_read_file", RemoteName: "read_file", Schema: map[string]any{"type": "object"}},
		{Name: "mcp_fs_echo", RemoteName: "echo", Schema: map[string]any{"type": "object"}},
	}
	if err := storeSchemaCache(dir, cfg, second, time.Now()); err != nil {
		t.Fatal(err)
	}
	loaded, ok := loadSchemaCache(dir, cfg)
	if !ok || len(loaded.Tools) != 2 {
		t.Fatalf("replaced cache did not load: %+v ok=%v", loaded, ok)
	}
	if info, err := os.Stat(filepath.Join(dir, cacheFileName(cfg.Name))); err == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("cache mode = %o, want 0600", info.Mode().Perm())
	}
}

func TestLoadSchemaCacheWithoutDir(t *testing.T) {
	if _, ok := loadSchemaCache("", fingerprintTestConfig()); ok {
		t.Fatal("empty dir returned a cache hit")
	}
	if _, ok := loadSchemaCache(t.TempDir(), ServerConfig{}); ok {
		t.Fatal("empty server name returned a cache hit")
	}
}
