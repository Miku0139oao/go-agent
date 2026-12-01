package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// runProfileCLI executes the `profile` command tree directly against home.
// The profile command is not yet wired into the root command, so tests build
// it standalone and point GO_AGENT_HOME at the temp home.
func runProfileCLI(t *testing.T, home string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv(config.EnvHome, home)
	t.Setenv(config.EnvProfile, "")
	cmd := newProfileCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(args)
	err = cmd.Execute()
	return out.String(), errBuf.String(), err
}

// mustProfileCLI runs the profile command and fails the test on error.
func mustProfileCLI(t *testing.T, home string, args ...string) string {
	t.Helper()
	out, errOut, err := runProfileCLI(t, home, args...)
	if err != nil {
		t.Fatalf("profile %v failed: %v\nstdout:\n%s\nstderr:\n%s", args, err, out, errOut)
	}
	return out
}

func TestProfileCommandLifecycle(t *testing.T) {
	home := t.TempDir()
	paths := config.NewPaths(home)

	// A base config and .env so new profiles inherit the endpoint and LLM keys.
	baseCfg := config.DefaultConfig()
	baseCfg.Provider = "openai"
	baseCfg.Model = "gpt-4o"
	baseCfg.BaseURL = "https://example.invalid/v1"
	if err := config.Save(paths.ConfigFile, baseCfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.EnvFile,
		[]byte("OPENAI_API_KEY=sk-test\nDISCORD_BOT_TOKEN=bot-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// list: only the default profile, marked active.
	list := mustProfileCLI(t, home, "list")
	if !strings.Contains(list, "NAME") || !strings.Contains(list, "APPROVAL") {
		t.Fatalf("profile list header missing:\n%s", list)
	}
	defaultLine := findLine(list, config.DefaultProfileName)
	if !strings.HasPrefix(strings.TrimSpace(defaultLine), "* default") {
		t.Fatalf("default profile not marked active:\n%s", list)
	}
	if !strings.Contains(defaultLine, "gpt-4o") || !strings.Contains(defaultLine, home) {
		t.Fatalf("default profile row = %q", defaultLine)
	}

	// current: default profile resolved to the base home.
	current := mustProfileCLI(t, home, "current")
	if !strings.Contains(current, "profile: default") || !strings.Contains(current, "home:") ||
		!strings.Contains(current, home) {
		t.Fatalf("profile current output:\n%s", current)
	}

	// create guest --copy-env.
	create := mustProfileCLI(t, home, "create", "guest", "--copy-env")
	guestHome := filepath.Join(home, config.ProfilesDirName, "guest")
	for _, want := range []string{
		`created profile "guest"`,
		guestHome,
		"--profile guest",
		"profile use guest",
	} {
		if !strings.Contains(create, want) {
			t.Fatalf("profile create output missing %q:\n%s", want, create)
		}
	}

	// The guest profile is hardened and only LLM keys were copied.
	data, err := os.ReadFile(filepath.Join(guestHome, "config.yaml"))
	if err != nil {
		t.Fatalf("read guest config: %v", err)
	}
	var guestCfg config.Config
	if err := yaml.Unmarshal(data, &guestCfg); err != nil {
		t.Fatalf("parse guest config: %v", err)
	}
	if guestCfg.ApprovalMode != config.ApprovalDenyDangerous {
		t.Fatalf("guest approval_mode = %q, want %q", guestCfg.ApprovalMode, config.ApprovalDenyDangerous)
	}
	if guestCfg.Provider != "openai" || guestCfg.Model != "gpt-4o" {
		t.Fatalf("guest did not inherit the LLM endpoint: %+v", guestCfg)
	}
	envData, err := os.ReadFile(filepath.Join(guestHome, ".env"))
	if err != nil {
		t.Fatalf("read guest .env: %v", err)
	}
	if !strings.Contains(string(envData), "OPENAI_API_KEY=sk-test") {
		t.Fatalf("guest .env missing the LLM key:\n%s", envData)
	}
	if strings.Contains(string(envData), "DISCORD_BOT_TOKEN") || strings.Contains(string(envData), "bot-secret") {
		t.Fatalf("guest .env leaked the Discord bot token:\n%s", envData)
	}
	soul, err := os.ReadFile(filepath.Join(guestHome, "SOUL.md"))
	if err != nil || !strings.Contains(string(soul), "guest profile") {
		t.Fatalf("guest SOUL.md missing: %q err=%v", soul, err)
	}

	// list shows guest but default is still active.
	list = mustProfileCLI(t, home, "list")
	guestLine := findLine(list, "guest")
	if !strings.HasPrefix(strings.TrimSpace(guestLine), "guest") {
		t.Fatalf("guest row not listed:\n%s", list)
	}
	if !strings.HasPrefix(strings.TrimSpace(findLine(list, config.DefaultProfileName)), "* default") {
		t.Fatalf("default should still be active:\n%s", list)
	}

	// use guest makes it the active profile.
	use := mustProfileCLI(t, home, "use", "guest")
	if !strings.Contains(use, "active profile: guest") {
		t.Fatalf("profile use output:\n%s", use)
	}
	current = mustProfileCLI(t, home, "current")
	if !strings.Contains(current, "profile: guest") || !strings.Contains(current, guestHome) {
		t.Fatalf("profile current after use:\n%s", current)
	}
	list = mustProfileCLI(t, home, "list")
	if !strings.HasPrefix(strings.TrimSpace(findLine(list, "guest")), "* guest") {
		t.Fatalf("guest not marked active:\n%s", list)
	}

	// Deleting the active profile is refused without --force.
	if _, _, err := runProfileCLI(t, home, "delete", "guest"); err == nil {
		t.Fatal("deleting the active profile succeeded without --force")
	}
	if _, err := os.Stat(guestHome); err != nil {
		t.Fatalf("guest profile vanished after a refused delete: %v", err)
	}

	// --force deletes it and resets the active profile to default.
	del := mustProfileCLI(t, home, "delete", "guest", "--force")
	if !strings.Contains(del, `deleted profile "guest"`) || !strings.Contains(del, "active profile reset to default") {
		t.Fatalf("profile delete output:\n%s", del)
	}
	if _, err := os.Stat(guestHome); !os.IsNotExist(err) {
		t.Fatalf("guest profile still exists after delete: %v", err)
	}
	current = mustProfileCLI(t, home, "current")
	if !strings.Contains(current, "profile: default") {
		t.Fatalf("profile current after delete:\n%s", current)
	}

	// default can never be deleted.
	if _, _, err := runProfileCLI(t, home, "delete", config.DefaultProfileName, "--force"); err == nil {
		t.Fatal("deleting the default profile succeeded")
	}

	// Validation surfaces as command errors.
	if _, _, err := runProfileCLI(t, home, "create", config.DefaultProfileName); err == nil {
		t.Fatal("creating the default profile succeeded")
	}
	if _, _, err := runProfileCLI(t, home, "create", "Bad Name"); err == nil {
		t.Fatal("creating a profile with an invalid name succeeded")
	}
	mustProfileCLI(t, home, "create", "work")
	if _, _, err := runProfileCLI(t, home, "create", "work"); err == nil {
		t.Fatal("creating a duplicate profile succeeded")
	}
	if _, _, err := runProfileCLI(t, home, "use", "nope"); err == nil {
		t.Fatal("using a nonexistent profile succeeded")
	}

	// Switching back to default clears the marker.
	if out := mustProfileCLI(t, home, "use", "work"); !strings.Contains(out, "active profile: work") {
		t.Fatalf("profile use work output:\n%s", out)
	}
	if out := mustProfileCLI(t, home, "use", config.DefaultProfileName); !strings.Contains(out, "active profile: default") {
		t.Fatalf("profile use default output:\n%s", out)
	}
	if out := mustProfileCLI(t, home, "current"); !strings.Contains(out, "profile: default") {
		t.Fatalf("profile current after reset:\n%s", out)
	}
}
