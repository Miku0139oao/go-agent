package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

const cliStoreTimeLayout = "2006-01-02 15:04:05.000000"

// seedSessionStore creates the home layout and returns an open store plus two
// sessions: one idle for 120 days and one fresh.
func seedSessionStore(t *testing.T, home string) (st *store.Store, oldID, freshID string) {
	t.Helper()
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	old := &store.Session{Source: "cli", Provider: "openai", Model: "gpt-4o", Title: "old session"}
	if err := st.CreateSession(ctx, old); err != nil {
		t.Fatalf("create old: %v", err)
	}
	if err := st.AppendMessage(ctx, &store.Message{SessionID: old.ID, Role: "user", Content: "old question"}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := st.DB().Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`,
		time.Now().AddDate(0, 0, -120).UTC().Format(cliStoreTimeLayout), old.ID); err != nil {
		t.Fatalf("age session: %v", err)
	}
	fresh := &store.Session{Source: "discord", Provider: "openai", Model: "gpt-4o", Title: "fresh session"}
	if err := st.CreateSession(ctx, fresh); err != nil {
		t.Fatalf("create fresh: %v", err)
	}
	return st, old.ID, fresh.ID
}

func TestSessionsArchiveListAll(t *testing.T) {
	home := t.TempDir()
	_, oldID, freshID := seedSessionStore(t, home)

	out := mustRun(t, home, "", "sessions", "archive", oldID)
	if !strings.Contains(out, "archived session") {
		t.Fatalf("archive output = %q", out)
	}
	out = mustRun(t, home, "", "sessions", "archive", oldID)
	if !strings.Contains(out, "already") {
		t.Fatalf("second archive output = %q", out)
	}

	out = mustRun(t, home, "", "sessions", "list")
	if strings.Contains(out, oldID) {
		t.Fatalf("archived session visible in default list:\n%s", out)
	}
	if !strings.Contains(out, freshID) {
		t.Fatalf("fresh session missing from default list:\n%s", out)
	}

	out = mustRun(t, home, "", "sessions", "list", "--all")
	if !strings.Contains(out, oldID) || !strings.Contains(out, "[archived]") {
		t.Fatalf("--all does not show the archived session:\n%s", out)
	}

	out = mustRun(t, home, "", "sessions", "unarchive", oldID)
	if !strings.Contains(out, "unarchived session") {
		t.Fatalf("unarchive output = %q", out)
	}
	out = mustRun(t, home, "", "sessions", "list")
	if !strings.Contains(out, oldID) {
		t.Fatalf("unarchived session still hidden:\n%s", out)
	}

	if _, _, err := runCLI(t, home, "", "sessions", "archive", "missing-id"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("archive(missing) = %v", err)
	}
}

func TestSessionsPruneDryRunAndRefusal(t *testing.T) {
	home := t.TempDir()
	st, oldID, freshID := seedSessionStore(t, home)

	_, _, err := runCLI(t, home, "", "sessions", "prune")
	if err == nil || !strings.Contains(err.Error(), "without --yes") {
		t.Fatalf("prune without --yes = %v", err)
	}
	if _, getErr := st.GetSession(context.Background(), oldID); getErr != nil {
		t.Fatalf("refused prune deleted a session: %v", getErr)
	}

	out := mustRun(t, home, "", "sessions", "prune", "--dry-run")
	if !strings.Contains(out, "retention plan") {
		t.Fatalf("dry-run output missing plan:\n%s", out)
	}
	if !strings.Contains(out, oldID) {
		t.Fatalf("dry-run plan does not list the idle session:\n%s", out)
	}
	if _, getErr := st.GetSession(context.Background(), oldID); getErr != nil {
		t.Fatalf("dry-run deleted a session: %v", getErr)
	}
	// Nothing was archived by the dry run either.
	archived, err := st.ArchivedSessionIDs(context.Background(), 0)
	if err != nil {
		t.Fatalf("ArchivedSessionIDs: %v", err)
	}
	if archived[oldID] {
		t.Fatal("dry-run archived the idle session")
	}

	out = mustRun(t, home, "", "sessions", "prune", "--yes",
		"--archive-after-days=-1", "--prune-after-days=60", "--vacuum=never")
	if !strings.Contains(out, "pruned 1 session") {
		t.Fatalf("prune output = %q", out)
	}
	if _, getErr := st.GetSession(context.Background(), oldID); getErr == nil {
		t.Fatal("idle session survived the prune")
	}
	if _, getErr := st.GetSession(context.Background(), freshID); getErr != nil {
		t.Fatalf("fresh session was pruned: %v", getErr)
	}
}
