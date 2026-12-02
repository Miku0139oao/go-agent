package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// TestBackgroundReviewerWiresSkillProtection pins that a reviewer built
// through NewBackgroundReviewer refuses to patch a locked skill.
func TestBackgroundReviewerWiresSkillProtection(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "demo")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: demo\ndescription: test\n---\n\nbody\n"
	if err := os.WriteFile(filepath.Join(skillDir, skills.SkillFileName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	loader := skills.NewLoader(dir, nil, nil)
	mgr := skills.NewManager(dir, loader)

	reviewer := NewBackgroundReviewer(BackgroundReviewerConfig{
		Provider:      &mockProvider{},
		SkillsLoader:  loader,
		SkillsManager: mgr,
		SkillProtection: func(context.Context, string) (bool, bool, error) {
			return false, true, nil // locked
		},
	})
	if reviewer == nil {
		t.Fatal("reviewer not constructed")
	}
	tool, ok := reviewer.registry.Get("skill_manage")
	if !ok {
		t.Fatal("reviewer has no skill_manage tool")
	}
	manage, ok := tool.(*tools.SkillManageTool)
	if !ok {
		t.Fatalf("skill_manage type = %T", tool)
	}
	args, err := json.Marshal(map[string]any{
		"action": "patch", "name": "demo", "old_text": "body", "new_text": "changed",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manage.Execute(context.Background(), args); err == nil ||
		!strings.Contains(err.Error(), "locked by the user") {
		t.Fatalf("reviewer patch err = %v", err)
	}
	if !strings.Contains(backgroundReviewPrompt, "Never modify a skill locked by the user") {
		t.Fatal("reviewer prompt lacks the pin/lock rule")
	}
}

// TestBuildStandardRegistryDerivesSkillProtection pins the fail-closed default:
// a registry built with a Store but no explicit SkillProtection still refuses
// to delete a locked skill.
func TestBuildStandardRegistryDerivesSkillProtection(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "locked-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: locked-skill\ndescription: test\n---\n\nbody\n"
	if err := os.WriteFile(filepath.Join(skillDir, skills.SkillFileName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	loader := skills.NewLoader(dir, nil, nil)
	mgr := skills.NewManager(dir, loader)
	if err := st.SetSkillLocked(ctx, "locked-skill", true); err != nil {
		t.Fatalf("SetSkillLocked: %v", err)
	}

	registry := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:       t.TempDir(),
		SkillsLoader:  loader,
		SkillsManager: mgr,
		Store:         st,
	})
	tool, ok := registry.Get("skill_manage")
	if !ok {
		t.Fatal("registry has no skill_manage tool")
	}
	args, err := json.Marshal(map[string]any{"action": "delete", "name": "locked-skill"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Execute(ctx, args); err == nil || !strings.Contains(err.Error(), "locked by the user") {
		t.Fatalf("registry delete err = %v", err)
	}
}
