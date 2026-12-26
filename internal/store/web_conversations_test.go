package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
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

// appendWebMsg appends one message with explicit content and returns it.
func appendWebMsg(t *testing.T, s *Store, sessionID, role, content string) *Message {
	t.Helper()
	m := &Message{SessionID: sessionID, Role: role, Content: content}
	if err := s.AppendMessage(context.Background(), m); err != nil {
		t.Fatalf("AppendMessage(%s): %v", role, err)
	}
	return m
}

func webConvIDs(list []WebConversationSummary) []string {
	if len(list) == 0 {
		return nil
	}
	ids := make([]string, len(list))
	for i, c := range list {
		ids[i] = c.ID
	}
	return ids
}

func TestListWebConversationsPagePagination(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		id := seedWebConv(t, s, "mcp", "webui", "a_one", fmt.Sprintf("conv_%02d", i), fmt.Sprintf("title %d", i), "user", "assistant")
		stampWebConv(t, s, id, base.Add(time.Duration(i)*time.Minute))
	}
	// A second session of conv_04 (idle-reset continuation) must not add a
	// second row or inflate the total; its metadata is the one listed.
	resetID := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_04", "title 4 again", "user", "assistant")
	stampWebConv(t, s, resetID, base.Add(10*time.Minute))
	// Another visitor's conversation never leaks into the page or the total.
	otherID := seedWebConv(t, s, "mcp", "webui", "a_two", "conv_other", "title other", "user")
	stampWebConv(t, s, otherID, base.Add(11*time.Minute))

	pages := []struct {
		limit, offset int
		want          []string
	}{
		{2, 0, []string{"conv_04", "conv_03"}},
		{2, 2, []string{"conv_02", "conv_01"}},
		{2, 4, []string{"conv_00"}},
		{2, 5, nil},
		{2, 99, nil},
	}
	seen := map[string]bool{}
	for _, p := range pages {
		got, total, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "", p.limit, p.offset)
		if err != nil {
			t.Fatalf("ListWebConversationsPage(limit=%d, offset=%d): %v", p.limit, p.offset, err)
		}
		if total != 5 {
			t.Fatalf("total(limit=%d, offset=%d) = %d, want 5 (deduplicated per conversation)", p.limit, p.offset, total)
		}
		ids := webConvIDs(got)
		if len(ids) == 0 && len(p.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(ids, p.want) {
			t.Fatalf("page(limit=%d, offset=%d) = %v, want %v", p.limit, p.offset, ids, p.want)
		}
		for _, id := range ids {
			if seen[id] {
				t.Fatalf("conversation %s appeared on more than one page", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != 5 {
		t.Fatalf("pages covered %d conversations, want all 5", len(seen))
	}

	// The newest session's metadata is what the collapsed row carries.
	got, _, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "", 1, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("first row = %+v, err=%v", got, err)
	}
	if got[0].ID != "conv_04" || got[0].Title != "title 4 again" || !got[0].UpdatedAt.Equal(base.Add(10*time.Minute)) {
		t.Fatalf("first row = %+v, want conv_04 with the newer session's title/time", got[0])
	}

	// Non-positive limit means 50 and a negative offset means 0.
	got, total, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "", 0, -3)
	if err != nil || total != 5 || len(got) != 5 || got[0].ID != "conv_04" || got[4].ID != "conv_00" {
		t.Fatalf("defaults page = %v (total %d, err %v), want all 5 newest first", webConvIDs(got), total, err)
	}

	// The legacy wrapper stays the unfiltered first page.
	legacy, err := s.ListWebConversationsFiltered(ctx, "mcp", "webui", "a_one", WebConversationsActive, 3)
	if err != nil {
		t.Fatalf("ListWebConversationsFiltered: %v", err)
	}
	page, _, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "", 3, 0)
	if err != nil {
		t.Fatalf("ListWebConversationsPage: %v", err)
	}
	if !reflect.DeepEqual(webConvIDs(legacy), webConvIDs(page)) || len(legacy) != 3 {
		t.Fatalf("legacy first page = %v, want %v", webConvIDs(legacy), webConvIDs(page))
	}
}

func TestListWebConversationsPageArchiveFilter(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 4; i++ {
		id := seedWebConv(t, s, "mcp", "webui", "a_one", fmt.Sprintf("conv_%02d", i), "chat", "user", "assistant")
		stampWebConv(t, s, id, base.Add(time.Duration(i)*time.Minute))
	}
	archA := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_arch_a", "archived a", "user")
	archB := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_arch_b", "archived b", "user")
	stampWebConv(t, s, archA, base.Add(10*time.Minute))
	stampWebConv(t, s, archB, base.Add(11*time.Minute))
	if _, err := s.SetWebConversationArchived(ctx, "mcp", "webui", "a_one", "conv_arch_a", true, base.Add(20*time.Minute)); err != nil {
		t.Fatalf("archive a: %v", err)
	}
	if _, err := s.SetWebConversationArchived(ctx, "mcp", "webui", "a_one", "conv_arch_b", true, base.Add(21*time.Minute)); err != nil {
		t.Fatalf("archive b: %v", err)
	}

	got, total, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "", 2, 0)
	if err != nil || total != 4 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_03", "conv_02"}) {
		t.Fatalf("active page 1 = %v total=%d err=%v, want [conv_03 conv_02] total 4", webConvIDs(got), total, err)
	}
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "", 2, 2)
	if err != nil || total != 4 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_01", "conv_00"}) {
		t.Fatalf("active page 2 = %v total=%d err=%v, want [conv_01 conv_00] total 4", webConvIDs(got), total, err)
	}

	// Archived listing orders by archived_at descending and pages the same way.
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsArchived, "", 1, 0)
	if err != nil || total != 2 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_arch_b"}) {
		t.Fatalf("archived page 1 = %v total=%d err=%v, want [conv_arch_b] total 2", webConvIDs(got), total, err)
	}
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsArchived, "", 1, 1)
	if err != nil || total != 2 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_arch_a"}) {
		t.Fatalf("archived page 2 = %v total=%d err=%v, want [conv_arch_a] total 2", webConvIDs(got), total, err)
	}

	// All combines both, newest updated_at first.
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsAll, "", 10, 0)
	if err != nil || total != 6 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_arch_b", "conv_arch_a", "conv_03", "conv_02", "conv_01", "conv_00"}) {
		t.Fatalf("all = %v total=%d err=%v", webConvIDs(got), total, err)
	}

	// Search composes with the archive filter: the term only exists in
	// archived conversations, so active answers nothing while archived/all hit.
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "archived", 10, 0)
	if err != nil || total != 0 || len(got) != 0 {
		t.Fatalf("active q=archived = %v total=%d err=%v, want empty", webConvIDs(got), total, err)
	}
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsArchived, "archived", 1, 0)
	if err != nil || total != 2 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_arch_b"}) {
		t.Fatalf("archived q=archived page 1 = %v total=%d err=%v, want [conv_arch_b] total 2", webConvIDs(got), total, err)
	}
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsAll, "archived", 10, 0)
	if err != nil || total != 2 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_arch_b", "conv_arch_a"}) {
		t.Fatalf("all q=archived = %v total=%d err=%v", webConvIDs(got), total, err)
	}
}

func TestListWebConversationsPageSearch(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	// conv_title matches through its title only.
	titleID := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_title", "Dragon team guide", "user", "assistant")
	// conv_msg matches an assistant body (Chinese substring).
	msgID := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_msg", "Other", "user", "assistant")
	appendWebMsg(t, s, msgID, "assistant", "建議隊長使用黑狗 最穩")
	// conv_tool matches a tool body.
	toolID := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_tool", "Tools", "user")
	appendWebMsg(t, s, toolID, "tool", "needle-in-tool-output")
	appendWebMsg(t, s, toolID, "assistant", "done")
	// conv_pct carries LIKE wildcard characters literally: % in the title,
	// _ and \ in a message.
	pctID := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_pct", "100% ramp", "user")
	appendWebMsg(t, s, pctID, "user", `C:\data\run_x`)
	// conv_multi spans two sessions: newest "Beta new" / "second session",
	// older "Alpha old" / "first session keyword-old".
	multiOld := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_multi", "Alpha old", "user")
	appendWebMsg(t, s, multiOld, "user", "first session keyword-old")
	multiNew := seedWebConv(t, s, "mcp", "webui", "a_one", "conv_multi", "Beta new", "user")
	appendWebMsg(t, s, multiNew, "user", "second session")
	// Another visitor with matching content must never leak.
	otherID := seedWebConv(t, s, "mcp", "webui", "a_two", "conv_other", "Dragon other", "user")
	appendWebMsg(t, s, otherID, "assistant", "黑狗 needle")

	stamps := []struct {
		id string
		at time.Time
	}{
		{titleID, base.Add(1 * time.Minute)},
		{msgID, base.Add(2 * time.Minute)},
		{toolID, base.Add(3 * time.Minute)},
		{pctID, base.Add(4 * time.Minute)},
		{multiOld, base.Add(5 * time.Minute)},
		{multiNew, base.Add(6 * time.Minute)},
		{otherID, base.Add(7 * time.Minute)},
	}
	for _, st := range stamps {
		stampWebConv(t, s, st.id, st.at)
	}

	cases := []struct {
		name      string
		query     string
		filter    WebConversationFilter
		wantIDs   []string
		wantTotal int
	}{
		{"title ascii case-insensitive", "dragon", WebConversationsActive, []string{"conv_title"}, 1},
		{"title upper case", "DRAGON", WebConversationsActive, []string{"conv_title"}, 1},
		{"assistant body chinese", "黑狗", WebConversationsActive, []string{"conv_msg"}, 1},
		{"user body", "keyword-old", WebConversationsActive, []string{"conv_multi"}, 1},
		{"tool body", "needle-in-tool-output", WebConversationsActive, []string{"conv_tool"}, 1},
		{"percent literal", "%", WebConversationsActive, []string{"conv_pct"}, 1},
		{"percent in term", "100%", WebConversationsActive, []string{"conv_pct"}, 1},
		{"underscore literal", "_", WebConversationsActive, []string{"conv_pct"}, 1},
		{"underscore in term", "run_x", WebConversationsActive, []string{"conv_pct"}, 1},
		{"backslash literal", `\`, WebConversationsActive, []string{"conv_pct"}, 1},
		// "x_y" must not act as a single-char wildcard over "xzy".
		{"underscore does not match other char", "x_y", WebConversationsActive, nil, 0},
		{"no result", "no-such-term-xyz", WebConversationsActive, nil, 0},
		// A match in an older session counts for the conversation, and the row
		// shown is still the newest session's metadata (title "Beta new").
		{"older session message", "keyword-old", WebConversationsActive, []string{"conv_multi"}, 1},
		{"older session title", "Alpha old", WebConversationsActive, []string{"conv_multi"}, 1},
		{"newest session title", "Beta new", WebConversationsActive, []string{"conv_multi"}, 1},
		// The other visitor (a_two) never matches from a_one's search.
		{"isolation", "needle", WebConversationsActive, []string{"conv_tool"}, 1},
	}
	for _, tc := range cases {
		got, total, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", tc.filter, tc.query, 50, 0)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if total != tc.wantTotal {
			t.Fatalf("%s: total = %d, want %d", tc.name, total, tc.wantTotal)
		}
		if ids := webConvIDs(got); !reflect.DeepEqual(ids, tc.wantIDs) {
			t.Fatalf("%s: ids = %v, want %v", tc.name, ids, tc.wantIDs)
		}
	}

	// The multi-session hit reports the newest session's title and update time.
	got, _, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "keyword-old", 50, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("multi hit = %+v, err=%v", got, err)
	}
	if got[0].Title != "Beta new" || !got[0].UpdatedAt.Equal(base.Add(6*time.Minute)) {
		t.Fatalf("multi hit metadata = %+v, want the newest session's title/time", got[0])
	}

	// Whitespace-only q behaves like no query at all.
	got, total, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "   ", 50, 0)
	if err != nil || total != 5 || len(got) != 5 || got[0].ID != "conv_multi" {
		t.Fatalf("blank q = %v total=%d err=%v, want all 5 conversations", webConvIDs(got), total, err)
	}

	// Search composes with pagination and the total is the deduplicated count
	// of matching conversations.
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "session", 2, 0)
	if err != nil || total != 1 || len(got) != 1 {
		t.Fatalf("q=session page 1 = %v total=%d err=%v, want 1 (the deduplicated conv_multi)", webConvIDs(got), total, err)
	}
	// "needle" appears in conv_tool (tool body) and — for a_two only — conv_other;
	// add two more a_one conversations to check paging over hits.
	for i, conv := range []string{"conv_n1", "conv_n2"} {
		id := seedWebConv(t, s, "mcp", "webui", "a_one", conv, "Needle "+conv, "user")
		appendWebMsg(t, s, id, "assistant", "needle answer")
		stampWebConv(t, s, id, base.Add(time.Duration(10+i)*time.Minute))
	}
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "needle", 2, 0)
	if err != nil || total != 3 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_n2", "conv_n1"}) {
		t.Fatalf("q=needle page 1 = %v total=%d err=%v, want [conv_n2 conv_n1] total 3", webConvIDs(got), total, err)
	}
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "needle", 2, 2)
	if err != nil || total != 3 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_tool"}) {
		t.Fatalf("q=needle page 2 = %v total=%d err=%v, want [conv_tool] total 3", webConvIDs(got), total, err)
	}

	// Search and the archive filter compose: archiving conv_msg moves it out
	// of the active hit set and into the archived one.
	if _, err := s.SetWebConversationArchived(ctx, "mcp", "webui", "a_one", "conv_msg", true, base.Add(30*time.Minute)); err != nil {
		t.Fatalf("archive conv_msg: %v", err)
	}
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsActive, "黑狗", 50, 0)
	if err != nil || total != 0 || len(got) != 0 {
		t.Fatalf("active q=黑狗 after archive = %v total=%d err=%v, want empty", webConvIDs(got), total, err)
	}
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsArchived, "黑狗", 50, 0)
	if err != nil || total != 1 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_msg"}) {
		t.Fatalf("archived q=黑狗 = %v total=%d err=%v, want [conv_msg]", webConvIDs(got), total, err)
	}
	got, total, err = s.ListWebConversationsPage(ctx, "mcp", "webui", "a_one", WebConversationsAll, "黑狗", 50, 0)
	if err != nil || total != 1 || !reflect.DeepEqual(webConvIDs(got), []string{"conv_msg"}) {
		t.Fatalf("all q=黑狗 = %v total=%d err=%v, want [conv_msg]", webConvIDs(got), total, err)
	}
}

func TestRewindWebConversationTurns(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	sess := &Session{Source: "mcp", ExternalChatID: "webui|a_owner|conv_turns", Title: "Turn chat", Provider: "test", Model: "test"}
	if err := s.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// Turn 1: user + answer.
	appendWebMsg(t, s, sess.ID, "user", "q1")
	appendWebMsg(t, s, sess.ID, "assistant", "a1")
	// Turn 2: user, tool-call-only assistant step, tool result, answer.
	appendWebMsg(t, s, sess.ID, "user", "q2")
	appendWebMsg(t, s, sess.ID, "assistant", "")
	appendWebMsg(t, s, sess.ID, "tool", "t2")
	appendWebMsg(t, s, sess.ID, "assistant", "a2")
	// Turn 3: user, tool, answer.
	appendWebMsg(t, s, sess.ID, "user", "q3")
	appendWebMsg(t, s, sess.ID, "tool", "t3")
	appendWebMsg(t, s, sess.ID, "assistant", "a3")
	stampWebConv(t, s, sess.ID, base)

	// First rewind removes the whole last turn (user + tool + assistant).
	removed, err := s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_turns")
	if err != nil || removed != 3 {
		t.Fatalf("rewind 1 = (%d, %v), want (3, nil)", removed, err)
	}
	msgs, err := s.GetAllMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	var got []string
	for _, m := range msgs {
		got = append(got, m.Role+":"+m.Content)
	}
	want := []string{"user:q1", "assistant:a1", "user:q2", "assistant:", "tool:t2", "assistant:a2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after rewind 1 messages = %v, want %v", got, want)
	}
	// The surviving session is stamped as freshly touched so the conversation
	// stays ordered as recently active and the immediate re-ask resumes it.
	fresh, err := s.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if !fresh.UpdatedAt.After(base) {
		t.Fatalf("session updated_at = %v, want bumped past %v", fresh.UpdatedAt, base)
	}
	// Listing still shows the conversation with its title.
	list, total, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_owner", WebConversationsActive, "", 50, 0)
	if err != nil || total != 1 || len(list) != 1 || list[0].ID != "conv_turns" || list[0].Title != "Turn chat" {
		t.Fatalf("list after rewind 1 = %+v total=%d err=%v", list, total, err)
	}

	// Second rewind peels turn 2 (user + assistant step + tool + answer).
	removed, err = s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_turns")
	if err != nil || removed != 4 {
		t.Fatalf("rewind 2 = (%d, %v), want (4, nil)", removed, err)
	}
	msgs, err = s.GetAllMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	got = got[:0]
	for _, m := range msgs {
		got = append(got, m.Role+":"+m.Content)
	}
	if !reflect.DeepEqual(got, []string{"user:q1", "assistant:a1"}) {
		t.Fatalf("after rewind 2 messages = %v", got)
	}

	// Third rewind empties the session, which is removed with the conversation.
	removed, err = s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_turns")
	if err != nil || removed != 2 {
		t.Fatalf("rewind 3 = (%d, %v), want (2, nil)", removed, err)
	}
	if _, err := s.GetSession(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session after final rewind err = %v, want ErrNotFound", err)
	}
	if _, _, err := s.GetWebConversation(ctx, "mcp", "webui", "a_owner", "conv_turns"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("conversation after final rewind err = %v, want ErrNotFound", err)
	}
	if _, total, err := s.ListWebConversationsPage(ctx, "mcp", "webui", "a_owner", WebConversationsAll, "", 50, 0); err != nil || total != 0 {
		t.Fatalf("list after final rewind total=%d err=%v, want 0", total, err)
	}
	if _, err := s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_turns"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rewind on removed conversation err = %v, want ErrNotFound", err)
	}
}

func TestRewindWebConversationUserOnlyTurnAndNoTurn(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// A failed turn that stored only the user message is still removable.
	failedID := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_failed", "Failed", "user", "assistant", "user")
	removed, err := s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_failed")
	if err != nil || removed != 1 {
		t.Fatalf("rewind user-only turn = (%d, %v), want (1, nil)", removed, err)
	}
	msgs, err := s.GetAllMessages(ctx, failedID)
	if err != nil || len(msgs) != 2 || msgs[0].Role != "user" || msgs[1].Role != "assistant" {
		t.Fatalf("after rewinding the failed turn = %v, err=%v, want the first turn", msgs, err)
	}

	// Assistant-only conversation: it exists, but there is nothing to rewind.
	noUserID := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_no_user", "Only assistant", "assistant", "tool")
	if _, err := s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_no_user"); !errors.Is(err, ErrNoUserTurn) {
		t.Fatalf("rewind assistant-only err = %v, want ErrNoUserTurn", err)
	}
	msgs, err = s.GetAllMessages(ctx, noUserID)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("assistant-only after refused rewind = %d messages, err=%v, want 2 intact", len(msgs), err)
	}

	// Unknown, foreign, and malformed targets are indistinguishable (ErrNotFound).
	for _, tc := range []struct {
		guest, conv string
	}{
		{"a_owner", "conv_missing"},
		{"a_stranger", "conv_no_user"},
		{"a_stranger", "conv_failed"},
		{"a_owner", ""},
		{"a_owner", "   "},
	} {
		if _, err := s.RewindWebConversation(ctx, "mcp", "webui", tc.guest, tc.conv); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rewind(%q, %q) err = %v, want ErrNotFound", tc.guest, tc.conv, err)
		}
	}
}

func TestRewindWebConversationMultipleSessions(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	// Same conversation id across an idle reset: S1 old, S2 new.
	s1 := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_split", "First", "user", "assistant")
	s2 := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_split", "Second", "user", "assistant")
	other := seedWebConv(t, s, "mcp", "webui", "a_other", "conv_split", "Other", "user", "assistant")
	stampWebConv(t, s, s1, base)
	stampWebConv(t, s, s2, base.Add(time.Hour))
	stampWebConv(t, s, other, base.Add(2*time.Hour))

	removed, err := s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_split")
	if err != nil || removed != 2 {
		t.Fatalf("multi-session rewind 1 = (%d, %v), want (2, nil)", removed, err)
	}
	// The newest session lost its only turn and was removed; the older session
	// is now the conversation's session and is untouched.
	if _, err := s.GetSession(ctx, s2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("newest session after rewind err = %v, want ErrNotFound", err)
	}
	sess, msgs, err := s.GetWebConversation(ctx, "mcp", "webui", "a_owner", "conv_split")
	if err != nil || sess.ID != s1 || len(msgs) != 2 {
		t.Fatalf("after rewind 1 = session %v, %d messages, err=%v; want %s with 2 messages", sess, len(msgs), err, s1)
	}
	// Another visitor's identically named conversation is untouched.
	if otherMsgs, err := s.GetAllMessages(ctx, other); err != nil || len(otherMsgs) != 2 {
		t.Fatalf("other visitor messages = %d, err=%v, want 2 intact", len(otherMsgs), err)
	}

	// A second rewind peels the older session's turn and removes the conversation.
	removed, err = s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_split")
	if err != nil || removed != 2 {
		t.Fatalf("multi-session rewind 2 = (%d, %v), want (2, nil)", removed, err)
	}
	if _, _, err := s.GetWebConversation(ctx, "mcp", "webui", "a_owner", "conv_split"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after rewind 2 err = %v, want ErrNotFound", err)
	}
	if _, _, err := s.GetWebConversation(ctx, "mcp", "webui", "a_other", "conv_split"); err != nil {
		t.Fatalf("other visitor conversation should be intact: %v", err)
	}

	// Newest session holds only assistant traffic (no user message there): the
	// anchor is the older session's user turn and the newer session's messages
	// (which came after it in time) are removed too.
	o1 := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_orphan_tail", "Old", "user", "assistant")
	o2 := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_orphan_tail", "New orphan", "assistant")
	stampWebConv(t, s, o1, base)
	stampWebConv(t, s, o2, base.Add(time.Hour))
	removed, err = s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_orphan_tail")
	if err != nil || removed != 3 {
		t.Fatalf("orphan-tail rewind = (%d, %v), want (3, nil)", removed, err)
	}
	for _, id := range []string{o1, o2} {
		if _, err := s.GetSession(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("session %s after orphan-tail rewind err = %v, want ErrNotFound", id, err)
		}
	}

	// Newest session holds a user-only failed turn: only that turn goes, the
	// older session stays whole.
	u1 := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_failed_tail", "Old", "user", "assistant")
	u2 := seedWebConv(t, s, "mcp", "webui", "a_owner", "conv_failed_tail", "Failed", "user")
	stampWebConv(t, s, u1, base)
	stampWebConv(t, s, u2, base.Add(time.Hour))
	removed, err = s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_failed_tail")
	if err != nil || removed != 1 {
		t.Fatalf("failed-tail rewind = (%d, %v), want (1, nil)", removed, err)
	}
	if _, err := s.GetSession(ctx, u2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed newest session err = %v, want ErrNotFound (emptied and removed)", err)
	}
	sess, msgs, err = s.GetWebConversation(ctx, "mcp", "webui", "a_owner", "conv_failed_tail")
	if err != nil || sess.ID != u1 || len(msgs) != 2 {
		t.Fatalf("after failed-tail rewind = session %v, %d messages, err=%v; want %s with 2 messages", sess, len(msgs), err, u1)
	}
}

func TestRewindWebConversationKeepsCompressedHistoryAndSummaries(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := &Session{Source: "mcp", ExternalChatID: "webui|a_owner|conv_compressed", Title: "Compressed", Provider: "test", Model: "test"}
	if err := s.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	q1 := appendWebMsg(t, s, sess.ID, "user", "q1")
	a1 := appendWebMsg(t, s, sess.ID, "assistant", "a1")
	appendWebMsg(t, s, sess.ID, "user", "q2")
	appendWebMsg(t, s, sess.ID, "assistant", "a2")
	// Turn 1 was folded into a summary inserted at seq 1 with a row id newer
	// than turn 2's messages (the way mid-turn compression writes it).
	if _, err := s.CompressMessages(ctx, sess.ID, []int64{q1.ID, a1.ID}, "summary of turn 1", 0); err != nil {
		t.Fatalf("CompressMessages: %v", err)
	}

	removed, err := s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_compressed")
	if err != nil || removed != 2 {
		t.Fatalf("rewind = (%d, %v), want (2, nil: only q2 and a2)", removed, err)
	}
	msgs, err := s.GetAllMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.Role+":"+m.Content)
	}
	// Messages read in (seq, id) order: the summary shares seq 1 with q1 but
	// has the larger row id, and it survives because it belongs to the kept turn.
	want := []string{"user:q1", "summary:summary of turn 1", "assistant:a1"}
	if !reflect.DeepEqual(roles, want) {
		t.Fatalf("after rewind = %v, want the compressed turn and its summary kept: %v", roles, want)
	}

	// Rewinding the remaining user turn removes it and everything after it in
	// seq order, including the summary that summarized it.
	removed, err = s.RewindWebConversation(ctx, "mcp", "webui", "a_owner", "conv_compressed")
	if err != nil || removed != 3 {
		t.Fatalf("rewind 2 = (%d, %v), want (3, nil)", removed, err)
	}
	if _, err := s.GetSession(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session after final rewind err = %v, want ErrNotFound", err)
	}
}
