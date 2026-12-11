package mcpserve

import (
	"context"
	"io"
	"log"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/store"
)

func trimTestServer(t *testing.T, st *store.Store, lim MemoryLimits) *Server {
	t.Helper()
	return &Server{deps: Deps{Store: st, Memory: lim, Logger: log.New(io.Discard, "", 0)}}
}

func appendTrimTurn(t *testing.T, st *store.Store, sessionID, user, assistant, tool string) {
	t.Helper()
	ctx := context.Background()
	if user != "" {
		if err := st.AppendMessage(ctx, &store.Message{SessionID: sessionID, Role: "user", Content: user}); err != nil {
			t.Fatalf("append user: %v", err)
		}
	}
	if assistant != "" {
		if err := st.AppendMessage(ctx, &store.Message{SessionID: sessionID, Role: "assistant", Content: assistant}); err != nil {
			t.Fatalf("append assistant: %v", err)
		}
	}
	if tool != "" {
		if err := st.AppendMessage(ctx, &store.Message{SessionID: sessionID, Role: "tool", Content: "out", ToolCallsJSON: tool}); err != nil {
			t.Fatalf("append tool: %v", err)
		}
	}
}

func TestTrimHistoryByMessageCount(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sess := &store.Session{Source: SessionSource, Provider: "p", Model: "m"}
	if err := st.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	appendTrimTurn(t, st, sess.ID, "u1", "a1", "")
	appendTrimTurn(t, st, sess.ID, "u2", "a2", "")
	appendTrimTurn(t, st, sess.ID, "u3", "", "")

	s := trimTestServer(t, st, MemoryLimits{MaxMessages: 3})
	if err := s.trimHistory(context.Background(), sess.ID); err != nil {
		t.Fatalf("trimHistory: %v", err)
	}
	active, err := st.GetActiveMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(active) != 3 {
		t.Fatalf("active = %d messages, want 3", len(active))
	}
	if active[0].Content != "u2" || active[2].Content != "u3" {
		t.Fatalf("active window = [%s %s %s], want [u2 a2 u3]", active[0].Content, active[1].Content, active[2].Content)
	}

	// Trimming again is a no-op now that the window fits.
	if err := s.trimHistory(context.Background(), sess.ID); err != nil {
		t.Fatalf("second trim: %v", err)
	}
	active, _ = st.GetActiveMessages(context.Background(), sess.ID)
	if len(active) != 3 {
		t.Fatalf("second trim changed the window: %d messages", len(active))
	}
}

func TestTrimHistoryByCharsCountsToolPayloads(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sess := &store.Session{Source: SessionSource, Provider: "p", Model: "m"}
	if err := st.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	appendTrimTurn(t, st, sess.ID, "u1", "a1", strings.Repeat("t", 200))
	appendTrimTurn(t, st, sess.ID, "u2", "a2", "")

	s := trimTestServer(t, st, MemoryLimits{MaxChars: 50})
	if err := s.trimHistory(context.Background(), sess.ID); err != nil {
		t.Fatalf("trimHistory: %v", err)
	}
	active, err := st.GetActiveMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(active) != 2 || active[0].Content != "u2" {
		t.Fatalf("active window = %d messages starting %q, want the u2/a2 turn", len(active), active[0].Content)
	}
}

func TestTrimHistoryKeepsOversizedNewestTurn(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sess := &store.Session{Source: SessionSource, Provider: "p", Model: "m"}
	if err := st.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	appendTrimTurn(t, st, sess.ID, "old", "old answer", "")
	appendTrimTurn(t, st, sess.ID, "new question", strings.Repeat("a", 500), "")

	s := trimTestServer(t, st, MemoryLimits{MaxMessages: 2, MaxChars: 10})
	if err := s.trimHistory(context.Background(), sess.ID); err != nil {
		t.Fatalf("trimHistory: %v", err)
	}
	active, err := st.GetActiveMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	// The old turn is gone; the newest turn stays whole even though it alone
	// exceeds both caps.
	if len(active) != 2 || active[0].Content != "new question" || !strings.HasPrefix(active[1].Content, "aaa") {
		t.Fatalf("active window = %d messages (%q...), want the whole newest turn", len(active), active[0].Content)
	}
}

func TestTrimHistoryNoLimitsIsNoOp(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sess := &store.Session{Source: SessionSource, Provider: "p", Model: "m"}
	if err := st.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	appendTrimTurn(t, st, sess.ID, "u1", "a1", "")
	appendTrimTurn(t, st, sess.ID, "u2", "a2", "")

	s := trimTestServer(t, st, MemoryLimits{})
	if err := s.trimHistory(context.Background(), sess.ID); err != nil {
		t.Fatalf("trimHistory: %v", err)
	}
	active, _ := st.GetActiveMessages(context.Background(), sess.ID)
	if len(active) != 4 {
		t.Fatalf("active = %d, want 4 untouched", len(active))
	}
}
