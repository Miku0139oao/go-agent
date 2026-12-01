package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	return New(dir, 0, 0), dir
}

func mustAdd(t *testing.T, s *Store, target Target, entry string) Stats {
	t.Helper()
	stats, err := s.Add(target, entry)
	if err != nil {
		t.Fatalf("Add(%q) failed: %v", entry, err)
	}
	return stats
}

func TestAddAndRead(t *testing.T) {
	store, dir := newTestStore(t)

	stats := mustAdd(t, store, TargetMemory, "User prefers concise answers")
	if stats.Target != TargetMemory {
		t.Fatalf("stats.Target = %q, want %q", stats.Target, TargetMemory)
	}
	if stats.EntryCount != 1 {
		t.Fatalf("EntryCount = %d, want 1", stats.EntryCount)
	}
	if stats.Limit != DefaultMemoryLimit {
		t.Fatalf("Limit = %d, want %d", stats.Limit, DefaultMemoryLimit)
	}
	if stats.Chars != len("- User prefers concise answers") {
		t.Fatalf("Chars = %d, want %d", stats.Chars, len("- User prefers concise answers"))
	}
	if stats.Percent != stats.Chars*100/stats.Limit {
		t.Fatalf("Percent = %d, want %d", stats.Percent, stats.Chars*100/stats.Limit)
	}

	content, readStats, err := store.Read(TargetMemory)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if !strings.Contains(content, "- User prefers concise answers") {
		t.Fatalf("content %q missing expected bullet", content)
	}
	if readStats != stats {
		t.Fatalf("Read stats = %+v, want %+v", readStats, stats)
	}

	data, err := os.ReadFile(filepath.Join(dir, "MEMORY.md"))
	if err != nil {
		t.Fatalf("read MEMORY.md: %v", err)
	}
	if !strings.HasSuffix(string(data), "\n") {
		t.Fatalf("MEMORY.md should end with a newline, got %q", string(data))
	}
}

func TestReadMissingFiles(t *testing.T) {
	store, _ := newTestStore(t)

	for _, target := range []Target{TargetMemory, TargetUser} {
		content, stats, err := store.Read(target)
		if err != nil {
			t.Fatalf("Read(%s) on missing file: %v", target, err)
		}
		if content != "" || stats.Chars != 0 || stats.EntryCount != 0 {
			t.Fatalf("Read(%s) = %q, %+v; want empty", target, content, stats)
		}
	}
	if _, _, err := store.Read(Target("bogus")); !errors.Is(err, ErrInvalidTarget) {
		t.Fatalf("Read(bogus) error = %v, want ErrInvalidTarget", err)
	}
}

func TestAddNormalizesBullets(t *testing.T) {
	store, _ := newTestStore(t)

	mustAdd(t, store, TargetUser, "- likes tea")
	mustAdd(t, store, TargetUser, "* likes coffee")
	mustAdd(t, store, TargetUser, "prefix without marker\n\n  second line  ")

	content, stats, err := store.Read(TargetUser)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	want := "- likes tea\n- likes coffee\n- prefix without marker\n- second line\n"
	if content != strings.TrimRight(want, "\n") {
		t.Fatalf("content = %q, want %q", content, strings.TrimRight(want, "\n"))
	}
	if stats.EntryCount != 4 {
		t.Fatalf("EntryCount = %d, want 4", stats.EntryCount)
	}
	if stats.Limit != DefaultUserLimit {
		t.Fatalf("Limit = %d, want %d", stats.Limit, DefaultUserLimit)
	}
}

func TestAddEmptyEntryRejected(t *testing.T) {
	store, _ := newTestStore(t)
	if _, err := store.Add(TargetMemory, "  \n * \n"); !errors.Is(err, ErrEmptyEntry) {
		t.Fatalf("Add(blank) error = %v, want ErrEmptyEntry", err)
	}
}

func TestAddDuplicateRejected(t *testing.T) {
	store, _ := newTestStore(t)
	mustAdd(t, store, TargetMemory, "prefers Go")

	_, err := store.Add(TargetMemory, "- prefers Go")
	if !errors.Is(err, ErrDuplicateEntry) {
		t.Fatalf("duplicate Add error = %v, want ErrDuplicateEntry", err)
	}

	content, stats, err := store.Read(TargetMemory)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if stats.EntryCount != 1 || strings.Count(content, "prefers Go") != 1 {
		t.Fatalf("duplicate write changed file: %q (%+v)", content, stats)
	}
}

func TestAddPartialDuplicateLeavesFileUntouched(t *testing.T) {
	store, _ := newTestStore(t)
	mustAdd(t, store, TargetMemory, "alpha")

	_, err := store.Add(TargetMemory, "beta\nalpha")
	if !errors.Is(err, ErrDuplicateEntry) {
		t.Fatalf("error = %v, want ErrDuplicateEntry", err)
	}
	content, _, _ := store.Read(TargetMemory)
	if strings.Contains(content, "beta") {
		t.Fatalf("partial duplicate added beta: %q", content)
	}
}

func TestAddBudgetExceeded(t *testing.T) {
	dir := t.TempDir()
	store := New(dir, 40, 0)

	mustAdd(t, store, TargetMemory, "short")
	_, err := store.Add(TargetMemory, strings.Repeat("x", 60))
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("error = %v, want ErrLimitExceeded", err)
	}
	msg := err.Error()
	for _, want := range []string{"40", "replace or remove"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error message %q missing %q", msg, want)
		}
	}

	content, stats, _ := store.Read(TargetMemory)
	if strings.Contains(content, "xxx") {
		t.Fatalf("over-budget entry was written: %q", content)
	}
	if stats.EntryCount != 1 {
		t.Fatalf("EntryCount = %d, want 1", stats.EntryCount)
	}
}

func TestReplace(t *testing.T) {
	store, dir := newTestStore(t)
	mustAdd(t, store, TargetMemory, "prefers tabs")
	mustAdd(t, store, TargetMemory, "writes Go daily")

	stats, err := store.Replace(TargetMemory, "tabs", "prefers spaces")
	if err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if stats.EntryCount != 2 {
		t.Fatalf("EntryCount = %d, want 2", stats.EntryCount)
	}

	content, _, _ := store.Read(TargetMemory)
	if !strings.Contains(content, "- prefers spaces") || strings.Contains(content, "tabs") {
		t.Fatalf("content = %q", content)
	}

	// Verify persistence through a fresh Store.
	reopened := New(dir, 0, 0)
	contentAgain, _, err := reopened.Read(TargetMemory)
	if err != nil {
		t.Fatalf("reopen Read: %v", err)
	}
	if contentAgain != content {
		t.Fatalf("persisted content = %q, want %q", contentAgain, content)
	}
}

func TestReplaceAmbiguousAndNotFound(t *testing.T) {
	store, _ := newTestStore(t)
	mustAdd(t, store, TargetMemory, "likes green tea")
	mustAdd(t, store, TargetMemory, "likes green apples")

	if _, err := store.Replace(TargetMemory, "likes green", "x"); !errors.Is(err, ErrAmbiguousMatch) {
		t.Fatalf("ambiguous replace error = %v, want ErrAmbiguousMatch", err)
	}
	if _, err := store.Replace(TargetMemory, "nonexistent", "x"); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("missing replace error = %v, want ErrEntryNotFound", err)
	}
	if _, err := store.Replace(TargetMemory, "   ", "x"); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("empty search error = %v, want ErrEntryNotFound", err)
	}

	content, stats, _ := store.Read(TargetMemory)
	if stats.EntryCount != 2 || !strings.Contains(content, "likes green tea") {
		t.Fatalf("failed replace altered content: %q", content)
	}
}

func TestReplaceWithMultipleLines(t *testing.T) {
	store, _ := newTestStore(t)
	mustAdd(t, store, TargetMemory, "old entry")

	if _, err := store.Replace(TargetMemory, "old entry", "first\nsecond"); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	content, stats, _ := store.Read(TargetMemory)
	if content != "- first\n- second" {
		t.Fatalf("content = %q", content)
	}
	if stats.EntryCount != 2 {
		t.Fatalf("EntryCount = %d, want 2", stats.EntryCount)
	}
}

func TestRemove(t *testing.T) {
	store, _ := newTestStore(t)
	mustAdd(t, store, TargetMemory, "keep this")
	mustAdd(t, store, TargetMemory, "drop this")

	stats, err := store.Remove(TargetMemory, "drop")
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if stats.EntryCount != 1 {
		t.Fatalf("EntryCount = %d, want 1", stats.EntryCount)
	}
	content, _, _ := store.Read(TargetMemory)
	if content != "- keep this" {
		t.Fatalf("content = %q", content)
	}

	if _, err := store.Remove(TargetMemory, "gone"); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("missing remove error = %v, want ErrEntryNotFound", err)
	}
}

func TestRemoveAmbiguous(t *testing.T) {
	store, _ := newTestStore(t)
	mustAdd(t, store, TargetUser, "loves rust")
	mustAdd(t, store, TargetUser, "loves rust traits")

	if _, err := store.Remove(TargetUser, "loves rust"); !errors.Is(err, ErrAmbiguousMatch) {
		t.Fatalf("error = %v, want ErrAmbiguousMatch", err)
	}
}

func TestSnapshotFormatting(t *testing.T) {
	store, _ := newTestStore(t)

	snap, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.FormatForPrompt() != "" {
		t.Fatalf("empty snapshot should format empty, got %q", snap.FormatForPrompt())
	}

	mustAdd(t, store, TargetMemory, "remembers the build command")
	mustAdd(t, store, TargetUser, "prefers dark mode")

	snap, err = store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if !strings.Contains(snap.MemoryContent, "build command") || !strings.Contains(snap.UserContent, "dark mode") {
		t.Fatalf("snapshot contents wrong: %+v", snap)
	}
	if snap.MemoryStats.EntryCount != 1 || snap.UserStats.EntryCount != 1 {
		t.Fatalf("stats wrong: %+v / %+v", snap.MemoryStats, snap.UserStats)
	}

	formatted := snap.FormatForPrompt()
	for _, want := range []string{
		"<memory>", "</memory>",
		"<user_profile>", "</user_profile>",
		"build command", "dark mode",
		"/2200 chars", "/1375 chars",
		"1 entries",
	} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("formatted snapshot missing %q:\n%s", want, formatted)
		}
	}
}

func TestSnapshotOnlyUserSection(t *testing.T) {
	store, _ := newTestStore(t)
	mustAdd(t, store, TargetUser, "likes windows terminals")

	snap, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	formatted := snap.FormatForPrompt()
	if strings.Contains(formatted, "<memory>") {
		t.Fatalf("empty memory section should be omitted:\n%s", formatted)
	}
	if !strings.Contains(formatted, "<user_profile>") {
		t.Fatalf("user section missing:\n%s", formatted)
	}
}

func TestAtomicPersistenceLeavesNoTempFiles(t *testing.T) {
	store, dir := newTestStore(t)
	mustAdd(t, store, TargetMemory, "a")
	mustAdd(t, store, TargetUser, "b")

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	got := make(map[string]bool, len(entries))
	for _, e := range entries {
		got[e.Name()] = true
		if strings.HasPrefix(e.Name(), ".memory-") && strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %q", e.Name())
		}
	}
	for _, name := range []string{memoryFileName, userFileName, lockFileName} {
		if !got[name] {
			t.Fatalf("missing %q in %v", name, got)
		}
	}
	if len(got) != 3 {
		t.Fatalf("directory contains %v, want exactly MEMORY.md, USER.md and the lock file", got)
	}
}

func TestConcurrentAccess(t *testing.T) {
	dir := t.TempDir()
	store := New(dir, 100000, 100000)

	const workers = 40
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := store.Add(TargetMemory, fmt.Sprintf("entry number %02d", i)); err != nil {
				errs <- err
			}
			if _, _, err := store.Read(TargetMemory); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent access failed: %v", err)
	}

	_, stats, err := store.Read(TargetMemory)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if stats.EntryCount != workers {
		t.Fatalf("EntryCount = %d, want %d", stats.EntryCount, workers)
	}
}

func TestUserAndMemoryAreSeparate(t *testing.T) {
	store, dir := newTestStore(t)
	mustAdd(t, store, TargetMemory, "memory fact")
	mustAdd(t, store, TargetUser, "user fact")

	mem, _, _ := store.Read(TargetMemory)
	user, _, _ := store.Read(TargetUser)
	if strings.Contains(mem, "user fact") || strings.Contains(user, "memory fact") {
		t.Fatalf("targets leaked: memory=%q user=%q", mem, user)
	}
	if _, err := os.Stat(filepath.Join(dir, "MEMORY.md")); err != nil {
		t.Fatalf("MEMORY.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "USER.md")); err != nil {
		t.Fatalf("USER.md missing: %v", err)
	}
}
