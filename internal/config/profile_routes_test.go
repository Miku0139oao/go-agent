package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// decodeGateway decodes one gateway config block.
func decodeGateway(t *testing.T, yamlText string) GatewayConfig {
	t.Helper()
	var cfg struct {
		Gateway GatewayConfig `yaml:"gateway"`
	}
	if err := yaml.Unmarshal([]byte(yamlText), &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return cfg.Gateway
}

// TestProfileRouteYAMLDecode pins §2.2: string and integer discriminators are
// accepted, exotic scalars and bad values are recorded as parse errors without
// failing the decode, and enabled defaults to true.
func TestProfileRouteYAMLDecode(t *testing.T) {
	gw := decodeGateway(t, `
gateway:
  profile_routes:
    - name: str-route
      platform: whatsapp
      profile: guest
      chat_id: "886912345678@s.whatsapp.net"
    - name: int-route
      platform: discord
      profile: guest2
      user_id: 42
    - name: float-route
      platform: discord
      profile: guest
      chat_id: 1.5
    - name: seq-route
      platform: discord
      profile: guest
      chat_id: [1, 2]
    - name: null-route
      platform: discord
      profile: guest
      chat_id:
    - name: disabled-route
      platform: discord
      profile: guest
      chat_id: "99"
      enabled: false
`)
	routes := gw.ProfileRoutes
	if len(routes) != 6 {
		t.Fatalf("routes = %d", len(routes))
	}
	if routes[0].ChatID != "886912345678@s.whatsapp.net" {
		t.Fatalf("string chat_id = %q", routes[0].ChatID)
	}
	if routes[1].UserID != "42" {
		t.Fatalf("integer user_id = %q", routes[1].UserID)
	}
	if errs := routes[2].ParseErrors(); len(errs) == 0 || !strings.Contains(errs[0], "float") {
		t.Fatalf("float parse errors = %v", errs)
	}
	if errs := routes[3].ParseErrors(); len(errs) == 0 || !strings.Contains(errs[0], "sequence") {
		t.Fatalf("sequence parse errors = %v", errs)
	}
	if routes[4].ChatID != "" {
		t.Fatalf("null chat_id = %q", routes[4].ChatID)
	}
	if routes[0].IsEnabled() != true {
		t.Fatal("unset enabled must mean enabled")
	}
	if routes[5].IsEnabled() {
		t.Fatal("enabled false must disable the route")
	}

	// Control characters and over-long values are recorded, never fatal.
	gw = decodeGateway(t, "gateway:\n  profile_routes:\n    - {name: ctl, platform: discord, profile: guest, chat_id: \"12\\u0007\"}\n")
	if errs := gw.ProfileRoutes[0].ParseErrors(); len(errs) == 0 {
		t.Fatal("control character was accepted")
	}
	long := strings.Repeat("1", 129)
	gw = decodeGateway(t, "gateway:\n  profile_routes:\n    - {name: long, platform: discord, profile: guest, chat_id: \""+long+"\"}\n")
	if errs := gw.ProfileRoutes[0].ParseErrors(); len(errs) == 0 {
		t.Fatal("over-long value was accepted")
	}
}

// TestValidateProfileRoutes pins §2.3's fatal rules.
func TestValidateProfileRoutes(t *testing.T) {
	valid := []ProfileRoute{
		{Name: "owner", Platform: "whatsapp", Profile: "default", ChatID: "886912345678@s.whatsapp.net"},
		{Name: "guest-chat", Platform: "discord", Profile: "guest", ChatID: "858610110002888724"},
	}
	if err := ValidateProfileRoutes(t.TempDir(), valid); err != nil {
		t.Fatalf("valid table rejected: %v", err)
	}

	disabledDup := append(append([]ProfileRoute(nil), valid...), ProfileRoute{
		Name: "dup-disabled", Platform: "discord", Profile: "guest", ChatID: "858610110002888724",
		Enabled: boolPtr(false),
	})
	if err := ValidateProfileRoutes(t.TempDir(), disabledDup); err != nil {
		t.Fatalf("disabled duplicate should not collide: %v", err)
	}

	cases := []struct {
		name   string
		routes []ProfileRoute
		want   string
	}{
		{"missing name", []ProfileRoute{{Platform: "discord", Profile: "guest", ChatID: "1"}}, "name is required"},
		{"bad name", []ProfileRoute{{Name: "Bad Name", Platform: "discord", Profile: "guest", ChatID: "1"}}, "invalid name"},
		{"duplicate name", []ProfileRoute{
			{Name: "dup", Platform: "discord", Profile: "guest", ChatID: "1"},
			{Name: "dup", Platform: "discord", Profile: "guest", ChatID: "2"},
		}, "used more than once"},
		{"bad platform", []ProfileRoute{{Name: "x", Platform: "telegram", Profile: "guest", ChatID: "1"}}, "unsupported platform"},
		{"missing platform", []ProfileRoute{{Name: "x", Profile: "guest", ChatID: "1"}}, "platform is required"},
		{"bad profile", []ProfileRoute{{Name: "x", Platform: "discord", Profile: "Bad Name", ChatID: "1"}}, "invalid profile name"},
		{"both ids", []ProfileRoute{{Name: "x", Platform: "discord", Profile: "guest", ChatID: "1", UserID: "2"}}, "exactly one"},
		{"no ids", []ProfileRoute{{Name: "x", Platform: "discord", Profile: "guest"}}, "exactly one"},
		{"duplicate enabled", []ProfileRoute{
			{Name: "a", Platform: "whatsapp", Profile: "guest", ChatID: "1@s.whatsapp.net"},
			{Name: "b", Platform: "whatsapp", Profile: "guest2", ChatID: "1@s.whatsapp.net"},
		}, "duplicates an enabled route"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateProfileRoutes(t.TempDir(), tc.routes)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}

	// Route count is bounded.
	tooMany := make([]ProfileRoute, MaxProfileRoutes+1)
	for i := range tooMany {
		tooMany[i] = ProfileRoute{Name: "r" + strings.Repeat("a", i%3) + string(rune('a'+i%26)), Platform: "discord",
			Profile: "guest", ChatID: "x", Enabled: boolPtr(false)}
	}
	if err := ValidateProfileRoutes(t.TempDir(), tooMany); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("over-limit table err = %v", err)
	}
}

// TestProfileRouteHomesMissing pins the non-fatal per-route check: a missing
// profile home is reported but does not fail validation.
func TestProfileRouteHomesMissing(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, ProfilesDirName, "guest"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	routes := []ProfileRoute{
		{Name: "ok", Platform: "discord", Profile: "guest", ChatID: "1"},
		{Name: "ghost", Platform: "discord", Profile: "ghost", ChatID: "2"},
		{Name: "owner", Platform: "discord", Profile: DefaultProfileName, ChatID: "3"},
		{Name: "off", Platform: "discord", Profile: "ghost2", ChatID: "4", Enabled: boolPtr(false)},
	}
	missing := ProfileRouteHomesMissing(base, routes)
	if len(missing) != 1 || !strings.Contains(missing[0], "ghost") || !strings.Contains(missing[0], "fail closed") {
		t.Fatalf("missing = %v", missing)
	}
}

// TestScaleToZeroDefaults pins §2.4: the absent idle timeout means 15 minutes,
// an explicit 0 means never unload, and the resident cap defaults to 4.
func TestScaleToZeroDefaults(t *testing.T) {
	gw := decodeGateway(t, "gateway:\n  scale_to_zero:\n    max_resident_profiles: 8\n")
	if got := gw.ScaleToZero.EffectiveIdleTimeout(); got != 15*time.Minute {
		t.Fatalf("default idle timeout = %v", got)
	}
	if got := gw.ScaleToZero.EffectiveMaxResident(); got != 8 {
		t.Fatalf("resident cap = %d", got)
	}

	gw = decodeGateway(t, "gateway:\n  scale_to_zero:\n    idle_timeout_minutes: 0\n")
	if got := gw.ScaleToZero.EffectiveIdleTimeout(); got != 0 {
		t.Fatalf("explicit zero idle timeout = %v, want never", got)
	}

	gw = decodeGateway(t, "gateway:\n  scale_to_zero:\n    idle_timeout_minutes: 30\n")
	if got := gw.ScaleToZero.EffectiveIdleTimeout(); got != 30*time.Minute {
		t.Fatalf("idle timeout = %v", got)
	}

	gw = decodeGateway(t, "gateway: {}\n")
	if got := gw.ScaleToZero.EffectiveMaxResident(); got != DefaultMaxResidentProfiles {
		t.Fatalf("default resident cap = %d", got)
	}
}

// TestValidateProfileRouting pins the policy and bounds checks.
func TestValidateProfileRouting(t *testing.T) {
	if err := ValidateProfileRouting(GatewayConfig{}); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
	if err := ValidateProfileRouting(GatewayConfig{ProfileRouting: ProfileRoutingConfig{OnUnmatched: "primary"}}); err != nil {
		t.Fatalf("primary rejected: %v", err)
	}
	if err := ValidateProfileRouting(GatewayConfig{ProfileRouting: ProfileRoutingConfig{OnUnmatched: "drop"}}); err == nil {
		t.Fatal("unknown on_unmatched accepted")
	}
	if err := ValidateProfileRouting(GatewayConfig{ScaleToZero: ScaleToZeroConfig{IdleTimeoutMinutes: -1}}); err == nil {
		t.Fatal("negative idle timeout accepted")
	}
	if err := ValidateProfileRouting(GatewayConfig{ScaleToZero: ScaleToZeroConfig{MaxResidentProfiles: MaxResidentProfiles + 1}}); err == nil {
		t.Fatal("over-limit resident cap accepted")
	}
}

// TestProfileRoutingDefaults pins on_unmatched's deny default and the
// multiplex kill switch semantics.
func TestProfileRoutingDefaults(t *testing.T) {
	if got := (ProfileRoutingConfig{}).EffectiveOnUnmatched(); got != OnUnmatchedDeny {
		t.Fatalf("default on_unmatched = %q", got)
	}
	if got := (ProfileRoutingConfig{OnUnmatched: " PRIMARY "}).EffectiveOnUnmatched(); got != OnUnmatchedPrimary {
		t.Fatalf("normalized on_unmatched = %q", got)
	}
	gw := decodeGateway(t, "gateway: {}\n")
	if !gw.MultiplexProfilesEnabled() {
		t.Fatal("unset multiplex_profiles must mean enabled")
	}
	off := decodeGateway(t, "gateway:\n  multiplex_profiles: false\n")
	if off.MultiplexProfilesEnabled() {
		t.Fatal("explicit false must disable multiplexing")
	}
}
