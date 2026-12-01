package tools

import (
	"context"
	"strings"
	"testing"
)

// TestSkillManageUnattendedRestrictions pins the background-reviewer rules:
// no skill deletion or installation, and patch/write_file of an existing file
// require that skill_view loaded it during the same pass.
func TestSkillManageUnattendedRestrictions(t *testing.T) {
	ctx := context.Background()
	loader, mgr := newTestSkills(t)
	view := NewSkillViewTool(loader)
	manage := NewSkillManageTool(mgr)
	tracker := NewSkillReadTracker()
	view.SetReadTracker(tracker)
	manage.SetUnattended(tracker)

	// Creating a skill is still allowed in unattended mode.
	if _, err := manage.Execute(ctx, mustJSON(t, map[string]any{
		"action": "create", "name": "release-notes", "description": "d", "content": "# Steps\n\nRun the tests.\n",
	})); err != nil {
		t.Fatalf("unattended create: %v", err)
	}

	// Delete and install are refused.
	if _, err := manage.Execute(ctx, mustJSON(t, map[string]any{"action": "delete", "name": "release-notes"})); err == nil || !strings.Contains(err.Error(), "may not delete") {
		t.Fatalf("unattended delete error = %v, want refusal", err)
	}
	if _, err := manage.Execute(ctx, mustJSON(t, map[string]any{"action": "install", "source": "acme/skills"})); err == nil || !strings.Contains(err.Error(), "may not install") {
		t.Fatalf("unattended install error = %v, want refusal", err)
	}

	// Patching without loading SKILL.md is refused.
	patchArgs := mustJSON(t, map[string]any{
		"action": "patch", "name": "release-notes", "old_text": "Run the tests.", "new_text": "Run all tests.",
	})
	if _, err := manage.Execute(ctx, patchArgs); err == nil || !strings.Contains(err.Error(), "must load the current SKILL.md") {
		t.Fatalf("patch without read error = %v, want read-before-write refusal", err)
	}

	// A read from a previous pass does not carry over.
	if _, err := view.Execute(ctx, mustJSON(t, map[string]any{"name": "release-notes"})); err != nil {
		t.Fatalf("skill_view: %v", err)
	}
	tracker.Reset()
	if _, err := manage.Execute(ctx, patchArgs); err == nil || !strings.Contains(err.Error(), "must load") {
		t.Fatalf("patch after reset error = %v, want refusal", err)
	}

	// Reading SKILL.md in this pass allows the patch.
	if _, err := view.Execute(ctx, mustJSON(t, map[string]any{"name": "release-notes"})); err != nil {
		t.Fatalf("skill_view: %v", err)
	}
	if _, err := manage.Execute(ctx, patchArgs); err != nil {
		t.Fatalf("patch after read: %v", err)
	}

	// A brand-new support file can be created without a prior read...
	if _, err := manage.Execute(ctx, mustJSON(t, map[string]any{
		"action": "write_file", "name": "release-notes", "file_path": "references/checklist.md", "content": "- verify\n",
	})); err != nil {
		t.Fatalf("new support file write: %v", err)
	}
	// ...but overwriting it requires loading that exact file.
	overwrite := mustJSON(t, map[string]any{
		"action": "write_file", "name": "release-notes", "file_path": "references/checklist.md", "content": "- verify twice\n",
	})
	if _, err := manage.Execute(ctx, overwrite); err == nil || !strings.Contains(err.Error(), "must load the current file") {
		t.Fatalf("overwrite without read error = %v, want refusal", err)
	}
	// Reading SKILL.md alone does not authorize the support file.
	if _, err := view.Execute(ctx, mustJSON(t, map[string]any{
		"name": "release-notes", "file": "references/checklist.md",
	})); err != nil {
		t.Fatalf("skill_view file: %v", err)
	}
	if _, err := manage.Execute(ctx, overwrite); err != nil {
		t.Fatalf("overwrite after support-file read: %v", err)
	}

	// The unrestricted tool (no tracker) still deletes.
	if _, err := manage.Execute(ctx, mustJSON(t, map[string]any{"action": "delete", "name": "release-notes"})); err == nil || !strings.Contains(err.Error(), "may not delete") {
		t.Fatalf("unattended manage unexpectedly allowed delete: %v", err)
	}
	free := NewSkillManageTool(mgr)
	if _, err := free.Execute(ctx, mustJSON(t, map[string]any{"action": "delete", "name": "release-notes"})); err != nil {
		t.Fatalf("normal delete refused: %v", err)
	}
}
