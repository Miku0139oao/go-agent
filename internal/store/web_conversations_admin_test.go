package store

import (
	"context"
	"testing"
	"time"
)

func TestSplitWebExternalChatID(t *testing.T) {
	guest, conv, ok := SplitWebExternalChatID("webui|u_abc123|conv_deadbeef")
	if !ok || guest != "u_abc123" || conv != "conv_deadbeef" {
		t.Fatalf("split = %q %q %v", guest, conv, ok)
	}
	// The conversation segment may itself contain pipes (SplitN keeps the rest).
	guest, conv, ok = SplitWebExternalChatID("webui|a_cookie|conv|extra")
	if !ok || guest != "a_cookie" || conv != "conv|extra" {
		t.Fatalf("split with pipe in conv = %q %q %v", guest, conv, ok)
	}
	for _, bad := range []string{"", "webui|guest", "webui||conv", "webui|guest|", "|guest|conv"} {
		if _, _, ok := SplitWebExternalChatID(bad); ok {
			t.Fatalf("SplitWebExternalChatID(%q) ok, want false", bad)
		}
	}
}

func TestListWebConversationsAdmin(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	// Member conversation with a tool round: user, assistant tool-call step,
	// tool result, final assistant reply.
	memberID := seedWebConv(t, s, "mcp", "webui", "u_memberhash", "conv_member", "Member 狂三 chat", "user", "assistant", "tool", "assistant")
	anonID := seedWebConv(t, s, "mcp", "webui", "a_cookie", "conv_anon", "Anon 歌姬 chat", "user", "assistant")
	archivedID := seedWebConv(t, s, "mcp", "webui", "u_otherhash", "conv_archived", "Archived chat", "user")
	noUserID := seedWebConv(t, s, "mcp", "webui", "u_memberhash", "conv_nouser", "No user", "assistant")
	otherSourceID := seedWebConv(t, s, "discord", "webui", "u_memberhash", "conv_othersource", "Other source", "user")
	// Outside the webui client prefix even though the source matches.
	nonWeb := &Session{Source: "mcp", ExternalChatID: "telegram|u_memberhash|conv_tg", Title: "TG", Provider: "test", Model: "test"}
	if err := s.CreateSession(ctx, nonWeb); err != nil {
		t.Fatalf("CreateSession(nonWeb): %v", err)
	}
	if err := s.AppendMessage(ctx, &Message{SessionID: nonWeb.ID, Role: "user", Content: "hi"}); err != nil {
		t.Fatalf("AppendMessage(nonWeb): %v", err)
	}

	// Distinctive content for the search test: the tool result carries the
	// term, the title does not.
	if err := s.AppendMessage(ctx, &Message{
		SessionID: memberID, Role: "tool", ToolName: "mcp_shop_tos_get_stage",
		ToolCallID: "call_1", Content: `{"stage":{"name":"為歌姬獻上喝采"}}`,
	}); err != nil {
		t.Fatalf("AppendMessage(tool result): %v", err)
	}
	// Token totals are shown in the operator view.
	if _, err := s.db.Exec(`UPDATE sessions SET input_tokens = 1000, output_tokens = 50, cache_read_tokens = 400 WHERE id = ?`, memberID); err != nil {
		t.Fatalf("update tokens: %v", err)
	}
	stampWebConv(t, s, memberID, base.Add(3*time.Hour))
	stampWebConv(t, s, anonID, base.Add(2*time.Hour))
	stampWebConv(t, s, archivedID, base.Add(1*time.Hour))
	stampWebConv(t, s, noUserID, base.Add(4*time.Hour))
	stampWebConv(t, s, otherSourceID, base.Add(5*time.Hour))
	if _, err := s.ArchiveSession(ctx, archivedID, base.Add(6*time.Hour)); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}

	all, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{})
	if err != nil {
		t.Fatalf("ListWebConversationsAdmin: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3 (member, anon, archived)", total)
	}
	if len(all) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(all), all)
	}
	// Newest first: member (base+3h), anon (base+2h), archived (base+1h).
	if all[0].SessionID != memberID || all[1].SessionID != anonID || all[2].SessionID != archivedID {
		t.Fatalf("order = %s, %s, %s", all[0].SessionID, all[1].SessionID, all[2].SessionID)
	}
	m := all[0]
	if m.Guest != "u_memberhash" || m.ConversationID != "conv_member" || m.Title != "Member 狂三 chat" {
		t.Fatalf("member row identity = %+v", m)
	}
	// member row: 4 seeded messages + 1 appended tool result.
	if m.MessageCount != 5 || m.UserMessages != 1 || m.AssistantMessages != 2 || m.ToolMessages != 2 {
		t.Fatalf("member counts = %+v", m)
	}
	if m.InputTokens != 1000 || m.OutputTokens != 50 || m.CacheReadTokens != 400 {
		t.Fatalf("member tokens = %+v", m)
	}
	if m.ArchivedAt != nil {
		t.Fatalf("member archived_at = %v, want nil", m.ArchivedAt)
	}
	// Archived conversations remain visible to the operator view.
	if all[2].ArchivedAt == nil || all[2].Title != "Archived chat" {
		t.Fatalf("archived row = %+v", all[2])
	}

	members, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Kind: "member"})
	if err != nil || total != 2 || len(members) != 2 || members[0].SessionID != memberID || members[1].SessionID != archivedID {
		t.Fatalf("kind=member = %+v total=%d err=%v", members, total, err)
	}
	anon, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Kind: "anon"})
	if err != nil || total != 1 || len(anon) != 1 || anon[0].SessionID != anonID {
		t.Fatalf("kind=anon = %+v total=%d err=%v", anon, total, err)
	}
	if _, _, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Kind: "bogus"}); err == nil {
		t.Fatal("unknown kind returned no error")
	}

	// Query matches titles and message bodies (including tool results), all
	// terms must hit.
	byTitle, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Query: "Anon"})
	if err != nil || total != 1 || len(byTitle) != 1 || byTitle[0].SessionID != anonID {
		t.Fatalf("query title = %+v total=%d err=%v", byTitle, total, err)
	}
	byBody, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Query: "歌姬 狂三"})
	if err != nil || total != 1 || len(byBody) != 1 || byBody[0].SessionID != memberID {
		t.Fatalf("query body = %+v total=%d err=%v", byBody, total, err)
	}
	if got, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Query: "歌姬"}); err != nil || total != 2 || len(got) != 2 {
		t.Fatalf("query 歌姬 = %+v total=%d err=%v (want title + tool result matches)", got, total, err)
	}
	if got, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Query: "no-such-term"}); err != nil || total != 0 || len(got) != 0 {
		t.Fatalf("query miss = %+v total=%d err=%v", got, total, err)
	}
	// LIKE wildcards are literal: "%" must not match everything.
	if got, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Query: "%"}); err != nil || total != 0 || len(got) != 0 {
		t.Fatalf("query %% = %+v total=%d err=%v", got, total, err)
	}

	// Pagination slices the same ordering and keeps the filtered total.
	page1, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Limit: 2})
	if err != nil || total != 3 || len(page1) != 2 || page1[0].SessionID != memberID || page1[1].SessionID != anonID {
		t.Fatalf("page1 = %+v total=%d err=%v", page1, total, err)
	}
	page2, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Limit: 2, Offset: 2})
	if err != nil || total != 3 || len(page2) != 1 || page2[0].SessionID != archivedID {
		t.Fatalf("page2 = %+v total=%d err=%v", page2, total, err)
	}
	// A page past the end is empty but still reports the filtered total.
	beyond, total, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Offset: 50})
	if err != nil || total != 3 || len(beyond) != 0 {
		t.Fatalf("beyond = %+v total=%d err=%v", beyond, total, err)
	}
	// Limit is clamped to the maximum page size.
	many, _, err := s.ListWebConversationsAdmin(ctx, "mcp", "webui", WebConversationAdminFilter{Limit: 100000})
	if err != nil || len(many) != 3 {
		t.Fatalf("large limit = %d rows err=%v", len(many), err)
	}
}

func TestGetSessionArchivedAt(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	id := seedWebConv(t, s, "mcp", "webui", "a_x", "conv_x", "x", "user")
	at, err := s.GetSessionArchivedAt(ctx, id)
	if err != nil || at != nil {
		t.Fatalf("active archived_at = %v err=%v, want nil", at, err)
	}
	when := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	if _, err := s.ArchiveSession(ctx, id, when); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}
	at, err = s.GetSessionArchivedAt(ctx, id)
	if err != nil || at == nil || !at.Equal(when) {
		t.Fatalf("archived_at = %v err=%v, want %v", at, err, when)
	}
	if _, err := s.GetSessionArchivedAt(ctx, "missing"); err != ErrNotFound {
		t.Fatalf("missing err = %v, want ErrNotFound", err)
	}
}
