# `Miku0139oao/go-agent` 工程演進規格書（Coding Agent 執行藍圖）

> **原則護欄**：本規格書以對標 [NousResearch/hermes-agent](https://github.com/nousresearch/hermes-agent) 的高價值實戰能力為目標，同時嚴守 [`Miku0139oao/go-agent`](https://github.com/Miku0139oao/go-agent) 的核心護城河——**100% 純 Go、零 CGO、單一靜態執行檔、極低記憶體佔用與預設保守的安全邊界**。

---

## Milestone 1：核心迴圈韌性、Prompt Cache 與成本護欄（P0）

### 1.1 可調上限、停滯偵測（Stall Monitor）與可中斷迴圈
- **涉及檔案**：`internal/agent/loop.go`、`internal/config/`、`internal/tui/`
- **現況問題**：`defaultMaxIterations = 25` 在多檔案重構或深層除錯任務容易提前觸頂；缺乏針對工具卡死或重複失敗的停滯偵測。
- **實作規格**：
  - 將最大輪數改為可設定項 `agent.max_iterations`（主代理建議預設提高至 `80`–`120`，子代理預設 `40`），同時保留單次查詢 CLI 覆寫旗標 `--max-iterations`。
  - 新增 **Stall Monitor**：追蹤連續無進度回合（例如連續 3 輪呼叫相同工具＋相同參數且回傳錯誤，或串流空閒超過 `agent.idle_timeout`，預設 `120s`），觸發時主動終止並回報明確原因，而非硬切低輪數。
  - 確保每輪 LLM 呼叫與工具執行皆綁定可取消的 `context.Context`；當使用者在 TUI 按 `Ctrl+C` 或輸入中斷指令時，立即取消當前回合、將已完成的 `assistant` / `tool` 訊息完整落盤（若工具已發起但被取消，補寫一筆 `tool` 錯誤結果 `"interrupted by user"`），確保 SQLite 內的 `assistant(tool_calls) -> tool` 配對永不毀損。
- **驗收標準**：
  - 單元測試驗證中途取消 `ctx` 後，下一輪呼叫 OpenAI 與 Anthropic API 均不會回報 orphan `tool_call_id` 錯誤。
  - 模擬連續 3 次相同失敗工具呼叫時，迴圈能於第 3 次後自動中止並回傳停滯事件。

### 1.2 Frozen Snapshot 保護 Prompt Cache 與安全上下文壓縮
- **涉及檔案**：`internal/agent/prompt.go`、`internal/agent/compressor.go`、`internal/memory/`
- **現況問題**：目前達 75% 視窗觸發壓縮；若會話中途修改 `MEMORY.md` / `USER.md` 並即時重組 System Prompt，會直接破壞 Anthropic / OpenAI 的 Prefix Prompt Cache。
- **實作規格**：
  - **Frozen Snapshot**：在 Session 初始化時讀取 `SOUL.md`、`MEMORY.md`、`USER.md` 並快取於該 Session 的記憶體結構中，整場對話的 System Prompt 保持位元組一致；`memory` 工具的寫入立即落盤，於**下一場 Session** 生效（並在工具回傳訊息中明確告知模型「已寫入磁碟，將於下次對話載入」），對標 [Hermes Persistent Memory](https://hermes-agent.nousresearch.com/docs/user-guide/features/memory)。
  - **預檢安全壓縮**：將壓縮門檻調整為可設定（預設 `0.65`），並依序執行三步：
    1. 壓縮前先執行一次輕量記憶沖刷（或標記交由 `BackgroundReviewer` 提取重要事實）。
    2. 計算保護邊界：強制保留最後 `compression.protect_last_n`（預設 `12`）則訊息；若切分點正好落在 `assistant(tool_calls)` 與對應的 `tool` 結果之間，**自動向前或向後滑動切分點**，絕不拆散工具配對。
    3. 僅對中間區段產生摘要，保留原始 System Prompt 與受保護的尾段對話。
- **驗收標準**：
  - 測試驗證會話中呼叫 `memory` 工具更新 `MEMORY.md` 後，當下會話的 System Prompt hash 不變，新建 Session 後才反映更新內容。
  - 測試驗證任意包含多筆 parallel `tool_calls` 的歷史紀錄在壓縮後，仍嚴格滿足 `user -> assistant -> tool... -> assistant` 合法序列。

### 1.3 並行工具執行與超大輸出暫存分流
- **涉及檔案**：`internal/agent/loop.go`、`internal/tools/registry.go`、`internal/tools/terminal.go`
- **現況問題**：單回合多個獨立唯讀工具（如同時讀 5 個檔案、查 3 個網頁）循序執行延遲高；單次指令輸出過大時直接截斷容易遺失關鍵行。
- **實作規格**：
  - 在 `tools.Tool` 介面新增 `ReadOnly() bool` 或 `ParallelSafe() bool` 方法（檔案讀取、搜尋、網路查詢、Session 搜尋為 `true`；檔案寫入、終端機執行、審批類工具為 `false`）。
  - 當模型單回合回傳多筆 `tool_calls` 時，使用既有的 `golang.org/x/sync/errgroup`（已在 [go.mod](https://github.com/Miku0139oao/go-agent/blob/master/go.mod) 中）並行執行所有 `ParallelSafe()` 工具，並透過索引陣列**嚴格按原始 `tool_calls` 順序**組裝回傳結果；非安全工具則維持循序執行。
  - **超大輸出分流（Spill-to-Disk）**：在工具輸出層加上位元組上限（預設 `16 KB` 或 `200 行`）。超過上限時，將完整輸出寫入 `<home>/tmp/tool_<session_id>_<call_id>.log`，僅回傳前 40 行＋後 60 行＋暫存檔路徑，讓模型自行用讀檔或搜尋工具檢索細節。
- **驗收標準**：
  - 3 個各耗時 100ms 的唯讀 mock 工具在同一輪被呼叫時，總耗時 `< 180ms` 且輸出順序與輸入完全一致。
  - 輸出 50 KB 內容的工具呼叫會自動產生暫存檔，回傳給 LLM 的內容長度受控於設定上限內。

### 1.4 Token / 費用帳本與預算硬上限熔斷
- **涉及檔案**：`internal/store/`、`internal/llm/types.go`、`internal/llm/openai.go`、`internal/llm/anthropic.go`、`internal/config/`
- **實作規格**：
  - 於 `state.db` 新增 `usage_ledger` 資料表：
    ```sql
    CREATE TABLE IF NOT EXISTS usage_ledger (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      ts DATETIME DEFAULT CURRENT_TIMESTAMP,
      profile TEXT NOT NULL,
      source TEXT NOT NULL,          -- 'tui' | 'gateway' | 'cron' | 'subagent' | 'review'
      session_id TEXT,
      provider TEXT NOT NULL,
      model TEXT NOT NULL,
      input_tokens INTEGER DEFAULT 0,
      output_tokens INTEGER DEFAULT 0,
      cache_read_tokens INTEGER DEFAULT 0,
      cache_write_tokens INTEGER DEFAULT 0,
      estimated_usd REAL DEFAULT 0
    );
    ```
  - 喺 `config.yaml` 新增預算護欄：
    ```yaml
    budget:
      daily_usd_limit: 5.0        # 0 表示不限制
      session_usd_limit: 1.5
      on_exceed: "pause"          # "pause" | "warn"
    ```
  - 每輪 API 呼叫前檢查當日與當前 Session 累計花費；超標時拒絕呼叫、回傳明確錯誤，若由 Cron/Gateway 觸發則推送警報至設定頻道。
  - 新增 CLI 指令 `go-agent usage [--today | --month | --by-source]` 檢視用量與 Cache 命中率。

---

## Milestone 2：自動化升級——Cron 零成本閘門、Curator 與 `/goal`（P0/P1）

### 2.1 Cron 零 LLM 成本前置閘門、`no_agent` 模式與 `[SILENT]` 抑制
- **涉及檔案**：`internal/cron/`、`internal/store/`、`internal/cli/`
- **對標參考**：[Hermes Scheduled Tasks (Cron)](https://hermes-agent.nousresearch.com/docs/user-guide/features/cron)
- **實作規格**：
  - 擴充 Cron Job 欄位：
    - `pre_check_cmd`（選填 Shell 指令）：排程觸發時先執行此指令（支援 `timeout`，預設 `30s`）；僅當 **exit code == 0**（或依 `pre_check_trigger: on_zero | on_nonzero` 設定）且有變更時，才將 `stdout` 注入 Prompt 並喚醒 LLM；否則記錄一次 `skipped` 執行紀錄，**消耗 0 Token**。
    - `no_agent: bool`：純腳本模式，直接執行指令並將輸出投遞至 Discord / WhatsApp，完全不呼叫 LLM。
    - `[SILENT]` 抑制協議：若模型最終回覆僅包含 `[SILENT]`，Gateway 不向聊天頻道發送任何訊息，僅寫入 `cron_runs` 歷史。
    - `timezone`（IANA 時區字串，如 `Asia/Hong_Kong`）：每個 Job 獨立指定時區，不依賴伺服器系統時區。
  - 針對網路暫時不可達或 429 錯誤，加入有限次退避重試（例如 1m → 5m → 15m，最多 3 次）並對連續相同錯誤做通知去重。

### 2.2 Skills & Memory Curator 與 Write Approval 暫存區
- **涉及檔案**：`internal/skills/`、`internal/memory/`、`internal/agent/review.go`、`internal/cli/`
- **對標參考**：[Hermes Curator](https://hermes-agent.nousresearch.com/docs/user-guide/features/curator)
- **實作規格**：
  - **技能使用度追蹤**：在 `state.db` 或 `skills/.meta.json` 記錄每個 Skill 的 `created_at`、`last_used_at`、`use_count`、`origin`（`user` | `agent`）。
  - **Curator 清理機制**：提供 `go-agent skills curate`（亦可掛進每週 Cron）：僅針對 `origin == "agent"` 且連續 14 天未使用的技能標記 `stale`；連續 30 天未使用則移入 `skills/.archive/`（可隨時透過 `skills restore <name>` 還原），避免 System Prompt 技能索引無限膨脹。
  - **可選寫入審批（`write_approval`）**：在 `config.yaml` 提供 `memory.write_approval: false` 與 `skills.write_approval: false`。開啟後，`BackgroundReviewer` 的寫入會改存至 `pending/` 暫存檔，使用者於 TUI 或 CLI 執行 `/memory pending`、`/skills pending` 檢視 diff 後再核准合併或丟棄。

### 2.3 `/goal` 目標導向循環與確定性驗收閘門
- **涉及檔案**：`internal/agent/goal.go`（新增）、`internal/tui/`、`internal/cli/`
- **對標參考**：[Hermes Persistent Goals](https://hermes-agent.nousresearch.com/docs/user-guide/features/goals)
- **實作規格**：
  - 支援指令 `/goal "<目標描述>" --verify "<shell指令>" [--max-cycles 10]`：
    1. 每一輪先執行 Agent Loop 推進任務。
    2. Agent 宣告完成時，自動執行 `--verify` 指令（例如 `go test ./...` 或 `golangci-lint run`）。
    3. 若 `exit code == 0`，目標達成並結束；若非 0，將失敗的 `stderr`/`stdout` 摘要餵回下一輪繼續修復，直到通過、`max-cycles` 耗盡或 Agent 明確輸出 `[BLOCKED: 原因]`。
  - 與 Milestone 1.4 的預算上限連動，確保自動修復迴圈不會失控。

---

## Milestone 3：多代理隔離、MCP 進階能力與專案上下文（P1）

### 3.1 子代理 Git Worktree 隔離、非同步執行與即時導引
- **涉及檔案**：`internal/agent/subagent.go`、`internal/tools/delegate_tool.go`
- **對標參考**：[Hermes Subagent Delegation](https://hermes-agent.nousresearch.com/docs/user-guide/features/delegation)
- **實作規格**：
  - 在 `delegate_task` 工具參數新增 `worktree_isolation: bool` 與 `async: bool`：
    - 啟用 `worktree_isolation` 時，檢查當前目錄是否為 Git Repo，執行 `git worktree add -b agent/<task_id> .worktrees/agent-<task_id> HEAD`，將子代理的工作目錄鎖定於該 worktree；完成後回報 branch 名稱與 `git diff --stat`，由主代理決定 merge 或清理（`git worktree remove`）。
    - 啟用 `async` 時，子代理在 goroutine 執行並將狀態寫入 `state.db`；主代理與 TUI 可透過 `/agents` 檢視進度、取消或透過 channel 送入即時導引訊息（`steer`）。
  - 子代理強制繼承 `guest` 或受限工具集（禁止遞迴呼叫 `delegate_task`、`cronjob_manage`、`memory` 寫入）。

### 3.2 MCP 工具過濾、延遲載入（Lazy Schema）與 OAuth 2.1 PKCE
- **涉及檔案**：`internal/mcp/`、`internal/config/`
- **對標參考**：[Hermes MCP Integration](https://hermes-agent.nousresearch.com/docs/user-guide/features/mcp)
- **實作規格**：
  - **Glob 過濾**：在 `config.yaml` 的每個 MCP Server 設定下支援 `include: ["read_*", "search_*"]` 與 `exclude: ["delete_*"]`，避免不必要或高風險工具暴露給模型。
  - **延遲載入（`lazy: true`）**：啟動時不將整個 MCP Server 的數十個工具 JSON Schema 全部塞入 System Prompt，只暴露名稱清單或提供內建 `mcp_search` / `mcp_describe` 工具讓模型按需展開，大幅節省輸入 Token。
  - **遠端 HTTP OAuth 2.1（PKCE）**：針對遠端 Streamable HTTP MCP 伺服器，實作標準本機 loopback callback OAuth 2.1 PKCE 流程，將 refresh token 安全存於 `<home>/mcp_tokens.json`（權限 `0600`）並自動續期。

### 3.3 專案級上下文自動探索（`AGENTS.md` / `CLAUDE.md`）
- **涉及檔案**：`internal/agent/prompt.go`、`internal/tools/files.go`
- **對標參考**：[Hermes Context Files](https://hermes-agent.nousresearch.com/docs/user-guide/features/context-files)
- **實作規格**：
  - 啟動時從當前工作目錄向上尋找至 Git 根目錄，依優先順序載入首個命中的規則檔：`.go-agent.md` → `AGENTS.override.md` → `AGENTS.md` → `CLAUDE.md`。
  - 當 `files.go` 讀取更深層子目錄的檔案時，檢查該目錄是否含有局部 `AGENTS.md` / `.go-agent.md`，若有且尚未載入，則以系統提示訊息附加一次（去重快取），支援大型 Monorepo 開發。

### 3.4 輔助模型細分路由與擴充協議
- **涉及檔案**：`internal/config/`、`internal/llm/provider.go`、`internal/llm/`
- **實作規格**：
  - 在 `config.yaml` 支援按任務角色覆寫模型（未設定則自動 fallback 到主模型）：
    ```yaml
    auxiliary:
      compression: { provider: "openai", model: "gpt-4o-mini" }
      title:       { provider: "openai", model: "gpt-4o-mini" }
      review:      { provider: "anthropic", model: "claude-haiku-4-5" }
    ```
  - 視需求於 `internal/llm/` 補上 **OpenAI Responses API**（支援原生 reasoning item 傳遞）與 **Google Gemini 原生 API**（支援原生多模態與 Context Caching）。

---

## Milestone 4：24/7 維運、語音互動、檔案回滾與發布工程（P2）

### 4.1 Gateway 語音訊息轉文字（STT）
- **涉及檔案**：`internal/stt/`（新增）、`internal/gateway/whatsapp.go`、`internal/gateway/discord.go`
- **實作規格**：
  - 定義極簡純 Go 介面 `Transcriber.Transcribe(ctx, audioBytes, mimeType) (string, error)`，以標準庫 `net/http` + `multipart/form-data` 實作 OpenAI Whisper / Groq Whisper 相容端點（零外部二進位依賴）。
  - 當 WhatsApp（`.ogg`/opus）或 Discord 收到語音附件時，自動轉錄為文字並標註 `[語音轉錄] ...` 送入 Agent Loop。

### 4.2 檔案修改 Checkpoint 與 `/rollback`
- **涉及檔案**：`internal/tools/files.go`、`internal/store/`、`internal/tui/`
- **實作規格**：
  - 每次檔案寫入／編輯工具實際改動檔案前，將原檔案內容快照（或標記原本不存在）記錄於 `<home>/checkpoints/<session_id>/<turn_id>/`（單檔上限 5 MB）。
  - 提供 `/rollback [turn_id]` 指令，可一鍵將檔案系統還原至該回合前狀態，搭配 `/undo` 達成「對話與檔案同步回滾」。

### 4.3 常駐服務化、優雅關機與 SQLite 強韌性
- **涉及檔案**：`internal/cli/`、`internal/store/`、`internal/gateway/`
- **實作規格**：
  - 新增 `go-agent service install|uninstall|status`：自動生成並註冊 Linux `systemd --user` unit、macOS `launchd` plist，或 Windows Scheduled Task / Service，支援開機自啟與崩潰自動重啟。
  - SQLite 連線初始化統一啟用 `PRAGMA busy_timeout = 30000`、`PRAGMA foreign_keys = ON`（指 state.db 的 store 連線；`db check` 的一律檢查只帶 busy_timeout，WhatsApp session DB 另用 5000ms）；若偵測到 `WAL` 啟用失敗（常見於容器掛載 virtiofs / NFS），自動降級為 `journal_mode = DELETE` 並寫入啟動警告日誌。（2026-12-11 起 busy_timeout 由 5000 提高為 30000：gateway 與 CLI/TUI 共庫，跨程序長鎖如 VACUUM 不應讓訊息寫入直接失敗；互動路徑另有較短的 ctx 上限。）
  - `gateway start` 監聽 `SIGINT` / `SIGTERM`，先停止接收新訊息、等待進行中的工具與 DB 交易於 `15s` 內完成後再退出。

### 4.4 生命週期 Hooks、極輕量本機狀態頁與 GoReleaser
- **涉及檔案**：`internal/hooks/`（新增）、`internal/server/`（新增）、`.goreleaser.yaml`、`internal/cli/`
- **實作規格**：
  - **Lifecycle Hooks**：於 `config.yaml` 支援 `on_tool_before`、`on_tool_after`、`on_cron_fail`、`on_budget_exceed` 觸發外部指令或 Webhook（透過 JSON stdin 傳入事件上下文；`on_tool_before` 若回傳非 0 可直接阻斷工具執行）。
  - **純 Go 內嵌唯讀儀表板 + OpenAI 相容 API（選開）**：使用標準庫 `net/http` + `embed` 提供極簡本機頁面（預設僅綁定 `127.0.0.1`，檢視 Sessions、Cron 執行歷史、Usage 統計與記憶檔）及可選的 `/v1/chat/completions` 端點（非 loopback 綁定強制要求 Bearer Token）。（2026-12-11 更新：對外的聊天介面改由 USER_GUIDE §10.7〈Browser UI API (webui)〉承擔——go-agent 只提供 `mcp_serve.webui` 的 JSON/SSE API port（身分、配額、聊天、工具），頁面 UI 由整合端（tos-ai.app 的 SvelteKit 站）擁有與部署，經同源代理呼叫；`/v1/chat/completions` 不再列入本里程碑，本機唯讀儀表板仍為獨立項目。）
  - **狀態備份與自動化發布**：實作 `go-agent backup`（產出 `.tar.gz` 並預設排除 `.env` 與 `whatsapp.db` 裝置金鑰），並補齊 `.goreleaser.yaml` 與 GitHub Actions，自動產出 `windows/amd64`、`linux/amd64`、`linux/arm64`、`darwin/arm64` 單檔與 `checksums.txt`。

---

## 建議給 Coding Agent 的分批執行順序

1. **第一批（先守住穩定與荷包）**：`1.1` → `1.2` → `1.3` → `1.4`
2. **第二批（讓背景自動化真正省錢好用）**：`2.1` → `2.2` → `3.3`
3. **第三批（強化開發工作流與擴充性）**：`3.1` → `3.2` → `2.3` → `4.2`
4. **第四批（24/7 掛機與正式發布）**：`4.1` → `4.3` → `3.4` → `4.4`

---

## 使用者補充需求（2026-12-01）

以下為使用者於 2026-12-01 補充的效能缺口分析。與上列規格重疊處以原規格為準；差異與優先序如下。

### A. TTFT 插隊項（`1.2` 完成後、`1.3` 之前）

1. **MCP 啟動非阻塞與 Lazy Schema（補充 3.2）**：`internal/mcp/manager.go` 的 `ConnectAll` 目前同步循序連線並探索所有 server，會拖慢啟動與首字延遲。要求：啟動時背景並行連線，工具就緒前不阻塞會話；`ServerConfig` 支援 `include`/`exclude` glob；lazy schema（以 `mcp_search`／`mcp_describe` 按需展開工具定義）；session 斷線自動重連。OAuth 2.1 PKCE（`mcp_tokens.json` 0600）仍留在第三批。
2. **輔助低延遲模型路由（提前 3.4）**：目前只有 `summary_model`。壓縮摘要、會話標題與背景審查應可各自覆寫為輕量模型，直接降低壓縮觸發時的體感卡頓。其餘 3.4 項目（OpenAI Responses API、原生 Gemini）維持原排程。

### B. 原排程中須包含的差異

3. **子代理不得阻塞主迴圈（3.1）**：`internal/agent/subagent.go` 以 errgroup 內部並行，但 `g.Wait()` 仍讓呼叫端等待最慢者，且所有 `runOne` 共用同一 `WorkingDir`。要求：`worktree_isolation` 與 `async` 模式（背景執行、狀態寫入 `state.db`、可查詢／取消／steer），主代理不被阻塞。
4. **Cron 時區與退避重試（2.1）**：`scheduler.go` 目前固定以 UTC 計算 `sched.Next`，`cron_jobs` 無 `timezone` 欄、失敗無重試。落地 2.1 時必須包含 per-job IANA `timezone`，以及 1m→5m→15m（最多 3 次）退避重試與通知去重。

### C. 現況對照（已核實）

- `internal/tools` 與 `internal/gateway` 已有 32KB head+tail 截斷，缺 spill-to-disk（併入 1.3）。
- `/rollback` 目前不存在（4.2）。
- 語音 STT 目前不存在（4.1）。

### D. 調整後執行順序

`1.1` → `1.2` → **A1（MCP 非阻塞／lazy／重連）** → **A2（輔助模型路由）** → `1.3` → `1.4` → `2.1` → `2.2` → `3.3` → `3.1` → `3.2`（含 OAuth） → `2.3` → `4.2` → `4.1` → `4.3` → `3.4`（其餘） → `4.4`

---

## 使用者補充需求（2026-12-11）：訪客 MCP 伺服器（guest MCP server）

網站後端代表匿名訪客呼叫的 MCP 端點。與上列「go-agent 作為 MCP client」相反，這次是 go-agent 對外提供一個極小的 MCP server（`go-agent mcp serve`）。

- **介面**：單一工具 `guest_ask(message, conversation_id?)`；stateless Streamable HTTP（JSON 回應）於 `mcp_serve.listen`（預設 `127.0.0.1:8071`），另有 `GET /healthz`。每個請求需 `Authorization: Bearer`（token 由 `mcp_serve.clients.<name>.token_env` 指向環境變數，值只放 `.env`）；訪客身分走 `X-Guest-Id` 標頭（缺省為 `shared`）。配額與併發以（client token, guest id）為鍵；對話記憶再加上 conversation id，三者合起來才是 session 鍵。
- **對話記憶**：`conversation_id` 由伺服器簽發並綁定呼叫方；以一般 session 儲存（`source=mcp`、`external_chat_id=<client>|<guest>|<conversation>`），因此不同 client 即使 guest id 相同也無法接續彼此的對話。每回合前把最舊的完整 user-turn 標記為 compressed（不刪除、仍可搜尋），直到作用窗符合 `memory.max_messages`／`memory.max_chars`；最新一回合永遠整段保留。閒置超過 `memory.idle_reset_hours` 以同一 `conversation_id` 開新 session。
- **邊界**：訪客不可指定模型、提示或工具；`mcp.lazy_tools` 必須為 false、`mcp_servers.*.lazy` 不得使用、每個 server 必須有非空 `include`，`tools.enabled` 是逐工具的 fail-closed 允許清單，啟動時逐一驗證伺服器真的宣告了這些工具，且每個啟用工具都必須帶 `readOnlyHint`（未標註視為可變更、拒絕啟動）。`subagent.max_depth` 必須為 0：委派工具在允許清單過濾之後才註冊，否則會繞過清單。回覆只含最終答案，不含思維鏈或工具軌跡。
- **限額**：每位訪客每日請求配額（`mcp_quota` 表，UTC 日界、跨重啟累計）、每分鐘速率窗與併發槽（記憶體內、fail-fast `busy`），外加全域每日上限與全域併發上限。逾時（`turn.timeout_seconds`，預設 240s）回 `timeout`。
- **錯誤**：`isError` 結果的內容為 JSON `{code, message, retry_after?}`，代碼 `bad_request`／`rate_limited`／`quota_exceeded`／`busy`／`timeout`／`internal`。
- **部署**：專用 profile home（guest 預設會清空 `mcp_servers`，需手動補回）＋獨立服務 `service install --name go-agent-mcp --args "mcp serve"`。非 loopback 綁定需 `allow_external: true`，且程式本身不做 TLS——對外一律經反向代理（Caddy 範例見 USER_GUIDE §10.7）。
