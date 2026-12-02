package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestSkillProtectionRoundTrip covers pin/lock persistence and the invariant
// that usage recording never clears protection flags or counters.
func TestSkillProtectionRoundTrip(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	if err := st.RecordSkillCreated(ctx, "demo", SkillOriginAgent); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	if err := st.RecordSkillUse(ctx, "demo"); err != nil {
		t.Fatalf("RecordSkillUse: %v", err)
	}
	if err := st.SetSkillFlags(ctx, "demo", true, false); err != nil {
		t.Fatalf("SetSkillFlags: %v", err)
	}

	if err := st.SetSkillPinned(ctx, "demo", true); err != nil {
		t.Fatalf("SetSkillPinned: %v", err)
	}
	usage, err := st.GetSkillUsage(ctx, "demo")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if !usage.Pinned || usage.Locked {
		t.Fatalf("flags after pin: pinned=%v locked=%v", usage.Pinned, usage.Locked)
	}
	if usage.Stale {
		t.Fatal("pinning did not clear the stale mark")
	}
	if usage.Origin != SkillOriginAgent || usage.UseCount != 1 {
		t.Fatalf("pin changed origin/use_count: origin=%q uses=%d", usage.Origin, usage.UseCount)
	}

	if err := st.SetSkillLocked(ctx, "demo", true); err != nil {
		t.Fatalf("SetSkillLocked: %v", err)
	}
	// A re-record (reinstall) must preserve both protection flags.
	if err := st.RecordSkillCreated(ctx, "demo", SkillOriginUser); err != nil {
		t.Fatalf("re-record: %v", err)
	}
	if err := st.RecordSkillUse(ctx, "demo"); err != nil {
		t.Fatalf("RecordSkillUse: %v", err)
	}
	usage, err = st.GetSkillUsage(ctx, "demo")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if !usage.Pinned || !usage.Locked {
		t.Fatalf("re-record cleared protection: pinned=%v locked=%v", usage.Pinned, usage.Locked)
	}
	if usage.UseCount != 2 {
		t.Fatalf("use_count = %d, want 2", usage.UseCount)
	}

	pinned, locked, err := st.SkillProtection(ctx, "demo")
	if err != nil {
		t.Fatalf("SkillProtection: %v", err)
	}
	if !pinned || !locked {
		t.Fatalf("SkillProtection = (%v,%v), want (true,true)", pinned, locked)
	}
	if err := st.SetSkillPinned(ctx, "demo", false); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if err := st.SetSkillLocked(ctx, "demo", false); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	pinned, locked, err = st.SkillProtection(ctx, "demo")
	if err != nil {
		t.Fatalf("SkillProtection after clear: %v", err)
	}
	if pinned || locked {
		t.Fatalf("SkillProtection after clear = (%v,%v)", pinned, locked)
	}

	// ListSkillUsage carries the same flags.
	list, err := st.ListSkillUsage(ctx)
	if err != nil {
		t.Fatalf("ListSkillUsage: %v", err)
	}
	if len(list) != 1 || list[0].Pinned || list[0].Locked {
		t.Fatalf("list = %+v", list)
	}
}

// TestSetSkillPinnedUntrackedCreatesUserRow pins that protecting an untracked
// name creates an origin=user row the curator can never archive as agent-created.
func TestSetSkillPinnedUntrackedCreatesUserRow(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	if err := st.SetSkillPinned(ctx, "fresh", true); err != nil {
		t.Fatalf("SetSkillPinned: %v", err)
	}
	usage, err := st.GetSkillUsage(ctx, "fresh")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if usage.Origin != SkillOriginUser {
		t.Fatalf("origin = %q, want user", usage.Origin)
	}
	if usage.UseCount != 0 || usage.LastUsedAt != nil {
		t.Fatalf("new row shape: uses=%d last_used=%v", usage.UseCount, usage.LastUsedAt)
	}
	if !usage.Pinned {
		t.Fatal("new row is not pinned")
	}
	if usage.CreatedAt.IsZero() {
		t.Fatal("new row has no created_at")
	}
}

// TestSetSkillPinnedUnpinRestartsAging pins the documented unpin behavior: a
// long-pinned skill is not archived immediately after unpin because its aging
// clock restarts at unpin time.
func TestSetSkillPinnedUnpinRestartsAging(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	if err := st.RecordSkillCreated(ctx, "old", SkillOriginAgent); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	old := formatDBTime(time.Now().UTC().Add(-400 * 24 * time.Hour))
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE skill_meta SET created_at = ?, last_used_at = NULL WHERE name = 'old'`, old); err != nil {
		t.Fatalf("age skill: %v", err)
	}

	if err := st.SetSkillPinned(ctx, "old", true); err != nil {
		t.Fatalf("pin: %v", err)
	}
	if err := st.SetSkillPinned(ctx, "old", false); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	usage, err := st.GetSkillUsage(ctx, "old")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if usage.LastUsedAt == nil || time.Since(*usage.LastUsedAt) > time.Minute {
		t.Fatalf("unpin did not restart aging: last_used_at = %v", usage.LastUsedAt)
	}
	if usage.Origin != SkillOriginAgent {
		t.Fatalf("unpin changed origin to %q", usage.Origin)
	}
}

// TestSetSkillLockedKeepsStale pins that locking is not a usage event: the
// stale annotation is left for the user to resolve by unpinning/unlocking.
func TestSetSkillLockedKeepsStale(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	if err := st.RecordSkillCreated(ctx, "demo", SkillOriginAgent); err != nil {
		t.Fatalf("RecordSkillCreated: %v", err)
	}
	if err := st.SetSkillFlags(ctx, "demo", true, false); err != nil {
		t.Fatalf("SetSkillFlags: %v", err)
	}
	if err := st.SetSkillLocked(ctx, "demo", true); err != nil {
		t.Fatalf("SetSkillLocked: %v", err)
	}
	usage, err := st.GetSkillUsage(ctx, "demo")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if !usage.Stale || !usage.Locked {
		t.Fatalf("stale=%v locked=%v, want both true", usage.Stale, usage.Locked)
	}
}

// TestSkillProtectionMissingIsUnprotected pins the fail-open-for-missing-row
// contract: only real lookup errors fail closed.
func TestSkillProtectionMissingIsUnprotected(t *testing.T) {
	st := openTestStore(t)
	pinned, locked, err := st.SkillProtection(context.Background(), "nope")
	if err != nil {
		t.Fatalf("SkillProtection: %v", err)
	}
	if pinned || locked {
		t.Fatalf("missing skill = (%v,%v), want (false,false)", pinned, locked)
	}
}

// TestSkillAudit covers insertion order, the newest-first listing and the limit
// clamp.
func TestSkillAudit(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	if err := st.RecordSkillAudit(ctx, "", SkillAuditCuratorRun, "trigger=manual checked=0"); err != nil {
		t.Fatalf("RecordSkillAudit run: %v", err)
	}
	if err := st.RecordSkillAudit(ctx, "demo", SkillAuditCuratorArchive, "unused -> .archive/demo"); err != nil {
		t.Fatalf("RecordSkillAudit archive: %v", err)
	}
	if err := st.RecordSkillAudit(ctx, "demo", SkillAuditProtectionPin, ""); err != nil {
		t.Fatalf("RecordSkillAudit pin: %v", err)
	}

	entries, err := st.ListSkillAudit(ctx, 2)
	if err != nil {
		t.Fatalf("ListSkillAudit: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Action != SkillAuditProtectionPin || entries[0].Skill != "demo" {
		t.Fatalf("newest = %+v", entries[0])
	}
	if entries[1].Action != SkillAuditCuratorArchive {
		t.Fatalf("second = %+v", entries[1])
	}
	if entries[0].At.IsZero() {
		t.Fatal("audit row has no timestamp")
	}

	entries, err = st.ListSkillAudit(ctx, 0)
	if err != nil {
		t.Fatalf("ListSkillAudit default: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("default limit returned %d entries, want 3", len(entries))
	}

	if err := st.RecordSkillAudit(ctx, "", "", ""); err == nil {
		t.Fatal("empty action accepted")
	}
}

// TestMigrateAddsSkillProtection covers the additive migration: a database
// created before pinned/locked and skill_audit existed upgrades in place.
func TestMigrateAddsSkillProtection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-skills.db")
	db, err := sql.Open(driverName, path+"?"+dsnPragmas)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	db.SetMaxOpenConns(1)
	legacy := []string{
		`CREATE TABLE skill_meta (
			name          TEXT PRIMARY KEY,
			created_at    DATETIME NOT NULL,
			last_used_at  DATETIME,
			use_count     INTEGER DEFAULT 0,
			origin        TEXT DEFAULT 'user',
			stale         INTEGER DEFAULT 0,
			archived      INTEGER DEFAULT 0
		)`,
		`INSERT INTO skill_meta (name, created_at, use_count, origin)
			VALUES ('legacy-skill', '2026-01-01 00:00:00.000000', 3, 'agent')`,
	}
	for _, stmt := range legacy {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("legacy setup: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(legacy): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	usage, err := st.GetSkillUsage(ctx, "legacy-skill")
	if err != nil {
		t.Fatalf("GetSkillUsage legacy: %v", err)
	}
	if usage.Pinned || usage.Locked {
		t.Fatalf("legacy defaults: pinned=%v locked=%v", usage.Pinned, usage.Locked)
	}
	if usage.UseCount != 3 || usage.Origin != SkillOriginAgent {
		t.Fatalf("legacy row changed: %+v", usage)
	}
	if err := st.SetSkillPinned(ctx, "legacy-skill", true); err != nil {
		t.Fatalf("SetSkillPinned after migration: %v", err)
	}
	if err := st.SetSkillLocked(ctx, "legacy-skill", true); err != nil {
		t.Fatalf("SetSkillLocked after migration: %v", err)
	}
	if err := st.RecordSkillAudit(ctx, "legacy-skill", SkillAuditProtectionLock, ""); err != nil {
		t.Fatalf("RecordSkillAudit after migration: %v", err)
	}
	entries, err := st.ListSkillAudit(ctx, 10)
	if err != nil {
		t.Fatalf("ListSkillAudit after migration: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(entries))
	}
}
