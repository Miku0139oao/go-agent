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

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/llm"
)

// TestWebUIProConcurrency: Pro 會員（site session plan="pro"）可用 limits.pro_concurrency
// 同時跑多個回合；免費會員仍受 per_guest_concurrency（1）限制。
func TestWebUIProConcurrency(t *testing.T) {
	check := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Header.Get("Cookie"), "tos_sess=pro") {
			_, _ = io.WriteString(w, `{"user_id":42,"username":"pro","plan":"pro","mcp_token":"tok-pro"}`)
			return
		}
		_, _ = io.WriteString(w, `{"user_id":44,"username":"free","plan":"free","mcp_token":"tok-free"}`)
	}))
	t.Cleanup(check.Close)

	env := newTestEnv(t, func(d *Deps) {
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
	})

	started := make(chan string, 16)
	release := make(chan struct{})
	env.turn.fn = func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		started <- req.Message
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &agent.TurnResult{FinalText: "ok:" + req.Message, Usage: llm.Usage{InputTokens: 1, OutputTokens: 1}}, nil
	}

	type result struct {
		status int
		code   string
	}
	ask := func(cookie, msg string) chan result {
		ch := make(chan result, 1)
		go func() {
			body, _ := json.Marshal(map[string]any{"message": msg})
			req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/ask", strings.NewReader(string(body)))
			if err != nil {
				ch <- result{status: -1, code: err.Error()}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(&http.Cookie{Name: "tos_sess", Value: cookie})
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				ch <- result{status: -1, code: err.Error()}
				return
			}
			data, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var m map[string]any
			_ = json.Unmarshal(data, &m)
			code, _ := m["code"].(string)
			ch <- result{status: resp.StatusCode, code: code}
		}()
		return ch
	}
	waitStarted := func(want string) {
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

	// Pro：同時 3 個回合進行中。
	p1 := ask("pro1", "p1")
	waitStarted("p1")
	p2 := ask("pro1", "p2")
	waitStarted("p2")
	p3 := ask("pro1", "p3")
	waitStarted("p3")
	// 第 4 個超過 Pro 上限 → busy。
	if r := <-ask("pro1", "p4"); r.status != http.StatusServiceUnavailable || r.code != "busy" {
		t.Fatalf("pro 第 4 個回合 = %+v，want 503 busy", r)
	}

	// 免費會員：同時第 2 個回合 → busy。
	f1 := ask("free1", "f1")
	waitStarted("f1")
	if r := <-ask("free1", "f2"); r.status != http.StatusServiceUnavailable || r.code != "busy" {
		t.Fatalf("free 第 2 個回合 = %+v，want 503 busy", r)
	}

	close(release)
	for name, ch := range map[string]chan result{"p1": p1, "p2": p2, "p3": p3, "f1": f1} {
		if r := <-ch; r.status != http.StatusOK {
			t.Fatalf("%s = %+v，want 200", name, r)
		}
	}
}
