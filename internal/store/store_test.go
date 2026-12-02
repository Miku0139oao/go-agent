package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openTestStore opens a private in-memory store wired up for cleanup.
func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testTime() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

func mustCreateSession(t *testing.T, s *Store, source string) *Session {
	t.Helper()
	sess := &Session{Source: source, Provider: "openai", Model: "gpt-4o"}
	if err := s.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return sess
}

func mustAppend(t *testing.T, s *Store, sessionID, role, content string) *Message {
	t.Helper()
	msg := &Message{SessionID: sessionID, Role: role, Content: content}
	if err := s.AppendMessage(context.Background(), msg); err != nil {
		t.Fatalf("AppendMessage(%q): %v", content, err)
	}
	return msg
}

func TestOpenMemory(t *testing.T) {
	s := openTestStore(t)

	var fk int
	if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("foreign_keys pragma: %v", err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys = %d, want 1", fk)
	}
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("journal_mode pragma: %v", err)
	}
	if mode != "memory" {
		t.Fatalf("journal_mode = %q, want memory", mode)
	}
	for _, name := range []string{"sessions", "messages", "messages_fts", "cron_jobs", "cron_runs"} {
		var n int
		if err := s.db.QueryRow(
			`SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = ?`, name,
		).Scan(&n); err != nil {
			t.Fatalf("lookup %s: %v", name, err)
		}
		if n != 1 {
			t.Fatalf("table %s missing", name)
		}
	}

	// Separate in-memory stores must not share data.
	other := openTestStore(t)
	mustCreateSession(t, s, "cli")
	sessions, err := other.ListSessions(context.Background(), 10, 0)
	if err != nil {
		t.Fatalf("ListSessions on other store: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("in-memory stores share data: %d sessions", len(sessions))
	}

	// An empty path is also in-memory.
	s3, err := Open("")
	if err != nil {
		t.Fatalf("Open(\"\"): %v", err)
	}
	if err := s3.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s3.Close(); err != nil {
		t.Fatalf("second Close should be nil: %v", err)
	}
}

func TestOpenFileWALAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open file: %v", err)
	}
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}

	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	sess.Title = "persisted"
	msg := mustAppend(t, s, sess.ID, "user", "hello across restarts")
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	got, err := reopened.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession after reopen: %v", err)
	}
	if got.Provider != "openai" || got.Model != "gpt-4o" {
		t.Fatalf("session after reopen = %+v", got)
	}
	msgs, err := reopened.GetActiveMessages(ctx, sess.ID)
	if err != nil || len(msgs) != 1 || msgs[0].ID != msg.ID {
		t.Fatalf("messages after reopen = %+v, %v", msgs, err)
	}
	hits, err := reopened.SearchMessages(ctx, "restarts", "", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("search after reopen = %+v, %v", hits, err)
	}
}

func TestSessionCRUD(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := testTime().Add(-2 * time.Hour)

	sess := &Session{
		Source:     "cli",
		Provider:   "openai",
		Model:      "gpt-4o",
		WorkingDir: `C:\work\project`,
		CreatedAt:  base,
		UpdatedAt:  base.Add(time.Minute),
	}
	if err := s.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.ID == "" {
		t.Fatal("CreateSession did not assign an ID")
	}

	got, err := s.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.Source != "cli" || got.WorkingDir != `C:\work\project` {
		t.Fatalf("session = %+v", got)
	}
	if !got.CreatedAt.Equal(base) || !got.UpdatedAt.Equal(base.Add(time.Minute)) {
		t.Fatalf("timestamps not round-tripped: %v / %v", got.CreatedAt, got.UpdatedAt)
	}

	if _, err := s.GetSession(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session error = %v, want ErrNotFound", err)
	}
	if _, err := s.GetSession(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty id error = %v, want ErrNotFound", err)
	}

	if err := s.UpdateSession(ctx, sess.ID, "New title", "", "gpt-5"); err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}
	got, err = s.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession after update: %v", err)
	}
	if got.Title != "New title" || got.Model != "gpt-5" {
		t.Fatalf("update not applied: %+v", got)
	}
	if got.Provider != "openai" {
		t.Fatalf("empty provider argument should not clear provider: %q", got.Provider)
	}
	if got.UpdatedAt.Before(base.Add(time.Minute)) {
		t.Fatalf("updated_at went backwards: %v", got.UpdatedAt)
	}
	if err := s.UpdateSession(ctx, "missing", "x", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateSession missing = %v", err)
	}

	for _, usage := range [][3]int{{10, 20, 30}, {5, 1, 2}} {
		if err := s.AddTokenUsage(ctx, sess.ID, usage[0], usage[1], usage[2]); err != nil {
			t.Fatalf("AddTokenUsage: %v", err)
		}
	}
	got, _ = s.GetSession(ctx, sess.ID)
	if got.InputTokens != 15 || got.OutputTokens != 21 || got.CacheReadTokens != 32 {
		t.Fatalf("token usage = %+v", got)
	}
	if err := s.AddTokenUsage(ctx, "missing", 1, 1, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AddTokenUsage missing = %v", err)
	}

	if err := s.CreateSession(ctx, nil); err == nil {
		t.Fatal("CreateSession(nil) should fail")
	}
	if err := s.CreateSession(ctx, &Session{ID: sess.ID, Source: "cli", Provider: "x", Model: "y"}); err == nil {
		t.Fatal("duplicate ID should fail")
	}
	// An empty source defaults to "cli".
	anon := &Session{Provider: "openai", Model: "gpt-4o"}
	if err := s.CreateSession(ctx, anon); err != nil {
		t.Fatalf("CreateSession anon: %v", err)
	}
	if anon.Source != "cli" {
		t.Fatalf("source = %q, want cli", anon.Source)
	}

	mustAppend(t, s, sess.ID, "user", "will be deleted")
	if err := s.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := s.GetSession(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted session still readable: %v", err)
	}
	msgs, err := s.GetAllMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetAllMessages after delete: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("cascade left %d messages", len(msgs))
	}
	if err := s.DeleteSession(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteSession = %v", err)
	}
}

func TestSessionListing(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := testTime().Add(-10 * time.Hour)

	var created []*Session
	for i := 0; i < 3; i++ {
		sess := &Session{
			Source:    "cli",
			Provider:  "openai",
			Model:     "gpt-4o",
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
			UpdatedAt: base.Add(time.Duration(i) * time.Minute),
		}
		if err := s.CreateSession(ctx, sess); err != nil {
			t.Fatalf("CreateSession %d: %v", i, err)
		}
		created = append(created, sess)
	}

	list, err := s.ListSessions(ctx, 10, 0)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(list) != 3 || list[0].ID != created[2].ID || list[2].ID != created[0].ID {
		t.Fatalf("order = %v", sessionIDs(list))
	}

	list, _ = s.ListSessions(ctx, 2, 0)
	if len(list) != 2 || list[0].ID != created[2].ID || list[1].ID != created[1].ID {
		t.Fatalf("limit order = %v", sessionIDs(list))
	}
	list, _ = s.ListSessions(ctx, 2, 2)
	if len(list) != 1 || list[0].ID != created[0].ID {
		t.Fatalf("offset order = %v", sessionIDs(list))
	}
	list, _ = s.ListSessions(ctx, -1, -5)
	if len(list) != 3 {
		t.Fatalf("default limit returned %d", len(list))
	}

	// Updating the oldest session moves it to the front.
	if err := s.UpdateSession(ctx, created[0].ID, "bumped", "", ""); err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}
	list, _ = s.ListSessions(ctx, 10, 0)
	if len(list) != 3 || list[0].ID != created[0].ID {
		t.Fatalf("after update order = %v", sessionIDs(list))
	}

	empty := openTestStore(t)
	list, err = empty.ListSessions(ctx, 10, 0)
	if err != nil || len(list) != 0 {
		t.Fatalf("empty list = %v, %v", list, err)
	}
}

func sessionIDs(sessions []*Session) []string {
	ids := make([]string, len(sessions))
	for i, sess := range sessions {
		ids[i] = sess.ID
	}
	return ids
}

func TestFindLatestSessionByExternalChat(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := testTime().Add(-4 * time.Hour)

	older := &Session{
		Source: "discord", ExternalChatID: "chat-9",
		Provider: "openai", Model: "gpt-4o",
		CreatedAt: base, UpdatedAt: base,
	}
	newer := &Session{
		Source: "discord", ExternalChatID: "chat-9",
		Provider: "openai", Model: "gpt-4o",
		CreatedAt: base, UpdatedAt: base.Add(time.Hour),
	}
	otherChat := &Session{
		Source: "discord", ExternalChatID: "chat-other",
		Provider: "openai", Model: "gpt-4o",
		CreatedAt: base.Add(2 * time.Hour), UpdatedAt: base.Add(2 * time.Hour),
	}
	for _, sess := range []*Session{older, newer, otherChat} {
		if err := s.CreateSession(ctx, sess); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
	}

	found, err := s.FindLatestSessionByExternalChat(ctx, "discord", "chat-9")
	if err != nil {
		t.Fatalf("FindLatest: %v", err)
	}
	if found.ID != newer.ID {
		t.Fatalf("found %s, want newest %s", found.ID, newer.ID)
	}
	if _, err := s.FindLatestSessionByExternalChat(ctx, "whatsapp", "chat-9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong source error = %v", err)
	}
	if _, err := s.FindLatestSessionByExternalChat(ctx, "discord", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty chat error = %v", err)
	}
	if _, err := s.FindLatestSessionByExternalChat(ctx, "discord", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown chat error = %v", err)
	}
}

func TestDeleteSessionsByExternalChat(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := testTime()

	create := func(source, chat string, at time.Time) *Session {
		sess := &Session{
			Source: source, ExternalChatID: chat,
			Provider: "openai", Model: "gpt-4o",
			CreatedAt: at, UpdatedAt: at,
		}
		if err := s.CreateSession(ctx, sess); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		return sess
	}
	first := create("discord", "chat-9", base)
	second := create("discord", "chat-9", base.Add(time.Minute))
	otherChat := create("discord", "chat-other", base)
	otherSource := create("whatsapp", "chat-9", base)
	for _, sess := range []*Session{first, second} {
		if err := s.AppendMessage(ctx, &Message{SessionID: sess.ID, Role: "user", Content: "hello"}); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	// Subagent job rows carry child output but have no foreign key; the chat
	// purge must remove them explicitly and leave other chats' jobs alone.
	if err := s.CreateSubagentJob(ctx, &SubagentJob{
		ID: "job-doomed", SessionID: first.ID, Goal: "x", Status: "succeeded", CreatedAt: base, UpdatedAt: base,
	}); err != nil {
		t.Fatalf("CreateSubagentJob: %v", err)
	}
	if err := s.CreateSubagentJob(ctx, &SubagentJob{
		ID: "job-kept", SessionID: otherChat.ID, Goal: "x", Status: "succeeded", CreatedAt: base, UpdatedAt: base,
	}); err != nil {
		t.Fatalf("CreateSubagentJob: %v", err)
	}

	n, err := s.DeleteSessionsByExternalChat(ctx, "discord", "chat-9")
	if err != nil || n != 2 {
		t.Fatalf("DeleteSessionsByExternalChat = %d, %v; want 2", n, err)
	}
	for _, gone := range []*Session{first, second} {
		if _, err := s.GetSession(ctx, gone.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("session %s still present: %v", gone.ID, err)
		}
		if msgs, err := s.GetAllMessages(ctx, gone.ID); err != nil || len(msgs) != 0 {
			t.Fatalf("messages of %s survived: %d, %v", gone.ID, len(msgs), err)
		}
	}
	for _, kept := range []*Session{otherChat, otherSource} {
		if _, err := s.GetSession(ctx, kept.ID); err != nil {
			t.Fatalf("session %s was deleted: %v", kept.ID, err)
		}
	}
	if jobs, err := s.ListSubagentJobs(ctx, first.ID, 10); err != nil || len(jobs) != 0 {
		t.Fatalf("subagent jobs of the cleared chat survived: %d, %v", len(jobs), err)
	}
	if jobs, err := s.ListSubagentJobs(ctx, otherChat.ID, 10); err != nil || len(jobs) != 1 {
		t.Fatalf("subagent job of another chat = %d, %v; want 1", len(jobs), err)
	}
	if n, err := s.DeleteSessionsByExternalChat(ctx, "discord", "chat-9"); err != nil || n != 0 {
		t.Fatalf("second delete = %d, %v; want 0", n, err)
	}
	if n, err := s.DeleteSessionsByExternalChat(ctx, "", "chat-9"); err != nil || n != 0 {
		t.Fatalf("empty source delete = %d, %v; want 0", n, err)
	}
	if n, err := s.DeleteSessionsByExternalChat(ctx, "discord", "  "); err != nil || n != 0 {
		t.Fatalf("blank chat delete = %d, %v; want 0", n, err)
	}
}

func TestAppendAndQueryMessages(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	before, _ := s.GetSession(ctx, sess.ID)

	m1 := mustAppend(t, s, sess.ID, "user", "hello")
	if m1.Seq != 1 || m1.ID == 0 || m1.CreatedAt.IsZero() {
		t.Fatalf("first message = %+v", m1)
	}
	m2 := mustAppend(t, s, sess.ID, "assistant", "hi there")
	if m2.Seq != 2 {
		t.Fatalf("second seq = %d", m2.Seq)
	}
	m3 := &Message{SessionID: sess.ID, Seq: 10, Role: "user", Content: "explicit seq"}
	if err := s.AppendMessage(ctx, m3); err != nil {
		t.Fatalf("explicit seq: %v", err)
	}
	if m3.Seq != 10 {
		t.Fatalf("explicit seq changed to %d", m3.Seq)
	}
	m4 := mustAppend(t, s, sess.ID, "assistant", "auto after explicit")
	if m4.Seq != 11 {
		t.Fatalf("auto seq after explicit = %d, want 11", m4.Seq)
	}
	m5 := &Message{
		SessionID:     sess.ID,
		Role:          "tool",
		Content:       "tool output",
		ToolCallsJSON: `[{"id":"call-1"}]`,
		ToolCallID:    "call-1",
		ToolName:      "terminal",
	}
	if err := s.AppendMessage(ctx, m5); err != nil {
		t.Fatalf("rich message: %v", err)
	}

	active, err := s.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	wantSeqs := []int{1, 2, 10, 11, 12}
	if len(active) != len(wantSeqs) {
		t.Fatalf("active count = %d", len(active))
	}
	for i, want := range wantSeqs {
		if active[i].Seq != want {
			t.Fatalf("active[%d].Seq = %d, want %d", i, active[i].Seq, want)
		}
	}
	last := active[4]
	if last.ToolCallsJSON != `[{"id":"call-1"}]` || last.ToolCallID != "call-1" || last.ToolName != "terminal" {
		t.Fatalf("tool fields = %+v", last)
	}

	all, err := s.GetAllMessages(ctx, sess.ID)
	if err != nil || len(all) != 5 {
		t.Fatalf("GetAllMessages = %d, %v", len(all), err)
	}

	after, _ := s.GetSession(ctx, sess.ID)
	if after.UpdatedAt.Before(before.UpdatedAt) {
		t.Fatalf("updated_at went backwards: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}

	// Sessions are isolated.
	other := mustCreateSession(t, s, "cli")
	mustAppend(t, s, other.ID, "user", "other session")
	active, _ = s.GetActiveMessages(ctx, sess.ID)
	if len(active) != 5 {
		t.Fatalf("cross-session leakage: %d messages", len(active))
	}

	if err := s.AppendMessage(ctx, nil); err == nil {
		t.Fatal("AppendMessage(nil) should fail")
	}
	if err := s.AppendMessage(ctx, &Message{Role: "user"}); err == nil {
		t.Fatal("message without session should fail")
	}
	if err := s.AppendMessage(ctx, &Message{SessionID: "missing", Role: "user", Content: "x"}); err == nil {
		t.Fatal("message for missing session should fail (FK)")
	}
}

func TestCompressMessages(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")

	msgs := make([]*Message, 0, 6)
	roles := []string{"user", "assistant"}
	for i := 0; i < 6; i++ {
		msgs = append(msgs, mustAppend(t, s, sess.ID, roles[i%2], fmt.Sprintf("message %d body", i+1)))
	}

	summary, err := s.CompressMessages(ctx, sess.ID, []int64{msgs[2].ID, msgs[3].ID}, "compressed middle summary", 3)
	if err != nil {
		t.Fatalf("CompressMessages: %v", err)
	}
	if summary.ID == 0 || summary.Role != "summary" || summary.Seq != 3 || summary.SessionID != sess.ID {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.Content != "compressed middle summary" || summary.CreatedAt.IsZero() {
		t.Fatalf("summary content/time = %+v", summary)
	}

	active, err := s.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	wantSeqs := []int{1, 2, 3, 5, 6}
	if len(active) != len(wantSeqs) {
		t.Fatalf("active count = %d (%v)", len(active), messageSeqs(active))
	}
	for i, want := range wantSeqs {
		if active[i].Seq != want {
			t.Fatalf("active seqs = %v, want %v", messageSeqs(active), wantSeqs)
		}
	}
	if active[2].ID != summary.ID || active[2].Role != "summary" {
		t.Fatalf("summary not spliced between head and tail: %+v", active[2])
	}
	if active[3].ID != msgs[4].ID {
		t.Fatalf("tail shifted: %+v", active[3])
	}

	all, err := s.GetAllMessages(ctx, sess.ID)
	if err != nil || len(all) != 7 {
		t.Fatalf("GetAllMessages = %d, %v", len(all), err)
	}
	compressed := map[int64]bool{}
	for _, msg := range all {
		if msg.IsCompressed {
			compressed[msg.ID] = true
		}
	}
	if !compressed[msgs[2].ID] || !compressed[msgs[3].ID] || len(compressed) != 2 {
		t.Fatalf("compressed set = %v", compressed)
	}
	for _, msg := range all {
		if msg.ID == summary.ID && msg.IsCompressed {
			t.Fatal("summary must stay active")
		}
	}

	// Both the summary and the compressed originals remain searchable.
	hits, err := s.SearchMessages(ctx, "compressed middle summary", "", 10)
	if err != nil || len(hits) != 1 || hits[0].MessageID != summary.ID {
		t.Fatalf("summary search = %+v, %v", hits, err)
	}
	hits, err = s.SearchMessages(ctx, "message 3 body", "", 10)
	if err != nil || len(hits) != 1 || hits[0].MessageID != msgs[2].ID {
		t.Fatalf("compressed message search = %+v, %v", hits, err)
	}
}

func messageSeqs(msgs []*Message) []int {
	seqs := make([]int, len(msgs))
	for i, msg := range msgs {
		seqs[i] = msg.Seq
	}
	return seqs
}

func TestCompressMessagesDerivedSeqAndErrors(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	t.Run("derives min seq from ids", func(t *testing.T) {
		sess := mustCreateSession(t, s, "cli")
		var msgs []*Message
		for i := 0; i < 4; i++ {
			msgs = append(msgs, mustAppend(t, s, sess.ID, "user", fmt.Sprintf("m%d", i+1)))
		}
		summary, err := s.CompressMessages(ctx, sess.ID, []int64{msgs[1].ID, msgs[2].ID}, "sum", 0)
		if err != nil {
			t.Fatalf("CompressMessages: %v", err)
		}
		if summary.Seq != 2 {
			t.Fatalf("derived seq = %d, want 2", summary.Seq)
		}
		active, _ := s.GetActiveMessages(ctx, sess.ID)
		if got := messageSeqs(active); len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 4 {
			t.Fatalf("active seqs = %v", got)
		}
		if active[1].ID != summary.ID {
			t.Fatalf("summary not at derived position: %+v", active[1])
		}
	})

	t.Run("no ids appends at the end", func(t *testing.T) {
		sess := mustCreateSession(t, s, "cli")
		mustAppend(t, s, sess.ID, "user", "a")
		mustAppend(t, s, sess.ID, "assistant", "b")
		summary, err := s.CompressMessages(ctx, sess.ID, nil, "whole summary", 0)
		if err != nil {
			t.Fatalf("CompressMessages: %v", err)
		}
		if summary.Seq != 3 {
			t.Fatalf("seq = %d, want 3", summary.Seq)
		}
	})

	t.Run("empty session still gets a summary", func(t *testing.T) {
		sess := mustCreateSession(t, s, "cli")
		summary, err := s.CompressMessages(ctx, sess.ID, nil, "empty summary", 0)
		if err != nil {
			t.Fatalf("CompressMessages: %v", err)
		}
		if summary.Seq != 1 {
			t.Fatalf("seq = %d, want 1", summary.Seq)
		}
	})

	t.Run("duplicate ids are deduped", func(t *testing.T) {
		sess := mustCreateSession(t, s, "cli")
		m1 := mustAppend(t, s, sess.ID, "user", "one")
		mustAppend(t, s, sess.ID, "assistant", "two")
		if _, err := s.CompressMessages(ctx, sess.ID, []int64{m1.ID, m1.ID}, "dedup", 0); err != nil {
			t.Fatalf("CompressMessages: %v", err)
		}
		active, _ := s.GetActiveMessages(ctx, sess.ID)
		if len(active) != 2 {
			t.Fatalf("active = %v", messageSeqs(active))
		}
	})

	t.Run("unknown ids abort atomically", func(t *testing.T) {
		sess := mustCreateSession(t, s, "cli")
		for i := 0; i < 3; i++ {
			mustAppend(t, s, sess.ID, "user", fmt.Sprintf("keep %d", i))
		}
		_, err := s.CompressMessages(ctx, sess.ID, []int64{999999}, "should not exist", 0)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("error = %v, want ErrNotFound", err)
		}
		all, _ := s.GetAllMessages(ctx, sess.ID)
		if len(all) != 3 {
			t.Fatalf("summary inserted despite failure: %d messages", len(all))
		}
		for _, msg := range all {
			if msg.IsCompressed {
				t.Fatal("message compressed despite failure")
			}
		}
	})

	t.Run("foreign session ids abort atomically", func(t *testing.T) {
		a := mustCreateSession(t, s, "cli")
		b := mustCreateSession(t, s, "cli")
		am := mustAppend(t, s, a.ID, "user", "a")
		bm := mustAppend(t, s, b.ID, "user", "b")
		if _, err := s.CompressMessages(ctx, a.ID, []int64{bm.ID}, "nope", 0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("error = %v, want ErrNotFound", err)
		}
		allA, _ := s.GetAllMessages(ctx, a.ID)
		allB, _ := s.GetAllMessages(ctx, b.ID)
		if len(allA) != 1 || len(allB) != 1 {
			t.Fatalf("transactions leaked: a=%d b=%d", len(allA), len(allB))
		}
		if allA[0].ID != am.ID || allB[0].ID != bm.ID || allB[0].IsCompressed {
			t.Fatalf("messages changed: a=%+v b=%+v", allA[0], allB[0])
		}
	})

	t.Run("empty session id rejected", func(t *testing.T) {
		if _, err := s.CompressMessages(ctx, "", nil, "x", 0); err == nil {
			t.Fatal("empty session id should fail")
		}
	})
}

func TestDeleteLastTurn(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")

	firstUser := mustAppend(t, s, sess.ID, "user", "first question")
	firstAnswer := mustAppend(t, s, sess.ID, "assistant", "first answer")
	before, _ := s.GetSession(ctx, sess.ID)

	// Second turn: user prompt, assistant tool call, tool result, final answer.
	userMsg := mustAppend(t, s, sess.ID, "user", "second question")
	toolCall := &Message{
		SessionID:     sess.ID,
		Role:          "assistant",
		Content:       "let me check",
		ToolCallsJSON: `[{"id":"call-1","name":"terminal"}]`,
	}
	if err := s.AppendMessage(ctx, toolCall); err != nil {
		t.Fatalf("append tool call: %v", err)
	}
	toolResult := &Message{
		SessionID:  sess.ID,
		Role:       "tool",
		Content:    "terminal output",
		ToolCallID: "call-1",
		ToolName:   "terminal",
	}
	if err := s.AppendMessage(ctx, toolResult); err != nil {
		t.Fatalf("append tool result: %v", err)
	}
	finalAnswer := mustAppend(t, s, sess.ID, "assistant", "final answer")

	// A third user message would become the "latest" turn, so delete only
	// after confirming the full second turn is what goes.
	removedPrompt, removedCount, err := s.DeleteLastTurn(ctx, sess.ID)
	if err != nil {
		t.Fatalf("DeleteLastTurn: %v", err)
	}
	if removedPrompt != "second question" {
		t.Fatalf("removed prompt = %q", removedPrompt)
	}
	if removedCount != 4 {
		t.Fatalf("removed count = %d, want 4", removedCount)
	}

	all, err := s.GetAllMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	if len(all) != 2 || all[0].ID != firstUser.ID || all[1].ID != firstAnswer.ID {
		t.Fatalf("remaining messages = %+v", all)
	}
	for _, msg := range all {
		if msg.ID == userMsg.ID || msg.ID == finalAnswer.ID || msg.ID == toolCall.ID || msg.ID == toolResult.ID {
			t.Fatalf("deleted turn message survived: %+v", msg)
		}
	}
	active, _ := s.GetActiveMessages(ctx, sess.ID)
	if len(active) != 2 {
		t.Fatalf("active messages = %v", messageSeqs(active))
	}

	// The deleted messages are gone from the FTS index too.
	if hits, err := s.SearchMessages(ctx, "second", "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("deleted turn still searchable: %+v, %v", hits, err)
	}
	if hits, err := s.SearchMessages(ctx, "terminal output", "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("deleted tool result still searchable: %+v, %v", hits, err)
	}
	if hits, err := s.SearchMessages(ctx, "first answer", "", 10); err != nil || len(hits) != 1 || hits[0].MessageID != firstAnswer.ID {
		t.Fatalf("earlier turn lost from FTS: %+v, %v", hits, err)
	}

	// updated_at moved forward.
	after, _ := s.GetSession(ctx, sess.ID)
	if after.UpdatedAt.Before(before.UpdatedAt) {
		t.Fatalf("updated_at went backwards: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}

	// The remaining first turn is now the last turn.
	removedPrompt, removedCount, err = s.DeleteLastTurn(ctx, sess.ID)
	if err != nil {
		t.Fatalf("second DeleteLastTurn: %v", err)
	}
	if removedPrompt != "first question" || removedCount != 2 {
		t.Fatalf("second removal = %q, %d", removedPrompt, removedCount)
	}
	if all, _ := s.GetAllMessages(ctx, sess.ID); len(all) != 0 {
		t.Fatalf("session should be empty, has %d messages", len(all))
	}

	if _, _, err := s.DeleteLastTurn(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty session error = %v, want ErrNotFound", err)
	}
	if _, _, err := s.DeleteLastTurn(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty id error = %v, want ErrNotFound", err)
	}
	if _, _, err := s.DeleteLastTurn(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session error = %v, want ErrNotFound", err)
	}

	// A session with no user messages has no turn to delete.
	assistantOnly := mustCreateSession(t, s, "cli")
	mustAppend(t, s, assistantOnly.ID, "assistant", "orphan assistant message")
	if _, _, err := s.DeleteLastTurn(ctx, assistantOnly.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("assistant-only error = %v, want ErrNotFound", err)
	}
	if all, _ := s.GetAllMessages(ctx, assistantOnly.ID); len(all) != 1 {
		t.Fatalf("assistant-only messages changed: %d", len(all))
	}
}

func TestDeleteLastTurnKeepsCompressedHistory(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")

	oldUser := mustAppend(t, s, sess.ID, "user", "old question")
	oldAnswer := mustAppend(t, s, sess.ID, "assistant", "old answer")
	summary, err := s.CompressMessages(ctx, sess.ID, []int64{oldUser.ID, oldAnswer.ID}, "summary of the old turn", 0)
	if err != nil {
		t.Fatalf("CompressMessages: %v", err)
	}

	newUser := mustAppend(t, s, sess.ID, "user", "new question")
	newAnswer := mustAppend(t, s, sess.ID, "assistant", "new answer")

	removedPrompt, removedCount, err := s.DeleteLastTurn(ctx, sess.ID)
	if err != nil {
		t.Fatalf("DeleteLastTurn: %v", err)
	}
	if removedPrompt != "new question" || removedCount != 2 {
		t.Fatalf("removed = %q, %d, want new question, 2", removedPrompt, removedCount)
	}

	// Compressed originals and the summary survive.
	all, err := s.GetAllMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("remaining messages = %d (%+v)", len(all), all)
	}
	var sawOldUser, sawOldAnswer, sawSummary bool
	for _, msg := range all {
		switch msg.ID {
		case oldUser.ID:
			sawOldUser = true
		case oldAnswer.ID:
			sawOldAnswer = true
		case summary.ID:
			sawSummary = true
			if msg.Role != "summary" || msg.IsCompressed {
				t.Fatalf("summary damaged: %+v", msg)
			}
		}
		if msg.ID == newUser.ID || msg.ID == newAnswer.ID {
			t.Fatalf("new turn survived deletion: %+v", msg)
		}
	}
	if !sawOldUser || !sawOldAnswer || !sawSummary {
		t.Fatalf("compressed history lost: user=%v answer=%v summary=%v", sawOldUser, sawOldAnswer, sawSummary)
	}

	active, err := s.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(active) != 1 || active[0].ID != summary.ID {
		t.Fatalf("active messages = %+v", active)
	}

	// Compressed content is still searchable.
	if hits, err := s.SearchMessages(ctx, "old answer", "", 10); err != nil || len(hits) != 1 {
		t.Fatalf("compressed search = %+v, %v", hits, err)
	}
	if hits, err := s.SearchMessages(ctx, "new answer", "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("deleted answer search = %+v, %v", hits, err)
	}
}

func TestDeleteLastTurnDoesNotCrossSummaryBoundary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")

	// Head user/assistant stay uncompressed; middle gets compressed into summary.
	mustAppend(t, s, sess.ID, "user", "retained head question")
	mustAppend(t, s, sess.ID, "assistant", "retained head answer")
	midUser := mustAppend(t, s, sess.ID, "user", "middle question")
	midAns := mustAppend(t, s, sess.ID, "assistant", "middle answer")
	summary, err := s.CompressMessages(ctx, sess.ID, []int64{midUser.ID, midAns.ID}, "middle summary", midUser.Seq)
	if err != nil {
		t.Fatalf("CompressMessages: %v", err)
	}

	// No user message exists after summary: DeleteLastTurn must return ErrNotFound
	// rather than jumping backward across the summary and deleting it.
	if _, _, err := s.DeleteLastTurn(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteLastTurn across summary boundary = %v, want ErrNotFound", err)
	}
	active, err := s.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	foundSummary := false
	for _, m := range active {
		if m.ID == summary.ID {
			foundSummary = true
		}
	}
	if !foundSummary {
		t.Fatalf("summary was deleted by DeleteLastTurn: %+v", active)
	}
}

func TestSearchMessages(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	math := &Session{Source: "cli", Title: "Math notes", Provider: "openai", Model: "gpt-4o"}
	if err := s.CreateSession(ctx, math); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	quickMath := mustAppend(t, s, math.ID, "user", "The quick brown fox jumps over the lazy dog")
	cpp := mustAppend(t, s, math.ID, "assistant", "C++ is a compiled programming language")
	chinese := mustAppend(t, s, math.ID, "user", "今天天氣很好，我們去公園散步吧")
	dashed := mustAppend(t, s, math.ID, "assistant", "foo-bar baz qux")

	discord := &Session{Source: "discord", Title: "Discord chat", Provider: "openai", Model: "gpt-4o"}
	if err := s.CreateSession(ctx, discord); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	quickDiscord := mustAppend(t, s, discord.ID, "user", "quick reply from discord")

	hits, err := s.SearchMessages(ctx, "quick", "", 10)
	if err != nil {
		t.Fatalf("search quick: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("quick hits = %d (%+v)", len(hits), hits)
	}
	ids := map[int64]SearchHit{}
	for _, hit := range hits {
		ids[hit.MessageID] = hit
	}
	if _, ok := ids[quickMath.ID]; !ok {
		t.Fatalf("missing math hit: %+v", hits)
	}
	if _, ok := ids[quickDiscord.ID]; !ok {
		t.Fatalf("missing discord hit: %+v", hits)
	}
	hit := ids[quickMath.ID]
	if hit.SessionTitle != "Math notes" || hit.Source != "cli" || hit.Role != "user" {
		t.Fatalf("hit metadata = %+v", hit)
	}
	if !containsFold(hit.Snippet, "quick") || !containsFold(hit.Snippet, "[") || !containsFold(hit.Snippet, "]") {
		t.Fatalf("snippet = %q", hit.Snippet)
	}
	if hit.CreatedAt.IsZero() {
		t.Fatal("hit createdAt is zero")
	}

	// excludeSessionID filters one conversation out.
	hits, err = s.SearchMessages(ctx, "quick", math.ID, 10)
	if err != nil {
		t.Fatalf("excluded search: %v", err)
	}
	if len(hits) != 1 || hits[0].SessionID != discord.ID {
		t.Fatalf("excluded hits = %+v", hits)
	}

	// FTS-hostile punctuation must not error.
	hits, err = s.SearchMessages(ctx, "C++", "", 10)
	if err != nil {
		t.Fatalf("C++ search: %v", err)
	}
	if len(hits) != 1 || hits[0].MessageID != cpp.ID {
		t.Fatalf("C++ hits = %+v", hits)
	}

	hits, err = s.SearchMessages(ctx, "foo-bar", "", 10)
	if err != nil {
		t.Fatalf("foo-bar search: %v", err)
	}
	if len(hits) != 1 || hits[0].MessageID != dashed.ID {
		t.Fatalf("foo-bar hits = %+v", hits)
	}

	// CJK has no word separators for FTS5; the LIKE fallback handles it.
	hits, err = s.SearchMessages(ctx, "公園", "", 10)
	if err != nil {
		t.Fatalf("CJK search: %v", err)
	}
	if len(hits) != 1 || hits[0].MessageID != chinese.ID {
		t.Fatalf("CJK hits = %+v", hits)
	}
	if !containsFold(hits[0].Snippet, "[公園]") {
		t.Fatalf("CJK snippet = %q", hits[0].Snippet)
	}

	hits, err = s.SearchMessages(ctx, "公園", "", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("CJK search repeat = %+v, %v", hits, err)
	}
	if hits, err = s.SearchMessages(ctx, "天氣", math.ID, 10); err != nil || len(hits) != 0 {
		t.Fatalf("excluded CJK = %+v, %v", hits, err)
	}

	// Pure punctuation and nonsense return no hits, never an error.
	for _, query := range []string{"???", "*", `"unbalanced`, "zzzznonexistent"} {
		hits, err := s.SearchMessages(ctx, query, "", 10)
		if err != nil {
			t.Fatalf("query %q errored: %v", query, err)
		}
		if len(hits) != 0 {
			t.Fatalf("query %q returned %d hits", query, len(hits))
		}
	}
	// A lone operator must not error either (it may match text via LIKE).
	if _, err := s.SearchMessages(ctx, "-", "", 10); err != nil {
		t.Fatalf("single dash errored: %v", err)
	}

	empty := openTestStore(t)
	if hits, err := empty.SearchMessages(ctx, "anything", "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("empty store search = %+v, %v", hits, err)
	}

	if hits, err := s.SearchMessages(ctx, "   ", "", 10); err != nil || hits != nil {
		t.Fatalf("blank search = %+v, %v", hits, err)
	}

	if hits, err := s.SearchMessages(ctx, "quick", "", 1); err != nil || len(hits) != 1 {
		t.Fatalf("limit 1 = %+v, %v", hits, err)
	}

	// Deleting a session removes its messages from the FTS index via cascade
	// and the delete trigger.
	if err := s.DeleteSession(ctx, math.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	hits, err = s.SearchMessages(ctx, "quick", "", 10)
	if err != nil || len(hits) != 1 || hits[0].SessionID != discord.ID {
		t.Fatalf("hits after delete = %+v, %v", hits, err)
	}
	if hits, err := s.SearchMessages(ctx, "公園", "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("CJK after delete = %+v, %v", hits, err)
	}
}

func containsFold(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}

func TestCronJobs(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := testTime()
	past := now.Add(-time.Hour)
	past2 := now.Add(-30 * time.Minute)
	future := now.Add(time.Hour)

	jobs := []*CronJob{
		{
			Name: "alpha", ScheduleType: "interval", ScheduleExpr: "15m", Prompt: "do alpha",
			Enabled: true, NextRunAt: &past, AllowDangerous: true,
			DeliveryPlatform: "discord", DeliveryTarget: "chan-1",
		},
		{
			Name: "beta", ScheduleType: "cron", ScheduleExpr: "0 9 * * *", Prompt: "do beta",
			Enabled: true, NextRunAt: &future,
		},
		{
			Name: "gamma", ScheduleType: "once", ScheduleExpr: now.Add(2 * time.Hour).Format(time.RFC3339),
			Prompt: "do gamma", Enabled: false, NextRunAt: &past,
		},
		{
			Name: "delta", ScheduleType: "interval", ScheduleExpr: "1h", Prompt: "do delta",
			Enabled: true,
		},
	}
	for _, job := range jobs {
		if err := s.CreateCronJob(ctx, job); err != nil {
			t.Fatalf("CreateCronJob(%s): %v", job.Name, err)
		}
		if job.ID == "" {
			t.Fatalf("%s got no ID", job.Name)
		}
		if job.CreatedAt.IsZero() {
			t.Fatalf("%s got no CreatedAt", job.Name)
		}
	}

	alpha, err := s.GetCronJob(ctx, jobs[0].ID)
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if alpha.Name != "alpha" || alpha.ScheduleType != "interval" || alpha.Prompt != "do alpha" {
		t.Fatalf("alpha = %+v", alpha)
	}
	if !alpha.Enabled || !alpha.AllowDangerous {
		t.Fatalf("alpha flags = %+v", alpha)
	}
	if alpha.NextRunAt == nil || !alpha.NextRunAt.Equal(past) {
		t.Fatalf("alpha next run = %v, want %v", alpha.NextRunAt, past)
	}
	if alpha.DeliveryPlatform != "discord" || alpha.DeliveryTarget != "chan-1" {
		t.Fatalf("alpha delivery = %+v", alpha)
	}
	if alpha.LastRunAt != nil {
		t.Fatalf("alpha last run should be nil: %v", alpha.LastRunAt)
	}
	if _, err := s.GetCronJob(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing job = %v", err)
	}
	if _, err := s.GetCronJob(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty id = %v", err)
	}

	all, err := s.ListCronJobs(ctx, false)
	if err != nil || len(all) != 4 {
		t.Fatalf("ListCronJobs = %d, %v", len(all), err)
	}
	enabled, err := s.ListCronJobs(ctx, true)
	if err != nil || len(enabled) != 3 {
		t.Fatalf("enabled jobs = %d, %v", len(enabled), err)
	}

	due, err := s.ListDueCronJobs(ctx, now)
	if err != nil {
		t.Fatalf("ListDueCronJobs: %v", err)
	}
	if len(due) != 1 || due[0].ID != jobs[0].ID {
		t.Fatalf("due = %v", jobIDs(due))
	}

	// Disabling the only due job empties the due list.
	if err := s.SetCronJobEnabled(ctx, jobs[0].ID, false); err != nil {
		t.Fatalf("SetCronJobEnabled: %v", err)
	}
	due, _ = s.ListDueCronJobs(ctx, now)
	if len(due) != 0 {
		t.Fatalf("due after disable = %v", jobIDs(due))
	}

	// Re-enable it and make beta due; ordering is soonest first.
	if err := s.SetCronJobEnabled(ctx, jobs[0].ID, true); err != nil {
		t.Fatalf("SetCronJobEnabled: %v", err)
	}
	if err := s.UpdateCronJobRunState(ctx, jobs[1].ID, &past2, now.Add(-time.Minute), "ok", 0, ""); err != nil {
		t.Fatalf("UpdateCronJobRunState: %v", err)
	}
	due, _ = s.ListDueCronJobs(ctx, now)
	if len(due) != 2 || due[0].ID != jobs[0].ID || due[1].ID != jobs[1].ID {
		t.Fatalf("due order = %v", jobIDs(due))
	}

	// Record run state: next run moves into the future, last status updates.
	if err := s.UpdateCronJobRunState(ctx, jobs[0].ID, &future, now, "ok", 0, ""); err != nil {
		t.Fatalf("UpdateCronJobRunState: %v", err)
	}
	alpha, _ = s.GetCronJob(ctx, jobs[0].ID)
	if alpha.LastStatus != "ok" || alpha.LastRunAt == nil || !alpha.LastRunAt.Equal(now) {
		t.Fatalf("alpha after run = %+v", alpha)
	}
	if alpha.NextRunAt == nil || !alpha.NextRunAt.Equal(future) {
		t.Fatalf("alpha next run = %v, want %v", alpha.NextRunAt, future)
	}
	if err := s.UpdateCronJobRunState(ctx, "missing", nil, now, "ok", 0, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing = %v", err)
	}

	// Enabling the disabled job brings it back.
	if err := s.SetCronJobEnabled(ctx, jobs[2].ID, true); err != nil {
		t.Fatalf("enable gamma: %v", err)
	}
	enabled, _ = s.ListCronJobs(ctx, true)
	if len(enabled) != 4 {
		t.Fatalf("enabled jobs = %d", len(enabled))
	}
	if err := s.SetCronJobEnabled(ctx, "missing", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("enable missing = %v", err)
	}

	if err := s.CreateCronJob(ctx, nil); err == nil {
		t.Fatal("CreateCronJob(nil) should fail")
	}
	explicit := &CronJob{ID: "custom-id", Name: "custom", ScheduleType: "interval", ScheduleExpr: "5m", Prompt: "x", Enabled: true}
	if err := s.CreateCronJob(ctx, explicit); err != nil {
		t.Fatalf("CreateCronJob explicit id: %v", err)
	}
	if explicit.ID != "custom-id" {
		t.Fatalf("explicit ID changed: %q", explicit.ID)
	}

	// Runs: record three for alpha with distinct start times.
	finished := now.Add(-110 * time.Minute)
	runs := []*CronRun{
		{JobID: jobs[0].ID, StartedAt: now.Add(-2 * time.Hour), FinishedAt: &finished, Status: "ok", OutputSummary: "done"},
		{JobID: jobs[0].ID, StartedAt: now.Add(-time.Hour), Status: "error", Error: "boom"},
		{JobID: jobs[0].ID, StartedAt: now, Status: "running"},
	}
	for i, run := range runs {
		if err := s.RecordCronRun(ctx, run); err != nil {
			t.Fatalf("RecordCronRun %d: %v", i, err)
		}
		if run.ID == 0 {
			t.Fatalf("run %d got no ID", i)
		}
	}

	got, err := s.ListCronRuns(ctx, jobs[0].ID, 0)
	if err != nil || len(got) != 3 {
		t.Fatalf("ListCronRuns = %d, %v", len(got), err)
	}
	if got[0].ID != runs[2].ID || got[2].ID != runs[0].ID {
		t.Fatalf("run order = %v", runIDs(got))
	}
	if got[0].FinishedAt != nil || got[1].Error != "boom" || got[2].OutputSummary != "done" {
		t.Fatalf("run fields = %+v / %+v / %+v", got[0], got[1], got[2])
	}
	if got[2].FinishedAt == nil || !got[2].FinishedAt.Equal(finished) {
		t.Fatalf("finished at = %v, want %v", got[2].FinishedAt, finished)
	}
	limited, _ := s.ListCronRuns(ctx, jobs[0].ID, 2)
	if len(limited) != 2 || limited[0].ID != runs[2].ID {
		t.Fatalf("limited runs = %v", runIDs(limited))
	}

	if err := s.RecordCronRun(ctx, nil); err == nil {
		t.Fatal("RecordCronRun(nil) should fail")
	}
	if err := s.RecordCronRun(ctx, &CronRun{Status: "ok"}); err == nil {
		t.Fatal("run without job should fail")
	}
	if err := s.RecordCronRun(ctx, &CronRun{JobID: "missing", Status: "ok"}); err == nil {
		t.Fatal("run for missing job should fail (FK)")
	}

	// Deleting a job cascades to its runs.
	if err := s.DeleteCronJob(ctx, jobs[0].ID); err != nil {
		t.Fatalf("DeleteCronJob: %v", err)
	}
	if _, err := s.GetCronJob(ctx, jobs[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted job still readable: %v", err)
	}
	runsLeft, err := s.ListCronRuns(ctx, jobs[0].ID, 10)
	if err != nil || len(runsLeft) != 0 {
		t.Fatalf("runs after delete = %d, %v", len(runsLeft), err)
	}
	if err := s.DeleteCronJob(ctx, jobs[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v", err)
	}
}

func jobIDs(jobs []*CronJob) []string {
	ids := make([]string, len(jobs))
	for i, job := range jobs {
		ids[i] = job.ID
	}
	return ids
}

func runIDs(runs []*CronRun) []int64 {
	ids := make([]int64, len(runs))
	for i, run := range runs {
		ids[i] = run.ID
	}
	return ids
}

func TestBuildDSN(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{":memory:", ":memory:?" + dsnPragmas},
		{"", ":memory:?" + dsnPragmas},
		{"file::memory:?cache=shared", ":memory:?" + dsnPragmas},
		{"state.db", "state.db?" + dsnPragmas},
		{`C:\data\go-agent\state.db`, `C:\data\go-agent\state.db?` + dsnPragmas},
		{"file:state.db", "file:state.db?" + dsnPragmas},
		{"state.db?cache=shared", "state.db?cache=shared&" + dsnPragmas},
	}
	for _, tc := range cases {
		if got := buildDSN(tc.path); got != tc.want {
			t.Errorf("buildDSN(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
	for _, path := range []string{":memory:", "", "file::memory:?cache=shared", "file:x?mode=memory"} {
		if !isMemoryPath(path) {
			t.Errorf("isMemoryPath(%q) = false", path)
		}
	}
	if isMemoryPath("state.db") {
		t.Error("isMemoryPath(state.db) = true")
	}
}

func TestOpenRebuildsFTSForExistingMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")

	// Simulate a database created before the FTS index existed.
	raw, err := sql.Open(driverName, path+"?"+dsnPragmas)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	raw.SetMaxOpenConns(1)
	// schemaStatements[0] is the sessions table and [3] is the messages table.
	for _, stmt := range []string{schemaStatements[0], schemaStatements[3]} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("legacy schema: %v", err)
		}
	}
	if _, err := raw.Exec(
		`INSERT INTO sessions (id, source, provider, model) VALUES ('legacy', 'cli', 'openai', 'gpt-4o')`,
	); err != nil {
		t.Fatalf("legacy session: %v", err)
	}
	if _, err := raw.Exec(
		`INSERT INTO messages (session_id, seq, role, content) VALUES ('legacy', 1, 'user', 'an old legacy message')`,
	); err != nil {
		t.Fatalf("legacy message: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer s.Close()

	hits, err := s.SearchMessages(context.Background(), "legacy", "", 10)
	if err != nil {
		t.Fatalf("search legacy: %v", err)
	}
	if len(hits) != 1 || hits[0].SessionID != "legacy" {
		t.Fatalf("legacy rebuild hits = %+v", hits)
	}
}
