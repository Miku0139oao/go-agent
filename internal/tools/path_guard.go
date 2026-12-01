package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ResolveWithinWorkspace resolves target against base (the workspace root,
// defaulting to the process working directory when empty) and verifies that
// the resulting real path stays inside it. Both sides are resolved through
// EvalSymlinks, so a symlink pointing outside the workspace is rejected.
//
// It returns the resolved absolute path and its workspace-relative form. The
// target must exist. Errors name only the file's basename, never the resolved
// absolute path.
func ResolveWithinWorkspace(base, target string) (resolved, rel string, err error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", "", errors.New("path is empty")
	}
	if base == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", "", fmt.Errorf("resolve working directory: %w", err)
		}
		base = wd
	}
	baseAbs, err := filepath.Abs(base)
	if err != nil {
		return "", "", fmt.Errorf("resolve working directory: %w", err)
	}
	baseReal, err := filepath.EvalSymlinks(baseAbs)
	if err != nil {
		return "", "", fmt.Errorf("resolve working directory: %w", err)
	}

	candidate := target
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(baseReal, candidate)
	}
	resolved, err = filepath.EvalSymlinks(candidate)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", fmt.Errorf("%s: no such file", filepath.Base(target))
		}
		return "", "", fmt.Errorf("%s: %w", filepath.Base(target), err)
	}

	rel, err = filepath.Rel(baseReal, resolved)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%s is outside the working directory", filepath.Base(target))
	}
	return resolved, rel, nil
}
