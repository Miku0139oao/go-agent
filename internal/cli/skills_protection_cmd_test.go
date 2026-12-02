package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// writeCLISkill creates a minimal installed skill under the primary root.
func writeCLISkill(t *testing.T, skillsDir, name string) string {
	t.Helper()
	dir := filepath.Join(skillsDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: " + name + "\ndescription: cli test skill\n---\n\nbody\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// ageCLISkill records an agent-created skill and moves its created_at into the
// past (relative to the real clock the CLI uses).
func ageCLISkill(t *testing.T, stateDB, name string, age time.Duration) {
	t.Helper()
	st, err := store.Open(stateDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	if err := st.RecordSkillCreated(ctx, name, store.SkillOriginAgent); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	created := time.Now().UTC().Add(-age).Format("2006-01-02 15:04:05.000000")
	if _, err := st.DB().Exec(
		`UPDATE skill_meta SET created_at = ?, last_used_at = NULL WHERE name = ?`, created, name); err != nil {
		t.Fatalf("age skill: %v", err)
	}
}

func TestSkillsPinAndLockFlow(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	paths := config.NewPaths(home)
	writeCLISkill(t, paths.SkillsDir, "demo")

	if out := mustRun(t, home, "", "skills", "pin", "demo"); !strings.Contains(out, "pinned skill demo") {
		t.Fatalf("pin output:\n%s", out)
	}
	if list := mustRun(t, home, "", "skills", "list"); !strings.Contains(list, "demo (primary) (pinned)") {
		t.Fatalf("list after pin:\n%s", list)
	}

	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	usage, err := st.GetSkillUsage(context.Background(), "demo")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	_ = st.Close()
	if !usage.Pinned || usage.Locked {
		t.Fatalf("stored flags after pin: pinned=%v locked=%v", usage.Pinned, usage.Locked)
	}

	if out := mustRun(t, home, "", "skills", "lock", "demo"); !strings.Contains(out, "locked skill demo") {
		t.Fatalf("lock output:\n%s", out)
	}
	if list := mustRun(t, home, "", "skills", "list"); !strings.Contains(list, "demo (primary) (pinned) (locked)") {
		t.Fatalf("list after lock:\n%s", list)
	}
	if out := mustRun(t, home, "", "skills", "unpin", "demo"); !strings.Contains(out, "unpinned skill demo") {
		t.Fatalf("unpin output:\n%s", out)
	}
	if out := mustRun(t, home, "", "skills", "unlock", "demo"); !strings.Contains(out, "unlocked skill demo") {
		t.Fatalf("unlock output:\n%s", out)
	}

	audit := mustRun(t, home, "", "skills", "audit", "--limit", "10")
	for _, want := range []string{"TIMESTAMP", "SKILL", "ACTION", "protection.pin", "protection.lock", "protection.unpin", "protection.unlock", "demo"} {
		if !strings.Contains(audit, want) {
			t.Fatalf("audit output missing %q:\n%s", want, audit)
		}
	}
	// Newest first: the unlock row precedes the pin row.
	if strings.Index(audit, "protection.unlock") > strings.Index(audit, "protection.pin") {
		t.Fatalf("audit not newest first:\n%s", audit)
	}
}

func TestSkillsProtectionUnknownName(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	if _, _, err := runCLI(t, home, "", "skills", "pin", "missing"); err == nil ||
		!strings.Contains(err.Error(), "not installed") {
		t.Fatalf("pin missing err = %v", err)
	}
}

func TestSkillsCurateGoldenOutput(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	paths := config.NewPaths(home)
	writeCLISkill(t, paths.SkillsDir, "aging")
	ageCLISkill(t, paths.StateDB, "aging", 20*24*time.Hour)

	out := mustRun(t, home, "", "skills", "curate")
	if !strings.Contains(out, "marked stale: aging (unused since ") ||
		!strings.Contains(out, "archived after 240h0m0s)") {
		t.Fatalf("curate output:\n%s", out)
	}
	if strings.Contains(out, "nothing to curate") {
		t.Fatalf("curate claimed nothing to do:\n%s", out)
	}
}

func TestSkillsCurateDryRunGoldenOutput(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	paths := config.NewPaths(home)
	skillDir := writeCLISkill(t, paths.SkillsDir, "old")
	ageCLISkill(t, paths.StateDB, "old", 40*24*time.Hour)

	out := mustRun(t, home, "", "skills", "curate", "--dry-run")
	if !strings.Contains(out, "would archive old (agent-created, unused since ") {
		t.Fatalf("dry-run output:\n%s", out)
	}
	if _, err := os.Stat(skillDir); err != nil {
		t.Fatalf("dry run moved the skill: %v", err)
	}
}

func TestSkillsCurateRespectsPin(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	paths := config.NewPaths(home)
	skillDir := writeCLISkill(t, paths.SkillsDir, "kept")
	mustRun(t, home, "", "skills", "pin", "kept")
	ageCLISkill(t, paths.StateDB, "kept", 40*24*time.Hour)

	out := mustRun(t, home, "", "skills", "curate")
	if !strings.Contains(out, "nothing to curate") {
		t.Fatalf("curate touched a pinned skill:\n%s", out)
	}
	if _, err := os.Stat(skillDir); err != nil {
		t.Fatalf("pinned skill was archived: %v", err)
	}
}
