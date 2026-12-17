//go:build tos

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

func openFeedbackTestAdapter(t *testing.T) (*DiscordAdapter, *store.Store) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a := &DiscordAdapter{}
	a.SetQuotaStore(st)
	return a, st
}

func TestParseFeedbackCustomID(t *testing.T) {
	shortID, action, ok := parseFeedbackCustomID("feedback:ab12cd34:up")
	if !ok || shortID != "ab12cd34" || action != feedbackActionUp {
		t.Fatalf("parse up = %q, %q, %v", shortID, action, ok)
	}
	if _, action, ok := parseFeedbackCustomID("feedback:ab12cd34:down"); !ok || action != feedbackActionDown {
		t.Fatalf("parse down = %q, %v", action, ok)
	}
	for _, bad := range []string{
		"", "feedback:ab12cd34", "feedback::up", "feedback:ab12cd34:sideways",
		"approval:ab12cd34:up", "feedback:ab12cd34:up:extra",
	} {
		if _, _, ok := parseFeedbackCustomID(bad); ok {
			t.Fatalf("custom ID %q should be rejected", bad)
		}
	}
}

func TestFeedbackButtonsCustomIDs(t *testing.T) {
	row := feedbackButtons("ab12cd34")
	if len(row) != 2 {
		t.Fatalf("want 2 buttons, got %d", len(row))
	}
	want := []struct {
		id    string
		style discord.ButtonStyle
	}{
		{"feedback:ab12cd34:up", discord.ButtonStyleSuccess},
		{"feedback:ab12cd34:down", discord.ButtonStyleDanger},
	}
	for i, w := range want {
		btn, ok := row[i].(discord.ButtonComponent)
		if !ok {
			t.Fatalf("component %d is not a button", i)
		}
		if btn.CustomID != w.id || btn.Style != w.style {
			t.Fatalf("component %d = %q/%v, want %q/%v", i, btn.CustomID, btn.Style, w.id, w.style)
		}
	}
}

func TestFeedbackRowForRedactsAndClips(t *testing.T) {
	// A credential the redactor knows must never reach state.db, even though
	// clipping alone would also shorten it (the secret is first, before the
	// padding).
	long := "金鑰 sk-ant-api03-abcdefghijklmnopqrstuvwx 外洩 " + strings.Repeat("神", 260)
	row := feedbackRowFor("ab12cd34ef56a78b", "discord", Target{ChatID: "chan-1", UserID: "u-1"},
		FeedbackTurn{Question: long, SessionID: "s-1", TurnMS: -5,
			Tools: []string{"tos_get_card", "tos_counters", "tos_get_card", " "}})
	if strings.Contains(row.Question, "sk-ant-api03-abcdefghijklmnopqrstuvwx") {
		t.Fatalf("question excerpt kept the secret: %q", row.Question)
	}
	if got := len([]rune(row.Question)); got > feedbackQuestionMaxRunes {
		t.Fatalf("question excerpt has %d runes, want <= %d", got, feedbackQuestionMaxRunes)
	}
	if row.TurnMS != 0 {
		t.Fatalf("negative TurnMS = %d, want 0", row.TurnMS)
	}
	if row.Tools != `["tos_get_card","tos_counters"]` {
		t.Fatalf("tools = %q, want the distinct names in first-use order", row.Tools)
	}
	if row.Platform != "discord" || row.ChatID != "chan-1" || row.UserID != "u-1" {
		t.Fatalf("row = %+v", row)
	}
}

func TestLiveTurnToolNames(t *testing.T) {
	l := &liveTurn{}
	for _, name := range []string{"tos_get_card", "tos_counters", "tos_get_card", " ", "tos_search"} {
		l.noteToolNameLocked(name)
	}
	want := []string{"tos_get_card", "tos_counters", "tos_search"}
	got := l.toolNames()
	if len(got) != len(want) {
		t.Fatalf("toolNames = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("toolNames = %v, want %v", got, want)
		}
	}

	// The 20-name cap matches the /internal/feedback contract.
	capped := &liveTurn{}
	for i := 0; i < 25; i++ {
		capped.noteToolNameLocked(fmt.Sprintf("tool_%02d", i))
	}
	if got := capped.toolNames(); len(got) != 20 || got[0] != "tool_00" || got[19] != "tool_19" {
		t.Fatalf("capped toolNames = %v (len %d), want the first 20", got, len(got))
	}

	// Names are kept even when the live view never came up: the answer can
	// still reach the channel later, and the feedback row must not claim the
	// turn used no tools.
	dead := &liveTurn{createErr: errors.New("placeholder send failed")}
	dead.handle(agent.Event{Type: agent.EventToolStart, ToolCallID: "1", ToolName: "tos_get_card"})
	if got := dead.toolNames(); len(got) != 1 || got[0] != "tos_get_card" {
		t.Fatalf("toolNames with dead live view = %v", got)
	}
}

// feedbackRecordingAdapter captures the FeedbackTurn the router hands over
// after a successful turn.
type feedbackRecordingAdapter struct {
	*editableMockAdapter
	mu    sync.Mutex
	turns []FeedbackTurn
}

func (a *feedbackRecordingAdapter) SendFeedbackPrompt(_ context.Context, _ Target, turn FeedbackTurn) error {
	a.mu.Lock()
	a.turns = append(a.turns, turn)
	a.mu.Unlock()
	return nil
}

func (a *feedbackRecordingAdapter) feedbackTurns() []FeedbackTurn {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]FeedbackTurn(nil), a.turns...)
}

// TestTurnPassesToolNamesToFeedback pins the router→adapter wiring end to
// end: the tools recorded while the turn ran arrive in the feedback prompt
// instead of an empty list.
func TestTurnPassesToolNamesToFeedback(t *testing.T) {
	f := newRouterFixture(t, echoTool{})
	adapter := &feedbackRecordingAdapter{editableMockAdapter: newEditableMockAdapter("discord")}
	router := f.makeRouterWith(adapter, time.Hour)

	calls := 0
	f.provider.setFn(func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
		calls++
		if calls == 1 {
			return &llm.CompletionResponse{ToolCalls: []llm.ToolCall{{
				ID: "call-1", Name: "echo_extra", Arguments: "{}",
			}}}, nil
		}
		return &llm.CompletionResponse{Content: "final answer"}, nil
	})

	router.HandleMessage(context.Background(), adapter, IncomingMessage{
		ID:     "msg-feedback",
		Target: Target{Platform: "discord", ChatID: "chat-feedback", UserID: "user-1"},
		Text:   "use the tool",
		IsDM:   true,
	})

	turns := adapter.feedbackTurns()
	if len(turns) != 1 {
		t.Fatalf("feedback prompts = %d, want 1", len(turns))
	}
	if got := turns[0].Tools; len(got) != 1 || got[0] != "echo_extra" {
		t.Fatalf("feedback tools = %v, want [echo_extra]", got)
	}
}

func TestApplyFeedbackInteraction(t *testing.T) {
	a, st := openFeedbackTestAdapter(t)
	ctx := context.Background()

	row := feedbackRowFor("ab12cd34", "discord", Target{ChatID: "chan-1", UserID: "asker"},
		FeedbackTurn{Question: "這關怎麼打？", SessionID: "s-1", TurnMS: 100})
	if inserted, err := st.InsertGatewayFeedback(ctx, row); err != nil || !inserted {
		t.Fatalf("insert: inserted=%v err=%v", inserted, err)
	}

	// Another user may not rate.
	ack, got, err := a.applyFeedbackInteraction(ctx, "intruder", "chan-1", "feedback:ab12cd34:up")
	if err != nil {
		t.Fatalf("foreign click err: %v", err)
	}
	if got != nil || !strings.Contains(ack, "只有提問者") {
		t.Fatalf("foreign click = %q / %+v", ack, got)
	}

	// A copied custom ID from another channel is ignored silently.
	if ack, got, err := a.applyFeedbackInteraction(ctx, "asker", "chan-2", "feedback:ab12cd34:up"); err != nil || ack != "" || got != nil {
		t.Fatalf("foreign channel click = %q / %+v / %v", ack, got, err)
	}

	// The asker's 👍 lands and returns the row for forwarding.
	ack, got, err = a.applyFeedbackInteraction(ctx, "asker", "chan-1", "feedback:ab12cd34:up")
	if err != nil {
		t.Fatalf("asker click err: %v", err)
	}
	if got == nil || got.Rating != 1 || !strings.Contains(ack, "感謝") {
		t.Fatalf("asker click = %q / %+v", ack, got)
	}
	up, down, err := st.GatewayFeedbackStats(ctx, row.CreatedAt.Add(-1e9))
	if err != nil || up != 1 || down != 0 {
		t.Fatalf("stats = %d/%d err=%v", up, down, err)
	}

	// Re-clicking the other button regrades in place.
	_, got, err = a.applyFeedbackInteraction(ctx, "asker", "chan-1", "feedback:ab12cd34:down")
	if err != nil || got == nil || got.Rating != -1 {
		t.Fatalf("regrade = %+v err=%v", got, err)
	}

	// Unknown ids expire.
	if ack, got, err := a.applyFeedbackInteraction(ctx, "asker", "chan-1", "feedback:deadbeef:up"); err != nil || got != nil || !strings.Contains(ack, "失效") {
		t.Fatalf("unknown click = %q / %+v / %v", ack, got, err)
	}
}

func TestForwardFeedback(t *testing.T) {
	var (
		feedbackCalls int32
		gotAuth       string
		gotBody       map[string]any
		failFeedback  atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/identity":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"linked":true,"user":{"id":42,"username":"miku","role":"user","status":"active"},"plan":"free","chat_daily_quota":20}`)
		case "/internal/feedback":
			if failFeedback.Load() {
				http.Error(w, "boom", http.StatusBadGateway)
				return
			}
			gotAuth = r.Header.Get("X-Internal-Token")
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			atomic.AddInt32(&feedbackCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a, st := openFeedbackTestAdapter(t)
	a.cfg = config.DiscordConfig{TOSBaseURL: srv.URL}
	a.SetEnvLookup(func(name string) string {
		if name == tosDefaultInternalTokenEnv {
			return "test-token"
		}
		return ""
	})
	ctx := context.Background()

	row := feedbackRowFor("ab12cd34", "discord", Target{ChatID: "chan-1", UserID: "discord-9"},
		FeedbackTurn{Question: "這關怎麼打？", SessionID: "s-1", TurnMS: 1234,
			Tools: []string{"tos_get_card", "tos_counters"}})
	if inserted, err := st.InsertGatewayFeedback(ctx, row); err != nil || !inserted {
		t.Fatalf("insert: inserted=%v err=%v", inserted, err)
	}
	rated, err := st.RateGatewayFeedback(ctx, row.ShortID, row.Platform, row.ChatID, row.UserID, 1, "")
	if err != nil {
		t.Fatalf("rate: %v", err)
	}

	a.forwardFeedback(ctx, rated.ShortID)
	if atomic.LoadInt32(&feedbackCalls) != 1 {
		t.Fatalf("feedback calls = %d, want 1", feedbackCalls)
	}
	if gotAuth != "test-token" {
		t.Fatalf("X-Internal-Token = %q", gotAuth)
	}
	if gotBody["rating"] != float64(1) || gotBody["logged_in"] != true || gotBody["user_id"] != float64(42) {
		t.Fatalf("forward body = %v", gotBody)
	}
	if gotBody["conversation_id"] != "discord:chan-1:ab12cd34" {
		t.Fatalf("conversation_id = %v", gotBody["conversation_id"])
	}
	if gotBody["question_excerpt"] != "這關怎麼打？" || gotBody["turn_ms"] != float64(1234) {
		t.Fatalf("forward body = %v", gotBody)
	}
	if tools, ok := gotBody["tools"].([]any); !ok || len(tools) != 2 || tools[0] != "tos_get_card" || tools[1] != "tos_counters" {
		t.Fatalf("forward tools = %v, want the turn's tool names", gotBody["tools"])
	}
	stored, err := st.GatewayFeedbackByID(ctx, row.ShortID)
	if err != nil || stored.ForwardedAt.IsZero() || stored.ForwardError != "" {
		t.Fatalf("after forward: %+v err=%v", stored, err)
	}

	// A regrade resets the bookkeeping, so a refused re-forward records the
	// error and leaves forwarded_at unset (the current rating never reached
	// tos-mcpd).
	failFeedback.Store(true)
	rerated, err := st.RateGatewayFeedback(ctx, row.ShortID, row.Platform, row.ChatID, row.UserID, -1, "")
	if err != nil {
		t.Fatalf("regrade: %v", err)
	}
	a.forwardFeedback(ctx, rerated.ShortID)
	stored, err = st.GatewayFeedbackByID(ctx, row.ShortID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if stored.ForwardError == "" || !stored.ForwardedAt.IsZero() {
		t.Fatalf("failed forward = %+v, want error with no forwarded_at", stored)
	}

	// A forward always posts the row's current rating: even a call issued for
	// an older click after a regrade re-reads the row and sends the newer value.
	failFeedback.Store(false)
	current, err := st.RateGatewayFeedback(ctx, row.ShortID, row.Platform, row.ChatID, row.UserID, 1, "")
	if err != nil {
		t.Fatalf("re-rate: %v", err)
	}
	gotBody = nil
	a.forwardFeedback(ctx, current.ShortID)
	if gotBody["rating"] != float64(1) {
		t.Fatalf("forward body rating = %v, want the current 1", gotBody["rating"])
	}
	stored, err = st.GatewayFeedbackByID(ctx, row.ShortID)
	if err != nil || stored.ForwardedAt.IsZero() || stored.ForwardError != "" {
		t.Fatalf("after current-generation forward: %+v err=%v", stored, err)
	}
}

// TestForwardFeedbackKeepsIdentityCacheClean pins that the forward's
// role-blind identity lookup never lands in the shared 60s cache: a cached
// answer computed without roles would misjudge the next turn's chat quota.
func TestForwardFeedbackKeepsIdentityCacheClean(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/identity":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"linked":true,"user":{"id":7,"username":"u","role":"user","status":"active"},"plan":"free","chat_daily_quota":0}`)
		case "/internal/feedback":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a, st := openFeedbackTestAdapter(t)
	a.cfg = config.DiscordConfig{TOSBaseURL: srv.URL}
	a.SetEnvLookup(func(name string) string {
		if name == tosDefaultInternalTokenEnv {
			return "test-token"
		}
		return ""
	})
	ctx := context.Background()
	row := feedbackRowFor("ab12cd34ef56a78b", "discord", Target{ChatID: "chan-1", UserID: "77"},
		FeedbackTurn{Question: "q"})
	if inserted, err := st.InsertGatewayFeedback(ctx, row); err != nil || !inserted {
		t.Fatalf("insert: inserted=%v err=%v", inserted, err)
	}
	if _, err := st.RateGatewayFeedback(ctx, row.ShortID, row.Platform, row.ChatID, row.UserID, 1, ""); err != nil {
		t.Fatalf("rate: %v", err)
	}

	a.forwardFeedback(ctx, row.ShortID)
	a.identityMu.Lock()
	_, cached := a.identities["77"]
	a.identityMu.Unlock()
	if cached {
		t.Fatal("role-blind forward lookup must not populate the shared identity cache")
	}
}

func TestShouldPromptFeedback(t *testing.T) {
	if !shouldPromptFeedback(nil, false, true) {
		t.Fatal("a delivered successful turn must prompt")
	}
	if shouldPromptFeedback(errors.New("boom"), false, true) {
		t.Fatal("a failed turn must not prompt")
	}
	if shouldPromptFeedback(nil, true, true) {
		t.Fatal("a gone-session reset must not prompt")
	}
	if shouldPromptFeedback(nil, false, false) {
		t.Fatal("an answer still waiting on an outbox retry must not prompt")
	}
}

func TestSendFeedbackPromptWithoutStoreIsNoop(t *testing.T) {
	a := &DiscordAdapter{}
	if err := a.SendFeedbackPrompt(context.Background(), Target{ChatID: "c", UserID: "u"}, FeedbackTurn{Question: "q"}); err != nil {
		t.Fatalf("nil store prompt err = %v, want nil", err)
	}
}

// fakeLiveLedger stands in for the Router so sendFinal's delivery reporting
// can be tested without a store or an adapter.
type fakeLiveLedger struct {
	enqueued  bool
	delivered bool
}

func (f *fakeLiveLedger) recordLive(context.Context, Target, string) int64 { return 0 }
func (f *fakeLiveLedger) closeLive(context.Context, int64, bool)           {}
func (f *fakeLiveLedger) deliverFinal(context.Context, Adapter, Target, string, string) (bool, bool) {
	return f.enqueued, f.delivered
}

func TestFinishReportsWhetherAnswerIsDelivered(t *testing.T) {
	cases := []struct {
		name      string
		delivered bool
		want      bool
	}{
		// The outbox enqueued the answer but its first attempt failed and a
		// retry is scheduled: the prompt must not claim the answer is there.
		{"pending outbox retry", false, false},
		{"delivered now", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			live := newLiveTurn(nil, nil, Target{Platform: "discord", ChatID: "chan-1"}, time.Second)
			live.ledger = &fakeLiveLedger{enqueued: true, delivered: tc.delivered}
			if got := live.finish(context.Background(), "答案", "", false, ""); got != tc.want {
				t.Fatalf("finish delivered = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestMaintenancePrunesOldFeedback pins the retention wiring: the gateway's
// maintenance pass removes prompt rows past gatewayFeedbackRetention and
// keeps fresh ones.
func TestMaintenancePrunesOldFeedback(t *testing.T) {
	f := newRouterFixture(t)
	ctx := context.Background()
	old := feedbackRowFor("oldrow", "discord", Target{ChatID: "c", UserID: "u"}, FeedbackTurn{Question: "q"})
	old.CreatedAt = time.Now().Add(-gatewayFeedbackRetention - time.Hour)
	if inserted, err := f.store.InsertGatewayFeedback(ctx, old); err != nil || !inserted {
		t.Fatalf("insert old: inserted=%v err=%v", inserted, err)
	}
	fresh := feedbackRowFor("freshrow", "discord", Target{ChatID: "c", UserID: "u"}, FeedbackTurn{Question: "q"})
	if inserted, err := f.store.InsertGatewayFeedback(ctx, fresh); err != nil || !inserted {
		t.Fatalf("insert fresh: inserted=%v err=%v", inserted, err)
	}

	f.router.maintainOutbox(ctx)

	if _, err := f.store.GatewayFeedbackByID(ctx, "oldrow"); !errors.Is(err, store.ErrGatewayFeedbackNotFound) {
		t.Fatalf("old feedback row survived maintenance: %v", err)
	}
	if _, err := f.store.GatewayFeedbackByID(ctx, "freshrow"); err != nil {
		t.Fatalf("fresh feedback row pruned: %v", err)
	}
}
