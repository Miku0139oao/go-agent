package mcpserve

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// fakeWebTool is one allow-listed tool returned by a test WebToolsFunc.
type fakeWebTool struct {
	name, desc string
	schema     map[string]any
	run        func(ctx context.Context, args json.RawMessage) (string, error)
	calls      atomic.Int64
}

func (f *fakeWebTool) Name() string        { return f.name }
func (f *fakeWebTool) Description() string { return f.desc }
func (f *fakeWebTool) ParametersSchema() map[string]any {
	if f.schema != nil {
		return f.schema
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (f *fakeWebTool) IsReadOnly() bool { return true }
func (f *fakeWebTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	f.calls.Add(1)
	if f.run != nil {
		return f.run(ctx, args)
	}
	return "out:" + string(args), nil
}

func staticWebTools(list ...tools.Tool) WebToolsFunc {
	return func(context.Context, string, string) ([]tools.Tool, func(), error) {
		return list, func() {}, nil
	}
}

func newJarClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	return &http.Client{Jar: jar}
}

// webDo issues one request, optionally mutating it (cookies, Accept header),
// and returns the response with its fully read body.
func webDo(t *testing.T, c *http.Client, method, url string, body any, mut func(*http.Request)) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if mut != nil {
		mut(req)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, data
}

func decodeWebBody(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode body %q: %v", data, err)
	}
	return m
}

type sseFrame struct{ event, data string }

func parseSSE(t *testing.T, body string) []sseFrame {
	t.Helper()
	var frames []sseFrame
	for _, chunk := range strings.Split(strings.TrimSpace(body), "\n\n") {
		var f sseFrame
		for _, line := range strings.Split(chunk, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			}
		}
		if f.event != "" {
			frames = append(frames, f)
		}
	}
	return frames
}

func withCookie(name, value string) func(*http.Request) {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: name, Value: value}) }
}

func withHeader(name, value string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(name, value) }
}

func guestOf(t *testing.T, ext string) string {
	t.Helper()
	parts := strings.Split(ext, "|")
	if len(parts) != 3 {
		t.Fatalf("external chat id %q is not <client>|<guest>|<conv>", ext)
	}
	return parts[1]
}

func TestWebUIDisabledServesNoPage(t *testing.T) {
	env := newTestEnv(t, nil)
	resp, _ := webDo(t, http.DefaultClient, "GET", env.ts.URL+"/", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET / with webui disabled = %d, want 404", resp.StatusCode)
	}
	resp, _ = webDo(t, http.DefaultClient, "GET", env.ts.URL+"/api/meta", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /api/meta with webui disabled = %d, want 404", resp.StatusCode)
	}
}

func TestWebUILoginRequiredWhenAnonymousDisabled(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})

	resp, body := webDo(t, http.DefaultClient, "GET", env.ts.URL+"/", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET / = %d, want 404 (the UI lives in the integrating site)", resp.StatusCode)
	}
	resp, body = webDo(t, http.DefaultClient, "GET", env.ts.URL+"/api/meta", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/meta = %d", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("missing CSP, got %q", csp)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff")
	}
	meta := decodeWebBody(t, body)
	if meta["login_required"] != true || meta["logged_in"] != false || meta["allow_anonymous"] != false {
		t.Fatalf("meta = %v, want login_required", meta)
	}

	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous ask = %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); !strings.Contains(got, "Bearer") {
		t.Fatalf("WWW-Authenticate = %q", got)
	}
	if decodeWebBody(t, body)["code"] != "login_required" {
		t.Fatalf("ask error = %s", body)
	}

	resp, _ = webDo(t, http.DefaultClient, "GET", env.ts.URL+"/api/tools", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous tools = %d, want 401", resp.StatusCode)
	}
}

func TestWebUIAnonymousQuotaAndIdentity(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 2}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	c := newJarClient(t)
	askOnce := func() (*http.Response, map[string]any) {
		resp, body := webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, nil)
		return resp, decodeWebBody(t, body)
	}

	resp, out := askOnce()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ask #1 = %d: %v", resp.StatusCode, out)
	}
	if out["reply"] != "answer: hi" || out["logged_in"] != false {
		t.Fatalf("ask #1 body = %v", out)
	}
	if out["requests_left_today"] != float64(1) {
		t.Fatalf("ask #1 requests_left_today = %v, want 1", out["requests_left_today"])
	}
	resp, out = askOnce()
	if resp.StatusCode != http.StatusOK || out["requests_left_today"] != float64(0) {
		t.Fatalf("ask #2 = %d left %v", resp.StatusCode, out["requests_left_today"])
	}
	resp, out = askOnce()
	if resp.StatusCode != http.StatusTooManyRequests || out["code"] != "quota_exceeded" {
		t.Fatalf("ask #3 = %d %v, want 429 quota_exceeded", resp.StatusCode, out)
	}

	calls := env.turn.callsSnapshot()
	if len(calls) != 2 {
		t.Fatalf("turn calls = %d, want 2", len(calls))
	}
	if calls[0].ReplaceMCPTools {
		t.Fatalf("anonymous turn replaced the profile's shared MCP tools without a visitor credential")
	}
	g1, g2 := guestOf(t, calls[0].Ext), guestOf(t, calls[1].Ext)
	if !strings.HasPrefix(g1, webAnonymousPrefix) || g1 != g2 {
		t.Fatalf("anonymous guests = %q, %q; want the same a_ identity", g1, g2)
	}
}

func TestWebUIMemberSessionCheck(t *testing.T) {
	var mu sync.Mutex
	var forwarded []string
	var checkXFF []string
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		forwarded = append(forwarded, r.Header.Get("Cookie"))
		checkXFF = append(checkXFF, r.Header.Get("X-Forwarded-For"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user_id":42,"username":"alice","mcp_token":"tok-42"}`)
	}))
	t.Cleanup(check.Close)

	var toolMu sync.Mutex
	var tokens []string
	var toolIPs []string
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, MemberPerDay: 5,
			Auth: WebUIAuthSettings{
				CheckURL:      check.URL,
				Cookies:       []string{"tos_sess"},
				UserIDField:   "user_id",
				NameField:     "username",
				MCPTokenField: "mcp_token",
				Cache:         time.Minute,
			},
		}
		d.WebTools = func(_ context.Context, token, clientIP string) ([]tools.Tool, func(), error) {
			toolMu.Lock()
			tokens = append(tokens, token)
			toolIPs = append(toolIPs, clientIP)
			toolMu.Unlock()
			return []tools.Tool{&fakeWebTool{name: "echo"}}, func() {}, nil
		}
	})
	if got := env.srv.deps.WebUI.Auth.Cache; got != time.Minute {
		t.Fatalf("New changed the configured cache lifetime: %v", got)
	}

	c := newJarClient(t)
	withSess := func(sid string) func(*http.Request) {
		return func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "tos_sess", Value: sid})
			r.AddCookie(&http.Cookie{Name: "irrelevant", Value: "x"})
			r.Header.Set("X-Forwarded-For", "203.0.113.7")
		}
	}

	resp, body := webDo(t, c, "GET", env.ts.URL+"/api/meta", nil, withSess("s1"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("meta = %d", resp.StatusCode)
	}
	meta := decodeWebBody(t, body)
	if meta["logged_in"] != true || meta["display_name"] != "alice" || meta["login_required"] != false {
		t.Fatalf("member meta = %v", meta)
	}
	mu.Lock()
	gotCookie := forwarded[len(forwarded)-1]
	mu.Unlock()
	if gotCookie != "tos_sess=s1" {
		t.Fatalf("check received Cookie %q, want only the selected cookie", gotCookie)
	}
	mu.Lock()
	gotXFF := checkXFF[len(checkXFF)-1]
	mu.Unlock()
	if gotXFF != "203.0.113.7" {
		t.Fatalf("check received X-Forwarded-For %q, want the validated visitor address", gotXFF)
	}

	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, withSess("s1"))
	out := decodeWebBody(t, body)
	if resp.StatusCode != http.StatusOK || out["logged_in"] != true {
		t.Fatalf("member ask = %d %v", resp.StatusCode, out)
	}
	if out["requests_left_today"] != float64(4) {
		t.Fatalf("member requests_left_today = %v, want 4 (member_per_day 5)", out["requests_left_today"])
	}
	toolMu.Lock()
	lastToken := ""
	if len(tokens) > 0 {
		lastToken = tokens[len(tokens)-1]
	}
	toolMu.Unlock()
	if lastToken != "tok-42" {
		t.Fatalf("WebTools token = %q, want the per-user mcp_token", lastToken)
	}
	toolMu.Lock()
	gotIP := ""
	if len(toolIPs) > 0 {
		gotIP = toolIPs[len(toolIPs)-1]
	}
	toolMu.Unlock()
	if gotIP != "203.0.113.7" {
		t.Fatalf("WebTools clientIP = %q, want the validated visitor address forwarded", gotIP)
	}
	// The check result (including the token) was cached, so the ask did not
	// hit the site's session endpoint again.
	mu.Lock()
	checks := len(forwarded)
	mu.Unlock()
	if checks != 1 {
		t.Fatalf("session checks = %d, want 1 (meta and ask share the cache)", checks)
	}

	calls := env.turn.callsSnapshot()
	if len(calls) == 0 {
		t.Fatalf("no turn ran")
	}
	want := webMemberPrefix + hashID("42")
	if g := guestOf(t, calls[0].Ext); g != want {
		t.Fatalf("member guest = %q, want %q", g, want)
	}
	if strings.Contains(guestOf(t, calls[0].Ext), "42") {
		t.Fatalf("guest segment leaks the raw user id: %q", calls[0].Ext)
	}
	if len(calls[0].ExtraTools) != 1 || calls[0].ExtraTools[0] != "echo" {
		t.Fatalf("turn ExtraTools = %v, want the visitor's own tool set", calls[0].ExtraTools)
	}
	if !calls[0].ReplaceMCPTools {
		t.Fatalf("member turn kept the profile's shared MCP tools; only the visitor's credential may apply")
	}

	// The playground path must use the same per-visitor credential.
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/tool", map[string]any{"name": "echo"}, withSess("s1"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member playground = %d %s", resp.StatusCode, body)
	}
	toolMu.Lock()
	lastToken = ""
	if len(tokens) > 0 {
		lastToken = tokens[len(tokens)-1]
	}
	toolMu.Unlock()
	if lastToken != "tok-42" {
		t.Fatalf("playground WebTools token = %q, want tok-42", lastToken)
	}

	// A different browser session for the same account is the same member.
	c2 := newJarClient(t)
	withSess2 := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "s2"}) }
	resp, body = webDo(t, c2, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "yo"}, withSess2)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second browser ask = %d %v", resp.StatusCode, decodeWebBody(t, body))
	}
	calls = env.turn.callsSnapshot()
	if g := guestOf(t, calls[len(calls)-1].Ext); g != want {
		t.Fatalf("second browser guest = %q, want the same member identity %q", g, want)
	}
	// This request carried no proxy header: nothing may be forwarded upstream.
	toolMu.Lock()
	lastIP := toolIPs[len(toolIPs)-1]
	toolMu.Unlock()
	if lastIP != "" {
		t.Fatalf("WebTools clientIP without a proxy header = %q, want none", lastIP)
	}
}

// TestWebUISessionCheckForwardsVisitorIP pins the outbound contract for the
// session check: it carries the address webRequestIP validated as a single
// value, and nothing at all when no valid address was reported.
func TestWebUISessionCheckForwardsVisitorIP(t *testing.T) {
	var mu sync.Mutex
	var got []string
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("X-Forwarded-For"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user_id":7,"username":"bob"}`)
	}))
	t.Cleanup(check.Close)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			Auth: WebUIAuthSettings{CheckURL: check.URL, Cookies: []string{"tos_sess"}, UserIDField: "user_id"},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	cases := []struct {
		name, header, want string
	}{
		{"valid address", "198.51.100.4", "198.51.100.4"},
		{"rightmost valid wins", "garbage, 203.0.113.7", "203.0.113.7"},
		{"ipv6 collapses to its /64", "garbage, 2001:db8:aaaa:bbbb:cccc::1", "2001:db8:aaaa:bbbb::"},
		{"no header", "", ""},
		{"invalid only", "not-an-ip", ""},
	}
	for i, tc := range cases {
		mut := func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "tos_sess", Value: fmt.Sprintf("s%d", i)})
			if tc.header != "" {
				r.Header.Set("X-Forwarded-For", tc.header)
			}
		}
		resp, _ := webDo(t, newJarClient(t), "GET", env.ts.URL+"/api/meta", nil, mut)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: meta = %d", tc.name, resp.StatusCode)
		}
		mu.Lock()
		last := got[len(got)-1]
		mu.Unlock()
		if last != tc.want {
			t.Fatalf("%s: check X-Forwarded-For = %q, want %q", tc.name, last, tc.want)
		}
	}
}

func TestWebUIMissingMCPTokenIsAnonymous(t *testing.T) {
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user_id":9}`)
	}))
	t.Cleanup(check.Close)

	var mu sync.Mutex
	var tokens []string
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 4,
			Auth: WebUIAuthSettings{CheckURL: check.URL, UserIDField: "user_id", MCPTokenField: "mcp_token"},
		}
		d.WebTools = func(_ context.Context, token, _ string) ([]tools.Tool, func(), error) {
			mu.Lock()
			tokens = append(tokens, token)
			mu.Unlock()
			return []tools.Tool{&fakeWebTool{name: "echo"}}, func() {}, nil
		}
	})
	c := newJarClient(t)
	resp, body := webDo(t, c, "GET", env.ts.URL+"/api/meta", nil, withCookie("tos_sess", "s1"))
	meta := decodeWebBody(t, body)
	if resp.StatusCode != http.StatusOK || meta["logged_in"] != false {
		t.Fatalf("meta = %d %v, want signed out", resp.StatusCode, meta)
	}
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, withCookie("tos_sess", "s1"))
	out := decodeWebBody(t, body)
	if resp.StatusCode != http.StatusOK || out["logged_in"] != false {
		t.Fatalf("ask = %d %v, want anonymous", resp.StatusCode, out)
	}
	if out["requests_left_today"] != float64(3) {
		t.Fatalf("anonymous left = %v, want 3 of anonymous_per_day 4", out["requests_left_today"])
	}
	calls := env.turn.callsSnapshot()
	if g := guestOf(t, calls[len(calls)-1].Ext); !strings.HasPrefix(g, webAnonymousPrefix) {
		t.Fatalf("guest = %q, want anonymous even though the cookie maps to a user", g)
	}
	// The ask did not need WebTools (no token); the playground list does and
	// must receive "".
	resp, _ = webDo(t, c, "GET", env.ts.URL+"/api/tools", nil, withCookie("tos_sess", "s1"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools = %d", resp.StatusCode)
	}
	mu.Lock()
	last := tokens[len(tokens)-1]
	mu.Unlock()
	if last != "" {
		t.Fatalf("WebTools token = %q, want empty for anonymous", last)
	}
}

func TestWebUISessionCheckUnavailable(t *testing.T) {
	check := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := check.URL
	check.Close()

	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			Auth: WebUIAuthSettings{CheckURL: deadURL, UserIDField: "user_id"},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	c := newJarClient(t)
	cookie := withCookie("tos_sess", "s1")

	resp, body := webDo(t, c, "GET", env.ts.URL+"/api/meta", nil, cookie)
	meta := decodeWebBody(t, body)
	if resp.StatusCode != http.StatusOK || meta["auth_error"] != true || meta["logged_in"] != false {
		t.Fatalf("meta = %d %v, want auth_error and signed out", resp.StatusCode, meta)
	}

	for _, cse := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/ask", map[string]any{"message": "hi"}},
		{"GET", "/api/tools", nil},
		{"POST", "/api/tool", map[string]any{"name": "echo"}},
	} {
		resp, body := webDo(t, c, cse.method, env.ts.URL+cse.path, cse.body, cookie)
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("%s %s = %d %s, want 502", cse.method, cse.path, resp.StatusCode, body)
		}
		if decodeWebBody(t, body)["code"] != "auth_unavailable" {
			t.Fatalf("%s %s error = %s", cse.method, cse.path, body)
		}
	}
}

func TestWebUISSEForwardsOnlyTextDeltas(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	env.turn.fn = func(_ context.Context, _, _ string, req TurnRequest) (*agent.TurnResult, error) {
		if req.Sink == nil {
			return nil, errors.New("sink missing")
		}
		req.Sink(agent.Event{Type: agent.EventTextDelta, Text: "Hel"})
		req.Sink(agent.Event{Type: agent.EventThinkingDelta, Text: "SECRET-THINKING"})
		req.Sink(agent.Event{Type: agent.EventToolStart, ToolName: "SECRET-TOOL"})
		req.Sink(agent.Event{Type: agent.EventToolEnd, ToolName: "SECRET-TOOL", ToolOutput: "SECRET-OUTPUT"})
		req.Sink(agent.Event{Type: agent.EventTextDelta, Text: "lo"})
		return &agent.TurnResult{FinalText: "Hello"}, nil
	}

	resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+"/api/ask",
		map[string]any{"message": "hi"}, func(r *http.Request) { r.Header.Set("Accept", "text/event-stream") })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ask = %d %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("missing X-Accel-Buffering for proxies")
	}
	raw := string(body)
	if strings.Contains(raw, "SECRET") {
		t.Fatalf("stream leaked reasoning or tool traffic:\n%s", raw)
	}
	frames := parseSSE(t, raw)
	events := make([]string, 0, len(frames))
	for _, f := range frames {
		events = append(events, f.event)
	}
	// One status frame opens the turn, a fixed-label status accompanies the
	// tool call (never the tool's own name), the tool's end restores the
	// thinking label, then the remaining text and done frames.
	want := "status,delta,status,status,delta,done"
	if got := strings.Join(events, ","); got != want {
		t.Fatalf("events = %s, want %s (%v)", got, want, frames)
	}
	if frames[0].data != `{"t":"正在思考…"}` {
		t.Fatalf("opening status = %s", frames[0].data)
	}
	if frames[2].data != `{"t":"正在查資料…"}` {
		t.Fatalf("tool status = %s (unknown tools must get the generic label)", frames[2].data)
	}
	if frames[3].event != "status" || frames[3].data != `{"t":"正在思考…"}` {
		t.Fatalf("post-tool status = %+v, want the thinking label again", frames[3])
	}
	if frames[1].event != "delta" || frames[1].data != `{"t":"Hel"}` {
		t.Fatalf("frame 1 = %+v", frames[1])
	}
	if frames[4].event != "delta" || frames[4].data != `{"t":"lo"}` {
		t.Fatalf("frame 4 = %+v", frames[4])
	}
	if frames[5].event != "done" {
		t.Fatalf("last frame = %+v, want done", frames[5])
	}
	done := decodeWebBody(t, []byte(frames[5].data))
	if done["reply"] != "Hello" || done["conversation_id"] == "" || done["requests_left_today"] != float64(2) {
		t.Fatalf("done = %v", done)
	}
}

func TestWebStatusLabelUsesFixedLabels(t *testing.T) {
	cases := map[string]string{
		"mcp_shop_tos_search":          "正在查詢卡牌與攻略…",
		"mcp_shop_tos_get_card":        "正在查閱卡片資料…",
		"mcp_shop_tos_enemy_skills":    "正在查詢敵人技能…",
		"mcp_shop_tos_checkup_profile": "正在查詢背包資料…",
		"mystery_tool":                 "正在查資料…",
	}
	for name, want := range cases {
		if got := webStatusLabel(name); got != want {
			t.Errorf("webStatusLabel(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestWebUIPerIPQuotaIgnoresCookieRotation pins the abuse gate: anonymous
// quota is keyed by a cookie the visitor mints for themselves, so a fresh
// cookie (here: no cookie at all, a brand-new guest per request) must still
// hit the per-address daily cap.
func TestWebUIPerIPQuotaIgnoresCookieRotation(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, AnonymousPerIPPerDay: 2}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	ask := func(ip string) (int, map[string]any) {
		t.Helper()
		resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+"/api/ask",
			map[string]any{"message": "hi"}, withHeader("X-Forwarded-For", ip))
		return resp.StatusCode, decodeWebBody(t, body)
	}
	for i := 0; i < 2; i++ {
		if status, out := ask("203.0.113.7"); status != http.StatusOK || out["reply"] == nil {
			t.Fatalf("ask %d from the same IP = %d %v", i+1, status, out)
		}
	}
	if status, out := ask("203.0.113.7"); status != http.StatusTooManyRequests || out["code"] != "quota_exceeded" {
		t.Fatalf("third ask from the same IP = %d %v, want 429 quota_exceeded", status, out)
	}
	// Another address has its own budget.
	if status, out := ask("198.51.100.9"); status != http.StatusOK || out["reply"] == nil {
		t.Fatalf("ask from another IP = %d %v", status, out)
	}
}

// TestWebUIPerIPQuotaSeparatesMembers covers the member counter: members get
// the larger per-IP cap, and exhausting it must not consume the anonymous
// pool from the same address.
func TestWebUIPerIPQuotaSeparatesMembers(t *testing.T) {
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user_id":42,"username":"alice","mcp_token":"tok-42"}`)
	}))
	t.Cleanup(check.Close)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, MemberPerDay: 5,
			AnonymousPerIPPerDay: 5, MemberPerIPPerDay: 1,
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
	})
	member := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "s1"})
		r.Header.Set("X-Forwarded-For", "192.0.2.5")
	}
	client := newJarClient(t)
	resp, body := webDo(t, client, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, member)
	if out := decodeWebBody(t, body); resp.StatusCode != http.StatusOK || out["logged_in"] != true {
		t.Fatalf("member ask 1 = %d %s", resp.StatusCode, body)
	}
	resp, body = webDo(t, client, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, member)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("member ask 2 = %d %s, want 429 from the member IP cap", resp.StatusCode, body)
	}
	// The anonymous pool from the same address is independent.
	resp, body = webDo(t, http.DefaultClient, "POST", env.ts.URL+"/api/ask",
		map[string]any{"message": "hi"}, withHeader("X-Forwarded-For", "192.0.2.5"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("anonymous ask from the same IP = %d %s", resp.StatusCode, body)
	}
}

func TestWebRequestIP(t *testing.T) {
	srv := &Server{deps: Deps{WebUI: WebUISettings{}}}
	loopback := func(header string) *http.Request {
		r := httptest.NewRequest("GET", "/api/meta", nil)
		r.RemoteAddr = "127.0.0.1:5555" // the local reverse proxy
		if header != "" {
			r.Header.Set("X-Forwarded-For", header)
		}
		return r
	}
	// The rightmost entry is the one the nearest proxy appended; a
	// client-prepended value cannot impersonate another address.
	if got, ok := srv.webRequestIP(loopback("1.2.3.4, 203.0.113.7")); !ok || got != "203.0.113.7" {
		t.Fatalf("forwarded IP = %q ok=%t, want the rightmost entry", got, ok)
	}
	// IPv6 collapses to its /64 so one visitor cannot rotate identities
	// inside their own prefix.
	if got, ok := srv.webRequestIP(loopback("garbage, 2001:db8:aaaa:bbbb:cccc::1")); !ok || got != "2001:db8:aaaa:bbbb::" {
		t.Fatalf("ipv6 IP = %q ok=%t, want the rightmost valid entry masked to /64", got, ok)
	}
	// A direct (non-proxy) connection's own address wins over any header it
	// sent.
	r := httptest.NewRequest("GET", "/api/meta", nil)
	r.RemoteAddr = "198.51.100.4:5555"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got, ok := srv.webRequestIP(r); !ok || got != "198.51.100.4" {
		t.Fatalf("direct connection = %q ok=%t, want the connection address", got, ok)
	}
	// Loopback without a usable header resolves to nothing: callers fail open
	// on the per-address gates rather than sharing one global bucket.
	if _, ok := srv.webRequestIP(loopback("not-an-ip")); ok {
		t.Fatal("malformed forwarded entry must not become a quota identity")
	}
	if _, ok := srv.webRequestIP(loopback("")); ok {
		t.Fatal("missing forwarded entry must not become a quota identity")
	}
	// IPv4-mapped IPv6 normalizes to IPv4.
	if got, ok := srv.webRequestIP(loopback("::ffff:203.0.113.9")); !ok || got != "203.0.113.9" {
		t.Fatalf("mapped IPv6 = %q ok=%t, want 203.0.113.9", got, ok)
	}
	if webIPQuotaKey("198.51.100.4") == webIPQuotaKey("198.51.100.5") {
		t.Fatal("distinct addresses must map to distinct quota keys")
	}
	if webIPQuotaKey("198.51.100.4") != webIPQuotaKey("198.51.100.4") {
		t.Fatal("the quota key must be stable per address")
	}
	a, aok := normalizeWebIP("2001:db8:1:2::1")
	b, bok := normalizeWebIP("2001:db8:1:2::2")
	if !aok || !bok || a != b || webIPQuotaKey(a) != webIPQuotaKey(b) {
		t.Fatalf("addresses within one IPv6 /64 must share a quota key (got %q vs %q)", a, b)
	}
}

func TestWebUIPerIPGateStopsCookieRotation(t *testing.T) {
	var hits atomic.Int64
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(check.Close)
	env := newTestEnv(t, func(d *Deps) {
		d.Limits.PerGuestPerMinute = 1
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 5,
			IPPerMinute: 1,
			Auth:        WebUIAuthSettings{CheckURL: check.URL, Cookies: []string{"tos_sess"}, UserIDField: "user_id"},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	ask := func(siteCookie string) (*http.Response, []byte) {
		t.Helper()
		return webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/ask", map[string]any{"message": "q"}, func(r *http.Request) {
			// The front proxy reports the visitor address; loopback test
			// connections carry no real client identity otherwise.
			r.Header.Set("X-Forwarded-For", "203.0.113.7")
			withCookie("tos_sess", siteCookie)(r)
		})
	}
	resp, body := ask("a")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first ask = %d %s", resp.StatusCode, body)
	}
	// A fresh cookie jar is a new visitor for the per-cookie gate; the
	// per-address gate must still reject before the outbound session check.
	resp, body = ask("b")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second ask = %d %s, want 429 from the per-address gate", resp.StatusCode, body)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("session checks = %d, want 1 (the address gate runs before the check)", got)
	}
}

func TestWebUIPlaygroundSharesPerIPQuota(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 5, AnonymousPerIPPerDay: 1, AllowAnonymousPlayground: true}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	call := func() (*http.Response, []byte) {
		t.Helper()
		return webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/tool", map[string]any{"name": "echo"}, withHeader("X-Forwarded-For", "203.0.113.44"))
	}
	resp, body := call()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first tool call = %d %s", resp.StatusCode, body)
	}
	// A rotated cookie resets the per-visitor quota but not the address cap:
	// anonymous playground calls run on the service credentials, so they share
	// the same per-address budget as asks.
	resp, body = call()
	if resp.StatusCode != http.StatusTooManyRequests || decodeWebBody(t, body)["code"] != "quota_exceeded" {
		t.Fatalf("second tool call = %d %s, want 429 quota_exceeded", resp.StatusCode, body)
	}
}

// TestWebUIPlaygroundAnonymousGate covers the members-only default: anonymous
// playground calls run on the service credentials and are refused unless the
// operator opts in; signed-in members are unaffected.
func TestWebUIPlaygroundAnonymousGate(t *testing.T) {
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user_id":42,"mcp_token":"tok-42"}`)
	}))
	t.Cleanup(check.Close)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 5,
			Auth: WebUIAuthSettings{CheckURL: check.URL, Cookies: []string{"tos_sess"}, UserIDField: "user_id", MCPTokenField: "mcp_token", Cache: time.Minute},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	resp, body := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/tool", map[string]any{"name": "echo"}, withHeader("X-Forwarded-For", "203.0.113.50"))
	if resp.StatusCode != http.StatusForbidden || decodeWebBody(t, body)["code"] != "login_required" {
		t.Fatalf("anonymous tool call = %d %s, want 403 login_required", resp.StatusCode, body)
	}
	// The tool list itself stays readable for anonymous visitors (metadata
	// only; nothing executes, no data is returned).
	if resp, body := webDo(t, newJarClient(t), "GET", env.ts.URL+"/api/tools", nil, withHeader("X-Forwarded-For", "203.0.113.50")); resp.StatusCode != http.StatusOK {
		t.Fatalf("anonymous tools list = %d %s", resp.StatusCode, body)
	}
	// A signed-in member still runs tools.
	member := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "s1"})
		r.Header.Set("X-Forwarded-For", "203.0.113.50")
	}
	resp, body = webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/tool", map[string]any{"name": "echo"}, member)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member tool call = %d %s", resp.StatusCode, body)
	}
	// /api/meta reports the playground policy so the page can hide the tab.
	_, body = webDo(t, newJarClient(t), "GET", env.ts.URL+"/api/meta", nil, withHeader("X-Forwarded-For", "203.0.113.50"))
	if decodeWebBody(t, body)["allow_anonymous_playground"] != false {
		t.Fatalf("meta = %s, want allow_anonymous_playground=false", body)
	}
}

func TestWebUIResumesLatestMemberConversation(t *testing.T) {
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user_id":7}`)
	}))
	t.Cleanup(check.Close)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true,
			Auth: WebUIAuthSettings{CheckURL: check.URL, UserIDField: "user_id"},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	c := newJarClient(t)
	sess := withCookie("tos_sess", "s1")
	ask := func(body map[string]any) (string, map[string]any) {
		t.Helper()
		resp, data := webDo(t, c, "POST", env.ts.URL+"/api/ask", body, sess)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("ask = %d %s", resp.StatusCode, data)
		}
		out := decodeWebBody(t, data)
		conv, _ := out["conversation_id"].(string)
		if conv == "" {
			t.Fatalf("ask returned no conversation_id: %s", data)
		}
		return conv, out
	}

	conv1, first := ask(map[string]any{"message": "one"})
	// member_per_day: 0 inherits limits.per_guest_per_day (20 here).
	if first["requests_left_today"] != float64(19) {
		t.Fatalf("member requests_left_today = %v, want 19 (inherited limit)", first["requests_left_today"])
	}
	conv2, _ := ask(map[string]any{"message": "two"})
	if conv2 != conv1 {
		t.Fatalf("second ask started a new conversation (%q != %q); want resume", conv2, conv1)
	}
	calls := env.turn.callsSnapshot()
	if len(calls) != 2 {
		t.Fatalf("turn calls = %d", len(calls))
	}
	if calls[0].ResumeID != "" {
		t.Fatalf("first ask resumed %q", calls[0].ResumeID)
	}
	if calls[1].ResumeID == "" {
		t.Fatalf("second ask did not resume the first session (resume=%q)", calls[1].ResumeID)
	}

	conv3, _ := ask(map[string]any{"message": "three", "new_conversation": true})
	if conv3 == conv1 {
		t.Fatalf("new_conversation reused the previous conversation")
	}
	calls = env.turn.callsSnapshot()
	if calls[2].ResumeID != "" {
		t.Fatalf("new_conversation resumed %q", calls[2].ResumeID)
	}

	_, _ = ask(map[string]any{"message": "four", "conversation_id": conv3})
	calls = env.turn.callsSnapshot()
	if calls[3].ResumeID == "" {
		t.Fatalf("explicit conversation_id did not resume")
	}
}

func TestWebUIToolsListAndPlayground(t *testing.T) {
	boom := &fakeWebTool{name: "boom", desc: "always fails", run: func(context.Context, json.RawMessage) (string, error) {
		return "", errors.New("boom")
	}}
	echo := &fakeWebTool{
		name: "echo", desc: "echoes arguments",
		schema: map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
	}
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, AllowAnonymousPlayground: true}
		d.WebTools = staticWebTools(boom, echo) // deliberately unsorted
	})
	c := newJarClient(t)

	resp, body := webDo(t, c, "GET", env.ts.URL+"/api/tools", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools = %d %s", resp.StatusCode, body)
	}
	var list struct {
		Tools []webToolInfo `json:"tools"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode tools: %v", err)
	}
	if len(list.Tools) != 2 || list.Tools[0].Name != "boom" || list.Tools[1].Name != "echo" {
		t.Fatalf("tools = %+v, want sorted boom, echo", list.Tools)
	}
	if !list.Tools[1].ReadOnly || list.Tools[1].Parameters["type"] != "object" {
		t.Fatalf("echo tool info = %+v", list.Tools[1])
	}

	run := func(name string, args any) (*http.Response, map[string]any) {
		t.Helper()
		payload := map[string]any{"name": name}
		if args != nil {
			payload["arguments"] = args
		}
		resp, data := webDo(t, c, "POST", env.ts.URL+"/api/tool", payload, nil)
		return resp, decodeWebBody(t, data)
	}

	resp, out := run("echo", map[string]any{"q": "hi"})
	if resp.StatusCode != http.StatusOK || out["ok"] != true || out["output"] != `out:{"q":"hi"}` {
		t.Fatalf("echo run = %d %v", resp.StatusCode, out)
	}
	if out["requests_left_today"] != float64(2) {
		t.Fatalf("echo left = %v, want 2", out["requests_left_today"])
	}

	resp, out = run("nope", nil)
	if resp.StatusCode != http.StatusBadRequest || out["code"] != "unknown_tool" {
		t.Fatalf("unknown tool = %d %v", resp.StatusCode, out)
	}

	// The reserve now happens before the visitor's servers are dialed, so an
	// unknown name consumes one unit too (probing the allow-list is not free).
	resp, out = run("boom", nil)
	if resp.StatusCode != http.StatusOK || out["ok"] != false || out["error"] != "boom" {
		t.Fatalf("boom run = %d %v", resp.StatusCode, out)
	}
	if out["requests_left_today"] != float64(0) {
		t.Fatalf("boom left = %v, want 0", out["requests_left_today"])
	}

	resp, out = run("echo", map[string]any{})
	if resp.StatusCode != http.StatusTooManyRequests || out["code"] != "quota_exceeded" {
		t.Fatalf("fourth run = %d %v, want 429 quota_exceeded", resp.StatusCode, out)
	}
}

func TestWebUIToolTimeout(t *testing.T) {
	slow := &fakeWebTool{name: "slow", run: func(ctx context.Context, _ json.RawMessage) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}}
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, AllowAnonymousPlayground: true}
		d.WebTools = staticWebTools(slow)
		d.TurnLimits.Timeout = 50 * time.Millisecond
	})
	resp, body := webDo(t, http.DefaultClient, "POST", env.ts.URL+"/api/tool", map[string]any{"name": "slow"}, nil)
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("slow tool = %d %s, want 504", resp.StatusCode, body)
	}
}

func TestWebUIIdentityCache(t *testing.T) {
	var hits atomic.Int64
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user_id":5}`)
	}))
	t.Cleanup(check.Close)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	env := newTestEnv(t, func(d *Deps) {
		d.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true,
			// Selecting the site's cookie keeps the cache key stable: the
			// page's own visitor cookie is minted on the first request and
			// would change the raw Cookie header.
			Auth: WebUIAuthSettings{CheckURL: check.URL, Cookies: []string{"tos_sess"}, UserIDField: "user_id", Cache: time.Minute},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	c := newJarClient(t)
	sess := withCookie("tos_sess", "s1")

	for i := 0; i < 2; i++ {
		resp, body := webDo(t, c, "GET", env.ts.URL+"/api/meta", nil, sess)
		if resp.StatusCode != http.StatusOK || decodeWebBody(t, body)["logged_in"] != true {
			t.Fatalf("meta = %d %s", resp.StatusCode, body)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("session checks = %d, want 1 within the cache window", got)
	}
	advance(2 * time.Minute)
	if resp, _ := webDo(t, c, "GET", env.ts.URL+"/api/meta", nil, sess); resp.StatusCode != http.StatusOK {
		t.Fatalf("meta after expiry = %d", resp.StatusCode)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("session checks = %d, want 2 after the cache expired", got)
	}
}

func TestWebUITokenCacheHonorsExpiry(t *testing.T) {
	var hits atomic.Int64
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		clockMu.Lock()
		exp := now.Add(2 * time.Minute).Format(time.RFC3339)
		clockMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"user_id":42,"mcp_token":"tok-%d","mcp_token_expires_at":%q}`, n, exp)
	}))
	t.Cleanup(check.Close)

	var toolMu sync.Mutex
	var tokens []string
	env := newTestEnv(t, func(d *Deps) {
		d.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		d.WebUI = WebUISettings{
			Enabled: true,
			Auth: WebUIAuthSettings{
				CheckURL: check.URL, UserIDField: "user_id",
				MCPTokenField: "mcp_token", ExpiryField: "mcp_token_expires_at",
				Cache: time.Minute,
			},
		}
		d.WebTools = func(_ context.Context, token, _ string) ([]tools.Tool, func(), error) {
			toolMu.Lock()
			tokens = append(tokens, token)
			toolMu.Unlock()
			return []tools.Tool{&fakeWebTool{name: "echo"}}, func() {}, nil
		}
	})
	c := newJarClient(t)
	sess := withCookie("tos_sess", "s1")
	ask := func() {
		t.Helper()
		resp, body := webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, sess)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("ask = %d %s", resp.StatusCode, body)
		}
	}

	ask()
	ask()
	if got := hits.Load(); got != 1 {
		t.Fatalf("session checks = %d, want 1 while the token is cached", got)
	}

	// Past the token's expiry: the next request re-checks and gets a fresh one.
	clockMu.Lock()
	now = now.Add(3 * time.Minute)
	clockMu.Unlock()
	ask()
	if got := hits.Load(); got != 2 {
		t.Fatalf("session checks = %d, want 2 after the token expired", got)
	}
	toolMu.Lock()
	last := tokens[len(tokens)-1]
	toolMu.Unlock()
	if last != "tok-2" {
		t.Fatalf("WebTools token after refresh = %q, want tok-2", last)
	}
}

func TestWebUITokenRevocationForgetsCache(t *testing.T) {
	var hits atomic.Int64
	var revoked atomic.Bool
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if revoked.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
			return
		}
		_, _ = io.WriteString(w, `{"user_id":42,"mcp_token":"tok-live"}`)
	}))
	t.Cleanup(check.Close)

	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			Auth: WebUIAuthSettings{CheckURL: check.URL, UserIDField: "user_id", MCPTokenField: "mcp_token", Cache: time.Minute},
		}
		d.WebTools = func(_ context.Context, token, _ string) ([]tools.Tool, func(), error) {
			if token == "tok-live" && revoked.Load() {
				return nil, nil, errors.New("401 from the MCP server")
			}
			return []tools.Tool{&fakeWebTool{name: "echo"}}, func() {}, nil
		}
	})
	c := newJarClient(t)
	sess := withCookie("tos_sess", "s1")
	ask := func() (*http.Response, map[string]any) {
		t.Helper()
		resp, body := webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, sess)
		return resp, decodeWebBody(t, body)
	}

	if resp, out := ask(); resp.StatusCode != http.StatusOK || out["logged_in"] != true {
		t.Fatalf("member ask = %d %v", resp.StatusCode, out)
	}

	// The site revoked the session; its MCP layer now rejects the cached token.
	revoked.Store(true)
	resp, out := ask()
	if resp.StatusCode != http.StatusBadGateway || out["code"] != "auth_unavailable" {
		t.Fatalf("revoked ask = %d %v, want 502 auth_unavailable", resp.StatusCode, out)
	}

	// The failed credential was forgotten: the very next request re-checks and
	// falls back to anonymous instead of reusing the dead token.
	resp, body := webDo(t, c, "GET", env.ts.URL+"/api/meta", nil, sess)
	meta := decodeWebBody(t, body)
	if resp.StatusCode != http.StatusOK || meta["logged_in"] != false {
		t.Fatalf("meta after revocation = %d %v, want signed out", resp.StatusCode, meta)
	}
	if resp, out := ask(); resp.StatusCode != http.StatusOK || out["logged_in"] != false {
		t.Fatalf("anonymous ask after revocation = %d %v", resp.StatusCode, out)
	}
	if got := hits.Load(); got != 2 {
		// The initial check plus the one after revocation. The final anonymous
		// ask is answered from the brief negative cache instead of checking
		// again; a flood of the same dead cookie must not amplify outbound.
		t.Fatalf("session checks = %d, want 2 (initial, after revocation)", got)
	}
}

func TestWebUIPostRequiresJSONAndSameOrigin(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	c := newJarClient(t)

	// A form-style content type is exactly what a cross-origin HTML form can
	// send; it must be refused before any session check or quota spend.
	resp, body := webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, func(r *http.Request) {
		r.Header.Set("Content-Type", "text/plain")
	})
	if resp.StatusCode != http.StatusUnsupportedMediaType || decodeWebBody(t, body)["code"] != "unsupported_media_type" {
		t.Fatalf("text/plain ask = %d %s, want 415", resp.StatusCode, body)
	}

	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/tool", map[string]any{"name": "echo"}, func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example")
	})
	if resp.StatusCode != http.StatusForbidden || decodeWebBody(t, body)["code"] != "forbidden_origin" {
		t.Fatalf("cross-origin tool = %d %s, want 403", resp.StatusCode, body)
	}

	// A same-origin Origin header (the integrating site behind its proxy) is
	// accepted, and rejected posts did not consume quota.
	resp, body = webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, func(r *http.Request) {
		r.Header.Set("Origin", env.ts.URL)
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("same-origin ask = %d %s", resp.StatusCode, body)
	}
	if got := decodeWebBody(t, body)["requests_left_today"]; got != float64(2) {
		t.Fatalf("same-origin ask left = %v, want 2 (rejected posts cost no quota)", got)
	}
}

func TestWebUINegativeCheckCached(t *testing.T) {
	var hits atomic.Int64
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(check.Close)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true,
			Auth: WebUIAuthSettings{CheckURL: check.URL, Cookies: []string{"tos_sess"}, UserIDField: "user_id", Cache: time.Minute},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	c := newJarClient(t)
	sess := withCookie("tos_sess", "dead")
	for i := 0; i < 2; i++ {
		resp, body := webDo(t, c, "GET", env.ts.URL+"/api/meta", nil, sess)
		if resp.StatusCode != http.StatusOK || decodeWebBody(t, body)["logged_in"] != false {
			t.Fatalf("meta = %d %s", resp.StatusCode, body)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("session checks = %d, want 1 (the signed-out answer is cached briefly)", got)
	}
}

func TestWebUIRateGatePrecedesSessionCheck(t *testing.T) {
	var hits atomic.Int64
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(check.Close)
	env := newTestEnv(t, func(d *Deps) {
		d.Limits.PerGuestPerMinute = 1
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 5,
			Auth: WebUIAuthSettings{CheckURL: check.URL, Cookies: []string{"tos_sess"}, UserIDField: "user_id"},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	c := newJarClient(t)
	if resp, body := webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "one"}, withCookie("tos_sess", "a")); resp.StatusCode != http.StatusOK {
		t.Fatalf("first ask = %d %s", resp.StatusCode, body)
	}
	// A different site cookie (so the negative cache cannot answer) from the
	// same browser: the pre-identity gate rejects before the outbound check.
	resp, body := webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "two"}, withCookie("tos_sess", "b"))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second ask = %d %s, want 429", resp.StatusCode, body)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("session checks = %d, want 1 (the rate gate runs before the check)", got)
	}
	if calls := env.turn.callsSnapshot(); len(calls) != 1 {
		t.Fatalf("turns = %d, want 1", len(calls))
	}
}

func testPNG() []byte {
	return []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
}

func testJPEG() []byte {
	return []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0}
}

func TestWebUIAskImages(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 20}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	c := newJarClient(t)
	ask := func(body map[string]any) (*http.Response, map[string]any) {
		t.Helper()
		resp, data := webDo(t, c, "POST", env.ts.URL+"/api/ask", body, nil)
		return resp, decodeWebBody(t, data)
	}

	png := testPNG()
	resp, out := ask(map[string]any{
		"message": "what is this?",
		"images":  []map[string]any{{"media_type": "image/png", "data": base64.StdEncoding.EncodeToString(png)}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("image ask = %d %v", resp.StatusCode, out)
	}
	calls := env.turn.callsSnapshot()
	if len(calls) != 1 || len(calls[0].Images) != 1 {
		t.Fatalf("turn images = %+v", calls)
	}
	if got := calls[0].Images[0]; got.MIMEType != "image/png" || !bytes.Equal(got.Data, png) || got.Filename == "" {
		t.Fatalf("image part = %+v", got)
	}

	// A turn carrying only images (no text) is allowed.
	resp, out = ask(map[string]any{
		"images": []map[string]any{{"media_type": "image/jpeg", "data": base64.StdEncoding.EncodeToString(testJPEG())}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("image-only ask = %d %v", resp.StatusCode, out)
	}
	calls = env.turn.callsSnapshot()
	if last := calls[len(calls)-1]; last.Message != "" || len(last.Images) != 1 {
		t.Fatalf("image-only turn = %+v", last)
	}

	// The documented maximum: two images in one turn.
	resp, out = ask(map[string]any{
		"message": "compare",
		"images": []map[string]any{
			{"media_type": "image/png", "data": base64.StdEncoding.EncodeToString(png)},
			{"media_type": "image/jpeg", "data": base64.StdEncoding.EncodeToString(testJPEG())},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("two-image ask = %d %v", resp.StatusCode, out)
	}
	calls = env.turn.callsSnapshot()
	if last := calls[len(calls)-1]; len(last.Images) != 2 ||
		last.Images[0].Filename != "image-1.png" || last.Images[1].Filename != "image-2.jpg" {
		t.Fatalf("two-image turn = %+v", last.Images)
	}

	// Exactly the per-image cap is accepted, not only sizes below it.
	atCap := make([]byte, webMaxImageBytes)
	copy(atCap, png)
	resp, out = ask(map[string]any{
		"message": "cap",
		"images":  []map[string]any{{"media_type": "image/png", "data": base64.StdEncoding.EncodeToString(atCap)}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("image at cap = %d %v", resp.StatusCode, out)
	}

	manyEmpty := make([]map[string]any, 64)
	for i := range manyEmpty {
		manyEmpty[i] = map[string]any{}
	}

	// images:null (a page serializing an absent attachment list) is a text ask.
	resp, out = ask(map[string]any{"message": "no attachments", "images": nil})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("null images = %d %v", resp.StatusCode, out)
	}
	for _, tc := range []struct {
		name   string
		images []map[string]any
		code   string
	}{
		{
			"too many",
			[]map[string]any{
				{"media_type": "image/png", "data": base64.StdEncoding.EncodeToString(png)},
				{"media_type": "image/png", "data": base64.StdEncoding.EncodeToString(png)},
				{"media_type": "image/png", "data": base64.StdEncoding.EncodeToString(png)},
			},
			"too_many_images",
		},
		{"many empty entries", manyEmpty, "too_many_images"},
		{"bad type", []map[string]any{{"media_type": "image/gif", "data": base64.StdEncoding.EncodeToString(png)}}, "unsupported_image_type"},
		{"bad base64", []map[string]any{{"media_type": "image/png", "data": "not base64!"}}, "invalid_image"},
		{"data url prefix", []map[string]any{{"media_type": "image/png", "data": "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)}}, "invalid_image"},
		{"signature mismatch", []map[string]any{{"media_type": "image/jpeg", "data": base64.StdEncoding.EncodeToString(png)}}, "invalid_image"},
		{"empty data", []map[string]any{{"media_type": "image/png", "data": ""}}, "invalid_image"},
	} {
		resp, out := ask(map[string]any{"message": "x", "images": tc.images})
		if resp.StatusCode != http.StatusBadRequest || out["code"] != tc.code {
			t.Fatalf("%s = %d %v, want 400 %s", tc.name, resp.StatusCode, out, tc.code)
		}
	}

	// One decoded image above 5 MiB is refused before the turn runs.
	big := make([]byte, webMaxImageBytes+1)
	copy(big, png)
	resp, out = ask(map[string]any{
		"message": "x",
		"images":  []map[string]any{{"media_type": "image/png", "data": base64.StdEncoding.EncodeToString(big)}},
	})
	if resp.StatusCode != http.StatusBadRequest || out["code"] != "image_too_large" {
		t.Fatalf("oversized image = %d %v, want 400 image_too_large", resp.StatusCode, out)
	}

	// Attachment validation happens before the stream opens, so even an SSE
	// client gets the real HTTP status and the specific code as JSON.
	resp, data := webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{
		"message": "x",
		"images":  []map[string]any{{"media_type": "image/gif", "data": base64.StdEncoding.EncodeToString(png)}},
	}, withHeader("Accept", "text/event-stream"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("SSE invalid image = %d %s", resp.StatusCode, data)
	}
	if out := decodeWebBody(t, data); out["code"] != "unsupported_image_type" {
		t.Fatalf("SSE invalid image code = %v", out)
	}
}

// TestWebAskSurvivesReadTimeout pins a production failure: the upload read
// window is re-armed on the last body read, which can land after the body has
// hit EOF and net/http has started its background read; the deadline then
// fires during the turn, net/http cancels the connection context, the stream
// dies with "the request was canceled", and the still-open keep-alive
// connection reuses the canceled context for the next request (which then dies
// at the quota reservation). /api/ask must drop the deadline once the body is
// parsed.
func TestWebAskSurvivesReadTimeout(t *testing.T) {
	idle := webAskReadIdle
	webAskReadIdle = 200 * time.Millisecond
	t.Cleanup(func() { webAskReadIdle = idle })

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ft := &fakeTurn{st: st}
	ft.fn = func(ctx context.Context, _, _ string, _ TurnRequest) (*agent.TurnResult, error) {
		// Outlast the upload read window the way an image turn can.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(700 * time.Millisecond):
		}
		return &agent.TurnResult{FinalText: "slow-ok"}, nil
	}
	srv, err := New(Deps{
		Store:           st,
		Turn:            ft.run,
		Tokens:          map[string]string{"web": "test-token"},
		Limits:          Limits{PerGuestPerDay: 20, PerGuestPerMinute: 1000, GlobalPerDay: 200, PerGuestConcurrency: 1, GlobalConcurrency: 2},
		TurnLimits:      TurnLimits{Timeout: 5 * time.Second, MaxIterations: 7},
		Memory:          MemoryLimits{MaxMessages: 20, MaxChars: 8000, IdleReset: 24 * time.Hour},
		WebUI:           WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3},
		WebTools:        staticWebTools(&fakeWebTool{name: "echo"}),
		MaxMessageChars: 100_000,
		Logger:          log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// The body must declare more than webAskSmallBody so the upload window
	// (the deadline this test is about) actually arms.
	long := strings.Repeat("a", webAskSmallBody+4<<10)
	client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1}}
	ask := func(label string) {
		t.Helper()
		resp, body := webDo(t, client, "POST", ts.URL+"/api/ask",
			map[string]any{"message": long}, withHeader("Accept", "text/event-stream"))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: ask = %d %s", label, resp.StatusCode, body)
		}
		frames := parseSSE(t, string(body))
		for _, f := range frames {
			if f.event == "error" {
				t.Fatalf("%s: stream failed: %s", label, body)
			}
		}
		if len(frames) == 0 || frames[len(frames)-1].event != "done" {
			t.Fatalf("%s: no done frame: %s", label, body)
		}
		if got := decodeWebBody(t, []byte(frames[len(frames)-1].data)); got["reply"] != "slow-ok" {
			t.Fatalf("%s: done = %v", label, got)
		}
	}
	ask("first")  // the slow turn must outlive the upload read window
	ask("second") // the reused keep-alive connection must not be poisoned
}

func TestParseWebAskSmallBodyBypassesSlots(t *testing.T) {
	srv := &Server{webAskSlots: make(chan struct{}, webAskParseConcurrency)}
	for i := 0; i < webAskParseConcurrency; i++ {
		srv.webAskSlots <- struct{}{}
	}

	// A body whose declared length is small parses without a slot even when
	// every upload slot is taken: a flood of stalled uploads must not crowd
	// ordinary text asks out.
	small := `{"message":"hi"}`
	req := httptest.NewRequest("POST", "/api/ask", strings.NewReader(small))
	req.ContentLength = int64(len(small))
	in, images, fault := srv.parseWebAsk(httptest.NewRecorder(), req)
	if fault != nil || in == nil || in.Message != "hi" || len(images) != 0 {
		t.Fatalf("small body with full slots = %+v %+v %+v", in, images, fault)
	}

	// A large body with no free slot fails fast as busy instead of waiting.
	large := `{"message":"` + strings.Repeat("a", webAskSmallBody) + `"}`
	req = httptest.NewRequest("POST", "/api/ask", strings.NewReader(large))
	req.ContentLength = int64(len(large))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, fault := srv.parseWebAsk(httptest.NewRecorder(), req.WithContext(ctx)); fault == nil || fault.Code != "busy" {
		t.Fatalf("large body with full slots = %+v", fault)
	}
	if got := len(srv.webAskSlots); got != webAskParseConcurrency {
		t.Fatalf("busy path leaked a parse slot: %d/%d held", got, webAskParseConcurrency)
	}
}

func TestReadWebAskBodyLimits(t *testing.T) {
	// A declared length over the cap is refused before the body is read. The
	// actual body here is tiny; only the declared length is over the limit.
	req := httptest.NewRequest("POST", "/api/ask", strings.NewReader(`{"message":"x"}`))
	req.ContentLength = webAskBodyLimit + 1
	if _, fault := readWebAsk(httptest.NewRecorder(), req); fault == nil || fault.Code != "body_too_large" {
		t.Fatalf("declared oversize fault = %+v", fault)
	}

	// An undeclared (chunked) body that exceeds the cap maps to the same code.
	// The unterminated string keeps the decoder reading until MaxBytesReader
	// trips instead of failing on syntax.
	body := io.MultiReader(
		strings.NewReader(`{"message":"`),
		bytes.NewReader(bytes.Repeat([]byte{'a'}, webAskBodyLimit)),
	)
	req = httptest.NewRequest("POST", "/api/ask", body)
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	if _, fault := readWebAsk(rec, req); fault == nil || fault.Code != "body_too_large" {
		t.Fatalf("chunked oversize fault = %+v", fault)
	}

	// A read deadline expiring mid-upload is reported as a timeout, not as
	// malformed JSON.
	req = httptest.NewRequest("POST", "/api/ask", timeoutReader{})
	req.ContentLength = 1024
	if _, fault := readWebAsk(httptest.NewRecorder(), req); fault == nil || fault.Code != "body_timeout" {
		t.Fatalf("timeout fault = %+v", fault)
	}
}

type timeoutReader struct{}

func (timeoutReader) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

func TestNewWebUIValidation(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	base := func() Deps {
		return Deps{
			Store:  st,
			Turn:   func(context.Context, string, string, TurnRequest) (*agent.TurnResult, error) { return nil, nil },
			Tokens: map[string]string{"web": "test-token"},
			Limits: Limits{PerGuestPerDay: 1, PerGuestPerMinute: 1, GlobalPerDay: 1, PerGuestConcurrency: 1, GlobalConcurrency: 1},
		}
	}

	d := base()
	d.WebUI = WebUISettings{Enabled: true}
	if _, err := New(d); err == nil || !strings.Contains(err.Error(), "WebTools") {
		t.Fatalf("New without WebTools: %v", err)
	}

	d = base()
	d.WebUI = WebUISettings{Enabled: true}
	d.WebTools = staticWebTools()
	if _, err := New(d); err != nil {
		t.Fatalf("New with WebTools: %v", err)
	}

	d = base()
	d.Tokens = map[string]string{"webui": "test-token"}
	d.WebUI = WebUISettings{Enabled: true}
	d.WebTools = staticWebTools()
	if _, err := New(d); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("New with reserved client name: %v", err)
	}

	d = base()
	d.WebUI = WebUISettings{Enabled: true, Auth: WebUIAuthSettings{MCPTokenField: "mcp_token", Cache: time.Minute}}
	d.WebTools = staticWebTools()
	srv, err := New(d)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if srv.deps.WebUI.Auth.Cache != time.Minute {
		t.Fatalf("token-bound webui lost its cache setting: %v", srv.deps.WebUI.Auth.Cache)
	}
}

func TestSettingsFromWebUI(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		s := SettingsFrom(config.MCPServeConfig{WebUI: config.MCPServeWebUI{
			Enabled: true,
			Auth:    config.MCPServeWebUIAuth{CheckURL: "https://site.example/api/session"},
		}})
		w := s.WebUI
		if !w.Enabled || w.Auth.CheckURL == "" {
			t.Fatalf("webui = %+v", w)
		}
		if w.AnonymousPerDay != DefaultWebUIAnonymousPerDay {
			t.Fatalf("anonymous_per_day = %d, want %d", w.AnonymousPerDay, DefaultWebUIAnonymousPerDay)
		}
		if w.Auth.UserIDField != "user_id" || w.Auth.MCPTokenField != "mcp_token" {
			t.Fatalf("auth fields = %+v", w.Auth)
		}
		if w.Auth.ExpiryField != "mcp_token_expires_at" {
			t.Fatalf("expiry field = %q, want mcp_token_expires_at", w.Auth.ExpiryField)
		}
		if w.Auth.Cache != time.Duration(DefaultWebUICacheSeconds)*time.Second {
			t.Fatalf("cache = %v, want the default", w.Auth.Cache)
		}
		if w.MemberPerDay != 0 {
			t.Fatalf("member_per_day = %d, want 0 (inherit)", w.MemberPerDay)
		}
	})
	t.Run("expiry field disabled", func(t *testing.T) {
		s := SettingsFrom(config.MCPServeConfig{WebUI: config.MCPServeWebUI{
			Enabled: true,
			Auth:    config.MCPServeWebUIAuth{CheckURL: "https://site.example/api/session", MCPTokenExpiresField: "-"},
		}})
		if s.WebUI.Auth.ExpiryField != "" {
			t.Fatalf("expiry field = %q, want disabled", s.WebUI.Auth.ExpiryField)
		}
	})
	t.Run("token field disabled restores caching", func(t *testing.T) {
		s := SettingsFrom(config.MCPServeConfig{WebUI: config.MCPServeWebUI{
			Enabled: true,
			Auth:    config.MCPServeWebUIAuth{CheckURL: "https://site.example/api/session", MCPTokenField: "-"},
		}})
		if s.WebUI.Auth.MCPTokenField != "" {
			t.Fatalf("mcp_token_field = %q, want disabled", s.WebUI.Auth.MCPTokenField)
		}
		if s.WebUI.Auth.Cache != time.Duration(DefaultWebUICacheSeconds)*time.Second {
			t.Fatalf("cache = %v, want the default", s.WebUI.Auth.Cache)
		}
	})
	t.Run("negative cache disables", func(t *testing.T) {
		s := SettingsFrom(config.MCPServeConfig{WebUI: config.MCPServeWebUI{
			Enabled: true,
			Auth:    config.MCPServeWebUIAuth{CheckURL: "https://site.example/api/session", MCPTokenField: "-", CacheSeconds: -1},
		}})
		if s.WebUI.Auth.Cache != 0 {
			t.Fatalf("cache = %v, want 0", s.WebUI.Auth.Cache)
		}
	})
	t.Run("negative anonymous quota means unlimited", func(t *testing.T) {
		s := SettingsFrom(config.MCPServeConfig{WebUI: config.MCPServeWebUI{Enabled: true, AllowAnonymous: true, AnonymousPerDay: -1}})
		if s.WebUI.AnonymousPerDay != -1 {
			t.Fatalf("anonymous_per_day = %d, want -1 (unlimited)", s.WebUI.AnonymousPerDay)
		}
	})
	t.Run("per-address defaults", func(t *testing.T) {
		s := SettingsFrom(config.MCPServeConfig{})
		if s.WebUI.IPPerMinute != DefaultWebUIPerIPPerMinute || s.WebUI.ClientIPHeader != DefaultWebUIClientIPHeader || s.WebUI.AllowAnonymousPlayground {
			t.Fatalf("webui per-address defaults = %+v", s.WebUI)
		}
		// Negative disables the per-minute gate.
		neg := SettingsFrom(config.MCPServeConfig{WebUI: config.MCPServeWebUI{IPPerMinute: -1}})
		if neg.WebUI.IPPerMinute != -1 {
			t.Fatalf("ip_per_minute = %d, want -1 (disabled)", neg.WebUI.IPPerMinute)
		}
	})
}

func TestValidateWebUI(t *testing.T) {
	if err := (Settings{}).ValidateWebUI(); err != nil {
		t.Fatalf("disabled webui must validate: %v", err)
	}
	if err := (Settings{WebUI: WebUISettings{Enabled: true}}).ValidateWebUI(); err == nil {
		t.Fatalf("enabled without check_url or allow_anonymous must fail")
	}
	if err := (Settings{WebUI: WebUISettings{Enabled: true, AllowAnonymous: true}}).ValidateWebUI(); err != nil {
		t.Fatalf("anonymous-only webui must validate: %v", err)
	}
	bad := Settings{WebUI: WebUISettings{Enabled: true, AllowAnonymous: true, Auth: WebUIAuthSettings{CheckURL: "ftp://x"}}}
	if err := bad.ValidateWebUI(); err == nil {
		t.Fatalf("non-http check_url must fail")
	}
	badCookie := Settings{WebUI: WebUISettings{Enabled: true, AllowAnonymous: true, Auth: WebUIAuthSettings{Cookies: []string{"a=b"}}}}
	if err := badCookie.ValidateWebUI(); err == nil {
		t.Fatalf("cookie name with '=' must fail")
	}
	badHeader := Settings{WebUI: WebUISettings{Enabled: true, AllowAnonymous: true, ClientIPHeader: "X Forwarded For"}}
	if err := badHeader.ValidateWebUI(); err == nil {
		t.Fatalf("header name with spaces must fail")
	}
}

// Tool-result images saved under MediaDir become SSE image events with the
// file bytes; anything outside MediaDir or not content-addressed is ignored.
func TestEmitWebToolImages(t *testing.T) {
	dir := t.TempDir()
	name := "mcp_0123456789abcdef.svg"
	data := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`)
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}
	srv := &Server{deps: Deps{MediaDir: dir}}

	rec := httptest.NewRecorder()
	sw := newSSEWriter(rec)
	defer sw.close()
	output := "[image: image/svg+xml, 0 KiB, saved to /srv/go-agent/profiles/shop/tmp/mcp_media/" + name + " — use vision_analyze to inspect it]"
	if n := srv.emitWebToolImages(sw, output, webImagesPerTurn); n != 1 {
		t.Fatalf("emitted = %d, want 1", n)
	}
	var got sseFrame
	for _, f := range parseSSE(t, rec.Body.String()) {
		if f.event == "image" {
			got = f
		}
	}
	if got.event == "" {
		t.Fatalf("no image frame in %q", rec.Body.String())
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(got.data), &payload); err != nil {
		t.Fatalf("image payload: %v", err)
	}
	if payload["mime"] != "image/svg+xml" || payload["name"] != name {
		t.Fatalf("payload = %+v", payload)
	}
	raw, err := base64.StdEncoding.DecodeString(payload["data"])
	if err != nil || !bytes.Equal(raw, data) {
		t.Fatalf("image bytes mismatch: %v", err)
	}

	// Arbitrary paths and non content-addressed names never reach the client.
	for _, bad := range []string{
		"[image: image/png, 1 KiB, saved to /etc/passwd — use vision_analyze to inspect it]",
		"[image: image/png, 1 KiB, saved to /srv/go-agent/profiles/shop/tmp/mcp_media/../../etc/passwd — use vision_analyze to inspect it]",
	} {
		recBad := httptest.NewRecorder()
		swBad := newSSEWriter(recBad)
		if n := srv.emitWebToolImages(swBad, bad, webImagesPerTurn); n != 0 {
			t.Fatalf("unsafe marker emitted %d images: %q", n, bad)
		}
		swBad.close()
	}
}
