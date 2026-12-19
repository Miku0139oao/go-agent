package mcpserve

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

const adminConvTestToken = "machine-secret"

func adminConvEnv(t *testing.T, token string) *testEnv {
	t.Helper()
	return newTestEnv(t, func(d *Deps) {
		d.WebUI.InternalToken = token
	})
}

func adminConvGet(t *testing.T, env *testEnv, path, token string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, env.ts.URL+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("X-Internal-Token", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, body
}

func seedAdminConvSession(t *testing.T, env *testEnv, source, guest, conv, title string, msgs ...*store.Message) string {
	t.Helper()
	sess := &store.Session{
		Source:         source,
		ExternalChatID: WebUIClient + "|" + guest + "|" + conv,
		Title:          title,
		Provider:       "fake",
		Model:          "fake-model",
	}
	if err := env.st.CreateSession(context.Background(), sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for _, m := range msgs {
		m.SessionID = sess.ID
		if err := env.st.AppendMessage(context.Background(), m); err != nil {
			t.Fatalf("AppendMessage(%s): %v", m.Role, err)
		}
	}
	return sess.ID
}

func TestAdminConversationsRequiresInternalToken(t *testing.T) {
	env := adminConvEnv(t, adminConvTestToken)
	for _, token := range []string{"", "wrong-token"} {
		resp, body := adminConvGet(t, env, AdminConversationsPath, token)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("token %q: status = %d, want 403 (body %q)", token, resp.StatusCode, body)
		}
		var p errorPayload
		if err := json.Unmarshal(body, &p); err != nil || p.Code != "forbidden" {
			t.Fatalf("token %q: error payload = %q (%v)", token, body, err)
		}
	}
	// An unset machine token fails closed even when the caller sends an empty
	// header.
	unset := adminConvEnv(t, "")
	resp, body := adminConvGet(t, unset, AdminConversationsPath, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unset token: status = %d, want 403 (body %q)", resp.StatusCode, body)
	}
	// The routes are read-only: POST is not a route.
	req, _ := http.NewRequest(http.MethodPost, env.ts.URL+AdminConversationsPath, nil)
	req.Header.Set("X-Internal-Token", adminConvTestToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", resp.StatusCode)
	}
}

func TestAdminConversationsListAndDetail(t *testing.T) {
	env := adminConvEnv(t, adminConvTestToken)
	ctx := context.Background()

	memberID := seedAdminConvSession(t, env, SessionSource, "u_abcdef0123456789abcdef0123456789", "conv_member1", "會員 狂三 問題",
		&store.Message{Role: "user", Content: "你好，想問狂三"},
		&store.Message{Role: "assistant", Content: "", ToolCallsJSON: `[{"id":"call_1","name":"mcp_shop_tos_get_card","arguments":"{\"card\": \"11330\"}"}]`},
		&store.Message{Role: "tool", ToolName: "mcp_shop_tos_get_card", ToolCallID: "call_1", Content: `{"card":{"id":11330,"name":"夢魘 ‧ 時崎狂三"}}`},
		&store.Message{Role: "assistant", Content: "這是狂三的資料。"},
	)
	time.Sleep(3 * time.Millisecond)
	anonID := seedAdminConvSession(t, env, SessionSource, "a_cookie123", "conv_anon1", "匿名 歌姬 問題",
		&store.Message{Role: "user", Content: "歌姬地獄級怎麼打"},
		&store.Message{Role: "assistant", Content: "先看敵技。"},
	)
	// Sessions outside the web UI's conversation log: other sources and
	// other external-chat clients stay hidden even with a valid shape.
	otherSourceID := seedAdminConvSession(t, env, "discord", "u_abcdef0123456789abcdef0123456789", "conv_discord", "Discord",
		&store.Message{Role: "user", Content: "hi"})
	otherClient := &store.Session{Source: SessionSource, ExternalChatID: "telegram|u_x|conv_tg", Title: "TG", Provider: "fake", Model: "fake-model"}
	if err := env.st.CreateSession(ctx, otherClient); err != nil {
		t.Fatalf("CreateSession(other client): %v", err)
	}
	if err := env.st.AppendMessage(ctx, &store.Message{SessionID: otherClient.ID, Role: "user", Content: "hi"}); err != nil {
		t.Fatalf("AppendMessage(other client): %v", err)
	}
	// A session without a user message is not a conversation (same rule as
	// the visitor-facing history).
	noUserID := seedAdminConvSession(t, env, SessionSource, "u_abcdef0123456789abcdef0123456789", "conv_nouser", "No user",
		&store.Message{Role: "assistant", Content: "orphan"})

	// List everything.
	resp, body := adminConvGet(t, env, AdminConversationsPath, adminConvTestToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d body %s", resp.StatusCode, body)
	}
	var list adminConversationListJSON
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode list: %v (%s)", err, body)
	}
	if list.Total != 2 || len(list.Conversations) != 2 {
		t.Fatalf("list total=%d len=%d, want 2: %s", list.Total, len(list.Conversations), body)
	}
	// Newest activity first: the anonymous conversation was seeded last.
	if list.Conversations[0].SessionID != anonID || list.Conversations[1].SessionID != memberID {
		t.Fatalf("list order = %+v", list.Conversations)
	}
	if list.Limit != adminConversationsDefaultLimit || list.Offset != 0 {
		t.Fatalf("list limit/offset = %d/%d", list.Limit, list.Offset)
	}
	anon := list.Conversations[0]
	if anon.Kind != "anon" || anon.Guest != "a_cookie123" || anon.ConversationID != "conv_anon1" || anon.Title != "匿名 歌姬 問題" {
		t.Fatalf("anon row = %+v", anon)
	}
	if anon.MessageCount != 2 || anon.UserMessages != 1 || anon.AssistantMessages != 1 || anon.ToolMessages != 0 {
		t.Fatalf("anon counts = %+v", anon)
	}
	if anon.CreatedAt == "" || anon.UpdatedAt == "" || anon.ArchivedAt != "" {
		t.Fatalf("anon timestamps = %+v", anon)
	}
	member := list.Conversations[1]
	if member.Kind != "member" || member.Guest != "u_abcdef0123456789abcdef0123456789" || member.ConversationID != "conv_member1" {
		t.Fatalf("member row = %+v", member)
	}
	if member.MessageCount != 4 || member.UserMessages != 1 || member.AssistantMessages != 2 || member.ToolMessages != 1 {
		t.Fatalf("member counts = %+v", member)
	}

	// Kind filter.
	_, body = adminConvGet(t, env, AdminConversationsPath+"?kind=member", adminConvTestToken)
	var members adminConversationListJSON
	if err := json.Unmarshal(body, &members); err != nil || members.Total != 1 || len(members.Conversations) != 1 || members.Conversations[0].SessionID != memberID {
		t.Fatalf("kind=member = %s (%v)", body, err)
	}
	_, body = adminConvGet(t, env, AdminConversationsPath+"?kind=anon", adminConvTestToken)
	var anons adminConversationListJSON
	if err := json.Unmarshal(body, &anons); err != nil || anons.Total != 1 || len(anons.Conversations) != 1 || anons.Conversations[0].SessionID != anonID {
		t.Fatalf("kind=anon = %s (%v)", body, err)
	}
	resp, body = adminConvGet(t, env, AdminConversationsPath+"?kind=bogus", adminConvTestToken)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("kind=bogus status = %d, want 400 (%s)", resp.StatusCode, body)
	}

	// Search matches title and message content.
	_, body = adminConvGet(t, env, AdminConversationsPath+"?q=%E7%8B%82%E4%B8%89", adminConvTestToken) // 狂三
	var found adminConversationListJSON
	if err := json.Unmarshal(body, &found); err != nil || found.Total != 1 || len(found.Conversations) != 1 || found.Conversations[0].SessionID != memberID {
		t.Fatalf("q=狂三 = %s (%v)", body, err)
	}
	_, body = adminConvGet(t, env, AdminConversationsPath+"?q=%E6%AD%8C%E5%A7%AC", adminConvTestToken) // 歌姬 (anon title only)
	var foundAnon adminConversationListJSON
	if err := json.Unmarshal(body, &foundAnon); err != nil || foundAnon.Total != 1 || len(foundAnon.Conversations) != 1 || foundAnon.Conversations[0].SessionID != anonID {
		t.Fatalf("q=歌姬 = %s (%v)", body, err)
	}
	// The tool result body is searchable too.
	_, body = adminConvGet(t, env, AdminConversationsPath+"?q=%E5%A4%A2%E9%AD%98", adminConvTestToken) // 夢魘 (tool message content)
	var foundTool adminConversationListJSON
	if err := json.Unmarshal(body, &foundTool); err != nil || foundTool.Total != 1 || foundTool.Conversations[0].SessionID != memberID {
		t.Fatalf("q=夢魘 = %s (%v)", body, err)
	}

	// Pagination keeps the filtered total.
	_, body = adminConvGet(t, env, AdminConversationsPath+"?limit=1&offset=1", adminConvTestToken)
	var paged adminConversationListJSON
	if err := json.Unmarshal(body, &paged); err != nil || paged.Total != 2 || len(paged.Conversations) != 1 || paged.Conversations[0].SessionID != memberID {
		t.Fatalf("limit=1&offset=1 = %s (%v)", body, err)
	}

	// Detail: the full transcript the model saw, tool call and result intact.
	resp, body = adminConvGet(t, env, AdminConversationsPath+"/"+memberID, adminConvTestToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d body %s", resp.StatusCode, body)
	}
	var detail adminConversationDetailJSON
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("decode detail: %v (%s)", err, body)
	}
	if detail.SessionID != memberID || detail.Guest != "u_abcdef0123456789abcdef0123456789" || detail.Kind != "member" ||
		detail.ConversationID != "conv_member1" || detail.Title != "會員 狂三 問題" {
		t.Fatalf("detail header = %+v", detail)
	}
	if detail.Provider != "fake" || detail.Model != "fake-model" || detail.MessageCount != 4 {
		t.Fatalf("detail meta = %+v", detail)
	}
	if detail.UserMessages != 1 || detail.AssistantMessages != 2 || detail.ToolMessages != 1 {
		t.Fatalf("detail counts = %+v", detail)
	}
	if len(detail.Messages) != 4 {
		t.Fatalf("detail messages = %d, want 4", len(detail.Messages))
	}
	roles := []string{"user", "assistant", "tool", "assistant"}
	for i, want := range roles {
		if detail.Messages[i].Role != want || detail.Messages[i].Seq != i+1 {
			t.Fatalf("message[%d] = %+v, want role %s seq %d", i, detail.Messages[i], want, i+1)
		}
	}
	if detail.Messages[0].Content != "你好，想問狂三" {
		t.Fatalf("user content = %q", detail.Messages[0].Content)
	}
	calls := detail.Messages[1].ToolCalls
	if len(calls) != 1 || calls[0].ID != "call_1" || calls[0].Name != "mcp_shop_tos_get_card" || calls[0].Arguments != `{"card": "11330"}` {
		t.Fatalf("assistant tool calls = %+v", detail.Messages[1].ToolCalls)
	}
	toolMsg := detail.Messages[2]
	if toolMsg.ToolName != "mcp_shop_tos_get_card" || toolMsg.ToolCallID != "call_1" || toolMsg.Content != `{"card":{"id":11330,"name":"夢魘 ‧ 時崎狂三"}}` {
		t.Fatalf("tool message = %+v", toolMsg)
	}
	if detail.Messages[3].Content != "這是狂三的資料。" {
		t.Fatalf("final assistant = %+v", detail.Messages[3])
	}

	// The anonymous conversation opens the same way.
	resp, body = adminConvGet(t, env, AdminConversationsPath+"/"+anonID, adminConvTestToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("anon detail status = %d body %s", resp.StatusCode, body)
	}
	var anonDetail adminConversationDetailJSON
	if err := json.Unmarshal(body, &anonDetail); err != nil || anonDetail.Kind != "anon" || len(anonDetail.Messages) != 2 {
		t.Fatalf("anon detail = %s (%v)", body, err)
	}

	// Unknown, malformed and non-web conversation ids.
	resp, body = adminConvGet(t, env, AdminConversationsPath+"/00000000-0000-0000-0000-000000000000", adminConvTestToken)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown id status = %d, want 404 (%s)", resp.StatusCode, body)
	}
	resp, body = adminConvGet(t, env, AdminConversationsPath+"/bad!id", adminConvTestToken)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed id status = %d, want 400 (%s)", resp.StatusCode, body)
	}
	for _, id := range []string{otherSourceID, otherClient.ID, noUserID} {
		resp, body = adminConvGet(t, env, AdminConversationsPath+"/"+id, adminConvTestToken)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("non-web id %s status = %d, want 404 (%s)", id, resp.StatusCode, body)
		}
	}
	// Detail without the machine token is refused before any lookup.
	resp, _ = adminConvGet(t, env, AdminConversationsPath+"/"+memberID, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("detail without token status = %d, want 403", resp.StatusCode)
	}
}
