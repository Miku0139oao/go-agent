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
}

const skillUsageColumns = `name, created_at, last_used_at,
	COALESCE(use_count, 0), COALESCE(origin, 'user'),
	COALESCE(stale, 0), COALESCE(archived, 0)`

func scanSkillUsage(sc rowScanner) (*SkillUsage, error) {
	var (
		usage      SkillUsage
		lastUsedAt sql.NullTime
	)
	if err := sc.Scan(
		&usage.Name, &usage.CreatedAt, &lastUsedAt,
		&usage.UseCount, &usage.Origin, &usage.Stale, &usage.Archived,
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
