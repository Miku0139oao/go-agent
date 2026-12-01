package config

import (
	"os"
	"strings"
	"testing"
)

// writeConfigYAML writes home/config.yaml with the given body.
func writeConfigYAML(t *testing.T, home, body string) {
	t.Helper()
	paths := NewPaths(home)
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestWebEnabledDefaultsOnAndCanBeDisabled(t *testing.T) {
	var zero WebConfig
	if !zero.IsEnabled() {
		t.Fatal("zero WebConfig must default to enabled")
	}
	off := false
	if (WebConfig{Enabled: &off}).IsEnabled() {
		t.Fatal("Enabled=false must disable web tools")
	}

	home := t.TempDir()
	writeConfigYAML(t, home, "web:\n  enabled: false\n")
	cfg, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Web.IsEnabled() {
		t.Fatal("web.enabled: false was ignored")
	}

	home2 := t.TempDir()
	writeConfigYAML(t, home2, "web:\n  enabled: true\n")
	cfg2, _, err := Load(home2)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg2.Web.IsEnabled() {
		t.Fatal("web.enabled: true was ignored")
	}
}

func TestWebEnabledUnknownKeyIsRejected(t *testing.T) {
	home := t.TempDir()
	writeConfigYAML(t, home, "web:\n  enabledd: false\n")
	_, _, err := Load(home)
	if err == nil {
		t.Fatal("misspelled web key was silently ignored")
	}
	if !strings.Contains(err.Error(), "enabledd") && !strings.Contains(err.Error(), "field") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestConfigLenientEscapeHatch(t *testing.T) {
	home := t.TempDir()
	writeConfigYAML(t, home, "web:\n  enabledd: false\n")
	t.Setenv("GO_AGENT_CONFIG_LENIENT", "1")
	if _, _, err := Load(home); err != nil {
		t.Fatalf("lenient mode still rejected an unknown key: %v", err)
	}
}

func TestWebSearchProviderValidatedAndSettable(t *testing.T) {
	for _, tc := range []struct {
		value string
		ok    bool
	}{
		{"", true},
		{"auto", true},
		{"tavily", true},
		{"Brave", true},
		{"duckduckgo", true},
		{"google", false},
	} {
		cfg := DefaultConfig()
		cfg.Web.SearchProvider = tc.value
		err := cfg.Validate()
		if tc.ok && err != nil {
			t.Fatalf("search_provider %q rejected: %v", tc.value, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("search_provider %q accepted", tc.value)
		}
	}

	cfg := DefaultConfig()
	if err := SetField(cfg, "web.search_provider", "Brave"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if cfg.Web.SearchProvider != "brave" {
		t.Fatalf("stored %q, want brave", cfg.Web.SearchProvider)
	}
	if err := SetField(cfg, "web.search_provider", "google"); err == nil {
		t.Fatal("SetField accepted an invalid provider")
	}

	viaGet, err := GetField(cfg, "web.enabled")
	if err != nil {
		t.Fatalf("GetField(web.enabled): %v", err)
	}
	if viaGet != "" && viaGet != "true" {
		t.Fatalf("web.enabled = %q", viaGet)
	}
	off := false
	cfg.Web.Enabled = &off
	if err := SetField(cfg, "web.enabled", "true"); err != nil {
		t.Fatalf("SetField(web.enabled): %v", err)
	}
	if !cfg.Web.IsEnabled() {
		t.Fatal("SetField(web.enabled=true) did not take")
	}
}

func TestSecurityNetworkPolicy(t *testing.T) {
	for _, tc := range []struct {
		value string
		ok    bool
	}{
		{"", true},
		{"allowed", true},
		{"off", true},
		{"OFF", true},
		{"none", false},
	} {
		cfg := DefaultConfig()
		cfg.Security.Network = tc.value
		err := cfg.Validate()
		if tc.ok && err != nil {
			t.Fatalf("security.network %q rejected: %v", tc.value, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("security.network %q accepted", tc.value)
		}
	}
	cfg := DefaultConfig()
	if cfg.Security.NetworkOff() {
		t.Fatal("default must allow the network")
	}
	if err := SetField(cfg, "security.network", "OFF"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if !cfg.Security.NetworkOff() {
		t.Fatal("security.network=off not applied")
	}
	if err := SetField(cfg, "security.network", "none"); err == nil {
		t.Fatal("SetField accepted an invalid value")
	}
}

func TestDefaultYAMLContainsWebSection(t *testing.T) {
	home := t.TempDir()
	writeConfigYAML(t, home, DefaultYAML())
	if _, _, err := Load(home); err != nil {
		t.Fatalf("DefaultYAML does not round-trip under strict decoding: %v", err)
	}
	if !strings.Contains(DefaultYAML(), "search_provider") {
		t.Fatal("DefaultYAML missing web section")
	}
}
