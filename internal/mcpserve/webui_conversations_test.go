package mcpserve

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// seedWebConversation writes what a finished turn leaves behind: one session
// carrying the visitor in its external chat id, and the given message roles.
// The external chat id uses the web UI client name ("webui"), not the
// sessions.source column ("mcp"): the two differ in production and mixing them
// up makes every history listing empty.
func seedWebConversation(t *testing.T, env *testEnv, guest, conv, title string, roles ...string) string {
	t.Helper()
	ctx := context.Background()
	sess := &store.Session{
		Source:         SessionSource,
		ExternalChatID: WebUIClient + "|" + guest + "|" + conv,
		Title:          title,
		Provider:       "test",
		Model:          "test",
	}
	if err := env.st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for _, role := range roles {
		if err := env.st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: role, Content: role + " content"}); err != nil {
			t.Fatalf("AppendMessage(%s): %v", role, err)
		}
	}
	return sess.ID
}

func decodeConversations(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var payload struct {
		Conversations []map[string]any `json:"conversations"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode conversations %q: %v", body, err)
	}
	return payload.Conversations
}

func TestWebConversationsAnonymousListAndOwnership(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	seedWebConversation(t, env, "a_aaa", "conv_one", "第一則", "user", "tool", "assistant", "summary")
	time.Sleep(3 * time.Millisecond)
	seedWebConversation(t, env, "a_aaa", "conv_two", "第二則", "user", "assistant")
	seedWebConversation(t, env, "a_bbb", "conv_other", "別人的", "user", "assistant")
	archivedID := seedWebConversation(t, env, "a_aaa", "conv_archived", "封存的", "user")
	if _, err := env.st.ArchiveSession(context.Background(), archivedID, time.Now()); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}
	seedWebConversation(t, env, "a_aaa", "conv_no_user", "只有回覆", "assistant")

	c := newJarClient(t)
	withGuest := withCookie("go_agent_web", "aaa")

	resp, body := webDo(t, c, "GET", env.ts.URL+"/api/conversations", nil, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d %s", resp.StatusCode, body)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("list Cache-Control = %q, want no-store", cc)
	}
	list := decodeConversations(t, body)
	if len(list) != 2 {
		t.Fatalf("conversations = %v, want exactly the two owned, unarchived, user-bearing ones", list)
	}
	if list[0]["id"] != "conv_two" || list[1]["id"] != "conv_one" {
		t.Fatalf("order = %v, %v; want conv_two first (newest)", list[0]["id"], list[1]["id"])
	}
	for _, field := range []string{"created_at", "updated_at"} {
		raw, _ := list[0][field].(string)
		if _, err := time.Parse(time.RFC3339, raw); err != nil {
			t.Fatalf("%s = %q, want RFC3339", field, raw)
		}
	}

	// A different browser (fresh anonymous cookie) sees nothing.
	other := newJarClient(t)
	resp, body = webDo(t, other, "GET", env.ts.URL+"/api/conversations", nil, withCookie("go_agent_web", "ccc"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty list = %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), `"conversations":[]`) {
		t.Fatalf("empty list body = %s, want an empty array", body)
	}

	// Detail of an owned conversation: only user/assistant, in seq order.
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations/conv_one", nil, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail = %d %s", resp.StatusCode, body)
	}
	detail := decodeWebBody(t, body)
	if detail["id"] != "conv_one" || detail["title"] != "第一則" {
		t.Fatalf("detail meta = %v", detail)
	}
	msgs, _ := detail["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v, want user+assistant only (tool and summary skipped)", detail["messages"])
	}
	for i, want := range []string{"user", "assistant"} {
		m, _ := msgs[i].(map[string]any)
		if m["role"] != want {
			t.Fatalf("message %d role = %v, want %q (seq order)", i, m["role"], want)
		}
		raw, _ := m["created_at"].(string)
		if _, err := time.Parse(time.RFC3339, raw); err != nil {
			t.Fatalf("message %d created_at = %q, want RFC3339", i, raw)
		}
	}

	// Somebody else's conversation is indistinguishable from a missing one.
	for _, path := range []string{"/api/conversations/conv_other", "/api/conversations/conv_missing", "/api/conversations/bad!id"} {
		resp, body = webDo(t, c, "GET", env.ts.URL+path, nil, withGuest)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s = %d %s, want 404", path, resp.StatusCode, body)
		}
		if got := decodeWebBody(t, body)["code"]; got != "not_found" {
			t.Fatalf("%s code = %v, want not_found", path, got)
		}
	}
}

func TestWebConversationsMemberIsolation(t *testing.T) {
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		sid := ""
		if c, err := r.Cookie("tos_sess"); err == nil {
			sid = c.Value
		}
		switch sid {
		case "s-42":
			_, _ = io.WriteString(w, `{"user_id":42,"username":"alice"}`)
		case "s-43":
			_, _ = io.WriteString(w, `{"user_id":43,"username":"bob"}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(check.Close)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			Auth: WebUIAuthSettings{CheckURL: check.URL, Cookies: []string{"tos_sess"}, UserIDField: "user_id"},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	seedWebConversation(t, env, webMemberPrefix+hashID("42"), "conv_m42", "A 的對話", "user", "assistant")
	seedWebConversation(t, env, webMemberPrefix+hashID("43"), "conv_m43", "B 的對話", "user", "assistant")
	seedWebConversation(t, env, "a_someone", "conv_anon", "匿名訪客的", "user", "assistant")

	c := newJarClient(t)
	resp, body := webDo(t, c, "GET", env.ts.URL+"/api/conversations", nil, withCookie("tos_sess", "s-42"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member list = %d %s", resp.StatusCode, body)
	}
	list := decodeConversations(t, body)
	if len(list) != 1 || list[0]["id"] != "conv_m42" {
		t.Fatalf("member 42 conversations = %v, want only conv_m42", list)
	}

	// Neither another member's conversation nor an anonymous conversation is
	// readable by member 42.
	for _, conv := range []string{"conv_m43", "conv_anon"} {
		resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations/"+conv, nil, withCookie("tos_sess", "s-42"))
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("member 42 reading %s = %d %s, want 404", conv, resp.StatusCode, body)
		}
	}

	// The anonymous browser cannot read a member's conversation either, and
	// its own list stays empty.
	anon := newJarClient(t)
	guest := withCookie("go_agent_web", "zzz")
	resp, body = webDo(t, anon, "GET", env.ts.URL+"/api/conversations", nil, guest)
	if resp.StatusCode != http.StatusOK || len(decodeConversations(t, body)) != 0 {
		t.Fatalf("anonymous list = %d %s, want empty", resp.StatusCode, body)
	}
	resp, _ = webDo(t, anon, "GET", env.ts.URL+"/api/conversations/conv_m42", nil, guest)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("anonymous reading conv_m42 = %d, want 404", resp.StatusCode)
	}
}

func TestWebConversationsTitleTruncation(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	long := strings.Repeat("長", 80)
	seedWebConversation(t, env, "a_aaa", "conv_long", long, "user")
	seedWebConversation(t, env, "a_aaa", "conv_multiline", "  first\nsecond\tthird  ", "user")

	c := newJarClient(t)
	resp, body := webDo(t, c, "GET", env.ts.URL+"/api/conversations", nil, withCookie("go_agent_web", "aaa"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d %s", resp.StatusCode, body)
	}
	list := decodeConversations(t, body)
	byID := map[string]string{}
	for _, row := range list {
		id, _ := row["id"].(string)
		title, _ := row["title"].(string)
		byID[id] = title
	}
	want := strings.Repeat("長", webConversationTitleRunes-1) + "…"
	if byID["conv_long"] != want {
		t.Fatalf("long title = %q (%d runes), want %d runes ending in …", byID["conv_long"], len([]rune(byID["conv_long"])), webConversationTitleRunes)
	}
	if byID["conv_multiline"] != "first second third" {
		t.Fatalf("multiline title = %q, want whitespace collapsed", byID["conv_multiline"])
	}
}

func TestWebConversationsArchiveUnarchiveAndDelete(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	seedWebConversation(t, env, "a_aaa", "conv_one", "第一則", "user", "assistant")
	seedWebConversation(t, env, "a_bbb", "conv_other", "別人的", "user", "assistant")

	c := newJarClient(t)
	withGuest := withCookie("go_agent_web", "aaa")

	// Cross-origin PATCH and DELETE must fail closed.
	resp, _ := webDo(t, c, "PATCH", env.ts.URL+"/api/conversations/conv_one", map[string]any{"archived": true}, func(r *http.Request) {
		withGuest(r)
		r.Header.Set("Origin", "https://evil.example")
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin PATCH = %d, want 403", resp.StatusCode)
	}
	resp, _ = webDo(t, c, "DELETE", env.ts.URL+"/api/conversations/conv_one", nil, func(r *http.Request) {
		withGuest(r)
		r.Header.Set("Origin", "https://evil.example")
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin DELETE = %d, want 403", resp.StatusCode)
	}

	// Bad archived filter query returns 400.
	resp, _ = webDo(t, c, "GET", env.ts.URL+"/api/conversations?archived=bogus", nil, withGuest)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad filter = %d, want 400", resp.StatusCode)
	}

	// Missing archived field on PATCH returns 400.
	resp, _ = webDo(t, c, "PATCH", env.ts.URL+"/api/conversations/conv_one", map[string]any{}, withGuest)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing archived field = %d, want 400", resp.StatusCode)
	}

	// Foreign or missing id returns 404 on PATCH and DELETE.
	for _, path := range []string{"/api/conversations/conv_other", "/api/conversations/conv_missing", "/api/conversations/bad!id"} {
		resp, _ = webDo(t, c, "PATCH", env.ts.URL+path, map[string]any{"archived": true}, withGuest)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("PATCH %s = %d, want 404", path, resp.StatusCode)
		}
		resp, _ = webDo(t, c, "DELETE", env.ts.URL+path, nil, withGuest)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("DELETE %s = %d, want 404", path, resp.StatusCode)
		}
	}

	// Archive owned conversation -> disappears from active list, appears in ?archived=true, readable with archived_at.
	resp, body := webDo(t, c, "PATCH", env.ts.URL+"/api/conversations/conv_one", map[string]any{"archived": true}, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive = %d %s", resp.StatusCode, body)
	}
	patchBody := decodeWebBody(t, body)
	if patchBody["archived"] != true || patchBody["archived_at"] == "" {
		t.Fatalf("archive body = %v", patchBody)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations", nil, withGuest)
	if len(decodeConversations(t, body)) != 0 {
		t.Fatalf("active list after archive = %s, want empty", body)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations?archived=true", nil, withGuest)
	if archList := decodeConversations(t, body); len(archList) != 1 || archList[0]["id"] != "conv_one" {
		t.Fatalf("archived list = %s, want conv_one", body)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations/conv_one", nil, withGuest)
	if resp.StatusCode != http.StatusOK || decodeWebBody(t, body)["archived_at"] == "" {
		t.Fatalf("detail of archived = %d %s", resp.StatusCode, body)
	}

	// Unarchive -> back to active list.
	resp, body = webDo(t, c, "PATCH", env.ts.URL+"/api/conversations/conv_one", map[string]any{"archived": false}, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unarchive = %d %s", resp.StatusCode, body)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations", nil, withGuest)
	if actList := decodeConversations(t, body); len(actList) != 1 || actList[0]["id"] != "conv_one" {
		t.Fatalf("active list after unarchive = %s, want conv_one", body)
	}

	// Delete -> gone from both active and archived, GET/DELETE return 404.
	resp, body = webDo(t, c, "DELETE", env.ts.URL+"/api/conversations/conv_one", nil, withGuest)
	if resp.StatusCode != http.StatusOK || decodeWebBody(t, body)["deleted"] != true {
		t.Fatalf("delete = %d %s", resp.StatusCode, body)
	}
	resp, _ = webDo(t, c, "GET", env.ts.URL+"/api/conversations/conv_one", nil, withGuest)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", resp.StatusCode)
	}
	resp, _ = webDo(t, c, "DELETE", env.ts.URL+"/api/conversations/conv_one", nil, withGuest)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", resp.StatusCode)
	}
}

func TestWebConversationReplyUnarchivesOnSuccess(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 5}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	seedWebConversation(t, env, "a_aaa", "conv_arch_reply", "舊對話", "user", "assistant")
	c := newJarClient(t)
	withGuest := withCookie("go_agent_web", "aaa")

	resp, _ := webDo(t, c, "PATCH", env.ts.URL+"/api/conversations/conv_arch_reply", map[string]any{"archived": true}, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive = %d", resp.StatusCode)
	}
	// Continuing an archived conversation succeeds and moves it back to active history.
	resp, body := webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{
		"message":         "繼續討論",
		"conversation_id": "conv_arch_reply",
	}, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ask = %d %s", resp.StatusCode, body)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations", nil, withGuest)
	if act := decodeConversations(t, body); len(act) != 1 || act[0]["id"] != "conv_arch_reply" {
		t.Fatalf("active list after reply = %s, want conv_arch_reply unarchived", body)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations?archived=true", nil, withGuest)
	if len(decodeConversations(t, body)) != 0 {
		t.Fatalf("archived list after reply = %s, want empty", body)
	}
}

// seedWebConversationMessages creates one webui session with explicit
// (role, content) messages so search and rewind tests can assert exact bodies.
func seedWebConversationMessages(t *testing.T, env *testEnv, guest, conv, title string, msgs ...[2]string) string {
	t.Helper()
	ctx := context.Background()
	sess := &store.Session{
		Source:         SessionSource,
		ExternalChatID: WebUIClient + "|" + guest + "|" + conv,
		Title:          title,
		Provider:       "test",
		Model:          "test",
	}
	if err := env.st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for _, m := range msgs {
		if err := env.st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: m[0], Content: m[1]}); err != nil {
			t.Fatalf("AppendMessage(%s): %v", m[0], err)
		}
	}
	return sess.ID
}

// stampWebSession pins a session's created_at/updated_at (and therefore its
// place in the conversation's ordering) using the store's fixed UTC layout.
func stampWebSession(t *testing.T, env *testEnv, sessionID string, at time.Time) {
	t.Helper()
	stamp := at.UTC().Format("2006-01-02 15:04:05.000000")
	if _, err := env.st.DB().Exec(`UPDATE sessions SET created_at = ?, updated_at = ? WHERE id = ?`, stamp, stamp, sessionID); err != nil {
		t.Fatalf("stamp session: %v", err)
	}
}

type conversationsPage struct {
	Conversations []map[string]any `json:"conversations"`
	Total         int              `json:"total"`
	HasMore       bool             `json:"has_more"`
	Limit         int              `json:"limit"`
	Offset        int              `json:"offset"`
}

func decodeConversationsPage(t *testing.T, body []byte) conversationsPage {
	t.Helper()
	var page conversationsPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("decode conversations page %q: %v", body, err)
	}
	return page
}

func conversationPageIDs(page conversationsPage) []string {
	ids := make([]string, 0, len(page.Conversations))
	for _, c := range page.Conversations {
		id, _ := c["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func sameConversationIDs(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// webDetailMessages extracts the messages array from a GET
// /api/conversations/{id} response.
func webDetailMessages(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	detail := decodeWebBody(t, body)
	raw, _ := detail["messages"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, m := range raw {
		mm, _ := m.(map[string]any)
		out = append(out, mm)
	}
	return out
}

func TestWebConversationsSearchAndPagination(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	seed := func(guest, conv, title string, at time.Time, msgs ...[2]string) {
		id := seedWebConversationMessages(t, env, guest, conv, title, msgs...)
		stampWebSession(t, env, id, at)
	}
	seed("a_aaa", "conv_a", "Alpha dragon", base.Add(1*time.Minute),
		[2]string{"user", "hello"}, [2]string{"assistant", "hi"})
	seed("a_aaa", "conv_b", "Beta team", base.Add(2*time.Minute),
		[2]string{"user", "我的隊伍怎麼搭"}, [2]string{"assistant", "建議使用黑狗當隊長"})
	seed("a_aaa", "conv_c", "Gamma 100% sure", base.Add(3*time.Minute),
		[2]string{"user", "xzy"}, [2]string{"assistant", "ok"})
	seed("a_aaa", "conv_d", "Delta", base.Add(4*time.Minute),
		[2]string{"user", "snake_case value"}, [2]string{"assistant", "ok"})
	seed("a_aaa", "conv_e", "Epsilon", base.Add(5*time.Minute),
		[2]string{"user", `C:\data\run`}, [2]string{"assistant", "ok"})
	// Another visitor carrying the same matching words never leaks into a_aaa's list.
	seed("a_bbb", "conv_other", "Alpha dragon other", base.Add(6*time.Minute),
		[2]string{"user", "黑狗"}, [2]string{"assistant", "ok"})
	// A 100-rune message for the q truncation check.
	seed("a_aaa", "conv_long", "Long", base.Add(7*time.Minute),
		[2]string{"user", strings.Repeat("a", webConversationsMaxQueryRunes)}, [2]string{"assistant", "fine"})

	c := newJarClient(t)
	withGuest := withCookie("go_agent_web", "aaa")
	get := func(params url.Values) (*http.Response, []byte) {
		u := env.ts.URL + "/api/conversations"
		if len(params) > 0 {
			u += "?" + params.Encode()
		}
		return webDo(t, c, "GET", u, nil, withGuest)
	}
	wantAll := []string{"conv_long", "conv_e", "conv_d", "conv_c", "conv_b", "conv_a"}

	// No parameters: the full newest-first list plus the pagination fields.
	resp, body := get(nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d %s", resp.StatusCode, body)
	}
	page := decodeConversationsPage(t, body)
	if page.Total != 6 || !sameConversationIDs(conversationPageIDs(page), wantAll) || page.HasMore || page.Limit != webConversationsLimit || page.Offset != 0 {
		t.Fatalf("default list = %+v ids=%v, want total 6, limit %d, has_more false", page, conversationPageIDs(page), webConversationsLimit)
	}

	// limit/offset walks the whole list with no gaps or repeats.
	var walked []string
	for offset := 0; ; offset += 2 {
		resp, body = get(url.Values{"limit": {"2"}, "offset": {strconv.Itoa(offset)}})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("page offset %d = %d %s", offset, resp.StatusCode, body)
		}
		p := decodeConversationsPage(t, body)
		if p.Total != 6 || p.Limit != 2 || p.Offset != offset {
			t.Fatalf("page offset %d meta = total %d limit %d offset %d", offset, p.Total, p.Limit, p.Offset)
		}
		walked = append(walked, conversationPageIDs(p)...)
		wantMore := offset+len(p.Conversations) < 6
		if p.HasMore != wantMore {
			t.Fatalf("page offset %d has_more = %v, want %v", offset, p.HasMore, wantMore)
		}
		if !p.HasMore {
			break
		}
	}
	if !sameConversationIDs(walked, wantAll) {
		t.Fatalf("walked pages = %v, want %v", walked, wantAll)
	}
	// An offset past the end is an empty page with the real total, not an error.
	resp, body = get(url.Values{"limit": {"2"}, "offset": {"6"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("past-end page = %d %s", resp.StatusCode, body)
	}
	if p := decodeConversationsPage(t, body); p.Total != 6 || len(p.Conversations) != 0 || p.HasMore {
		t.Fatalf("past-end page = %+v, want empty with total 6 and has_more false", p)
	}
	// Boundary limits are accepted; blank values mean the defaults.
	resp, body = get(url.Values{"limit": {"1"}})
	if p := decodeConversationsPage(t, body); resp.StatusCode != http.StatusOK || p.Limit != 1 || len(p.Conversations) != 1 || p.Total != 6 {
		t.Fatalf("limit=1 = %d %s", resp.StatusCode, body)
	}
	resp, body = get(url.Values{"limit": {"100"}})
	if p := decodeConversationsPage(t, body); resp.StatusCode != http.StatusOK || p.Limit != 100 {
		t.Fatalf("limit=100 = %d %s", resp.StatusCode, body)
	}
	resp, body = get(url.Values{"limit": {""}, "offset": {""}})
	if p := decodeConversationsPage(t, body); resp.StatusCode != http.StatusOK || p.Limit != webConversationsLimit || p.Offset != 0 {
		t.Fatalf("blank limit/offset = %d %s", resp.StatusCode, body)
	}

	// Search: title, message bodies, literal wildcard characters, no match.
	searchCases := []struct {
		name  string
		query string
		want  []string
		total int
	}{
		{"title ascii case-insensitive", "dragon", []string{"conv_a"}, 1},
		{"title upper case", "DRAGON", []string{"conv_a"}, 1},
		{"assistant chinese substring", "黑狗", []string{"conv_b"}, 1},
		{"user chinese substring", "我的隊伍", []string{"conv_b"}, 1},
		{"percent is literal", "%", []string{"conv_c"}, 1},
		{"percent inside term", "100%", []string{"conv_c"}, 1},
		{"underscore is literal", "_", []string{"conv_d"}, 1},
		{"underscore term", "snake_case", []string{"conv_d"}, 1},
		{"underscore is not a single-char wildcard", "x_y", nil, 0},
		{"backslash is literal", `\`, []string{"conv_e"}, 1},
		{"no result", "no-such-term-xyz", nil, 0},
	}
	for _, tc := range searchCases {
		resp, body = get(url.Values{"q": {tc.query}})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.name, resp.StatusCode, body)
		}
		p := decodeConversationsPage(t, body)
		if p.Total != tc.total || !sameConversationIDs(conversationPageIDs(p), tc.want) || p.HasMore {
			t.Fatalf("%s: q=%q -> ids %v total %d has_more %v, want %v total %d", tc.name, tc.query, conversationPageIDs(p), p.Total, p.HasMore, tc.want, tc.total)
		}
	}

	// Search composes with pagination: "ok" sits in conv_c, conv_d, conv_e.
	resp, body = get(url.Values{"q": {"ok"}, "limit": {"2"}})
	if p := decodeConversationsPage(t, body); p.Total != 3 || !sameConversationIDs(conversationPageIDs(p), []string{"conv_e", "conv_d"}) || !p.HasMore {
		t.Fatalf("q=ok page 1 = %+v ids=%v, want [conv_e conv_d] total 3 has_more true", p, conversationPageIDs(p))
	}
	resp, body = get(url.Values{"q": {"ok"}, "limit": {"2"}, "offset": {"2"}})
	if p := decodeConversationsPage(t, body); p.Total != 3 || !sameConversationIDs(conversationPageIDs(p), []string{"conv_c"}) || p.HasMore {
		t.Fatalf("q=ok page 2 = %+v ids=%v, want [conv_c] total 3 has_more false", p, conversationPageIDs(p))
	}

	// q longer than the cap is truncated to 100 runes (not rejected): 100 "a"s
	// plus "ZZZ" still matches conv_long's 100-rune message.
	resp, body = get(url.Values{"q": {strings.Repeat("a", webConversationsMaxQueryRunes) + "ZZZ"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("long q = %d %s", resp.StatusCode, body)
	}
	if p := decodeConversationsPage(t, body); p.Total != 1 || !sameConversationIDs(conversationPageIDs(p), []string{"conv_long"}) {
		t.Fatalf("long q page = %+v ids=%v, want [conv_long] total 1", p, conversationPageIDs(p))
	}

	// Whitespace-only q behaves like no search.
	resp, body = get(url.Values{"q": {"   "}})
	if p := decodeConversationsPage(t, body); resp.StatusCode != http.StatusOK || p.Total != 6 || len(p.Conversations) != 6 {
		t.Fatalf("blank q = %d %s, want all 6", resp.StatusCode, body)
	}

	// Search composes with archived: archive conv_b, then its match only
	// appears under archived=true and archived=all.
	resp, body = webDo(t, c, "PATCH", env.ts.URL+"/api/conversations/conv_b", map[string]any{"archived": true}, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive conv_b = %d %s", resp.StatusCode, body)
	}
	resp, body = get(url.Values{"q": {"黑狗"}})
	if p := decodeConversationsPage(t, body); p.Total != 0 || len(p.Conversations) != 0 || !strings.Contains(string(body), `"conversations":[]`) {
		t.Fatalf("active q=黑狗 after archive = %s, want empty array total 0", body)
	}
	resp, body = get(url.Values{"q": {"黑狗"}, "archived": {"true"}})
	if p := decodeConversationsPage(t, body); p.Total != 1 || !sameConversationIDs(conversationPageIDs(p), []string{"conv_b"}) {
		t.Fatalf("archived q=黑狗 = %s, want [conv_b] total 1", body)
	}
	resp, body = get(url.Values{"q": {"黑狗"}, "archived": {"all"}})
	if p := decodeConversationsPage(t, body); p.Total != 1 || !sameConversationIDs(conversationPageIDs(p), []string{"conv_b"}) {
		t.Fatalf("all q=黑狗 = %s, want [conv_b] total 1", body)
	}
	resp, body = get(url.Values{"q": {"dragon"}})
	if p := decodeConversationsPage(t, body); p.Total != 1 || !sameConversationIDs(conversationPageIDs(p), []string{"conv_a"}) {
		t.Fatalf("active q=dragon after archiving conv_b = %s, want [conv_a] total 1", body)
	}
	resp, body = get(nil)
	if p := decodeConversationsPage(t, body); p.Total != 5 {
		t.Fatalf("active total after archiving conv_b = %d, want 5", p.Total)
	}
	// Archived pagination over HTTP: archive conv_c later so it sorts first.
	time.Sleep(2 * time.Millisecond)
	resp, body = webDo(t, c, "PATCH", env.ts.URL+"/api/conversations/conv_c", map[string]any{"archived": true}, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive conv_c = %d %s", resp.StatusCode, body)
	}
	resp, body = get(url.Values{"archived": {"true"}, "limit": {"1"}})
	if p := decodeConversationsPage(t, body); p.Total != 2 || !sameConversationIDs(conversationPageIDs(p), []string{"conv_c"}) || !p.HasMore {
		t.Fatalf("archived page 1 = %+v ids=%v, want [conv_c] total 2 has_more true", p, conversationPageIDs(p))
	}
	resp, body = get(url.Values{"archived": {"true"}, "limit": {"1"}, "offset": {"1"}})
	if p := decodeConversationsPage(t, body); p.Total != 2 || !sameConversationIDs(conversationPageIDs(p), []string{"conv_b"}) || p.HasMore {
		t.Fatalf("archived page 2 = %+v ids=%v, want [conv_b] total 2 has_more false", p, conversationPageIDs(p))
	}

	// Invalid limit/offset answer 400 bad_request.
	for _, query := range []string{"limit=0", "limit=101", "limit=-1", "limit=abc", "limit=1.5", "offset=-1", "offset=abc", "limit=2&offset=-3"} {
		resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations?"+query, nil, withGuest)
		if resp.StatusCode != http.StatusBadRequest || decodeWebBody(t, body)["code"] != "bad_request" {
			t.Fatalf("?%s = %d %s, want 400 bad_request", query, resp.StatusCode, body)
		}
	}
}

func TestWebConversationRewind(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 50}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

	// Two full turns: q1/a1, then q2 + tool-call step (empty text) + tool + a2.
	sessID := seedWebConversationMessages(t, env, "a_aaa", "conv_rw", "Rewind chat",
		[2]string{"user", "q1"}, [2]string{"assistant", "a1"},
		[2]string{"user", "q2"}, [2]string{"assistant", ""}, [2]string{"tool", "t2"}, [2]string{"assistant", "a2"})
	stampWebSession(t, env, sessID, base)
	// Another visitor's conversation must be untouchable.
	seedWebConversationMessages(t, env, "a_bbb", "conv_other", "Other",
		[2]string{"user", "x"}, [2]string{"assistant", "y"})
	// Assistant-only traffic: the conversation exists but has no turn to remove.
	seedWebConversationMessages(t, env, "a_aaa", "conv_no_user", "Assistant only",
		[2]string{"assistant", "orphan reply"}, [2]string{"tool", "t"})
	// Last turn failed after the user message: only the user message is there.
	failedID := seedWebConversationMessages(t, env, "a_aaa", "conv_failed", "Failed",
		[2]string{"user", "q1"}, [2]string{"assistant", "a1"}, [2]string{"user", "q2-no-reply"})
	stampWebSession(t, env, failedID, base.Add(time.Minute))
	seedWebConversationMessages(t, env, "a_aaa", "conv_emptybody", "Empty body",
		[2]string{"user", "q"}, [2]string{"assistant", "a"})
	// Multi-session conversation: s1 (older) and s2 (newer, idle reset).
	s1 := seedWebConversationMessages(t, env, "a_aaa", "conv_split", "First",
		[2]string{"user", "old q"}, [2]string{"assistant", "old a"})
	s2 := seedWebConversationMessages(t, env, "a_aaa", "conv_split", "Second",
		[2]string{"user", "new q"}, [2]string{"assistant", "new a"})
	stampWebSession(t, env, s1, base.Add(10*time.Minute))
	stampWebSession(t, env, s2, base.Add(time.Hour))

	c := newJarClient(t)
	withGuest := withCookie("go_agent_web", "aaa")

	// Cross-origin POST fails closed, same as PATCH.
	resp, _ := webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_rw/rewind", map[string]any{}, func(r *http.Request) {
		withGuest(r)
		r.Header.Set("Origin", "https://evil.example")
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin rewind = %d, want 403", resp.StatusCode)
	}
	// Content-Type must be application/json, same as PATCH.
	resp, _ = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_rw/rewind", nil, withGuest)
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("rewind without JSON content type = %d, want 415", resp.StatusCode)
	}
	// Body is bounded like PATCH's.
	resp, _ = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_rw/rewind", map[string]any{"pad": strings.Repeat("x", webConversationPatchMaxBytes+1)}, withGuest)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized rewind body = %d, want 413", resp.StatusCode)
	}
	// Malformed JSON is rejected without touching the conversation.
	badReq, err := http.NewRequest("POST", env.ts.URL+"/api/conversations/conv_rw/rewind", strings.NewReader(`{"oops":`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	badReq.Header.Set("Content-Type", "application/json")
	badReq.AddCookie(&http.Cookie{Name: "go_agent_web", Value: "aaa"})
	badResp, err := c.Do(badReq)
	if err != nil {
		t.Fatalf("malformed rewind body request: %v", err)
	}
	_, _ = io.ReadAll(badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed rewind body = %d, want 400", badResp.StatusCode)
	}

	// Foreign, missing and malformed ids answer 404 not_found.
	for _, path := range []string{"/api/conversations/conv_other/rewind", "/api/conversations/conv_missing/rewind", "/api/conversations/bad!id/rewind"} {
		resp, body := webDo(t, c, "POST", env.ts.URL+path, map[string]any{}, withGuest)
		if resp.StatusCode != http.StatusNotFound || decodeWebBody(t, body)["code"] != "not_found" {
			t.Fatalf("POST %s = %d %s, want 404 not_found", path, resp.StatusCode, body)
		}
	}

	// Nothing to rewind: 409 no_turn, and the conversation is left untouched.
	resp, body := webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_no_user/rewind", map[string]any{}, withGuest)
	if resp.StatusCode != http.StatusConflict || decodeWebBody(t, body)["code"] != "no_turn" {
		t.Fatalf("rewind assistant-only = %d %s, want 409 no_turn", resp.StatusCode, body)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations/conv_no_user", nil, withGuest)
	if resp.StatusCode != http.StatusOK || len(webDetailMessages(t, body)) != 1 {
		t.Fatalf("assistant-only detail after refused rewind = %d %s, want 200 with the assistant reply", resp.StatusCode, body)
	}

	// First rewind removes the last turn: user q2 + empty assistant step + tool + a2.
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_rw/rewind", map[string]any{}, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rewind 1 = %d %s", resp.StatusCode, body)
	}
	out := decodeWebBody(t, body)
	if out["ok"] != true || out["removed"] != float64(4) || out["conversation_id"] != "conv_rw" {
		t.Fatalf("rewind 1 body = %v, want ok/removed 4/conversation_id conv_rw", out)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations/conv_rw", nil, withGuest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail after rewind 1 = %d %s", resp.StatusCode, body)
	}
	msgs := webDetailMessages(t, body)
	if len(msgs) != 2 || msgs[0]["role"] != "user" || msgs[0]["content"] != "q1" || msgs[1]["role"] != "assistant" || msgs[1]["content"] != "a1" {
		t.Fatalf("detail after rewind 1 = %v, want only the first turn q1/a1", msgs)
	}

	// Second rewind peels the first turn; the emptied session removes the
	// conversation, so detail and another rewind answer 404.
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_rw/rewind", map[string]any{}, withGuest)
	if resp.StatusCode != http.StatusOK || decodeWebBody(t, body)["removed"] != float64(2) {
		t.Fatalf("rewind 2 = %d %s, want 200 removed 2", resp.StatusCode, body)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations/conv_rw", nil, withGuest)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("detail after final rewind = %d %s, want 404", resp.StatusCode, body)
	}
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_rw/rewind", map[string]any{}, withGuest)
	if resp.StatusCode != http.StatusNotFound || decodeWebBody(t, body)["code"] != "not_found" {
		t.Fatalf("rewind on removed conversation = %d %s, want 404 not_found", resp.StatusCode, body)
	}
	if _, err := env.st.GetSession(context.Background(), sessID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("store session after final rewind = %v, want ErrNotFound", err)
	}

	// A failed turn holding only the user message is removable too.
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_failed/rewind", map[string]any{}, withGuest)
	if resp.StatusCode != http.StatusOK || decodeWebBody(t, body)["removed"] != float64(1) {
		t.Fatalf("rewind failed turn = %d %s, want 200 removed 1", resp.StatusCode, body)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations/conv_failed", nil, withGuest)
	if msgs := webDetailMessages(t, body); resp.StatusCode != http.StatusOK || len(msgs) != 2 || msgs[1]["content"] != "a1" {
		t.Fatalf("detail after failed-turn rewind = %d %s, want the first turn intact", resp.StatusCode, body)
	}

	// The JSON body may be empty as long as Content-Type is application/json.
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_emptybody/rewind", nil, func(r *http.Request) {
		withGuest(r)
		r.Header.Set("Content-Type", "application/json")
	})
	if resp.StatusCode != http.StatusOK || decodeWebBody(t, body)["removed"] != float64(2) {
		t.Fatalf("rewind with empty body = %d %s, want 200 removed 2", resp.StatusCode, body)
	}

	// Multi-session: the newest session's turn goes first; the conversation
	// falls back to the older session, and a second rewind empties it.
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_split/rewind", map[string]any{}, withGuest)
	if resp.StatusCode != http.StatusOK || decodeWebBody(t, body)["removed"] != float64(2) {
		t.Fatalf("multi-session rewind 1 = %d %s, want 200 removed 2", resp.StatusCode, body)
	}
	if _, err := env.st.GetSession(context.Background(), s2); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("emptied newer session = %v, want ErrNotFound", err)
	}
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations/conv_split", nil, withGuest)
	msgs = webDetailMessages(t, body)
	if resp.StatusCode != http.StatusOK || len(msgs) != 2 || msgs[0]["content"] != "old q" || msgs[1]["content"] != "old a" {
		t.Fatalf("detail after multi-session rewind 1 = %d %s, want the older session's turn", resp.StatusCode, body)
	}
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_split/rewind", map[string]any{}, withGuest)
	if resp.StatusCode != http.StatusOK || decodeWebBody(t, body)["removed"] != float64(2) {
		t.Fatalf("multi-session rewind 2 = %d %s, want 200 removed 2", resp.StatusCode, body)
	}
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/conversations/conv_split/rewind", map[string]any{}, withGuest)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("multi-session rewind 3 = %d %s, want 404", resp.StatusCode, body)
	}
	if _, err := env.st.GetSession(context.Background(), s1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("older session after final rewind = %v, want ErrNotFound", err)
	}
	// The other visitor's conversation was never touched.
	resp, body = webDo(t, c, "GET", env.ts.URL+"/api/conversations/conv_other", nil, withCookie("go_agent_web", "bbb"))
	if resp.StatusCode != http.StatusOK || len(webDetailMessages(t, body)) != 2 {
		t.Fatalf("other visitor conversation = %d %s, want intact", resp.StatusCode, body)
	}
}
