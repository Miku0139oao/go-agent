//go:build tos

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// checkupTestREST stands in for disgo's REST layer: it records the DMs and
// followups the adapter sends and answers interaction placeholder deletes.
type checkupTestREST struct {
	rest.Rest // unused endpoints; only the ones below are exercised

	mu        sync.Mutex
	dmChannel *discord.DMChannel
	dmErr     error
	dmCalls   int
	dmSent    []string // recipient user IDs, one per CreateDMChannel call
	sent      []discord.MessageCreate
	followups []discord.MessageCreate
	deletes   []string
}

func (f *checkupTestREST) CreateDMChannel(userID snowflake.ID, _ ...rest.RequestOpt) (*discord.DMChannel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dmCalls++
	if f.dmErr != nil {
		return nil, f.dmErr
	}
	f.dmSent = append(f.dmSent, userID.String())
	if f.dmChannel == nil {
		var ch discord.DMChannel
		if err := json.Unmarshal([]byte(`{"id":"555"}`), &ch); err != nil {
			return nil, err
		}
		f.dmChannel = &ch
	}
	return f.dmChannel, nil
}

func (f *checkupTestREST) CreateMessage(_ snowflake.ID, create discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, create)
	return &discord.Message{ID: 1}, nil
}

func (f *checkupTestREST) CreateFollowupMessage(_ snowflake.ID, _ string, create discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.followups = append(f.followups, create)
	return &discord.Message{ID: 2}, nil
}

func (f *checkupTestREST) DeleteInteractionResponse(_ snowflake.ID, token string, _ ...rest.RequestOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, token)
	return nil
}

// checkupResponder captures the immediate interaction responses.
type checkupResponder struct {
	mu       sync.Mutex
	types    []discord.InteractionResponseType
	messages []discord.MessageCreate
	modals   []discord.ModalCreate
}

func (r *checkupResponder) respond(typ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.types = append(r.types, typ)
	switch d := data.(type) {
	case discord.MessageCreate:
		r.messages = append(r.messages, d)
	case discord.ModalCreate:
		r.modals = append(r.modals, d)
	}
	return nil
}

func newCheckupTestAdapter(t *testing.T, baseURL string, fake *checkupTestREST) (*DiscordAdapter, *bot.Client) {
	t.Helper()
	client := &bot.Client{Rest: fake}
	a := NewDiscordAdapter(config.DiscordConfig{
		AllowedUserIDs:      []string{"42", "43"},
		PublicCommands:      true,
		TOSBaseURL:          baseURL,
		TOSInternalTokenEnv: "TEST_TOS_TOKEN",
		LoginURL:            "https://example.test/login",
	}, "token")
	a.SetEnvLookup(func(name string) string {
		if name == "TEST_TOS_TOKEN" {
			return "secret"
		}
		return ""
	})
	a.botUserID = "999"
	a.dc = client
	return a, client
}

// modalSubmitPayload builds the JSON Discord sends when a user submits the
// /checkup bind modal in a DM.
func modalSubmitPayload(t *testing.T, userID, customID, uid, code string) []byte {
	t.Helper()
	payload := map[string]any{
		"id":             "901",
		"type":           5, // MODAL_SUBMIT
		"application_id": "77",
		"token":          "tok-901",
		"channel":        map[string]any{"id": "7777", "type": 1}, // DM
		"user":           map[string]any{"id": userID, "username": "alice"},
		"data": map[string]any{
			"custom_id": customID,
			"components": []map[string]any{
				{"type": 1, "components": []map[string]any{
					{"type": 4, "custom_id": "uid", "value": uid},
					{"type": 4, "custom_id": "code", "value": code},
				}},
			},
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal modal submit payload: %v", err)
	}
	return encoded
}

func newModalSubmitEvent(t *testing.T, client *bot.Client, payload []byte, respond events.InteractionResponderFunc) *events.ModalSubmitInteractionCreate {
	t.Helper()
	interaction, err := discord.UnmarshalInteraction(payload)
	if err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}
	modal, ok := interaction.(discord.ModalSubmitInteraction)
	if !ok {
		t.Fatalf("interaction parsed as %T, want ModalSubmitInteraction", interaction)
	}
	return &events.ModalSubmitInteractionCreate{
		GenericEvent:           events.NewGenericEvent(client, 0, 0),
		ModalSubmitInteraction: modal,
		Respond:                respond,
	}
}

func TestCheckupSlashStatus(t *testing.T) {
	var sawToken string
	var sawBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/discord/checkup" {
			t.Errorf("path = %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		sawToken = r.Header.Get("X-Internal-Token")
		_ = json.NewDecoder(r.Body).Decode(&sawBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"linked": true,
			"checkup": map[string]any{
				"bound":           true,
				"uid":             123456,
				"state":           "ok",
				"last_sync":       "2026-12-17T10:05:00Z",
				"code_saved":      true,
				"code_expires_at": "2026-01-15T00:00:00Z",
			},
		})
	}))
	defer srv.Close()

	fake := &checkupTestREST{}
	a, client := newCheckupTestAdapter(t, srv.URL, fake)
	rec := &checkupResponder{}
	event := newSlashCommandEvent(t, client, slashInteractionPayload(t, "42", "checkup", nil), rec.respond)
	a.handleApplicationCommand(context.Background(), event, nil, 0)

	if sawToken != "secret" {
		t.Fatalf("internal token = %q", sawToken)
	}
	if sawBody["discord_id"] != "42" || sawBody["action"] != "status" {
		t.Fatalf("request body = %v", sawBody)
	}
	rec.mu.Lock()
	types := append([]discord.InteractionResponseType(nil), rec.types...)
	rec.mu.Unlock()
	if len(types) != 1 || types[0] != discord.InteractionResponseTypeDeferredCreateMessage {
		t.Fatalf("responses = %v, want one deferred ephemeral", types)
	}
	fake.mu.Lock()
	followups := append([]discord.MessageCreate(nil), fake.followups...)
	deletes := append([]string(nil), fake.deletes...)
	fake.mu.Unlock()
	if len(followups) != 1 {
		t.Fatalf("followups = %d, want 1", len(followups))
	}
	content := followups[0].Content
	for _, want := range []string{
		"UID：`123456`",
		"狀態：正常",
		"保存的活動驗證碼：已保存（至 2026-01-15 08:00（台灣時間））",
		"上次同步：2026-12-17 18:05（台灣時間）",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("status reply missing %q:\n%s", want, content)
		}
	}
	if !followups[0].Flags.Has(discord.MessageFlagEphemeral) {
		t.Fatal("status followup must be ephemeral")
	}
	if len(deletes) != 1 || deletes[0] != "tok-900" {
		t.Fatalf("placeholder deletes = %v", deletes)
	}
}

func TestCheckupSlashUpdateOpensModal(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	fake := &checkupTestREST{}
	a, client := newCheckupTestAdapter(t, srv.URL, fake)
	rec := &checkupResponder{}
	event := newSlashCommandEvent(t, client, slashInteractionPayload(t, "42", "checkup", map[string]string{"action": "update"}), rec.respond)
	a.handleApplicationCommand(context.Background(), event, nil, 0)

	if calls != 0 {
		t.Fatalf("update opened the modal with %d network call(s), want 0", calls)
	}
	rec.mu.Lock()
	modals := append([]discord.ModalCreate(nil), rec.modals...)
	rec.mu.Unlock()
	if len(modals) != 1 {
		t.Fatalf("modal responses = %d, want 1", len(modals))
	}
	modal := modals[0]
	if modal.CustomID != tosCheckupModalID {
		t.Fatalf("modal custom_id = %q, want %q", modal.CustomID, tosCheckupModalID)
	}
	if len(modal.Components) != 2 {
		t.Fatalf("modal components = %d, want 2 labels", len(modal.Components))
	}
	uidLabel, ok := modal.Components[0].(discord.LabelComponent)
	if !ok {
		t.Fatalf("component[0] = %T, want LabelComponent", modal.Components[0])
	}
	uidInput, ok := uidLabel.Component.(discord.TextInputComponent)
	if !ok || uidInput.CustomID != "uid" || !uidInput.Required {
		t.Fatalf("uid input = %+v", uidLabel.Component)
	}
	codeLabel, ok := modal.Components[1].(discord.LabelComponent)
	if !ok {
		t.Fatalf("component[1] = %T, want LabelComponent", modal.Components[1])
	}
	codeInput, ok := codeLabel.Component.(discord.TextInputComponent)
	if !ok || codeInput.CustomID != "code" || !codeInput.Required {
		t.Fatalf("code input = %+v", codeLabel.Component)
	}
	if !strings.Contains(codeLabel.Label, "30 天") || !strings.Contains(codeLabel.Label, "同意") {
		t.Fatalf("consent wording missing from the code label: %q", codeLabel.Label)
	}
}

func TestCheckupSlashNotLinked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"linked": false})
	}))
	defer srv.Close()

	fake := &checkupTestREST{}
	a, client := newCheckupTestAdapter(t, srv.URL, fake)
	rec := &checkupResponder{}
	event := newSlashCommandEvent(t, client, slashInteractionPayload(t, "42", "checkup", map[string]string{"action": "status"}), rec.respond)
	a.handleApplicationCommand(context.Background(), event, nil, 0)

	fake.mu.Lock()
	followups := append([]discord.MessageCreate(nil), fake.followups...)
	fake.mu.Unlock()
	if len(followups) != 1 {
		t.Fatalf("followups = %d, want 1", len(followups))
	}
	if !strings.Contains(followups[0].Content, "尚未連結") || !strings.Contains(followups[0].Content, "https://example.test/login") {
		t.Fatalf("not-linked reply = %q", followups[0].Content)
	}
}

func TestCheckupModalSubmitBinds(t *testing.T) {
	var sawBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/discord/checkup" {
			t.Errorf("path = %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&sawBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"linked":  true,
			"warning": "綁定成功，但背包匯入失敗；系統會在下次同步時自動重試。",
			"checkup": map[string]any{
				"bound":           true,
				"uid":             123456,
				"state":           "ok",
				"last_sync":       "2026-12-17T10:05:00Z",
				"code_saved":      true,
				"code_expires_at": "2026-01-15T00:00:00Z",
			},
		})
	}))
	defer srv.Close()

	fake := &checkupTestREST{}
	a, client := newCheckupTestAdapter(t, srv.URL, fake)
	rec := &checkupResponder{}
	event := newModalSubmitEvent(t, client, modalSubmitPayload(t, "42", tosCheckupModalID, "123456", "CODE-FRESH-1234"), rec.respond)
	a.onModalSubmit(event)

	if sawBody["discord_id"] != "42" || sawBody["action"] != "bind" {
		t.Fatalf("request body = %v", sawBody)
	}
	if sawBody["uid"] != "123456" || sawBody["code"] != "CODE-FRESH-1234" || sawBody["consent"] != true {
		t.Fatalf("bind body = %v, want uid + code + consent=true", sawBody)
	}
	rec.mu.Lock()
	types := append([]discord.InteractionResponseType(nil), rec.types...)
	rec.mu.Unlock()
	if len(types) != 1 || types[0] != discord.InteractionResponseTypeDeferredCreateMessage {
		t.Fatalf("responses = %v, want one deferred ephemeral", types)
	}
	fake.mu.Lock()
	followups := append([]discord.MessageCreate(nil), fake.followups...)
	deletes := append([]string(nil), fake.deletes...)
	fake.mu.Unlock()
	if len(followups) != 1 {
		t.Fatalf("followups = %d, want 1", len(followups))
	}
	content := followups[0].Content
	if !strings.Contains(content, "已更新健檢中心綁定") || !strings.Contains(content, "UID：`123456`") {
		t.Fatalf("bind reply = %q", content)
	}
	if !strings.Contains(content, "背包匯入失敗") {
		t.Fatalf("import warning missing from reply: %q", content)
	}
	if strings.Contains(content, "CODE-FRESH-1234") {
		t.Fatal("bind reply echoed the activity code")
	}
	if !followups[0].Flags.Has(discord.MessageFlagEphemeral) {
		t.Fatal("bind followup must be ephemeral")
	}
	if len(deletes) != 1 || deletes[0] != "tok-901" {
		t.Fatalf("placeholder deletes = %v", deletes)
	}
}

func TestCheckupModalSubmitRejectsBadUID(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	fake := &checkupTestREST{}
	a, client := newCheckupTestAdapter(t, srv.URL, fake)
	rec := &checkupResponder{}
	event := newModalSubmitEvent(t, client, modalSubmitPayload(t, "42", tosCheckupModalID, "not-a-uid", "CODE-FRESH-1234"), rec.respond)
	a.onModalSubmit(event)

	if calls != 0 {
		t.Fatalf("bad UID reached the server (%d calls)", calls)
	}
	fake.mu.Lock()
	followups := append([]discord.MessageCreate(nil), fake.followups...)
	fake.mu.Unlock()
	if len(followups) != 1 || !strings.Contains(followups[0].Content, "UID 需為正整數") {
		t.Fatalf("followups = %+v", followups)
	}
}

func TestCheckupModalIgnoresForeignCustomID(t *testing.T) {
	fake := &checkupTestREST{}
	a, client := newCheckupTestAdapter(t, "http://127.0.0.1:1", fake)
	rec := &checkupResponder{}
	event := newModalSubmitEvent(t, client, modalSubmitPayload(t, "42", "other_modal", "1", "x"), rec.respond)
	a.onModalSubmit(event)

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.types) != 0 {
		t.Fatalf("foreign modal answered: %v", rec.types)
	}
}

func TestCheckupNotifyDMsAndMarksNotified(t *testing.T) {
	var notified []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/checkup-pending":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"user_id": 7, "discord_id": "42", "uid": 123456, "last_error": "驗證碼已失效，請重新輸入"},
					{"user_id": 8, "discord_id": "43", "uid": 0},
				},
			})
		case "/internal/discord/checkup-notified":
			var body struct {
				UserIDs []int64 `json:"user_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			notified = body.UserIDs
			_ = json.NewEncoder(w).Encode(map[string]any{"updated": len(body.UserIDs)})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fake := &checkupTestREST{}
	a, _ := newCheckupTestAdapter(t, srv.URL, fake)
	st := newCheckupNotifierState()
	a.checkupNotifyOnce(context.Background(), st)

	fake.mu.Lock()
	sent := append([]discord.MessageCreate(nil), fake.sent...)
	dmSent := append([]string(nil), fake.dmSent...)
	fake.mu.Unlock()
	if len(dmSent) != 2 || dmSent[0] != "42" || dmSent[1] != "43" {
		t.Fatalf("DM recipients = %v, want [42 43]", dmSent)
	}
	if len(sent) != 2 {
		t.Fatalf("sent messages = %d, want 2", len(sent))
	}
	for _, want := range []string{"健檢中心綁定（UID 123456）已失效", "/checkup action:update"} {
		if !strings.Contains(sent[0].Content, want) {
			t.Fatalf("expiry DM missing %q:\n%s", want, sent[0].Content)
		}
	}
	if !strings.Contains(sent[1].Content, "UID 未知") {
		t.Fatalf("unknown UID DM = %q", sent[1].Content)
	}
	if len(notified) != 2 || notified[0] != 7 || notified[1] != 8 {
		t.Fatalf("notified user_ids = %v, want [7 8]", notified)
	}
}

func TestCheckupNotifyDMSFailureBacksOff(t *testing.T) {
	var pendingCalls, notifiedCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/checkup-pending":
			pendingCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"user_id": 7, "discord_id": "42", "uid": 123456}},
			})
		case "/internal/discord/checkup-notified":
			notifiedCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"updated": 0})
		}
	}))
	defer srv.Close()

	fake := &checkupTestREST{dmErr: errors.New("cannot send messages to this user")}
	a, _ := newCheckupTestAdapter(t, srv.URL, fake)
	st := newCheckupNotifierState()
	a.checkupNotifyOnce(context.Background(), st)

	fake.mu.Lock()
	dmCalls := fake.dmCalls
	fake.mu.Unlock()
	if dmCalls != 1 {
		t.Fatalf("DM attempts = %d, want 1", dmCalls)
	}
	if notifiedCalls != 0 {
		t.Fatalf("failed DM was marked notified (%d calls)", notifiedCalls)
	}
	until, ok := st.dmFailed["42"]
	if !ok || until.Before(time.Now()) {
		t.Fatalf("backoff entry = %v %v, want a future deadline", until, ok)
	}
	if until.Sub(time.Now()) > tosCheckupDMRetryDelay+time.Minute {
		t.Fatalf("initial backoff = %v, want about %v", until.Sub(time.Now()), tosCheckupDMRetryDelay)
	}

	// The next tick inside the backoff window skips the DM entirely.
	a.checkupNotifyOnce(context.Background(), st)
	fake.mu.Lock()
	dmCalls = fake.dmCalls
	fake.mu.Unlock()
	if dmCalls != 1 {
		t.Fatalf("DM retried inside the backoff window (%d attempts)", dmCalls)
	}

	// Once the deadline passes the user is tried again, with a longer backoff.
	st.dmFailed["42"] = time.Now().Add(-time.Second)
	a.checkupNotifyOnce(context.Background(), st)
	fake.mu.Lock()
	dmCalls = fake.dmCalls
	fake.mu.Unlock()
	if dmCalls != 2 {
		t.Fatalf("DM attempts after backoff = %d, want 2", dmCalls)
	}
	if got := st.dmTries["42"]; got != 2 {
		t.Fatalf("dm tries = %d, want 2", got)
	}
	if until := st.dmFailed["42"]; until.Sub(time.Now()) < tosCheckupDMRetryDelay {
		t.Fatalf("second backoff = %v, want at least doubled", until.Sub(time.Now()))
	}
	if pendingCalls < 3 {
		t.Fatalf("pending calls = %d, want 3", pendingCalls)
	}
}

func TestCheckupNotifyPermanentDMFailureAcknowledged(t *testing.T) {
	var mu sync.Mutex
	acked := false
	var notified []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/checkup-pending":
			mu.Lock()
			done := acked
			mu.Unlock()
			items := []map[string]any{}
			if !done {
				items = append(items, map[string]any{"user_id": 7, "discord_id": "42", "uid": 123456})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case "/internal/discord/checkup-notified":
			var body struct {
				UserIDs []int64 `json:"user_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			notified = append(notified, body.UserIDs...)
			acked = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"updated": len(body.UserIDs)})
		}
	}))
	defer srv.Close()

	// A 50007 "Cannot send messages to this user" arrives wrapped by
	// DiscordSendDM; the notifier must recognise it as permanent.
	fake := &checkupTestREST{dmErr: &rest.Error{
		Code:     rest.JSONErrorCodeCannotSendMessagesToThisUser,
		Message:  "Cannot send messages to this user",
		Response: &http.Response{StatusCode: http.StatusForbidden},
	}}
	a, _ := newCheckupTestAdapter(t, srv.URL, fake)
	st := newCheckupNotifierState()
	a.checkupNotifyOnce(context.Background(), st)

	fake.mu.Lock()
	dmCalls := fake.dmCalls
	fake.mu.Unlock()
	if dmCalls != 1 {
		t.Fatalf("DM attempts = %d, want 1", dmCalls)
	}
	mu.Lock()
	got := append([]int64(nil), notified...)
	mu.Unlock()
	if len(got) != 1 || got[0] != 7 {
		t.Fatalf("notified user_ids = %v, want [7]", got)
	}
	if len(st.ackPending) != 0 {
		t.Fatalf("ackPending not cleared: %v", st.ackPending)
	}
	if len(st.dmFailed) != 0 {
		t.Fatalf("permanent failure left backoff entry: %v", st.dmFailed)
	}

	// The acknowledged row is no longer pending on the next tick.
	a.checkupNotifyOnce(context.Background(), st)
	fake.mu.Lock()
	dmCalls = fake.dmCalls
	fake.mu.Unlock()
	if dmCalls != 1 {
		t.Fatalf("permanently failed DM retried (%d attempts)", dmCalls)
	}
}

func TestCheckupNotifyTransientFailureGivesUpAfterMaxAttempts(t *testing.T) {
	var mu sync.Mutex
	acked := false
	var notified []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/checkup-pending":
			mu.Lock()
			done := acked
			mu.Unlock()
			items := []map[string]any{}
			if !done {
				items = append(items, map[string]any{"user_id": 7, "discord_id": "42", "uid": 123456})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case "/internal/discord/checkup-notified":
			var body struct {
				UserIDs []int64 `json:"user_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			notified = append(notified, body.UserIDs...)
			acked = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"updated": len(body.UserIDs)})
		}
	}))
	defer srv.Close()

	fake := &checkupTestREST{dmErr: errors.New("discord 503 temporary outage")}
	a, _ := newCheckupTestAdapter(t, srv.URL, fake)
	st := newCheckupNotifierState()
	st.dmTries["42"] = tosCheckupDMMaxAttempts - 1
	a.checkupNotifyOnce(context.Background(), st)

	mu.Lock()
	got := append([]int64(nil), notified...)
	mu.Unlock()
	if len(got) != 1 || got[0] != 7 {
		t.Fatalf("notified user_ids after max attempts = %v, want [7]", got)
	}
	if _, bad := st.dmFailed["42"]; bad {
		t.Fatal("gave-up recipient still has a backoff entry")
	}
	if _, bad := st.dmTries["42"]; bad {
		t.Fatal("gave-up recipient still has an attempt counter")
	}
}

func TestCheckupNotifyAckFailureDoesNotDuplicateDM(t *testing.T) {
	var mu sync.Mutex
	ackCalls := 0
	var ackIDs [][]int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/checkup-pending":
			// The server keeps returning the row until it receives the ack.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"user_id": 7, "discord_id": "42", "uid": 123456}},
			})
		case "/internal/discord/checkup-notified":
			var body struct {
				UserIDs []int64 `json:"user_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			ackCalls++
			n := ackCalls
			ackIDs = append(ackIDs, body.UserIDs)
			mu.Unlock()
			if n == 1 {
				http.Error(w, `{"message":"記錄失敗"}`, http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"updated": len(body.UserIDs)})
		}
	}))
	defer srv.Close()

	fake := &checkupTestREST{}
	a, _ := newCheckupTestAdapter(t, srv.URL, fake)
	st := newCheckupNotifierState()
	a.checkupNotifyOnce(context.Background(), st)

	mu.Lock()
	first := ackCalls
	mu.Unlock()
	if first != 1 {
		t.Fatalf("ack calls after first tick = %d, want 1", first)
	}
	if !st.ackPending[7] {
		t.Fatal("failed ack was not remembered in ackPending")
	}

	// Second tick: the pending row is still returned, but the DM went out
	// already, so only the ack is retried.
	a.checkupNotifyOnce(context.Background(), st)
	fake.mu.Lock()
	dmSent := append([]string(nil), fake.dmSent...)
	fake.mu.Unlock()
	if len(dmSent) != 1 {
		t.Fatalf("DM recipients = %v, want the DM sent exactly once", dmSent)
	}
	mu.Lock()
	calls := ackCalls
	ids := append([][]int64(nil), ackIDs...)
	mu.Unlock()
	if calls != 2 {
		t.Fatalf("ack calls after second tick = %d, want 2", calls)
	}
	if len(ids[1]) != 1 || ids[1][0] != 7 {
		t.Fatalf("retried ack user_ids = %v, want [7]", ids[1])
	}
	if len(st.ackPending) != 0 {
		t.Fatalf("ackPending not cleared after successful ack: %v", st.ackPending)
	}
}

func TestCheckupNotifierRequiresPublicCommands(t *testing.T) {
	fake := &checkupTestREST{}
	a, _ := newCheckupTestAdapter(t, "http://127.0.0.1:18080", fake)
	if !a.checkupNotifierEnabled() {
		t.Fatal("notifier disabled with public commands on and bridge configured")
	}
	a.cfg.PublicCommands = false
	if a.checkupNotifierEnabled() {
		t.Fatal("notifier enabled in operator mode (public_commands off): /checkup is not registered there")
	}
	a.cfg.PublicCommands = true
	a.cfg.TOSBaseURL = ""
	if a.checkupNotifierEnabled() {
		t.Fatal("notifier enabled without tos_base_url")
	}
}

func TestCheckupBindTimeoutExceedsServerBudget(t *testing.T) {
	if tosCheckupBindTimeout <= 60*time.Second {
		t.Fatalf("tosCheckupBindTimeout = %v, must exceed tos-mcpd's 60s bind budget", tosCheckupBindTimeout)
	}
}

func TestCheckupInternalPostHidesTransportError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	base := srv.URL
	srv.Close()

	fake := &checkupTestREST{}
	a, _ := newCheckupTestAdapter(t, base, fake)
	_, err := a.tosCheckupCall(context.Background(), "42", "status", "", "", false, time.Second)
	if err == nil {
		t.Fatal("expected a transport error from the closed test server")
	}
	msg := err.Error()
	if strings.Contains(msg, "127.0.0.1") || strings.Contains(msg, "/internal/") {
		t.Fatalf("transport error leaked the internal endpoint: %q", msg)
	}
	if !strings.Contains(msg, "暫時無法使用") {
		t.Fatalf("transport error = %q, want the user-facing message", msg)
	}
}

func TestCheckupInternalPostRefusesRedirects(t *testing.T) {
	var hit atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Store(true)
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL+"/stolen")
		w.WriteHeader(http.StatusFound)
	}))
	defer redir.Close()

	fake := &checkupTestREST{}
	a, _ := newCheckupTestAdapter(t, redir.URL, fake)
	_, err := a.tosCheckupCall(context.Background(), "42", "status", "", "", false, time.Second)
	if err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("redirect error = %v, want HTTP 302", err)
	}
	if hit.Load() {
		t.Fatal("internal token request followed the redirect to another host")
	}
}

func TestCheckupSummaryUnboundAndSavedCode(t *testing.T) {
	if got := tosCheckupSummary(&tosCheckupWire{}); !strings.Contains(got, "尚未綁定") {
		t.Fatalf("unbound summary = %q", got)
	}
	var w tosCheckupWire
	w.Checkup.Bound = true
	w.Checkup.UID = 99
	w.Checkup.State = "expired"
	w.Checkup.LastError = "驗證碼已失效，請重新輸入"
	w.Checkup.CodeSaved = false
	got := tosCheckupSummary(&w)
	for _, want := range []string{"UID：`99`", "狀態：已失效", "保存的活動驗證碼：未保存", "最近錯誤：驗證碼已失效，請重新輸入"} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q:\n%s", want, got)
		}
	}
	if tosCheckupTime("2026-01-15T00:00:00Z") != "2026-01-15 08:00（台灣時間）" {
		t.Fatalf("tosCheckupTime = %q", tosCheckupTime("2026-01-15T00:00:00Z"))
	}
	if tosCheckupTime("not a time") != "not a time" {
		t.Fatalf("tosCheckupTime fallback = %q", tosCheckupTime("not a time"))
	}
}
