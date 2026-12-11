package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// seedWebConv inserts one webui session for the given sessions.source column
// value and external-chat client, with external chat id
// "<client>|<guest>|<conv>" (source and client differ in production: the web
// UI runs through the MCP pipeline, so source="mcp" but client="webui").
func seedWebConv(t *testing.T, s *Store, source, client, guest, conv, title string, roles ...string) string {
	t.Helper()
	ctx := context.Background()
	sess := &Session{
		Source:         source,
		ExternalChatID: client + "|" + guest + "|" + conv,
		Title:          title,
		Provider:       "test",
		Model:          "test",
	}
	if err := s.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for _, role := range roles {
		if err := s.AppendMessage(ctx, &Message{SessionID: sess.ID, Role: role, Content: role + " says hi"}); err != nil {
			t.Fatalf("AppendMessage(%s): %v", role, err)
		}
	}
	return sess.ID
}

// stampWebConv pins a session's created_at/updated_at so ordering is exact.
func stampWebConv(t *testing.T, s *Store, id string, at time.Time) {
	t.Helper()
	if _, err := s.db.Exec(
		`UPDATE sessions SET created_at = ?, updated_at = ? WHERE id = ?`,
		formatDBTime(at), formatDBTime(at), id); err != nil {
		t.Fatalf("stamp session: %v", err)
	}
}

func TestListWebConversationsOrderingAndIsolation(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	oldID := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_old", "Old chat", "user", "assistant")
	newID := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_new", "New chat", "user", "assistant")
	otherID := seedWebConv(t, s, "mcp", "webui", "a_two", "conv_other", "Other visitor", "user")
	archivedID := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_archived", "Archived", "user")
	assistantOnlyID := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_no_user", "No user message", "assistant")
	stampWebConv(t, s, oldID, base)
	stampWebConv(t, s, newID, base.Add(time.Hour))
	stampWebConv(t, s, otherID, base.Add(2*time.Hour))
	stampWebConv(t, s, archivedID, base.Add(3*time.Hour))
	stampWebConv(t, s, assistantOnlyID, base.Add(4*time.Hour))
	if _, err := s.ArchiveSession(ctx, archivedID, base.Add(5*time.Hour)); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}

	got, err := s.ListWebConversations(ctx, "mcp", "webui", "a_one", 50)
	if err != nil {
		t.Fatalf("ListWebConversations: %v", err)
	}
	if len(got) != 2 || got[0].ID != "conv_new" || got[1].ID != "conv_old" {
		t.Fatalf("visitor a_one conversations = %+v, want [conv_new conv_old] (archived and user-less rows excluded)", got)
	}
	if got[0].Title != "New chat" || !got[0].UpdatedAt.Equal(base.Add(time.Hour)) {
		t.Fatalf("conv_new title/updated = %q/%v", got[0].Title, got[0].UpdatedAt)
	}

	got, err = s.ListWebConversations(ctx, "mcp", "webui", "a_two", 50)
	if err != nil {
		t.Fatalf("ListWebConversations(a_two): %v", err)
	}
	if len(got) != 1 || got[0].ID != "conv_other" {
		t.Fatalf("visitor a_two conversations = %+v, want [conv_other]", got)
	}

	got, err = s.ListWebConversations(ctx, "mcp", "webui", "a_unknown", 50)
	if err != nil {
		t.Fatalf("ListWebConversations(unknown): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("unknown visitor conversations = %+v, want none", got)
	}
}

func TestListWebConversationsIdleResetCollapsesToNewestSession(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	first := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_dup", "First title", "user")
	second := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_dup", "Second title", "user")
	stampWebConv(t, s, first, base)
	stampWebConv(t, s, second, base.Add(time.Hour))

	got, err := s.ListWebConversations(ctx, "mcp", "webui", "a_one", 50)
	if err != nil {
		t.Fatalf("ListWebConversations: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("conversations = %d rows, want 1 (one per conversation id)", len(got))
	}
	if got[0].ID != "conv_dup" || got[0].Title != "Second title" || !got[0].UpdatedAt.Equal(base.Add(time.Hour)) {
		t.Fatalf("collapsed row = %+v, want the newest session of conv_dup", got[0])
	}
}

func TestListWebConversationsLimit(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 55; i++ {
		id := seedWebConv(t, s, "mcp", "webui", "a_one", fmt.Sprintf("conv_%02d", i), "chat", "user")
		stampWebConv(t, s, id, base.Add(time.Duration(i)*time.Minute))
	}
	got, err := s.ListWebConversations(ctx, "mcp", "webui", "a_one", 50)
	if err != nil {
		t.Fatalf("ListWebConversations: %v", err)
	}
	if len(got) != 50 {
		t.Fatalf("conversations = %d, want the 50 newest", len(got))
	}
	if !got[0].UpdatedAt.Equal(base.Add(54 * time.Minute)) {
		t.Fatalf("first row updated = %v, want the newest conversation", got[0].UpdatedAt)
	}
}

func TestGetWebConversationOwnership(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sessID := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_secret", "Secret", "user", "tool", "assistant", "summary")

	sess, msgs, err := s.GetWebConversation(ctx, "mcp", "webui", "a_owner", "conv_secret")
	if err != nil {
		t.Fatalf("owner lookup: %v", err)
	}
	if sess.ID != sessID {
		t.Fatalf("session id = %q, want %q", sess.ID, sessID)
	}
	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want 4 (all roles; callers filter)", len(msgs))
	}
	for i, m := range msgs {
		if m.Seq != i+1 {
			t.Fatalf("message %d seq = %d, want %d (seq order)", i, m.Seq, i+1)
		}
	}

	if _, _, err := s.GetWebConversation(ctx, "mcp", "webui", "a_other", "conv_secret"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign visitor err = %v, want ErrNotFound", err)
	}
	if _, _, err := s.GetWebConversation(ctx, "mcp", "webui", "a_owner", "conv_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing conversation err = %v, want ErrNotFound", err)
	}
}

func TestWebConversationArchiveUnarchiveAndDelete(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	s1 := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_multi", "Old reset", "user", "assistant")
	s2 := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_multi", "Latest reset", "user", "assistant")
	other := seedWebConv(t, s, "mcp", "webui", "a_other", "conv_multi", "Other owner", "user")
	stampWebConv(t, s, s1, base)
	stampWebConv(t, s, s2, base.Add(time.Hour))

	archAt := base.Add(2 * time.Hour)
	gotAt, err := s.SetWebConversationArchived(ctx, "mcp", "webui", "a_owner", "conv_multi", true, archAt)
	if err != nil || gotAt == nil || !gotAt.Equal(archAt) {
		t.Fatalf("archive = (%v, %v), want %v", gotAt, err, archAt)
	}
	// Active list omits it; archived list returns it with archived_at.
	active, err := s.ListWebConversations(ctx, "mcp", "webui", "a_owner", 50)
	if err != nil || len(active) != 0 {
		t.Fatalf("active after archive = %+v, err=%v", active, err)
	}
	archived, err := s.ListWebConversationsFiltered(ctx, "mcp", "webui", "a_owner", WebConversationsArchived, 50)
	if err != nil || len(archived) != 1 || archived[0].ID != "conv_multi" || archived[0].ArchivedAt == nil {
		t.Fatalf("archived list = %+v, err=%v", archived, err)
	}
	// Unarchive restores it to active and clears archived_at across all session rows.
	gotAt, err = s.SetWebConversationArchived(ctx, "mcp", "webui", "a_owner", "conv_multi", false, time.Time{})
	if err != nil || gotAt != nil {
		t.Fatalf("unarchive = (%v, %v), want (nil, nil)", gotAt, err)
	}
	active, err = s.ListWebConversations(ctx, "mcp", "webui", "a_owner", 50)
	if err != nil || len(active) != 1 || active[0].ID != "conv_multi" {
		t.Fatalf("active after unarchive = %+v, err=%v", active, err)
	}
	// Ownership enforced on both archive and delete.
	if _, err := s.SetWebConversationArchived(ctx, "mcp", "webui", "a_stranger", "conv_multi", true, archAt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stranger archive err = %v, want ErrNotFound", err)
	}
	if err := s.DeleteWebConversation(ctx, "mcp", "webui", "a_stranger", "conv_multi"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stranger delete err = %v, want ErrNotFound", err)
	}
	// Delete removes all session rows of the conversation for a_owner while keeping a_other.
	if err := s.DeleteWebConversation(ctx, "mcp", "webui", "a_owner", "conv_multi"); err != nil {
		t.Fatalf("DeleteWebConversation: %v", err)
	}
	if _, _, err := s.GetWebConversation(ctx, "mcp", "webui", "a_owner", "conv_multi"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after delete = %v, want ErrNotFound", err)
	}
	if _, _, err := s.GetWebConversation(ctx, "mcp", "webui", "a_other", "conv_multi"); err != nil {
		t.Fatalf("other owner row should remain intact: %v", err)
	}
	_ = other
}
