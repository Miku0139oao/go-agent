package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// forkTestEnv builds a test environment whose provider is never called: /fork
// only touches the store. Each subtest needs its own env because a successful
// /fork swaps the session's runner.
func forkTestEnv(t *testing.T) (*testEnv, *Session) {
	t.Helper()
	env := newTestEnv(t, &mockProvider{})
	return env, NewSession(env.opts)
}

// sessionMessageCount returns how many messages a session holds.
func sessionMessageCount(t *testing.T, env *testEnv, sessionID string) int {
	t.Helper()
	msgs, err := env.store.GetAllMessages(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	return len(msgs)
}

func TestSlashForkSwitchesToNewSession(t *testing.T) {
	env, session := forkTestEnv(t)
	ctx := context.Background()
	oldID := session.Runner.SessionID()
	for _, msg := range []string{"first question", "first answer"} {
		role := "user"
		if msg == "first answer" {
			role = "assistant"
		}
		if err := env.store.AppendMessage(ctx, &store.Message{SessionID: oldID, Role: role, Content: msg}); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}

	handled, out, quit, err := HandleSlashCommand(ctx, session, "/fork")
	if !handled || quit || err != nil {
		t.Fatalf("/fork handled=%v quit=%v err=%v", handled, quit, err)
	}
	if !strings.Contains(out, "forked session") {
		t.Fatalf("/fork output = %q", out)
	}
	if !strings.Contains(out, "2 messages") {
		t.Fatalf("/fork output should say 2 messages: %q", out)
	}
	if !strings.Contains(out, "checkpoints") {
		t.Fatalf("/fork output should mention checkpoints: %q", out)
	}

	newID := session.Runner.SessionID()
	if newID == oldID || newID == "" {
		t.Fatalf("runner still on %q (old %q)", newID, oldID)
	}
	if got := sessionMessageCount(t, env, oldID); got != 2 {
		t.Fatalf("source messages changed: %d", got)
	}
	if got := sessionMessageCount(t, env, newID); got != 2 {
		t.Fatalf("fork messages = %d, want 2", got)
	}

	// The fork is a first-class session: listed and resumable.
	sessions, err := env.store.ListSessions(ctx, 10, 0)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	var seen bool
	for _, sess := range sessions {
		if sess.ID == newID {
			seen = true
			if sess.ParentSessionID != oldID {
				t.Fatalf("fork parent = %q, want %q", sess.ParentSessionID, oldID)
			}
		}
	}
	if !seen {
		t.Fatalf("fork %s not in /sessions: %+v", newID, sessions)
	}
	resumed, err := env.opts.NewSessionFn(ctx, newID)
	if err != nil {
		t.Fatalf("resume fork: %v", err)
	}
	if resumed.SessionID() != newID {
		t.Fatalf("resumed %q, want %q", resumed.SessionID(), newID)
	}
}

func TestSlashForkAtSeqAndUsage(t *testing.T) {
	// Each case gets a fresh env: a successful /fork switches the runner.
	cases := []struct {
		line      string
		wantUsage bool
		wantMsgs  int // copied messages on success
	}{
		{line: "/fork 1", wantMsgs: 1},
		{line: "/fork 2", wantMsgs: 2},
		{line: "/fork abc", wantUsage: true},
		{line: "/fork -1", wantUsage: true},
		{line: "/fork 1 2", wantUsage: true},
	}
	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			env, session := forkTestEnv(t)
			ctx := context.Background()
			oldID := session.Runner.SessionID()
			for _, msg := range []string{"q1", "a1", "q2"} {
				role := "user"
				if msg == "a1" {
					role = "assistant"
				}
				if err := env.store.AppendMessage(ctx, &store.Message{SessionID: oldID, Role: role, Content: msg}); err != nil {
					t.Fatalf("AppendMessage: %v", err)
				}
			}

			handled, out, _, err := HandleSlashCommand(ctx, session, tc.line)
			if !handled || err != nil {
				t.Fatalf("%s handled=%v err=%v", tc.line, handled, err)
			}
			if tc.wantUsage {
				if !strings.Contains(out, "usage: /fork") {
					t.Fatalf("%s output = %q, want usage", tc.line, out)
				}
				if session.Runner.SessionID() != oldID {
					t.Fatalf("%s switched the session unexpectedly", tc.line)
				}
				if got := sessionMessageCount(t, env, oldID); got != 3 {
					t.Fatalf("%s changed the source: %d messages", tc.line, got)
				}
				return
			}
			newID := session.Runner.SessionID()
			if newID == oldID {
				t.Fatalf("%s did not switch sessions", tc.line)
			}
			if got := sessionMessageCount(t, env, newID); got != tc.wantMsgs {
				t.Fatalf("%s copied %d messages, want %d", tc.line, got, tc.wantMsgs)
			}
			if !strings.Contains(out, "forked session") {
				t.Fatalf("%s output = %q", tc.line, out)
			}
		})
	}
}

func TestSlashForkRequiresWiring(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	ctx := context.Background()

	noStore := NewSession(env.opts)
	noStore.Opts.Store = nil
	_, _, _, err := HandleSlashCommand(ctx, noStore, "/fork")
	if err == nil || !strings.Contains(err.Error(), "store") {
		t.Fatalf("missing store error = %v", err)
	}

	noSessionFn := NewSession(env.opts)
	noSessionFn.Opts.NewSessionFn = nil
	_, _, _, err = HandleSlashCommand(ctx, noSessionFn, "/fork")
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("missing NewSessionFn error = %v", err)
	}
}

func TestSlashForkReportsMissingSource(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	ctx := context.Background()
	session := NewSession(env.opts)

	// Point the runner at a session ID that does not exist in the database.
	runner, err := agent.NewSessionRunner(ctx, agent.RunnerConfig{
		Config:     env.opts.Config,
		Paths:      env.paths,
		Store:      env.store,
		Memory:     env.mem,
		Provider:   &mockProvider{},
		WorkingDir: env.workDir,
		Source:     "test",
		Guard:      env.opts.Guard,
	}, "")
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	if err := env.store.DeleteSession(ctx, runner.SessionID()); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	session.Runner = runner

	handled, out, _, err := HandleSlashCommand(ctx, session, "/fork")
	if !handled || err != nil {
		t.Fatalf("/fork on missing source handled=%v err=%v", handled, err)
	}
	if !strings.Contains(out, "not found") {
		t.Fatalf("output = %q", out)
	}
}

func TestSlashHelpListsFork(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	session := NewSession(env.opts)

	_, out, _, err := HandleSlashCommand(context.Background(), session, "/help")
	if err != nil {
		t.Fatalf("/help: %v", err)
	}
	if !strings.Contains(out, "/fork [seq]") || !strings.Contains(out, "branch this session") {
		t.Fatalf("/help output missing /fork: %q", out)
	}
	found := false
	for _, name := range SlashCommands() {
		if name == "fork" {
			found = true
		}
	}
	if !found {
		t.Fatalf("SlashCommands() missing fork: %v", SlashCommands())
	}
}
