package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// TestSessionsDeleteRefusesNewestGatewaySession pins the guard that keeps the
// purge skill (or a careless CLI call) from deleting the chat's newest session
// while a gateway process may still hold it — the 2026-12-03 FK 787 incident.
// --force remains the explicit escape hatch, older sessions of the same chat
// stay deletable, and CLI sessions are never guarded.
func TestSessionsDeleteRefusesNewestGatewaySession(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	older := &store.Session{Source: "discord", ExternalChatID: "chat-1", Title: "older"}
	newest := &store.Session{Source: "discord", ExternalChatID: "chat-1", Title: "newest"}
	cliSess := &store.Session{Source: "cli", Title: "cli"}
	for _, sess := range []*store.Session{older, newest, cliSess} {
		if err := st.CreateSession(ctx, sess); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if _, _, err := runCLI(t, home, "", "sessions", "delete", newest.ID); err == nil {
		t.Fatal("deleting the chat's newest gateway session succeeded without --force")
	} else if !strings.Contains(err.Error(), "--force") {
		t.Fatalf("refusal does not mention --force: %v", err)
	}

	// An older session of the same chat is fine: the gateway holds the newest.
	mustRun(t, home, "", "sessions", "delete", older.ID)

	// --force deletes the newest one.
	mustRun(t, home, "", "sessions", "delete", "--force", newest.ID)

	// CLI sessions are never guarded.
	mustRun(t, home, "", "sessions", "delete", cliSess.ID)

	if list := mustRun(t, home, "", "sessions", "list"); !strings.Contains(list, "no sessions found") {
		t.Fatalf("sessions list after deletes:\n%s", list)
	}
}
