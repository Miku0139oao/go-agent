package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// withIdleWindow rebuilds the fixture router with gateway.session_reset_seconds
// set, so a test can exercise the idle-reset policy.
func (f *routerFixture) withIdleWindow(seconds int) {
	f.t.Helper()
	f.cfg.Gateway.SessionResetSeconds = seconds
	f.adapter = newMockAdapter("discord")
	f.router = f.makeRouter(f.adapter)
}

func (f *routerFixture) activeMessages(sessionID string) int {
	f.t.Helper()
	msgs, err := f.store.GetActiveMessages(context.Background(), sessionID)
	if err != nil {
		f.t.Fatalf("GetActiveMessages(%s): %v", sessionID, err)
	}
	return len(msgs)
}

// backdateSession moves the stored session's updated_at into the past, so the
// idle window can be exercised against the real store clock (production
// semantics) without a fake router clock.
func (f *routerFixture) backdateSession(sessionID string, d time.Duration) {
	f.t.Helper()
	at := time.Now().UTC().Add(-d).Format("2006-01-02 15:04:05.000000")
	if _, err := f.store.DB().Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, at, sessionID); err != nil {
		f.t.Fatalf("backdate session: %v", err)
	}
}

func TestIdleResetOffByDefault(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-idle-off", "hello")
	first := f.sessionFor("chat-idle-off")

	// Even a very long pause leaves the conversation continuous while the
	// feature is off (the default).
	f.router.now = func() time.Time { return time.Now().Add(7 * 24 * time.Hour) }
	f.send("chat-idle-off", "still here?")

	got := f.lastText()
	if strings.Contains(got, "starts a new session") {
		t.Fatalf("idle notice sent with the feature off: %q", got)
	}
	if next := f.sessionFor("chat-idle-off"); next.ID != first.ID {
		t.Fatalf("feature off still reset the session: %s -> %s", first.ID, next.ID)
	}
}

func TestIdleResetStartsFreshSessionAfterWindow(t *testing.T) {
	f := newRouterFixture(t)
	f.withIdleWindow(3600)

	f.send("chat-idle", "hello")
	first := f.sessionFor("chat-idle")
	before := f.activeMessages(first.ID)
	if before == 0 {
		t.Fatal("first turn stored no messages")
	}

	// Two hours later the window (one hour) has expired: the next message must
	// start a new session, say so once, and leave the old session intact.
	f.router.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	f.send("chat-idle", "new day")

	got := f.lastText()
	if !strings.Contains(got, "idle for") || !strings.Contains(got, "starts a new session") {
		t.Fatalf("reply missing the idle-reset notice: %q", got)
	}
	if !strings.HasSuffix(got, "mock reply") {
		t.Fatalf("turn after the reset did not run normally: %q", got)
	}
	fresh := f.sessionFor("chat-idle")
	if fresh.ID == first.ID {
		t.Fatal("chat reused the idle session instead of starting fresh")
	}
	if n := f.activeMessages(fresh.ID); n != 2 {
		t.Fatalf("fresh session has %d messages, want 2 (user + reply)", n)
	}
	if n := f.activeMessages(first.ID); n != before {
		t.Fatalf("old session changed across the idle reset: %d -> %d messages", before, n)
	}

	// The notice is one-shot: the next turn within the window carries none.
	// (The fake clock goes back to real time: the fresh session's activity
	// stamped now, so following messages arrive right after it.)
	f.router.now = time.Now
	f.send("chat-idle", "same session now")
	if again := f.lastText(); strings.Contains(again, "starts a new session") {
		t.Fatalf("idle notice repeated on the following turn: %q", again)
	}
}

func TestIdleResetKeepsSessionWithinWindow(t *testing.T) {
	f := newRouterFixture(t)
	f.withIdleWindow(3600)

	f.send("chat-idle-keep", "hello")
	first := f.sessionFor("chat-idle-keep")

	f.router.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	f.send("chat-idle-keep", "ten minutes later")

	if got := f.lastText(); strings.Contains(got, "starts a new session") {
		t.Fatalf("idle notice within the window: %q", got)
	}
	if next := f.sessionFor("chat-idle-keep"); next.ID != first.ID {
		t.Fatalf("session reset within the window: %s -> %s", first.ID, next.ID)
	}
}

func TestIdleResetSurvivesGatewayRestart(t *testing.T) {
	f := newRouterFixture(t)
	f.withIdleWindow(3600)
	f.send("chat-idle-restart", "hello")
	first := f.sessionFor("chat-idle-restart")

	// A fresh router over the same store has no cached runner: the stored
	// session's last activity is the only clock that matters.
	adapter := newMockAdapter("discord")
	router := f.makeRouter(adapter)
	router.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	sendMessage(t, router, adapter, "chat-idle-restart", "user-1", "after restart")

	got := adapter.lastText()
	if !strings.Contains(got, "idle for") || !strings.Contains(got, "starts a new session") {
		t.Fatalf("restart reply missing the idle-reset notice: %q", got)
	}
	if fresh := f.sessionFor("chat-idle-restart"); fresh.ID == first.ID {
		t.Fatal("restart resumed the idle session instead of starting fresh")
	}

	// Within the window the restart resumes the stored session as before.
	adapter2 := newMockAdapter("discord")
	router2 := f.makeRouter(adapter2)
	router2.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	latest := f.sessionFor("chat-idle-restart")
	sendMessage(t, router2, adapter2, "chat-idle-restart", "user-1", "short pause")

	if got := adapter2.lastText(); strings.Contains(got, "starts a new session") {
		t.Fatalf("restart reset within the window: %q", got)
	}
	if next := f.sessionFor("chat-idle-restart"); next.ID != latest.ID {
		t.Fatalf("restart did not resume the stored session: %s -> %s", latest.ID, next.ID)
	}
}

// TestIdleResetLeavesReadOnlyCommandsOnExistingSession pins the resetIdle=false
// contract through a command that really calls ensureRunner: /export resumes
// the idle-expired session without resetting it, and only the following
// conversation turn resets.
func TestIdleResetLeavesReadOnlyCommandsOnExistingSession(t *testing.T) {
	f := newRouterFixture(t)
	f.withIdleWindow(3600)

	f.send("chat-idle-cmd", "hello")
	first := f.sessionFor("chat-idle-cmd")
	f.backdateSession(first.ID, 2*time.Hour)

	f.send("chat-idle-cmd", "/export")
	got := f.lastText()
	if strings.Contains(got, "starts a new session") {
		t.Fatalf("a read-only command carried the idle-reset notice: %q", got)
	}
	if !strings.Contains(got, "mock reply") {
		t.Fatalf("/export did not act on the existing session: %q", got)
	}
	if next := f.sessionFor("chat-idle-cmd"); next.ID != first.ID {
		t.Fatalf("a read-only command reset the session: %s -> %s", first.ID, next.ID)
	}

	// /export leaves the stored activity untouched, so the first conversation
	// turn after the idle window still resets.
	f.send("chat-idle-cmd", "back for real")
	if got := f.lastText(); !strings.Contains(got, "starts a new session") {
		t.Fatalf("conversation turn after an idle /export did not reset: %q", got)
	}
}

// TestIdleResetKeepsEffortSetOnAnIdleChat pins that /effort acts on the
// session: it refreshes the stored activity, so the next message continues the
// conversation and the just-set level is not silently discarded by an idle
// reset.
func TestIdleResetKeepsEffortSetOnAnIdleChat(t *testing.T) {
	f := newRouterFixture(t)
	f.withIdleWindow(3600)

	f.send("chat-idle-effort", "hello")
	first := f.sessionFor("chat-idle-effort")
	f.backdateSession(first.ID, 2*time.Hour)

	f.send("chat-idle-effort", "/effort max")
	if got := f.lastText(); !strings.Contains(got, "Reasoning effort set to max") {
		t.Fatalf("/effort reply = %q", got)
	}

	f.send("chat-idle-effort", "hello again")
	if got := f.lastText(); strings.Contains(got, "starts a new session") {
		t.Fatalf("/effort did not refresh activity; next turn reset the session: %q", got)
	}
	if next := f.sessionFor("chat-idle-effort"); next.ID != first.ID {
		t.Fatalf("session changed after /effort: %s -> %s", first.ID, next.ID)
	}
	ch := f.chatState("chat-idle-effort")
	ch.mu.Lock()
	runner := ch.runner
	ch.mu.Unlock()
	if got := runner.ReasoningEffort(); got != "max" {
		t.Fatalf("effort after the following turn = %q, want max (the level was dropped)", got)
	}
}

// TestIdleResetModelSwitchCountsAsSessionActivity pins the same contract for
// /model: switching the model persists to the session row (bumping its
// activity), so the next message continues that session.
func TestIdleResetModelSwitchCountsAsSessionActivity(t *testing.T) {
	f := newRouterFixture(t)
	f.withIdleWindow(3600)

	f.send("chat-idle-model", "hello")
	first := f.sessionFor("chat-idle-model")
	f.backdateSession(first.ID, 2*time.Hour)

	f.send("chat-idle-model", "/model mock:test-model")
	if got := f.lastText(); !strings.Contains(got, "Switched to mock / test-model") {
		t.Fatalf("/model reply = %q", got)
	}
	f.send("chat-idle-model", "hello again")
	if got := f.lastText(); strings.Contains(got, "starts a new session") {
		t.Fatalf("/model did not count as session activity: %q", got)
	}
	if next := f.sessionFor("chat-idle-model"); next.ID != first.ID {
		t.Fatalf("session changed after /model: %s -> %s", first.ID, next.ID)
	}
}

// gateFirstProvider blocks only the first provider call until release, then
// lets every later call through. Unlike blockingProviderFn's sync.Once, later
// callers do not wait for the gated call, so the test goroutine can keep
// driving the router while the background job stays in flight.
func gateFirstProvider(release <-chan struct{}, started chan<- struct{}) func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
	var once sync.Once
	return func(ctx context.Context, _ llm.ChatRequest) (*llm.CompletionResponse, error) {
		gated := false
		once.Do(func() { gated = true })
		if gated {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &llm.CompletionResponse{Content: "child done"}, nil
	}
}

// TestIdleResetWaitsForLiveBackgroundJobs pins the safety rule: an idle reset
// must not retire a runner whose background subagent jobs are still running,
// because the replacement runner's agent_manage can no longer list, steer or
// cancel them.
func TestIdleResetWaitsForLiveBackgroundJobs(t *testing.T) {
	f := newRouterFixture(t, echoTool{})

	f.withIdleWindow(3600)
	f.send("chat-idle-job", "hello")
	first := f.sessionFor("chat-idle-job")

	release := make(chan struct{})
	started := make(chan struct{})
	f.provider.setFn(gateFirstProvider(release, started))

	f.backdateSession(first.ID, 2*time.Hour)
	f.send("chat-idle-job", "/bg audit the repo")
	if got := f.lastText(); !strings.Contains(got, "Started background job ") {
		t.Fatalf("/bg reply = %q", got)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("background job never started")
	}

	// The chat is idle-expired, but the job is live: no reset, so the job
	// stays controllable and the conversation continues.
	f.send("chat-idle-job", "how is it going?")
	if got := f.lastText(); strings.Contains(got, "starts a new session") {
		t.Fatalf("idle reset fired while a background job was live: %q", got)
	}
	if next := f.sessionFor("chat-idle-job"); next.ID != first.ID {
		t.Fatalf("session changed while a background job was live: %s -> %s", first.ID, next.ID)
	}

	close(release)
	waitJobStatus(t, f, first.ID, func(job *store.SubagentJob) bool {
		return job.Status == store.SubagentCompleted
	})

	// With the job finished, a message after the window resets as configured.
	f.backdateSession(first.ID, 2*time.Hour)
	f.send("chat-idle-job", "job done?")
	if got := f.lastText(); !strings.Contains(got, "starts a new session") {
		t.Fatalf("no reset after the job finished and the window expired: %q", got)
	}
}
