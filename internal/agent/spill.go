package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	if len(text) <= spillThresholdBytes {
		return text
	}
	half := spillThresholdBytes / 2
	return text[:half] + "\n…[middle omitted]…\n" + text[len(text)-half:]
}
