package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeCuratorSkill(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	content := "---\nname: " + name + "\ndescription: test skill\n---\n\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, SkillFileName), []byte(content), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
}

func TestEvaluateUsage(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	old := now.Add(-15 * 24 * time.Hour)
	older := now.Add(-31 * 24 * time.Hour)
	recent := now.Add(-2 * 24 * time.Hour)

	cases := []struct {
		name       string
		created    time.Time
		lastUsed   *time.Time
		origin     string
		wantStale  bool
		wantArchiv bool
	}{
		{"agent fresh", now.Add(-time.Hour), nil, "agent", false, false},
		{"agent stale", old, nil, "agent", true, false},
		{"agent archive", older, nil, "agent", true, true},
		{"agent used recently", older, &recent, "agent", false, false},
		{"user never", older, nil, "user", false, false},
		{"empty origin never", older, nil, "", false, false},
	}
	for _, tc := range cases {
		stale, archive := EvaluateUsage(now, tc.created, tc.lastUsed, tc.origin)
		if stale != tc.wantStale || archive != tc.wantArchiv {
			t.Errorf("%s: stale=%v archive=%v, want %v/%v", tc.name, stale, archive, tc.wantStale, tc.wantArchiv)
		}
	}
}

func TestArchiveAndRestoreSkill(t *testing.T) {
	primary := t.TempDir()
	skillDir := filepath.Join(primary, "devops", "deploy-helper")
	writeCuratorSkill(t, skillDir, "deploy-helper", "archive me")

	dest, err := ArchiveSkill(primary, skillDir)
	if err != nil {
		t.Fatalf("ArchiveSkill: %v", err)
	}
	wantDest := filepath.Join(primary, ArchiveDirName, "devops", "deploy-helper")
	if dest != wantDest {
		t.Fatalf("archive dest = %q, want %q", dest, wantDest)
	}
	if _, err := os.Stat(skillDir); !os.IsNotExist(err) {
		t.Fatalf("skill dir still exists after archive: %v", err)
	}

	// The loader must not list archived skills.
	loader := NewLoader(primary, nil, nil)
	list, err := loader.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("loader listed archived skills: %+v", list)
	}

	if _, err := FindArchivedSkill(primary, "deploy-helper"); err != nil {
		t.Fatalf("FindArchivedSkill: %v", err)
	}

	restored, err := RestoreSkill(primary, "deploy-helper")
	if err != nil {
		t.Fatalf("RestoreSkill: %v", err)
	}
	if restored != skillDir {
		t.Fatalf("restored to %q, want %q", restored, skillDir)
	}
	list, err = loader.List()
	if err != nil || len(list) != 1 || list[0].Name != "deploy-helper" {
		t.Fatalf("loader after restore: %+v (err %v)", list, err)
	}

	// Restoring again fails (nothing archived) and restoring over an existing
	// skill is refused.
	if _, err := RestoreSkill(primary, "deploy-helper"); err == nil {
		t.Fatal("RestoreSkill succeeded with an empty archive")
	}
	if _, err := ArchiveSkill(primary, skillDir); err != nil {
		t.Fatalf("second archive: %v", err)
	}
	writeCuratorSkill(t, skillDir, "deploy-helper", "new skill with the same name")
	if _, err := RestoreSkill(primary, "deploy-helper"); err == nil {
		t.Fatal("RestoreSkill overwrote an existing skill")
	}
}

func TestStagingManagerStagesWrites(t *testing.T) {
	primary := t.TempDir()
	loader := NewLoader(primary, nil, nil)
	base := NewManager(primary, loader)
	writeCuratorSkill(t, filepath.Join(primary, "existing"), "existing", "original body")

	stagingDir := PendingDir(primary)
	staging := base.WithStaging(stagingDir)
	if !staging.Staging() || base.Staging() {
		t.Fatalf("staging flags wrong: staging=%v base=%v", staging.Staging(), base.Staging())
	}

	meta, warnings, err := staging.Create("brand-new", "devops", "a new skill", "do things", []string{"ops"})
	if err != nil {
		t.Fatalf("staging Create: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if meta.Name != "brand-new" {
		t.Fatalf("meta = %+v", meta)
	}
	if _, err := os.Stat(filepath.Join(primary, "devops", "brand-new")); !os.IsNotExist(err) {
		t.Fatalf("staging Create wrote to disk: %v", err)
	}

	if _, err := staging.Patch("existing", "original body", "patched body"); err != nil {
		t.Fatalf("staging Patch: %v", err)
	}
	if _, err := staging.WriteSupportFile("existing", "references/notes.md", "notes"); err != nil {
		t.Fatalf("staging WriteSupportFile: %v", err)
	}
	if err := staging.Delete("existing"); err != nil {
		t.Fatalf("staging Delete: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(primary, "existing", SkillFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "original body") {
		t.Fatalf("staging Patch changed the file: %q", raw)
	}

	ops, err := ListPendingOps(stagingDir)
	if err != nil {
		t.Fatalf("ListPendingOps: %v", err)
	}
	if len(ops) != 4 {
		t.Fatalf("pending ops = %d, want 4", len(ops))
	}
	if ops[0].Action != PendingCreate || !strings.Contains(ops[0].Diff(), "brand-new") {
		t.Fatalf("create op = %+v", ops[0])
	}

	// Applying through the staging manager is refused.
	if err := ApplyPendingOp(staging, stagingDir, ops[0]); err == nil {
		t.Fatal("ApplyPendingOp accepted a staging manager")
	}

	// Apply every op through the real manager.
	for _, op := range ops {
		if err := ApplyPendingOp(base, stagingDir, op); err != nil {
			t.Fatalf("ApplyPendingOp %s: %v", op.Action, err)
		}
	}
	list, err := loader.List()
	if err != nil {
		t.Fatalf("List after apply: %v", err)
	}
	if len(list) != 1 || list[0].Name != "brand-new" {
		t.Fatalf("skills after apply = %+v", list)
	}
	body, err := os.ReadFile(filepath.Join(primary, "devops", "brand-new", SkillFileName))
	if err != nil {
		t.Fatalf("created skill file: %v", err)
	}
	if !strings.Contains(string(body), "do things") {
		t.Fatalf("created skill body = %q", body)
	}
	if ops, _ := ListPendingOps(stagingDir); len(ops) != 0 {
		t.Fatalf("pending ops survived apply: %d", len(ops))
	}
}

func TestManagerCreateAndDeleteHooks(t *testing.T) {
	primary := t.TempDir()
	mgr := NewManager(primary, NewLoader(primary, nil, nil))
	var created, deleted []string
	mgr.OnCreate = func(name string) { created = append(created, name) }
	mgr.OnDelete = func(name string) { deleted = append(deleted, name) }

	if _, _, err := mgr.Create("hooked", "", "d", "body", nil); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(created) != 1 || created[0] != "hooked" {
		t.Fatalf("created hooks = %v", created)
	}
	if err := mgr.Delete("hooked"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != "hooked" {
		t.Fatalf("deleted hooks = %v", deleted)
	}

	// Staged writes must not fire the hooks.
	staging := mgr.WithStaging(PendingDir(primary))
	if _, _, err := staging.Create("staged", "", "d", "body", nil); err != nil {
		t.Fatalf("staging Create: %v", err)
	}
	if len(created) != 1 {
		t.Fatalf("staging fired OnCreate: %v", created)
	}
}
