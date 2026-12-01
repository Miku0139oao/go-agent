package config

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// LoadEnvFile loads KEY=VALUE pairs from path into the process environment.
//
// The format is the familiar .env dialect:
//
//   - blank lines and lines whose first non-space character is '#' are ignored
//   - an optional leading "export " is stripped
//   - a single surrounding pair of single or double quotes is removed
//   - variables already present in the environment are NOT overwritten, so
//     real process env always wins over the file
//
// A missing file is not an error. LoadEnvFile is intended to be called once at
// startup, before providers read their API keys.
func LoadEnvFile(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	// Snapshot pre-existing process environment keys so real process env always
	// wins over the file, while later lines in .env override earlier lines.
	preExisting := make(map[string]struct{})
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok {
			preExisting[k] = struct{}{}
		}
	}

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
		if key == "" {
			continue
		}
		value = unquote(strings.TrimSpace(value))
		if _, exists := preExisting[key]; !exists {
			if err := os.Setenv(key, value); err != nil {
				return err
			}
		}
		// .env is reserved for secrets; register both the file value and any
		// overriding process-env value unless the key is clearly a non-secret
		// path/URL/host/proxy setting.
		if !isNonSecretEnvKey(key) {
			redact.RegisterSecret(value)
			if active := strings.TrimSpace(os.Getenv(key)); active != "" {
				redact.RegisterSecret(active)
			}
		}
	}
	return nil
}

func isNonSecretEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	switch upper {
	case "GO_AGENT_HOME", "GO_AGENT_PROFILE", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"ALL_PROXY", "LOG_LEVEL", "TZ", "LANG", "LC_ALL", "PATH", "HOME", "USER", "SHELL":
		return true
	}
	for _, suffix := range []string{"_HOME", "_DIR", "_PATH", "_HOST", "_PORT", "_URL", "_MODEL", "_PROVIDER"} {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

// IsSecretEnvKey reports whether an environment variable name holds a
// credential that should be registered with the redactor and scrubbed from
// untrusted child tool environments.
func IsSecretEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	for _, marker := range []string{"API_KEY", "SECRET", "TOKEN", "PASSWORD", "PASSWD", "PRIVATE_KEY", "AUTH_KEY", "ACCESS_KEY"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

// trimExportPrefix removes a leading "export" keyword plus separating space.
func trimExportPrefix(line string) string {
	rest, ok := strings.CutPrefix(line, "export")
	if !ok {
		return line
	}
	if rest == "" {
		return line
	}
	if rest[0] != ' ' && rest[0] != '\t' {
		return line
	}
	return strings.TrimSpace(rest)
}

// unquote strips one matching pair of surrounding single or double quotes.
func unquote(s string) string {
	if len(s) < 2 {
		return s
	}
	first, last := s[0], s[len(s)-1]
	if first != last || (first != '"' && first != '\'') {
		return s
	}
	inner := s[1 : len(s)-1]
	if first == '"' {
		// Honour the two escapes that appear in real .env files; leave other
		// backslashes alone so Windows paths survive.
		inner = strings.ReplaceAll(inner, `\"`, `"`)
		inner = strings.ReplaceAll(inner, `\\`, `\`)
	}
	return inner
}

// ExpandEnvString expands $VAR and ${VAR} references in s from the process
// environment.
func ExpandEnvString(s string) string {
	return os.ExpandEnv(s)
}

// ExpandEnvMap returns a copy of m with $VAR and ${VAR} references expanded.
// References are resolved against m first and the process environment second,
// and expansion is recursive: a map value may reference another map entry.
// Cycles are detected and left unexpanded rather than looping forever.
func ExpandEnvMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	var expand func(key string, stack map[string]struct{}) string
	expand = func(key string, stack map[string]struct{}) string {
		if _, seen := stack[key]; seen {
			return m[key]
		}
		stack[key] = struct{}{}
		defer delete(stack, key)
		return os.Expand(m[key], func(ref string) string {
			if _, ok := m[ref]; ok {
				return expand(ref, stack)
			}
			return os.Getenv(ref)
		})
	}
	for key := range m {
		out[key] = expand(key, make(map[string]struct{}, len(m)))
	}
	return out
}
