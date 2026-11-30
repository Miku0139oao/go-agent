package config

import (
	"errors"
	"io/fs"
	"os"
	"strings"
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
	for _, line := range strings.Split(string(data), "\n") {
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
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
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
