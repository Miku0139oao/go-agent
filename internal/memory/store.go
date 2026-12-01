// Package memory implements the bounded, curated persistent memory used by the
// agent (Hermes-compatible MEMORY.md and USER.md files).
//
// Two markdown files live in a directory:
//
//   - MEMORY.md holds the agent's own durable notes (default budget 2200 chars)
//   - USER.md holds facts about the user (default budget 1375 chars)
//
// Both files are plain markdown bullet lists. Edits are bounded by a character
// budget and written atomically. A Snapshot is taken once at session start and
// injected into the system prompt as a frozen snapshot so that prompt caching
// stays valid for the whole session.
package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"
)

// Target identifies which memory file an operation applies to.
type Target string

const (
	// TargetMemory is the agent's curated memory (MEMORY.md).
	TargetMemory Target = "memory"
	// TargetUser is the user profile (USER.md).
	TargetUser Target = "user"
)

const (
	// DefaultMemoryLimit is the default character budget for MEMORY.md.
	DefaultMemoryLimit = 2200
	// DefaultUserLimit is the default character budget for USER.md.
	DefaultUserLimit = 1375

	memoryFileName = "MEMORY.md"
	userFileName   = "USER.md"
)

// Sentinel errors returned (wrapped) by Store operations.
var (
	ErrInvalidTarget  = errors.New("memory: invalid target")
	ErrDuplicateEntry = errors.New("memory: entry already exists")
	ErrEntryNotFound  = errors.New("memory: no entry matched")
	ErrAmbiguousMatch = errors.New("memory: match is ambiguous")
	ErrLimitExceeded  = errors.New("memory: character limit exceeded")
	ErrEmptyEntry     = errors.New("memory: entry is empty")
)

// Stats describes the current budget usage of one memory file.
type Stats struct {
	Target     Target `json:"target"`
	Chars      int    `json:"chars"`
	Limit      int    `json:"limit"`
	Percent    int    `json:"percent"`
	EntryCount int    `json:"entry_count"`
}

// Snapshot is the frozen view of both memory files captured at session start.
type Snapshot struct {
	MemoryContent string `json:"memory_content"`
	UserContent   string `json:"user_content"`
	MemoryStats   Stats  `json:"memory_stats"`
	UserStats     Stats  `json:"user_stats"`
}

// FormatForPrompt renders the non-empty sections of the snapshot for injection
// into the system prompt. An empty snapshot renders as the empty string.
func (s Snapshot) FormatForPrompt() string {
	var sections []string
	if content := strings.TrimSpace(s.MemoryContent); content != "" {
		sections = append(sections, formatSection("memory", content, s.MemoryStats))
	}
	if content := strings.TrimSpace(s.UserContent); content != "" {
		sections = append(sections, formatSection("user_profile", content, s.UserStats))
	}
	return strings.Join(sections, "\n\n")
}

func formatSection(tag, content string, st Stats) string {
	var b strings.Builder
	b.WriteString("<")
	b.WriteString(tag)
	b.WriteString(">\n")
	fmt.Fprintf(&b, "<!-- %s: %d/%d chars (%d%%), %d entries -->\n", tag, st.Chars, st.Limit, st.Percent, st.EntryCount)
	b.WriteString(content)
	b.WriteString("\n</")
	b.WriteString(tag)
	b.WriteString(">")
	return b.String()
}

// Store provides thread-safe, bounded access to the memory files.
type Store struct {
	mu          sync.RWMutex
	dir         string
	memoryLimit int
	userLimit   int
}

// New creates a Store rooted at dir. Limits <= 0 fall back to the defaults.
func New(dir string, memoryLimit, userLimit int) *Store {
	if memoryLimit <= 0 {
		memoryLimit = DefaultMemoryLimit
	}
	if userLimit <= 0 {
		userLimit = DefaultUserLimit
	}
	return &Store{dir: dir, memoryLimit: memoryLimit, userLimit: userLimit}
}

// Dir returns the directory backing the store.
func (s *Store) Dir() string { return s.dir }

func (s *Store) fileFor(target Target) (string, int, error) {
	switch target {
	case TargetMemory:
		return filepath.Join(s.dir, memoryFileName), s.memoryLimit, nil
	case TargetUser:
		return filepath.Join(s.dir, userFileName), s.userLimit, nil
	default:
		return "", 0, fmt.Errorf("%w: %q", ErrInvalidTarget, string(target))
	}
}

// Read returns the current content and stats for target, with entries that
// match a threat pattern rendered as [BLOCKED] markers so poisoned text never
// reaches a model through this path. A missing file reads as an empty string
// with zeroed stats; it is not an error.
func (s *Store) Read(target Target) (string, Stats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.readSanitized(target)
}

func (s *Store) readFile(target Target) (string, Stats, error) {
	path, limit, err := s.fileFor(target)
	if err != nil {
		return "", Stats{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", Stats{}, fmt.Errorf("memory: read %s: %w", path, err)
	}
	content := strings.TrimRight(string(data), "\r\n")
	return content, statsFor(target, content, limit), nil
}

// readRaw returns the on-disk content without threat sanitization. Internal
// callers use it to preview or verify staged operations; agents must use Read.
func (s *Store) readRaw(target Target) (string, Stats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.readFile(target)
}

// readSanitized reads target and replaces threat-matched entries with
// [BLOCKED] markers, computing stats over the sanitized view the model sees.
// The raw file on disk is left untouched.
func (s *Store) readSanitized(target Target) (string, Stats, error) {
	content, stats, err := s.readFile(target)
	if err != nil {
		return "", Stats{}, err
	}
	sanitized := sanitizeMemoryContent(content)
	if sanitized == content {
		return content, stats, nil
	}
	_, limit, err := s.fileFor(target)
	if err != nil {
		return "", Stats{}, err
	}
	return sanitized, statsFor(target, sanitized, limit), nil
}

// Add appends entry to target as one or more normalized markdown bullets.
// Multi-line entries are split into one bullet per non-empty line. Entries
// matching a threat pattern are refused outright, and the whole addition is
// rejected if any of its bullets already exists or if the result would exceed
// the character budget.
func (s *Store) Add(target Target, entry string) (Stats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutate(func() (Stats, error) {
		return s.add(target, entry)
	})
}

func (s *Store) add(target Target, entry string) (Stats, error) {
	path, limit, err := s.fileFor(target)
	if err != nil {
		return Stats{}, err
	}

	newBullets := normalizeEntry(entry)
	if len(newBullets) == 0 {
		return Stats{}, ErrEmptyEntry
	}
	if err := validateEntryContent(newBullets); err != nil {
		return Stats{}, err
	}

	content, stats, err := s.readFile(target)
	if err != nil {
		return Stats{}, err
	}

	existing := make(map[string]struct{}, len(parseEntries(content)))
	for _, e := range parseEntries(content) {
		existing[e.text] = struct{}{}
	}
	for _, b := range newBullets {
		if _, dup := existing[b]; dup {
			return stats, fmt.Errorf("%w: %q", ErrDuplicateEntry, b)
		}
	}

	updated := appendBullets(content, newBullets)
	return s.commit(target, path, limit, stats, updated)
}

// Replace swaps the single entry containing oldText for newText. It fails if no
// entry or more than one entry matches. newText is normalized as a bullet list
// and refused if it matches a threat pattern; an empty newText removes the
// entry.
func (s *Store) Replace(target Target, oldText, newText string) (Stats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutate(func() (Stats, error) {
		return s.replace(target, oldText, newText)
	})
}

func (s *Store) replace(target Target, oldText, newText string) (Stats, error) {
	path, limit, err := s.fileFor(target)
	if err != nil {
		return Stats{}, err
	}
	if strings.TrimSpace(oldText) == "" {
		return Stats{}, fmt.Errorf("%w: search text must not be empty", ErrEntryNotFound)
	}

	replacement := normalizeEntry(newText)
	if err := validateEntryContent(replacement); err != nil {
		return Stats{}, err
	}

	content, stats, err := s.readFile(target)
	if err != nil {
		return Stats{}, err
	}

	lines := contentLines(content)
	idx, err := uniqueMatch(lines, oldText)
	if err != nil {
		return stats, err
	}

	var replacementLines []string
	for _, b := range replacement {
		replacementLines = append(replacementLines, "- "+b)
	}
	lines = splice(lines, idx, replacementLines)

	updated := renderLines(lines)
	return s.commit(target, path, limit, stats, updated)
}

// Remove deletes the single entry containing matchText.
func (s *Store) Remove(target Target, matchText string) (Stats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutate(func() (Stats, error) {
		return s.remove(target, matchText)
	})
}

func (s *Store) remove(target Target, matchText string) (Stats, error) {
	path, limit, err := s.fileFor(target)
	if err != nil {
		return Stats{}, err
	}
	if strings.TrimSpace(matchText) == "" {
		return Stats{}, fmt.Errorf("%w: match text must not be empty", ErrEntryNotFound)
	}

	content, stats, err := s.readFile(target)
	if err != nil {
		return Stats{}, err
	}

	lines := contentLines(content)
	idx, err := uniqueMatch(lines, matchText)
	if err != nil {
		return stats, err
	}
	lines = splice(lines, idx, nil)

	updated := renderLines(lines)
	return s.commit(target, path, limit, stats, updated)
}

// Snapshot reads both memory files under a single lock, producing the frozen
// startup view for the system prompt. Threat-matched entries are rendered as
// [BLOCKED] markers in both files.
func (s *Store) Snapshot() (Snapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	memContent, memStats, err := s.readSanitized(TargetMemory)
	if err != nil {
		return Snapshot{}, err
	}
	userContent, userStats, err := s.readSanitized(TargetUser)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		MemoryContent: memContent,
		UserContent:   userContent,
		MemoryStats:   memStats,
		UserStats:     userStats,
	}, nil
}

// commit enforces the budget on updated content and writes it atomically.
func (s *Store) commit(target Target, path string, limit int, current Stats, updated string) (Stats, error) {
	chars := measureChars(updated)
	if chars > limit {
		return current, fmt.Errorf(
			"%w: %s currently uses %d/%d chars and this change would use %d chars; replace or remove older entries first",
			ErrLimitExceeded, target, current.Chars, limit, chars)
	}
	if err := writeFileAtomic(path, []byte(ensureTrailingNewline(updated))); err != nil {
		return current, fmt.Errorf("memory: write %s: %w", path, err)
	}
	return statsFor(target, updated, limit), nil
}

// --- entry parsing & rendering ---------------------------------------------

type entry struct {
	line int    // index into contentLines
	text string // bullet text without the leading "- "
}

func contentLines(content string) []string {
	lines := splitLines(content)
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func parseEntries(content string) []entry {
	var entries []entry
	for i, line := range contentLines(content) {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		text := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
		if text == "" {
			continue
		}
		entries = append(entries, entry{line: i, text: text})
	}
	return entries
}

func normalizeEntry(entry string) []string {
	var bullets []string
	for _, line := range splitLines(entry) {
		line = strings.TrimSpace(line)
		line = stripBulletMarker(line)
		if line == "" {
			continue
		}
		bullets = append(bullets, line)
	}
	return bullets
}

func stripBulletMarker(line string) string {
	for _, marker := range []string{"- ", "* ", "+ ", "• "} {
		if strings.HasPrefix(line, marker) {
			return strings.TrimSpace(strings.TrimPrefix(line, marker))
		}
	}
	if line == "-" || line == "*" || line == "+" || line == "•" {
		return ""
	}
	return line
}

func appendBullets(content string, bullets []string) string {
	base := strings.TrimRight(content, "\r\n \t")
	var b strings.Builder
	if base != "" {
		b.WriteString(base)
		b.WriteString("\n")
	}
	for _, bullet := range bullets {
		b.WriteString("- ")
		b.WriteString(bullet)
		b.WriteString("\n")
	}
	return b.String()
}

func uniqueMatch(lines []string, needle string) (int, error) {
	matches := 0
	idx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		if strings.Contains(trimmed, needle) {
			matches++
			idx = i
		}
	}
	switch matches {
	case 0:
		return -1, fmt.Errorf("%w: %q", ErrEntryNotFound, needle)
	case 1:
		return idx, nil
	default:
		return -1, fmt.Errorf("%w: %d entries contain %q; use more specific text", ErrAmbiguousMatch, matches, needle)
	}
}

func splice(lines []string, idx int, replacement []string) []string {
	out := make([]string, 0, len(lines)-1+len(replacement))
	out = append(out, lines[:idx]...)
	out = append(out, replacement...)
	out = append(out, lines[idx+1:]...)
	return out
}

func renderLines(lines []string) string {
	var kept []string
	for _, line := range lines {
		if strings.TrimSpace(line) == "" && len(kept) == 0 {
			continue // drop leading blank lines
		}
		kept = append(kept, line)
	}
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, "\n") + "\n"
}

func ensureTrailingNewline(content string) string {
	trimmed := strings.TrimRight(content, "\r\n")
	if trimmed == "" {
		return ""
	}
	return trimmed + "\n"
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}

func measureChars(content string) int {
	return utf8.RuneCountInString(strings.TrimSpace(content))
}

func statsFor(target Target, content string, limit int) Stats {
	chars := measureChars(content)
	percent := 0
	if limit > 0 {
		percent = chars * 100 / limit
	}
	return Stats{
		Target:     target,
		Chars:      chars,
		Limit:      limit,
		Percent:    percent,
		EntryCount: len(parseEntries(content)),
	}
}

// --- atomic file writing ----------------------------------------------------

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".memory-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}
