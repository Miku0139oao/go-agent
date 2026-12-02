package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Skill usage origins.
const (
	// SkillOriginUser marks skills installed by the user (skills install, or
	// skills that predate usage tracking). The curator never touches them.
	SkillOriginUser = "user"
	// SkillOriginAgent marks skills created by the agent's skill_manage tool.
	SkillOriginAgent = "agent"
)

// SkillUsage is the curator metadata for one skill.
type SkillUsage struct {
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	UseCount   int        `json:"use_count"`
	Origin     string     `json:"origin"`
	Stale      bool       `json:"stale"`
	Archived   bool       `json:"archived"`
	// Pinned marks a user-protected skill: the curator never transitions it and
	// the agent cannot delete it.
	Pinned bool `json:"pinned"`
	// Locked marks a user-protected skill the agent cannot modify at all
	// (create/patch/write_file/delete are refused).
	Locked bool `json:"locked"`
}

const skillUsageColumns = `name, created_at, last_used_at,
	COALESCE(use_count, 0), COALESCE(origin, 'user'),
	COALESCE(stale, 0), COALESCE(archived, 0),
	COALESCE(pinned, 0), COALESCE(locked, 0)`

func scanSkillUsage(sc rowScanner) (*SkillUsage, error) {
	var (
		usage      SkillUsage
		lastUsedAt sql.NullTime
	)
	if err := sc.Scan(
		&usage.Name, &usage.CreatedAt, &lastUsedAt,
		&usage.UseCount, &usage.Origin, &usage.Stale, &usage.Archived,
		&usage.Pinned, &usage.Locked,
	); err != nil {
		return nil, err
	}
	usage.LastUsedAt = nullTimePtr(lastUsedAt)
	return &usage, nil
}

// upsertSkillMeta inserts a meta row when missing, or updates origin and clears
// the archived flag for an existing one. created_at is preserved.
func (s *Store) upsertSkillMeta(ctx context.Context, name, origin string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO skill_meta (name, created_at, use_count, origin, stale, archived)
		 VALUES (?, ?, 0, ?, 0, 0)
		 ON CONFLICT(name) DO UPDATE SET origin = excluded.origin,
		     stale = 0, archived = 0`,
		name, formatDBTime(nowUTC()), origin)
	if err != nil {
		return fmt.Errorf("store: record skill %s: %w", name, err)
	}
	return nil
}

// RecordSkillCreated records (or re-records) a skill's origin: user for
// `skills install`, agent for the skill_manage tool.
func (s *Store) RecordSkillCreated(ctx context.Context, name, origin string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("store: skill name is required")
	}
	if origin != SkillOriginAgent {
		origin = SkillOriginUser
	}
	return s.upsertSkillMeta(ctx, name, origin)
}

// RecordSkillUse bumps a skill's usage counters. A skill without a meta row is
// recorded conservatively with origin user, so untracked skills are never
// curated away.
func (s *Store) RecordSkillUse(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("store: skill name is required")
	}
	now := formatDBTime(nowUTC())
	res, err := s.db.ExecContext(ctx,
		`UPDATE skill_meta
		 SET use_count = COALESCE(use_count, 0) + 1, last_used_at = ?
		 WHERE name = ?`, now, name)
	if err != nil {
		return fmt.Errorf("store: record skill use %s: %w", name, err)
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		return nil
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO skill_meta (name, created_at, last_used_at, use_count, origin, stale, archived)
		 VALUES (?, ?, ?, 1, ?, 0, 0)
		 ON CONFLICT(name) DO UPDATE SET
		     use_count = COALESCE(skill_meta.use_count, 0) + 1,
		     last_used_at = excluded.last_used_at`,
		name, now, now, SkillOriginUser)
	if err != nil {
		return fmt.Errorf("store: record skill use %s: %w", name, err)
	}
	return nil
}

// GetSkillUsage loads one skill's metadata. Missing rows return ErrNotFound.
func (s *Store) GetSkillUsage(ctx context.Context, name string) (*SkillUsage, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+skillUsageColumns+` FROM skill_meta WHERE name = ?`, name)
	usage, err := scanSkillUsage(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get skill %s: %w", name, err)
	}
	return usage, nil
}

// ListSkillUsage returns metadata for every tracked skill, ordered by name.
func (s *Store) ListSkillUsage(ctx context.Context) ([]*SkillUsage, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+skillUsageColumns+` FROM skill_meta ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list skill usage: %w", err)
	}
	defer rows.Close()

	usages := make([]*SkillUsage, 0, 16)
	for rows.Next() {
		usage, err := scanSkillUsage(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan skill usage: %w", err)
		}
		usages = append(usages, usage)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list skill usage: %w", err)
	}
	return usages, nil
}

// SetSkillFlags updates the stale/archived markers for one skill. An empty
// name is a no-op error; a missing row returns ErrNotFound.
func (s *Store) SetSkillFlags(ctx context.Context, name string, stale, archived bool) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("store: skill name is required")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE skill_meta SET stale = ?, archived = ? WHERE name = ?`,
		boolToInt(stale), boolToInt(archived), name)
	if err != nil {
		return fmt.Errorf("store: update skill flags %s: %w", name, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetSkillPinned pins or unpins a skill. Pinning clears a stale mark (a user
// pin is an explicit "keep"); unpinning restarts the aging clock at now so a
// skill pinned for a long time is not archived on the first pass after unpin.
// A new row is created with origin user and zero uses, so an untracked pinned
// name can never be curated as agent-created. Pinned/locked survive
// RecordSkillCreated and RecordSkillUse.
func (s *Store) SetSkillPinned(ctx context.Context, name string, pinned bool) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("store: skill name is required")
	}
	now := formatDBTime(nowUTC())
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO skill_meta (name, created_at, use_count, origin, stale, archived, pinned, locked)
		 VALUES (?, ?, 0, ?, 0, 0, ?, 0)
		 ON CONFLICT(name) DO UPDATE SET
		     pinned = excluded.pinned,
		     stale = CASE WHEN excluded.pinned = 1 THEN 0 ELSE skill_meta.stale END,
		     last_used_at = CASE WHEN excluded.pinned = 0 THEN ? ELSE skill_meta.last_used_at END`,
		name, now, SkillOriginUser, boolToInt(pinned), now)
	if err != nil {
		return fmt.Errorf("store: set skill pinned %s: %w", name, err)
	}
	return nil
}

// SetSkillLocked locks or unlocks a skill. A locked skill cannot be modified
// by the agent (create/patch/write_file/delete) and is never curated. Locking
// does not clear a stale mark; use is still recorded so a later unlock starts
// from fresh usage.
func (s *Store) SetSkillLocked(ctx context.Context, name string, locked bool) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("store: skill name is required")
	}
	now := formatDBTime(nowUTC())
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO skill_meta (name, created_at, use_count, origin, stale, archived, pinned, locked)
		 VALUES (?, ?, 0, ?, 0, 0, 0, ?)
		 ON CONFLICT(name) DO UPDATE SET locked = excluded.locked`,
		name, now, SkillOriginUser, boolToInt(locked))
	if err != nil {
		return fmt.Errorf("store: set skill locked %s: %w", name, err)
	}
	return nil
}

// SkillProtection reports the user's pin/lock state for a skill. A skill
// without a meta row is unprotected. Errors are returned, never read as
// "unprotected": callers must fail closed.
func (s *Store) SkillProtection(ctx context.Context, name string) (pinned, locked bool, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, false, fmt.Errorf("store: skill name is required")
	}
	var p, l int
	row := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(pinned, 0), COALESCE(locked, 0) FROM skill_meta WHERE name = ?`, name)
	if err := row.Scan(&p, &l); err != nil {
		if err == sql.ErrNoRows {
			return false, false, nil
		}
		return false, false, fmt.Errorf("store: skill protection %s: %w", name, err)
	}
	return p != 0, l != 0, nil
}

// Skill audit actions. Details never contain credentials: names, dates and
// paths only.
const (
	SkillAuditCuratorRun         = "curator.run"
	SkillAuditCuratorMarkStale   = "curator.mark_stale"
	SkillAuditCuratorArchive     = "curator.archive"
	SkillAuditCuratorArchiveFail = "curator.archive_failed"
	SkillAuditCuratorClearStale  = "curator.clear_stale"
	SkillAuditProtectionPin      = "protection.pin"
	SkillAuditProtectionUnpin    = "protection.unpin"
	SkillAuditProtectionLock     = "protection.lock"
	SkillAuditProtectionUnlock   = "protection.unlock"
)

// SkillAuditEntry is one row of the curator/audit trail.
type SkillAuditEntry struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	Skill  string    `json:"skill,omitempty"`
	Action string    `json:"action"`
	Detail string    `json:"detail,omitempty"`
}

// RecordSkillAudit appends one audit row. Skill is empty for pass-wide entries
// (curator.run).
func (s *Store) RecordSkillAudit(ctx context.Context, skill, action, detail string) error {
	action = strings.TrimSpace(action)
	if action == "" {
		return fmt.Errorf("store: skill audit action is required")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO skill_audit (ts, skill, action, detail) VALUES (?, ?, ?, ?)`,
		formatDBTime(nowUTC()), strings.TrimSpace(skill), action, detail)
	if err != nil {
		return fmt.Errorf("store: record skill audit: %w", err)
	}
	return nil
}

// ListSkillAudit returns audit rows newest first. A non-positive limit means 50
// and is capped at 500.
func (s *Store) ListSkillAudit(ctx context.Context, limit int) ([]*SkillAuditEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, ts, COALESCE(skill, ''), action, COALESCE(detail, '')
		 FROM skill_audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list skill audit: %w", err)
	}
	defer rows.Close()

	entries := make([]*SkillAuditEntry, 0, 16)
	for rows.Next() {
		var entry SkillAuditEntry
		if err := rows.Scan(&entry.ID, &entry.At, &entry.Skill, &entry.Action, &entry.Detail); err != nil {
			return nil, fmt.Errorf("store: scan skill audit: %w", err)
		}
		entries = append(entries, &entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list skill audit: %w", err)
	}
	return entries, nil
}

// DeleteSkillMeta removes a skill's tracking row (used when the skill itself is
// deleted).
func (s *Store) DeleteSkillMeta(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("store: skill name is required")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM skill_meta WHERE name = ?`, name); err != nil {
		return fmt.Errorf("store: delete skill meta %s: %w", name, err)
	}
	return nil
}
