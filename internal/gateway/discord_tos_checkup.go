//go:build tos

// /checkup and the checkup expiry DM notifier.
//
//   - /checkup (action=status, the default) replies ephemerally with the
//     caller's tos-ai.app checkup-center binding state.
//   - /checkup action=update opens a modal only the user and the bot can see;
//     the form is never sent to the model. Submitting it is the explicit
//     consent to store the activity code encrypted for up to 30 days.
//   - The notifier polls tos-mcpd for expired bindings that have not been
//     announced yet, DMs each linked Discord user once, and reports the
//     handled user IDs back. It only runs when public_commands is on (the DM
//     points at /checkup). Transient DM failures back off exponentially and
//     recipients that permanently cannot be messaged are acknowledged and
//     skipped so they cannot fill the server's pending window.
//
// The activity code is forwarded straight to tos-mcpd's internal endpoint; it
// is never logged, echoed in a reply, or persisted by the gateway.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
)

const (
	// tosCheckupModalID is the custom_id of the bind form opened by
	// /checkup action:update.
	tosCheckupModalID = "tos_checkup_bind"
	// tosCheckupStatusTimeout bounds one status round trip; the bind call
	// logs in to the checkup center upstream, so it gets the longer budget.
	tosCheckupStatusTimeout = 10 * time.Second
	// tosCheckupBindTimeout must exceed tos-mcpd's 60s bind budget (login and
	// import can each take up to 30s), so the server finishes and returns its
	// import warning before the gateway gives up.
	tosCheckupBindTimeout = 75 * time.Second
	// tosCheckupPollInterval is how often the DM notifier asks tos-mcpd for
	// expired bindings awaiting a notification.
	tosCheckupPollInterval = 3 * time.Minute
	// tosCheckupDMRetryDelay is the initial delay before a failed DM (closed
	// DMs, etc.) is tried again; each further failure doubles it up to
	// tosCheckupDMMaxRetryDelay.
	tosCheckupDMRetryDelay    = time.Hour
	tosCheckupDMMaxRetryDelay = 24 * time.Hour
	// tosCheckupDMMaxAttempts is how many failed DM attempts a recipient gets
	// before the notifier acknowledges the row anyway and stops retrying, so
	// a permanently unreachable recipient cannot hold one of the server's 100
	// pending slots forever.
	tosCheckupDMMaxAttempts = 8
)

// taipeiZone renders timestamps for the zh-TW audience; the API returns UTC
// RFC3339 values.
var taipeiZone = time.FixedZone("UTC+8", 8*60*60)

// tosInternalHTTPClient refuses redirects so the X-Internal-Token header (and
// a 307/308 body) can never be replayed to a Location host; matches
// feedbackHTTPClient.
var tosInternalHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// tosCheckupWire mirrors the /internal/discord/checkup response: the linked
// flag, the optional import warning and the account checkup DTO.
type tosCheckupWire struct {
	Linked  bool   `json:"linked"`
	Warning string `json:"warning"`
	Checkup struct {
		Bound        bool   `json:"bound"`
		UID          int64  `json:"uid"`
		State        string `json:"state"`
		LastError    string `json:"last_error"`
		BoundAt      string `json:"bound_at"`
		LastSync     string `json:"last_sync"`
		Nickname     string `json:"nickname"`
		CardCount    int    `json:"card_count"`
		CopyCount    int    `json:"copy_count"`
		LevelMax     int    `json:"level_max"`
		CardsUpdated string `json:"cards_updated"`
		NeedsSync    bool   `json:"needs_sync"`
		CodeSaved    bool   `json:"code_saved"`
		CodeExpires  string `json:"code_expires_at"`
	} `json:"checkup"`
}

// tosCheckupPendingItem mirrors one row of /internal/discord/checkup-pending.
type tosCheckupPendingItem struct {
	UserID     int64  `json:"user_id"`
	DiscordID  string `json:"discord_id"`
	UID        int64  `json:"uid"`
	LastError  string `json:"last_error"`
	LastSyncAt string `json:"last_sync_at"`
}

// startTOSBackground launches the TOS-only background loops after the
// gateway is open. The goroutine stops when ctx is canceled; Start's deferred
// wg.Wait waits for it.
func (a *DiscordAdapter) startTOSBackground(ctx context.Context) {
	if a == nil || ctx == nil {
		return
	}
	if a.checkupNotifierEnabled() {
		a.wg.Add(2)
		go func() {
			defer a.wg.Done()
			a.checkupNotifyLoop(ctx)
		}()
		go func() {
			defer a.wg.Done()
			a.noteReviewNotifyLoop(ctx)
		}()
	}
	if a.linkedRoleSyncEnabled() {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			a.linkedRoleSyncLoop(ctx)
		}()
	}
}

// checkupNotifierEnabled reports whether the expiry DM notifier should run.
// Besides the TOS internal bridge it needs the public command set: the DM
// tells users to run /checkup, which is only registered and routed when
// public_commands is on (operator mode strips it).
func (a *DiscordAdapter) checkupNotifierEnabled() bool {
	if a == nil || !a.cfg.PublicCommands {
		return false
	}
	return strings.TrimSpace(a.cfg.TOSBaseURL) != "" && a.tosInternalToken() != ""
}

// checkupNotifierState is the notifier's in-memory bookkeeping. Only the
// checkupNotifyLoop goroutine touches it.
type checkupNotifierState struct {
	// dmFailed maps a Discord user ID to the earliest next DM attempt after a
	// transient failure; dmTries counts consecutive failures for the backoff.
	dmFailed map[string]time.Time
	dmTries  map[string]int
	// ackPending holds site user IDs that were already handled (DM delivered
	// or recipient permanently undeliverable) but whose /checkup-notified
	// report has not succeeded yet, so a failed report never re-sends a DM.
	ackPending map[int64]bool
}

func newCheckupNotifierState() *checkupNotifierState {
	return &checkupNotifierState{
		dmFailed:   make(map[string]time.Time),
		dmTries:    make(map[string]int),
		ackPending: make(map[int64]bool),
	}
}

// checkupNotifyLoop polls for expired checkup bindings and DMs their owners.
func (a *DiscordAdapter) checkupNotifyLoop(ctx context.Context) {
	st := newCheckupNotifierState()
	ticker := time.NewTicker(tosCheckupPollInterval)
	defer ticker.Stop()
	for {
		a.checkupNotifyOnce(ctx, st)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// checkupNotifyOnce runs one poll→DM→acknowledge pass.
func (a *DiscordAdapter) checkupNotifyOnce(ctx context.Context, st *checkupNotifierState) {
	if ctx.Err() != nil || st == nil {
		return
	}
	items, err := a.tosCheckupPending(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logf("discord: checkup notify: pending: %v", err)
		}
		return
	}
	now := time.Now()
	delivered, skipped, deferred := 0, 0, 0
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		if st.ackPending[item.UserID] {
			continue
		}
		if until, bad := st.dmFailed[item.DiscordID]; bad && now.Before(until) {
			deferred++
			continue
		}
		if _, err := a.DiscordSendDM(ctx, item.DiscordID, tosCheckupExpiredDM(item)); err != nil {
			tries := st.dmTries[item.DiscordID] + 1
			st.dmTries[item.DiscordID] = tries
			// Recipients who blocked the bot, left every shared guild or
			// deleted their account fail forever, and so do recipients
			// Discord keeps refusing. Give up and acknowledge the row so it
			// cannot occupy one of the server's 100 pending slots for good.
			if checkupDMPermanentFailure(err) || tries >= tosCheckupDMMaxAttempts {
				a.logf("discord: checkup notify: 無法私訊 %s（嘗試 %d 次），略過：%v", item.DiscordID, tries, err)
				delete(st.dmFailed, item.DiscordID)
				delete(st.dmTries, item.DiscordID)
				st.ackPending[item.UserID] = true
				skipped++
				continue
			}
			delay := tosCheckupDMRetryDelay << (tries - 1)
			if delay > tosCheckupDMMaxRetryDelay || delay <= 0 {
				delay = tosCheckupDMMaxRetryDelay
			}
			a.logf("discord: checkup notify: DM to %s failed (attempt %d): %v", item.DiscordID, tries, err)
			st.dmFailed[item.DiscordID] = now.Add(delay)
			deferred++
			continue
		}
		delete(st.dmFailed, item.DiscordID)
		delete(st.dmTries, item.DiscordID)
		st.ackPending[item.UserID] = true
		delivered++
	}
	if deferred > 0 {
		a.logf("discord: checkup notify: %d 位待通知使用者暫時無法私訊，稍後重試", deferred)
	}
	a.flushCheckupAcks(ctx, st, delivered, skipped)
}

// flushCheckupAcks reports every handled user ID to tos-mcpd. The report uses
// a detached context so a shutdown mid-batch still records the DMs that went
// out, and failed IDs stay in ackPending (skipping their DM next tick) until
// the report succeeds.
func (a *DiscordAdapter) flushCheckupAcks(ctx context.Context, st *checkupNotifierState, delivered, skipped int) {
	if len(st.ackPending) == 0 {
		return
	}
	ids := make([]int64, 0, len(st.ackPending))
	for id := range st.ackPending {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(nonNilCtx(ctx)), tosCheckupStatusTimeout)
	defer cancel()
	if err := a.tosCheckupNotified(ackCtx, ids); err != nil {
		a.logf("discord: checkup notify: mark notified: %v（將在下次輪詢重試，不重複私訊）", err)
		return
	}
	for _, id := range ids {
		delete(st.ackPending, id)
	}
	a.logf("discord: checkup notify: 已處理 %d 位綁定失效的使用者（本次私訊 %d、無法私訊 %d）", len(ids), delivered, skipped)
}

// checkupDMPermanentFailure reports whether a DM error will never succeed on
// retry: the recipient blocked the bot, disabled server DMs, shares no guild
// with the bot any more or no longer exists.
func checkupDMPermanentFailure(err error) bool {
	var restErr *rest.Error
	if !errors.As(err, &restErr) {
		return false
	}
	switch restErr.Code {
	case rest.JSONErrorCodeCannotSendMessagesToThisUser,
		rest.JSONErrorCodeCannotSendMessagesToThisUserDueToHavingNoMutualGuilds,
		rest.JSONErrorCodeMissingAccess,
		rest.JSONErrorCodeUnknownUser,
		rest.JSONErrorCodeUnknownChannel:
		return true
	}
	return restErr.Response != nil && restErr.Response.StatusCode == http.StatusForbidden
}

// tosCheckupExpiredDM is the private message sent once when a checkup
// binding expires.
func tosCheckupExpiredDM(item tosCheckupPendingItem) string {
	uid := "未知"
	if item.UID > 0 {
		uid = strconv.FormatInt(item.UID, 10)
	}
	return fmt.Sprintf("🔔 你的 tos-ai.app 健檢中心綁定（UID %s）已失效：活動驗證碼可能已過期或被更換。\n"+
		"請在 Discord 輸入 `/checkup action:update` 更新活動驗證碼，或到網站帳號中心重新綁定。", uid)
}

// handleTOSCheckup answers /checkup. action=update opens the bind modal
// immediately (Discord wants the modal response within 3 seconds); the default
// status action answers ephemerally with the current binding state.
func (a *DiscordAdapter) handleTOSCheckup(ctx context.Context, e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	if e == nil {
		return
	}
	ctx = nonNilCtx(ctx)
	userID := e.User().ID.String()
	action := strings.ToLower(slashOptionString(data, "action"))
	if action == "update" || action == "bind" {
		// The consent wording lives on the modal's code field: the modal is
		// visible only to the user and the bot, and submitting it is the
		// explicit agreement to store the code encrypted for up to 30 days.
		modal := discord.NewModalCreate(tosCheckupModalID, "更新健檢中心綁定").
			AddLabel("遊戲 UID", discord.TextInputComponent{
				CustomID:    "uid",
				Style:       discord.TextInputStyleShort,
				Required:    true,
				Placeholder: "例：123456789",
				MaxLength:   20,
			}).
			AddLabel("活動驗證碼（送出即同意加密保存最多 30 天，可隨時清除）", discord.TextInputComponent{
				CustomID:    "code",
				Style:       discord.TextInputStyleShort,
				Required:    true,
				Placeholder: "遊戲內取得的活動驗證碼（通常每月 1 日更新）",
				MaxLength:   128,
			})
		if err := e.Modal(modal, rest.WithCtx(ctx)); err != nil {
			a.logf("discord: open /checkup modal: %v", err)
		}
		return
	}
	if action != "" && action != "status" {
		_ = e.CreateMessage(discord.NewMessageCreate().
			WithContent("未知的 action；請使用 status 或 update。").
			WithEphemeral(true), rest.WithCtx(ctx))
		return
	}
	if err := e.DeferCreateMessage(true, rest.WithCtx(ctx)); err != nil {
		a.logf("discord: defer /checkup: %v", err)
	}
	defer a.deleteInteractionPlaceholder(ctx, e)
	resp, err := a.tosCheckupCall(ctx, userID, "status", "", "", false, tosCheckupStatusTimeout)
	if err != nil {
		a.followupNotice(ctx, e, "查詢失敗："+err.Error(), true)
		return
	}
	if !resp.Linked {
		a.followupNotice(ctx, e, tosCheckupNotLinkedNote(a.cfg.LoginURL), true)
		return
	}
	a.followupNotice(ctx, e, tosCheckupSummary(resp), true)
}

// onModalSubmit answers modal submissions (the /checkup bind form). Like the
// other interaction handlers it runs off disgo's gateway read loop.
func (a *DiscordAdapter) onModalSubmit(e *events.ModalSubmitInteractionCreate) {
	if e == nil || e.Data.CustomID != tosCheckupModalID {
		return
	}
	a.mu.Lock()
	ctx := a.runCtx
	started := a.started
	if started {
		a.wg.Add(1)
	}
	a.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	if !started {
		a.handleCheckupModal(ctx, e)
		return
	}
	go func() {
		defer a.wg.Done()
		a.handleCheckupModal(ctx, e)
	}()
}

// handleCheckupModal validates the submitted form and forwards it to
// tos-mcpd's /internal/discord/checkup action=bind with consent=true. The form
// being submitted is the consent: the modal's code field states the storage
// purpose and the 30-day limit.
func (a *DiscordAdapter) handleCheckupModal(ctx context.Context, e *events.ModalSubmitInteractionCreate) {
	ctx = nonNilCtx(ctx)
	userID := e.User().ID.String()
	uid := strings.TrimSpace(e.Data.Text("uid"))
	code := strings.TrimSpace(e.Data.Text("code"))
	if err := e.DeferCreateMessage(true, rest.WithCtx(ctx)); err != nil {
		a.logf("discord: defer /checkup modal: %v", err)
	}
	defer a.deleteModalPlaceholder(ctx, e)
	reply := func(text string) {
		a.followupModalNotice(ctx, e, text)
	}
	switch {
	case uid == "" || code == "":
		reply("請輸入 UID 與活動驗證碼。")
		return
	}
	if n, err := strconv.ParseInt(uid, 10, 64); err != nil || n <= 0 {
		reply("UID 需為正整數（遊戲內的玩家 UID）。")
		return
	}
	resp, err := a.tosCheckupCall(ctx, userID, "bind", uid, code, true, tosCheckupBindTimeout)
	if err != nil {
		reply("❌ 更新失敗：" + err.Error())
		return
	}
	if !resp.Linked {
		reply(tosCheckupNotLinkedNote(a.cfg.LoginURL))
		return
	}
	text := "✅ 已更新健檢中心綁定。\n" + tosCheckupSummary(resp)
	reply(text)
}

// tosCheckupNotLinkedNote tells an unlinked Discord user how to link first.
func tosCheckupNotLinkedNote(loginURL string) string {
	note := "這個 Discord 帳號尚未連結 tos-ai.app 帳號；請先在網站以 Discord 登入，再使用 `/checkup` 更新健檢綁定。"
	if login := strings.TrimSpace(loginURL); login != "" {
		note += "\n" + login
	}
	return note
}

// tosCheckupSummary renders one wiring response for /checkup.
func tosCheckupSummary(w *tosCheckupWire) string {
	if w == nil || !w.Checkup.Bound {
		return "你尚未綁定健檢中心。\n使用 `/checkup action:update` 輸入 UID 與活動驗證碼即可綁定（僅你與機器人可見）。"
	}
	c := w.Checkup
	state := c.State
	switch state {
	case "ok":
		state = "正常"
	case "expired":
		state = "已失效"
	case "":
		state = "未知"
	}
	lines := []string{
		"**健檢中心綁定**",
		fmt.Sprintf("UID：`%d`", c.UID),
	}
	if nickname := strings.TrimSpace(c.Nickname); nickname != "" {
		lines = append(lines, "暱稱："+nickname)
	}
	lines = append(lines, "狀態："+state)
	if c.CodeSaved {
		lines = append(lines, "保存的活動驗證碼：已保存（至 "+tosCheckupTime(c.CodeExpires)+"）")
	} else {
		lines = append(lines, "保存的活動驗證碼：未保存")
	}
	if c.LastSync != "" {
		lines = append(lines, "上次同步："+tosCheckupTime(c.LastSync))
	}
	if c.LastError != "" {
		lines = append(lines, "最近錯誤："+clipReplyRunes(c.LastError, 160))
	}
	lines = append(lines, "", "更新活動驗證碼：`/checkup action:update`（送出表單即同意加密保存最多 30 天，可隨時到網站清除）")
	if w.Warning != "" {
		lines = append(lines, "⚠️ "+w.Warning)
	}
	return strings.Join(lines, "\n")
}

// tosCheckupTime renders a UTC RFC3339 timestamp in Taiwan time; unparseable
// values are shown as-is.
func tosCheckupTime(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return v
	}
	return t.In(taipeiZone).Format("2006-01-02 15:04") + "（台灣時間）"
}

// tosCheckupCall calls tos-mcpd's /internal/discord/checkup endpoint.
func (a *DiscordAdapter) tosCheckupCall(ctx context.Context, discordID, action, uid, code string, consent bool, timeout time.Duration) (*tosCheckupWire, error) {
	body := map[string]any{"discord_id": discordID, "action": action}
	if action == "bind" {
		body["uid"] = uid
		body["code"] = code
		body["consent"] = consent
	}
	var out tosCheckupWire
	if err := a.tosInternalPost(ctx, "/internal/discord/checkup", body, &out, timeout); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *DiscordAdapter) tosCheckupPending(ctx context.Context) ([]tosCheckupPendingItem, error) {
	var out struct {
		Items []tosCheckupPendingItem `json:"items"`
	}
	if err := a.tosInternalPost(ctx, "/internal/discord/checkup-pending", map[string]any{}, &out, tosCheckupStatusTimeout); err != nil {
		return nil, err
	}
	return out.Items, nil
}

func (a *DiscordAdapter) tosCheckupNotified(ctx context.Context, userIDs []int64) error {
	return a.tosInternalPost(ctx, "/internal/discord/checkup-notified", map[string]any{"user_ids": userIDs}, nil, tosCheckupStatusTimeout)
}

// tosInternalPost POSTs one JSON body to a tos-mcpd /internal endpoint and
// decodes the JSON response into out. Non-200 responses carry a user-facing
// "message" that is returned as the error.
func (a *DiscordAdapter) tosInternalPost(ctx context.Context, path string, body any, out any, timeout time.Duration) error {
	base := strings.TrimRight(strings.TrimSpace(a.cfg.TOSBaseURL), "/")
	if base == "" {
		return errors.New("TOS 服務未設定")
	}
	token := a.tosInternalToken()
	if token == "" {
		return fmt.Errorf("%s 未設定", tosDefaultInternalTokenEnv)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(nonNilCtx(ctx), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", token)
	resp, err := tosInternalHTTPClient.Do(req)
	if err != nil {
		// Transport errors embed the loopback base URL; keep the detail in
		// the log and show users a stable message instead.
		if !errors.Is(err, context.Canceled) {
			a.logf("discord: tos internal %s: %v", path, err)
		}
		return errors.New("健檢服務暫時無法使用，請稍後再試。")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		a.logf("discord: tos internal %s: read response: %v", path, err)
		return errors.New("健檢服務暫時無法使用，請稍後再試。")
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Message != "" {
			return errors.New(e.Message)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("解析回應失敗：%w", err)
	}
	return nil
}

// followupModalNotice posts one ephemeral followup for a deferred modal
// submit interaction.
func (a *DiscordAdapter) followupModalNotice(ctx context.Context, e *events.ModalSubmitInteractionCreate, text string) {
	if e == nil || strings.TrimSpace(text) == "" {
		return
	}
	client := e.Client()
	if client == nil {
		return
	}
	create := discord.NewMessageCreate().WithContent(clipReplyRunes(text, tosReplyChars)).WithEphemeral(true)
	if _, err := client.Rest.CreateFollowupMessage(e.ApplicationID(), e.Token(), create, rest.WithCtx(nonNilCtx(ctx))); err != nil {
		a.logf("discord: modal followup: %v", err)
	}
}

// deleteModalPlaceholder removes the deferred ephemeral placeholder.
func (a *DiscordAdapter) deleteModalPlaceholder(ctx context.Context, e *events.ModalSubmitInteractionCreate) {
	client := e.Client()
	if client == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(nonNilCtx(ctx)), slashInteractionCleanupTimeout)
	defer cancel()
	if err := client.Rest.DeleteInteractionResponse(e.ApplicationID(), e.Token(), rest.WithCtx(cleanupCtx)); err != nil {
		a.logf("discord: delete interaction placeholder: %v", err)
	}
}
