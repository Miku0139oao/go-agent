package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestJournalModeWALRecordsNoWarning(t *testing.T) {
	s := &Store{path: "state.db"}
	s.journalModeQuery = func(_ context.Context, pragma string) (string, error) {
		return "wal", nil
	}
	s.configureJournalMode(context.Background())
	if w := s.Warnings(); len(w) != 0 {
		t.Fatalf("warnings = %q, want none", w)
	}
}

func TestJournalModeFallbackRecordsWarning(t *testing.T) {
	s := &Store{path: filepath.Join("data", "state.db")}
	s.journalModeQuery = func(_ context.Context, pragma string) (string, error) {
		if strings.Contains(pragma, "WAL") {
			// SQLite reports the mode it kept instead of switching.
			return "delete", nil
		}
		return "delete", nil
	}
	s.configureJournalMode(context.Background())
	w := s.Warnings()
	if len(w) != 1 {
		t.Fatalf("warnings = %q, want one", w)
	}
	for _, want := range []string{"WAL journaling unavailable", "state.db", "journal_mode=delete"} {
		if !strings.Contains(w[0], want) {
			t.Fatalf("warning %q missing %q", w[0], want)
		}
	}
}

func TestJournalModeQueryErrorRecordsWarning(t *testing.T) {
	s := &Store{path: "readonly.db"}
	s.journalModeQuery = func(_ context.Context, pragma string) (string, error) {
		if strings.Contains(pragma, "WAL") {
			return "", errors.New("attempt to write a readonly database")
		}
		return "", errors.New("attempt to write a readonly database")
	}
	s.configureJournalMode(context.Background())
	w := s.Warnings()
	if len(w) != 1 || !strings.Contains(w[0], "readonly") || !strings.Contains(w[0], "journal_mode=unknown") {
		t.Fatalf("warnings = %q", w)
	}
}

func TestWarningsReturnsCopy(t *testing.T) {
	s := &Store{warnings: []string{"one"}}
	w := s.Warnings()
	w[0] = "mutated"
	if got := s.Warnings()[0]; got != "one" {
		t.Fatalf("Warnings exposed internal slice: %q", got)
	}
	var nilStore *Store
	if w := nilStore.Warnings(); w != nil {
		t.Fatalf("nil store warnings = %q", w)
	}
}

func TestOpenFileBackedDatabaseHasNoWarnings(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if w := st.Warnings(); len(w) != 0 {
		t.Fatalf("unexpected warnings on a local temp database: %q", w)
	}
}
