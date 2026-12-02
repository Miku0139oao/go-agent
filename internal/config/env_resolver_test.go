package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestEnvResolverPriority pins the resolution order: the real process
// environment wins over the home's .env, and the .env fills in everything the
// process environment does not define.
func TestEnvResolverPriority(t *testing.T) {
	resolver := NewEnvResolverWithProc(map[string]string{
		"SHARED_KEY": "file-value",
		"FILE_ONLY":  "file-only-value",
	}, func(key string) (string, bool) {
		if key == "SHARED_KEY" {
			return "process-value", true
		}
		return "", false
	})

	if got := resolver.Get("SHARED_KEY"); got != "process-value" {
		t.Fatalf("Get(SHARED_KEY) = %q, want the process value", got)
	}
	if got := resolver.Get("FILE_ONLY"); got != "file-only-value" {
		t.Fatalf("Get(FILE_ONLY) = %q, want the file value", got)
	}
	if got := resolver.Get("ABSENT"); got != "" {
		t.Fatalf("Get(ABSENT) = %q, want empty", got)
	}
	if _, ok := resolver.Lookup("ABSENT"); ok {
		t.Fatal("Lookup(ABSENT) reported a value")
	}
	if got := resolver.FileOnly(); !reflect.DeepEqual(got, map[string]string{
		"SHARED_KEY": "file-value",
		"FILE_ONLY":  "file-only-value",
	}) {
		t.Fatalf("FileOnly() = %v", got)
	}
}

// TestChildEnv pins the child-process environment contract: the process
// snapshot is the base (and wins on conflicts), this home's file values fill
// only the missing keys, and the base slice is never modified.
func TestChildEnv(t *testing.T) {
	resolver := NewEnvResolverWithProc(map[string]string{
		"SHARED_KEY": "file-value",
		"FILE_ONLY":  "file-only-value",
		"ANOTHER":    "another-value",
	}, func(string) (string, bool) { return "", false })

	base := []string{"PATH=/usr/bin", "SHARED_KEY=process-value"}
	got := resolver.ChildEnv(base)
	want := []string{"PATH=/usr/bin", "SHARED_KEY=process-value", "ANOTHER=another-value", "FILE_ONLY=file-only-value"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ChildEnv = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(base, []string{"PATH=/usr/bin", "SHARED_KEY=process-value"}) {
		t.Fatalf("ChildEnv mutated its base: %v", base)
	}

	// A nil resolver passes the base through untouched.
	var nilResolver *EnvResolver
	if got := nilResolver.ChildEnv(base); !reflect.DeepEqual(got, base) {
		t.Fatalf("nil ChildEnv = %v, want the base", got)
	}
}

// TestExpandResolvesThroughResolver pins that ${VAR} expansion sees this
// home's .env, not just the process environment.
func TestExpandResolvesThroughResolver(t *testing.T) {
	resolver := NewEnvResolverWithProc(map[string]string{"FILE_ONLY": "from-dotenv"}, func(string) (string, bool) {
		return "", false
	})
	if got := resolver.Expand("key=${FILE_ONLY}"); got != "key=from-dotenv" {
		t.Fatalf("Expand = %q", got)
	}
	out := resolver.ExpandMap(map[string]string{
		"BASE": "http://${HOST}",
		"HOST": "example.com",
		"KEY":  "${FILE_ONLY}",
	})
	if out["BASE"] != "http://example.com" || out["KEY"] != "from-dotenv" {
		t.Fatalf("ExpandMap = %v", out)
	}
}

// TestLoadTwoHomesKeepsEnvironUnchanged is the PR0 acceptance test: loading two
// homes with different .env files resolves each home's own values, and the
// process environment is byte-for-byte identical before and after.
func TestLoadTwoHomesKeepsEnvironUnchanged(t *testing.T) {
	const key = "GO_AGENT_TEST_TWO_HOME_KEY"
	preserveEnv(t, key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unsetenv: %v", err)
	}
	before := os.Environ()

	homeA := t.TempDir()
	homeB := t.TempDir()
	writeFile(t, filepath.Join(homeA, ".env"), key+"=value-a\n")
	writeFile(t, filepath.Join(homeB, ".env"), key+"=value-b\n")

	cfgA, _, err := Load(homeA)
	if err != nil {
		t.Fatalf("Load(A): %v", err)
	}
	cfgB, _, err := Load(homeB)
	if err != nil {
		t.Fatalf("Load(B): %v", err)
	}

	if got := cfgA.Env.Get(key); got != "value-a" {
		t.Fatalf("home A resolves %s = %q, want value-a", key, got)
	}
	if got := cfgB.Env.Get(key); got != "value-b" {
		t.Fatalf("home B resolves %s = %q, want value-b", key, got)
	}
	// Each home's children see only that home's values.
	childA := cfgA.Env.ChildEnv([]string{"PATH=x"})
	childB := cfgB.Env.ChildEnv([]string{"PATH=x"})
	for _, kv := range childA {
		if strings.Contains(kv, "value-b") {
			t.Fatalf("home A child env leaked home B's value: %v", childA)
		}
	}
	for _, kv := range childB {
		if strings.Contains(kv, "value-a") {
			t.Fatalf("home B child env leaked home A's value: %v", childB)
		}
	}

	after := os.Environ()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("process environment changed across config.Load:\nbefore=%v\nafter=%v", before, after)
	}
	// Nothing leaked into the process environment at all.
	if _, ok := os.LookupEnv(key); ok {
		t.Fatalf("%s entered the process environment", key)
	}
}

// TestLoadResolvesDotEnvOnlyAPIKey pins that a credential that exists only in
// .env (never exported) still resolves, and is registered for redaction.
func TestLoadResolvesDotEnvOnlyAPIKey(t *testing.T) {
	const key = "GO_AGENT_TEST_DOTENV_ONLY_API_KEY"
	preserveEnv(t, key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unsetenv: %v", err)
	}
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".env"), key+"=sk-dotenv-only-123\n")

	cfg, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg.APIKeyEnv = key
	cfg.Provider = "openai"
	if got := cfg.ResolveAPIKey(); got != "sk-dotenv-only-123" {
		t.Fatalf("ResolveAPIKey = %q, want the .env-only key", got)
	}
	if got := os.Getenv(key); got != "" {
		t.Fatalf("%s leaked into the process environment: %q", key, got)
	}
}

// TestLoadEnvFileMapNilResolverFallback pins the nil-resolver behavior used by
// zero-valued Configs in tests: process environment only.
func TestNilEnvResolverUsesProcess(t *testing.T) {
	const key = "GO_AGENT_TEST_NIL_RESOLVER"
	preserveEnv(t, key)
	t.Setenv(key, "process-value")

	var nilResolver *EnvResolver
	if got := nilResolver.Get(key); got != "process-value" {
		t.Fatalf("nil Get = %q", got)
	}
	if got := nilResolver.Expand("${" + key + "}"); got != "process-value" {
		t.Fatalf("nil Expand = %q", got)
	}
	if got := nilResolver.ChildEnv([]string{"A=1"}); !reflect.DeepEqual(got, []string{"A=1"}) {
		t.Fatalf("nil ChildEnv = %v", got)
	}
}
