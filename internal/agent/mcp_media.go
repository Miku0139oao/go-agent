package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PruneMCPMedia removes saved MCP tool-result media (mcp_<hash>.<ext>) older
// than before from mediaDir and reports how many files and bytes were freed.
// The files are content-addressed rather than session-scoped, so the age
// bound alone decides what goes. Only regular files directly under mediaDir
// are removed; a symlinked directory is refused and per-file failures are
// collected while other files are still pruned.
func PruneMCPMedia(mediaDir string, before time.Time) (files int, size int64, err error) {
	mediaDir = strings.TrimSpace(mediaDir)
	if mediaDir == "" || before.IsZero() {
		return 0, 0, nil
	}
	info, statErr := os.Lstat(mediaDir)
	if errors.Is(statErr, os.ErrNotExist) {
		return 0, 0, nil
	}
	if statErr != nil {
		return 0, 0, fmt.Errorf("mcp media: stat %s: %w", mediaDir, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 0, 0, fmt.Errorf("mcp media: refusing symlinked directory %s", mediaDir)
	}
	if !info.IsDir() {
		return 0, 0, fmt.Errorf("mcp media: %s is not a directory", mediaDir)
	}
	entries, err := os.ReadDir(mediaDir)
	if err != nil {
		return 0, 0, fmt.Errorf("mcp media: list %s: %w", mediaDir, err)
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !isMCPMediaName(name) {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			errs = append(errs, infoErr)
			continue
		}
		if !info.Mode().IsRegular() || !info.ModTime().Before(before) {
			continue
		}
		if removeErr := os.Remove(filepath.Join(mediaDir, name)); removeErr != nil {
			errs = append(errs, removeErr)
			continue
		}
		files++
		size += info.Size()
	}
	return files, size, errors.Join(errs...)
}

// isMCPMediaName matches the content-addressed names the MCP media renderer
// writes (mcp_<16 hex>.<ext>) and the temp files it stages (.mcp_media_*).
func isMCPMediaName(name string) bool {
	if strings.HasPrefix(name, ".mcp_media_") {
		return true
	}
	if !strings.HasPrefix(name, "mcp_") {
		return false
	}
	rest := strings.TrimPrefix(name, "mcp_")
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 {
		return false
	}
	for _, r := range rest[:dot] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
