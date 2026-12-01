package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	received := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		body, _ := io.ReadAll(r.Body)
		received <- body
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	r := New(Config{OnToolAfter: HookConfig{Webhook: srv.URL}})
	if err := r.ToolAfter(context.Background(), Event{Tool: "probe", Result: "ok"}); err != nil {
		t.Fatalf("ToolAfter: %v", err)
	}
	select {
	case body := <-received:
		var ev Event
		if err := json.Unmarshal(body, &ev); err != nil {
			t.Fatalf("decode webhook body: %v", err)
		}
		if ev.Event != EventToolAfter || ev.Tool != "probe" || ev.Result != "ok" {
			t.Fatalf("webhook event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("webhook was not called")
	}
}

func TestWebhookFailureDoesNotVetoBefore(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	r := New(Config{OnToolBefore: HookConfig{Webhook: srv.URL}})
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
		{"plain http remote webhook", HookConfig{Webhook: "http://example.com/hook"}, "https"},
		{"unsupported webhook scheme", HookConfig{Webhook: "ftp://example.com/hook"}, "invalid"},
		{"negative timeout", HookConfig{Command: "x", TimeoutSeconds: -1}, "negative"},
		{"excessive timeout", HookConfig{Command: "x", TimeoutSeconds: 301}, "exceed"},
		{"loopback http", HookConfig{Webhook: "http://127.0.0.1:8080/hook"}, ""},
		{"https webhook", HookConfig{Webhook: "https://hooks.example.com/x"}, ""},
		{"command and webhook", HookConfig{Command: "check", Webhook: "https://hooks.example.com/x"}, ""},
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
	var r *Runner
	if err := r.ToolBefore(context.Background(), Event{Tool: "noop"}); err != nil {
		t.Fatalf("nil runner must be a no-op: %v", err)
	}
	if err := r.ToolAfter(context.Background(), Event{}); err != nil {
		t.Fatalf("nil runner must be a no-op: %v", err)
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
