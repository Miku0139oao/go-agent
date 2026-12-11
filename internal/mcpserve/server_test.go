package mcpserve

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

type recordedCall struct {
	ResumeID        string
	Ext             string
	Message         string
	ExtraTools      []string
	ReplaceMCPTools bool
	Images          []llm.ImagePart
}

// fakeTurn mimics the runtime side: it persists a session and both messages
// (so conversation lookup and memory trimming see real rows) and records how
// the server called it. fn overrides the default behavior.
type fakeTurn struct {
	mu    sync.Mutex
	calls []recordedCall
	st    *store.Store
	fn    func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error)
}

func (f *fakeTurn) run(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
	extra := make([]string, 0, len(req.ExtraTools))
	for _, t := range req.ExtraTools {
		extra = append(extra, t.Name())
	}
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{
		ResumeID:        resumeID,
		Ext:             ext,
		Message:         req.Message,
		ExtraTools:      extra,
		ReplaceMCPTools: req.ReplaceMCPTools,
		Images:          append([]llm.ImagePart(nil), req.Images...),
	})
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, resumeID, ext, req)
	}
	sid := resumeID
	if sid == "" {
		sess := &store.Session{Source: SessionSource, ExternalChatID: ext, Provider: "fake", Model: "fake-model"}
		if err := f.st.CreateSession(ctx, sess); err != nil {
			return nil, err
		}
		sid = sess.ID
	}
	if err := f.st.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "user", Content: req.Message}); err != nil {
		return nil, err
	}
	reply := "answer: " + req.Message
	if err := f.st.AppendMessage(ctx, &store.Message{SessionID: sid, Role: "assistant", Content: reply}); err != nil {
		return nil, err
	}
	return &agent.TurnResult{FinalText: reply, Thinking: "SECRET-THINKING", Usage: llm.Usage{InputTokens: 3, OutputTokens: 4}}, nil
}

func (f *fakeTurn) callsSnapshot() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedCall(nil), f.calls...)
}

type testEnv struct {
	st   *store.Store
	turn *fakeTurn
	srv  *Server
	ts   *httptest.Server
}

func newTestEnv(t *testing.T, mutate func(*Deps)) *testEnv {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ft := &fakeTurn{st: st}
	d := Deps{
		Store:  st,
		Turn:   ft.run,
		Tokens: map[string]string{"web": "test-token"},
		Limits: Limits{
			PerGuestPerDay:      20,
			PerGuestPerMinute:   1000,
			GlobalPerDay:        200,
			PerGuestConcurrency: 1,
			GlobalConcurrency:   2,
		},
		TurnLimits:      TurnLimits{Timeout: 5 * time.Second, MaxIterations: 7},
		Memory:          MemoryLimits{MaxMessages: 20, MaxChars: 8000, IdleReset: 24 * time.Hour},
		MaxMessageChars: 100,
		Logger:          log.New(io.Discard, "", 0),
	}
	if mutate != nil {
		mutate(&d)
	}
	srv, err := New(d)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testEnv{st: st, turn: ft, srv: srv, ts: ts}
}

type headerRT struct {
	token string
	guest string
	base  http.RoundTripper
}

func (h *headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+h.token)
	if h.guest != "" {
		r.Header.Set("X-Guest-Id", h.guest)
	}
	return h.base.RoundTrip(r)
}

func (e *testEnv) client(t *testing.T, token, guest string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "guest-test", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             e.ts.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: &headerRT{token: token, guest: guest, base: http.DefaultTransport}},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func ask(t *testing.T, cs *mcp.ClientSession, message, conversationID string) (*mcp.CallToolResult, AskOutput) {
	t.Helper()
	args := map[string]any{"message": message}
	if conversationID != "" {
		args["conversation_id"] = conversationID
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolName, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	var out AskOutput
	if res.StructuredContent != nil {
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("marshal structured content: %v", err)
		}
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("unmarshal structured content: %v", err)
		}
	}
	return res, out
}

func resultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

func requireToolError(t *testing.T, res *mcp.CallToolResult, code string) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("expected an isError result (%s), got success: %s", code, resultText(t, res))
	}
	var p errorPayload
	if err := json.Unmarshal([]byte(resultText(t, res)), &p); err != nil {
		t.Fatalf("error payload is not JSON: %q (%v)", resultText(t, res), err)
	}
	if p.Code != code {
		t.Fatalf("error code = %q, want %q (payload %+v)", p.Code, code, p)
	}
	if p.Message == "" {
		t.Fatalf("error payload has no message: %+v", p)
	}
}

func TestAskHappyPathAndConversationMemory(t *testing.T) {
	env := newTestEnv(t, nil)
	cs := env.client(t, "test-token", "visitor-1")

	res, out := ask(t, cs, "hi", "")
	if res.IsError {
		t.Fatalf("first ask failed: %s", resultText(t, res))
	}
	if got := resultText(t, res); got != "answer: hi" {
		t.Fatalf("reply text = %q, want %q", got, "answer: hi")
	}
	if !strings.HasPrefix(out.ConversationID, "conv_") {
		t.Fatalf("conversation_id = %q, want a minted conv_ id", out.ConversationID)
	}
	if out.Quota.RequestsLeftToday != 19 {
		t.Fatalf("requests_left_today = %d, want 19", out.Quota.RequestsLeftToday)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if strings.Contains(string(raw), "SECRET-THINKING") {
		t.Fatalf("tool result leaked the reasoning trace: %s", raw)
	}

	calls := env.turn.callsSnapshot()
	if len(calls) != 1 || calls[0].ResumeID != "" {
		t.Fatalf("first call = %+v, want a fresh session", calls)
	}
	wantExt := "web|visitor-1|" + out.ConversationID
	if calls[0].Ext != wantExt {
		t.Fatalf("external chat id = %q, want %q", calls[0].Ext, wantExt)
	}

	sess, err := env.st.FindLatestSessionByExternalChat(context.Background(), SessionSource, wantExt)
	if err != nil {
		t.Fatalf("session was not persisted: %v", err)
	}

	// Second call with the returned conversation id resumes the same session.
	res2, out2 := ask(t, cs, "follow-up", out.ConversationID)
	if res2.IsError {
		t.Fatalf("second ask failed: %s", resultText(t, res2))
	}
	if out2.ConversationID != out.ConversationID {
		t.Fatalf("conversation id changed: %q -> %q", out.ConversationID, out2.ConversationID)
	}
	calls = env.turn.callsSnapshot()
	if len(calls) != 2 || calls[1].ResumeID != sess.ID || calls[1].Ext != wantExt {
		t.Fatalf("second call = %+v, want resume of %s", calls, sess.ID)
	}
	active, err := env.st.GetActiveMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(active) != 4 {
		t.Fatalf("active messages = %d, want 4 (two turns)", len(active))
	}
}

func TestGuestIsolationByHeader(t *testing.T) {
	env := newTestEnv(t, nil)
	cs1 := env.client(t, "test-token", "visitor-1")
	_, out := ask(t, cs1, "hello", "")
	conv := out.ConversationID

	cs2 := env.client(t, "test-token", "visitor-2")
	if _, out2 := ask(t, cs2, "hello again", conv); out2.ConversationID != conv {
		t.Fatalf("guest 2 conversation id = %q, want %q", out2.ConversationID, conv)
	}
	calls := env.turn.callsSnapshot()
	if len(calls) != 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[1].ResumeID != "" {
		t.Fatalf("guest 2 resumed guest 1's session: %+v", calls[1])
	}
	if calls[1].Ext != "web|visitor-2|"+conv {
		t.Fatalf("guest 2 external chat id = %q", calls[1].Ext)
	}
	s2, err := env.st.FindLatestSessionByExternalChat(context.Background(), SessionSource, "web|visitor-2|"+conv)
	if err != nil {
		t.Fatalf("guest 2 session missing: %v", err)
	}
	s1, err := env.st.FindLatestSessionByExternalChat(context.Background(), SessionSource, "web|visitor-1|"+conv)
	if err != nil {
		t.Fatalf("guest 1 session missing: %v", err)
	}
	if s1.ID == s2.ID {
		t.Fatal("two guests share one session")
	}
}

func TestMissingGuestHeaderUsesSharedBucket(t *testing.T) {
	env := newTestEnv(t, nil)
	cs := env.client(t, "test-token", "")
	_, out := ask(t, cs, "hi", "")
	calls := env.turn.callsSnapshot()
	if calls[0].Ext != "web|"+SharedGuest+"|"+out.ConversationID {
		t.Fatalf("external chat id = %q, want shared bucket", calls[0].Ext)
	}
}

func TestTwoClientsDoNotShareConversations(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.Tokens = map[string]string{"web": "test-token", "shop2": "token-2"}
	})
	csA := env.client(t, "test-token", "visitor-1")
	_, out := ask(t, csA, "hello", "")

	// The same guest id and conversation id through a different client must
	// not resume the first client's session.
	csB := env.client(t, "token-2", "visitor-1")
	if _, outB := ask(t, csB, "hello again", out.ConversationID); outB.ConversationID != out.ConversationID {
		t.Fatalf("client 2 conversation id = %q", outB.ConversationID)
	}
	calls := env.turn.callsSnapshot()
	if len(calls) != 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[1].ResumeID != "" {
		t.Fatalf("client 2 resumed client 1's session: %+v", calls[1])
	}
	if want := "shop2|visitor-1|" + out.ConversationID; calls[1].Ext != want {
		t.Fatalf("client 2 external chat id = %q, want %q", calls[1].Ext, want)
	}
}

func TestPanicInTurnBecomesInternalError(t *testing.T) {
	env := newTestEnv(t, nil)
	env.turn.fn = func(context.Context, string, string, TurnRequest) (*agent.TurnResult, error) {
		panic("boom")
	}
	cs := env.client(t, "test-token", "visitor-1")
	res, _ := ask(t, cs, "trigger the panic", "")
	requireToolError(t, res, "internal")

	// The recovery must not poison the server: the next request succeeds.
	env.turn.fn = nil
	if res, _ := ask(t, cs, "after the panic", ""); res.IsError {
		t.Fatalf("follow-up ask failed: %s", resultText(t, res))
	}
}

func TestBaseContextCancelsInFlightTurn(t *testing.T) {
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := newTestEnv(t, func(d *Deps) { d.BaseContext = base })
	entered := make(chan struct{})
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	cs := env.client(t, "test-token", "visitor-1")
	resCh := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolName, Arguments: map[string]any{"message": "slow"}})
		if err != nil {
			resCh <- nil
			return
		}
		resCh <- res
	}()
	<-entered
	cancel()
	select {
	case res := <-resCh:
		if res == nil {
			t.Fatal("call failed at the transport level")
		}
		requireToolError(t, res, "internal")
	case <-time.After(3 * time.Second):
		t.Fatal("BaseContext cancellation did not end the in-flight turn")
	}
}

func TestQuotaExceeded(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) { d.Limits.PerGuestPerDay = 1 })
	cs := env.client(t, "test-token", "visitor-1")
	_, out := ask(t, cs, "first", "")
	if out.Quota.RequestsLeftToday != 0 {
		t.Fatalf("requests_left_today = %d, want 0", out.Quota.RequestsLeftToday)
	}
	res, _ := ask(t, cs, "second", "")
	requireToolError(t, res, "quota_exceeded")
	if got := len(env.turn.callsSnapshot()); got != 1 {
		t.Fatalf("refused request still ran a turn (calls = %d)", got)
	}
}

func TestRateLimited(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) { d.Limits.PerGuestPerMinute = 1 })
	cs := env.client(t, "test-token", "visitor-1")
	if res, _ := ask(t, cs, "first", ""); res.IsError {
		t.Fatalf("first ask failed: %s", resultText(t, res))
	}
	res, _ := ask(t, cs, "second", "")
	requireToolError(t, res, "rate_limited")
	var p errorPayload
	_ = json.Unmarshal([]byte(resultText(t, res)), &p)
	if p.RetryAfter < 1 {
		t.Fatalf("rate_limited retry_after = %d, want >= 1", p.RetryAfter)
	}
}

func TestBusyWhenVisitorTurnInFlight(t *testing.T) {
	env := newTestEnv(t, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		close(entered)
		<-release
		return &agent.TurnResult{FinalText: "first done"}, nil
	}
	csA := env.client(t, "test-token", "visitor-1")
	csB := env.client(t, "test-token", "visitor-1")
	resCh := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, err := csA.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolName, Arguments: map[string]any{"message": "first"}})
		if err != nil {
			resCh <- nil
			return
		}
		resCh <- res
	}()
	<-entered
	res, _ := ask(t, csB, "second", "")
	requireToolError(t, res, "busy")
	close(release)
	first := <-resCh
	if first == nil || first.IsError {
		t.Fatalf("in-flight call did not succeed after the busy rejection")
	}
}

func TestTurnTimeout(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) { d.TurnLimits.Timeout = 100 * time.Millisecond })
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	cs := env.client(t, "test-token", "visitor-1")
	res, _ := ask(t, cs, "slow question", "")
	requireToolError(t, res, "timeout")
}

func TestBadRequests(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) { d.MaxMessageChars = 10 })
	cs := env.client(t, "test-token", "visitor-1")
	for _, tc := range []struct{ name, message, conv string }{
		{name: "empty", message: "   "},
		{name: "too long", message: strings.Repeat("x", 11)},
		{name: "bad conversation id", message: "hi", conv: "not a valid id!"},
	} {
		res, _ := ask(t, cs, tc.message, tc.conv)
		requireToolError(t, res, "bad_request")
	}
	if got := len(env.turn.callsSnapshot()); got != 0 {
		t.Fatalf("invalid requests ran turns (calls = %d)", got)
	}
}

func TestIdleResetStartsFreshSession(t *testing.T) {
	var mu sync.Mutex
	now := time.Now().UTC()
	env := newTestEnv(t, func(d *Deps) {
		d.Now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
	})
	cs := env.client(t, "test-token", "visitor-1")
	_, out := ask(t, cs, "hello", "")
	first, err := env.st.FindLatestSessionByExternalChat(context.Background(), SessionSource, "web|visitor-1|"+out.ConversationID)
	if err != nil {
		t.Fatalf("first session missing: %v", err)
	}

	// Pin the fake clock to the stored timestamp: the reset is exercised
	// whatever the real date is.
	mu.Lock()
	now = first.UpdatedAt.Add(48 * time.Hour)
	mu.Unlock()

	if _, out2 := ask(t, cs, "much later", out.ConversationID); out2.ConversationID != out.ConversationID {
		t.Fatalf("conversation id changed across idle reset")
	}
	calls := env.turn.callsSnapshot()
	if len(calls) != 2 || calls[1].ResumeID != "" {
		t.Fatalf("idle conversation resumed stale history: %+v", calls)
	}
	latest, err := env.st.FindLatestSessionByExternalChat(context.Background(), SessionSource, "web|visitor-1|"+out.ConversationID)
	if err != nil {
		t.Fatalf("second session missing: %v", err)
	}
	if latest.ID == first.ID {
		t.Fatal("idle reset did not create a new session")
	}
}

func TestHTTPAuthAndValidation(t *testing.T) {
	env := newTestEnv(t, nil)
	post := func(auth, guest string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/mcp", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if guest != "" {
			req.Header.Set("X-Guest-Id", guest)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	resp := post("", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want 401", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("401 has no WWW-Authenticate Bearer header")
	}
	if resp := post("Bearer wrong-token", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: status = %d, want 401", resp.StatusCode)
	}
	if resp := post("Bearer test-token", "bad guest id!"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad guest id: status = %d, want 400", resp.StatusCode)
	}

	health, err := http.Get(env.ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	defer health.Body.Close()
	body, _ := io.ReadAll(health.Body)
	if health.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok"`) {
		t.Fatalf("healthz = %d %q", health.StatusCode, body)
	}
}

func TestNewRejectsIncompleteDeps(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	turn := func(context.Context, string, string, TurnRequest) (*agent.TurnResult, error) { return nil, nil }
	if _, err := New(Deps{Turn: turn, Tokens: map[string]string{"web": "t"}}); err == nil {
		t.Fatal("New accepted a nil Store")
	}
	if _, err := New(Deps{Store: st, Tokens: map[string]string{"web": "t"}}); err == nil {
		t.Fatal("New accepted a nil Turn")
	}
	if _, err := New(Deps{Store: st, Turn: turn}); err == nil {
		t.Fatal("New accepted no tokens")
	}
	if _, err := New(Deps{Store: st, Turn: turn, Tokens: map[string]string{"web": ""}}); err == nil {
		t.Fatal("New accepted an empty token")
	}
	// Two clients sharing one token value would make Identity ambiguous
	// (either caller could resume the other's sessions), so it is rejected.
	if _, err := New(Deps{Store: st, Turn: turn, Tokens: map[string]string{"a": "same", "b": "same"}}); err == nil {
		t.Fatal("New accepted duplicate token values")
	}
	if _, err := New(Deps{Store: st, Turn: turn, Tokens: map[string]string{"bad name": "t"}}); err == nil {
		t.Fatal("New accepted an invalid client name")
	}
	if _, err := New(Deps{Store: st, Turn: turn, Tokens: map[string]string{strings.Repeat("a", 65): "t"}}); err == nil {
		t.Fatal("New accepted a 65-character client name")
	}
}

func TestErrorPayloadFormat(t *testing.T) {
	res := toolErr("busy", "try later", 2)
	if !res.IsError || len(res.Content) != 1 {
		t.Fatalf("toolErr result = %+v", res)
	}
	var p errorPayload
	if err := json.Unmarshal([]byte(resultText(t, res)), &p); err != nil {
		t.Fatalf("payload not JSON: %v", err)
	}
	if p.Code != "busy" || p.Message != "try later" || p.RetryAfter != 2 {
		t.Fatalf("payload = %+v", p)
	}
}

func TestFailedTurnRollsBackDanglingUserPrompt(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) { d.TurnLimits.Timeout = 100 * time.Millisecond })
	cs := env.client(t, "test-token", "visitor-1")

	// First turn succeeds.
	_, out := ask(t, cs, "first question", "")
	sess, err := env.st.FindLatestSessionByExternalChat(context.Background(), SessionSource, "web|visitor-1|"+out.ConversationID)
	if err != nil {
		t.Fatalf("session missing: %v", err)
	}

	// Second turn persists the user message and partial tool traffic, then times out.
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		_ = env.st.AppendMessage(ctx, &store.Message{SessionID: resumeID, Role: "user", Content: req.Message})
		_ = env.st.AppendMessage(ctx, &store.Message{SessionID: resumeID, Role: "tool", Content: "partial"})
		<-ctx.Done()
		return nil, ctx.Err()
	}
	res, _ := ask(t, cs, "second timed out", out.ConversationID)
	requireToolError(t, res, "timeout")

	msgs, err := env.st.GetAllMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Content != "first question" || msgs[1].Content != "answer: first question" {
		t.Fatalf("after timeout rollback msgs = %+v, want only first turn intact", msgs)
	}

	// Pre-persist failure must not roll back the earlier completed turn.
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	res, _ = ask(t, cs, "fails early", out.ConversationID)
	requireToolError(t, res, "timeout")
	msgs, err = env.st.GetAllMessages(context.Background(), sess.ID)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("early failure touched completed turn: msgs=%+v err=%v", msgs, err)
	}

	// Brand-new conversation failure deletes its orphan session row cleanly.
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		s := &store.Session{Source: SessionSource, ExternalChatID: ext, Provider: "fake", Model: "fake"}
		_ = env.st.CreateSession(ctx, s)
		_ = env.st.AppendMessage(ctx, &store.Message{SessionID: s.ID, Role: "user", Content: req.Message})
		<-ctx.Done()
		return nil, ctx.Err()
	}
	res, _ = ask(t, cs, "orphan new conv", "conv_orphan_fail")
	requireToolError(t, res, "timeout")
	if _, err := env.st.FindLatestSessionByExternalChat(context.Background(), SessionSource, "web|visitor-1|conv_orphan_fail"); err != store.ErrNotFound {
		t.Fatalf("orphan failed session still exists: err=%v", err)
	}
}
