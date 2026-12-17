# Handoff — Discord bot（tos-ai × go-agent gateway）

> 日期：2026-12-13
> 對象：peer thread `d749f89b-1246-43c8-9929-f8afe99bba58`（以及後續接手 go-agent gateway 的人）
> 規格：`tos-auto/docs/discord-bot/spec.md`（已核定的 Q1–Q21 決策表）
> 狀態：**兩邊實作已完成、commit 並 push**（2026-12-13；tos-auto master `053c392`、go-agent feat/webui `28469a2`，另補「配額只隨 tos 整合啟用」修正）；同日已在正式環境部署（`go-agent-gateway.service`、`thread_mentions: true`、per-turn user MCP token；主機與 ID 等部署細節不進 repo）

## 1. 已完成（本 thread）

### tos-auto（tos-mcpd）
- `POST /internal/discord/identity`：Discord ID → 網站使用者／角色同步方案／chat 配額／15 分鐘 user-bound `mcp_token`。
  僅 loopback＋`X-Internal-Token`；未設 `TOS_INTERNAL_TOKEN` 時端點 404（fail closed）。
- `POST /internal/discord/admin`：`quota`／`plan`／`plan_unlock`；以 actor 的 Discord ID 反查 `users.role=admin`。
- `users.plan_source`（v23 migration）：`role` 同步不覆寫 admin 手動 `plan`；`daily_quota_override` 永遠優先。
- 新檔案：`internal/db/discord_roles.go`、`internal/httpapi/usertoken.go`、`internal/httpapi/internal_discord.go`（＋測試）。
- 驗證：`go build ./...`、`go test ./internal/httpapi ./internal/db` 全綠。

### go-agent（本 repo）
- `DiscordConfig` 新欄位：`access_mode`、`guild_id`、`live_style`、`public_commands`、`tos_base_url`、
  `tos_internal_token_env`、`tos_service_token_env`、`anonymous_per_day`、`member_per_day`、`login_url`、`admin_channel_id`。
- `internal/gateway/discord_tos_identity.go`（新）：
  - identity bridge client（60s 快取；bridge 失敗 **fail closed**）。
  - `access_mode: guild`：以 `GetMember` 驗成員資格（正快取 10 分／負快取 2 分），失敗即拒絕；未設 `guild_id` 時回落 allowlist。
  - chat 配額：store `mcp_quota`、`client="discord"`、guest `u:<user_id>`／`g:<discord_id>`；
    linked：`chat_daily_quota`（-1 無限、0 → gateway 預設 20）；unlinked：3。
    只在設定 `tos_base_url` 時啟用；未設定的既有 allowlist／guild 部署不計配額
    （回饋提示仍會發送，因其只依賴 store）。
- `internal/gateway/discord_live_style.go`（新）：`live_style: minimal` 在 adapter 層把 live 訊息改寫成
  `⏳ 查詢中`＋最多 3 個人化進度標籤（查卡片／查解盾…），隱藏工具參數與 steer 行；
  `──` 分隔線以下的串流答案保留（Q20=c）。
- `internal/gateway/discord_tos_commands.go`（新）：`/ask`、`/card`、`/stage`、`/counter`、`/extreme`、
  `/admin status|user|quota|plan|plan_unlock|announce`、public 模式的 `/help`。
  查詢類直接呼叫 tos-mcpd `/mcp`（linked 用 user token，否則 service token）。
- 註冊開關：`public_commands: true` 時只註冊會員指令；預設（false）維持原營運指令集，不註冊 tos 指令。
- 既有檔案最小改動：`discord.go`（gate 改走 `userAllowed`、訊息進 turn 前過 `chatTurnGate`、
  `SendTextReturningID`/`EditText` 接 minimal transform、adapter 新快取欄位）、
  `discord_commands.go`（指令集註冊過濾＋攔截 tos 指令）、`config.go`（新欄位與 helper）、
  `internal/cli/gateway_cmd.go`（一行 `adapter.SetQuotaStore(rt.Store)`）。
- 新測試：`internal/gateway/discord_tos_test.go`。
- 驗證：`go build ./...`、`go test ./internal/gateway ./internal/config -count=1` 全綠。

## 2. 部署需要你補的設定（尚未寫入任何正式 config）

tos-mcpd 環境（`EnvironmentFile`，0600；**token 不可進 git**）：
```
TOS_INTERNAL_TOKEN=<random 32+ chars>
TOS_DISCORD_ROLE_PLANS={"<pro 身分組 ID>":{"plan":"pro","chat_daily":100},"<一般身分組 ID>":{"plan":"free","chat_daily":30}}
```

go-agent `config.yaml` 建議：
```yaml
gateway:
  discord:
    enabled: true
    token_env: DISCORD_BOT_TOKEN
    thread_mentions: true
    access_mode: guild
    guild_id: "<community server id>"
    live_style: minimal
    public_commands: true
    tos_base_url: http://127.0.0.1:18080
    tos_internal_token_env: TOS_INTERNAL_TOKEN
    tos_service_token_env: TOS_SERVICE_TOKEN   # 選填；未綁定者的唯讀查詢用
    anonymous_per_day: 3
    member_per_day: 20
    login_url: https://tos-ai.app/<登入頁>
    admin_channel_id: "<公告頻道 id>"
```
`TOS_INTERNAL_TOKEN` 必須與 tos-mcpd 相同（放在 go-agent 的 `.env`，0600）。
**不要**用 guild 當註冊閘門：未綁定者仍可用訪客額度；帳號一律由網站 Discord OAuth 建立。

實際部署現況（2026-12-13）：
- 部署環境已補齊三把環境變數（bot token、internal token、service token；皆放 0600 的 EnvironmentFile）。
- gateway 已開 `access_mode: guild`、`thread_mentions: true` 與 `admin_channel_id`；匿名/會員配額 3/20。
- `TOS_DISCORD_ROLE_PLANS` **尚未設定**：該 guild 目前沒有可映射的會員身分組；
  先在 Discord 建好身分組（如 pro/free）再補這條。
- 舊 binary／staging 備份已清除，僅保留資料庫與 env 各一份備份。
- 具體主機、guild/channel ID、路徑與備份檔名屬部署細節，**不寫進公開 repo**（見營運端私有紀錄）。

## 3. 待你接手的 M2（跨區、未動）

1. ~~gateway agent turn 的 per-turn user MCP token~~ **已完成（2026-12-13）**：
   `internal/mcp` 新增 context bearer（`WithBearer`／`BearerFromContext`；HTTP transport 只覆寫**已設定**
   Authorization 的 server，stdio 與無憑證 server 不受影響）。Discord adapter 在 gate 後把 sender 的短效
   `mcp_token` 放進 `IncomingMessage.TOSMCPBearer`，router 在回合 ctx 注入，因此同一條共用 MCP session 的
   每次工具呼叫都以**當回合使用者**身分執行（個人背包 `tos_checkup_profile`／`tos_checkup_rank`、記憶 `tos_recall`）。
   未綁定者仍用 `TOS_SERVICE_TOKEN` 或設定檔的靜態 token。
2. DM ↔ 網站對話統一（member key `u_<sha256(user_id)>`）。
3. ~~回饋按鈕轉送＋`/internal/feedback`、`/internal/question`（tos-mcpd 端）。~~ **已完成（2026-12-13，未 commit）**：
   tos-mcpd 端 `POST /internal/feedback`、`POST /internal/question`（loopback＋`X-Internal-Token`，共用 `internalAuthOK`）＋db＋測試；
   go-agent 端最終回答後另發 👍/👎 評分訊息（`internal/gateway/discord_feedback.go`；custom_id `feedback:<shortID>:up|down`，
   只有提問者、只在原頻道可評），點擊寫入 state.db `gateway_feedback`（`internal/store/feedback.go`，lazy schema）
   並 best-effort 轉送 `/internal/feedback`（失敗記在 `forward_error`）；`/admin status` 多了今日 👍/👎 統計。
4. ~~回饋儲存（store schema 變更，屬你的區）~~ **已完成**（同 3：`gateway_feedback` 表；`Store` 新增 `feedbackOnce/feedbackErr`）。
5. ~~系統服務：`go-agent-gateway.service`~~ **已完成（2026-12-13）**：systemd unit 跑 primary home
   （profile home 互斥，故不與 `mcp serve --profile shop` 共用；`.env`／`SOUL.md` symlink 到 shop profile）；
   alert webhook、healthz timer 仍待補。

回饋設計備註：按鈕不掛在回答本體上——回答走 delivery outbox（只存文字），評分改成回答後另發一則小訊息；
同一則評分再點會覆寫（`rated_at`、統計只算最新評分），且重評會重置轉送記帳（`forwarded_at=NULL`）——
regrade 視為新的轉送候選，下次點擊會再送一次、以同一個 `conversation_id` 覆寫 tos-mcpd 那列。
轉送 `conversation_id`＝`discord:<chatID>:<shortID>`（shortID 為 8 bytes→16 hex，碰撞插入會重試換 id），
所以同一回合重評會覆寫、不同回合會累積。轉送失敗只記錄（`forward_error`，`forwarded_at` 清空）、不自動重試，
但 `/admin status` 會在今日回饋下多一行「回饋轉送失敗：N」，不會只躺在 state.db。評分列會帶上該回合用過的
所有工具名（`liveTurn` 獨立記錄、去重、最多 20 個；即使 live 訊息建立失敗也照記，不受顯示窗 6 行限制），
存進 `tools` 並轉送，供工具相關的品質分析；`gateway_feedback` 由 gateway
維護 tick 保留 30 天（含從未被評分的列），沒有 `/clear` 的聊天也不會無限累積。
轉送用的 HTTP client 拒絕跟隨 3xx（避免 `X-Internal-Token` 隨 redirect 外洩）；轉送時的身分查詢是**唯讀**——
gateway 不確定角色時省略 `roles` 欄位（nil），tos-mcpd 端 `req.Roles==nil` 只讀不建/不降級角色方案，
明確 `[]` 才代表「確認無角色」並允許回落。評分訊息只在回答**當下真的進了頻道**才發（outbox 排重試或 direct 全失敗則不發），
`/clear` 會一併刪除該頻道的 `gateway_feedback`（問題摘錄不殘留）。

回饋轉送的一致性細節（第二輪審查後）：每次評分會遞增 `rating_seq`，轉送結果以 `(short_id, rating_seq)` 為世代守衛寫入——
重評後舊轉送的成敗不會蓋掉新評分的記帳；轉送以**每一則 prompt** 為單位序列化（refcount 鎖表；某一則卡住的轉送
不會阻塞其他人的評分），並在鎖內重讀該列，永遠送「當前」評分（最後點擊者勝），
tos-mcpd 端 `conversation_id` 先刪後插也收斂到最新值。轉送使用的唯讀身分查詢**不走也不寫** 60 秒身分快取
（否則角色盲的 `chat_daily_quota=0` 會在下一次回合被誤當配額依據）。角色判定的三態：`nil`＝未知（暫時性錯誤，
送省略、唯讀）、非 nil 空清單＝確認零角色（送 `[]`、可清方案），`GetMember` 只有 Discord 明確的 10007/10013
（非公會成員）算「確認」，403／未知公會／逾時都維持未知（disgo 對非 2xx＋body `null` 會回 typed-nil error，
同樣視為未知、不可 panic）。評分訊息送出失敗時**保留**未評分列（Discord 可能
其實已建立訊息；未評分列不計統計、`/clear` 可清）；outbox worker 搶先 claim 新列時，回合會短暫輪詢列狀態
（上限 3 秒）再決定要不要發評分訊息。回饋提示與配額的啟用條件互相獨立：提示只依賴 store
（CLI 一律注入，所有 Discord 部署都會看到），配額則只在 `tos_base_url` 設定時生效。

## 4. 已知限制（v1 接受）

- catch-up 重播的訊息在極少數情況下會多扣 1 次配額（去重發生在 gate 之後）。
- `/ask` 不開討論串；討論串-per-question 仍走 @mention／討論串回覆路徑。
- 查詢指令回傳原始 JSON 文字（截斷 1850 字），尚未做卡片式排版。
- 指令描述為 zh-TW 文案，未加 Discord localization 欄位。

## 5. 驗證指令

```
# go-agent
go build ./...
go test ./internal/gateway ./internal/config -count=1

# go-agent（TOS 整合，部署建置一律加 -tags tos）
go build -tags tos ./...
go vet -tags tos ./...
go test -tags tos ./internal/gateway ./internal/config -count=1

# tos-auto
go build ./...
go test ./internal/httpapi ./internal/db -count=1
```

合併順序：先 tos-mcpd（端點在 gateway 打過來之前必須存在），再 gateway。
兩邊的 `internal/gateway/discord.go`、`discord_commands.go`、`internal/config/config.go`、
`internal/cli/gateway_cmd.go` 已有本 thread 的未提交改動，請避免同時改這幾個檔以免衝突。

## 6. TOS build tag 與 Discord `/checkup`（2026-12-18）

**可選編譯**：go-agent 預設建置不含 TOS 整合。TOS 專屬的 gateway 檔案都加了 `//go:build tos`：
`discord_tos_commands.go`、`discord_tos_identity.go`、`discord_feedback.go`、`discord_live_style.go`、
`discord_tos_checkup.go`（新）與對應測試；`tos_off.go`（`//go:build !tos`）提供核心 gateway 參照的
no-op 對照（`tosStartupCheck`、`handleTOSComponent`、`onModalSubmit`、`startTOSBackground`、
`tosSlashCommands`、`filterPublicCommands`／`filterOperatorCommands`、`minimalLiveText`、
`shouldPromptFeedback`／`promptFeedback`、`gatewayFeedbackRetention`、`SetQuotaStore`／`SetEnvLookup` 等）。
預設建置若設定 `tos_base_url`／`access_mode: guild`／`live_style: minimal`，會在啟動時直接報錯要求改用
`-tags tos` 重編（不默默忽略）。TOS 部署以 `go build -tags tos ./cmd/agent` 建置；CI 會跑
有無 `tos` tag 兩種 `go vet` 與 `go test -race`。`config.DiscordConfig` 的 TOS 欄位與
`internal/store/feedback.go`（`gateway_feedback` 表）仍留在核心（預設建置不會寫入任何列）。

**`/checkup`（`discord_tos_checkup.go`，public_commands 模式）**：
- `/checkup`（預設 `action:status`）→ 打 tos-mcpd `POST /internal/discord/checkup`（`X-Internal-Token`），
  ephemeral 回覆綁定狀態：UID、狀態、保存的活動驗證碼（到期時間轉台灣時間）、上次同步、最近錯誤。
- `/checkup action:update` → 直接開 modal（`custom_id: tos_checkup_bind`，僅使用者與機器人可見、不經 LLM）：
  遊戲 UID＋活動驗證碼；表單欄位標題明載「送出即同意加密保存最多 30 天，可隨時清除」。
  送出即呼叫 `action:bind`、`consent:true`；驗證碼只轉送、不寫日誌、不回顯、不落 state.db。
- 失效私訊：`startTOSBackground` 在 gateway 開啟後啟動 goroutine（每 3 分鐘）輪詢
  `POST /internal/discord/checkup-pending`，對每筆用 `DiscordSendDM` 私訊一次（含 UID 與
  `/checkup action:update` 指引），成功後 `POST /internal/discord/checkup-notified` 標記；
  只在 `public_commands` 開啟且 `tos_base_url`／內部 token 已設定時啟動（operator 模式沒有 `/checkup`）。
  暫時性私訊失敗以指數 backoff 重試（1 小時起、上限 24 小時、最多 8 次）；永久無法送達（封鎖機器人、
  關閉私訊、無共同伺服器、帳號不存在等 403／50007／50278／50001／10013）或逾重試上限者仍回報
  `checkup-notified` 略過，避免佔滿 server 端 100 筆 pending 視窗；`checkup-notified` 失敗時把已處理的
  user_id 記在記憶體、下次只重送通知不重複私訊（回報用脫離 shutdown 取消的 ctx）；`runCtx` 取消即停。
- `action:bind` 的 client 逾時 75 秒，大於 tos-mcpd bind handler 的 60 秒預算（登入＋匯入各 30 秒），
  避免 server 已保存綁定卻回報逾時失敗；對外只顯示制式錯誤訊息，原始 transport 錯誤（含 loopback URL）
  只寫日誌；內部 HTTP client 拒絕 redirect，避免 `X-Internal-Token` 被帶到其他主機。
- `/help` 與 `public_commands` 指令集都已含 `/checkup`（operator 指令集不含）。
- 未連結網站帳號者 `/checkup` 只回「尚未連結」＋`login_url`。
