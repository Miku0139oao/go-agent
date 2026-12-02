package config

import (
	"os"
	"sort"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// EnvResolver resolves configuration values for one home: its parsed .env file
// plus the real process environment. Process values always win, so an
// explicitly exported variable still overrides the file, but loading a home
// never mutates the process environment — two homes can be resolved in the same
// process without leaking values into each other.
//
// A nil *EnvResolver behaves like the bare process environment, so zero-valued
// Config values keep working in tests and one-off callers.
type EnvResolver struct {
	file map[string]string
	proc func(string) (string, bool)
}

// NewEnvResolver builds a resolver over a parsed .env map. Only LoadEnvFileMap
// registers the file's secrets with the redactor; a map built any other way is
// used as-is.
func NewEnvResolver(file map[string]string) *EnvResolver {
	return &EnvResolver{file: file, proc: os.LookupEnv}
}

// NewEnvResolverWithProc is NewEnvResolver with an injectable process lookup
// (tests). A nil proc falls back to os.LookupEnv.
func NewEnvResolverWithProc(file map[string]string, proc func(string) (string, bool)) *EnvResolver {
	if proc == nil {
		proc = os.LookupEnv
	}
	return &EnvResolver{file: file, proc: proc}
}

// LoadEnvFileMap parses a .env file into a map without touching the process
// environment.
//
// The format is the familiar .env dialect:
//
//   - blank lines and lines whose first non-space character is '#' are ignored
//   - an optional leading "export " is stripped
//   - a single surrounding pair of single or double quotes is removed
//
// Later lines override earlier ones. A missing path (or an empty one) yields an
// empty map and no error. Every non-pathlike value is registered with the
// redactor as it is parsed — both the file value and any active process value —
// so .env-only secrets stay masked in logs and transcripts even though they
// never enter the process environment.
func LoadEnvFileMap(path string) (map[string]string, error) {
	values := make(map[string]string)
	path = strings.TrimSpace(path)
	if path == "" {
		return values, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return values, nil
		}
		return nil, err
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
		values[key] = value
		if !isNonSecretEnvKey(key) {
			redact.RegisterSecret(value)
			if active := strings.TrimSpace(os.Getenv(key)); active != "" {
				redact.RegisterSecret(active)
			}
		}
	}
	return values, nil
}

// Lookup resolves key: the process environment first, then the file.
func (e *EnvResolver) Lookup(key string) (string, bool) {
	if e == nil {
		return os.LookupEnv(key)
	}
	if e.proc != nil {
		if v, ok := e.proc(key); ok {
			return v, true
		}
	} else if v, ok := os.LookupEnv(key); ok {
		return v, true
	}
	if v, ok := e.file[key]; ok {
		return v, true
	}
	return "", false
}

// Get resolves key to its value, or "".
func (e *EnvResolver) Get(key string) string {
	v, _ := e.Lookup(key)
	return v
}

// FileOnly returns a copy of the file-backed values (no process values).
func (e *EnvResolver) FileOnly() map[string]string {
	if e == nil || len(e.file) == 0 {
		return nil
	}
	out := make(map[string]string, len(e.file))
	for k, v := range e.file {
		out[k] = v
	}
	return out
}

// ChildEnv builds the environment for a child process spawned by this
// runtime: base (the process environment snapshot) plus this home's file
// values for keys the process environment does not define. Process values win.
// The base slice is never modified.
func (e *EnvResolver) ChildEnv(base []string) []string {
	if e == nil || len(e.file) == 0 {
		return append([]string(nil), base...)
	}
	out := make([]string, 0, len(base)+len(e.file))
	present := make(map[string]struct{}, len(base))
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		present[key] = struct{}{}
		out = append(out, kv)
	}
	extra := make([]string, 0, len(e.file))
	for key, value := range e.file {
		if _, exists := present[key]; exists {
			continue
		}
		extra = append(extra, key+"="+value)
	}
	// Deterministic order keeps tests and diagnostics stable.
	sort.Strings(extra)
	return append(out, extra...)
}

// Expand expands $VAR and ${VAR} references in s, resolving each reference
// through Lookup (process first, then this home's .env). Unknown references
// expand to "".
func (e *EnvResolver) Expand(s string) string {
	if e == nil {
		return os.ExpandEnv(s)
	}
	return os.Expand(s, func(ref string) string { return e.Get(ref) })
}

// ExpandMap returns a copy of m with $VAR and ${VAR} references expanded.
// References resolve against m first (recursively) and the resolver second.
// Cycles are detected and left unexpanded rather than looping forever.
func (e *EnvResolver) ExpandMap(m map[string]string) map[string]string {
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
			return e.Get(ref)
		})
	}
	for key := range m {
		out[key] = expand(key, make(map[string]struct{}, len(m)))
	}
	return out
}
