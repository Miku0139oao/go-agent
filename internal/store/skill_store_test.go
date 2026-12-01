package store

import (
	"context"
	"errors"
	"testing"
)

func TestSkillUsageLifecycle(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Creation records the origin; use bumps counters.
	if err := st.RecordSkillCreated(ctx, "deploy-helper", SkillOriginAgent); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := st.RecordSkillUse(ctx, "deploy-helper"); err != nil {
			t.Fatalf("RecordSkillUse: %v", err)
		}
	}
	usage, err := st.GetSkillUsage(ctx, "deploy-helper")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if usage.Origin != SkillOriginAgent || usage.UseCount != 2 || usage.LastUsedAt == nil {
		t.Fatalf("usage = %+v", usage)
	}
	if usage.CreatedAt.IsZero() {
		t.Fatal("created_at is zero")
	}

	// Use of an untracked skill records it conservatively as user origin.
	if err := st.RecordSkillUse(ctx, "legacy-skill"); err != nil {
		t.Fatalf("RecordSkillUse untracked: %v", err)
	}
	legacy, err := st.GetSkillUsage(ctx, "legacy-skill")
	if err != nil {
		t.Fatalf("GetSkillUsage legacy: %v", err)
	}
	if legacy.Origin != SkillOriginUser || legacy.UseCount != 1 {
		t.Fatalf("legacy = %+v", legacy)
	}

	// Install over an existing agent row flips the origin to user.
	if err := st.RecordSkillCreated(ctx, "deploy-helper", SkillOriginUser); err != nil {
		t.Fatalf("RecordSkillCreated user: %v", err)
	}
	usage, _ = st.GetSkillUsage(ctx, "deploy-helper")
	if usage.Origin != SkillOriginUser {
		t.Fatalf("origin after reinstall = %q", usage.Origin)
	}
	if usage.UseCount != 2 {
		t.Fatalf("reinstall reset use_count: %+v", usage)
	}

	// Flags round-trip.
	if err := st.SetSkillFlags(ctx, "deploy-helper", true, false); err != nil {
		t.Fatalf("SetSkillFlags: %v", err)
	}
	usage, _ = st.GetSkillUsage(ctx, "deploy-helper")
	if !usage.Stale || usage.Archived {
		t.Fatalf("flags = %+v", usage)
	}
	if err := st.SetSkillFlags(ctx, "deploy-helper", false, true); err != nil {
		t.Fatalf("SetSkillFlags archive: %v", err)
	}
	usage, _ = st.GetSkillUsage(ctx, "deploy-helper")
	if usage.Stale || !usage.Archived {
		t.Fatalf("flags after archive = %+v", usage)
	}

	// List covers both rows in name order.
	list, err := st.ListSkillUsage(ctx)
	if err != nil {
		t.Fatalf("ListSkillUsage: %v", err)
	}
	if len(list) != 2 || list[0].Name != "deploy-helper" || list[1].Name != "legacy-skill" {
		t.Fatalf("list = %+v", list)
	}

	// Delete removes the row.
	if err := st.DeleteSkillMeta(ctx, "deploy-helper"); err != nil {
		t.Fatalf("DeleteSkillMeta: %v", err)
	}
	if _, err := st.GetSkillUsage(ctx, "deploy-helper"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSkillUsage after delete err = %v, want ErrNotFound", err)
	}

	// Missing-room errors.
	if err := st.SetSkillFlags(ctx, "ghost", true, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetSkillFlags ghost err = %v", err)
	}
	if err := st.RecordSkillCreated(ctx, "  ", SkillOriginAgent); err == nil {
		t.Fatal("RecordSkillCreated with empty name succeeded")
	}
}
