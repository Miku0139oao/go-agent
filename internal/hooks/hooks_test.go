package hooks

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as the hook command. GO_AGENT_HOOK_HELPER selects
// the helper branch in TestMain; the event is saved to GO_AGENT_HOOK_OUT and
// the remaining GO_AGENT_HOOK_* variables script its behavior.
func TestMain(m *testing.M) {
	if os.Getenv("GO_AGENT_HOOK_HELPER") == "1" {
		helperMain()
		return
	}
	os.Exit(m.Run())
}

func helperMain() {
	data, _ := io.ReadAll(os.Stdin)
	if out := os.Getenv("GO_AGENT_HOOK_OUT"); out != "" {
		_ = os.WriteFile(out, data, 0o600)
	}
	if msg := os.Getenv("GO_AGENT_HOOK_STDERR"); msg != "" {
		fmt.Fprintln(os.Stderr, msg)
	}
	if d := os.Getenv("GO_AGENT_HOOK_SLEEP"); d != "" {
		if dur, err := time.ParseDuration(d); err == nil {
			time.Sleep(dur)
		}
	}
	if code := os.Getenv("GO_AGENT_HOOK_EXIT"); code != "" {
		if n, err := strconv.Atoi(code); err == nil {
			os.Exit(n)
		}
	}
	os.Exit(0)
}

// helperHook points a hook at the test binary's helper branch.
func helperHook(t *testing.T) HookConfig {
	t.Helper()
	t.Setenv("GO_AGENT_HOOK_HELPER", "1")
	return HookConfig{Command: os.Args[0]}
}

func TestToolBeforeCommandReceivesEventAndBlocks(t *testing.T) {
	out := filepath.Join(t.TempDir(), "event.json")
	hook := helperHook(t)
	t.Setenv("GO_AGENT_HOOK_OUT", out)
	t.Setenv("GO_AGENT_HOOK_EXIT", "1")
	t.Setenv("GO_AGENT_HOOK_STDERR", "policy: denied")
	r := New(Config{OnToolBefore: hook})
	if r == nil {
		t.Fatal("runner is nil for a configured hook")
	}
	err := r.ToolBefore(context.Background(), Event{
		Tool:      "shell",
		Arguments: json.RawMessage(`{"cmd":"ls"}`),
	})
	if err == nil || !strings.Contains(err.Error(), "policy: denied") {
		t.Fatalf("ToolBefore error = %v, want the veto reason", err)
	}

	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	var ev Event
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if ev.Event != EventToolBefore || ev.Tool != "shell" || string(ev.Arguments) != `{"cmd":"ls"}` {
		t.Fatalf("event = %+v, want the on_tool_before document", ev)
	}
	if ev.Time.IsZero() {
		t.Fatal("event time was not set")
	}
}

func TestToolBeforeRedactsEventPayload(t *testing.T) {
	out := filepath.Join(t.TempDir(), "event.json")
	hook := helperHook(t)
	t.Setenv("GO_AGENT_HOOK_OUT", out)
	r := New(Config{OnToolBefore: hook})
	token := "ghp_" + strings.Repeat("a", 36)
	if err := r.ToolBefore(context.Background(), Event{
		Tool:      "shell",
		Arguments: json.RawMessage(`{"cmd":"echo ` + token + `"}`),
	}); err != nil {
		t.Fatalf("ToolBefore: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	if strings.Contains(string(data), token) {
		t.Fatalf("event leaked the token: %s", data)
	}
	if !strings.Contains(string(data), "REDACTED") {
		t.Fatalf("event was not redacted: %s", data)
	}
}

func TestToolBeforeAllowsZeroExit(t *testing.T) {
	out := filepath.Join(t.TempDir(), "event.json")
	hook := helperHook(t)
	t.Setenv("GO_AGENT_HOOK_OUT", out)
	r := New(Config{OnToolBefore: hook})
	if err := r.ToolBefore(context.Background(), Event{Tool: "noop"}); err != nil {
		t.Fatalf("ToolBefore: %v", err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("hook command did not receive the event: %v", err)
	}
}

func TestToolBeforeTimeoutFailsClosed(t *testing.T) {
	hook := helperHook(t)
	hook.TimeoutSeconds = 1
	t.Setenv("GO_AGENT_HOOK_SLEEP", "10s")
	r := New(Config{OnToolBefore: hook})
	start := time.Now()
	err := r.ToolBefore(context.Background(), Event{Tool: "noop"})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("ToolBefore error = %v, want a timeout veto", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("hook ran for %s, timeout was not enforced", elapsed)
	}
}

func TestToolBeforeMissingCommandFailsClosed(t *testing.T) {
	r := New(Config{OnToolBefore: HookConfig{Command: "go-agent-hook-does-not-exist-xyz"}})
	if err := r.ToolBefore(context.Background(), Event{Tool: "noop"}); err == nil {
		t.Fatal("a command that cannot start must veto the tool call")
	}
}

func TestToolAfterWebhookPostsEvent(t *testing.T) {
	const secret = "hook-test-secret-value-1"
	t.Setenv("GO_AGENT_TEST_HOOK_SECRET", secret)
	type captured struct {
		body      []byte
		signature string
		timestamp string
	}
	received := make(chan captured, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		body, _ := io.ReadAll(r.Body)
		received <- captured{
			body:      body,
			signature: r.Header.Get("X-Webhook-Signature"),
			timestamp: r.Header.Get("X-Webhook-Timestamp"),
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	r := New(Config{OnToolAfter: HookConfig{Webhook: srv.URL, SecretEnv: "GO_AGENT_TEST_HOOK_SECRET"}})
	if err := r.ToolAfter(context.Background(), Event{Tool: "probe", Result: "ok"}); err != nil {
		t.Fatalf("ToolAfter: %v", err)
	}
	select {
	case got := <-received:
		var ev Event
		if err := json.Unmarshal(got.body, &ev); err != nil {
			t.Fatalf("decode webhook body: %v", err)
		}
		if ev.Event != EventToolAfter || ev.Tool != "probe" || ev.Result != "ok" {
			t.Fatalf("webhook event = %+v", ev)
		}
		// The signature must match the inbound-verifier wire convention:
		// sha256=hex(HMAC-SHA256(secret, timestamp + "." + body)).
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(got.timestamp + "." + string(got.body)))
		want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if got.signature != want {
			t.Fatalf("X-Webhook-Signature = %q, want %q", got.signature, want)
		}
		ts, err := strconv.ParseInt(got.timestamp, 10, 64)
		if err != nil {
			t.Fatalf("X-Webhook-Timestamp = %q: %v", got.timestamp, err)
		}
		if delta := time.Since(time.Unix(ts, 0)); delta < -5*time.Second || delta > 5*time.Second {
			t.Fatalf("timestamp is %v away from now", delta)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("webhook was not called")
	}
}

// TestWebhookWithoutSecretFailsClosed pins M1: a webhook hook without a usable
// secret_env never sends anything, even when constructed programmatically.
func TestWebhookWithoutSecretFailsClosed(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	r := New(Config{OnToolAfter: HookConfig{Webhook: srv.URL}})
	err := r.ToolAfter(context.Background(), Event{Tool: "probe"})
	if err == nil || !strings.Contains(err.Error(), "secret_env") {
		t.Fatalf("ToolAfter error = %v, want a secret_env refusal", err)
	}
	t.Setenv("GO_AGENT_TEST_EMPTY_SECRET", "")
	r = New(Config{OnToolAfter: HookConfig{Webhook: srv.URL, SecretEnv: "GO_AGENT_TEST_EMPTY_SECRET"}})
	err = r.ToolAfter(context.Background(), Event{Tool: "probe"})
	if err == nil || !strings.Contains(err.Error(), "secret_env") {
		t.Fatalf("empty secret error = %v, want a refusal", err)
	}
	if calls != 0 {
		t.Fatalf("server received %d unsigned request(s)", calls)
	}
}

func TestWebhookFailureDoesNotVetoBefore(t *testing.T) {
	t.Setenv("GO_AGENT_TEST_HOOK_SECRET", "hook-test-secret-value-2")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	r := New(Config{OnToolBefore: HookConfig{Webhook: srv.URL, SecretEnv: "GO_AGENT_TEST_HOOK_SECRET"}})
	if err := r.ToolBefore(context.Background(), Event{Tool: "probe"}); err != nil {
		t.Fatalf("a failing webhook must not veto the tool call: %v", err)
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name string
		hook HookConfig
		want string
	}{
		{"args without command", HookConfig{Args: []string{"x"}}, "requires"},
		{"plain http remote webhook", HookConfig{Webhook: "http://example.com/hook", SecretEnv: "X"}, "https"},
		{"unsupported webhook scheme", HookConfig{Webhook: "ftp://example.com/hook", SecretEnv: "X"}, "invalid"},
		{"webhook without secret env", HookConfig{Webhook: "https://hooks.example.com/x"}, "secret_env"},
		{"secret env without webhook", HookConfig{Command: "x", SecretEnv: "HOOK_SECRET"}, "webhook"},
		{"negative timeout", HookConfig{Command: "x", TimeoutSeconds: -1}, "negative"},
		{"excessive timeout", HookConfig{Command: "x", TimeoutSeconds: 301}, "exceed"},
		{"loopback http", HookConfig{Webhook: "http://127.0.0.1:8080/hook", SecretEnv: "X"}, ""},
		{"https webhook", HookConfig{Webhook: "https://hooks.example.com/x", SecretEnv: "X"}, ""},
		{"command and webhook", HookConfig{Command: "check", Webhook: "https://hooks.example.com/x", SecretEnv: "X"}, ""},
	}
	for _, tc := range cases {
		err := tc.hook.Validate("on_tool_before")
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected error: %v", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want one containing %q", tc.name, err, tc.want)
		}
	}
}

func TestNewReturnsNilWithoutHooks(t *testing.T) {
	if New(Config{}) != nil {
		t.Fatal("New(Config{}) should return nil")
	}
	if New(Config{OnSessionCompress: HookConfig{Command: "x"}}) == nil {
		t.Fatal("New must count on_session_compress as a configured hook")
	}
	var r *Runner
	if err := r.ToolBefore(context.Background(), Event{Tool: "noop"}); err != nil {
		t.Fatalf("nil runner must be a no-op: %v", err)
	}
	if err := r.ToolAfter(context.Background(), Event{}); err != nil {
		t.Fatalf("nil runner must be a no-op: %v", err)
	}
	if err := r.SessionCompress(context.Background(), Event{}); err != nil {
		t.Fatalf("nil runner SessionCompress: %v", err)
	}
	r.SessionCompressAsync(context.Background(), Event{}) // must not panic
}

func TestSessionCompressEventDocument(t *testing.T) {
	out := filepath.Join(t.TempDir(), "compress.json")
	hook := helperHook(t)
	t.Setenv("GO_AGENT_HOOK_OUT", out)
	r := New(Config{OnSessionCompress: hook})
	if r == nil {
		t.Fatal("runner is nil for on_session_compress")
	}
	if err := r.SessionCompress(context.Background(), Event{
		SessionID:       "sess-1",
		Provider:        "anthropic",
		Model:           "claude-sonnet-4-5",
		CompressedCount: 4,
		KeptCount:       3,
		BeforeTokens:    900,
		AfterTokens:     120,
	}); err != nil {
		t.Fatalf("SessionCompress: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	var ev Event
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if ev.Event != EventSessionCompress || ev.SessionID != "sess-1" ||
		ev.Provider != "anthropic" || ev.Model != "claude-sonnet-4-5" ||
		ev.CompressedCount != 4 || ev.KeptCount != 3 ||
		ev.BeforeTokens != 900 || ev.AfterTokens != 120 {
		t.Fatalf("event = %+v", ev)
	}
}

// chanWriter forwards log lines to a channel so the test can wait for an
// asynchronous goroutine's output without racing a bytes.Buffer.
type chanWriter struct{ ch chan string }

func (w chanWriter) Write(p []byte) (int, error) {
	w.ch <- string(p)
	return len(p), nil
}

func TestSessionCompressAsyncIsNonBlocking(t *testing.T) {
	out := filepath.Join(t.TempDir(), "compress.json")
	hook := helperHook(t)
	hook.TimeoutSeconds = 5
	t.Setenv("GO_AGENT_HOOK_OUT", out)
	t.Setenv("GO_AGENT_HOOK_SLEEP", "500ms")
	r := New(Config{OnSessionCompress: hook})

	start := time.Now()
	r.SessionCompressAsync(context.Background(), Event{SessionID: "s1"})
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("SessionCompressAsync blocked for %v", elapsed)
	}
	// The detached hook still runs and receives the event.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(out); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("async hook never wrote its event")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSessionCompressAsyncLogsFailures(t *testing.T) {
	hook := helperHook(t)
	t.Setenv("GO_AGENT_HOOK_EXIT", "1")
	r := New(Config{OnSessionCompress: hook})
	logs := make(chan string, 16)
	r.Logger = log.New(chanWriter{ch: logs}, "", 0)

	r.SessionCompressAsync(context.Background(), Event{SessionID: "s1"})
	select {
	case line := <-logs:
		if !strings.Contains(line, "on_session_compress") {
			t.Fatalf("log line = %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("async hook failure was not logged")
	}
}

func TestTruncate(t *testing.T) {
	long := strings.Repeat("x", maxEventFieldBytes+100)
	got := Truncate(long)
	if len(got) >= len(long) || !strings.HasSuffix(got, "(truncated)") {
		t.Fatalf("Truncate did not cap the payload (len %d)", len(got))
	}
	if short := Truncate("ok"); short != "ok" {
		t.Fatalf("Truncate changed a short string: %q", short)
	}
}

// A hook that forks a child inheriting stdio must still hit its timeout as a
// hard bound (process-group kill + WaitDelay), not hang until the child exits.
func TestHookCommandTimeoutIsHardBound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process-group kill is POSIX-only")
	}
	hook := HookConfig{Command: "sh", Args: []string{"-c", "sleep 30 & sleep 30"}, TimeoutSeconds: 1}
	r := New(Config{OnToolBefore: hook})
	start := time.Now()
	err := r.ToolBefore(context.Background(), Event{Tool: "noop"})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("ToolBefore error = %v, want a timeout veto", err)
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("hook ran for %s, the timeout was not a hard bound", elapsed)
	}
}
