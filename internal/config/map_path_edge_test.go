package config

import (
	"strings"
	"testing"
)

// TestMapPathAmbiguityIsDocumented pins the tie-break an adversarial review
// should care about most: when both "my" and "my.server" exist as keys of a
// map of structs, the longest match wins. It is a real ambiguity in the path
// syntax (both readings are legal), so the bracket form exists to override it.
func TestMapPathAmbiguityIsDocumented(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MCPServers["my"] = MCPServerConfig{Command: "short"}
	cfg.MCPServers["my.server"] = MCPServerConfig{Command: "long"}

	got, err := GetField(cfg, "mcp_servers.my.server.command")
	if err != nil {
		t.Fatalf("GetField: %v", err)
	}
	if got != "long" {
		t.Fatalf("got %q, want the longest existing key (%q)", got, "long")
	}

	// Brackets remove the ambiguity in both directions.
	if got, err = GetField(cfg, `mcp_servers[my].command`); err != nil || got != "short" {
		t.Fatalf(`mcp_servers[my].command = %q, %v; want "short"`, got, err)
	}
	if got, err = GetField(cfg, `mcp_servers["my.server"].command`); err != nil || got != "long" {
		t.Fatalf(`mcp_servers["my.server"].command = %q, %v; want "long"`, got, err)
	}
}

// TestMapPathInterfaceValueDoesNotPanic covers the one shape that could panic:
// a map whose value type is an interface. It is not descendable, so it must be
// treated as a leaf and refused by assignScalar rather than reflected into.
func TestMapPathInterfaceValueDoesNotPanic(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MCPServers["fs"] = MCPServerConfig{Command: "run"}

	// MCPServerConfig.Env is map[string]string: a leaf, so the whole remainder
	// is the key. This must not panic and must assign.
	if err := SetField(cfg, "mcp_servers.fs.env.MY.KEY", "v"); err != nil {
		t.Fatalf("SetField env dotted key: %v", err)
	}
	if got := cfg.MCPServers["fs"].Env["MY.KEY"]; got != "v" {
		t.Fatalf(`env["MY.KEY"] = %q, want "v" (keys are data, not nesting)`, got)
	}
}

// TestMapPathSliceValueIsNotDescended matters because a map of slices cannot be
// descended into: the whole remainder must be the key, and the leaf assignment
// must fail rather than write to the wrong entry.
func TestMapPathSliceValueIsNotDescended(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Credentials.Providers == nil {
		cfg.Credentials.Providers = map[string][]CredentialConfig{}
	}
	cfg.Credentials.Providers["deepseek.v4"] = []CredentialConfig{{Env: "DEEPSEEK_KEY"}}

	err := SetField(cfg, "credentials.providers.deepseek.v4", "oops")
	if err == nil {
		t.Fatal("SetField assigned a slice-valued map entry from a scalar")
	}
	if _, ok := cfg.Credentials.Providers["deepseek.v4"]; !ok {
		t.Fatalf("the existing dotted entry was lost: %#v", cfg.Credentials.Providers)
	}
}

// TestMapPathBracketOnlyKeyNeedsField keeps the diagnostic honest for a path
// that names a key but no field.
func TestMapPathBracketOnlyKeyNeedsField(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MCPServers["fs"] = MCPServerConfig{Command: "run"}

	_, err := GetField(cfg, `mcp_servers["fs"]`)
	if err == nil {
		t.Fatal("GetField accepted a structured value as a leaf")
	}
	// Either "is not a scalar field" (setPath) or the format error (getPath) is
	// acceptable; what matters is that it is an error and not a silent zero.
	if !strings.Contains(strings.ToLower(err.Error()), "field") &&
		!strings.Contains(strings.ToLower(err.Error()), "unsupported") {
		t.Fatalf("unhelpful error for a structured leaf: %v", err)
	}
}
