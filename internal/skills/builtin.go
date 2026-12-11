// Built-in skills ship inside the binary and are seeded into the skills
// directory on first use, so every home — including profile homes that never
// ran `skills install` — starts with them. Seeding never overwrites a
// completed skill directory, so user edits survive. Files are written
// atomically (temp file + rename) and an interrupted first seed leaves an
// empty directory, which the next run completes — a half-seeded directory
// cannot wedge itself. Deleting a built-in directory re-seeds it on the next
// run; use `skills.disabled` in the config to switch it off instead.
package skills

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// builtinFS carries the built-in skills inside the binary. The embed pattern
// is the directory itself so every file below it (SKILL.md and future support
// files) ships automatically.
//
//go:embed builtin
var builtinFS embed.FS

// builtinRoot is the directory inside builtinFS holding one subdirectory per
// built-in skill.
const builtinRoot = "builtin"

// SeedBuiltins copies every built-in skill whose directory is missing under
// skillsDir. A directory that already has content is left untouched (the
// user's own skill, an edited built-in, or a completed seed); an empty
// directory can only be an interrupted first seed and is completed. It is
// cheap once everything is seeded (one stat per built-in). Errors are
// returned joined; callers should log them as a warning, never fail startup.
func SeedBuiltins(skillsDir string) error {
	if strings.TrimSpace(skillsDir) == "" {
		return nil
	}
	entries, err := fs.ReadDir(builtinFS, builtinRoot)
	if err != nil {
		return fmt.Errorf("skills: read builtin skills: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		target := filepath.Join(skillsDir, name)
		info, err := os.Stat(target)
		switch {
		case err == nil && !info.IsDir():
			continue // a file owns the name; not ours to touch
		case err == nil:
			if !dirReadyForSeed(target) {
				continue // completed seed or user copy: never overwrite
			}
			// Empty (or only stale temp files, e.g. after a killed seed):
			// an interrupted first seed. Complete it.
			cleanupSeedTemps(target)
		case !os.IsNotExist(err):
			errs = append(errs, fmt.Errorf("skills: stat %q: %w", target, err))
			continue
		}
		if err := copyBuiltinDir(builtinRoot+"/"+name, target); err != nil {
			errs = append(errs, fmt.Errorf("skills: seed %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// dirReadyForSeed reports whether dir can be treated as an interrupted seed:
// it is empty, or it holds only temp files a killed seed left behind. A read
// error is treated as "not ready" so a damaged directory is left for the user
// rather than overwritten.
func dirReadyForSeed(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() || !isSeedTempName(e.Name()) {
			return false
		}
	}
	return true
}

// isSeedTempName matches the temp files seedFileAtomic and the manager's
// writeFileAtomic create inside skill directories.
func isSeedTempName(name string) bool {
	return strings.HasPrefix(name, ".go-agent-seed-") || strings.HasPrefix(name, ".skill-")
}

// cleanupSeedTemps removes the temp files a killed seed left in dir.
func cleanupSeedTemps(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && isSeedTempName(e.Name()) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// copyBuiltinDir writes one embedded skill directory to target. Files land at
// 0o644 and directories at 0o755, matching the installer's layout. Existing
// files are never replaced, and each file is written via a temp file in the
// destination's parent directory and renamed into place, so an interrupted
// write can only leave the destination missing or complete — never a torn
// file. (For SKILL.md the temp file lands in the skills root, keeping the
// skill directory empty, and therefore repairable, if the seed dies early.)
func copyBuiltinDir(src, target string) error {
	return fs.WalkDir(builtinFS, src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, src), "/")
		dest := target
		if rel != "" {
			dest = filepath.Join(target, filepath.FromSlash(rel))
		}
		if d.IsDir() {
			return os.MkdirAll(dest, 0o755)
		}
		if _, err := os.Stat(dest); err == nil {
			return nil // already present
		}
		data, err := builtinFS.ReadFile(p)
		if err != nil {
			return err
		}
		return seedFileAtomic(dest, data)
	})
}

// seedFileAtomic writes data to dest via a temp file in dest's grandparent
// directory and an atomic rename. Writing the temp file outside the skill
// directory itself keeps that directory empty (repairable) when the very
// first file of a seed fails. The file is 0o644 and the temp file is removed
// on any error.
func seedFileAtomic(dest string, data []byte) error {
	tmpDir := filepath.Dir(filepath.Dir(dest))
	tmp, err := os.CreateTemp(tmpDir, ".go-agent-seed-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %q: %w", dest, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %q: %w", dest, err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("chmod %q: %w", dest, err)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return fmt.Errorf("rename into %q: %w", dest, err)
	}
	cleanup = false
	return nil
}
