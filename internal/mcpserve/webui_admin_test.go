package mcpserve

import (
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
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// adminCheckServer serves the site's /api/session contract for admin tests:
// cookie tos_sess selects the identity; anything else is 401.
func adminCheckServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("tos_sess")
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"unauthorized"}`)
			return
		}
		role := "user"
		id := 42
		switch c.Value {
		case "admin":
			role = "admin"
			id = 7
		case "admin2":
			role = "admin"
			id = 8
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"user_id":   id,
			"username":  "tester",
			"role":      role,
			"mcp_token": "tok-" + c.Value,
		})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func newAdminAskEnv(t *testing.T, checkURL string, auditURL, auditToken string, mutate func(*Deps)) *testEnv {
	t.Helper()
	return newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled:        true,
			AllowAnonymous: true,
			InternalURL:    auditURL,
			InternalToken:  auditToken,
			Auth: WebUIAuthSettings{
				CheckURL:      checkURL,
				Cookies:       []string{"tos_sess"},
				UserIDField:   "user_id",
				NameField:     "username",
				RoleField:     "role",
				MCPTokenField: "mcp_token",
				Cache:         time.Minute,
			},
		}
		toolsFn := staticWebTools(&fakeWebTool{name: "mcp_shop_tos_admin_health"})
		d.WebTools = toolsFn
		d.AdminTools = toolsFn
		if mutate != nil {
			mutate(d)
		}
	})
}

func adminAskBody(messages ...map[string]string) map[string]any {
	if len(messages) == 0 {
		messages = []map[string]string{{"role": "user", "content": "hi"}}
	}
	return map[string]any{"messages": messages}
}

// TestWebAdminAskMissingAdminToolsFailsClosed pins the dependency contract:
// without AdminTools the endpoint refuses instead of falling back to the
// general WebTools surface (which may include non-admin or mutating tools).
func TestWebAdminAskMissingAdminToolsFailsClosed(t *testing.T) {
	check := adminCheckServer(t)
	env := newAdminAskEnv(t, check.URL, "http://127.0.0.1:1", "", func(d *Deps) {
		d.AdminTools = nil
		d.WebTools = staticWebTools(&fakeWebTool{name: "mcp_shop_tos_admin_health"})
	})
	resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), withCookie("tos_sess", "admin"))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("missing AdminTools = %d %s, want 503", resp.StatusCode, body)
	}
	if got := decodeWebBody(t, body); got["code"] != "internal" {
		t.Fatalf("missing AdminTools body = %v", got)
	}
	if len(env.turn.callsSnapshot()) != 0 {
		t.Fatal("turn ran without AdminTools")
	}
}

// TestWebAdminAskChargesPreIdentityGate pins that the admin endpoint runs the
// shared pre-identity limiter before reaching /api/session, matching
// resolveWebSession.
func TestWebAdminAskChargesPreIdentityGate(t *testing.T) {
	check := adminCheckServer(t)
	env := newAdminAskEnv(t, check.URL, "http://127.0.0.1:1", "", func(d *Deps) {
		d.Limits.PerGuestPerMinute = 1
	})
	env.turn.mu.Lock()
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		return &agent.TurnResult{FinalText: "ok"}, nil
	}
	env.turn.mu.Unlock()
	guest := newWebGuestID()
	mutate := func(r *http.Request) {
		withCookie("tos_sess", "admin")(r)
		withCookie(webGuestCookie, guest)(r)
	}
	resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), mutate)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request = %d %s, want 200", resp.StatusCode, body)
	}
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), mutate)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second request = %d %s, want 429", resp.StatusCode, body)
	}
	if got := decodeWebBody(t, body); got["code"] != "rate_limited" {
		t.Fatalf("pre-identity 429 body = %v", got)
	}
	if len(env.turn.callsSnapshot()) != 1 {
		t.Fatalf("turns = %d, want 1 (pre-identity gate must stop before the turn)", len(env.turn.callsSnapshot()))
	}
}

func TestWebAdminAskAuthAndRoles(t *testing.T) {
	check := adminCheckServer(t)
	var mu sync.Mutex
	var captured []TurnRequest
	env := newAdminAskEnv(t, check.URL, "http://127.0.0.1:1", "", nil)
	env.turn.mu.Lock()
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		mu.Lock()
		captured = append(captured, req)
		mu.Unlock()
		if req.Sink != nil {
			req.Sink(agent.Event{Type: agent.EventTextDelta, Text: "答"})
			req.Sink(agent.Event{Type: agent.EventTextDelta, Text: "案"})
		}
		return &agent.TurnResult{FinalText: "答案"}, nil
	}
	env.turn.mu.Unlock()

	// Anonymous → 401 JSON.
	resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d %s, want 401", resp.StatusCode, body)
	}
	if got := decodeWebBody(t, body); got["code"] != "unauthorized" {
		t.Fatalf("anonymous body = %v", got)
	}

	// Signed-in non-admin → 403, nothing leaks and no turn runs.
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), withCookie("tos_sess", "user"))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin = %d %s, want 403", resp.StatusCode, body)
	}
	if got := decodeWebBody(t, body); got["code"] != "forbidden" {
		t.Fatalf("non-admin body = %v", got)
	}
	if len(env.turn.callsSnapshot()) != 0 {
		t.Fatalf("turn ran for a non-admin request")
	}

	// Admin → SSE status/delta/done.
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), withCookie("tos_sess", "admin"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin = %d %s, want 200", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	frames := parseSSE(t, string(body))
	if len(frames) < 4 {
		t.Fatalf("frames = %+v, want status/delta/delta/done", frames)
	}
	var deltas, reply string
	gotStatus := false
	for _, f := range frames {
		var data map[string]any
		_ = json.Unmarshal([]byte(f.data), &data)
		switch f.event {
		case "status":
			if data["t"] != "" {
				gotStatus = true
			}
		case "delta":
			deltas += data["t"].(string)
		case "done":
			reply, _ = data["reply"].(string)
		case "error":
			t.Fatalf("unexpected error frame: %s", f.data)
		}
	}
	if !gotStatus || deltas != "答案" || reply != "答案" {
		t.Fatalf("frames = %+v (status=%v deltas=%q reply=%q)", frames, gotStatus, deltas, reply)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("turns = %d, want 1", len(captured))
	}
	req := captured[0]
	if !req.Ephemeral || !req.ReplaceMCPTools || req.Message != "hi" {
		t.Fatalf("turn request = %+v, want ephemeral replace-MCP message hi", req)
	}
	if len(req.History) != 0 {
		t.Fatalf("history = %+v, want empty", req.History)
	}
	if !strings.Contains(req.SoulOverride, "不是指令") || !strings.Contains(req.SoulOverride, "不得聲稱") {
		t.Fatalf("admin soul missing read-only/injection rules: %q", req.SoulOverride)
	}
	if len(req.ExtraTools) != 1 || req.ExtraTools[0].Name() != "mcp_shop_tos_admin_health" {
		t.Fatalf("extra tools = %+v", req.ExtraTools)
	}
}

func TestWebAdminAskHistoryAndValidation(t *testing.T) {
	check := adminCheckServer(t)
	var mu sync.Mutex
	var captured []TurnRequest
	env := newAdminAskEnv(t, check.URL, "http://127.0.0.1:1", "", nil)
	env.turn.mu.Lock()
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		mu.Lock()
		captured = append(captured, req)
		mu.Unlock()
		return &agent.TurnResult{FinalText: "ok"}, nil
	}
	env.turn.mu.Unlock()
	admin := withCookie("tos_sess", "admin")

	// Valid history is forwarded and the final message becomes Message.
	resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(
		map[string]string{"role": "user", "content": "先查健康"},
		map[string]string{"role": "assistant", "content": "健康正常"},
		map[string]string{"role": "user", "content": "  再看看告警？  "},
	), admin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("history request = %d %s", resp.StatusCode, body)
	}
	mu.Lock()
	if len(captured) != 1 {
		t.Fatalf("turns = %d", len(captured))
	}
	req := captured[0]
	mu.Unlock()
	if req.Message != "再看看告警？" {
		t.Fatalf("Message = %q", req.Message)
	}
	if len(req.History) != 2 || req.History[0].Role != "user" || req.History[0].Content != "先查健康" ||
		req.History[1].Role != "assistant" || req.History[1].Content != "健康正常" {
		t.Fatalf("History = %+v", req.History)
	}

	long := strings.Repeat("好", webAdminAskMaxMessageRunes+1)
	many := make([]map[string]string, 0, webAdminAskMaxMessages+1)
	for i := 0; i < webAdminAskMaxMessages+1; i++ {
		many = append(many, map[string]string{"role": "user", "content": "x"})
	}
	// 5 × 4000 ASCII chars = 20KB: each message is legal, the body is not.
	big := make([]map[string]string, 0, 5)
	for i := 0; i < 5; i++ {
		big = append(big, map[string]string{"role": "user", "content": strings.Repeat("a", webAdminAskMaxMessageRunes)})
	}
	cases := []struct {
		name string
		body any
	}{
		{"empty messages", map[string]any{"messages": []any{}}},
		{"too many messages", adminAskBody(many...)},
		{"body over 16KB", adminAskBody(big...)},
		{"message over 4000 runes", adminAskBody(map[string]string{"role": "user", "content": long})},
		{"assistant last", adminAskBody(
			map[string]string{"role": "user", "content": "a"},
			map[string]string{"role": "assistant", "content": "b"},
		)},
		{"bad role", adminAskBody(map[string]string{"role": "system", "content": "x"})},
		{"empty content", adminAskBody(map[string]string{"role": "user", "content": "   "})},
	}
	for _, tc := range cases {
		resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, tc.body, admin)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s = %d %s, want 400", tc.name, resp.StatusCode, body)
		}
	}
	// Invalid JSON → 400; wrong content type → 415.
	req2, _ := http.NewRequest("POST", env.ts.URL+WebAdminAskPath, strings.NewReader("{not json"))
	req2.Header.Set("Content-Type", "application/json")
	req2.AddCookie(&http.Cookie{Name: "tos_sess", Value: "admin"})
	resp, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid json = %d, want 400", resp.StatusCode)
	}
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "admin"})
		r.Header.Set("Content-Type", "text/plain")
	})
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content type = %d %s, want 415", resp.StatusCode, body)
	}
	// Only the valid history request reached the turn.
	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("turns = %d, want 1 (invalid bodies must not run)", len(captured))
	}
}

func TestWebAdminAskRateLimitPerAdmin(t *testing.T) {
	check := adminCheckServer(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	env := newAdminAskEnv(t, check.URL, "http://127.0.0.1:1", "", func(d *Deps) {
		d.Now = func() time.Time { return now }
	})
	env.turn.mu.Lock()
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		return &agent.TurnResult{FinalText: "ok"}, nil
	}
	env.turn.mu.Unlock()
	admin := withCookie("tos_sess", "admin")
	for i := 0; i < webAdminAskPerHour; i++ {
		resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), admin)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d = %d %s", i+1, resp.StatusCode, body)
		}
	}
	resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), admin)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over-limit request = %d %s, want 429", resp.StatusCode, body)
	}
	payload := decodeWebBody(t, body)
	if payload["code"] != "rate_limited" {
		t.Fatalf("over-limit body = %v", payload)
	}
	ra, _ := payload["retry_after"].(float64)
	if ra <= 0 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("retry_after = %v, Retry-After = %q", payload["retry_after"], resp.Header.Get("Retry-After"))
	}
	// A different admin has an independent bucket.
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), withCookie("tos_sess", "admin2"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second admin = %d %s, want 200", resp.StatusCode, body)
	}
	// The next hour window resets the first admin's bucket.
	now = now.Add(time.Hour)
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), admin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("next hour = %d %s, want 200", resp.StatusCode, body)
	}
}

func TestWebAdminAskAuditAndErrors(t *testing.T) {
	type auditEvent struct {
		Token string
		Body  map[string]any
	}
	events := make(chan auditEvent, 8)
	audit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/agent-event" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		events <- auditEvent{Token: r.Header.Get("X-Internal-Token"), Body: body}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(audit.Close)

	check := adminCheckServer(t)
	env := newAdminAskEnv(t, check.URL, audit.URL, "int-secret", nil)
	admin := withCookie("tos_sess", "admin")

	env.turn.mu.Lock()
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		return &agent.TurnResult{FinalText: "done text"}, nil
	}
	env.turn.mu.Unlock()
	resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), admin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ok turn = %d %s", resp.StatusCode, body)
	}
	select {
	case ev := <-events:
		if ev.Token != "int-secret" || ev.Body["event"] != "ask" || ev.Body["user_id"] != float64(7) {
			t.Fatalf("audit event = %+v", ev)
		}
		if _, leaked := ev.Body["message"]; leaked {
			t.Fatalf("audit must not carry the question: %+v", ev.Body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no ask audit event")
	}

	// Turn failure → SSE error frame + error audit event.
	env.turn.mu.Lock()
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		return nil, errors.New("provider exploded")
	}
	env.turn.mu.Unlock()
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), admin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("failing turn status = %d %s", resp.StatusCode, body)
	}
	frames := parseSSE(t, string(body))
	gotErr := false
	for _, f := range frames {
		if f.event == "error" {
			var data map[string]any
			_ = json.Unmarshal([]byte(f.data), &data)
			if data["code"] != "internal" || data["message"] == "" {
				t.Fatalf("error frame = %s", f.data)
			}
			gotErr = true
		}
	}
	if !gotErr {
		t.Fatalf("frames = %+v, want error event", frames)
	}
	select {
	case ev := <-events:
		if ev.Body["event"] != "error" || ev.Body["user_id"] != float64(7) {
			t.Fatalf("error audit event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no error audit event")
	}

	// Deadline → timeout code.
	oldTimeout := webAdminAskTimeout
	webAdminAskTimeout = 40 * time.Millisecond
	t.Cleanup(func() { webAdminAskTimeout = oldTimeout })
	env.turn.mu.Lock()
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	env.turn.mu.Unlock()
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), admin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("timeout turn status = %d", resp.StatusCode)
	}
	gotTimeout := false
	for _, f := range parseSSE(t, string(body)) {
		if f.event == "error" && strings.Contains(f.data, `"timeout"`) {
			gotTimeout = true
		}
	}
	if !gotTimeout {
		t.Fatalf("timeout frames = %s", body)
	}
}

func TestLimitAdminAskToolsCapsCalls(t *testing.T) {
	inner := &fakeWebTool{name: "mcp_shop_tos_admin_health"}
	set := limitAdminAskTools([]tools.Tool{inner}, 8)
	if len(set) != 1 || set[0].Name() != inner.name || !tools.IsReadOnly(set[0]) {
		t.Fatalf("wrapped = %+v", set)
	}
	for i := 0; i < 10; i++ {
		out, err := set[0].Execute(context.Background(), json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
		if i >= 8 && !strings.Contains(out, "上限") {
			t.Fatalf("call %d output = %q, want cap refusal", i+1, out)
		}
	}
	if got := inner.calls.Load(); got != 8 {
		t.Fatalf("inner calls = %d, want 8", got)
	}
}

// TestWebAdminAskRespectsConcurrency: the admin debug turn shares the
// per-visitor in-flight cap with chat turns. While the same admin has a chat
// turn in flight, /api/admin/ask fails fast with 503 busy instead of running a
// second unbounded model turn, and succeeds once the turn ends.
func TestWebAdminAskRespectsConcurrency(t *testing.T) {
	check := adminCheckServer(t)
	env := newAdminAskEnv(t, check.URL, "http://127.0.0.1:1", "", func(d *Deps) {
		d.Limits.PerGuestConcurrency = 1
		d.Limits.GlobalConcurrency = 4
		d.TurnLimits.Timeout = 30 * time.Second
	})
	started := make(chan string, 4)
	release := make(chan struct{})
	var once sync.Once
	releaseAll := func() { once.Do(func() { close(release) }) }
	defer releaseAll()
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		started <- req.Message
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &agent.TurnResult{FinalText: "ok"}, nil
	}

	askDone := make(chan webAskResult, 1)
	go func() {
		askDone <- postWebAsk(http.DefaultClient, env.ts.URL, "admin",
			map[string]any{"message": "chat turn", "conversation_id": "conv_admin_ctx"})
	}()
	select {
	case got := <-started:
		if got != "chat turn" {
			t.Fatalf("started %q, want chat turn", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("chat turn did not start")
	}

	resp, body := webDo(t, &http.Client{Timeout: 3 * time.Second}, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), withCookie("tos_sess", "admin"))
	if resp.StatusCode != http.StatusServiceUnavailable || decodeWebBody(t, body)["code"] != "busy" {
		t.Fatalf("admin ask while chat turn in flight = %d %s, want 503 busy", resp.StatusCode, body)
	}
	if got := len(env.turn.callsSnapshot()); got != 1 {
		t.Fatalf("turns = %d, want 1 (busy admin ask must not reach the model)", got)
	}

	releaseAll()
	if r := <-askDone; r.status != http.StatusOK {
		t.Fatalf("chat turn = %+v, want 200", r)
	}
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+WebAdminAskPath, adminAskBody(), withCookie("tos_sess", "admin"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin ask after release = %d %s, want 200", resp.StatusCode, body)
	}
	if got := len(env.turn.callsSnapshot()); got != 2 {
		t.Fatalf("turns = %d, want 2", got)
	}
}
