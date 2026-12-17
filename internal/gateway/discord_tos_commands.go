//go:build tos

// Tower of Saviors slash commands for the Discord gateway (spec §5.5–5.6).
//
// Two kinds live here:
//
//   - member commands (/ask, /card, /stage, /counter, /extreme): /ask becomes an
//     ordinary chat turn (same session, same quota gate); the query commands
//     call tos-mcpd's MCP endpoint directly with the caller's short-lived
//     user-bound token, falling back to a read-only service token.
//   - operator commands (/admin status|user|quota|plan|plan_unlock|announce):
//     authorized by the linked website account's role, not Discord permissions,
//     and backed by tos-mcpd's /internal/discord/admin endpoint.
//
// All of them are registered only when discord.public_commands is on.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
)

const (
	tosQueryTimeout     = 30 * time.Second
	tosAdminCallTimeout = 10 * time.Second
	tosReplyChars       = 1850
)

// tosSlashCommands returns the Tower of Saviors command set. Registered only
// in public_commands mode.
func tosSlashCommands() []discord.ApplicationCommandCreate {
	choices := func(values ...string) []discord.ApplicationCommandOptionChoiceString {
		out := make([]discord.ApplicationCommandOptionChoiceString, 0, len(values))
		for _, value := range values {
			out = append(out, discord.ApplicationCommandOptionChoiceString{Name: value, Value: value})
		}
		return out
	}
	return []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:        "ask",
			Description: "向神魔之塔助手提問（開啟一個聊天回合）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "question", Description: "你的問題", Required: true},
			},
		},
		discord.SlashCommandCreate{
			Name:        "card",
			Description: "查詢卡片資料（編號、名稱或別名）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "card", Description: "卡片編號、名稱或別名", Required: true},
			},
		},
		discord.SlashCommandCreate{
			Name:        "stage",
			Description: "查詢關卡資料與逐波敵技",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "stage", Description: "關卡名稱（可模糊）", Required: true},
			},
		},
		discord.SlashCommandCreate{
			Name:        "counter",
			Description: "查詢敵技的解盾卡與對策",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "enemy", Description: "敵技名稱、家族或關鍵字", Required: true},
			},
		},
		discord.SlashCommandCreate{
			Name:        "extreme",
			Description: "查詢極限通關彙整排行",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "stage", Description: "關卡名稱或編號", Required: true},
			},
		},
		discord.SlashCommandCreate{
			Name:        "checkup",
			Description: "健檢中心綁定：查看狀態或更新活動驗證碼（僅你與機器人可見）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name: "action", Description: "status（預設）查看狀態；update 輸入新的活動驗證碼", Required: false,
					Choices: choices("status", "update"),
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "admin",
			Description: "管理指令（需網站管理員帳號）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name: "action", Description: "動作", Required: true,
					Choices: choices("status", "user", "quota", "plan", "plan_unlock", "announce"),
				},
				discord.ApplicationCommandOptionString{Name: "target", Description: "Discord ID（user）或網站 user_id（quota/plan/plan_unlock）", Required: false},
				discord.ApplicationCommandOptionString{Name: "value", Description: "配額數字、free/pro，或公告內容", Required: false},
			},
		},
	}
}

// publicCommandNames is the member-facing subset registered when
// public_commands is on.
var publicCommandNames = map[string]bool{
	"help": true, "status": true, "new": true, "reset": true, "stop": true,
	"ask": true, "card": true, "stage": true, "counter": true, "extreme": true, "checkup": true, "admin": true,
}

// filterPublicCommands keeps only the member-facing commands.
func filterPublicCommands(commands []discord.ApplicationCommandCreate) []discord.ApplicationCommandCreate {
	out := make([]discord.ApplicationCommandCreate, 0, len(publicCommandNames))
	for _, cmd := range commands {
		if publicCommandNames[strings.ToLower(cmd.CommandName())] {
			out = append(out, cmd)
		}
	}
	return out
}

// tosOnlyCommandNames lists the commands that exist only for public mode.
var tosOnlyCommandNames = map[string]bool{
	"ask": true, "card": true, "stage": true, "counter": true, "extreme": true, "checkup": true, "admin": true,
}

// filterOperatorCommands removes the tos commands for the default (operator)
// registration, where public_commands is off.
func filterOperatorCommands(commands []discord.ApplicationCommandCreate) []discord.ApplicationCommandCreate {
	out := make([]discord.ApplicationCommandCreate, 0, len(commands))
	for _, cmd := range commands {
		if tosOnlyCommandNames[strings.ToLower(cmd.CommandName())] {
			continue
		}
		out = append(out, cmd)
	}
	return out
}

// isTOSSlashCommand reports whether the interaction is handled here instead of
// being translated into gateway text.
func isTOSSlashCommand(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ask", "card", "stage", "counter", "extreme", "admin", "checkup", "help":
		return true
	}
	return false
}

// handleTOSSlash dispatches a public-mode interaction. It owns the channel
// ticket the caller took, like handleApplicationCommand does.
func (a *DiscordAdapter) handleTOSSlash(ctx context.Context, e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData, order *chatFIFO, ticket uint64) {
	released := order == nil
	defer func() {
		if !released {
			order.skip(ticket)
		}
	}()
	name := strings.ToLower(strings.TrimSpace(data.CommandName()))
	if name == "help" {
		// /help answers immediately; release the ticket without waiting so a
		// busy channel cannot stall it (it normally preempts the queue and has
		// no ticket at all).
		if !released {
			order.skip(ticket)
			released = true
		}
		a.handleTOSHelp(ctx, e)
		return
	}
	if name == "checkup" {
		// /checkup answers immediately like /help: it never starts a model
		// turn and should not wait behind a busy channel's queue.
		if !released {
			order.skip(ticket)
			released = true
		}
		a.handleTOSCheckup(ctx, e, data)
		return
	}
	if name == "admin" {
		// Admin replies respect channel order like any other command.
		if !released {
			order.wait(ticket)
			released = true
			defer order.done(ticket)
		}
		a.handleTOSAdmin(ctx, e, data)
		return
	}

	// Acknowledge before the queue wait: a running turn can hold this chat's
	// ticket for minutes. The ephemeral placeholder is deleted below.
	if err := e.DeferCreateMessage(true, rest.WithCtx(nonNilCtx(ctx))); err != nil {
		a.logf("discord: defer /%s: %v", name, err)
	}
	if !released {
		order.wait(ticket)
		released = true
		defer order.done(ticket)
	}
	user := e.User()
	userID := user.ID.String()
	channel := e.Channel().ID().String()
	isDM := e.GuildID() == nil

	if name == "ask" {
		question := slashOptionString(data, "question")
		if question == "" {
			a.followupNotice(ctx, e, "請提供問題內容。", true)
			a.deleteInteractionPlaceholder(ctx, e)
			return
		}
		roles := a.tosRolesFor(ctx, nil, userID)
		if ok, note := a.chatTurnGate(ctx, userID, roles); !ok {
			if note != "" {
				a.followupNotice(ctx, e, note, true)
			}
			a.deleteInteractionPlaceholder(ctx, e)
			return
		}
		a.mu.Lock()
		cb := a.onMessage
		a.mu.Unlock()
		if cb == nil {
			a.followupNotice(ctx, e, "機器人正在關閉，請稍後再試。", true)
			a.deleteInteractionPlaceholder(ctx, e)
			return
		}
		cb(ctx, IncomingMessage{
			Target: Target{
				Platform:    a.Name(),
				ChatID:      channel,
				UserID:      userID,
				DisplayName: displayName(user),
			},
			Text:        question,
			IsDM:        isDM,
			IsMentioned: true,
			Timestamp:   e.CreatedAt(),
		})
		a.deleteInteractionPlaceholder(ctx, e)
		return
	}

	// Query commands: /card, /stage, /counter, /extreme.
	var (
		tool, title, argName, argValue string
	)
	switch name {
	case "card":
		tool, title, argName, argValue = "tos_get_card", "卡片資料", "card", slashOptionString(data, "card")
	case "stage":
		tool, title, argName, argValue = "tos_get_stage", "關卡資料", "stage", slashOptionString(data, "stage")
	case "counter":
		tool, title, argName, argValue = "tos_counters", "解盾對照", "enemy", slashOptionString(data, "enemy")
	case "extreme":
		tool, title, argName, argValue = "tos_extreme_rank", "極限排行", "stage", slashOptionString(data, "stage")
	default:
		a.followupNotice(ctx, e, "未知的指令。", true)
		a.deleteInteractionPlaceholder(ctx, e)
		return
	}
	if argValue == "" {
		a.followupNotice(ctx, e, "請提供查詢內容。", true)
		a.deleteInteractionPlaceholder(ctx, e)
		return
	}

	identity, ierr := a.tosIdentityFor(ctx, userID, a.tosRolesFor(ctx, nil, userID))
	bearer := identity.MCPToken
	if bearer == "" {
		bearer = a.tosServiceToken()
	}
	if bearer == "" {
		note := "此指令需要可用的 MCP token：請先在網站登入綁定帳號。"
		if login := strings.TrimSpace(a.cfg.LoginURL); login != "" {
			note += "\n" + login
		}
		a.followupNotice(ctx, e, note, true)
		a.deleteInteractionPlaceholder(ctx, e)
		return
	}
	if ierr != nil {
		a.logf("discord: identity bridge (query): %v", ierr)
	}

	result, err := a.tosMCPCall(ctx, bearer, tool, map[string]any{argName: argValue})
	if err != nil {
		a.logf("discord: %s: %v", tool, err)
		a.followupNotice(ctx, e, "查詢失敗："+err.Error(), true)
		a.deleteInteractionPlaceholder(ctx, e)
		return
	}
	a.followupNotice(ctx, e, tosReplyText(title, result), false)
	a.deleteInteractionPlaceholder(ctx, e)
}

// handleTOSHelp answers /help in public mode with the member command list.
func (a *DiscordAdapter) handleTOSHelp(ctx context.Context, e *events.ApplicationCommandInteractionCreate) {
	lines := []string{
		"**神魔之塔助手指令**",
		"`/ask <問題>` — 開始一個聊天回合（也可直接 @我或在討論串回覆）",
		"`/card <編號或名稱>` — 查卡片",
		"`/stage <關卡>` — 查關卡與逐波敵技",
		"`/counter <敵技>` — 查解盾卡與對策",
		"`/extreme <關卡>` — 查極限通關排行",
		"`/checkup` — 查看或更新健檢中心綁定（僅你與機器人可見）",
		"`/new`、`/reset` — 開新對話；`/stop` — 中止本回合；`/status` — 方案與用量",
	}
	if login := strings.TrimSpace(a.cfg.LoginURL); login != "" {
		lines = append(lines, "網站登入（提高額度）："+login)
	}
	_ = e.CreateMessage(discord.MessageCreate{
		Content: clipReplyRunes(strings.Join(lines, "\n"), tosReplyChars),
		Flags:   discord.MessageFlagEphemeral,
	}, rest.WithCtx(nonNilCtx(ctx)))
}

// handleTOSAdmin answers /admin. Authorization comes from the linked website
// account: linked, active, role "admin".
func (a *DiscordAdapter) handleTOSAdmin(ctx context.Context, e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	if err := e.DeferCreateMessage(true, rest.WithCtx(nonNilCtx(ctx))); err != nil {
		a.logf("discord: defer /admin: %v", err)
	}
	defer a.deleteInteractionPlaceholder(ctx, e)
	user := e.User()
	userID := user.ID.String()
	identity, err := a.tosIdentityFor(ctx, userID, a.tosRolesFor(ctx, nil, userID))
	if err != nil {
		a.logf("discord: identity bridge (admin): %v", err)
		a.followupNotice(ctx, e, "⚠️ 身分服務暫時不可用。", true)
		return
	}
	if !identity.Linked || identity.Role != "admin" || identity.Status != "active" {
		a.followupNotice(ctx, e, "⛔ 需要網站管理員帳號才能使用 /admin。", true)
		return
	}
	action := strings.ToLower(slashOptionString(data, "action"))
	target := slashOptionString(data, "target")
	value := slashOptionString(data, "value")

	switch action {
	case "status":
		// Today's 👍/👎, counted from state.db on the UTC day boundary the
		// chat quota also uses. A missing store simply omits the line; failed
		// forwards get their own line so a rating that never reached tos-mcpd
		// is visible instead of only living in forward_error.
		stats := ""
		if a.quotaStore != nil {
			since := time.Now().UTC().Truncate(24 * time.Hour)
			if up, down, err := a.quotaStore.GatewayFeedbackStats(ctx, since); err == nil {
				stats = fmt.Sprintf("\n\n今日回饋：👍 %d ・ 👎 %d", up, down)
			} else {
				a.logf("discord: feedback stats: %v", err)
			}
			if failed, err := a.quotaStore.GatewayFeedbackForwardFailures(ctx, since); err == nil && failed > 0 {
				stats += fmt.Sprintf("\n回饋轉送失敗：%d", failed)
			} else if err != nil {
				a.logf("discord: feedback forward failures: %v", err)
			}
		}
		a.followupNotice(ctx, e, tosIdentitySummary(identity)+
			fmt.Sprintf("\n\n橋接：%s（token %s）", a.tosBridgeStatus(), a.tosTokenStatus())+stats, true)
	case "user":
		if target == "" || !allNumeric(target) {
			a.followupNotice(ctx, e, "請提供要查詢的 Discord ID。", true)
			return
		}
		other, err := a.tosIdentityFor(ctx, target, a.tosRolesFor(ctx, nil, target))
		if err != nil {
			a.followupNotice(ctx, e, "查詢失敗："+err.Error(), true)
			return
		}
		a.followupNotice(ctx, e, tosIdentitySummary(other), true)
	case "quota", "plan", "plan_unlock":
		uid, perr := parseUserID(target)
		if perr != nil {
			a.followupNotice(ctx, e, "請提供網站 user_id（數字）。", true)
			return
		}
		var (
			quota *int64
			plan  string
		)
		switch action {
		case "quota":
			n, e2 := parseInt64(value)
			if e2 != nil {
				a.followupNotice(ctx, e, "請提供配額數字（-1 表示無限制）。", true)
				return
			}
			quota = &n
		case "plan":
			plan = strings.ToLower(value)
			if plan != "free" && plan != "pro" {
				a.followupNotice(ctx, e, "plan 需為 free 或 pro。", true)
				return
			}
		}
		resp, err := a.tosAdminCall(ctx, userID, action, uid, quota, plan)
		if err != nil {
			a.followupNotice(ctx, e, "操作失敗："+err.Error(), true)
			return
		}
		a.followupNotice(ctx, e, "✅ 已更新："+tosJSONSummary(resp), true)
	case "announce":
		if value == "" {
			a.followupNotice(ctx, e, "請提供公告內容（value）。", true)
			return
		}
		if err := a.postAdminChannel(ctx, value); err != nil {
			a.followupNotice(ctx, e, "公告失敗："+err.Error(), true)
			return
		}
		a.followupNotice(ctx, e, "✅ 已公告。", true)
	default:
		a.followupNotice(ctx, e, "未知的 action。", true)
	}
}

// tosMCPCall invokes one MCP tool over the stateless HTTP endpoint.
func (a *DiscordAdapter) tosMCPCall(ctx context.Context, bearer, tool string, args map[string]any) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(a.cfg.TOSBaseURL), "/")
	if base == "" {
		return "", fmt.Errorf("TOS 服務未設定")
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": args,
		},
	})
	if err != nil {
		return "", err
	}
	reqCtx, cancel := context.WithTimeout(nonNilCtx(ctx), tosQueryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/mcp", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	var wire struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return "", fmt.Errorf("回應格式錯誤（HTTP %d）", resp.StatusCode)
	}
	if wire.Error != nil {
		return "", fmt.Errorf("%s", wire.Error.Message)
	}
	var parts []string
	for _, c := range wire.Result.Content {
		if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
			parts = append(parts, c.Text)
		}
	}
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	if wire.Result.IsError {
		if text == "" {
			text = "工具回報錯誤"
		}
		return "", fmt.Errorf("%s", text)
	}
	if text == "" {
		text = "（沒有回傳內容）"
	}
	return text, nil
}

// tosAdminCall invokes /internal/discord/admin.
func (a *DiscordAdapter) tosAdminCall(ctx context.Context, actorDiscordID, action string, userID int64, quota *int64, plan string) (map[string]any, error) {
	base := strings.TrimRight(strings.TrimSpace(a.cfg.TOSBaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("TOS 服務未設定")
	}
	token := a.tosInternalToken()
	if token == "" {
		return nil, fmt.Errorf("%s 未設定", tosDefaultInternalTokenEnv)
	}
	body := map[string]any{
		"actor_discord_id": actorDiscordID,
		"action":           action,
		"user_id":          userID,
	}
	if quota != nil {
		body["quota"] = *quota
	}
	if plan != "" {
		body["plan"] = plan
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(nonNilCtx(ctx), tosAdminCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/internal/discord/admin", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	if resp.StatusCode != http.StatusOK {
		if msg, ok := out["message"].(string); ok && msg != "" {
			return nil, fmt.Errorf("%s", msg)
		}
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return out, nil
}

// postAdminChannel posts one announcement to discord.admin_channel_id.
func (a *DiscordAdapter) postAdminChannel(ctx context.Context, text string) error {
	channel := strings.TrimSpace(a.cfg.AdminChannelID)
	if channel == "" {
		return fmt.Errorf("admin_channel_id 未設定")
	}
	client := a.client()
	if client == nil {
		return fmt.Errorf("discord: not started")
	}
	channelID, err := parseChannelID(channel)
	if err != nil {
		return err
	}
	_, err = client.Rest.CreateMessage(channelID, newAgentMessage(clipReplyRunes(text, tosReplyChars)), rest.WithCtx(nonNilCtx(ctx)))
	return err
}

// followupNotice posts one followup message for a deferred interaction.
func (a *DiscordAdapter) followupNotice(ctx context.Context, e *events.ApplicationCommandInteractionCreate, text string, ephemeral bool) {
	if e == nil || strings.TrimSpace(text) == "" {
		return
	}
	client := e.Client()
	if client == nil {
		return
	}
	create := discord.NewMessageCreate().WithContent(clipReplyRunes(text, tosReplyChars))
	if ephemeral {
		create = create.WithEphemeral(true)
	}
	if _, err := client.Rest.CreateFollowupMessage(e.ApplicationID(), e.Token(), create, rest.WithCtx(nonNilCtx(ctx))); err != nil {
		a.logf("discord: interaction followup: %v", err)
	}
}

// deleteInteractionPlaceholder removes the deferred ephemeral placeholder.
func (a *DiscordAdapter) deleteInteractionPlaceholder(ctx context.Context, e *events.ApplicationCommandInteractionCreate) {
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

// slashOptionString reads one string option, trimmed.
func slashOptionString(data discord.SlashCommandInteractionData, name string) string {
	option, ok := data.Options[name]
	if !ok || option.Type != discord.ApplicationCommandOptionTypeString {
		return ""
	}
	return strings.TrimSpace(option.String())
}

// clipReplyRunes clips text to n runes.
func clipReplyRunes(text string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[:n]) + "…"
}

// tosReplyText formats one query result as a Discord-safe message body.
func tosReplyText(title, body string) string {
	head := "**" + title + "**\n"
	budget := tosReplyChars - len([]rune(head))
	return head + clipReplyRunes(body, budget)
}

// tosIdentitySummary renders one identity for /admin.
func tosIdentitySummary(id tosIdentity) string {
	if !id.Linked {
		return "網站帳號：未綁定"
	}
	quota := "預設"
	switch {
	case id.ChatDaily < 0:
		quota = "無限制"
	case id.ChatDaily > 0:
		quota = fmt.Sprintf("%d 次／日", id.ChatDaily)
	}
	source := id.PlanSource
	if source == "" {
		source = "預設"
	}
	return fmt.Sprintf("網站帳號：%s（id %d，%s）\n方案：%s（來源：%s）\n每日聊天配額：%s",
		id.Username, id.UserID, id.Role, id.Plan, source, quota)
}

// tosBridgeStatus reports whether the identity bridge is configured.
func (a *DiscordAdapter) tosBridgeStatus() string {
	if strings.TrimSpace(a.cfg.TOSBaseURL) == "" {
		return "未設定（tos_base_url 空）"
	}
	return "已設定"
}

// tosTokenStatus reports whether the internal token resolves.
func (a *DiscordAdapter) tosTokenStatus() string {
	if a.tosInternalToken() == "" {
		return "缺少"
	}
	return "已設定"
}

// tosJSONSummary flattens an admin response into one short line.
func tosJSONSummary(m map[string]any) string {
	keys := []string{"user_id", "plan", "plan_source", "chat_daily_quota", "mcp_daily_quota"}
	var parts []string
	for _, k := range keys {
		if v, ok := m[k]; ok {
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
	}
	if len(parts) == 0 {
		return "ok"
	}
	return strings.Join(parts, " · ")
}

// allNumeric reports whether s is a non-empty digit string.
func allNumeric(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// parseInt64 parses a decimal integer.
func parseInt64(s string) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
}

// parseUserID parses one positive website user ID.
func parseUserID(s string) (int64, error) {
	n, err := parseInt64(s)
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		return 0, fmt.Errorf("user_id 需為正整數")
	}
	return n, nil
}
