<img src="assets/icon.svg" width="64" height="64" alt="go-agent">

# go-agent

[English](README.md) | [繁體中文](README.zh-TW.md)

純 Go 撰寫的個人 AI agent（`CGO_ENABLED=0`），編譯後只有單一靜態執行檔，底層使用 `modernc.org/sqlite`，不依賴外部執行環境。可作為全螢幕終端介面（TUI）、串流 REPL、單次 CLI 指令、編輯器 ACP server、WhatsApp/Discord 訊息閘道器，或對外提供唯讀 MCP 端點的服務執行。

Scoop、Docker 與多 profile 路由設定請看 [docs/INSTALL.md](docs/INSTALL.md)；完整的 `config.yaml` 欄位、內建工具與排錯說明請看 [docs/USER_GUIDE.md](docs/USER_GUIDE.md)（英文）。

## 安裝

Linux / macOS：

```sh
curl -fsSL https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.sh | sh
```

Windows（PowerShell）：

```powershell
irm https://github.com/Miku0139oao/go-agent/releases/latest/download/install.ps1 | iex
```

從原始碼編譯（需要 Go 1.26.3 以上）：

```sh
git clone https://github.com/Miku0139oao/go-agent
cd go-agent
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o go-agent ./cmd/agent
```

GitHub Releases 提供 `linux/amd64`、`linux/arm64`、`windows/amd64`、`darwin/arm64` 預編譯壓縮檔與 `checksums.txt`。已安裝的執行檔可直接用 `go-agent upgrade`（別名 `update`）原地更新；容器映像檔發佈在 `ghcr.io/miku0139oao/go-agent`。

## 快速開始

先執行設定精靈，再啟動 TUI：

```sh
./go-agent setup
./go-agent
```

如果想手動調整設定，可以跑 `./go-agent config init`，會在 `~/.go-agent/` 下建立 `config.yaml`、`SOUL.md` 與 `.env` 範本，再把 `OPENAI_API_KEY`、`ANTHROPIC_API_KEY` 或 `OPENROUTER_API_KEY` 等金鑰填進 `.env`。

常見用法：

```sh
./go-agent -q "summarize this repo"
echo "what changed today?" | ./go-agent -q -
./go-agent -q "what is wrong here?" --image err.png
./go-agent --plain
./go-agent --resume <session-id>
./go-agent --provider anthropic --model claude-sonnet-4-5 --effort high "find the race"
./go-agent goal "make the tests pass" --verify "go test ./..."
./go-agent acp
```

直接傳入位置參數（例如 `./go-agent "hello"`）就會當成 `-q` 單次提問執行；只要 stdin 或 stdout 不是終端機，就會自動切換成 `--plain` 模式。

## 執行模式

不帶參數執行 `go-agent` 會進入 Bubble Tea v2 終端介面，支援 Markdown 渲染、斜線指令（`/model`、`/effort`、`/undo`、`/rollback`、`/fork`、`/compress`、`/export`）與上下文附加（`@path`、`@dir/`、`@diff`、`@url:`）。

同一支執行檔還包含以下模式：

- `go-agent -q "..."`：執行單次提問並將結果串流到 stdout，可搭配 `--image` 附圖。
- `go-agent goal "<task>" --verify "<cmd>"`：輪流執行 agent 回合與 shell 驗證指令，直到驗證指令回傳 0。
- `go-agent acp`：透過 stdio 提供 ACP v1 協定，供 Zed、JetBrains、T3 Code 等編輯器串接。
- `go-agent gateway start`：同時啟動 WhatsApp（`whatsmeow`）與 Discord（`disgo`）機器人、cron 排程與 webhook 端點（`POST /hooks/{name}`）。
- `go-agent mcp serve`：對外提供唯讀的 `guest_ask` Streamable HTTP MCP 端點（可選配 `/api/*` 網頁對話後端）。
- `go-agent serve`：啟動唯讀的本機檢視頁（預設 `127.0.0.1:8069`），查看對話、cron 紀錄、用量與記憶檔。

## 主要功能

**模型與花費控管。** 支援 `openai`、`openai-responses`、`anthropic`（`claude`）、`openrouter`、`ollama`、`lmstudio`、`custom`，也能透過 `go-agent login claude|codex|gemini|antigravity` 使用訂閱制的 OAuth 登入。支援調整推理強度（`off` 到 `xhigh`/`max`）、退避重試、多組 fallback 備援模型、將壓縮／標題／回顧交給較便宜的輔助模型，以及每日或單場 USD 預算上限（`go-agent usage`）。

**工具、記憶與技能。** 內建檔案讀寫修補與搜尋（修改前會自動建立快照供 `/rollback` 還原）、終端指令執行、型別檢查過的 `run_go` 腳本執行、網頁搜尋與擷取、`vision_analyze`、子代理委派（`delegate_task`，可選 Git worktree 隔離與背景任務）、持久化的 `MEMORY.md` / `USER.md`、自動讀取專案的 `AGENTS.md` / `CLAUDE.md`、技能管理與 GitHub 安裝（內建 `grill-me` skill），以及結合 FTS5 與向量檢索（選用）的 `session_search`。

**權限與隔離。** 提供五種核准模式（`ask`、`ask-all`、`deny-dangerous`、`yolo`、`plan`）、指令白名單、以 SHA-256 簽章放行特定 `run_go` 腳本（`security allow-code`）、`docker` 與 `ssh` 指令執行後端、`[REDACTED]` 敏感資訊遮罩、生命週期 hook，以及獨立的 `profile` 設定目錄（含受限的 `guest` 預設樣板）。

**訊息平台與自動化。** WhatsApp 與 Discord 預設採白名單拒絕未授權用戶，Discord 另外支援 guild 成員模式；可依聊天室或使用者將訊息路由到不同 profile（`gateway.profile_routes`）；選配相容 Whisper 的語音轉文字（`stt`）；cron 排程支援零 token 的 `--pre-check` 與 `--no-agent` 腳本任務；支援 stdio/http 與 OAuth 2.1 的 MCP client；並可用 `service install` 註冊為 systemd、launchd 或 Windows 工作排程系統服務。

## 資料目錄

所有狀態預設放在 `~/.go-agent`（可用 `$GO_AGENT_HOME` 或 `--home` 指定）：

```text
config.yaml    agent、模型供應商、沙盒、gateway 與 MCP 設定
.env           API key 與 bot token（不會寫入 config.yaml）
state.db       對話紀錄、FTS5 索引、cron 排程、用量帳本、webhook 執行紀錄
SOUL.md        系統人格提示詞
memories/      MEMORY.md、USER.md、pending/
skills/        已安裝與 agent 建立的 skills（.pending/、.archive/）
auth/          訂閱制 OAuth 憑證（權限 0600）
profiles/      各自獨立的 profile 目錄
checkpoints/   供 /rollback 使用的檔案修改前快照
whatsapp.db    WhatsApp 裝置配對金鑰
tmp/           過大工具輸出的暫存 log
```

備份請用 `go-agent backup` 產出 `.tar.gz`（會透過 SQLite `VACUUM INTO` 產生一致快照，並刻意排除 `.env`、`auth/` 與 `whatsapp.db`）。程式運作期間請勿直接複製 `state.db` 檔案，維護或還原請使用 `go-agent db check|vacuum|restore`。

## 常用指令

全域旗標：`--home <dir>`、`--profile <name>`、`--workdir <dir>`。

| 指令 | 用途 |
|---|---|
| `go-agent [flags] [prompt...]` | 啟動 TUI、`--plain` REPL 或 `-q` 單次提問 |
| `go-agent setup` | 互動式設定精靈 |
| `go-agent config init\|show\|get\|set` | 初始化、查看或修改 `config.yaml` |
| `go-agent model show\|set` | 查看或切換目前使用的模型 |
| `go-agent login\|logout\|auth status` | 管理訂閱制 OAuth 憑證 |
| `go-agent profile list\|current\|create\|use\|delete` | 管理獨立的 profile 目錄 |
| `go-agent sessions list\|search\|archive\|unarchive\|prune\|delete\|reindex` | 管理歷史對話與向量索引 |
| `go-agent memory pending\|approve\|discard` | 審核背景寫入的記憶更新 |
| `go-agent skills list\|view\|install\|curate\|restore\|pending\|approve\|discard\|pin\|unpin\|lock\|unlock\|audit` | 管理 skills |
| `go-agent goal "<task>" --verify "<cmd>"` | 持續修正直到驗證指令回傳 0 |
| `go-agent cron list\|add\|run\|history\|pause\|resume\|remove` | 管理定時排程任務 |
| `go-agent gateway start\|whatsapp-login\|status` | 啟動聊天平台整合、排程與 webhook |
| `go-agent webhook serve\|runs` | 單獨啟動 `POST /hooks/{name}` 或查看紀錄 |
| `go-agent mcp serve [--check]` | 啟動對外唯讀 MCP 伺服器 |
| `go-agent serve [--listen ADDR]` | 本機唯讀檢視頁（預設 `127.0.0.1:8069`） |
| `go-agent acp` | 供編輯器使用的 ACP v1 stdio 服務 |
| `go-agent service install\|uninstall\|status` | 將 gateway 或 `mcp serve` 安裝為登入服務 |
| `go-agent backup [-o PATH]` | 打包設定、記憶、skills 與 `state.db` 快照 |
| `go-agent db check\|vacuum\|restore` | 檢查、壓縮或還原 `state.db` |
| `go-agent security allow-code <file.go>` | 簽署 `run_go` 腳本雜湊以加入白名單 |
| `go-agent usage [--today\|--month] [--by-source\|--by-session]` | 查看 token 用量、快取命中率與預估金額 |
| `go-agent whatsapp version` | 查看或鎖定 WhatsApp 網頁端版本號 |
| `go-agent upgrade [--check\|--force]` | 從 GitHub Releases 自動更新執行檔（別名 `update`） |
| `go-agent version` | 顯示編譯版本 |

## 專案結構

```text
cmd/agent           CLI 進入點
internal/cli        cobra 指令與執行期組裝
internal/config     config.yaml、.env、profiles 與設定驗證
internal/agent      prompt 組裝、ReAct 迴圈、壓縮、子代理、goal 迴圈
internal/llm        OpenAI、Responses、Anthropic、Gemini/Antigravity 串流用戶端
internal/tools      檔案、終端機、Docker/SSH 後端、run_go、網頁、視覺、歷史搜尋
internal/store      SQLite 資料層、FTS5 搜尋、用量帳本、cron、outbox
internal/tui        Bubble Tea v2 介面、plain REPL、斜線指令、@ 參照
internal/acp        ACP v1 stdio 伺服器
internal/gateway    WhatsApp（whatsmeow）與 Discord（disgo）適配器、路由、outbox
internal/mcp        MCP client 管理（stdio/http、OAuth 2.1、延遲載入工具）
internal/mcpserve   對外 MCP HTTP 伺服器與 /api/* 網頁後端
internal/server     本機唯讀檢視頁
internal/{cron,webhook,hooks,embeddings,stt,memory,skills,curator,backup,service,redact}
```

## 開發與編譯

```sh
go vet ./...
go test -count=1 -race ./...
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o go-agent ./cmd/agent
```

專案維持 `CGO_ENABLED=0`，不引入任何需要 cgo 的相依套件。推送 `vX.Y.Z` tag 時會透過 `.goreleaser.yaml` 與 `.github/workflows/release.yml` 產出 `linux/amd64`、`linux/arm64`、`windows/amd64`、`darwin/arm64` 建置檔。

## 授權

MIT（[LICENSE](LICENSE)）。終端介面設計來源說明見 [NOTICE](NOTICE)。
