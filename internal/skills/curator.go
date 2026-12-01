package skills

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Curator policy: agent-created skills unused for StaleAfter are marked stale
// in the usage metadata; unused for ArchiveAfter they are moved out of the
// active tree into <primary>/.archive (restorable with `skills restore`).
const (
	StaleAfter   = 14 * 24 * time.Hour
	ArchiveAfter = 30 * 24 * time.Hour
	// ArchiveDirName is the directory (inside the primary skills root) that
	// holds archived skills; the loader never scans it.
	ArchiveDirName = ".archive"
)

// EvaluateUsage decides the curator action for one skill. Only skills with
// origin "agent" are curated; user-installed and untracked skills are never
// touched.
func EvaluateUsage(now, created time.Time, lastUsed *time.Time, origin string) (stale, archive bool) {
	if strings.TrimSpace(origin) != "agent" {
		return false, false
	}
	ref := created
	if lastUsed != nil && !lastUsed.IsZero() {
		ref = *lastUsed
	}
	age := now.Sub(ref)
	return age >= StaleAfter, age >= ArchiveAfter
}

// ArchiveDir returns the archive root for a primary skills directory.
func ArchiveDir(primaryDir string) string { return filepath.Join(primaryDir, ArchiveDirName) }

// PendingDir returns the staging directory for reviewer skill writes when
// skills.write_approval is enabled.
func PendingDir(primaryDir string) string { return filepath.Join(primaryDir, PendingDirName) }

// PendingDirName is the staging directory name inside the primary skills root.
const PendingDirName = ".pending"

// ArchiveSkill moves a skill directory into <primary>/.archive, preserving its
// relative path (e.g. devops/docker -> .archive/devops/docker).
func ArchiveSkill(primaryDir, skillDir string) (string, error) {
	primaryAbs, err := filepath.Abs(primaryDir)
	if err != nil {
		return "", fmt.Errorf("skills: resolve %q: %w", primaryDir, err)
	}
	if sameDir(skillDir, primaryAbs) || !isWithin(primaryAbs, skillDir) {
		return "", fmt.Errorf("%w: refusing to archive %q", ErrOutsideRoot, skillDir)
	}
	rel, err := filepath.Rel(primaryAbs, skillDir)
	if err != nil {
		return "", fmt.Errorf("skills: relative path for %q: %w", skillDir, err)
	}
	dest := filepath.Join(ArchiveDir(primaryAbs), rel)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", fmt.Errorf("skills: create archive dir: %w", err)
	}
	if _, err := os.Stat(dest); err == nil {
		return "", fmt.Errorf("%w: archive target %q already exists", ErrSkillExists, dest)
	}
	if err := os.Rename(skillDir, dest); err != nil {
		return "", fmt.Errorf("skills: archive %q: %w", skillDir, err)
	}
	return dest, nil
}

// FindArchivedSkill locates an archived skill directory by name.
func FindArchivedSkill(primaryDir, name string) (string, error) {
	if err := ValidateSkillName(name); err != nil {
		return "", err
	}
	root := ArchiveDir(primaryDir)
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("skills: resolve %q: %w", root, err)
	}
	if _, statErr := os.Stat(rootAbs); statErr != nil {
		if os.IsNotExist(statErr) {
			return "", fmt.Errorf("%w: %q", ErrArchiveNotFound, name)
		}
		return "", fmt.Errorf("skills: stat %q: %w", rootAbs, statErr)
	}

	var matches []string
	var walk func(dir string, depth int) error
	walk = func(dir string, depth int) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("skills: read %q: %w", dir, err)
		}
		if depth > 0 {
			for _, entry := range entries {
				if entry.IsDir() || entry.Name() != SkillFileName {
					continue
				}
				skillName, err := skillNameAt(dir)
				if err != nil {
					return err
				}
				if skillName == name {
					matches = append(matches, dir)
				}
				return nil
			}
		}
		if depth >= maxScanDepth {
			return nil
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if err := walk(filepath.Join(dir, entry.Name()), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(rootAbs, 0); err != nil {
		return "", err
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %q", ErrArchiveNotFound, name)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("skills: %q matches %d archived directories", name, len(matches))
	}
}

// RestoreSkill moves an archived skill back to its original relative location
// under primaryDir. It refuses to overwrite an existing skill.
func RestoreSkill(primaryDir, name string) (string, error) {
	archivedDir, err := FindArchivedSkill(primaryDir, name)
	if err != nil {
		return "", err
	}
	primaryAbs, err := filepath.Abs(primaryDir)
	if err != nil {
		return "", fmt.Errorf("skills: resolve %q: %w", primaryDir, err)
	}
	archiveAbs, err := filepath.Abs(ArchiveDir(primaryDir))
	if err != nil {
		return "", fmt.Errorf("skills: resolve %q: %w", ArchiveDir(primaryDir), err)
	}
	rel, err := filepath.Rel(archiveAbs, archivedDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: %q", ErrOutsideRoot, archivedDir)
	}
	dest := filepath.Join(primaryAbs, rel)
	if _, statErr := os.Stat(dest); statErr == nil {
		return "", fmt.Errorf("%w: %q already exists; remove it before restoring", ErrSkillExists, name)
	} else if !os.IsNotExist(statErr) {
		return "", fmt.Errorf("skills: stat %q: %w", dest, statErr)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", fmt.Errorf("skills: create %q: %w", filepath.Dir(dest), err)
	}
	if err := os.Rename(archivedDir, dest); err != nil {
		return "", fmt.Errorf("skills: restore %q: %w", name, err)
	}
	// Best-effort cleanup of empty category directories left in the archive.
	pruneEmptyDirs(filepath.Dir(archivedDir), ArchiveDir(primaryDir))
	return dest, nil
}

// pruneEmptyDirs removes empty directories from dir up to (but excluding) stop.
func pruneEmptyDirs(dir, stop string) {
	stopAbs, err := filepath.Abs(stop)
	if err != nil {
		return
	}
	for {
		abs, err := filepath.Abs(dir)
		if err != nil || abs == stopAbs || !strings.HasPrefix(abs, stopAbs) {
			return
		}
		entries, err := os.ReadDir(abs)
		if err != nil || len(entries) > 0 {
			return
		}
		if os.Remove(abs) != nil {
			return
		}
		dir = filepath.Dir(abs)
	}
}

// ErrArchiveNotFound reports a restore/lookup miss in the archive.
var ErrArchiveNotFound = errors.New("skills: no archived skill with that name")
