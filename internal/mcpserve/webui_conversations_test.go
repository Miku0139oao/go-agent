package mcpserve

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
