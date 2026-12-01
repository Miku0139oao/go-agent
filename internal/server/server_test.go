package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// newTestDashboard seeds a store and home directory, returning the server.
func newTestDashboard(t *testing.T, opts Options) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	sess := &store.Session{ID: "sess-1", Source: "cli", Title: "Hello world", Provider: "openai", Model: "gpt-4o"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("create session: %v", err)
	}
	for _, msg := range []*store.Message{
		{SessionID: "sess-1", Seq: 1, Role: "user", Content: "hi there <script>alert(1)</script>"},
		{SessionID: "sess-1", Seq: 2, Role: "assistant", Content: "hello from the agent"},
	} {
		if err := st.AppendMessage(ctx, msg); err != nil {
			t.Fatalf("append message: %v", err)
		}
	}

	job := &store.CronJob{Name: "daily digest", ScheduleType: "interval", ScheduleExpr: "1h", Prompt: "summarize", Enabled: true}
	if err := st.CreateCronJob(ctx, job); err != nil {
		t.Fatalf("create cron job: %v", err)
	}
	if err := st.RecordCronRun(ctx, &store.CronRun{
		JobID: job.ID, StartedAt: time.Now(), Status: "ok", OutputSummary: "done",
	}); err != nil {
		t.Fatalf("record cron run: %v", err)
	}
	if err := st.RecordUsage(ctx, store.UsageEntry{
		Source: "cli", Provider: "openai", Model: "gpt-4o",
		InputTokens: 1000, OutputTokens: 200, CacheReadTokens: 500, EstimatedUSD: 0.0123,
	}); err != nil {
		t.Fatalf("record usage: %v", err)
	}

	memDir := filepath.Join(dir, "memories")
	if err := os.MkdirAll(memDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte("# Memory\nremember the milk\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	opts.Store = st
	opts.Home = dir
	if strings.TrimSpace(opts.Listen) == "" {
		opts.Listen = "127.0.0.1:0"
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, dir
}

// get performs one GET against the handler.
func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestDashboardPages(t *testing.T) {
	srv, _ := newTestDashboard(t, Options{})
	h := srv.Handler()
	cases := []struct{ path, want string }{
		{"/", "Overview"},
		{"/", "Hello world"},
		{"/sessions", "Hello world"},
		{"/sessions/view?id=sess-1", "hello from the agent"},
		{"/cron", "daily digest"},
		{"/cron", "done"},
		{"/usage", "1,000"},
		{"/memory", "MEMORY.md"},
		{"/memory?f=MEMORY.md", "remember the milk"},
	}
	for _, tc := range cases {
		rec := get(t, h, tc.path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, body:\n%s", tc.path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("GET %s does not contain %q, body:\n%s", tc.path, tc.want, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Security-Policy"); got == "" {
			t.Fatalf("GET %s has no CSP header", tc.path)
		}
	}
}

func TestDashboardEscapesContent(t *testing.T) {
	srv, _ := newTestDashboard(t, Options{})
	body := get(t, srv.Handler(), "/sessions/view?id=sess-1").Body.String()
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatal("message content was rendered unescaped")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Fatal("expected the escaped script text in the session view")
	}
}

func TestDashboardMissingSession(t *testing.T) {
	srv, _ := newTestDashboard(t, Options{})
	if rec := get(t, srv.Handler(), "/sessions/view?id=nope"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing session = %d, want 404", rec.Code)
	}
	if rec := get(t, srv.Handler(), "/sessions/view"); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing id = %d, want 400", rec.Code)
	}
}

func TestDashboardMemoryRejectsTraversal(t *testing.T) {
	srv, dir := newTestDashboard(t, Options{})
	if err := os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("top secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../secret.txt", "..%2Fsecret.txt", "sub/../MEMORY.md", ".hidden"} {
		rec := get(t, srv.Handler(), "/memory?f="+name)
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Fatalf("memory?f=%s = %d, want 400 or 404", name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "top secret") {
			t.Fatalf("memory?f=%s leaked a file outside memories/", name)
		}
	}
}

func TestDashboardBearerToken(t *testing.T) {
	srv, _ := newTestDashboard(t, Options{Token: "s3cret-token"})
	h := srv.Handler()

	if rec := get(t, h, "/"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d, want 401", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer s3cret-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("correct token = %d, want 200", rec.Code)
	}
}

func TestNonLoopbackRequiresToken(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := New(Options{Store: st, Home: dir, Listen: "0.0.0.0:8069"}); err == nil {
		t.Fatal("New accepted a non-loopback listen address without a token")
	}
	if _, err := New(Options{Store: st, Home: dir, Listen: "0.0.0.0:8069", Token: "t"}); err != nil {
		t.Fatalf("New with token: %v", err)
	}

	srv, err := New(Options{Store: st, Home: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.ListenAndServe(context.Background(), "0.0.0.0:0"); err == nil ||
		!strings.Contains(err.Error(), "bearer token") {
		t.Fatalf("ListenAndServe on 0.0.0.0 without token = %v, want a bearer-token error", err)
	}
	if err := srv.ListenAndServe(context.Background(), ""); err == nil {
		t.Fatal("ListenAndServe accepted an empty address")
	}
}
