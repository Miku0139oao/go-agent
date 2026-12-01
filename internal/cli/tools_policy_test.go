package cli

import (
	"reflect"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// containsName reports whether names contains want.
func containsName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

// TestSessionToolPolicyWebhookDefaults pins the untrusted-input default: a
// webhook session gets exactly the read-only lookup preset.
func TestSessionToolPolicyWebhookDefaults(t *testing.T) {
	cfg := config.DefaultConfig()
	allowed, allowDangerous := sessionToolPolicy(cfg, "webhook:github", nil, false)
	if !reflect.DeepEqual(allowed, []string{"web_search", "web_extract", "vision_analyze", "session_search"}) {
		t.Fatalf("webhook default allow-list = %v", allowed)
	}
	if allowDangerous {
		t.Fatal("webhook sessions must not enable allow_dangerous by default")
	}
	for _, forbidden := range []string{"terminal", "write_file", "patch_file", "cronjob_manage", "memory"} {
		if containsName(allowed, forbidden) {
			t.Fatalf("webhook default exposes state-changing tool %q", forbidden)
		}
	}

	// A nil config still gets the safe default rather than no restriction.
	allowed, _ = sessionToolPolicy(nil, "webhook:github", nil, false)
	if !containsName(allowed, "web_search") || containsName(allowed, "terminal") {
		t.Fatalf("webhook default without config = %v", allowed)
	}

	// An explicit operator list wins over the preset.
	custom := []string{"web_search", "read_file"}
	allowed, _ = sessionToolPolicy(cfg, "webhook:github", custom, false)
	if !reflect.DeepEqual(allowed, custom) {
		t.Fatalf("explicit webhook allow-list overridden: %v", allowed)
	}
}

// TestSessionToolPolicyCronDefaults pins the cron default: the standard set
// minus cronjob_manage, so a scheduled run cannot chain new jobs unless the
// operator opts in.
func TestSessionToolPolicyCronDefaults(t *testing.T) {
	cfg := config.DefaultConfig()
	allowed, allowDangerous := sessionToolPolicy(cfg, "cron", nil, false)
	if containsName(allowed, "cronjob_manage") {
		t.Fatalf("cron default still exposes cronjob_manage: %v", allowed)
	}
	if !containsName(allowed, "terminal") || !containsName(allowed, "read_file") {
		t.Fatalf("cron default lost standard tools: %v", allowed)
	}
	if allowDangerous {
		t.Fatal("cron sessions must not expose allow_dangerous by default")
	}

	cfg.Cron.AgentScheduling = true
	cfg.Cron.AllowDangerousFromAgent = true
	allowed, allowDangerous = sessionToolPolicy(cfg, "cron", nil, false)
	if !containsName(allowed, "cronjob_manage") {
		t.Fatalf("cron.allow_agent_scheduling did not restore cronjob_manage: %v", allowed)
	}
	if !allowDangerous {
		t.Fatal("cron.allow_dangerous_from_agent did not propagate to the tool schema")
	}

	// An explicit per-session list suppresses the source defaults entirely.
	allowed, allowDangerous = sessionToolPolicy(cfg, "cron", []string{"read_file"}, true)
	if !reflect.DeepEqual(allowed, []string{"read_file"}) || !allowDangerous {
		t.Fatalf("explicit cron policy = %v, %v", allowed, allowDangerous)
	}
}

// TestSessionToolPolicyChatSourcesUnrestricted pins that ordinary chat
// sessions (cli, gateway) stay unrestricted by default; only the global
// tools.enabled/disabled switches may narrow them, and that merge happens
// later in resolvedAllowedTools.
func TestSessionToolPolicyChatSourcesUnrestricted(t *testing.T) {
	cfg := config.DefaultConfig()
	for _, source := range []string{"cli", "gateway:whatsapp", "acp"} {
		allowed, allowDangerous := sessionToolPolicy(cfg, source, nil, false)
		if allowed != nil {
			t.Fatalf("%s: policy = %v, want nil (unrestricted)", source, allowed)
		}
		if allowDangerous {
			t.Fatalf("%s: allow_dangerous unexpectedly on", source)
		}
	}
}

// TestResolvedAllowedToolsMergesGlobalSwitches covers the merge between the
// global config switches and a per-session list.
func TestResolvedAllowedToolsMergesGlobalSwitches(t *testing.T) {
	cfg := config.DefaultConfig()

	if got := resolvedAllowedTools(cfg, nil); got != nil {
		t.Fatalf("unrestricted session resolved to %v, want nil", got)
	}

	cfg.Tools.Enabled = []string{"read_file", "write_file", "web_search"}
	if got := resolvedAllowedTools(cfg, nil); !reflect.DeepEqual(got, []string{"read_file", "web_search", "write_file"}) {
		t.Fatalf("tools.enabled only = %v", got)
	}

	// A session list intersects with tools.enabled.
	got := resolvedAllowedTools(cfg, []string{"read_file", "terminal"})
	if !reflect.DeepEqual(got, []string{"read_file"}) {
		t.Fatalf("session ∩ enabled = %v", got)
	}

	// disabled subtracts from either source, and may empty the set.
	cfg.Tools.Disabled = []string{"read_file"}
	if got := resolvedAllowedTools(cfg, nil); reflect.DeepEqual(got, []string{"read_file", "web_search", "write_file"}) {
		t.Fatalf("disabled did not subtract: %v", got)
	}
	got = resolvedAllowedTools(cfg, []string{"read_file"})
	if got == nil || len(got) != 0 {
		t.Fatalf("fully filtered session = %v, want non-nil empty (no tools)", got)
	}

	// An explicit empty per-session list means "no tools", not "unset".
	cfg2 := config.DefaultConfig()
	got = resolvedAllowedTools(cfg2, []string{})
	if got == nil || len(got) != 0 {
		t.Fatalf("empty session list = %v, want non-nil empty", got)
	}
}
