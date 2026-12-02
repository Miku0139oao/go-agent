package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The MCP schema cache stores a validated snapshot of one server's tool
// metadata so lazy servers can be discovered without a dial. It is an
// optimization only: a cache miss, a failed validation or any I/O error
// degrades to "no cache", never to wrong behavior. Cached content is never
// executed — mcp_call always resolves the remote tool name against the live
// session's ListTools result — and the file is only trusted after a version,
// exact server-name and config-fingerprint match.
const (
	schemaCacheVersion  = 1
	schemaCacheMaxBytes = 8 << 20
)

// cachedTool is one tool entry as stored on disk. Schema is the raw JSON
// schema map; it is rendered to the model through mcp_describe/mcp_search but
// never registered as a tool.
type cachedTool struct {
	Name        string         `json:"name"`
	RemoteName  string         `json:"remote_name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
	ReadOnly    bool           `json:"read_only"`
}

type schemaCacheFile struct {
	Version     int          `json:"version"`
	Server      string       `json:"server"`
	Fingerprint string       `json:"fingerprint"`
	FetchedAt   time.Time    `json:"fetched_at"`
	Tools       []cachedTool `json:"tools"`
}

// cacheFileName derives the per-server cache filename. The sanitized name is
// for readability; the short hash suffix disambiguates sanitizeName collisions
// ("a/b" vs "a_b") and avoids Windows reserved device names (a server named
// CON would otherwise make os.ReadFile("CON.json") hit the console device).
func cacheFileName(server string) string {
	sum := sha256.Sum256([]byte(server))
	return sanitizeName(server) + "-" + hex.EncodeToString(sum[:4]) + ".json"
}

// serverFingerprint identifies the tool-surface-relevant configuration of one
// server. Fields are length-prefixed so the encoding is injective. Env values
// and header values are hashed, never stored: rotating a credential or header
// invalidates the cache (one safe miss, then a dial rewrites it). TokenFile,
// RedirectURL and the lazy flag do not affect the tool surface and are
// excluded, so changing them does not invalidate.
func serverFingerprint(cfg ServerConfig) string {
	h := sha256.New()
	write := func(field, value string) {
		fmt.Fprintf(h, "%d:%s=%d:", len(field), field, len(value))
		_, _ = h.Write([]byte(value))
	}
	write("version", "v1")
	write("transport", effectiveTransport(cfg))
	write("command", cfg.Command)
	write("args", strings.Join(cfg.Args, "\x1f"))
	write("url", cfg.URL)
	write("include", strings.Join(cfg.Include, "\x1f"))
	write("exclude", strings.Join(cfg.Exclude, "\x1f"))
	for _, key := range sortedKeys(cfg.Env) {
		write("env."+key, hashSecret(cfg.Env[key]))
	}
	for _, key := range sortedKeys(cfg.Headers) {
		write("header."+key, hashSecret(cfg.Headers[key]))
	}
	if cfg.OAuth != nil {
		write("oauth.client_id", cfg.OAuth.ClientID)
		write("oauth.scopes", strings.Join(cfg.OAuth.Scopes, "\x1f"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// effectiveTransport applies the same inference as transportFor without
// building the transport.
func effectiveTransport(cfg ServerConfig) string {
	transport := strings.ToLower(strings.TrimSpace(cfg.Transport))
	if transport == "" {
		switch {
		case cfg.Command != "":
			return "stdio"
		case cfg.URL != "":
			return "http"
		}
	}
	return transport
}

func hashSecret(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// loadSchemaCache reads and validates one server's cache file. Any doubt —
// unreadable file, oversized file, invalid JSON, wrong version, wrong server,
// fingerprint mismatch, malformed tool list — rejects the whole file.
func loadSchemaCache(dir string, cfg ServerConfig) (schemaCacheFile, bool) {
	var out schemaCacheFile
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(cfg.Name) == "" {
		return out, false
	}
	file, err := os.Open(filepath.Join(dir, cacheFileName(cfg.Name)))
	if err != nil {
		return out, false
	}
	data, err := io.ReadAll(io.LimitReader(file, schemaCacheMaxBytes+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || len(data) > schemaCacheMaxBytes {
		return out, false
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, false
	}
	if out.Version != schemaCacheVersion || out.Server != cfg.Name || out.Fingerprint != serverFingerprint(cfg) {
		return out, false
	}
	prefix := "mcp_" + sanitizeName(cfg.Name) + "_"
	seen := make(map[string]bool, len(out.Tools))
	for i := range out.Tools {
		tool := &out.Tools[i]
		if tool.Name == "" || tool.RemoteName == "" || !strings.HasPrefix(tool.Name, prefix) || seen[tool.Name] {
			return schemaCacheFile{}, false
		}
		seen[tool.Name] = true
		if tool.Schema == nil {
			tool.Schema = map[string]any{"type": "object"}
		}
	}
	return out, true
}

// storeSchemaCache writes the cache atomically: temp file in the same
// directory, 0600, rename over the target. A crash can never leave a
// partially written file that a later read would trust. Errors are returned
// for tests; production treats them as a missed optimization.
func storeSchemaCache(dir string, cfg ServerConfig, entries []cachedTool, fetchedAt time.Time) error {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(cfg.Name) == "" {
		return nil
	}
	payload, err := json.MarshalIndent(schemaCacheFile{
		Version:     schemaCacheVersion,
		Server:      cfg.Name,
		Fingerprint: serverFingerprint(cfg),
		FetchedAt:   fetchedAt,
		Tools:       entries,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".schema-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, cacheFileName(cfg.Name))); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
