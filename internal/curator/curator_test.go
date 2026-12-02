package curator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
)

var curatorTestNow = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func openCurator(t *testing.T) (*Curator, *store.Store, string) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	dir := t.TempDir()
	loader := skills.NewLoader(dir, nil, nil)
	c := New(Options{
		Store:     st,
		Loader:    loader,
		SkillsDir: dir,
		Now:       func() time.Time { return curatorTestNow },
	})
	t.Cleanup(func() {
		_ = c.Close(context.Background())
		_ = st.Close()
	})
	return c, st, dir
}

func writeSkill(t *testing.T, dir, name string) string {
	t.Helper()
	skillDir := filepath.Join(dir, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("create skill dir: %v", err)
	}
	body := "---\nname: " + name + "\ndescription: test skill\n---\n\nbody\n"
	if err := os.WriteFile(filepath.Join(skillDir, skills.SkillFileName), []byte(body), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	return skillDir
}

// ageSkill moves a skill's created_at (and clears last_used_at) relative to the
// curator's fixed clock.
func ageSkill(t *testing.T, st *store.Store, name string, age time.Duration) {
	t.Helper()
	created := curatorTestNow.Add(-age).Format("2006-01-02 15:04:05.000000")
	if _, err := st.DB().Exec(
		`UPDATE skill_meta SET created_at = ?, last_used_at = NULL WHERE name = ?`, created, name); err != nil {
		t.Fatalf("age skill %s: %v", name, err)
	}
}

func mustRun(t *testing.T, c *Curator, opts RunOptions) Result {
	t.Helper()
	result, err := c.Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return result
}

func TestCuratorArchivesOldAgentSkill(t *testing.T) {
	c, st, dir := openCurator(t)
	ctx := context.Background()
	skillDir := writeSkill(t, dir, "old-skill")
	if err := st.RecordSkillCreated(ctx, "old-skill", store.SkillOriginAgent); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	ageSkill(t, st, "old-skill", 40*24*time.Hour)

	result := mustRun(t, c, RunOptions{Trigger: TriggerManual})
	if result.Checked != 1 || result.Archived != 1 || result.MarkedStale != 0 {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Actions) != 1 || result.Actions[0].Kind != ActionArchive {
		t.Fatalf("actions = %+v", result.Actions)
	}
	if result.Actions[0].Skill != "old-skill" || !strings.Contains(result.Actions[0].Dest, filepath.Join(".archive", "old-skill")) {
		t.Fatalf("archive action = %+v", result.Actions[0])
	}
	if _, err := os.Stat(skillDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("skill dir still active after archive: %v", err)
	}
	archived := filepath.Join(dir, skills.ArchiveDirName, "old-skill")
	if info, err := os.Stat(archived); err != nil || !info.IsDir() {
		t.Fatalf("archived dir missing: %v", err)
	}
	usage, err := st.GetSkillUsage(ctx, "old-skill")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if !usage.Archived || usage.Stale {
		t.Fatalf("flags after archive: archived=%v stale=%v", usage.Archived, usage.Stale)
	}

	entries, err := st.ListSkillAudit(ctx, 10)
	if err != nil {
		t.Fatalf("ListSkillAudit: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("audit rows = %d, want archive + run summary", len(entries))
	}
	if entries[0].Action != store.SkillAuditCuratorRun {
		t.Fatalf("newest audit = %+v", entries[0])
	}
	if entries[1].Action != store.SkillAuditCuratorArchive || entries[1].Skill != "old-skill" {
		t.Fatalf("archive audit = %+v", entries[1])
	}
	if !strings.Contains(entries[0].Detail, "trigger=manual") ||
		!strings.Contains(entries[0].Detail, "archived=1") {
		t.Fatalf("run summary detail = %q", entries[0].Detail)
	}
}

func TestCuratorSkipsPinnedAndLocked(t *testing.T) {
	c, st, dir := openCurator(t)
	ctx := context.Background()
	writeSkill(t, dir, "pinned-skill")
	writeSkill(t, dir, "locked-skill")
	if err := st.SetSkillPinned(ctx, "pinned-skill", true); err != nil {
		t.Fatalf("pin: %v", err)
	}
	if err := st.SetSkillLocked(ctx, "locked-skill", true); err != nil {
		t.Fatalf("lock: %v", err)
	}
	ageSkill(t, st, "pinned-skill", 40*24*time.Hour)
	ageSkill(t, st, "locked-skill", 40*24*time.Hour)

	result := mustRun(t, c, RunOptions{Trigger: TriggerManual})
	if result.SkippedPinned != 1 || result.SkippedLocked != 1 {
		t.Fatalf("skips = pinned %d locked %d", result.SkippedPinned, result.SkippedLocked)
	}
	if result.Archived != 0 || result.MarkedStale != 0 || len(result.Actions) != 0 {
		t.Fatalf("protected skills were mutated: %+v", result)
	}
	for _, name := range []string{"pinned-skill", "locked-skill"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s directory changed: %v", name, err)
		}
		usage, err := st.GetSkillUsage(ctx, name)
		if err != nil {
			t.Fatalf("GetSkillUsage %s: %v", name, err)
		}
		if usage.Archived || usage.Stale {
			t.Fatalf("%s flags changed: %+v", name, usage)
		}
	}
	entries, err := st.ListSkillAudit(ctx, 10)
	if err != nil {
		t.Fatalf("ListSkillAudit: %v", err)
	}
	if len(entries) != 1 || entries[0].Action != store.SkillAuditCuratorRun {
		t.Fatalf("audit rows = %+v", entries)
	}
	if !strings.Contains(entries[0].Detail, "skipped_pinned=1(pinned-skill)") ||
		!strings.Contains(entries[0].Detail, "skipped_locked=1(locked-skill)") {
		t.Fatalf("summary detail = %q", entries[0].Detail)
	}
}

func TestCuratorMarksStaleThenClearsAfterUse(t *testing.T) {
	c, st, dir := openCurator(t)
	ctx := context.Background()
	writeSkill(t, dir, "aging")
	if err := st.RecordSkillCreated(ctx, "aging", store.SkillOriginAgent); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	ageSkill(t, st, "aging", 20*24*time.Hour)

	result := mustRun(t, c, RunOptions{Trigger: TriggerManual})
	if result.MarkedStale != 1 || result.Archived != 0 {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Actions) != 1 || result.Actions[0].Kind != ActionMarkStale {
		t.Fatalf("actions = %+v", result.Actions)
	}
	if got := result.Actions[0].UntilArchive; got != (10 * 24 * time.Hour) {
		t.Fatalf("UntilArchive = %v, want 240h", got)
	}
	usage, err := st.GetSkillUsage(ctx, "aging")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if !usage.Stale || usage.Archived {
		t.Fatalf("flags = %+v", usage)
	}

	// Use the skill: the next pass clears the stale mark.
	if err := st.RecordSkillUse(ctx, "aging"); err != nil {
		t.Fatalf("RecordSkillUse: %v", err)
	}
	result = mustRun(t, c, RunOptions{Trigger: TriggerManual})
	if result.ClearedStale != 1 || result.MarkedStale != 0 {
		t.Fatalf("second result = %+v", result)
	}
	if len(result.Actions) != 1 || result.Actions[0].Kind != ActionClearStale {
		t.Fatalf("second actions = %+v", result.Actions)
	}
	usage, err = st.GetSkillUsage(ctx, "aging")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if usage.Stale {
		t.Fatal("stale flag not cleared")
	}
}

func TestCuratorDryRunMutatesNothing(t *testing.T) {
	c, st, dir := openCurator(t)
	ctx := context.Background()
	skillDir := writeSkill(t, dir, "old-skill")
	if err := st.RecordSkillCreated(ctx, "old-skill", store.SkillOriginAgent); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	ageSkill(t, st, "old-skill", 40*24*time.Hour)

	result := mustRun(t, c, RunOptions{Trigger: TriggerManual, DryRun: true})
	if result.Archived != 1 || len(result.Actions) != 1 || result.Actions[0].Kind != ActionArchive {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(skillDir); err != nil {
		t.Fatalf("dry run moved the skill: %v", err)
	}
	usage, err := st.GetSkillUsage(ctx, "old-skill")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if usage.Archived {
		t.Fatal("dry run set the archived flag")
	}
	entries, err := st.ListSkillAudit(ctx, 10)
	if err != nil {
		t.Fatalf("ListSkillAudit: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("dry run wrote audit rows: %+v", entries)
	}
}

func TestCuratorArchiveFailureRecorded(t *testing.T) {
	c, st, dir := openCurator(t)
	ctx := context.Background()
	skillDir := writeSkill(t, dir, "old-skill")
	if err := st.RecordSkillCreated(ctx, "old-skill", store.SkillOriginAgent); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	ageSkill(t, st, "old-skill", 40*24*time.Hour)
	// Block the rename: the archive target already exists.
	if err := os.MkdirAll(filepath.Join(dir, skills.ArchiveDirName, "old-skill"), 0o755); err != nil {
		t.Fatalf("pre-create archive target: %v", err)
	}

	result := mustRun(t, c, RunOptions{Trigger: TriggerManual})
	if result.ArchiveFailed != 1 || result.Archived != 0 {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Actions) != 1 || result.Actions[0].Kind != ActionArchiveFailed {
		t.Fatalf("actions = %+v", result.Actions)
	}
	if len(result.Errors) == 0 || !strings.Contains(result.Errors[0], "old-skill") {
		t.Fatalf("errors = %v", result.Errors)
	}
	if _, err := os.Stat(skillDir); err != nil {
		t.Fatalf("failed archive changed the skill dir: %v", err)
	}
	usage, err := st.GetSkillUsage(ctx, "old-skill")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if usage.Archived {
		t.Fatal("failed archive set the archived flag")
	}
	entries, err := st.ListSkillAudit(ctx, 10)
	if err != nil {
		t.Fatalf("ListSkillAudit: %v", err)
	}
	var actions []string
	for _, entry := range entries {
		actions = append(actions, entry.Action)
	}
	if len(entries) != 2 || actions[0] != store.SkillAuditCuratorRun || actions[1] != store.SkillAuditCuratorArchiveFail {
		t.Fatalf("audit actions = %v", actions)
	}
}

func TestCuratorCheckedCountsAllPrimarySkills(t *testing.T) {
	c, st, dir := openCurator(t)
	ctx := context.Background()
	writeSkill(t, dir, "untracked")
	writeSkill(t, dir, "tracked")
	if err := st.RecordSkillCreated(ctx, "tracked", store.SkillOriginUser); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	result := mustRun(t, c, RunOptions{Trigger: TriggerStartup})
	if result.Checked != 2 {
		t.Fatalf("Checked = %d, want 2", result.Checked)
	}
	if result.Archived != 0 || result.MarkedStale != 0 {
		t.Fatalf("user/untracked skills were curated: %+v", result)
	}
	entries, err := st.ListSkillAudit(ctx, 1)
	if err != nil {
		t.Fatalf("ListSkillAudit: %v", err)
	}
	if len(entries) != 1 || !strings.Contains(entries[0].Detail, "trigger=startup") {
		t.Fatalf("summary detail missing trigger: %+v", entries)
	}
}
