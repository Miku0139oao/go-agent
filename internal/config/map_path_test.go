package config

import (
	"reflect"
	"strings"
	"testing"
)

// TestSplitDotPathForms pins the accepted path shapes: plain dotted segments,
// bracketed keys, and the empty/malformed inputs that must be refused.
func TestSplitDotPathForms(t *testing.T) {
	ok := []struct {
		path string
		want []string
	}{
		{"compress_threshold", []string{"compress_threshold"}},
		{"mcp_servers.fs.lazy", []string{"mcp_servers", "fs", "lazy"}},
		{"  mcp_servers . fs . lazy  ", []string{"mcp_servers", "fs", "lazy"}},
		{`context_window_overrides["deepseek-v4.1-flash"]`,
			[]string{"context_window_overrides", "deepseek-v4.1-flash"}},
		{`context_window_overrides['deepseek-v4.1-flash']`,
			[]string{"context_window_overrides", "deepseek-v4.1-flash"}},
		{`context_window_overrides[deepseek-v4.1-flash]`,
			[]string{"context_window_overrides", "deepseek-v4.1-flash"}},
		{`mcp_servers[fs].lazy`, []string{"mcp_servers", "fs", "lazy"}},
		{`mcp_servers.fs.env[MY.KEY]`, []string{"mcp_servers", "fs", "env", "MY.KEY"}},
	}
	for _, tc := range ok {
		if got := splitDotPath(tc.path); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("splitDotPath(%q) = %#v, want %#v", tc.path, got, tc.want)
		}
	}

	for _, bad := range []string{
		"",
		"   ",
		"a..b",
		".a",
		"a.",
		`a["b"`,      // unclosed bracket
		`a["b"]c`,    // junk after the closing bracket
		"a[]",        // empty key
		`a[""]`,      // empty quoted key
		`[only_key]`, // a lone key still names one segment, but no field
	} {
		got := splitDotPath(bad)
		if bad == "[only_key]" {
			if !reflect.DeepEqual(got, []string{"only_key"}) {
				t.Errorf("splitDotPath(%q) = %#v, want [\"only_key\"]", bad, got)
			}
			continue
		}
		if got != nil {
			t.Errorf("splitDotPath(%q) = %#v, want nil", bad, got)
		}
	}
}

// TestConfigFieldDottedMapKey covers the bug this change fixes: a map whose
// keys contain dots could not be addressed at all, because the dotted path was
// split into one segment per dot.
func TestConfigFieldDottedMapKey(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ContextWindowOverrides = map[string]int{"deepseek-v4.1-flash": 1000000}

	got, err := GetField(cfg, "context_window_overrides.deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("GetField dotted key: %v", err)
	}
	if got != "1000000" {
		t.Fatalf("GetField dotted key = %q, want 1000000", got)
	}

	// The bracketed form is the explicit spelling of the same path.
	got, err = GetField(cfg, `context_window_overrides["deepseek-v4.1-flash"]`)
	if err != nil {
		t.Fatalf("GetField bracketed key: %v", err)
	}
	if got != "1000000" {
		t.Fatalf("GetField bracketed key = %q, want 1000000", got)
	}

	// Writing through the same path must land on the existing entry rather
	// than invent a nested one.
	if err := SetField(cfg, "context_window_overrides.deepseek-v4.1-flash", "2000000"); err != nil {
		t.Fatalf("SetField dotted key: %v", err)
	}
	if cfg.ContextWindowOverrides["deepseek-v4.1-flash"] != 2000000 {
		t.Fatalf("dotted write did not update the entry: %#v", cfg.ContextWindowOverrides)
	}
	if len(cfg.ContextWindowOverrides) != 1 {
		t.Fatalf("dotted write created extra entries: %#v", cfg.ContextWindowOverrides)
	}

	// A new dotted key is created whole, not split.
	if err := SetField(cfg, "context_window_overrides.minimax-m2.fast", "1234"); err != nil {
		t.Fatalf("SetField new dotted key: %v", err)
	}
	if cfg.ContextWindowOverrides["minimax-m2.fast"] != 1234 {
		t.Fatalf("new dotted key not created whole: %#v", cfg.ContextWindowOverrides)
	}
}

// TestConfigFieldStructMapKeys covers both readings of a map-of-structs path:
// an existing key that contains a dot is matched as one key, and a plain key
// still descends into its fields.
func TestConfigFieldStructMapKeys(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MCPServers["my.server"] = MCPServerConfig{Command: "run"}

	got, err := GetField(cfg, `mcp_servers["my.server"].command`)
	if err != nil {
		t.Fatalf("GetField bracketed struct key: %v", err)
	}
	if got != "run" {
		t.Fatalf("GetField bracketed struct key = %q, want run", got)
	}

	// Unbracketed, the longest existing key wins, so the same path resolves.
	got, err = GetField(cfg, "mcp_servers.my.server.command")
	if err != nil {
		t.Fatalf("GetField dotted struct key: %v", err)
	}
	if got != "run" {
		t.Fatalf("GetField dotted struct key = %q, want run", got)
	}

	// A new plain entry is created by its first segment.
	if err := SetField(cfg, "mcp_servers.fs.lazy", "true"); err != nil {
		t.Fatalf("SetField struct map field: %v", err)
	}
	if !cfg.MCPServers["fs"].Lazy {
		t.Fatalf("mcp_servers.fs.lazy did not stick: %#v", cfg.MCPServers["fs"])
	}

	// ...and a new dotted key through the bracket form.
	if err := SetField(cfg, `mcp_servers["other.server"].lazy`, "true"); err != nil {
		t.Fatalf("SetField bracketed new key: %v", err)
	}
	if !cfg.MCPServers["other.server"].Lazy {
		t.Fatalf("bracketed new key not created: %#v", cfg.MCPServers)
	}

	// An unknown field under an existing key still fails closed.
	if err := SetField(cfg, "mcp_servers.fs.nonesuch", "x"); err == nil {
		t.Fatal("SetField accepted an unknown nested field")
	} else if !strings.Contains(err.Error(), "nonesuch") {
		t.Fatalf("error should name the bad field, got: %v", err)
	}
}

// TestConfigFieldMissingDottedKey pins the diagnostic: a miss names the whole
// key, not a truncated prefix.
func TestConfigFieldMissingDottedKey(t *testing.T) {
	cfg := DefaultConfig()
	_, err := GetField(cfg, "context_window_overrides.deepseek-v4.1-flash")
	if err == nil {
		t.Fatal("GetField on an empty override map should fail")
	}
	if !strings.Contains(err.Error(), `"deepseek-v4.1-flash"`) {
		t.Fatalf("error should name the full key %q, got: %v", "deepseek-v4.1-flash", err)
	}
}

// TestConfigFieldScalarMapLeafRejected keeps the guard against assigning into a
// structured value through an unaddressed field.
func TestConfigFieldScalarMapLeafRejected(t *testing.T) {
	cfg := DefaultConfig()
	if err := SetField(cfg, "mcp_servers.fs", "x"); err == nil {
		t.Fatal("SetField assigned a structured map value from a scalar")
	}
	// A map of scalars still assigns at the leaf.
	if err := SetField(cfg, "context_window_overrides.gpt-4o.2024-11-20", "128000"); err != nil {
		t.Fatalf("SetField scalar map leaf: %v", err)
	}
	if cfg.ContextWindowOverrides["gpt-4o.2024-11-20"] != 128000 {
		t.Fatalf("scalar map leaf not assigned: %#v", cfg.ContextWindowOverrides)
	}
}
