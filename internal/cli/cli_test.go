package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go-agent/internal/store"
)

// runCLI executes a fresh command tree rooted at home.
func runCLI(t *testing.T, home, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := NewRootCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(append([]string{"--home", home}, args...))
	err = cmd.Execute()
	return out.String(), errBuf.String(), err
}

// mustRun executes the CLI and fails the test on error.
func mustRun(t *testing.T, home, stdin string, args ...string) string {
	t.Helper()
	out, errOut, err := runCLI(t, home, stdin, args...)
	if err != nil {
		t.Fatalf("go-agent %v failed: %v\nstdout:\n%s\nstderr:\n%s", args, err, out, errOut)
	}
	return out
}

// newEchoProviderServer is an OpenAI-compatible SSE endpoint that replies
// "echo[<model>]:<last user message>".
func newEchoProviderServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastUser := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				lastUser = m.Content
			}
		}
		reply := fmt.Sprintf("echo[%s]:%s", req.Model, lastUser)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		chunk := map[string]any{
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"role": "assistant", "content": reply},
				"finish_reason": nil,
			}},
		}
		data, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", data)
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// setupEchoLLM points the test home at the mock provider.
func setupEchoLLM(t *testing.T, home string) *httptest.Server {
	t.Helper()
	srv := newEchoProviderServer(t)
	t.Setenv("OPENAI_API_KEY", "test-key")
	mustRun(t, home, "", "config", "init")
	mustRun(t, home, "", "config", "set", "provider", "openai")
	mustRun(t, home, "", "config", "set", "model", "gpt-4o")
	mustRun(t, home, "", "config", "set", "base_url", srv.URL)
	return srv
}

func TestConfigInitAndGetSetShow(t *testing.T) {
	home := t.TempDir()
	out := mustRun(t, home, "", "config", "init")
	if !strings.Contains(out, "wrote") {
		t.Fatalf("config init output = %q", out)
	}
	for _, name := range []string{"config.yaml", "SOUL.md", ".env"} {
		path := filepath.Join(home, name)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("config init did not create %s: %v", name, err)
		}
	}
	soul, err := os.ReadFile(filepath.Join(home, "SOUL.md"))
	if err != nil || !strings.Contains(string(soul), "go-agent") {
		t.Fatalf("SOUL.md content unexpected: %q err=%v", soul, err)
	}

	// A second init must not overwrite existing files.
	cfgPath := filepath.Join(home, "config.yaml")
	custom := "# custom marker\nprovider: openai\n"
	if err := os.WriteFile(cfgPath, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	second := mustRun(t, home, "", "config", "init")
	if !strings.Contains(second, "kept") {
		t.Fatalf("second config init output = %q", second)
	}
	if data, _ := os.ReadFile(cfgPath); string(data) != custom {
		t.Fatalf("config init overwrote config.yaml without --force")
	}
	mustRun(t, home, "", "config", "init", "--force")
	if data, _ := os.ReadFile(cfgPath); !strings.Contains(string(data), "# go-agent configuration") {
		t.Fatalf("config init --force did not restore defaults")
	}

	// set / get
	mustRun(t, home, "", "config", "set", "model", "gpt-4o-mini")
	if got := strings.TrimSpace(mustRun(t, home, "", "config", "get", "model")); got != "gpt-4o-mini" {
		t.Fatalf("config get model = %q", got)
	}
	if got := strings.TrimSpace(mustRun(t, home, "", "config", "get", "provider")); got != "openai" {
		t.Fatalf("config get provider = %q", got)
	}

	// Invalid values are rejected and not saved.
	if _, _, err := runCLI(t, home, "", "config", "set", "compress_threshold", "2"); err == nil {
		t.Fatal("config set compress_threshold 2 succeeded, want error")
	}
	if _, _, err := runCLI(t, home, "", "config", "set", "unknown.field", "x"); err == nil {
		t.Fatal("config set unknown.field succeeded, want error")
	}

	// Secret-looking MCP env values are never echoed by config show.
	mustRun(t, home, "", "config", "set", "mcp_servers.test.env.API_TOKEN", "super-secret-value")
	show := mustRun(t, home, "", "config", "show")
	if strings.Contains(show, "super-secret-value") {
		t.Fatalf("config show leaked a secret:\n%s", show)
	}
	if !strings.Contains(show, "***") {
		t.Fatalf("config show did not redact the secret:\n%s", show)
	}
	if !strings.Contains(show, "gpt-4o-mini") {
		t.Fatalf("config show missing effective model:\n%s", show)
	}
}

func TestModelShowAndSet(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")

	show := mustRun(t, home, "", "model", "show")
	for _, want := range []string{"provider:", "model:", "base_url:", "context_window:", "summary_model:"} {
		if !strings.Contains(show, want) {
			t.Fatalf("model show missing %q:\n%s", want, show)
		}
	}

	mustRun(t, home, "", "model", "set", "anthropic:claude-sonnet-4-5")
	if got := strings.TrimSpace(mustRun(t, home, "", "config", "get", "provider")); got != "anthropic" {
		t.Fatalf("provider = %q", got)
	}
	if got := strings.TrimSpace(mustRun(t, home, "", "config", "get", "model")); got != "claude-sonnet-4-5" {
		t.Fatalf("model = %q", got)
	}
	show = mustRun(t, home, "", "model", "show")
	if !strings.Contains(show, "anthropic") || !strings.Contains(show, "claude-sonnet-4-5") {
		t.Fatalf("model show after set:\n%s", show)
	}

	// An unsupported provider must fail without changing config.yaml.
	if _, _, err := runCLI(t, home, "", "model", "set", "bogus:some-model"); err == nil {
		t.Fatal("model set bogus:some-model succeeded, want error")
	}
	if got := strings.TrimSpace(mustRun(t, home, "", "config", "get", "provider")); got != "anthropic" {
		t.Fatalf("provider changed after failed model set: %q", got)
	}
}

func TestSessionsListSearchDelete(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sess := &store.Session{Source: "cli", Title: "Needle session", Provider: "openai", Model: "gpt-4o"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(ctx, &store.Message{
		SessionID: sess.ID, Role: "user", Content: "the needle is hidden in this message",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	list := mustRun(t, home, "", "sessions", "list")
	if !strings.Contains(list, sess.ID) || !strings.Contains(list, "Needle session") {
		t.Fatalf("sessions list output:\n%s", list)
	}

	search := mustRun(t, home, "", "sessions", "search", "needle")
	if !strings.Contains(search, sess.ID) || !strings.Contains(strings.ToLower(search), "needle") {
		t.Fatalf("sessions search output:\n%s", search)
	}
	if noHit := mustRun(t, home, "", "sessions", "search", "zzzz-not-present"); !strings.Contains(noHit, "no matches") {
		t.Fatalf("sessions search miss output:\n%s", noHit)
	}

	mustRun(t, home, "", "sessions", "delete", sess.ID)
	if list := mustRun(t, home, "", "sessions", "list"); !strings.Contains(list, "no sessions found") {
		t.Fatalf("sessions list after delete:\n%s", list)
	}
	if _, _, err := runCLI(t, home, "", "sessions", "delete", "missing-id"); err == nil {
		t.Fatal("deleting a missing session succeeded, want error")
	}
}

func TestSkillsListAndView(t *testing.T) {
	home := t.TempDir()
	skillDir := filepath.Join(home, "skills", "demo")
	if err := os.MkdirAll(filepath.Join(skillDir, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillFile := `---
name: demo
description: A demo skill for tests
tags: [testing]
---
# Demo

Body text for the demo skill.
`
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "references", "notes.md"),
		[]byte("reference notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	list := mustRun(t, home, "", "skills", "list")
	if !strings.Contains(list, "demo") || !strings.Contains(list, "A demo skill") {
		t.Fatalf("skills list output:\n%s", list)
	}

	view := mustRun(t, home, "", "skills", "view", "demo")
	if !strings.Contains(view, "Body text for the demo skill.") ||
		!strings.Contains(view, "references/notes.md") {
		t.Fatalf("skills view output:\n%s", view)
	}

	support := mustRun(t, home, "", "skills", "view", "demo", "references/notes.md")
	if !strings.Contains(support, "reference notes") {
		t.Fatalf("skills view support file output:\n%s", support)
	}

	if _, _, err := runCLI(t, home, "", "skills", "view", "missing"); err == nil {
		t.Fatal("skills view missing succeeded, want error")
	}
}

// cronID extracts the id from the first line of `cron add` output.
func cronID(t *testing.T, out string) string {
	t.Helper()
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	fields := strings.Fields(line)
	if len(fields) != 4 || fields[0] != "created" || fields[1] != "cron" || fields[2] != "job" {
		t.Fatalf("unexpected cron add output: %q", out)
	}
	return fields[3]
}

func TestCronAddListPauseResumeRemove(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")

	out := mustRun(t, home, "", "cron", "add",
		"--name", "nightly", "--schedule", "@hourly", "--prompt", "check things")
	id := cronID(t, out)
	if !strings.Contains(out, "nightly") || !strings.Contains(out, "@hourly") {
		t.Fatalf("cron add output:\n%s", out)
	}

	list := mustRun(t, home, "", "cron", "list")
	if !strings.Contains(list, id) || !strings.Contains(list, "nightly") {
		t.Fatalf("cron list output:\n%s", list)
	}
	if line := findLine(list, id); !strings.Contains(line, "yes") {
		t.Fatalf("cron list should show the job enabled: %q", line)
	}

	mustRun(t, home, "", "cron", "pause", id)
	if list := mustRun(t, home, "", "cron", "list"); !strings.Contains(findLine(list, id), "no") {
		t.Fatalf("cron list after pause:\n%s", list)
	}

	mustRun(t, home, "", "cron", "resume", id)
	if list := mustRun(t, home, "", "cron", "list"); !strings.Contains(findLine(list, id), "yes") {
		t.Fatalf("cron list after resume:\n%s", list)
	}

	mustRun(t, home, "", "cron", "remove", id)
	if list := mustRun(t, home, "", "cron", "list"); !strings.Contains(list, "no cron jobs") {
		t.Fatalf("cron list after remove:\n%s", list)
	}

	// Validation errors.
	if _, _, err := runCLI(t, home, "", "cron", "add", "--name", "x", "--schedule", "@hourly"); err == nil {
		t.Fatal("cron add without --prompt succeeded, want error")
	}
	if _, _, err := runCLI(t, home, "", "cron", "add",
		"--name", "x", "--schedule", "@hourly", "--prompt", "p",
		"--deliver-platform", "telegram", "--deliver-target", "1"); err == nil {
		t.Fatal("cron add with an invalid platform succeeded, want error")
	}
	if _, _, err := runCLI(t, home, "", "cron", "add",
		"--name", "x", "--schedule", "not a schedule", "--prompt", "p"); err == nil {
		t.Fatal("cron add with a bad schedule succeeded, want error")
	}
}

// findLine returns the first output line containing needle.
func findLine(text, needle string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	return ""
}

func TestCronRunNowAndHistory(t *testing.T) {
	home := t.TempDir()
	setupEchoLLM(t, home)

	out := mustRun(t, home, "", "cron", "add",
		"--name", "echo", "--schedule", "@hourly", "--prompt", "say hello")
	id := cronID(t, out)

	run := mustRun(t, home, "", "cron", "run", id)
	if !strings.Contains(run, "status:  ok") {
		t.Fatalf("cron run output:\n%s", run)
	}
	if !strings.Contains(run, "echo[gpt-4o]:say hello") {
		t.Fatalf("cron run did not execute the prompt:\n%s", run)
	}

	history := mustRun(t, home, "", "cron", "history", id)
	if !strings.Contains(history, "ok") {
		t.Fatalf("cron history output:\n%s", history)
	}
	if !strings.Contains(history, "echo[gpt-4o]:say hello") {
		t.Fatalf("cron history missing output summary:\n%s", history)
	}
}

func TestGatewayStatus(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	mustRun(t, home, "", "config", "set", "gateway.whatsapp.enabled", "true")
	mustRun(t, home, "", "config", "set", "gateway.whatsapp.allowed_phones", "+15551234567")

	out := mustRun(t, home, "", "gateway", "status")
	for _, want := range []string{
		"WhatsApp: enabled",
		"allowlist phones: 1",
		"session db:",
		"missing",
		"Discord: disabled",
		"Cron jobs: 0 enabled / 0 total",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("gateway status missing %q:\n%s", want, out)
		}
	}
}

func TestGatewayStartRequiresAdapters(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	_, errOut, err := runCLI(t, home, "", "gateway", "start")
	if err == nil {
		t.Fatal("gateway start with no adapters succeeded, want error")
	}
	if !strings.Contains(err.Error(), "no messaging adapters") {
		t.Fatalf("gateway start error = %v stderr=%s", err, errOut)
	}
}

func TestSingleQueryAgainstMockProvider(t *testing.T) {
	home := t.TempDir()
	setupEchoLLM(t, home)

	out, errOut, err := runCLI(t, home, "", "-q", "hello world")
	if err != nil {
		t.Fatalf("-q failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	if !strings.Contains(out, "echo[gpt-4o]:hello world") {
		t.Fatalf("-q stdout:\n%s", out)
	}

	// --resume continues the session that -q just created.
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := st.ListSessions(context.Background(), 10, 0)
	if cerr := st.Close(); err == nil {
		err = cerr
	}
	if err != nil || len(sessions) == 0 {
		t.Fatalf("list sessions after -q: %v (count=%d)", err, len(sessions))
	}
	out, errOut, err = runCLI(t, home, "", "-q", "resumed turn", "--resume", sessions[0].ID)
	if err != nil {
		t.Fatalf("-q --resume failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	if !strings.Contains(out, "echo[gpt-4o]:resumed turn") {
		t.Fatalf("-q --resume stdout:\n%s", out)
	}

	// -q - reads the prompt from stdin.
	out, errOut, err = runCLI(t, home, "piped question", "-q", "-")
	if err != nil {
		t.Fatalf("-q - failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	if !strings.Contains(out, "echo[gpt-4o]:piped question") {
		t.Fatalf("-q - stdout:\n%s", out)
	}

	// --model overrides the configured model for this run only.
	out, errOut, err = runCLI(t, home, "", "-q", "model check", "--model", "override-model")
	if err != nil {
		t.Fatalf("-q --model failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	if !strings.Contains(out, "echo[override-model]:model check") {
		t.Fatalf("-q --model stdout:\n%s", out)
	}
	if got := strings.TrimSpace(mustRun(t, home, "", "config", "get", "model")); got != "gpt-4o" {
		t.Fatalf("--model leaked into config.yaml: model = %q", got)
	}

	// A non-empty -q prompt must never block on an open stdin pipe.
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()
	cmd := NewRootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(pr)
	cmd.SetArgs([]string{"--home", home, "-q", "no block check"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("-q with open stdin pipe failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "echo[gpt-4o]:no block check") {
		t.Fatalf("-q open pipe stdout:\n%s", stdout.String())
	}

	// A provider error surfaces as a non-zero exit.
	t.Setenv("OPENAI_API_KEY", "")
	mustRun(t, home, "", "config", "set", "base_url", "http://127.0.0.1:1")
	if _, _, err := runCLI(t, home, "", "-q", "fail"); err == nil {
		t.Fatal("-q against an unreachable endpoint succeeded, want error")
	}
}
