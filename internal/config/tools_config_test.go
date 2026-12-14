package config

import (
	"reflect"
	"strings"
	"testing"
)

// TestToolsetValidationFailsClosed pins that every tool-list config key
// rejects an unknown tool name instead of silently ignoring it.
func TestToolsetValidationFailsClosed(t *testing.T) {
	for _, key := range []string{"enabled", "disabled", "webhook", "cron"} {
		cfg := DefaultConfig()
		switch key {
		case "enabled":
			cfg.Tools.Enabled = []string{"read_file", "read_fiel"}
		case "disabled":
			cfg.Tools.Disabled = []string{"terminal", "termnal"}
		case "webhook":
			cfg.Tools.Webhook = []string{"web_search", "wep_search"}
		case "cron":
			cfg.Tools.Cron = []string{"read_file", "cronjob_manag"}
		}
		err := cfg.Validate()
		if err == nil {
			t.Fatalf("tools.%s accepted an unknown tool name", key)
		}
		if !strings.Contains(err.Error(), "tools."+key) || !strings.Contains(err.Error(), "unknown tool") {
			t.Fatalf("tools.%s error = %v, want a fail-closed unknown-tool error", key, err)
		}
	}

	// Known builtins, MCP meta tools and per-server MCP tool names pass.
	cfg := DefaultConfig()
	cfg.Tools.Enabled = []string{"read_file", "mcp_search", "mcp_github_create_issue"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid tool names rejected: %v", err)
	}
}

// TestKnownToolName pins the matcher itself.
func TestKnownToolName(t *testing.T) {
	for _, name := range []string{"terminal", "read_file", "patch", "cronjob_manage", "vision_analyze", "send_media", "mcp_search", "mcp_anything"} {
		if !KnownToolName(name) {
			t.Fatalf("KnownToolName(%q) = false", name)
		}
	}
	for _, name := range []string{"", "nope", "mcp", "MCP_search", "read-file"} {
		if KnownToolName(name) {
			t.Fatalf("KnownToolName(%q) = true", name)
		}
	}
}

// TestCronToolNamesDefaults pins the cron preset: the standard set minus
// cronjob_manage, restored by cron.allow_agent_scheduling.
func TestCronToolNamesDefaults(t *testing.T) {
	cfg := DefaultConfig()
	names := cfg.CronToolNames()
	if len(names) != len(BuiltinToolNames)-1 {
		t.Fatalf("cron default has %d names, want %d", len(names), len(BuiltinToolNames)-1)
	}
	for _, name := range names {
		if name == "cronjob_manage" {
			t.Fatalf("cron default still contains cronjob_manage: %v", names)
		}
	}

	cfg.Cron.AgentScheduling = true
	names = cfg.CronToolNames()
	if len(names) != len(BuiltinToolNames) {
		t.Fatalf("cron default with agent scheduling has %d names, want %d", len(names), len(BuiltinToolNames))
	}

	// An explicit list wins verbatim.
	cfg.Tools.Cron = []string{"read_file", "web_search"}
	if got := cfg.CronToolNames(); !reflect.DeepEqual(got, []string{"read_file", "web_search"}) {
		t.Fatalf("explicit cron list = %v", got)
	}
	// The returned default must be a fresh slice the caller cannot corrupt.
	cfg = DefaultConfig()
	names = cfg.CronToolNames()
	names[0] = "corrupted"
	if again := cfg.CronToolNames(); again[0] == "corrupted" {
		t.Fatal("CronToolNames returned an aliased slice")
	}
}

// TestWebhookToolNamesDefaults pins the webhook-safe preset and the explicit
// override.
func TestWebhookToolNamesDefaults(t *testing.T) {
	cfg := DefaultConfig()
	got := cfg.WebhookToolNames()
	if !reflect.DeepEqual(got, []string{"web_search", "web_extract", "vision_analyze", "session_search"}) {
		t.Fatalf("webhook default = %v", got)
	}
	cfg.Tools.Webhook = []string{"session_search"}
	if got := cfg.WebhookToolNames(); !reflect.DeepEqual(got, []string{"session_search"}) {
		t.Fatalf("explicit webhook list = %v", got)
	}
}

// TestToolsetListsAreTrimmed pins that whitespace is stripped at load time so
// validation and matching see clean names.
func TestToolsetListsAreTrimmed(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Tools.Enabled = []string{" read_file ", "", "terminal"}
	cfg.Tools.Disabled = []string{"terminal "}
	cfg.Tools.Webhook = []string{" web_search"}
	cfg.Tools.Cron = []string{"read_file\n"}
	cfg.applyDefaults()
	if !reflect.DeepEqual(cfg.Tools.Enabled, []string{"read_file", "terminal"}) {
		t.Fatalf("enabled = %q", cfg.Tools.Enabled)
	}
	if !reflect.DeepEqual(cfg.Tools.Disabled, []string{"terminal"}) {
		t.Fatalf("disabled = %q", cfg.Tools.Disabled)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("trimmed config rejected: %v", err)
	}
}

// TestSetFieldToolsetLists pins config-set handling for the new keys, including
// fail-closed behavior.
func TestSetFieldToolsetLists(t *testing.T) {
	cfg := DefaultConfig()
	if err := SetField(cfg, "tools.enabled", "read_file,write_file"); err != nil {
		t.Fatalf("set tools.enabled: %v", err)
	}
	if !reflect.DeepEqual(cfg.Tools.Enabled, []string{"read_file", "write_file"}) {
		t.Fatalf("tools.enabled = %v", cfg.Tools.Enabled)
	}
	if err := SetField(cfg, "tools.disabled", "terminal"); err != nil {
		t.Fatalf("set tools.disabled: %v", err)
	}
	if err := SetField(cfg, "tools.webhook", "web_search"); err != nil {
		t.Fatalf("set tools.webhook: %v", err)
	}
	if err := SetField(cfg, "tools.cron", "read_file"); err != nil {
		t.Fatalf("set tools.cron: %v", err)
	}
	if err := SetField(cfg, "tools.enabled", "not_a_tool"); err == nil {
		t.Fatal("SetField accepted an unknown tool name")
	}
}

// TestDenyCommandsConfig pins the security.deny_commands surface: trimming,
// validation of blank patterns, and config-set handling.
func TestDenyCommandsConfig(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Security.DenyCommands = []string{" git push* ", "", "npm publish*"}
	cfg.applyDefaults()
	if !reflect.DeepEqual(cfg.Security.DenyCommands, []string{"git push*", "npm publish*"}) {
		t.Fatalf("deny_commands = %q", cfg.Security.DenyCommands)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("trimmed deny_commands rejected: %v", err)
	}

	cfg.Security.DenyCommands = []string{" "}
	cfg.Security.DenyCommands = []string{" "} // bypass applyDefaults on purpose
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate accepted a blank deny_commands pattern")
	}

	cfg2 := DefaultConfig()
	if err := SetField(cfg2, "security.deny_commands", "curl  *"); err != nil {
		t.Fatalf("set deny_commands: %v", err)
	}
	if !reflect.DeepEqual(cfg2.Security.DenyCommands, []string{"curl  *"}) {
		t.Fatalf("set deny_commands = %q", cfg2.Security.DenyCommands)
	}
	if err := SetField(cfg2, "deny_commands", "wget*"); err != nil {
		t.Fatalf("set deny_commands alias: %v", err)
	}
}

// TestProtectedInstructionFileConfig pins security.protected_instruction_files
// (nil/default on) and the extra-pattern list.
func TestProtectedInstructionFileConfig(t *testing.T) {
	cfg := DefaultConfig()
	if !cfg.Security.ProtectInstructionFilesEnabled() {
		t.Fatal("instruction gate must default to enabled")
	}
	off := false
	cfg.Security.ProtectedInstructionFiles = &off
	if cfg.Security.ProtectInstructionFilesEnabled() {
		t.Fatal("explicit false not honored")
	}

	cfg2 := DefaultConfig()
	if err := SetField(cfg2, "security.protected_instruction_files", "false"); err != nil {
		t.Fatalf("set protected_instruction_files: %v", err)
	}
	if cfg2.Security.ProtectInstructionFilesEnabled() {
		t.Fatal("SetField false not honored")
	}
	if err := SetField(cfg2, "security.protected_instruction_extra_patterns", "PLAN-*.md,*.rules"); err != nil {
		t.Fatalf("set extra patterns: %v", err)
	}
	if !reflect.DeepEqual(cfg2.Security.ProtectedInstructionExtraPatterns, []string{"PLAN-*.md", "*.rules"}) {
		t.Fatalf("extra patterns = %q", cfg2.Security.ProtectedInstructionExtraPatterns)
	}
}

// TestToolsAllowList pins the global allow-list derived from
// tools.enabled/tools.disabled: nil when nothing is enabled, otherwise the
// enabled names minus disabled ones, sorted.
func TestToolsAllowList(t *testing.T) {
	var empty ToolsConfig
	if got := empty.AllowList(); got != nil {
		t.Fatalf("empty AllowList = %v, want nil", got)
	}
	cfg := ToolsConfig{
		Enabled:  []string{"terminal", "send_media", "mcp_shop_tos_search", "read_file"},
		Disabled: []string{"read_file"},
	}
	want := []string{"mcp_shop_tos_search", "send_media", "terminal"}
	got := cfg.AllowList()
	if len(got) != len(want) {
		t.Fatalf("AllowList = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("AllowList = %v, want %v", got, want)
		}
	}

	// tools.disabled alone must still remove tools: AllowList stays nil (no
	// enabled restriction), so callers use Allows / DisallowedTools.
	disabledOnly := ToolsConfig{Disabled: []string{"terminal", "patch"}}
	if got := disabledOnly.AllowList(); got != nil {
		t.Fatalf("disabled-only AllowList = %v, want nil", got)
	}
	if disabledOnly.Allows("terminal") || disabledOnly.Allows("patch") {
		t.Fatal("Allows accepted a disabled tool")
	}
	if !disabledOnly.Allows("read_file") || !disabledOnly.Allows("mcp_shop_tos_search") {
		t.Fatal("Allows rejected a non-disabled tool")
	}
	// Enabled restricts to its names minus disabled; disabled wins over enabled.
	both := ToolsConfig{Enabled: []string{"read_file", "terminal"}, Disabled: []string{"terminal"}}
	if !both.Allows("read_file") || both.Allows("terminal") || both.Allows("write_file") {
		t.Fatalf("Allows mismatch for enabled+disabled config")
	}
}
