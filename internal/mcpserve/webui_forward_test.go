package mcpserve

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// internalEvent is one captured request to the fake site-internal sink.
type internalEvent struct {
	path  string
	token string
	xff   string
	body  map[string]any
	raw   []byte
}

// fakeInternalSink records forwarded events and answers with the configured
// status.
func fakeInternalSink(t *testing.T, status int) (*httptest.Server, func() []internalEvent) {
	t.Helper()
	var mu sync.Mutex
	var events []internalEvent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		events = append(events, internalEvent{
			path:  r.URL.Path,
			token: r.Header.Get("X-Internal-Token"),
			xff:   r.Header.Get("X-Forwarded-For"),
			body:  body,
			raw:   raw,
		})
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []internalEvent {
		mu.Lock()
		defer mu.Unlock()
		return append([]internalEvent(nil), events...)
	}
}

// withWebTools supplies the WebTools dependency New requires whenever the
// web UI is enabled (leave an explicitly set one alone).
func withWebTools(d *Deps) {
	if d.WebTools == nil {
		d.WebTools = staticWebTools()
	}
}

// memberCheckServer answers the session check as a fixed member.
func memberCheckServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// memberWebUI is the web UI settings for a member-facing test with the
// internal sink wired.
func memberWebUI(checkURL, internalURL string) WebUISettings {
	return WebUISettings{
		Enabled:         true,
		AllowAnonymous:  true,
		AnonymousPerDay: 3,
		MemberPerDay:    5,
		InternalURL:     internalURL,
		InternalToken:   "internal-sekret",
		Auth: WebUIAuthSettings{
			CheckURL:    checkURL,
			Cookies:     []string{"tos_sess"},
			UserIDField: "user_id",
			NameField:   "username",
			Cache:       time.Minute,
		},
	}
}

// withMember identifies the request as signed in and supplies the visitor
// address the proxy would report.
func withMember(ts *httptest.Server) func(*http.Request) {
	return func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "s1"})
		r.Header.Set("X-Forwarded-For", "203.0.113.7")
		r.Header.Set("Origin", ts.URL)
	}
}

func TestWebFeedbackForwardsToInternalSink(t *testing.T) {
	sink, events := fakeInternalSink(t, http.StatusOK)
	check := memberCheckServer(t, `{"user_id":42,"username":"alice","plan":"pro","chat_daily_quota":7}`)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = memberWebUI(check.URL, sink.URL)
		withWebTools(d)
	})

	note := strings.Repeat("壞", 250)
	resp, body := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/feedback", map[string]any{
		"conversation_id":  "conv-abc",
		"rating":           -1,
		"reason":           "wrong",
		"note":             note,
		"question_excerpt": "   ",
		"tools":            []string{"search", "", "  fetch  ", strings.Repeat("x", 100)},
		"turn_ms":          1234,
	}, withMember(env.ts))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("feedback = %d %s", resp.StatusCode, body)
	}
	out := decodeWebBody(t, body)
	if out["ok"] != true {
		t.Fatalf("feedback body = %v, want ok:true", out)
	}
	got := events()
	if len(got) != 1 {
		t.Fatalf("internal sink received %d events, want 1", len(got))
	}
	ev := got[0]
	if ev.path != "/internal/feedback" {
		t.Fatalf("sink path = %q", ev.path)
	}
	if ev.token != "internal-sekret" {
		t.Fatalf("internal token = %q", ev.token)
	}
	if ev.xff != "203.0.113.7" {
		t.Fatalf("sink X-Forwarded-For = %q, want the validated visitor address", ev.xff)
	}
	if ev.body["user_id"] != float64(42) || ev.body["conversation_id"] != "conv-abc" ||
		ev.body["rating"] != float64(-1) || ev.body["reason"] != "wrong" || ev.body["turn_ms"] != float64(1234) {
		t.Fatalf("sink payload = %v", ev.body)
	}
	// 250 runes in, 200 runes out.
	gotNote := ev.body["note"].(string)
	if runeLen(gotNote) != 200 || !strings.HasPrefix(note, gotNote) {
		t.Fatalf("note truncated to %d runes (%q...), want 200", runeLen(gotNote), gotNote[:20])
	}
	if ev.body["question_excerpt"] != "" {
		t.Fatalf("question_excerpt = %v, want empty", ev.body["question_excerpt"])
	}
	rawTools := ev.body["tools"].([]any)
	if len(rawTools) != 3 || rawTools[0] != "search" || rawTools[1] != "fetch" || runeLen(rawTools[2].(string)) != 64 {
		t.Fatalf("tools = %v, want sanitized [search fetch <64 runes>]", rawTools)
	}

	// The same session-check result feeds the page's quota display, through
	// the identity cache: plan and the site's per-user daily cap.
	_, metaBody := webDo(t, newJarClient(t), "GET", env.ts.URL+"/api/meta", nil, func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "s1"})
	})
	meta := decodeWebBody(t, metaBody)
	if meta["plan"] != "pro" || meta["chat_daily_quota"] != float64(7) {
		t.Fatalf("member meta = %v, want plan=pro chat_daily_quota=7", meta)
	}
}

func TestWebFeedbackAnonymousHasNoUserID(t *testing.T) {
	sink, events := fakeInternalSink(t, http.StatusOK)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			InternalURL: sink.URL, InternalToken: "internal-sekret",
		}
		withWebTools(d)
	})
	c := newJarClient(t)
	resp, body := webDo(t, c, "POST", env.ts.URL+"/api/feedback", map[string]any{
		"rating": 1, "reason": "other",
	}, func(r *http.Request) {
		r.Header.Set("X-Forwarded-For", "198.51.100.9")
		r.Header.Set("Origin", env.ts.URL)
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("anonymous feedback = %d %s", resp.StatusCode, body)
	}
	got := events()
	if len(got) != 1 || got[0].body["user_id"] != float64(0) {
		t.Fatalf("anonymous feedback payload = %+v, want user_id 0", got)
	}
}

func TestWebFeedbackValidation(t *testing.T) {
	sink, events := fakeInternalSink(t, http.StatusOK)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			InternalURL: sink.URL, InternalToken: "internal-sekret",
		}
		withWebTools(d)
	})
	base := func(r *http.Request) { r.Header.Set("Origin", env.ts.URL) }
	cases := []struct {
		name string
		body any
		want int
	}{
		{"rating zero", map[string]any{"rating": 0}, http.StatusBadRequest},
		{"rating two", map[string]any{"rating": 2}, http.StatusBadRequest},
		{"unknown reason", map[string]any{"rating": 1, "reason": "meh"}, http.StatusBadRequest},
		{"bad conversation id", map[string]any{"rating": 1, "conversation_id": "not a conv!"}, http.StatusBadRequest},
		{"oversized body", map[string]any{"rating": 1, "note": strings.Repeat("x", 9<<10)}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		resp, _ := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/feedback", tc.body, base)
		if resp.StatusCode != tc.want {
			t.Fatalf("%s = %d, want %d", tc.name, resp.StatusCode, tc.want)
		}
	}
	// Cross-origin posts are rejected before any validation.
	resp, _ := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/feedback", map[string]any{"rating": 1}, func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example")
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin feedback = %d, want 403", resp.StatusCode)
	}
	if got := events(); len(got) != 0 {
		t.Fatalf("rejected feedback reached the sink %d times", len(got))
	}
}

func TestWebFeedbackDisabledWithoutToken(t *testing.T) {
	sink, events := fakeInternalSink(t, http.StatusOK)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, InternalURL: sink.URL}
		withWebTools(d)
	})
	resp, body := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/feedback", map[string]any{"rating": 1}, func(r *http.Request) {
		r.Header.Set("Origin", env.ts.URL)
	})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("feedback without token = %d %s, want 502", resp.StatusCode, body)
	}
	if got := events(); len(got) != 0 {
		t.Fatalf("feedback without token still reached the sink")
	}
}

func TestWebFeedbackInternalFailureNoRetry(t *testing.T) {
	sink, events := fakeInternalSink(t, http.StatusInternalServerError)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			InternalURL: sink.URL, InternalToken: "internal-sekret",
		}
		withWebTools(d)
	})
	resp, body := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/feedback", map[string]any{"rating": 1}, func(r *http.Request) {
		r.Header.Set("X-Forwarded-For", "203.0.113.11")
		r.Header.Set("Origin", env.ts.URL)
	})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("feedback with failing sink = %d %s, want 502", resp.StatusCode, body)
	}
	if got := events(); len(got) != 1 {
		t.Fatalf("sink saw %d attempts, want exactly 1 (no retry)", len(got))
	}
}

func TestWebFeedbackHourlyRateLimit(t *testing.T) {
	sink, events := fakeInternalSink(t, http.StatusOK)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			InternalURL: sink.URL, InternalToken: "internal-sekret",
		}
		withWebTools(d)
	})
	c := newJarClient(t)
	post := func() *http.Response {
		resp, _ := webDo(t, c, "POST", env.ts.URL+"/api/feedback", map[string]any{"rating": 1}, func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "203.0.113.21")
			r.Header.Set("Origin", env.ts.URL)
		})
		return resp
	}
	for i := 0; i < webFeedbackPerIPPerHour; i++ {
		if resp := post(); resp.StatusCode != http.StatusOK {
			t.Fatalf("feedback %d = %d, want 200", i+1, resp.StatusCode)
		}
	}
	resp := post()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("feedback past the hourly limit = %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatalf("429 carries no Retry-After")
	}
	if got := events(); len(got) != webFeedbackPerIPPerHour {
		t.Fatalf("sink saw %d events, want %d", len(got), webFeedbackPerIPPerHour)
	}
	// A different address has its own budget.
	resp2, _ := webDo(t, c, "POST", env.ts.URL+"/api/feedback", map[string]any{"rating": 1}, func(r *http.Request) {
		r.Header.Set("X-Forwarded-For", "203.0.113.22")
		r.Header.Set("Origin", env.ts.URL)
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("feedback from another address = %d, want 200", resp2.StatusCode)
	}
}

func TestWebAskForwardsQuestion(t *testing.T) {
	sink, events := fakeInternalSink(t, http.StatusOK)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			InternalURL: sink.URL, InternalToken: "internal-sekret",
		}
		// The question is longer than the harness's usual message cap; the
		// forward must truncate it to 200 runes, not reject the ask.
		d.MaxMessageChars = 4000
		withWebTools(d)
	})
	message := strings.Repeat("問", 250)
	resp, body := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/ask", map[string]any{"message": message}, func(r *http.Request) {
		r.Header.Set("X-Forwarded-For", "203.0.113.31")
		r.Header.Set("Origin", env.ts.URL)
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ask = %d %s", resp.StatusCode, body)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := events()
		if len(got) > 0 {
			ev := got[0]
			if ev.path != "/internal/question" || ev.token != "internal-sekret" {
				t.Fatalf("question event = %+v", ev)
			}
			if ev.xff != "" {
				t.Fatalf("question event carries X-Forwarded-For %q; the contract forbids user association", ev.xff)
			}
			if _, present := ev.body["user_id"]; present {
				t.Fatalf("question event carries user_id %v; the contract forbids user association", ev.body["user_id"])
			}
			q, _ := ev.body["question"].(string)
			if runeLen(q) != 200 || !strings.HasPrefix(message, q) {
				t.Fatalf("forwarded question has %d runes, want the first 200", runeLen(q))
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("question was never forwarded (2 events expected? got none)")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWebAskSkipsQuestionWithoutToken(t *testing.T) {
	sink, events := fakeInternalSink(t, http.StatusOK)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, InternalURL: sink.URL}
		withWebTools(d)
	})
	resp, body := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hello"}, func(r *http.Request) {
		r.Header.Set("Origin", env.ts.URL)
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ask = %d %s", resp.StatusCode, body)
	}
	// Forwarding is decided synchronously before the turn runs, so nothing
	// can arrive later either; assert on the captured set directly.
	if got := events(); len(got) != 0 {
		t.Fatalf("question forwarded without an internal token: %+v", got)
	}
}

func TestWebQuotaOverrideFromSessionCheck(t *testing.T) {
	check := memberCheckServer(t, `{"user_id":7,"chat_daily_quota":2}`)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, MemberPerDay: 5,
			Auth: WebUIAuthSettings{
				CheckURL:    check.URL,
				Cookies:     []string{"tos_sess"},
				UserIDField: "user_id",
				Cache:       time.Minute,
			},
		}
		d.WebTools = staticWebTools(&fakeWebTool{name: "echo"})
	})
	c := newJarClient(t)
	ask := func() (*http.Response, map[string]any) {
		resp, body := webDo(t, c, "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "s7"})
			r.Header.Set("Origin", env.ts.URL)
		})
		return resp, decodeWebBody(t, body)
	}
	resp, out := ask()
	if resp.StatusCode != http.StatusOK || out["requests_left_today"] != float64(1) {
		t.Fatalf("first ask = %d %v, want left 1 (chat_daily_quota 2 overrides member_per_day 5)", resp.StatusCode, out)
	}
	resp, out = ask()
	if resp.StatusCode != http.StatusOK || out["requests_left_today"] != float64(0) {
		t.Fatalf("second ask = %d %v, want left 0", resp.StatusCode, out)
	}
	resp, out = ask()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third ask = %d %v, want 429", resp.StatusCode, out)
	}
	if code, _ := out["code"].(string); code != "quota_exceeded" {
		t.Fatalf("third ask code = %v, want quota_exceeded", out)
	}
}

func TestWebQuotaOverrideUnlimited(t *testing.T) {
	check := memberCheckServer(t, `{"user_id":9,"chat_daily_quota":-1}`)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, MemberPerDay: 5,
			Auth: WebUIAuthSettings{
				CheckURL:    check.URL,
				Cookies:     []string{"tos_sess"},
				UserIDField: "user_id",
				Cache:       time.Minute,
			},
		}
		withWebTools(d)
	})
	resp, body := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "s9"})
		r.Header.Set("Origin", env.ts.URL)
	})
	out := decodeWebBody(t, body)
	if resp.StatusCode != http.StatusOK || out["requests_left_today"] != float64(-1) {
		t.Fatalf("unlimited ask = %d %v, want left -1", resp.StatusCode, out)
	}
}

// runeLen counts runes the way truncateWebRunes slices.
func runeLen(s string) int { return len([]rune(s)) }

// The gate's key cap must bound memory without becoming a lifetime lockout:
// stale slots from past windows are reclaimed before a new key is refused.
func TestHourGateReclaimsStaleWindows(t *testing.T) {
	g := newHourGate(3)
	hourA := time.Unix(3600*1000, 0)
	for i := 0; i < webFeedbackGateKeys; i++ {
		if ok, _ := g.allow(fmt.Sprintf("k%d", i), hourA); !ok {
			t.Fatalf("key %d refused while filling the gate", i)
		}
	}
	if ok, _ := g.allow("fresh", hourA); ok {
		t.Fatalf("gate must fail closed when the table is full within one window")
	}
	hourB := hourA.Add(time.Hour)
	if ok, retry := g.allow("fresh", hourB); !ok {
		t.Fatalf("new key refused after the window rolled over (retry=%d); stale slots must be reclaimed", retry)
	}
	// Counting still applies per key in the new window.
	g.allow("fresh", hourB)
	g.allow("fresh", hourB)
	if ok, retry := g.allow("fresh", hourB); ok || retry <= 0 {
		t.Fatalf("per-key hourly limit not enforced after the sweep (ok=%v retry=%d)", ok, retry)
	}
}

func TestWebQuotaOverrideAcceptsStringQuota(t *testing.T) {
	check := memberCheckServer(t, `{"user_id":11,"chat_daily_quota":"2"}`)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3, MemberPerDay: 5,
			Auth: WebUIAuthSettings{
				CheckURL:    check.URL,
				Cookies:     []string{"tos_sess"},
				UserIDField: "user_id",
				Cache:       time.Minute,
			},
		}
		withWebTools(d)
	})
	resp, body := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/ask", map[string]any{"message": "hi"}, func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "tos_sess", Value: "s11"})
		r.Header.Set("Origin", env.ts.URL)
	})
	out := decodeWebBody(t, body)
	if resp.StatusCode != http.StatusOK || out["requests_left_today"] != float64(1) {
		t.Fatalf("string quota ask = %d %v, want left 1 (chat_daily_quota \"2\" overrides member_per_day 5)", resp.StatusCode, out)
	}
}

// A redirect from the internal sink must not carry the machine token (or the
// feedback body) to another host: the forward fails like any non-2xx.
func TestWebFeedbackDoesNotFollowRedirects(t *testing.T) {
	var leaked atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(sink.Close)
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{
			Enabled: true, AllowAnonymous: true, AnonymousPerDay: 3,
			InternalURL: sink.URL, InternalToken: "internal-sekret",
		}
		withWebTools(d)
	})
	resp, body := webDo(t, newJarClient(t), "POST", env.ts.URL+"/api/feedback", map[string]any{"rating": 1}, func(r *http.Request) {
		r.Header.Set("X-Forwarded-For", "203.0.113.41")
		r.Header.Set("Origin", env.ts.URL)
	})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("feedback through a redirecting sink = %d %s, want 502", resp.StatusCode, body)
	}
	if n := leaked.Load(); n != 0 {
		t.Fatalf("redirect target received %d forwarded request(s); the token must never follow a Location", n)
	}
}

func TestWebUISettingsInternalForwarding(t *testing.T) {
	s := SettingsFrom(config.MCPServeConfig{})
	if s.WebUI.InternalURL != DefaultWebUIInternalURL || s.WebUI.InternalTokenEnv != DefaultWebUIInternalTokenEnv {
		t.Fatalf("internal defaults = %q/%q", s.WebUI.InternalURL, s.WebUI.InternalTokenEnv)
	}
	custom := SettingsFrom(config.MCPServeConfig{WebUI: config.MCPServeWebUI{
		InternalURL:      " http://127.0.0.1:9/ ",
		InternalTokenEnv: "OTHER_TOKEN",
	}})
	if custom.WebUI.InternalURL != "http://127.0.0.1:9/" || custom.WebUI.InternalTokenEnv != "OTHER_TOKEN" {
		t.Fatalf("configured internal settings = %q/%q", custom.WebUI.InternalURL, custom.WebUI.InternalTokenEnv)
	}
	bad := Settings{WebUI: WebUISettings{Enabled: true, AllowAnonymous: true, InternalURL: "ftp://x"}}
	if err := bad.ValidateWebUI(); err == nil {
		t.Fatalf("non-http internal_url must fail validation")
	}
}
