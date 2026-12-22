package mcpserve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// newProTestEnv builds a web UI test env whose session-check server answers
// plan="pro" for cookies containing "tos_sess=pro" and plan="free" otherwise.
func newProTestEnv(t *testing.T, mutate func(*Deps)) *testEnv {
	t.Helper()
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Header.Get("Cookie"), "tos_sess=pro") {
			_, _ = io.WriteString(w, `{"user_id":42,"username":"pro","plan":"pro","mcp_token":"tok-pro"}`)
			return
		}
		_, _ = io.WriteString(w, `{"user_id":44,"username":"free","plan":"free","mcp_token":"tok-free"}`)
	}))
	t.Cleanup(check.Close)
	return newTestEnv(t, func(d *Deps) {
		d.Limits.PerGuestConcurrency = 1
		d.Limits.ProConcurrency = 3
		d.Limits.GlobalConcurrency = 8
		d.Limits.PerGuestPerMinute = 1000
		d.Limits.GlobalPerDay = 1000
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, MemberPerDay: 50,
			Auth: WebUIAuthSettings{
				CheckURL:      check.URL,
				Cookies:       []string{"tos_sess"},
				UserIDField:   "user_id",
				NameField:     "username",
				MCPTokenField: "mcp_token",
				Cache:         time.Minute,
			},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
		if mutate != nil {
			mutate(d)
		}
	})
}

type webAskResult struct {
	status int
	code   string
	conv   string
	reply  string
}

// postWebAsk is safe to call from a non-test goroutine: it reports transport
// errors in the result instead of failing the test.
func postWebAsk(client *http.Client, baseURL, cookie string, body map[string]any) webAskResult {
	data, err := json.Marshal(body)
	if err != nil {
		return webAskResult{status: -1, code: err.Error()}
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/ask", bytes.NewReader(data))
	if err != nil {
		return webAskResult{status: -1, code: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "tos_sess", Value: cookie})
	}
	resp, err := client.Do(req)
	if err != nil {
		return webAskResult{status: -1, code: err.Error()}
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	res := webAskResult{status: resp.StatusCode}
	res.code, _ = m["code"].(string)
	res.conv, _ = m["conversation_id"].(string)
	res.reply, _ = m["reply"].(string)
	return res
}

func askAsync(client *http.Client, baseURL, cookie string, body map[string]any) <-chan webAskResult {
	ch := make(chan webAskResult, 1)
	go func() { ch <- postWebAsk(client, baseURL, cookie, body) }()
	return ch
}

func waitTurnStarted(t *testing.T, started <-chan string, want string) {
	t.Helper()
	select {
	case got := <-started:
		if got != want {
			t.Fatalf("started %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("turn %q did not start", want)
	}
}

// blockingTurnFn reports each turn's message on started and waits on release
// (or the turn context) before finishing. The caller closes release once via
// onceCloser so an early t.Fatalf never leaves handlers stuck until the turn
// timeout.
func blockingTurnFn(release <-chan struct{}) (started chan string, fn func(context.Context, string, string, TurnRequest) (*agent.TurnResult, error)) {
	started = make(chan string, 16)
	fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		started <- req.Message
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &agent.TurnResult{FinalText: "ok:" + req.Message, Usage: llm.Usage{InputTokens: 1, OutputTokens: 1}}, nil
	}
	return started, fn
}

func onceCloser(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// TestWebUIProConcurrency: Pro 會員（site session plan="pro"）可用 limits.pro_concurrency
// 在不同對話上同時跑多個回合；免費會員仍受 per_guest_concurrency（1）限制。
// 同一 conversation 的並行會被 conversation gate 擋下（見
// TestWebUIConversationSerialized），所以這裡每個請求帶各自的 conversation_id。
func TestWebUIProConcurrency(t *testing.T) {
	env := newProTestEnv(t, func(d *Deps) { d.TurnLimits.Timeout = 30 * time.Second })
	client := &http.Client{Timeout: 20 * time.Second}
	busyClient := &http.Client{Timeout: 3 * time.Second}
	release := make(chan struct{})
	releaseAll := onceCloser(release)
	defer releaseAll()
	started, fn := blockingTurnFn(release)
	env.turn.fn = fn

	// Pro：不同對話可同時 3 個回合進行中。
	p1 := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": "p1", "conversation_id": "conv_p1"})
	waitTurnStarted(t, started, "p1")
	p2 := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": "p2", "conversation_id": "conv_p2"})
	waitTurnStarted(t, started, "p2")
	p3 := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": "p3", "conversation_id": "conv_p3"})
	waitTurnStarted(t, started, "p3")
	// 第 4 個超過 Pro 上限 → busy。
	if r := postWebAsk(busyClient, env.ts.URL, "pro1", map[string]any{"message": "p4", "conversation_id": "conv_p4"}); r.status != http.StatusServiceUnavailable || r.code != "busy" {
		t.Fatalf("pro 第 4 個回合 = %+v，want 503 busy", r)
	}

	// 免費會員：同時第 2 個回合 → busy。
	f1 := askAsync(client, env.ts.URL, "free1", map[string]any{"message": "f1", "conversation_id": "conv_f1"})
	waitTurnStarted(t, started, "f1")
	if r := postWebAsk(busyClient, env.ts.URL, "free1", map[string]any{"message": "f2", "conversation_id": "conv_f2"}); r.status != http.StatusServiceUnavailable || r.code != "busy" {
		t.Fatalf("free 第 2 個回合 = %+v，want 503 busy", r)
	}

	releaseAll()
	for name, ch := range map[string]<-chan webAskResult{"p1": p1, "p2": p2, "p3": p3, "f1": f1} {
		if r := <-ch; r.status != http.StatusOK {
			t.Fatalf("%s = %+v，want 200", name, r)
		}
	}
}

// TestWebUIConversationSerialized: 同一個 conversation 同時只能有一個進行中的回合。
// Pro 會員還有並發空槽也一樣 → 503 busy；其他對話仍可並行；回合結束後解鎖。
func TestWebUIConversationSerialized(t *testing.T) {
	env := newProTestEnv(t, func(d *Deps) { d.TurnLimits.Timeout = 30 * time.Second })
	client := &http.Client{Timeout: 20 * time.Second}
	busyClient := &http.Client{Timeout: 3 * time.Second}
	release := make(chan struct{})
	releaseAll := onceCloser(release)
	defer releaseAll()
	started, fn := blockingTurnFn(release)
	env.turn.fn = fn

	a1 := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": "a1", "conversation_id": "conv_shared"})
	waitTurnStarted(t, started, "a1")
	if r := postWebAsk(busyClient, env.ts.URL, "pro1", map[string]any{"message": "a2", "conversation_id": "conv_shared"}); r.status != http.StatusServiceUnavailable || r.code != "busy" {
		t.Fatalf("same-conversation turn = %+v, want 503 busy", r)
	}
	// 另一個 conversation 可以並行（Pro 上限 3，目前只佔 1 個）。
	a3 := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": "a3", "conversation_id": "conv_other"})
	waitTurnStarted(t, started, "a3")
	releaseAll()
	if r := <-a1; r.status != http.StatusOK {
		t.Fatalf("a1 = %+v, want 200", r)
	}
	if r := <-a3; r.status != http.StatusOK {
		t.Fatalf("a3 = %+v, want 200", r)
	}
	// 回合結束後 gate 釋放，同一個 conversation 可以再跑。
	if r := postWebAsk(client, env.ts.URL, "pro1", map[string]any{"message": "a4", "conversation_id": "conv_shared"}); r.status != http.StatusOK {
		t.Fatalf("a4 after release = %+v, want 200", r)
	}
	calls := env.turn.callsSnapshot()
	msgs := make([]string, 0, len(calls))
	for _, c := range calls {
		msgs = append(msgs, c.Message)
	}
	if got := strings.Join(msgs, ","); got != "a1,a3,a4" {
		t.Fatalf("turn calls = %v, want [a1 a3 a4] (a2 must never run)", msgs)
	}
}

// TestWebUIMemberAutoResumeSerialized: 登入會員不帶 conversation_id 時的自動續接
// 與回合共用會員前綴 gate，兩個並行的無 id ask 不會各自開新對話；第二個被擋
// busy。明確要求 new_conversation 則可並行，且建立的是另一個對話。
func TestWebUIMemberAutoResumeSerialized(t *testing.T) {
	env := newProTestEnv(t, func(d *Deps) { d.TurnLimits.Timeout = 30 * time.Second })
	client := &http.Client{Timeout: 20 * time.Second}
	busyClient := &http.Client{Timeout: 3 * time.Second}
	started := make(chan string, 16)
	release := make(chan struct{})
	releaseAll := onceCloser(release)
	defer releaseAll()
	// Persist like the real runtime, but only after release: while the first
	// turn is in flight there is no session yet, which is exactly the race two
	// concurrent conversation-less asks used to lose (both minted a new conv).
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		started <- req.Message
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		sid := resumeID
		if sid == "" {
			sess := &store.Session{Source: SessionSource, ExternalChatID: ext, Provider: "fake", Model: "fake-model"}
			if err := env.st.CreateSession(ctx, sess); err != nil {
				return nil, err
			}
			sid = sess.ID
		}
		if err := env.st.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "user", Content: req.Message}); err != nil {
			return nil, err
		}
		if err := env.st.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "assistant", Content: "ok:" + req.Message}); err != nil {
			return nil, err
		}
		return &agent.TurnResult{FinalText: "ok:" + req.Message}, nil
	}

	a1 := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": "hi"})
	waitTurnStarted(t, started, "hi")
	if r := postWebAsk(busyClient, env.ts.URL, "pro1", map[string]any{"message": "again"}); r.status != http.StatusServiceUnavailable || r.code != "busy" {
		t.Fatalf("concurrent member auto-resume ask = %+v, want 503 busy", r)
	}
	// new_conversation 不經會員前綴 gate，可與第一個並行。
	c1 := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": "fresh", "new_conversation": true})
	waitTurnStarted(t, started, "fresh")
	releaseAll()
	r1 := <-a1
	rc := <-c1
	if r1.status != http.StatusOK || rc.status != http.StatusOK {
		t.Fatalf("a1=%+v c1=%+v, want both 200", r1, rc)
	}
	if r1.conv == "" || rc.conv == "" || r1.conv == rc.conv {
		t.Fatalf("conversations a1=%q c1=%q, want two distinct non-empty ids", r1.conv, rc.conv)
	}
	// 依序再問一次（不帶 id）會續接既有對話，不再開新會話。
	r3 := postWebAsk(client, env.ts.URL, "pro1", map[string]any{"message": "third"})
	if r3.status != http.StatusOK || r3.conv == "" {
		t.Fatalf("third ask = %+v, want 200 with conversation", r3)
	}
	calls := env.turn.callsSnapshot()
	if len(calls) != 3 {
		t.Fatalf("turn calls = %d, want 3 (the busy ask must never run)", len(calls))
	}
	if calls[1].Message != "fresh" || calls[2].ResumeID == "" {
		t.Fatalf("calls = %+v, want fresh then a resumed third", calls)
	}
	guest := webMemberPrefix + hashID("42")
	convs, err := env.st.ListWebConversations(context.Background(), SessionSource, WebUIClient, guest, 10)
	if err != nil {
		t.Fatalf("ListWebConversations: %v", err)
	}
	if len(convs) != 2 {
		t.Fatalf("conversations = %d, want 2 (no duplicate auto-resume conversations)", len(convs))
	}
}

// TestWebUIProCapSharedWithTools: /api/tools 與 /api/tool 使用同一個 plan 上限
// （Pro=3、免費=1），與進行中的 /api/ask 回合共用計數。
func TestWebUIProCapSharedWithTools(t *testing.T) {
	env := newProTestEnv(t, func(d *Deps) { d.TurnLimits.Timeout = 30 * time.Second })
	client := &http.Client{Timeout: 20 * time.Second}
	release := make(chan struct{})
	releaseAll := onceCloser(release)
	defer releaseAll()
	started, fn := blockingTurnFn(release)
	env.turn.fn = fn
	member := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "pro-tools"})
		r.Header.Set("X-Forwarded-For", "203.0.113.77")
	}

	p1 := askAsync(client, env.ts.URL, "pro-tools", map[string]any{"message": "p1", "conversation_id": "conv_t1"})
	waitTurnStarted(t, started, "p1")
	p2 := askAsync(client, env.ts.URL, "pro-tools", map[string]any{"message": "p2", "conversation_id": "conv_t2"})
	waitTurnStarted(t, started, "p2")
	// 2 個回合在跑、Pro 上限 3：工具列表仍可用（若工具端點用免費上限 1 就會 busy）。
	resp, body := webDo(t, client, "GET", env.ts.URL+"/api/tools", nil, member)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools while 2 pro turns run = %d %s, want 200", resp.StatusCode, body)
	}
	p3 := askAsync(client, env.ts.URL, "pro-tools", map[string]any{"message": "p3", "conversation_id": "conv_t3"})
	waitTurnStarted(t, started, "p3")
	// 3 個回合佔滿 Pro 上限：工具端點共用上限 → busy。
	resp, body = webDo(t, client, "GET", env.ts.URL+"/api/tools", nil, member)
	if resp.StatusCode != http.StatusServiceUnavailable || decodeWebBody(t, body)["code"] != "busy" {
		t.Fatalf("tools at pro cap = %d %s, want 503 busy", resp.StatusCode, body)
	}
	resp, body = webDo(t, client, "POST", env.ts.URL+"/api/tool", map[string]any{"name": "echo", "arguments": map[string]any{}}, member)
	if resp.StatusCode != http.StatusServiceUnavailable || decodeWebBody(t, body)["code"] != "busy" {
		t.Fatalf("tool at pro cap = %d %s, want 503 busy", resp.StatusCode, body)
	}
	releaseAll()
	for name, ch := range map[string]<-chan webAskResult{"p1": p1, "p2": p2, "p3": p3} {
		if r := <-ch; r.status != http.StatusOK {
			t.Fatalf("%s = %+v, want 200", name, r)
		}
	}
	resp, body = webDo(t, client, "GET", env.ts.URL+"/api/tools", nil, member)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools after release = %d %s, want 200", resp.StatusCode, body)
	}
}

// TestWebUIFailedTurnRollbackAndGateRelease: 失敗回合的回滾只移除自己寫入的
// user 訊息、不影響其他對話，且失敗後 conversation gate 會釋放供下一次使用。
func TestWebUIFailedTurnRollbackAndGateRelease(t *testing.T) {
	env := newProTestEnv(t, func(d *Deps) { d.TurnLimits.Timeout = 30 * time.Second })
	client := &http.Client{Timeout: 20 * time.Second}
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		sid := resumeID
		if sid == "" {
			sess := &store.Session{Source: SessionSource, ExternalChatID: ext, Provider: "fake", Model: "fake-model"}
			if err := env.st.CreateSession(ctx, sess); err != nil {
				return nil, err
			}
			sid = sess.ID
		}
		if err := env.st.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "user", Content: req.Message}); err != nil {
			return nil, err
		}
		if req.Message == "boom" {
			return nil, errors.New("boom")
		}
		if err := env.st.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "assistant", Content: "ok:" + req.Message}); err != nil {
			return nil, err
		}
		return &agent.TurnResult{FinalText: "ok:" + req.Message}, nil
	}

	guest := webMemberPrefix + hashID("42")
	st := env.st
	msgCount := func(conv string) int {
		t.Helper()
		ext := WebUIClient + "|" + guest + "|" + conv
		sess, err := st.FindLatestSessionByExternalChat(context.Background(), SessionSource, ext)
		if err != nil || sess == nil {
			t.Fatalf("session for %s: %v", conv, err)
		}
		msgs, err := st.GetActiveMessages(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("messages for %s: %v", conv, err)
		}
		return len(msgs)
	}

	if r := postWebAsk(client, env.ts.URL, "pro1", map[string]any{"message": "ok1", "conversation_id": "conv_keep"}); r.status != http.StatusOK {
		t.Fatalf("ok1 = %+v, want 200", r)
	}
	if r := postWebAsk(client, env.ts.URL, "pro1", map[string]any{"message": "ok-other", "conversation_id": "conv_other"}); r.status != http.StatusOK {
		t.Fatalf("ok-other = %+v, want 200", r)
	}
	if r := postWebAsk(client, env.ts.URL, "pro1", map[string]any{"message": "boom", "conversation_id": "conv_keep"}); r.status != http.StatusInternalServerError || r.code != "internal" {
		t.Fatalf("boom = %+v, want 500 internal", r)
	}
	if got := msgCount("conv_keep"); got != 2 {
		t.Fatalf("conv_keep messages after rollback = %d, want 2 (the failed turn's user message removed)", got)
	}
	if got := msgCount("conv_other"); got != 2 {
		t.Fatalf("conv_other messages = %d, want 2 (other conversation untouched)", got)
	}
	// 失敗後 gate 已釋放：同一對話可再跑並續接原 session。
	if r := postWebAsk(client, env.ts.URL, "pro1", map[string]any{"message": "ok2", "conversation_id": "conv_keep"}); r.status != http.StatusOK {
		t.Fatalf("ok2 after failed turn = %+v, want 200", r)
	}
	if got := msgCount("conv_keep"); got != 4 {
		t.Fatalf("conv_keep messages after retry = %d, want 4", got)
	}
}

// TestWebUIProConcurrencyUnlimited: a negative pro_concurrency disables the
// Pro per-visitor cap (bounded only by global_concurrency); free members keep
// per_guest_concurrency.
func TestWebUIProConcurrencyUnlimited(t *testing.T) {
	env := newProTestEnv(t, func(d *Deps) {
		d.TurnLimits.Timeout = 30 * time.Second
		d.Limits.ProConcurrency = -1
		d.Limits.GlobalConcurrency = 8
	})
	client := &http.Client{Timeout: 20 * time.Second}
	busyClient := &http.Client{Timeout: 3 * time.Second}
	release := make(chan struct{})
	releaseAll := onceCloser(release)
	defer releaseAll()
	started, fn := blockingTurnFn(release)
	env.turn.fn = fn

	var chs []<-chan webAskResult
	for _, msg := range []string{"u1", "u2", "u3", "u4", "u5"} {
		ch := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": msg, "conversation_id": "conv_" + msg})
		waitTurnStarted(t, started, msg)
		chs = append(chs, ch)
	}
	// 免費會員仍受 per_guest_concurrency=1 限制。
	f1 := askAsync(client, env.ts.URL, "free1", map[string]any{"message": "f1", "conversation_id": "conv_f1"})
	waitTurnStarted(t, started, "f1")
	if r := postWebAsk(busyClient, env.ts.URL, "free1", map[string]any{"message": "f2", "conversation_id": "conv_f2"}); r.status != http.StatusServiceUnavailable || r.code != "busy" {
		t.Fatalf("free 第 2 個回合 = %+v, want 503 busy", r)
	}
	releaseAll()
	for i, ch := range chs {
		if r := <-ch; r.status != http.StatusOK {
			t.Fatalf("pro turn %d = %+v, want 200", i+1, r)
		}
	}
	if r := <-f1; r.status != http.StatusOK {
		t.Fatalf("free turn = %+v, want 200", r)
	}
}

// TestWebUIMemberAutoResumeConflictsWithExplicitConversation: 會員不帶 id 的 ask
// 會解析到最新對話；若該對話已被另一個明確指定 conversation_id 的回合佔住，
// 這個 ask 必須 busy，且會員前綴 gate 必須釋放（不能讓之後的無 id ask 卡死）。
func TestWebUIMemberAutoResumeConflictsWithExplicitConversation(t *testing.T) {
	env := newProTestEnv(t, func(d *Deps) { d.TurnLimits.Timeout = 30 * time.Second })
	client := &http.Client{Timeout: 20 * time.Second}
	busyClient := &http.Client{Timeout: 3 * time.Second}
	started := make(chan string, 4)
	release := make(chan struct{})
	releaseAll := onceCloser(release)
	defer releaseAll()
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		if req.Message == "hold" {
			started <- req.Message
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		sid := resumeID
		if sid == "" {
			sess := &store.Session{Source: SessionSource, ExternalChatID: ext, Provider: "fake", Model: "fake-model"}
			if err := env.st.CreateSession(ctx, sess); err != nil {
				return nil, err
			}
			sid = sess.ID
		}
		if err := env.st.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "user", Content: req.Message}); err != nil {
			return nil, err
		}
		if err := env.st.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "assistant", Content: "ok:" + req.Message}); err != nil {
			return nil, err
		}
		return &agent.TurnResult{FinalText: "ok:" + req.Message}, nil
	}

	// 先建立會員的最新對話 conv_existing。
	if r := postWebAsk(client, env.ts.URL, "pro1", map[string]any{"message": "seed", "conversation_id": "conv_existing"}); r.status != http.StatusOK {
		t.Fatalf("seed = %+v, want 200", r)
	}
	// Tab A 明確指定 conv_existing 且進行中（佔住 ext gate）。
	a := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": "hold", "conversation_id": "conv_existing"})
	waitTurnStarted(t, started, "hold")
	// Tab B 不帶 id：自動續接到 conv_existing，撞上 ext gate → busy。
	if r := postWebAsk(busyClient, env.ts.URL, "pro1", map[string]any{"message": "auto"}); r.status != http.StatusServiceUnavailable || r.code != "busy" {
		t.Fatalf("auto-resume ask against held conversation = %+v, want 503 busy", r)
	}
	releaseAll()
	if r := <-a; r.status != http.StatusOK {
		t.Fatalf("hold = %+v, want 200", r)
	}
	// prefix key 已釋放：後續無 id ask 正常續接 conv_existing。
	if r := postWebAsk(client, env.ts.URL, "pro1", map[string]any{"message": "after"}); r.status != http.StatusOK || r.conv != "conv_existing" {
		t.Fatalf("auto-resume after release = %+v, want 200 on conv_existing", r)
	}
	calls := env.turn.callsSnapshot()
	if len(calls) != 3 || calls[2].Message != "after" || calls[2].ResumeID == "" {
		t.Fatalf("calls = %+v, want seed, hold, resumed after (auto must never run)", calls)
	}
}

// TestWebUIStreamingConversationBusy: streaming /api/ask 在串流開啟後才經過
// conversation gate，busy 以 SSE error event 送出（HTTP 200，code=busy），
// 而非 503。
func TestWebUIStreamingConversationBusy(t *testing.T) {
	env := newProTestEnv(t, func(d *Deps) { d.TurnLimits.Timeout = 30 * time.Second })
	client := &http.Client{Timeout: 20 * time.Second}
	release := make(chan struct{})
	releaseAll := onceCloser(release)
	defer releaseAll()
	started, fn := blockingTurnFn(release)
	env.turn.fn = fn

	a1 := askAsync(client, env.ts.URL, "pro1", map[string]any{"message": "a1", "conversation_id": "conv_stream"})
	waitTurnStarted(t, started, "a1")
	resp, body := webDo(t, client, "POST", env.ts.URL+"/api/ask",
		map[string]any{"message": "a2", "conversation_id": "conv_stream"},
		func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "pro1"})
			r.Header.Set("Accept", "text/event-stream")
		})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("streaming busy ask = %d %s, want 200 with SSE error event", resp.StatusCode, body)
	}
	frames := parseSSE(t, string(body))
	busy := false
	for _, f := range frames {
		if f.event != "error" {
			continue
		}
		var data map[string]any
		_ = json.Unmarshal([]byte(f.data), &data)
		if data["code"] == "busy" {
			busy = true
		}
	}
	if !busy {
		t.Fatalf("streaming frames = %+v, want an error event with code busy", frames)
	}
	releaseAll()
	if r := <-a1; r.status != http.StatusOK {
		t.Fatalf("a1 = %+v, want 200", r)
	}
}
