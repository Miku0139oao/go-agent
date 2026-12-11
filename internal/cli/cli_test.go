package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/acp"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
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

// runCLIEnvHome executes a command with GO_AGENT_HOME set instead of --home, so
// the --profile overlay applies (an explicit --home intentionally wins over
// --profile).
func runCLIEnvHome(t *testing.T, home, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv("GO_AGENT_HOME", home)
	cmd := NewRootCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err = cmd.Execute()
	return out.String(), errBuf.String(), err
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

// newCapturingProviderServer replies with a canned SSE response and publishes
// each decoded request body on the returned channel.
func newCapturingProviderServer(t *testing.T) (*httptest.Server, <-chan map[string]any) {
	t.Helper()
	bodies := make(chan map[string]any, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case bodies <- body:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		chunk := map[string]any{
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"role": "assistant", "content": "canned response"},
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
	return srv, bodies
}

// setupCapturingLLM configures the test home against a request-capturing mock.
func setupCapturingLLM(t *testing.T, home string) <-chan map[string]any {
	t.Helper()
	srv, bodies := newCapturingProviderServer(t)
	t.Setenv("OPENAI_API_KEY", "test-key")
	mustRun(t, home, "", "config", "init")
	mustRun(t, home, "", "config", "set", "provider", "openai")
	mustRun(t, home, "", "config", "set", "model", "gpt-4o")
	mustRun(t, home, "", "config", "set", "base_url", srv.URL)
	return bodies
}

// nextBody waits for one captured request body.
func nextBody(t *testing.T, bodies <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case body := <-bodies:
		return body
	case <-time.After(10 * time.Second):
		t.Fatal("no provider request was recorded")
		return nil
	}
}

// userImageURL extracts the image_url value from the last user message's
// multimodal content, or "" when none is present.
func userImageURL(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, _ := msgs[i].(map[string]any)
		if msg == nil || msg["role"] != "user" {
			continue
		}
		parts, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for _, part := range parts {
			pm, _ := part.(map[string]any)
			if pm == nil || pm["type"] != "image_url" {
				continue
			}
			if img, ok := pm["image_url"].(map[string]any); ok {
				if url, ok := img["url"].(string); ok {
					return url
				}
			}
		}
	}
	return ""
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

	// Script-only jobs need no prompt and store no LLM cost.
	scriptOut := mustRun(t, home, "", "cron", "add",
		"--name", "disk", "--schedule", "@hourly", "--script", "echo ok",
		"--pre-check", "test -f /tmp/flag")
	if !strings.Contains(scriptOut, "disk") || !strings.Contains(scriptOut, "echo ok") {
		t.Fatalf("script-only cron add output:\n%s", scriptOut)
	}
	scriptID := cronID(t, scriptOut)
	if line := findLine(list, id); !strings.Contains(line, "yes") {
		t.Fatalf("cron list should show the job enabled: %q", line)
	}

	// no_agent jobs run the prompt as a shell command with no LLM, and accept
	// an IANA timezone for the schedule.
	noAgentOut := mustRun(t, home, "", "cron", "add",
		"--name", "uptime", "--schedule", "@hourly", "--no-agent",
		"--prompt", "uptime", "--timezone", "Asia/Taipei")
	if !strings.Contains(noAgentOut, "no-agent (uptime)") || !strings.Contains(noAgentOut, "timezone: Asia/Taipei") {
		t.Fatalf("no-agent cron add output:\n%s", noAgentOut)
	}
	noAgentID := cronID(t, noAgentOut)
	noAgentList := mustRun(t, home, "", "cron", "list")
	if line := findLine(noAgentList, noAgentID); !strings.Contains(line, "Asia/Taipei") {
		t.Fatalf("cron list should show the job timezone: %q", line)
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
	mustRun(t, home, "", "cron", "remove", scriptID)
	mustRun(t, home, "", "cron", "remove", noAgentID)
	if list := mustRun(t, home, "", "cron", "list"); !strings.Contains(list, "no cron jobs") {
		t.Fatalf("cron list after remove:\n%s", list)
	}

	// Validation errors.
	if _, _, err := runCLI(t, home, "", "cron", "add", "--name", "x", "--schedule", "@hourly"); err == nil {
		t.Fatal("cron add without --prompt succeeded, want error")
	}
	if _, _, err := runCLI(t, home, "", "cron", "add",
		"--name", "x", "--schedule", "@hourly", "--prompt", "p", "--script", "echo x"); err == nil {
		t.Fatal("cron add with both --prompt and --script succeeded, want error")
	}
	if _, _, err := runCLI(t, home, "", "cron", "add",
		"--name", "x", "--schedule", "@hourly", "--no-agent", "--prompt", "p", "--script", "echo x"); err == nil {
		t.Fatal("cron add with both --no-agent and --script succeeded, want error")
	}
	if _, _, err := runCLI(t, home, "", "cron", "add",
		"--name", "x", "--schedule", "@hourly", "--prompt", "p", "--timezone", "Not/AZone"); err == nil {
		t.Fatal("cron add with an invalid timezone succeeded, want error")
	}
	if _, _, err := runCLI(t, home, "", "cron", "add",
		"--name", "x", "--schedule", "@hourly", "--prompt", "p", "--pre-check-trigger", "on_tuesday"); err == nil {
		t.Fatal("cron add with an invalid pre-check trigger succeeded, want error")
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

// ---------------------------------------------------------------------------
// profiles, effort, images, ACP
// ---------------------------------------------------------------------------

func TestProfileFlagKeepsStateSeparate(t *testing.T) {
	home := t.TempDir()
	setupEchoLLM(t, home)
	mustRun(t, home, "", "profile", "create", "guest")

	out, errOut, err := runCLIEnvHome(t, home, "", "--profile", "guest", "-q", "hello guest")
	if err != nil {
		t.Fatalf("--profile guest -q failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	if !strings.Contains(out, "echo[gpt-4o]:hello guest") {
		t.Fatalf("--profile guest stdout:\n%s", out)
	}

	// The run must land in the guest profile, never the base state.db.
	baseDB := filepath.Join(home, "state.db")
	if _, statErr := os.Stat(baseDB); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("base state.db created by a --profile run (stat err = %v)", statErr)
	}
	guestDB := filepath.Join(home, "profiles", "guest", "state.db")
	st, err := store.Open(guestDB)
	if err != nil {
		t.Fatalf("open guest store: %v", err)
	}
	defer func() { _ = st.Close() }()
	sessions, err := st.ListSessions(context.Background(), 10, 0)
	if err != nil {
		t.Fatalf("list guest sessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("guest sessions = %d, want 1", len(sessions))
	}

	// The profile command itself still resolves the base home: a second create
	// must not nest under profiles/guest.
	mustRun(t, home, "", "--profile", "guest", "profile", "create", "work")
	if _, err := os.Stat(filepath.Join(home, "profiles", "work")); err != nil {
		t.Fatalf("profile create nested under the active profile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "profiles", "guest", "profiles")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("profiles/guest/profiles exists: %v", err)
	}
}

func TestEffortFlagReachesProvider(t *testing.T) {
	home := t.TempDir()
	bodies := setupCapturingLLM(t, home)

	out, errOut, err := runCLI(t, home, "", "-q", "effort probe", "--effort", "high")
	if err != nil {
		t.Fatalf("--effort high failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	body := nextBody(t, bodies)
	if got, _ := body["reasoning_effort"].(string); got != "high" {
		t.Fatalf("reasoning_effort = %q, want high (body: %v)", got, body)
	}

	// An invalid level is rejected before any request is made.
	if _, _, err := runCLI(t, home, "", "-q", "x", "--effort", "insane"); err == nil {
		t.Fatal("--effort insane succeeded, want error")
	}
}

func TestImageFlagSendsMultimodalContent(t *testing.T) {
	home := t.TempDir()
	bodies := setupCapturingLLM(t, home)

	imgPath := filepath.Join(t.TempDir(), "pixel.png")
	content := append([]byte("\x89PNG\r\n\x1a\n"), []byte("test-image-payload")...)
	if err := os.WriteFile(imgPath, content, 0o644); err != nil {
		t.Fatalf("write image: %v", err)
	}

	out, errOut, err := runCLI(t, home, "", "-q", "what is this", "--image", imgPath)
	if err != nil {
		t.Fatalf("--image failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	body := nextBody(t, bodies)
	url := userImageURL(body)
	if !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Fatalf("image_url = %q, want a PNG data URI (body: %v)", url, body)
	}

	// Unsupported files are rejected.
	txtPath := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(txtPath, []byte("plain text"), 0o644); err != nil {
		t.Fatalf("write txt: %v", err)
	}
	if _, _, err := runCLI(t, home, "", "-q", "x", "--image", txtPath); err == nil {
		t.Fatal("--image with a text file succeeded, want error")
	}

	// Images require a single-query prompt.
	if _, _, err := runCLI(t, home, "", "--image", imgPath); err == nil {
		t.Fatal("--image without -q succeeded, want error")
	}
}

func TestACPCommandEndToEnd(t *testing.T) {
	home := t.TempDir()
	setupEchoLLM(t, home)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = outR.Close() })

	cmd := NewRootCmd()
	cmd.SetIn(inR)
	cmd.SetOut(outW)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--home", home, "acp"})

	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()

	enc := json.NewEncoder(inW)
	dec := json.NewDecoder(outR)
	send := func(v any) {
		t.Helper()
		if err := enc.Encode(v); err != nil {
			t.Fatalf("encode: %v", err)
		}
	}

	// Decode frames on a helper goroutine so a stuck server fails the test
	// instead of hanging it.
	type readResult struct {
		msg acp.RPCMessage
		err error
	}
	frames := make(chan readResult, 64)
	stopRead := make(chan struct{})
	t.Cleanup(func() { close(stopRead) })
	go func() {
		for {
			var msg acp.RPCMessage
			err := dec.Decode(&msg)
			select {
			case frames <- readResult{msg: msg, err: err}:
			case <-stopRead:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	read := func() acp.RPCMessage {
		t.Helper()
		select {
		case res := <-frames:
			if res.err != nil {
				t.Fatalf("decode: %v", res.err)
			}
			return res.msg
		case <-time.After(20 * time.Second):
			t.Fatal("timed out waiting for an ACP frame")
			return acp.RPCMessage{}
		}
	}

	send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": acp.ProtocolVersion},
	})
	msg := read()
	if string(msg.ID) != "1" || msg.Error != nil {
		t.Fatalf("initialize response = %+v", msg)
	}
	var init acp.InitializeResult
	if err := json.Unmarshal(msg.Result, &init); err != nil {
		t.Fatalf("decode initialize result: %v", err)
	}
	if !init.AgentCapabilities.LoadSession {
		t.Fatalf("agent does not advertise loadSession: %+v", init.AgentCapabilities)
	}

	send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "session/new",
		"params": map[string]any{"cwd": home, "mcpServers": []any{}},
	})
	msg = read()
	if string(msg.ID) != "2" || msg.Error != nil {
		t.Fatalf("session/new response = %+v", msg)
	}
	var newRes acp.SessionNewResult
	if err := json.Unmarshal(msg.Result, &newRes); err != nil || newRes.SessionID == "" {
		t.Fatalf("session/new result = %+v err=%v", newRes, err)
	}
	if newRes.Modes == nil || len(newRes.Modes.AvailableModes) != 5 {
		t.Fatalf("session/new modes = %+v, want 5 modes (plan, ask, ask-all, deny-dangerous, yolo)", newRes.Modes)
	}
	for _, opt := range newRes.ConfigOptions {
		if opt.ConfigID == "mode" {
			found := false
			for _, v := range opt.Options {
				if v.Value == string(tools.ApprovalPlan) {
					found = true
				}
			}
			if !found {
				t.Fatalf("mode config option is missing plan: %+v", opt.Options)
			}
		}
	}

	// session/set_mode switches the approval policy.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/set_mode",
		"params": map[string]any{"sessionId": newRes.SessionID, "modeId": "deny-dangerous"},
	})
	msg = read()
	if string(msg.ID) != "4" || msg.Error != nil {
		t.Fatalf("session/set_mode response = %+v", msg)
	}

	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": newRes.SessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": "hello acp"}},
		},
	})

	sawChunk := false
	stopReason := ""
	for stopReason == "" {
		msg = read()
		if string(msg.ID) == "3" {
			if msg.Error != nil {
				t.Fatalf("session/prompt error: %+v", msg.Error)
			}
			var res acp.SessionPromptResult
			if err := json.Unmarshal(msg.Result, &res); err != nil {
				t.Fatalf("decode prompt result: %v", err)
			}
			stopReason = res.StopReason
			break
		}
		if msg.Method == "session/update" {
			var upd acp.SessionUpdate
			if err := json.Unmarshal(msg.Params, &upd); err != nil {
				t.Fatalf("decode session/update: %v", err)
			}
			if upd.Update.SessionUpdate == acp.UpdateAgentMessageChunk {
				sawChunk = true
			}
		}
	}
	if !sawChunk {
		t.Fatal("no agent_message_chunk notification was sent")
	}
	if stopReason != acp.StopEndTurn {
		t.Fatalf("stopReason = %q, want %q", stopReason, acp.StopEndTurn)
	}

	// session/load replays the persisted conversation as streamed history.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "session/load",
		"params": map[string]any{"sessionId": newRes.SessionID, "cwd": home, "mcpServers": []any{}},
	})
	var sawUserHistory, sawAgentHistory bool
	for loaded := false; !loaded; {
		msg = read()
		if string(msg.ID) == "5" {
			if msg.Error != nil {
				t.Fatalf("session/load error: %+v", msg.Error)
			}
			loaded = true
			break
		}
		if msg.Method == "session/update" {
			var upd acp.SessionUpdate
			if err := json.Unmarshal(msg.Params, &upd); err != nil {
				t.Fatalf("decode load update: %v", err)
			}
			switch upd.Update.SessionUpdate {
			case acp.UpdateUserMessageChunk:
				sawUserHistory = true
			case acp.UpdateAgentMessageChunk:
				sawAgentHistory = true
			}
		}
	}
	if !sawUserHistory || !sawAgentHistory {
		t.Fatalf("session/load history replay: user=%v agent=%v", sawUserHistory, sawAgentHistory)
	}

	// Closing stdin ends the server cleanly.
	_ = inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("acp exited with error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("acp did not exit after stdin closed")
	}
}

func TestProfileFlagAppliesToConfigAndFailsClosedWhenMissing(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	mustRun(t, home, "", "profile", "create", "guest")

	// Missing profile fails closed and does NOT silently create a directory.
	if _, _, err := runCLIEnvHome(t, home, "", "--profile", "doesnotexist", "config", "get", "approval_mode"); err == nil {
		t.Fatal("expected missing --profile to fail closed")
	}
	if _, err := os.Stat(filepath.Join(home, "profiles", "doesnotexist")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing profile directory was created: stat err=%v", err)
	}

	// `config get` with --profile reads the profile's own config (and works with --home too).
	out, errOut, err := runCLI(t, home, "", "--profile", "guest", "config", "get", "approval_mode")
	if err != nil {
		t.Fatalf("--home + --profile guest config get failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	if strings.TrimSpace(out) != "deny-dangerous" {
		t.Fatalf("guest approval_mode = %q, want deny-dangerous", strings.TrimSpace(out))
	}

	// `config set` with --profile writes only to the profile, leaving default untouched.
	if _, errOut, err := runCLI(t, home, "", "--profile", "guest", "config", "set", "model", "guest-only-model"); err != nil {
		t.Fatalf("--profile guest config set failed: %v\nstderr:\n%s", err, errOut)
	}
	baseModel := strings.TrimSpace(mustRun(t, home, "", "config", "get", "model"))
	if baseModel == "guest-only-model" {
		t.Fatalf("base config mutated by --profile guest config set: %q", baseModel)
	}
}

func TestUsageCommand(t *testing.T) {
	home := t.TempDir()
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	sess := &store.Session{Source: "cli", Provider: "openai", Model: "gpt-4o"}
	if err := st.CreateSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []store.UsageEntry{
		{Profile: "default", Source: "cli", SessionID: sess.ID, Provider: "openai", Model: "gpt-4o",
			InputTokens: 100, OutputTokens: 10, CacheReadTokens: 50, EstimatedUSD: 0.5},
		{Profile: "default", Source: "cron", Provider: "openai", Model: "gpt-4o-mini",
			InputTokens: 20, OutputTokens: 2, EstimatedUSD: 0.1},
	} {
		if err := st.RecordUsage(context.Background(), entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	out := mustRun(t, home, "", "usage")
	for _, want := range []string{"API calls:    2", "Input tokens: 120", "Estimated:    $0.6000", "Cache hit rate:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("usage output missing %q:\n%s", want, out)
		}
	}

	out = mustRun(t, home, "", "usage", "--by-source")
	for _, want := range []string{"SOURCE", "cli", "cron", "TOTAL"} {
		if !strings.Contains(out, want) {
			t.Fatalf("usage --by-source missing %q:\n%s", want, out)
		}
	}
}

// ---------------------------------------------------------------------------
// curator, restore and write-approval staging
// ---------------------------------------------------------------------------

func TestMemoryPendingApproveDiscard(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	paths := config.NewPaths(home)
	pending := memory.PendingDir(paths.MemoriesDir)

	if out := mustRun(t, home, "", "memory", "pending"); !strings.Contains(out, "no pending memory changes") {
		t.Fatalf("empty pending output:\n%s", out)
	}

	op, err := memory.WritePendingOperation(pending, memory.PendingOp{
		Target: memory.TargetMemory, Action: memory.PendingAdd, Content: "deploy uses postgres 16",
	})
	if err != nil {
		t.Fatalf("WritePendingOperation: %v", err)
	}
	out := mustRun(t, home, "", "memory", "pending")
	if !strings.Contains(out, op.ID) || !strings.Contains(out, "deploy uses postgres 16") {
		t.Fatalf("pending output missing the staged op:\n%s", out)
	}

	if out := mustRun(t, home, "", "memory", "approve", "all"); !strings.Contains(out, "applied") {
		t.Fatalf("approve output:\n%s", out)
	}
	content, _, err := memory.New(paths.MemoriesDir, 0, 0).Read(memory.TargetMemory)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "deploy uses postgres 16") {
		t.Fatalf("MEMORY.md after approve = %q", content)
	}

	op2, err := memory.WritePendingOperation(pending, memory.PendingOp{
		Target: memory.TargetUser, Action: memory.PendingAdd, Content: "prefers windowed terminals",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, home, "", "memory", "discard", op2.ID); !strings.Contains(out, "discarded") {
		t.Fatalf("discard output:\n%s", out)
	}
	user, _, _ := memory.New(paths.MemoriesDir, 0, 0).Read(memory.TargetUser)
	if strings.Contains(user, "windowed terminals") {
		t.Fatalf("discarded op reached USER.md: %q", user)
	}
	if ops, _ := memory.ListPendingOperations(pending); len(ops) != 0 {
		t.Fatalf("pending ops after discard: %d", len(ops))
	}
}

func TestSkillsPendingApproveRecordsOrigin(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	paths := config.NewPaths(home)
	pending := skills.PendingDir(paths.SkillsDir)

	op, err := skills.WritePendingOp(pending, skills.PendingOp{
		Action: skills.PendingCreate, Name: "staged-tool", Description: "staged by reviewer", Content: "do the thing",
	})
	if err != nil {
		t.Fatalf("WritePendingOp: %v", err)
	}
	out := mustRun(t, home, "", "skills", "pending")
	if !strings.Contains(out, op.ID) || !strings.Contains(out, "staged-tool") {
		t.Fatalf("skills pending output:\n%s", out)
	}

	if out := mustRun(t, home, "", "skills", "approve", "all"); !strings.Contains(out, "applied") {
		t.Fatalf("skills approve output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(paths.SkillsDir, "staged-tool", "SKILL.md")); err != nil {
		t.Fatalf("approved skill file missing: %v", err)
	}

	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	usage, err := st.GetSkillUsage(context.Background(), "staged-tool")
	if err != nil {
		t.Fatalf("GetSkillUsage: %v", err)
	}
	if usage.Origin != store.SkillOriginAgent {
		t.Fatalf("approved skill origin = %q, want agent", usage.Origin)
	}
	if ops, _ := skills.ListPendingOps(pending); len(ops) != 0 {
		t.Fatalf("pending ops after approve: %d", len(ops))
	}
}

func TestSkillsRestoreAndCurate(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	paths := config.NewPaths(home)

	archivedDir := filepath.Join(paths.SkillsDir, skills.ArchiveDirName, "demo")
	if err := os.MkdirAll(archivedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillFile := "---\nname: demo\ndescription: archived demo skill\n---\n\nbody\n"
	if err := os.WriteFile(filepath.Join(archivedDir, "SKILL.md"), []byte(skillFile), 0o644); err != nil {
		t.Fatal(err)
	}

	if list := mustRun(t, home, "", "skills", "list"); strings.Contains(list, "demo") {
		t.Fatalf("archived skill appears in skills list:\n%s", list)
	}
	if out := mustRun(t, home, "", "skills", "restore", "demo"); !strings.Contains(out, "restored skill demo") {
		t.Fatalf("skills restore output:\n%s", out)
	}
	if list := mustRun(t, home, "", "skills", "list"); !strings.Contains(list, "demo") {
		t.Fatalf("restored skill missing from skills list:\n%s", list)
	}
	if _, _, err := runCLI(t, home, "", "skills", "restore", "demo"); err == nil {
		t.Fatal("second restore succeeded, want an archive-miss error")
	}

	out := mustRun(t, home, "", "skills", "curate", "--dry-run")
	if !strings.Contains(out, "nothing to curate") {
		t.Fatalf("curate dry-run output:\n%s", out)
	}
}

func TestWriteApprovalConfig(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	mustRun(t, home, "", "config", "set", "memory.write_approval", "true")
	mustRun(t, home, "", "config", "set", "skills.write_approval", "true")

	cfg, _, err := config.Load(home)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !cfg.Memory.WriteApproval || !cfg.Skills.WriteApproval {
		t.Fatalf("write approval config = memory:%v skills:%v", cfg.Memory.WriteApproval, cfg.Skills.WriteApproval)
	}
}

func TestRootVersionFlag(t *testing.T) {
	cmd := NewRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("--version: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "go-agent version "+BuildVersion {
		t.Fatalf("version output = %q", got)
	}
}

// TestRootVersionCommand pins that the bare word `version` is a subcommand
// that prints the version. Before it existed, root's arbitrary-args fallback
// treated "version" as a one-shot prompt and started a full agent turn.
func TestRootVersionCommand(t *testing.T) {
	cmd := NewRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "go-agent version "+BuildVersion {
		t.Fatalf("version output = %q", got)
	}

	// `--version` and `version` must agree, and extra arguments are refused
	// instead of silently becoming a prompt.
	cmd2 := NewRootCmd()
	cmd2.SetOut(&out)
	cmd2.SetErr(&out)
	cmd2.SetArgs([]string{"version", "extra"})
	if err := cmd2.Execute(); err == nil {
		t.Fatal("version with extra args accepted")
	}
}

// TestUpgradeUpdateAlias pins that `go-agent update` resolves to the upgrade
// command (check + self-update) instead of falling through to the root
// one-shot prompt.
func TestUpgradeUpdateAlias(t *testing.T) {
	root := NewRootCmd()
	cmd, _, err := root.Find([]string{"update"})
	if err != nil {
		t.Fatalf("find update: %v", err)
	}
	if cmd.Name() != "upgrade" {
		t.Fatalf("update resolved to %q, want the upgrade command", cmd.Name())
	}
}

func TestBackupCommand(t *testing.T) {
	home := t.TempDir()
	// The command must work before any state.db exists.
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("provider: openai\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "cli-backup.tar.gz")
	stdout := mustRun(t, home, "", "backup", "-o", out)
	if !strings.Contains(stdout, "Backup written to") {
		t.Fatalf("stdout = %q", stdout)
	}
	if !strings.Contains(stdout, "Excluded by design") {
		t.Fatalf("stdout = %q, want the exclusion summary", stdout)
	}
	if info, err := os.Stat(out); err != nil || info.Size() == 0 {
		t.Fatalf("archive missing or empty: %v", err)
	}
}

func TestWhatsAppVersionCommand(t *testing.T) {
	home := t.TempDir()
	overridePath := filepath.Join(home, "version-override.json")

	stdout := mustRun(t, home, "", "whatsapp", "version")
	if !strings.Contains(stdout, "Version override: none") {
		t.Fatalf("default output:\n%s", stdout)
	}

	stdout = mustRun(t, home, "", "whatsapp", "version", "--set", "2.3000.1023")
	if !strings.Contains(stdout, "Pinned WhatsApp client version 2.3000.1023") {
		t.Fatalf("set output:\n%s", stdout)
	}
	if _, err := os.Stat(overridePath); err != nil {
		t.Fatalf("override file missing: %v", err)
	}

	stdout = mustRun(t, home, "", "whatsapp", "version")
	if !strings.Contains(stdout, "Version override: 2.3000.1023") {
		t.Fatalf("show output:\n%s", stdout)
	}

	if _, _, err := runCLI(t, home, "", "whatsapp", "version", "--set", "not-a-version"); err == nil {
		t.Fatal("invalid --set was accepted")
	}
	if _, _, err := runCLI(t, home, "", "whatsapp", "version", "--latest", "--clear"); err == nil {
		t.Fatal("conflicting flags were accepted")
	}

	stdout = mustRun(t, home, "", "whatsapp", "version", "--clear")
	if !strings.Contains(stdout, "cleared") {
		t.Fatalf("clear output:\n%s", stdout)
	}
	if _, err := os.Stat(overridePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("override file still present after --clear: %v", err)
	}
}

func TestServeRefusesNonLoopbackWithoutToken(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	// A --listen override to a non-loopback address must be refused before
	// anything binds.
	_, _, err := runCLI(t, home, "", "serve", "--listen", "0.0.0.0:8069")
	if err == nil || !strings.Contains(err.Error(), "not loopback") {
		t.Fatalf("serve --listen 0.0.0.0:8069 = %v, want a not-loopback error", err)
	}
	// The same holds when config.yaml itself sets a non-loopback address
	// (config set validates eagerly, so write the file directly).
	if werr := os.WriteFile(filepath.Join(home, "config.yaml"),
		[]byte("provider: openai\nmodel: gpt-4o\nserver:\n  listen: \"0.0.0.0:8069\"\n"), 0o600); werr != nil {
		t.Fatal(werr)
	}
	_, _, err = runCLI(t, home, "", "serve")
	if err == nil || !strings.Contains(err.Error(), "bearer_token_env") {
		t.Fatalf("serve with non-loopback server.listen = %v, want a bearer_token_env error", err)
	}
}

func TestVisionAnalyzeToolWiredToProvider(t *testing.T) {
	home := t.TempDir()
	bodies := setupCapturingLLM(t, home)

	ctx := context.Background()
	rt, err := LoadRuntime(ctx, RuntimeOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("LoadRuntime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	workDir := t.TempDir()
	imagePath := filepath.Join(workDir, "chart.png")
	png := append([]byte("\x89PNG\r\n\x1a\n"), []byte("fake-image-body")...)
	if err := os.WriteFile(imagePath, png, 0o600); err != nil {
		t.Fatal(err)
	}

	reg, _, _, err := rt.BuildRegistry(workDir, rt.Provider, rt.Cfg.Model, rt.ApprovalGuard(""), func() string { return "" }, nil, nil, false, false)
	if err != nil {
		t.Fatalf("BuildRegistry: %v", err)
	}
	tool, ok := reg.Get("vision_analyze")
	if !ok {
		t.Fatal("registry is missing vision_analyze")
	}
	out, err := tool.Execute(ctx, json.RawMessage(`{"image":"chart.png","prompt":"read the chart"}`))
	if err != nil {
		t.Fatalf("vision_analyze: %v", err)
	}
	if out != "canned response" {
		t.Fatalf("output = %q", out)
	}
	body := nextBody(t, bodies)
	url := userImageURL(body)
	if !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Fatalf("provider request image = %q, want a PNG data URL", url)
	}
	if !strings.Contains(fmt.Sprint(body["messages"]), "read the chart") {
		t.Fatalf("provider request is missing the prompt: %v", body["messages"])
	}
}

func TestUsageCommandBySession(t *testing.T) {
	home := t.TempDir()
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	first := &store.Session{Source: "cli", Title: "Fix the parser", Provider: "openai", Model: "gpt-4o"}
	second := &store.Session{Source: "discord", Title: "Deploy notes", Provider: "openai", Model: "gpt-4o"}
	for _, sess := range []*store.Session{first, second} {
		if err := st.CreateSession(context.Background(), sess); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range []store.UsageEntry{
		{Profile: "default", Source: "cli", SessionID: first.ID, Provider: "openai", Model: "gpt-4o",
			InputTokens: 100, OutputTokens: 10, CacheReadTokens: 100, EstimatedUSD: 0.5},
		{Profile: "default", Source: "cli", SessionID: first.ID, Provider: "openai", Model: "gpt-4o",
			InputTokens: 50, OutputTokens: 5, EstimatedUSD: 0.1},
		{Profile: "default", Source: "discord", SessionID: second.ID, Provider: "openai", Model: "gpt-4o",
			InputTokens: 300, OutputTokens: 30, EstimatedUSD: 0.2},
		{Profile: "default", Source: "cron", Provider: "openai", Model: "gpt-4o-mini",
			InputTokens: 10, OutputTokens: 1, EstimatedUSD: 0.01},
	} {
		if err := st.RecordUsage(context.Background(), entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	out := mustRun(t, home, "", "usage", "--by-session")
	for _, want := range []string{
		"Usage by session", "SESSION", "TITLE", "HIT%",
		first.ID[:8], second.ID[:8], "Fix the parser", "Deploy notes",
		"(unattrib)", "66.7%", "0.0%", "Cache hit rate:",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("usage --by-session missing %q:\n%s", want, out)
		}
	}
}
