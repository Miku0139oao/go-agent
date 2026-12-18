package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Tool-output spill thresholds (spec 1.3). Output above either bound is
// written to <home>/tmp and replaced by a head/tail digest with the path.
const (
	spillThresholdBytes = 16 * 1024
	spillThresholdLines = 200
	spillHeadLines      = 40
	spillTailLines      = 60
)

// spillExempt is implemented by tools whose output is already paginated
// losslessly (read_file), so the agent must not fold it into a digest.
type spillExempt interface {
	SkipOutputSpill() bool
}

// needsSpill reports whether text exceeds the size or line bound.
func needsSpill(text string) bool {
	return len(text) > spillThresholdBytes || strings.Count(text, "\n") > spillThresholdLines
}

// spillToolOutput returns text unchanged when it is small. Otherwise it writes
// the full output to <tmp>/tool_<session>_<call>.log and returns the first 40
// and last 60 lines plus the path, so the model can inspect the middle with
// read_file or the terminal instead of losing it to a blind truncation.
func (r *SessionRunner) spillToolOutput(t tools.Tool, call llm.ToolCall, text string) string {
	if !needsSpill(text) {
		return text
	}
	if ex, ok := t.(spillExempt); ok && ex.SkipOutputSpill() {
		return text
	}
	dir := strings.TrimSpace(r.cfg.Paths.TmpDir)
	if dir == "" && strings.TrimSpace(r.cfg.Paths.Home) != "" {
		dir = filepath.Join(r.cfg.Paths.Home, "tmp")
	}
	if dir == "" {
		return clampToolOutput(text)
	}
	path := filepath.Join(dir, spillFileName(r.session.ID, call.ID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return clampToolOutput(text) + fmt.Sprintf("\n[tool output spill failed: %v]", err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return clampToolOutput(text) + fmt.Sprintf("\n[tool output spill failed: %v]", err)
	}
	// Count exactly the way headTailDigest splits, so the reported range
	// matches read_file's 1-based line numbers.
	lineCount := len(strings.Split(text, "\n"))
	digest := headTailDigest(text)
	// Name the omitted range exactly so one targeted read_file call retrieves
	// it; without the range the model has to guess or read around blindly.
	if lineCount > spillHeadLines+spillTailLines {
		start := spillHeadLines + 1
		end := lineCount - spillTailLines
		return digest + fmt.Sprintf(
			"\n[full output: %d bytes, %d lines, saved to %s. Lines %d-%d are omitted; read_file with start_line=%d end_line=%d shows them exactly.]",
			len(text), lineCount, path, start, end, start, end)
	}
	return digest + fmt.Sprintf(
		"\n[full output: %d bytes, %d lines, saved to %s. Use read_file (start_line/end_line) or the terminal to inspect it.]",
		len(text), lineCount, path)
}

// spillFileName builds the temp log name for one tool call.
func spillFileName(sessionID, callID string) string {
	return "tool_" + spillPart(sessionID) + "_" + spillPart(callID) + ".log"
}

// spillPart keeps a path-safe segment of an identifier.
func spillPart(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

// headTailDigest keeps the first spillHeadLines and last spillTailLines lines,
// then clamps the result so one gigantic line cannot flood the transcript.
func headTailDigest(text string) string {
	lines := strings.Split(text, "\n")
	if len(lines) > spillHeadLines+spillTailLines {
		digest := strings.Join(lines[:spillHeadLines], "\n") +
			"\n…[middle omitted]…\n" +
			strings.Join(lines[len(lines)-spillTailLines:], "\n")
		return clampToolOutput(digest)
	}
	return clampToolOutput(text)
}

// clampToolOutput byte-clamps text to the spill threshold, keeping the head
// and tail halves.
func clampToolOutput(text string) string {
	return clampToolOutputTo(text, spillThresholdBytes)
}

// clampToolOutputTo shortens text to at most limit bytes, keeping the head and
// tail on UTF-8 rune boundaries with a middle-omitted marker between them. It
// is the no-file fallback: a byte slice through the middle of a multi-byte
// rune would leave U+FFFD in the transcript and, for a single-line JSON
// payload, cut the structure in half. limit <= 0 keeps text whole.
func clampToolOutputTo(text string, limit int) string {
	if limit <= 0 || len(text) <= limit {
		return text
	}
	const marker = "\n…[middle omitted]…\n"
	if limit <= len(marker)+2 {
		return marker
	}
	half := (limit - len(marker)) / 2
	headEnd := half
	for headEnd > 0 && !utf8.RuneStart(text[headEnd]) {
		headEnd--
	}
	tailStart := len(text) - half
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	if tailStart < headEnd {
		tailStart = headEnd
	}
	return text[:headEnd] + marker + text[tailStart:]
}

// ---------------------------------------------------------------------------
// retention helpers
// ---------------------------------------------------------------------------

// SpillUsage reports how many spilled-output logs and bytes one session owns.
// Only regular files named tool_<session>_*.log directly under tmpDir count,
// and a symlinked tmpDir is refused.
func SpillUsage(tmpDir, sessionID string) (files int, size int64, err error) {
	return walkSpillFiles(tmpDir, sessionID, nil)
}

// RemoveSpilledOutput deletes one session's spilled-output logs and reports
// how many files and bytes were removed. Only regular files are removed, so a
// planted symlink is never followed or counted.
func RemoveSpilledOutput(tmpDir, sessionID string) (files int, size int64, err error) {
	remove := func(path string) error { return os.Remove(path) }
	return walkSpillFiles(tmpDir, sessionID, remove)
}

// PruneSpilledOutput removes spilled-output logs older than before and reports
// how many files and bytes were freed. Per-file failures are collected and
// joined; other files are still pruned.
func PruneSpilledOutput(tmpDir string, before time.Time) (files int, size int64, err error) {
	tmpDir = strings.TrimSpace(tmpDir)
	if tmpDir == "" || before.IsZero() {
		return 0, 0, nil
	}
	if err := checkSpillDir(tmpDir); err != nil {
		return 0, 0, err
	}
	entries, err := os.ReadDir(tmpDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("spill: list %s: %w", tmpDir, err)
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() || !isSpillLogName(entry.Name()) {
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
		if removeErr := os.Remove(filepath.Join(tmpDir, entry.Name())); removeErr != nil {
			errs = append(errs, removeErr)
			continue
		}
		files++
		size += info.Size()
	}
	return files, size, errors.Join(errs...)
}

// walkSpillFiles lists one session's spill logs and, when remove is non-nil,
// removes them.
func walkSpillFiles(tmpDir, sessionID string, remove func(string) error) (files int, size int64, err error) {
	tmpDir = strings.TrimSpace(tmpDir)
	sessionID = strings.TrimSpace(sessionID)
	if tmpDir == "" || sessionID == "" {
		return 0, 0, nil
	}
	if err := checkSpillDir(tmpDir); err != nil {
		return 0, 0, err
	}
	prefix := "tool_" + spillPart(sessionID) + "_"
	entries, err := os.ReadDir(tmpDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("spill: list %s: %w", tmpDir, err)
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".log") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			errs = append(errs, infoErr)
			continue
		}
		if !info.Mode().IsRegular() {
			continue // never follow or delete a planted symlink
		}
		if remove != nil {
			if removeErr := remove(filepath.Join(tmpDir, name)); removeErr != nil {
				errs = append(errs, removeErr)
				continue
			}
		}
		files++
		size += info.Size()
	}
	return files, size, errors.Join(errs...)
}

// checkSpillDir validates the spill root: it must exist as a real directory.
func checkSpillDir(tmpDir string) error {
	info, err := os.Lstat(tmpDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("spill: stat %s: %w", tmpDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("spill: refusing symlinked directory %s", tmpDir)
	}
	if !info.IsDir() {
		return fmt.Errorf("spill: %s is not a directory", tmpDir)
	}
	return nil
}

// isSpillLogName matches any spilled-output log name.
func isSpillLogName(name string) bool {
	return strings.HasPrefix(name, "tool_") && strings.HasSuffix(name, ".log")
}
