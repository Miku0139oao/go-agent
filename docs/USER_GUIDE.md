# go-agent 使用者指南

> 一份給第一次接觸 `go-agent` 的完整說明。照著做，5 分鐘內就能開始對話；之後再慢慢開啟記憶、技能、多 Profile、編輯器整合、Discord、WhatsApp 與定時任務。

**本指南以目前儲存庫中的實際指令為準。** 如果你看到的畫面與文件不同，先執行 `go-agent --help` 或 `go-agent <子指令> --help` 確認。所有功能（包含 `setup`、`acp`、`profile`、`/undo`、`/retry`、`/export`、`--image`、`--effort`）都已經內建，不需要額外安裝。

---

## 目錄

1. [這是什麼？](#1-這是什麼)
2. [5 分鐘快速上手](#2-5-分鐘快速上手)
3. [日常操作速查表](#3-日常操作速查表)
4. [Discord Bot 從零開始](#4-discord-bot-從零開始)
5. [WhatsApp 設定指南](#5-whatsapp-設定指南)
6. [讓 Agent 越用越聰明](#6-讓-agent-越用越聰明)
7. [安全機制白話解說](#7-安全機制白話解說)
8. [進階功能](#8-進階功能)
9. [常見問題排除](#9-常見問題排除)
10. [指令一頁速查](#10-指令一頁速查)

---

## 1. 這是什麼？

**`go-agent` 是一個「單一執行檔」的個人 AI Agent。** 它不需要安裝 Python、Node.js，也不需要 C 編譯器；下載、設定 API Key、執行，就這樣。

它以精簡的純 Go 實作，重現 Hermes Agent 風格的核心體驗：

| 能力 | 你可以做什麼 |
|---|---|
| 互動式設定精靈 | `go-agent setup` 一步步問完 Provider、模型、API Key、Discord、WhatsApp，兩分鐘就能開始聊天 |
| 全螢幕終端機 TUI | 在終端機裡直接聊天，支援 Markdown、工具輸出展開、Slash 指令 |
| 串流 Plain REPL | 不適合全螢幕的環境（SSH、IDE 終端機、管線）自動改用逐行模式 |
| 單次提問 `-q` | 寫進腳本、CI、別的工具裡，一次問完就結束；可搭配 `--image` 看圖 |
| ACP 編輯器整合 | 用 `go-agent acp` 把 Agent 接進 Zed、JetBrains、T3 Code 等支援 ACP 的編輯器 |
| 多 Profile 隔離 | 工作、個人、訪客各自擁有完全獨立的設定、記憶、歷史與金鑰；內建 `guest` 鎖定預設 |
| 跨會話記憶 | `MEMORY.md`（Agent 自己的筆記）與 `USER.md`（你的偏好），下次開新會話仍記得 |
| 背景自動學習 | 開啟後，Agent 會在回合結束後於背景整理記憶，不必每次提醒它「記下來」 |
| 自建與安裝技能 | 把重複流程存成 `SKILL.md`；也能用 `skills install` 從 GitHub 一鍵安裝整包技能 |
| 歷史搜尋 | SQLite FTS5 全文搜尋所有會話，包含已被壓縮的舊訊息 |
| 自動壓縮 | 對話太長時自動摘要舊訊息，讓上下文不會爆掉 |
| 圖片輸入（Vision） | 終端機用 `--image`，Discord／WhatsApp 直接貼截圖（PNG／JPEG／WebP／GIF） |
| 推理強度（Effort） | `off` 到 `xhigh` 五段可調，兼顧速度、成本與難題的推理深度 |
| 原生 Go 腳本 `run_go` | 需要小程式時直接編譯執行 Go，比零散 Python 腳本更快、更不容易壞 |
| 子代理 | `delegate_task` 把獨立子任務分給多個隔離的 Agent 並行處理 |
| MCP 外部工具 | 接上 Model Context Protocol 伺服器，把外部工具變成 Agent 的能力 |
| 定時任務 | 用 Cron 表達式排程 Agent 提示詞，結果可推播到 Discord／WhatsApp |
| Discord／WhatsApp | 直接把 Agent 帶進聊天軟體，白名單制、可遠端審批危險指令 |
| 重試與備援模型 | 暫時性錯誤自動退避重試；主模型掛掉時自動切到備援模型 |
| 容器沙盒 | `sandbox.backend: docker` 讓指令在受限容器內執行，保護主機 |
| 密鑰遮罩 | 工具輸出中的 API Key、Token、私鑰會自動變成 `[REDACTED]` |
| 對話控制 | `/undo` 撤銷、`/retry` 重跑、`/export` 匯出 Markdown |

**你需要準備的只有一樣：** 一組可用的模型 API Key（OpenAI、Anthropic，或任何 OpenAI 相容端點，例如 OpenRouter、Ollama、LM Studio），或 Claude／ChatGPT／Gemini／Antigravity 訂閱的 OAuth 登入（見 [8-21](#8-21-用訂閱帳號登入claudechatgptgeminiantigravity)）。

### 它把資料放在哪裡？

所有狀態都在同一個「家目錄」裡，預設是 `~/.go-agent`（Windows 是 `C:\Users\<你的帳號>\.go-agent`）：

```text
~/.go-agent/
├── config.yaml       設定：provider、model、effort、審批模式、gateway…
├── .env              密鑰：API Key、Discord Bot Token（不要外流）
├── auth/             訂閱 OAuth 憑證（每個 provider 一個 0600 檔案；不要進 Git）
├── state.db          會話、訊息、FTS5 索引、Cron 任務
├── mcp_tokens.json   OAuth MCP 權杖快取（使用後才有；0600）
├── whatsapp.db       WhatsApp 配對金鑰（配對後才有）
├── version-override.json  WhatsApp 用戶端版本覆寫（見 5 節「版本過舊」）
├── SOUL.md           Agent 的人格設定，可以自己改
├── memories/
│   ├── MEMORY.md     Agent 的長期筆記
│   └── USER.md       關於你的長期偏好
├── skills/           你自己、Agent 或 `skills install` 安裝的技能
├── tmp/              工具輸出的暫存檔（超過 16 KB 或 200 行會分流至此）
├── checkpoints/      每次檔案修改前的快照（`/rollback` 用；單檔上限 5 MB）
├── service/          Windows 排程工作的定義檔（`service install` 才有）
├── active_profile    目前預設的 Profile（切換過才有）
└── profiles/
    └── work/         另一個完全隔離的 go-agent 家目錄
        ├── config.yaml
        ├── .env
        ├── state.db
        ├── SOUL.md
        ├── memories/
        └── skills/
```

> 💡 想同時擁有多個環境，現在有兩種方式：輕量的 `--home`（不同資料夾），或功能完整的 **Profile**（`go-agent profile create work`）。Profile 會自動幫你管理路徑與切換，詳見 [8-1](#8-1-多-profile-隔離與-guest-profile)。

---

## 2. 5 分鐘快速上手

### Step 1：取得執行檔

#### 方法 A：從 GitHub Releases 下載（推薦）

到 [Releases 頁面](https://github.com/Miku0139oao/go-agent/releases) 下載符合你系統的壓縮檔：

| 系統 | 檔名格式 | 解壓後執行檔 |
|---|---|---|
| Windows x64 | `go-agent_<版本>_windows_amd64.zip` | `agent.exe` |
| Linux x64 | `go-agent_<版本>_linux_amd64.tar.gz` | `agent` |
| Linux ARM64 | `go-agent_<版本>_linux_arm64.tar.gz` | `agent` |
| macOS Apple Silicon | `go-agent_<版本>_darwin_arm64.tar.gz` | `agent` |

Windows PowerShell：

```powershell
# 解壓（把檔名換成你下載的版本）
Expand-Archive .\go-agent_v1.0.0_windows_amd64.zip -DestinationPath .\go-agent
cd .\go-agent

# 方便起見改名成 go-agent.exe（可選）
Rename-Item .\agent.exe go-agent.exe

# 確認能執行
.\go-agent.exe --help
```

Linux / macOS：

```bash
tar -xzf go-agent_v1.0.0_linux_amd64.tar.gz -C go-agent
cd go-agent
chmod +x agent
./agent --help
```

> Releases 頁面另附 `checksums.txt`，下載後可驗證壓縮檔是否完整：
>
> ```powershell
> Get-FileHash .\go-agent_v1.0.0_windows_amd64.zip -Algorithm SHA256
> ```
>
> ```bash
> sha256sum -c checksums.txt
> ```

#### 方法 B：從原始碼建置

需要 Go 1.26.3 以上（版本以 `go.mod` 為準）：

```powershell
go build -trimpath -ldflags "-s -w" -o go-agent.exe ./cmd/agent
```

```bash
go build -trimpath -ldflags "-s -w" -o go-agent ./cmd/agent
```

> 本專案是零 CGO 的純 Go 程式，`CGO_ENABLED=0` 也能建置。

> 以下範例假設執行檔已改名為 `go-agent`（Windows 為 `go-agent.exe`）。若你保留 Releases 內的 `agent`／`agent.exe`，把指令中的名稱換掉即可。

---

### Step 2：執行互動式設定精靈（推薦）

**這是最快、也最不容易出錯的方式。** 執行：

```powershell
.\go-agent.exe setup
```

```bash
./go-agent setup
```

精靈會用大約兩分鐘帶你完成六個步驟；**每一步都可以直接按 `Enter` 接受 `[預設值]`**。它會沿用既有設定當預設，所以之後想改模型、加 Discord，再跑一次 `setup` 也很安全。

| 步驟 | 它會問你 | 它會幫你做的事 |
|---|---|---|
| 1/6 家目錄 | （不用回答） | 印出家目錄；若沒有 `SOUL.md` 就建立一份 |
| 2/6 Provider 與模型 | Provider、Base URL、Model、推理強度、API Key | 驗證並寫入 `config.yaml`；金鑰寫進 `.env` |
| 3/6 安全與學習 | 審批模式、是否開啟背景自動學習 | 寫入 `approval_mode`、`memory.background_review` |
| 4/6 Discord（可跳過） | Bot Token、允許的 User ID | 自動偵測 Bot 擁有者、檢查 Intent、印出邀請連結 |
| 5/6 WhatsApp（可跳過） | 是否啟用、自聊、允許號碼、是否現在配對 | 寫入 gateway 設定，必要時直接顯示 QR Code |
| 6/6 儲存 | （不用回答） | 驗證設定、儲存、印出摘要與下一步 |

#### 2-1 Provider 與模型

精靈提供四個選項：

1. **OpenAI**（預設模型 `gpt-4o`）
2. **Anthropic Claude**（預設模型 `claude-sonnet-4-5`）
3. **OpenRouter**（自動填入 `https://openrouter.ai/api/v1`）
4. **自訂 OpenAI 相容端點**（Ollama、vLLM、自架 relay…）

接著會問：

- **Base URL**：OpenAI／Anthropic 可留空；OpenRouter 已自動填好；Ollama 預設 `http://localhost:11434/v1`。
- **Model**：直接按 `Enter` 用預設值，或輸入你要的模型名稱。
- **Reasoning effort**：`off`（預設）／`low`／`medium`／`high`；想用 `xhigh` 也可以直接輸入。
- **API Key**：輸入時不會顯示在畫面上。留空代表保留現有金鑰（若沒有現有金鑰，之後再補到 `.env`）；精靈會把 Key 寫進 `.env`（權限 `0600`），不會寫進 `config.yaml`。

#### 2-2 Discord（可跳過）

選「是」之後，精靈會請你貼上 Bot Token，然後**自動幫你做四件事**：

1. 呼叫 Discord API 驗證 Token，印出 Bot 名稱與 Application ID。
2. **檢查 Message Content Intent 是否已開啟**；沒開會直接警告你。
3. 印出**可直接點擊的邀請連結**（已附基本文字權限）。
4. 用 Bot 的擁有者 User ID **自動填入建議白名單**——如果你不是 Bot 擁有者，記得把它改成你自己的 User ID。

> 不確定怎麼建 Bot？先看 [第 4 節](#4-discord-bot-從零開始)；你也可以現在跳過 Discord，之後再跑一次 `setup`。

#### 2-3 WhatsApp（可跳過）

選「是」之後，精靈會問：

- 是否允許「傳訊息給自己」的自我聊天（首次啟用預設 **是**，最安全）。
- 允許哪些電話號碼（選填，含國碼，逗號分隔）。
- 是否**現在就配對**（顯示 QR Code 讓你用手機掃）。

#### 2-4 完成後

精靈最後會印出摘要，例如：

```text
Setup complete.
  home:      C:\Users\you\.go-agent
  provider:  anthropic
  model:     claude-sonnet-4-5
  reasoning: off
  approval:  ask
  learning:  background review on
  discord:   enabled (1 allowed user id(s))
  whatsapp:  disabled

Next steps:
  go-agent                 # start the full-screen chat
  go-agent -q "hello"      # ask one question headlessly
  go-agent gateway start   # run WhatsApp/Discord + scheduled jobs
```

看到這裡就可以直接跳到 [Step 4](#step-4第一次啟動) 開始聊天。

> 想指定其他家目錄：`go-agent --home D:\agent-home setup`。`setup` 會寫入指定的家目錄；若要使用 Profile，建議先完成 `default` 的設定，再執行 `go-agent profile create ...`。

---

### Step 3：手動設定（進階參考）

不想用精靈、或想放進自動化腳本時，用以下等效指令。

#### 3-1 初始化家目錄

```powershell
.\go-agent.exe config init
```

```bash
./go-agent config init
```

它會建立 `config.yaml`、`SOUL.md` 與 `.env` 範本；已存在的檔案會保留，只有 `--force` 才會覆寫（**`--force` 會連 `.env` 一起覆寫，請先備份**）。

#### 3-2 選 Provider 並填 API Key

| Provider | `provider` 值 | API Key 環境變數 | `base_url` | 常用模型範例 |
|---|---|---|---|---|
| OpenAI | `openai` | `OPENAI_API_KEY` | 不用填（預設） | `gpt-4o` |
| Anthropic | `anthropic` | `ANTHROPIC_API_KEY` | 不用填（預設） | `claude-sonnet-4-5` |
| OpenRouter | `openrouter` | `OPENROUTER_API_KEY` | `https://openrouter.ai/api/v1` | `openai/gpt-4o` |
| Ollama（本機） | `ollama` | 可留空 | `http://localhost:11434/v1` | `llama3.2` |
| LM Studio（本機） | `lmstudio` | 可留空 | `http://localhost:1234/v1` | 你載入的模型名稱 |
| 其他相容端點 | `custom` | 依端點而定 | 你的端點 URL | 依端點而定 |

> ⚠️ **OpenRouter／Ollama／LM Studio／自訂端點一定要設定 `base_url`。**
> 沒有填 `base_url` 時，OpenAI 相容 provider 會預設打到 `https://api.openai.com/v1`。

把 Key 寫進 `.env`（不要放 `config.yaml`）：

```dotenv
OPENAI_API_KEY=sk-...
# 或
ANTHROPIC_API_KEY=sk-ant-...
```

```powershell
notepad "$HOME\.go-agent\.env"
```

```bash
nano ~/.go-agent/.env
```

> 💡 **真正的程序環境變數優先於 `.env`。** 改了 `.env` 卻沒生效時，先檢查 shell 是否已有同名變數（PowerShell：`$env:ANTHROPIC_API_KEY`）。

#### 3-3 設定 provider、model 與 effort

```powershell
.\go-agent.exe config set provider anthropic
.\go-agent.exe config set model claude-sonnet-4-5
.\go-agent.exe config set reasoning_effort medium
```

```bash
./go-agent config set provider anthropic
./go-agent config set model claude-sonnet-4-5
./go-agent config set reasoning_effort medium
```

也可以一行切換模型：

```bash
./go-agent model set anthropic:claude-sonnet-4-5
```

OpenRouter 範例：

```bash
./go-agent config set provider openrouter
./go-agent config set base_url "https://openrouter.ai/api/v1"
./go-agent config set model "openai/gpt-4o"
```

確認目前設定：

```bash
./go-agent model show
./go-agent config show
```

`config show` 不會印出 API Key；MCP 設定中的 token／secret／password／api_key／authorization 類欄位會以 `***` 遮蔽。

---

### Step 4：第一次啟動

#### 全螢幕 TUI

```powershell
.\go-agent.exe
```

```bash
./go-agent
```

看到 `go-agent  provider/model  sess xxxx  …` 的標頭就成功了。直接輸入問題，按 `Enter` 送出。

#### 單次提問（適合腳本）

```powershell
.\go-agent.exe -q "用一句話解釋什麼是 FTS5"
```

```bash
./go-agent -q "用一句話解釋什麼是 FTS5"
```

從 stdin 讀取提示詞（適合管線）：

```powershell
"幫我摘要這段文字：..." | .\go-agent.exe -q -
```

```bash
echo "幫我摘要這段文字：..." | ./go-agent -q -
```

也可以把問題直接放在參數裡（等同 `-q`）：

```bash
./go-agent "今天適合做什麼？"
```

#### 看圖片（Vision）

```powershell
.\go-agent.exe -q "這張截圖的錯誤在哪裡？" --image err.png
```

```bash
./go-agent -q "這張截圖的錯誤在哪裡？" --image err.png
```

支援 PNG／JPEG／WebP／GIF。圖片只會在當次請求中送給模型；歷史紀錄只會留下 `[attached image: 檔名]` 標記，不會把圖片二進位存進資料庫。

#### 調整推理強度

```bash
./go-agent --effort high -q "幫我找出這個 race condition"
```

`--effort` 只影響這次執行；永久設定用 `config set reasoning_effort`，會話中則用 `/effort`。

#### 純文字 REPL

```powershell
.\go-agent.exe --plain
```

```bash
./go-agent --plain
```

> 當 stdin 或 stdout 不是終端機（例如被其他程式接管、CI、某些 IDE 輸出視窗），`go-agent` 會**自動**退回 `--plain` 模式，不需要你手動加旗標。

#### 其他一次性的實用旗標

| 旗標 | 作用 |
|---|---|
| `--resume <session-id>` | 接續某個已存在的會話 |
| `--provider <名稱>` | 這次執行改用指定 provider（不改設定檔） |
| `--model <名稱>` | 這次執行改用指定模型（不改設定檔） |
| `--effort <等級>` | 這次執行的推理強度：`off`／`low`／`medium`／`high`／`xhigh` |
| `--image <檔案>` | 附加本機圖片給這次 `-q` 提問（可重複，每張 ≤ 5 MiB） |
| `--yolo` | 這次執行完全放行終端機指令（**請確定你在做什麼**） |
| `--workdir <路徑>` | 指定工具的工作目錄（預設是目前目錄） |
| `--home <路徑>` | 指定家目錄（預設 `$GO_AGENT_HOME` 或 `~/.go-agent`） |
| `--profile <名稱>` | 這次執行改用指定 Profile（見 [8-1](#8-1-多-profile-隔離與-guest-profile)） |

#### 成功的判斷

依序確認這三件事，就代表基礎環境完成：

1. `go-agent model show` 顯示正確的 provider 與 model。
2. `go-agent -q "你好"` 有串流回覆，且沒有 API Key 錯誤。
3. `go-agent` 能進入 TUI，輸入訊息後有回覆。

---

## 3. 日常操作速查表

### 3-1 TUI 快捷鍵

| 按鍵 | 功能 |
|---|---|
| `Enter` | 送出訊息 |
| `Shift+Enter` / `Alt+Enter` / `Ctrl+J` | 換行（不要送出） |
| `Tab` | 自動補全 `/` 指令或 `@` 檔案引用 |
| `Ctrl+O` | 展開／收合工具呼叫的詳細輸出 |
| `Esc` | 中斷目前正在生成的回合 |
| `Ctrl+C`（生成中） | 中斷目前回合 |
| `Ctrl+C` 連按兩次（1.5 秒內） | 離開 TUI |
| `↑` / `↓` | 瀏覽輸入歷史 |
| `PgUp` / `PgDn`、滑鼠滾輪 | 捲動對話 |

**危險指令審批視窗：**

| 按鍵 | 決定 |
|---|---|
| `y` | 允許這一次 |
| `a` | 本次會話都允許同一條指令 |
| `n` 或 `Esc` | 拒絕 |

### 3-2 Slash 指令（終端機 TUI／Plain REPL）

在 TUI 或 `--plain` REPL 中，以 `/` 開頭的輸入會被當成指令，不會送給模型：

| 指令 | 用法 | 說明 |
|---|---|---|
| `/help` | `/help` | 列出所有指令 |
| `/status` | `/status` | 顯示 provider、model、會話、token 用量、快取命中率、審批模式 |
| `/new` | `/new` | 開一個全新會話 |
| `/model` | `/model [provider:]<model>` | 切換模型；不給參數時顯示用法 |
| `/effort` | `/effort [off\|low\|medium\|high\|xhigh]` | 切換本次會話的推理強度 |
| `/undo` | `/undo` | 撤銷最近一個回合（包含它的回覆與工具訊息） |
| `/rollback` | `/rollback [turn_id\|list]` | 把檔案還原到某回合修改前（見 [8-18](#8-18-檔案時光機checkpoint-與-rollback)） |
| `/retry` | `/retry` | 重新送出上一個回合的提示詞 |
| `/export` | `/export [檔名.md]` | 把目前會話匯出成 Markdown；給檔名會寫入檔案，不給則直接印出 |
| `/compress` | `/compress` | 立刻把舊對話壓縮成摘要 |
| `/skills` | `/skills [pending\|approve\|discard]` | 列出已安裝技能；`pending` 檢視待審核的技能寫入，`approve`／`discard [id\|all]` 核准或丟棄 |
| `/memory` | `/memory [pending\|approve\|discard]` | 顯示 `MEMORY.md`／`USER.md` 的字數使用率；子指令同上 |
| `/agents` | `/agents [list\|status <id>\|cancel <id>\|steer <id> <訊息>]` | 檢視或控制背景子代理任務 |
| `/goal` | `/goal "<目標>" --verify "<指令>" [--max-cycles N]` | 自動「執行→驗證」循環，直到指令結束碼 0（見 [8-17](#8-17-目標迴圈goal-與-go-agent-goal)） |
| `/yolo` | `/yolo [ask\|ask-all\|yolo\|deny]` | 切換本次會話的審批模式；不給參數則在 `ask`／`yolo` 間切換 |
| `/sessions` | `/sessions` | 列出最近 10 個會話 |
| `/fork` | `/fork [seq]` | 從目前會話的某個歷史點複製出一條新會話（原會話不變；見 [3-2-1](#3-2-1-會話分支-fork)） |
| `/resume` | `/resume <session-id>` | 接續指定會話 |
| `/quit` | `/quit` | 離開 |

範例：

```text
/model anthropic:claude-sonnet-4-5
/effort high
/undo
/export debug-notes.md
/resume 3f9a1c2e
/yolo deny
/goal "讓測試通過" --verify "go test ./..." --max-cycles 5
```

> `/undo` 會真的刪除資料庫中該回合的訊息，適合「剛才那個回答不對，重來」。想保留內容又想換方向，用 `/new` 或直接補充說明。
>
> `/export` 不給檔名時會把 Markdown 直接印在畫面上；給檔名（例如 `/export debug.md`）才會寫入檔案。被壓縮的舊訊息也會一併匯出，且內容會先經過密鑰遮罩。
>
> `/effort` 不給參數會顯示目前等級；`/effort default` 則還原成 provider／模型預設。

### 3-2b 在輸入框用 `@` 引用檔案

在 TUI 或 `--plain` REPL 的輸入框輸入 `@`，會出現工作區（`--workdir`，預設目前目錄）的檔案補全；`Tab` 補齊，再按一次 `Tab` 可往子目錄下鑽。送出時，引用會在原文尾端被展開成一段 `<attached_context>` 區塊，只影響該輪送給模型的 user message（system prompt、工具清單與 prompt cache 不受影響）。

| 寫法 | 展開結果 |
|---|---|
| `@internal/agent/loop.go` | 該檔案內容（唯讀） |
| `@"my file.txt"` | 含空白路徑用引號包起來；支援 `\"` 轉義 |
| `@docs/` | 該目錄的單層檔案列表（排序、目錄加 `/`） |
| `@diff` | `git diff HEAD`（大小寫不拘） |

規則與限制：

- 展開在**送出前**發生；`@` 必須在行首或空白之後（`foo@bar.com` 不算引用）。
- 單一檔案／目錄／diff 區塊上限 32 KiB，整則訊息上限 128 KiB；超過會截斷並在畫面上以 `⊘` 提示。內容一律先經過密鑰遮罩（`[REDACTED]`）。
- 二進位檔（含 NUL byte）會被跳過；工作區外的路徑（絕對路徑、`..` 逃逸、指向外部的 symlink）會被拒絕。失敗只顯示提示，訊息照常送出。
- 展開後的字串會被寫進該回合的歷史並持久化，後續回合與 `/export` 都會帶著它；**不要引用含有敏感資料的檔案**。
- 被引用的內容視為不可信的工作區資料；請留意檔案內容本身可能包含誤導模型的指令。
- 在 TUI 中，忙碌時送出的 steering 訊息同樣會展開（`@diff` 因此可能讓 UI 有界停頓最多 5 秒）；Plain REPL 的 `/steer` 不展開。`/retry` 重送的是已展開的內容，不會重複展開。
- `@diff` 不含未追蹤（untracked）的檔案；真實檔名若剛好叫 `diff`，用引號形式 `@"diff"` 引用該檔案。
- 已知限制：只在游標位於輸入尾端時保證正確；`/goal` 等 slash 指令參數內的 `@` 不展開。

#### 3-2-1 會話分支 `/fork`

`/fork` 把「目前會話」從某個歷史點複製成一條**全新會話**（新 ID），原本會話完全不變，兩邊之後各自獨立發展。新會話會出現在 `/sessions`，並可用 `/resume <id>` 接續。

| 用法 | 行為 |
|---|---|
| `/fork` | 複製全部歷史（日常建議用法） |
| `/fork N` | 只複製 `messages.seq <= N` 的訊息 |

- 參數 `N` 是資料庫 `messages.seq` 的**訊息序號，不是「第幾個回合」**；目前終端機介面不會顯示每則訊息的 seq，所以 `N` 屬進階用法。`/fork 0` 等同 `/fork`（複製全部）。
- 為了不產生非法歷史，若切點剛好落在「助手要求呼叫工具」與「工具結果」之間，`/fork N` 會**多帶上**那批工具結果（也就是實際複製範圍可能略超過 `N`）。
- 已壓縮的舊訊息與摘要列會一併複製，語意與原會話一致。
- 分支的 `external_chat_id` 會清空，因此 Discord／WhatsApp 的聊天室不會接上分支；provider／model／工作目錄沿用原會話，token 統計從零開始。
- **檔案快照（checkpoint）不會複製**：分支裡 `/rollback` 看不到 fork 之前的檔案。若想把檔案還原到 fork 前的狀態，請回**原會話**執行 `/rollback`；fork 之後在分支裡的修改則由分支自己的 checkpoint 記錄。
- 對同一來源可以多次 `/fork`，每次都是新的會話。

### 3-3 聊天軟體裡的 Slash 指令（Discord／WhatsApp）

透過 gateway 聊天時，指令由 gateway 處理，清單與終端機略有不同：

| 指令 | 說明 |
|---|---|
| `/help` 或 `/?` | 顯示聊天指令說明 |
| `/stop` | 取消目前正在跑的回合 |
| `/new` 或 `/reset` | 開新會話（同一個聊天室） |
| `/status` | 會話、provider／model、effort、token、審批模式 |
| `/compress` | 立刻壓縮歷史 |
| `/model [provider:]<model>` | 不給參數時顯示目前模型；給參數則切換 |
| `/undo` | 刪除最近一個回合 |
| `/retry` | 撤銷最近一個回合，並重新執行同一個提示詞 |
| `/export` | 把目前會話以 Markdown 傳回聊天室（密鑰已遮罩） |
| `/effort [off\|low\|medium\|high\|xhigh]` | 顯示或切換這個聊天室的推理強度 |
| `/skills` | 列出技能 |
| `/memory` | 顯示兩份記憶檔的內容與使用率 |
| `/yolo [on\|off\|ask\|ask-all\|deny]` | 設定這個聊天室的審批模式 |

另外，審批提示可直接用文字回覆：

```text
approve <id>     # 允許一次
always <id>      # 這個會話都允許
deny <id>        # 拒絕
```

> 聊天軟體的 `/export` 會直接把 Markdown 貼回聊天室；想存成檔案請在終端機使用 `/export 檔名.md`。`/undo`、`/retry` 在兩邊行為一致。
>
> 收到語音訊息時，若啟用 `stt.enabled`，會先自動轉錄成 `[語音轉錄] ...` 再交給 Agent（見 [8-19](#8-19-語音訊息自動轉文字stt)）。

### 3-4 常用 CLI 子指令

| 指令 | 用途 |
|---|---|
| `go-agent setup` | 互動式新手引導精靈（推薦） |
| `go-agent config init [--force]` | 建立家目錄與初始檔案 |
| `go-agent config show` | 印出有效設定（密鑰遮蔽） |
| `go-agent config get <dot.key>` | 讀取單一設定，例如 `model` |
| `go-agent config set <dot.key> <value>` | 驗證並寫入設定 |
| `go-agent model show` | 顯示 provider／model／base_url／context_window |
| `go-agent model set [provider:]<model>` | 切換並儲存模型 |
| `go-agent login <provider>` | 以訂閱帳號 OAuth 登入（`claude`／`codex`／`gemini`／`antigravity`，見 [8-21](#8-21-用訂閱帳號登入claudechatgptgeminiantigravity)） |
| `go-agent auth status` | 顯示訂閱登入狀態、帳號與到期時間 |
| `go-agent logout <provider>` | 刪除該 provider 的訂閱憑證 |
| `go-agent service install` | 把 gateway 安裝成登入後自啟的服務（見 [8-20](#8-20-常駐服務開機自啟與優雅關機)） |
| `go-agent profile …` | 管理隔離 Profile（list／current／create／use／delete） |
| `go-agent acp` | 以 ACP（stdio）模式啟動，供編輯器整合 |
| `go-agent sessions list [--limit 20]` | 列出會話 |
| `go-agent sessions search "<關鍵字>" [--limit 10]` | 全文搜尋所有歷史訊息 |
| `go-agent sessions delete <id>` | 刪除會話與其訊息 |
| `go-agent goal "<目標>" --verify "<指令>" [--max-cycles N]` | 自動修到驗證指令結束碼 0（見 [8-17](#8-17-目標迴圈goal-與-go-agent-goal)） |
| `go-agent backup [-o <path>]` | 打包設定、記憶、技能與 state.db（排除 .env／auth／whatsapp.db，見 8-23） |
| `go-agent skills list` | 列出技能 |
| `go-agent skills view <name> [support-file]` | 查看技能內容或附屬檔案 |
| `go-agent skills install <owner/repo-or-url>` | 從 GitHub 安裝技能 |
| `go-agent cron …` | 管理定時任務（見 [8-11](#8-11-cron-定時任務)） |
| `go-agent webhook serve`／`go-agent webhook runs` | 入站 webhook 端點與執行紀錄（見 [8-11b](#8-11b-外部-webhook-觸發)） |
| `go-agent gateway …` | 啟動聊天 gateway 與排程器（見第 4、5 節） |
| `go-agent whatsapp version [--latest\|--set V\|--clear]` | 查看／指定 WhatsApp 用戶端版本（見第 5 節「版本過舊」） |
| `go-agent serve [--listen addr]` | 啟動唯讀本機儀表板（見 8-25） |

設定值是「點號路徑」，字串陣列用逗號分隔：

```bash
./go-agent config set gateway.discord.allowed_user_ids "123456789012345678,987654321098765432"
./go-agent config set gateway.whatsapp.allowed_phones "+886912345678,+14155550123"
```

---

## 4. Discord Bot 從零開始

這一節假設你完全沒做過 Discord Bot。照順序做即可。

### 最快路徑：交給 `go-agent setup`

執行 `go-agent setup`，在 Step 4/6 選「是」，貼上 Bot Token。精靈會自動驗證 Token、檢查 Message Content Intent、印出邀請連結，並用 Bot 擁有者的 User ID 當白名單建議。你只要在 Discord 點邀請連結把 Bot 拉進伺服器即可。

以下是手動流程，適合想自己掌控每一步的人。

### Step 1：建立 Application 與 Bot

1. 開啟 [Discord Developer Portal](https://discord.com/developers/applications)。
2. 右上角 **New Application** → 取個名字 → 同意條款 → **Create**。
3. 左側選 **Bot** → **Reset Token**（或 Add Bot）→ **Copy** 複製 Bot Token。
   - Token 只會完整顯示一次，先貼到安全的地方。
   - **不要把 Token 貼進聊天、截圖或 Git。**

### Step 2：兩個新手最常踩的地雷（一定要做）

> ⚠️ **地雷 1：必須開啟 `Message Content Intent`**
>
> 路徑：**Bot** 頁面 → **Privileged Gateway Intents** → 打開 **Message Content Intent** → **Save Changes**。
>
> 沒有開啟時，`setup` 精靈會直接警告你；手動設定的話，Bot 可能上線卻完全看不到頻道訊息。

> ⚠️ **地雷 2：必須關閉 `Requires OAuth2 Code Grant`**
>
> 路徑：**Bot** 頁面 → **Authorization Flow** → 把 **Requires OAuth2 Code Grant** 關掉。
>
> 如果它是開啟的，你點邀請連結時會看到：
>
> ```text
> Integration requires code grant.
> ```
>
> 關掉後重新整理邀請頁即可。

順便建議：

- **Public Bot** 若只有你自己要用，可以關閉，避免別人也能邀請。
- 不需要在 Portal 設定 Slash Commands；`go-agent` 的聊天指令是文字比對，不是 Discord Application Commands。

### Step 3：把 Token 放進 `.env`

```dotenv
DISCORD_BOT_TOKEN=你的BotToken
```

```powershell
notepad "$HOME\.go-agent\.env"
```

```bash
nano ~/.go-agent/.env
```

> 想用別的變數名稱，設定 `gateway.discord.token_env`，例如 `DISCORD_BOT_TOKEN_WORK`，並在 `.env` 使用同名變數。

### Step 4：取得你的 User ID 並加入白名單

Discord 的權限是 **deny by default**：`allowed_user_ids` 是空的，就沒有人能和 Bot 對話。

1. 打開 Discord 使用者設定 → **Advanced**（進階）→ 開啟 **Developer Mode**（開發者模式）。
2. 在成員列表或訊息上對自己按右鍵 → **Copy User ID**。
3. 寫進設定：

```powershell
.\go-agent.exe config set gateway.discord.allowed_user_ids "你的UserID"
.\go-agent.exe config set gateway.discord.enabled true
```

```bash
./go-agent config set gateway.discord.allowed_user_ids "你的UserID"
./go-agent config set gateway.discord.enabled true
```

> 注意：這裡要填 **User ID（純數字）**，不是使用者名稱、不是 `@handle`、也不是 Bot 自己的 ID。
>
> `setup` 會自動建議 **Bot 擁有者**的 User ID。如果你不是擁有者（例如幫朋友架 Bot），務必改成自己的 ID。

多位授權使用者（逗號分隔）：

```bash
./go-agent config set gateway.discord.allowed_user_ids "111111111111111111,222222222222222222"
```

想限制 Bot 只能在某些頻道被 @ 時才回應，可額外加白名單頻道（右鍵頻道 → Copy Channel ID）：

```bash
./go-agent config set gateway.discord.allowed_channel_ids "333333333333333333"
```

規則如下：

- **私訊（DM）**：只要你的 User ID 在白名單就會回應。
- **伺服器頻道**：你的 User ID 必須在白名單，而且訊息必須 **@Bot**，或該頻道在 `allowed_channel_ids` 裡。
- Bot 訊息、其他機器人、Bot 自己一律忽略。

### Step 5：邀請 Bot 進入你的私人伺服器

把下面的 `<APP_ID>` 換成 **General Information** 頁面上的 **Application ID**：

```text
https://discord.com/oauth2/authorize?client_id=<APP_ID>&permissions=68608&scope=bot
```

`permissions=68608` 是最小文字權限組合：

- View Channels（看得到頻道）
- Send Messages（能說話）
- Read Message History（讀得到歷史訊息）

你必須在目標伺服器有 **Manage Server** 權限才能邀請。選好伺服器 → **Authorize**。

> 如果出現 `Integration requires code grant.`，回到 Step 2 的地雷 2。用 `setup` 產生的邀請連結則已包含所需權限。

### Step 6：啟動 Gateway 並測試

```powershell
.\go-agent.exe gateway status
.\go-agent.exe gateway start
```

```bash
./go-agent gateway status
./go-agent gateway start
```

`gateway start` 會同時啟動：

- 已啟用的 Discord adapter
- 已啟用的 WhatsApp adapter（如果有）
- Cron 排程器（永遠啟動）

啟動時會印出白名單數量、Cron 任務數與審批模式。按一次 `Ctrl+C` 即可關閉：gateway 會先停止接收新訊息，最多等 15 秒讓進行中的回覆、工具與資料庫寫入完成，然後才結束。

> 想讓 gateway 開機自動啟動、崩潰後自動重啟，可安裝成系統服務：`go-agent service install`（見 [8-20](#8-20-常駐服務開機自啟與優雅關機)）。

測試方式：

1. **私訊 Bot**：直接打「你好」。
2. **伺服器頻道**：`@你的Bot 你好`。
3. 送一個需要跑指令的要求，觀察是否跳出 **Approve Once / Allow Session / Deny** 按鈕。

### Discord 上的實際體驗

Discord adapter 採用現代化的 [`disgoorg/disgo`](https://github.com/disgoorg/disgo) 實作，體驗比舊版更即時：

| 行為 | 實際情況 |
|---|---|
| 輸入中提示 | 有，回合進行中會持續顯示 typing |
| 工具執行進度 | 同一則訊息會**即時更新**工具進度與串流文字（Live Edit），不用等全部跑完 |
| 回覆長度 | 超過 Discord 上限會自動分段（約 1950 字元一段） |
| 危險指令審批 | 原生按鈕：Approve Once／Allow Session／Deny；只有提出請求的人能按 |
| 文字審批 | 也可回覆 `approve <id>`／`always <id>`／`deny <id>`；60 秒未回覆視同拒絕 |
| 圖片 | 支援 PNG／JPEG／WebP／GIF；每則訊息最多 4 張、每張上限 5 MiB，只從 Discord CDN 下載 |
| 其他附件 | 文件、壓縮檔、語音等非圖片附件不會送給模型 |
| 回傳檔案 | Agent 可用 `send_media` 把工作目錄內的圖片或文件送回同一聊天室；單檔上限 8 MiB，不需審批 |
| Slash 指令 | 見 [3-3](#3-3-聊天軟體裡的-slash-指令discordwhatsapp) |

> 同一個聊天室的訊息會排隊依序處理；不同聊天室可以並行。

---

## 5. WhatsApp 設定指南

`go-agent` 內建 WhatsApp Multi-Device 支援，**不需要 Node.js**，直接在終端機掃 QR Code 配對。`go-agent setup` 的 Step 5/6 也能幫你完成以下設定。

### Step 1：決定誰可以和 Bot 說話

WhatsApp 一樣是 **deny by default**。你有兩種安全用法：

#### 用法 A：只在自己的「傳訊息給自己」聊天室使用（最安全，推薦先試）

```bash
./go-agent config set gateway.whatsapp.enabled true
./go-agent config set gateway.whatsapp.allow_self_chat true
```

這樣 Bot 只會處理「你自己傳給自己」的訊息，不會回應你傳給別人的內容。

#### 用法 B：允許特定電話號碼

```bash
./go-agent config set gateway.whatsapp.allowed_phones "+886912345678,+14155550123"
```

- 號碼請包含國碼。
- 比對時只比數字，`+886-912-345-678`、`+886912345678` 視為相同。
- 進階用法：`allowed_jids` 可填完整 JID，例如 `886912345678@s.whatsapp.net`。
- 狀態廣播（Status）與電子報（Newsletter）永遠不會被處理。

### Step 2：用終端機掃 QR Code 配對

```bash
./go-agent gateway whatsapp-login
```

終端機會顯示 QR Code。用手機：

1. 打開 WhatsApp。
2. 進入 **設定** → **已連結的裝置**（Linked devices）。
3. 點 **連結裝置**（Link a device）。
4. 掃描終端機上的 QR Code。

成功後會顯示 `WhatsApp pairing complete.`。QR Code 有時間限制（畫面會顯示剩餘秒數），整個流程最多等 3 分鐘；逾時就重新執行一次。

> 如果顯示 `WhatsApp already paired as …`，代表這個家目錄已經配對過，不需要再掃。
> 終端機視窗太小會讓 QR Code 擠壓變形；請放大視窗或字型後再試。

### Step 3：啟動 Gateway

```bash
./go-agent gateway start
```

這一個程序會同時跑 WhatsApp、Discord（如果啟用）與 Cron。只想跑排程器、不開任何聊天 adapter：

```bash
./go-agent gateway start --cron-only
```

### Step 4：開始聊天

- 用「用法 A」：在 WhatsApp 搜尋自己（或「傳訊息給自己」），直接傳訊息，Bot 會在同一對話回覆。
- 用「用法 B」：白名單號碼傳訊息給 Bot 的門號即可。
- 群組：只處理白名單成員送出的訊息，回覆會回到該群組；建議先從私訊或自己聊天測試。

### WhatsApp 上的實際體驗

| 行為 | 實際情況 |
|---|---|
| 文字訊息 | 支援 |
| 圖片 | 支援 PNG／JPEG／WebP／GIF（單張上限 5 MiB）；圖片說明文字（caption）會一起送給模型 |
| 語音／貼圖／文件 | 不會解析內容；沒有文字也沒有可用圖片就忽略 |
| 已讀／輸入中 | 會顯示 composing 狀態 |
| 回傳檔案 | Agent 可用 `send_media` 送回工作目錄內的檔案；圖片上限 5 MiB、文件上限 16 MiB，可附 caption |
| 危險指令審批 | 以文字回覆：`approve <id>`／`always <id>`／`deny <id>`；60 秒未回覆視同拒絕 |
| Slash 指令 | 見 [3-3](#3-3-聊天軟體裡的-slash-指令discordwhatsapp) |

### 讓 Bot 回傳檔案（send_media）

在 Discord 或 WhatsApp 聊天室裡，直接自然地下指令即可，例如「把剛剛產生的 chart.png 傳給我」、「做完 CSV 後傳回來」。

- 只會讀取**工作目錄內**的檔案；`..`、指向工作目錄外的絕對路徑與 symlink 一律拒絕。
- 一次一個檔案。PNG／JPEG／WebP 會自動當圖片傳送；其他類型（CSV、PDF、patch、壓縮檔……）以文件傳送，也可用 `as=file`／`as=image` 指定。
- 大小上限：Discord 一律 8 MiB；WhatsApp 圖片 5 MiB、文件 16 MiB。超過時工具會回報實際大小、上限與建議（例如改用 `as=file`）。
- 敏感檔名會被拒絕：`.git/`、`.ssh/`、`.aws/`、`.gnupg/` 內的檔案、`.env*`、`id_rsa` 等金鑰（含 `.pub`）、`.pem`／`.key`／`.p12`／`.pfx`／`.kdbx`、`credentials.json`、`mcp_tokens.json`、`whatsapp.db`、`.netrc`、`.git-credentials` 等。
- 不需人工審批；檔案只會回到目前這段對話，模型無法指定其他聊天室。
- 副代理（`delegate_task` 的子代理）沒有 `send_media`。
- 注意：這是名稱黑名單，先把敏感檔複製或改名再送出仍可繞過；請勿把密鑰放在工作目錄。

### 重新配對或換帳號

`gateway whatsapp-login` 發現已有配對裝置時會直接結束。若要改綁其他帳號：

1. 先停止 `gateway start`（`Ctrl+C`）。
2. 備份 `~/.go-agent/whatsapp.db`。
3. 刪除 `~/.go-agent/whatsapp.db`。
4. 重新執行 `gateway whatsapp-login`。

> 刪除 `whatsapp.db` 只會清除配對金鑰，不會刪除 `state.db` 裡的會話、記憶或技能。但仍建議先備份整個家目錄。

### 用戶端版本過舊（405）

WhatsApp 會以 405 關閉連線表示「用戶端版本太舊」。go-agent 會自動處理：

1. 向 `web.whatsapp.com` 查詢目前最新的 web 用戶端版本。
2. 寫入 `~/.go-agent/version-override.json`（重啟後仍有效）。
3. 用新版本重連一次。同一次啟動只會自動嘗試一次；仍失敗就停止，交由 service manager 重試。

也可以手動管理：

```sh
./go-agent whatsapp version                   # 顯示內建版本與目前覆寫
./go-agent whatsapp version --latest          # 查詢 WhatsApp 目前最新版本
./go-agent whatsapp version --set 2.3000.1023 # 手動指定並寫入覆寫檔
./go-agent whatsapp version --clear           # 移除覆寫，回到二進位內建版本
```

> 若更新版本後仍被 405 拒絕，通常代表 WhatsApp 改動了連線協議；請先升級 go-agent 本體。

---

## 6. 讓 Agent 越用越聰明

`go-agent` 的「學習」不是重新訓練模型，而是把重要資訊寫進**可讀、可編輯的 Markdown 檔案**，下次開新會話時自動載入；開啟背景學習後，這件事還會自己發生。

### 6-1 記憶：`MEMORY.md` 與 `USER.md`

| 檔案 | 內容 | 預設上限 |
|---|---|---|
| `~/.go-agent/memories/MEMORY.md` | Agent 自己的長期筆記：專案背景、常用指令、踩過的坑 | 2200 字元 |
| `~/.go-agent/memories/USER.md` | 關於你的偏好：語言、作業系統、回覆風格、工作習慣 | 1375 字元 |

#### 怎麼自然地叫它記住？

不需要背工具名稱，直接說：

```text
記住：我主要用 Windows 11 + PowerShell 7，回覆請用繁體中文。
```

```text
把「這個專案用 pnpm，不要用 npm」記到你的長期記憶。
```

```text
更新你的記憶：舊的部署指令已經改成 make deploy。
```

Agent 會透過 `memory` 工具執行 `read`／`add`／`replace`／`remove`。你可以隨時用 `/memory` 查看使用量；聊天軟體會直接顯示內容。

#### 背景自動學習

開啟後（`memory.background_review: true`，`setup` 也會問），Agent 會在**使用過工具的回合結束後**，另外啟動一個隔離的背景審查：判斷這一輪有哪些值得長期保留的資訊，直接更新 `MEMORY.md`／`USER.md`。

```bash
./go-agent config set memory.background_review true
```

- 不會阻塞你的對話，也不需要你批准。
- 只有實際用到工具的回合才會觸發，避免閒聊也亂寫記憶。
- `guest` Profile 預設關閉背景學習。

#### 寫入審批（選用）

想先看過再讓背景審查寫入時，開啟 `memory.write_approval`（技能對應 `skills.write_approval`）：

```bash
./go-agent config set memory.write_approval true
./go-agent config set skills.write_approval true
```

開啟後，背景審查對記憶／技能的寫入會暫存在 `<home>/memories/pending/` 與 `<home>/skills/.pending/`，不會直接生效。用 `/memory pending`、`/skills pending`（或 `go-agent memory pending`、`go-agent skills pending`）檢視 diff，再以 `/memory approve all`、`/skills approve all`（或 `<id>`）核准，或 `discard` 丟棄。你直接請 Agent 寫入的內容不受此限制，仍會立即生效。
- 想完全手動控制，就保持 `false`，需要時再叫它記住。

#### 為什麼有字數上限？

記憶會整份放進每次的系統提示詞。上限存在的目的：

- 控制 token 成本。
- 讓提示詞保持穩定，保護供應商的 prompt cache，省錢也更快。
- 逼 Agent 篩選真正長期有用的資訊。

記憶滿了怎麼辦？請它「先移除過時的項目，再新增」，或直接編輯那兩個 Markdown 檔。

> ⚠️ 記憶快照是在**會話開始時**凍結的。你在這次對話中請它記住的內容，通常要**下一個新會話**才會完整反映在系統提示詞裡；當前會話仍可透過工具讀寫檔案。背景學習的更新也遵循同樣規則。

### 6-2 技能：`SKILL.md`

技能是「可重複使用的操作手冊」。和記憶不同，技能只在需要時載入，不會佔用每次對話的上下文。

#### 怎麼叫它建立技能？

```text
把我們剛才部署到 staging 的步驟整理成一個技能，名稱叫 deploy-staging。
```

```text
建立一個技能叫 release-check：先跑測試、再檢查 CHANGELOG、最後打 tag。
```

Agent 會使用 `skill_manage` 工具，動作包含：

| 動作 | 作用 |
|---|---|
| `create` | 建立 `SKILL.md`（名稱需符合 `^[a-z0-9][a-z0-9_-]{0,63}$`） |
| `patch` | 精確替換技能內容中的一段文字（必須只匹配一次） |
| `write_file` | 在 `references/`、`scripts/`、`templates/`、`assets/` 下寫附屬檔案 |
| `delete` | 刪除技能 |

#### 從 GitHub 一鍵安裝技能

```bash
# owner/repo
./go-agent skills install owner/repo

# 完整 GitHub URL（也支援 /tree/<ref>/<subpath>）
./go-agent skills install https://github.com/owner/repo

# 只安裝 repo 裡某個子目錄，並放進分類資料夾
./go-agent skills install owner/repo/sub/path --category devops/containers

# 覆蓋同名技能
./go-agent skills install owner/repo --overwrite

# 安裝時略過安全警告（只對你信任的來源使用）
./go-agent skills install owner/repo --allow-warnings
```

精靈會下載 repo 的 tarball，找出其中所有 `SKILL.md`（連同 `references/`、`scripts/`、`templates/`、`assets/`）並安裝到 `~/.go-agent/skills/`（或指定 Profile 的 skills 目錄）。

安裝前會做兩層防護：

1. **壓縮檔驗證**：拒絕符號連結、絕對路徑、`..` 路徑穿越、超過大小或檔案數上限的內容。
2. **內容安全掃描**：偵測提示詞注入（要求忽略系統指令、洩漏系統提示）、`curl | sh`、讀取 `.ssh`／`.env`／憑證檔、把環境變數送到網路等可疑模式。

**只要有任何警告，預設會拒絕安裝**；確認來源可信後才加 `--allow-warnings`。

#### 技能資料夾長什麼樣子？

```text
~/.go-agent/skills/
└── devops/                    # 可選的分類資料夾
    └── deploy-staging/
        ├── SKILL.md           # 必要：frontmatter + 操作說明
        ├── references/
        │   └── rollback.md
        ├── scripts/
        │   └── smoke-test.sh
        └── templates/
            └── release-notes.md
```

`SKILL.md` 範例：

```markdown
---
name: deploy-staging
description: 將目前分支部署到 staging，並執行 smoke test
tags: [deploy, staging]
platforms: [windows, linux, darwin]   # 可省略；省略表示全平台
---

# Deploy to staging

1. 確認目前分支與工作區乾淨。
2. 執行 `make test`。
3. 執行 `make deploy-staging`。
4. 執行 `scripts/smoke-test.sh`，失敗就回報並停止。
```

重點：

- **漸進式揭露**：系統提示詞只放技能名稱與一句描述；完整內容要等 Agent 呼叫 `skill_view` 才載入。
- 支援 `references/`、`scripts/`、`templates/`、`assets/` 四種附屬資料夾。
- 同名技能以 `~/.go-agent/skills/` 為主；`skills.extra_dirs` 可以掛載其他技能資料夾。
- `skills.disabled` 可以隱藏指定技能。
- 新安裝的技能在**新會話**會出現在索引中；當前會話仍可用 `/skills` 或請它列出。

#### 用 CLI 檢查

```bash
./go-agent skills list
./go-agent skills view deploy-staging
./go-agent skills view deploy-staging references/rollback.md
```

#### 技能使用度與自動整理

`go-agent` 會在 `state.db` 的 `skill_meta` 記錄每個技能的建立時間、來源（`user`＝你安裝或手動放入；`agent`＝Agent 自己建立）與使用次數。Agent 每次用 `skill_view` 讀取技能就算一次使用；`skills list` 會標出 Agent 建立且已久未使用的技能為 `(stale)`。

想清掉 Agent 累積的過時技能：

```bash
./go-agent skills curate --dry-run   # 只報告會做什麼
./go-agent skills curate             # 標記 stale／封存
./go-agent skills restore <name>     # 從封存還原
```

- 只處理 **Agent 建立**的技能；你安裝或手動放入的技能永遠不會被動到。
- 超過 **14 天**未使用 → 標記 `stale`；超過 **30 天** → 移到 `skills/.archive/`（保留分類路徑），不再出現在技能索引。
- `skills restore` 會搬回原本位置；同名技能已存在時拒絕覆蓋。

#### 技能寫入審批

`skills.write_approval: true` 時，背景審查對技能的 `create`／`patch`／`write_file`／`delete` 會先暫存到 `skills/.pending/`，用 `go-agent skills pending` 檢視、`approve <id|all>` 套用、`discard <id|all>` 丟棄。你直接請 Agent 做的技能變更不受影響。

### 6-3 跨會話搜尋：`session_search`

所有訊息都存在 `state.db`，並建立 FTS5 全文索引；**即使訊息已被壓縮出上下文，仍然搜得到**。

直接對 Agent 說：

```text
搜尋我們以前討論過的 postgres migration，找出當時用的指令。
```

Agent 會使用 `session_search`（預設回傳 8 筆，最多 25 筆；預設不包含當前會話）。

用 CLI：

```bash
./go-agent sessions search "postgres migration" --limit 10
./go-agent sessions list --limit 20
./go-agent sessions delete <session-id>
```

搜尋範圍包含終端機、Discord、WhatsApp、Cron 產生的所有會話。想讓「換句話說」也搜得到，可另外啟用語意召回（見 [8-26](#8-26-語意記憶召回)）；未啟用時就是純關鍵字搜尋。

### 6-4 專案規則檔：`.go-agent.md`、`AGENTS.md`、`CLAUDE.md`

新會話啟動時，`go-agent` 會從目前工作目錄往上尋找，直到 Git 根目錄，依優先順序載入**第一個命中的規則檔**：

`.go-agent.md` → `AGENTS.override.md` → `AGENTS.md` → `CLAUDE.md`

- 每個目錄內依上述順序取第一個；同一目錄中優先序高者勝出。
- 找到就停止，不會同時載入多個根層規則檔；內容上限 16 KB。
- 不在 Git 儲存庫內時，只檢查工作目錄本身，不會往上找。
- 內容會放進系統提示詞的「Project instructions」區塊；只在新會話建立時讀取，改了規則檔要開新會話才生效。

在大型 Monorepo 中，讀取子目錄檔案時還會漸進式載入局部規則：

- Agent 用 `read_file` 讀取 `pkg/api/handler.go` 時，會依序檢查 `pkg/`、`pkg/api/` 是否含有 `AGENTS.md` 或 `.go-agent.md`（`.go-agent.md` 優先）。
- 找到的內容以一次性系統訊息附加到對話（同一目錄每個會話只注入一次），終端機會顯示 `loaded local project instructions: …` 通知。
- 只會讀取工作區內的檔案；讀取工作區外的絕對路徑不會觸發注入。

把專案慣例寫進這些檔案（例如「一律跑 `go test ./...`」、「不要動 `vendor/`」），Agent 每次都會先看到，不必在每個會話重講。

---

## 7. 安全機制白話解說

### 7-1 四種終端機審批模式

Agent 可以執行終端機指令。為了避免它亂跑危險命令，`go-agent` 有一層審批守門員：

| 模式 | 一般指令 | 危險指令 | 適合誰 |
|---|---|---|---|
| `ask`（預設） | 直接執行 | 詢問你 | 大多數人；平衡安全與順暢 |
| `ask-all` | 詢問你 | 詢問你 | 想逐條檢查每條指令的人 |
| `deny-dangerous` | 直接執行 | 直接拒絕 | 無人值守、Cron、背景執行、訪客 |
| `yolo` | 直接執行 | 直接執行 | 只在你完全信任的環境短暫使用 |

切換方式：

```bash
# 永久寫入設定檔
./go-agent config set approval_mode ask

# 只影響這次執行
./go-agent --yolo

# 只影響目前會話／聊天室
/yolo deny
/yolo ask-all
/yolo yolo
```

TUI 的審批視窗按鍵：`y` 允許一次、`a` 本次會話允許、`n`／`Esc` 拒絕。
Plain REPL 會問 `[y] allow once  [a] allow session  [N] deny`。
`-q` 且 stdin 不是終端機時（管線、CI），危險指令會**自動拒絕**，不會卡住等你輸入。

> `guest` Profile 會強制使用 `deny-dangerous`，而且沒有 gateway、MCP 與子代理，適合把 Agent 借給別人試玩。

#### 哪些算「危險」？

分類器同時涵蓋 POSIX shell 與 Windows cmd／PowerShell，例如：

- `rm -rf`、`Remove-Item -Recurse -Force`、`del /s`、`rd /s`
- `sudo`、`su`、`runas`、`Start-Process -Verb RunAs`
- `curl ... | sh`、`Invoke-Expression`、`iex`
- `git push --force`、`git reset --hard`、`git clean -fd`
- `mkfs`、`dd if=`、`format`、`diskpart`
- `shutdown`、`reboot`、`Stop-Computer`
- `reg delete`、`chmod -R 777 /`

### 7-2 Gateway 的白名單（Deny by Default）

| 平台 | 預設行為 | 要設定什麼 |
|---|---|---|
| Discord | 空白名單 = 所有人被忽略 | `gateway.discord.allowed_user_ids`（必填）；`allowed_channel_ids`（選填） |
| WhatsApp | 空白名單 = 所有人被忽略 | `allowed_phones`／`allowed_jids`，或 `allow_self_chat: true` |

Discord 的規則再強調一次：**User ID 必須在白名單**；伺服器頻道還需要 **@Bot** 或頻道在白名單；私訊只需要 User ID。其他 Bot 一律忽略。

WhatsApp 的規則：只處理白名單號碼，或（開啟 `allow_self_chat` 時）你自己的「傳訊息給自己」聊天室。

白名單只決定「誰能下指令」。`send_media` 只會把檔案回傳到目前這段聊天室，但群組聊天中的提示注入仍可能要求 Agent 傳送工作目錄內的檔案——請勿在工作目錄放密鑰，並留意不信任的群組成員。

### 7-3 密鑰處理與自動遮罩

| 項目 | 行為 |
|---|---|
| API Key／Bot Token | 只放在 `~/.go-agent/.env`，不要放 `config.yaml` |
| 訂閱 OAuth 憑證 | `~/.go-agent/auth/<provider>.json`（0600）；登入後存取與更新權杖會即時註冊到遮罩層 |
| `.env` 載入 | 啟動時讀入程序環境；**已存在的環境變數優先**，不會被檔案覆蓋 |
| `config show` | 不印 API Key；MCP 的 `env`／`headers` 中名稱像 token、secret、password、api_key、authorization 的值會顯示 `***` |
| Agent 工具輸出 | 內建密鑰遮罩層：從 `.env` 載入的值與常見密鑰格式會替換成 `[REDACTED]` |
| `/export` | 匯出的 Markdown 同樣會先遮罩 |

遮罩涵蓋的常見格式包括：

- OpenAI／Anthropic／OpenRouter 的 `sk-…` Key
- GitHub Token（`ghp_`、`github_pat_`）
- Slack Token（`xox…`）
- Google OAuth（存取權杖 `ya29.`、更新權杖 `1//`、用戶端密鑰 `GOCSPX-`）
- AWS Access Key（`AKIA…`）
- Discord Bot Token
- PEM 私鑰
- `Authorization: Bearer/Basic/Bot …` 標頭
- 連線字串中的密碼（`scheme://user:password@host`）
- 形似 `SOMETHING_TOKEN=…`／`API_KEY=…` 的環境變數指派

> ⚠️ **遮罩是防禦縱深，不是許可證。**
> 不要故意叫 Agent 讀 `.env` 或把密鑰貼進對話；非標準格式的密鑰仍可能漏掉。
> 如果你懷疑 Key 外洩：立刻到供應商後台撤銷／輪替，並更新 `.env`。
> 不要把家目錄提交到 Git；`.env`、`auth/`、`whatsapp.db`、`state.db` 都屬於私人資料。

### 7-4 Docker 容器沙盒

想再隔離一層，可以讓指令在 Docker 容器裡跑：

```bash
./go-agent config set sandbox.backend docker
```

啟用後，**終端機工具與 `run_go`** 都會透過 Docker 執行，預設防護如下：

| 設定 | 預設 | 說明 |
|---|---|---|
| `sandbox.image` | `alpine:3.20` | 容器映像 |
| `sandbox.network` | `none` | 容器沒有網路 |
| `sandbox.mount_work_dir` | `true` | 把工作目錄掛到 `/workspace` 並在裡面執行 |
| `sandbox.read_only_root` | `true` | 根檔案系統唯讀，只有 `/tmp` 是可寫的 tmpfs |
| `sandbox.memory_limit` | `512m` | 記憶體上限 |
| `sandbox.cpu_limit` | `1.0` | CPU 上限 |
| `sandbox.pids_limit` | `128` | 行程數上限 |
| `sandbox.shell` | `sh` | 容器內使用的 shell |
| `sandbox.docker_binary` | `docker` | Docker 執行檔路徑 |

注意事項：

- 主機必須安裝 Docker，而且 `docker` 指令可用。
- 容器裡只有映像自帶的工具（`alpine` 很精簡）；需要 `git`、`node`，或在沙盒內使用 `run_go` 時，請換成含對應工具鏈的映像（例如 `golang:alpine`）。
- 啟用 Docker 沙盒時，背景行程工具 `process_manage` 會自動停用（避免在主機端繞過容器隔離）。
- 網路預設關閉；需要套件下載時再改 `sandbox.network`，並自行評估風險。
- 沙盒不取代審批：危險指令仍會依 `approval_mode` 詢問或拒絕。

### 7-5 審批與沙盒的關係

- 審批守門員決定「這條指令准不准跑」。
- 沙盒決定「准跑的指令在哪裡跑」。
- 兩者可以同時開：`approval_mode: ask` + `sandbox.backend: docker` 是最平衡的組合。

---

## 8. 進階功能

### 8-1 多 Profile 隔離與 Guest Profile

**Profile 就是一座完全獨立的島嶼。** 每個 Profile 擁有自己的：

- `config.yaml`（provider、model、審批模式、sandbox…）
- `.env`（自己的 API Key、Bot Token）
- `state.db`（會話、歷史、Cron）
- `SOUL.md`（人格）
- `memories/`（記憶）
- `skills/`（技能）

兩個 Profile 之間**不會共用會話、記憶、技能、金鑰或 gateway 憑證**。適合「工作／個人分開」、「借人試玩」、「測試新模型不想污染主環境」。

#### 基本操作

```bash
# 列出所有 Profile；* 代表目前預設
./go-agent profile list

# 看目前使用哪個 Profile、它的家目錄在哪
./go-agent profile current

# 建立 work，並複製主 Profile 的 LLM API Key（不會複製 Discord／WhatsApp Token）
./go-agent profile create work --copy-env

# 這次執行使用 work
./go-agent --profile work

# 把 work 設為今後的預設
./go-agent profile use work

# 之後直接執行就是 work
./go-agent

# 刪除 Profile（預設 Profile 不能刪；使用中的要加 --force）
./go-agent profile delete work --force
```

新 Profile 會沿用主 Profile 的 `provider`、`model`、`base_url`、`api_key_env` 與 `retry`／`fallback` 設定，開箱就能用同一個模型；但審批模式、記憶、gateway 與 MCP 都從預設值開始。

`profile list` 會顯示名稱、模型、審批模式、沙盒後端與家目錄：

```text
  NAME             MODEL                APPROVAL         SANDBOX  HOME
* default          claude-sonnet-4-5    ask              local    C:\Users\you\.go-agent
  work             gpt-4o              ask              local    C:\Users\you\.go-agent\profiles\work
  guest            gpt-4o              deny-dangerous   local    C:\Users\you\.go-agent\profiles\guest
```

選擇優先順序：

1. `--profile <名稱>`（只影響這次執行）
2. 環境變數 `GO_AGENT_PROFILE`
3. `go-agent profile use` 記下的預設
4. `default`（也就是家目錄本身）

```bash
GO_AGENT_PROFILE=work ./go-agent
GO_AGENT_PROFILE=work ./go-agent gateway start
```

> Profile 實際位置是 `<家目錄>/profiles/<名稱>/`。`default` 比較特別：它就是家目錄本身，不是 `profiles/default`。
>
> `--copy-env` 只會複製 `OPENAI_API_KEY`、`ANTHROPIC_API_KEY`、`OPENROUTER_API_KEY`（以及你自訂的 `api_key_env`）。**Discord／WhatsApp Token 永遠不會被複製。**

#### Guest Profile：安全借人試玩

建立一個名為 `guest` 的 Profile，會自動套用「訪客鎖定」預設：

```bash
./go-agent profile create guest --copy-env
./go-agent --profile guest
```

也可以幫其他名字套用訪客預設：

```bash
./go-agent profile create visitor --preset guest
```

訪客 Profile 的限制：

| 限制 | 效果 |
|---|---|
| `approval_mode: deny-dangerous` | 危險指令一律拒絕，不會跳出審批 |
| 背景學習關閉 | 不會自動寫記憶 |
| 子代理關閉（`max_depth: 0`） | 不能再用 `delegate_task` 擴散 |
| Gateway 全部關閉 | 沒有 Discord／WhatsApp，不能對外發訊息 |
| MCP 清空 | 不會載入任何外部工具伺服器 |
| 專屬 `SOUL.md` | 明確告訴模型：你是訪客、看不到主人的記憶與資料 |

它不會載入主人的記憶、歷史、技能與設定；這不是「同一顆大腦換個稱呼」，而是**另一個完全獨立的 go-agent 家目錄**。

> ⚠️ **安全邊界提醒：** Profile 隔離的是 `go-agent` 的設定、記憶、歷史與憑證目錄，並非作業系統層級的容器隔離。訪客 Profile 仍可使用檔案工具與安全終端機指令存取目前 `--workdir` 下的檔案；若要讓不信任的使用者試用，請務必同時搭配 `sandbox.backend: docker` 並指定獨立的 `--workdir`（例如空資料夾）。

### 8-2 ACP 編輯器整合（Zed／JetBrains／T3 Code）

`go-agent` 內建 ACP（Agent Client Protocol）伺服器。支援 ACP 的編輯器可以把 `go-agent` 當成**IDE 內建的 AI Coding Agent**：在同一個編輯器裡對話、看檔案、跑工具、審批指令。

啟動方式：

```bash
./go-agent acp
```

它會在 stdin／stdout 上跑 ACP v1（JSON-RPC），由編輯器負責啟動與關閉，**不要直接在一般終端機互動使用**（看起來會像卡住）。

#### Zed

在 Zed 的 `settings.json` 加入：

```json
{
  "agent_servers": {
    "go-agent": {
      "type": "custom",
      "command": "C:/Users/you/bin/go-agent.exe",
      "args": ["acp"]
    }
  }
}
```

要指定 Profile：

```json
"args": ["acp", "--profile", "work"]
```

Linux／macOS 把 `command` 換成 `go-agent` 的絕對路徑（或已在 `PATH` 中就直接寫 `go-agent`）。

#### JetBrains IDE

在 IDE 的 **ACP／External Agent** 設定中新增一個 Agent：

- Command：`go-agent`（或完整路徑）
- Arguments：`acp`
- 需要工作 Profile 時：`acp --profile work`

不同 IDE 版本的選單位置略有差異，關鍵就是「讓 IDE 用 stdio 啟動這個指令」。

#### T3 Code 或其他 ACP 客戶端

同樣填：

```text
command: go-agent
args:    ["acp"]
```

或加上 `--profile <名稱>`。

#### 使用提示

- ACP 的「專案根目錄」會成為工具的工作目錄；在 IDE 開啟哪個專案，Agent 就在哪裡工作。
- 危險指令會以 ACP 的權限請求顯示在編輯器裡；你的選擇和終端機審批一樣有效。
- Agent 使用的記憶、技能、設定就是該 Profile 的家目錄；想讓工作與個人分開，建立不同 Profile 即可。
- 如果編輯器顯示「連線失敗」，先在終端機執行一次 `go-agent acp` 確認二進位檔可執行，並確認路徑沒有被引號或空白搞錯。

### 8-3 推理強度（Effort）

Effort 控制模型「想多深」。等級越高，越適合難題，但也更慢、更花 token。

| 等級 | 適用情境 | OpenAI 相容（供應商支援時） | Anthropic |
|---|---|---|---|
| `off` | 一般聊天、翻譯、摘要（預設） | 不送 `reasoning_effort` | 不啟用 thinking |
| `low` | 簡單程式修改、短問答 | `reasoning_effort: low` | `thinking.budget_tokens: 2048` |
| `medium` | 多步驟任務、一般除錯 | `reasoning_effort: medium` | `thinking.budget_tokens: 8192` |
| `high` | 複雜重構、難找的 bug | `reasoning_effort: high` | `thinking.budget_tokens: 16384` |
| `xhigh` | 最難的推理題、架構取捨 | `reasoning_effort: xhigh` | `thinking.budget_tokens: 32768` |

部分 OpenAI 相容供應商只接受 `low`／`medium`／`high`；`xhigh` 可能被忽略或拒絕，遇到錯誤就降一級。

三種設定方式：

```bash
# 1. 這次執行
./go-agent --effort high -q "為什麼這個測試偶爾會失敗？"

# 2. 永久寫入 config.yaml
./go-agent config set reasoning_effort medium

# 3. 會話中切換
/effort high
/effort off
```

`setup` 精靈也會問這一項。若供應商或模型不支援推理參數，設 `off` 最安全。

### 8-4 多模態圖片輸入（Vision）

#### 終端機

```powershell
.\go-agent.exe -q "這張截圖錯在哪？" --image err.png
```

```bash
./go-agent -q "這張截圖錯在哪？" --image err.png
```

只想看圖時，給一句簡短提示即可（例如「描述這張圖」）。`--image` 可以重複，且只能搭配 `-q`：

```bash
./go-agent -q "比較這兩張截圖的差異" --image before.png --image after.png
```

支援 PNG／JPEG／WebP／GIF，每張上限 5 MiB。圖片會佔用大量上下文，看到回覆變慢或觸發壓縮是正常的。

#### Discord／WhatsApp

直接把截圖貼進聊天室即可：

- 每則訊息最多 4 張（WhatsApp 單一圖片訊息目前 1 張）。
- 每張上限 5 MiB。
- 圖片說明文字（caption）會一起當成訊息內容。
- 非圖片附件（文件、壓縮檔、語音）不會送給模型。
- Discord 只從 Discord CDN 下載附件，降低 SSRF 風險。

#### `vision_analyze` 工具

除了把圖片附在訊息裡，模型也能主動用 `vision_analyze` 工具分析圖片：給它本機路徑
或 http(s) URL，再加上想問的問題（限 PNG／JPEG／WebP／GIF、5 MiB；URL 下載同樣
禁止 localhost 與私有網段）。適合「使用者只提到檔名」或一次要看很多張圖的情境。
分析使用目前會話的主模型，因此模型必須支援視覺輸入；用量會記入
`go-agent usage --by-source` 的 `vision` 來源。

#### 隱私

圖片二進位不會存進 `state.db`；歷史紀錄只保留 `[attached image: 檔名]` 這類標記。換句話說，**下一個會話看不到上一張圖的內容**，需要重新附上。

### 8-5 對話控制：`/undo`、`/retry`、`/export`

| 指令 | 做什麼 | 什麼時候用 |
|---|---|---|
| `/undo` | 刪除最近一個回合（你的提示詞、它的回覆、中間的工具訊息） | 剛才那個回答完全走偏，想從乾淨狀態重問 |
| `/retry` | 重新送出上一個回合的提示詞 | 換了模型或 effort，想再試一次同一個問題 |
| `/export [檔名.md]` | 把整個會話（含被壓縮的舊訊息）匯出成 Markdown；不給檔名則印在畫面上 | 想存檔、貼進 issue、或交給別人看 |

範例：

```text
/undo
/model anthropic:claude-sonnet-4-5
/retry
/export docs/debug-session.md
```

- `/undo` 是**真的刪除**資料庫中的訊息，不是只從畫面隱藏。
- `/retry` 只會重送文字提示詞；原回合若附有圖片，圖片不會自動重送，請重新附上。
- `/export` 的內容會先經過密鑰遮罩；仍建議匯出前自己快速掃一眼。
- 這三個指令在終端機與聊天軟體都可用；聊天軟體的 `/export` 會把 Markdown 直接貼回聊天室。
- `/undo` 只回滾對話。若該回合改過檔案，想連檔案一起復原請再用 `/rollback`（見 [8-18](#8-18-檔案時光機checkpoint-與-rollback)）。

### 8-6 原生 Go 腳本工具 `run_go`

`go-agent` 內建一個 `run_go` 工具：需要小程式處理資料時，**直接寫 Go、編譯、執行**，而不是東拼西湊 Python 腳本。

前提與行為：

- 系統 `PATH` 找得到 `go` 工具鏈時，`run_go` 才會自動啟用。
- Agent 可以傳入 `code`（完整程式或片段，片段會自動包進 `func main()`）、`args`、`working_dir`、`timeout_seconds`。
- 逾時預設 30 秒、上限 120 秒；輸出上限約 32 KiB。
- 程式會在暫存目錄編譯執行，不污染你的專案。
- 若程式碼含 `os/exec`、`exec.Command`、`os.Remove`、`os.RemoveAll`、`syscall` 等高風險操作，會先經過和終端機一樣的審批守門員。

你可以這樣使喚它：

```text
把 data.csv 依月份加總，並印出前三名；用 run_go 寫一個 Go 程式來做。
```

```text
用 run_go 解析這個 JSON，找出所有 status 是 error 的請求，輸出成表格。
```

```text
寫一個 Go 小程式把這批圖片轉成 WebP，結果放到 output/。
```

為什麼不用 Python？

- 不需要額外安裝套件管理器或虛擬環境。
- 編譯期就能抓到型別與語法錯誤，不會跑到一半才爆炸。
- 啟動快、輸出穩定，適合放進 Agent 的反覆迭代流程。
- 系統提示詞也會要求 Agent：除非你明確指定 Python，否則優先用 `run_go`。

> 如果 `go-agent` 是用 Releases 下載的執行檔，但你電腦沒裝 Go，`run_go` 不會出現；終端機與其他工具仍正常運作。

### 8-7 常用設定鍵

| 設定鍵 | 預設值 | 說明 |
|---|---|---|
| `provider` | `openai` | `openai`／`anthropic`／`openrouter`／`ollama`／`lmstudio`／`custom` |
| `model` | `gpt-4o` | 主模型 |
| `base_url` | 空 | 覆寫端點；OpenRouter／本機模型必填 |
| `api_key_env` | 空 | 指定要用哪個環境變數當 API Key |
| `reasoning_effort` | 空（off） | `off`／`low`／`medium`／`high`／`xhigh` |
| `context_window` | `128000` | 模型上下文大小（tokens），用於判斷何時壓縮 |
| `max_tokens` | `8192` | 單次回覆上限 |
| `compress_threshold` | `0.65` | 上下文使用率超過此比例就自動壓縮（0–1） |
| `compression.protect_last_n` | `12` | 壓縮時永遠保留的最後 N 則訊息 |
| `summary_model` | 空 | 壓縮摘要用的模型；空表示與主模型相同 |
| `auxiliary.compression.provider` / `.model` | 空 | 壓縮摘要改用指定 provider／模型；優先於 `summary_model` |
| `auxiliary.title.provider` / `.model` | 空 | 會話標題改用指定模型；**設定後才會**用 LLM 產生標題 |
| `auxiliary.review.provider` / `.model` | 空 | 背景學習審查改用指定模型；未設定時沿用 `summary_model` 或主模型 |
| `approval_mode` | `ask` | 見 [第 7 節](#7-安全機制白話解說) |
| `max_iterations` | `100` | 每個使用者回合最多幾輪工具呼叫；可用 `--max-iterations` 單次覆寫 |
| `idle_timeout_seconds` | `120` | 模型串流連續多久沒有輸出就中止本回合；負數停用 |
| `budget.daily_usd_limit` | `0` | 每日（本地時區）花費上限；`0` 不限制 |
| `budget.session_usd_limit` | `0` | 單一會話花費上限；`0` 不限制 |
| `budget.on_exceed` | `pause` | 超標行為：`pause` 拒絕後續 API 呼叫，`warn` 只警告一次 |
| `budget.prices` | `{}` | 自訂模型價格（USD／百萬 token），鍵為模型前綴 |
| `memory.memory_char_limit` | `2200` | `MEMORY.md` 字數上限 |
| `memory.user_char_limit` | `1375` | `USER.md` 字數上限 |
| `memory.nudge_turns` | `10` | 使用工具幾輪後，提醒 Agent 更新記憶 |
| `memory.background_review` | `false` | 回合結束後在背景自動整理記憶 |
| `memory.write_approval` | `false` | 背景審查的記憶寫入先暫存，待你核准 |
| `skills.extra_dirs` | 空 | 額外的技能資料夾 |
| `skills.disabled` | 空 | 要隱藏的技能名稱 |
| `skills.write_approval` | `false` | 背景審查的技能寫入先暫存，待你核准 |
| `subagent.max_concurrent` | `3` | 子代理並行上限 |
| `subagent.max_depth` | `1` | 子代理層數；設 `0` 可停用 `delegate_task` |
| `subagent.max_iterations` | `40` | 子代理每回合的工具輪數上限 |
| `sandbox.backend` | `local` | `local` 或 `docker` |
| `sandbox.image` | `alpine:3.20` | Docker 沙盒映像 |
| `sandbox.network` | `none` | Docker 沙盒網路 |
| `sandbox.mount_work_dir` | `true` | 把工作目錄掛到 `/workspace` |
| `sandbox.read_only_root` | `true` | 根檔案系統唯讀，`/tmp` 為可寫 tmpfs |
| `sandbox.memory_limit` | `512m` | 容器記憶體上限 |
| `sandbox.cpu_limit` | `1.0` | 容器 CPU 上限 |
| `sandbox.pids_limit` | `128` | 容器行程數上限 |
| `web.search_provider` | `auto` | 保留欄位；目前 `web_search` 依金鑰自動選後端 |
| `web.max_extract_chars` | `16000` | `web_extract` 單次最多回傳字元數 |
| `retry.max_retries` | `3` | 初次嘗試後的重新次數；`0` 可完全關閉重試 |
| `retry.initial_backoff_ms` | `500` | 第一次重試前等待的毫秒數（之後指數成長） |
| `retry.max_backoff_ms` | `15000` | 退避時間上限（毫秒） |
| `fallback.provider` | 空 | 備援 provider；必須是已知 provider 名稱 |
| `fallback.model` | 空 | 備援模型；**留空即停用備援** |
| `fallback.base_url` | 空 | 備援端點（選填） |
| `fallback.api_key_env` | 空 | 備援金鑰所在的環境變數（選填） |
| `hooks.on_tool_before`／`.on_tool_after`／`.on_cron_fail`／`.on_budget_exceed` | 空 | 生命週期指令或 Webhook；見 8-22 |
| `stt.enabled` | `false` | 收到 WhatsApp／Discord 語音訊息時自動轉文字（見 [8-19](#8-19-語音訊息自動轉文字stt)） |
| `stt.base_url` | `https://api.openai.com/v1` | Whisper 相容端點（Groq：`https://api.groq.com/openai/v1`） |
| `stt.api_key_env` | `OPENAI_API_KEY` | 轉錄服務金鑰所在的環境變數 |
| `stt.model` | `whisper-1` | 轉錄模型（Groq 用 `whisper-large-v3`） |
| `stt.language` | 空 | ISO-639-1 提示，例如 `zh`；空表示自動偵測 |
| `embeddings.enabled` | `false` | 啟用語意記憶召回（Hybrid `session_search`，見 [8-26](#8-26-語意記憶召回)）；啟用後訊息文字會送到外部端點 |
| `embeddings.base_url` | `https://api.openai.com/v1` | OpenAI 相容 `/embeddings` 端點（可填完整 `.../embeddings`） |
| `embeddings.api_key_env` | `OPENAI_API_KEY` | 嵌入服務金鑰所在的環境變數（金鑰只放 `.env`） |
| `embeddings.model` | `text-embedding-3-small` | 嵌入模型 |
| `embeddings.dimensions` | `0` | 要求 provider 回傳的向量維度；`0` = 用 provider 預設。改成非 0 值會自動重嵌舊訊息 |
| `embeddings.timeout_seconds` | `5` | 查詢端單次嵌入呼叫與向量臂的逾時（秒） |
| `embeddings.batch_size` | `32` | 每次 HTTP 請求送入的訊息數（1–64） |
| `embeddings.top_n` | `50` | FTS 與向量各取前 N 筆再融合（1–200） |
| `embeddings.rrf_k` | `60` | RRF 融合參數 `k`（`1/(k+rank)`） |
| `embeddings.max_scan` | `5000` | 向量掃描上限（最多掃最新 N 則，1–200000）；超過時警告一次 |
| `embeddings.index_interval_seconds` | `15` | 背景索引器輪詢間隔（秒） |
| `embeddings.price_input_per_mtok` | `0` | 嵌入價格（USD／百萬 input token）；`0` = 不估價，但仍記 token |
| `webhook.enabled` | `false` | `gateway start` 時一併啟動入站 webhook 端點（見 [8-11b](#8-11b-外部-webhook-觸發)） |
| `webhook.listen` | `127.0.0.1:8787` | 端點位址；綁非 loopback 位址時必須設 `bearer_token_env` |
| `webhook.bearer_token_env` | 空 | 額外要求的 Bearer token 所在環境變數（HMAC 之外的選填第二道鎖） |
| `webhook.max_body_bytes` | `1048576` | 單次請求 body 上限（位元組） |
| `webhook.rate_limit_per_minute` | `30` | 每個 hook 每分鐘最多接受的次數；`0` 不限制 |
| `webhook.timestamp_skew_seconds` | `300` | `X-Webhook-Timestamp` 容許誤差（±秒） |

### 8-8 `config.yaml` 完整範例

以下片段可直接貼上（依需求刪減）：

```yaml
provider: openai
model: gpt-4o
base_url: ""
api_key_env: ""
auth:
  mode: api_key                # api_key / subscription（見 8-21）
  provider: ""                 # subscription 時必填：claude／codex／gemini／antigravity
reasoning_effort: ""          # off / low / medium / high / xhigh；空 = off
context_window: 128000
max_tokens: 8192
compress_threshold: 0.65
compression:
  protect_last_n: 12
summary_model: ""
auxiliary:
  compression: { provider: "", model: "" }
  title: { provider: "", model: "" }
  review: { provider: "", model: "" }
budget:
  daily_usd_limit: 0
  session_usd_limit: 0
  on_exceed: pause
  prices: {}            # 例如 gpt-4o: { input_per_mtok: 2.5, output_per_mtok: 10 }
approval_mode: ask
max_iterations: 100
idle_timeout_seconds: 120

memory:
  memory_char_limit: 2200
  user_char_limit: 1375
  nudge_turns: 10
  background_review: false

skills:
  extra_dirs: []
  disabled: []

subagent:
  max_concurrent: 3
  max_depth: 1
  max_iterations: 40

web:
  max_extract_chars: 16000

retry:
  max_retries: 3
  initial_backoff_ms: 500
  max_backoff_ms: 15000

# model 留空 = 停用備援
fallback:
  provider: anthropic
  model: ""
  base_url: ""
  api_key_env: ""

sandbox:
  backend: local              # local 或 docker
  image: alpine:3.20
  network: none
  mount_work_dir: true
  read_only_root: true
  memory_limit: 512m
  cpu_limit: "1.0"
  pids_limit: 128
  shell: sh
  docker_binary: docker

mcp_servers: {}
mcp:
  lazy_tools: true

gateway:
  whatsapp:
    enabled: false
    allowed_phones: []
    allowed_jids: []
    allow_self_chat: false
  discord:
    enabled: false
    token_env: DISCORD_BOT_TOKEN
    allowed_user_ids: []
    allowed_channel_ids: []

stt:
  enabled: false
  base_url: https://api.openai.com/v1
  api_key_env: OPENAI_API_KEY
  model: whisper-1
  language: ""                # 例如 zh；空 = 自動偵測

embeddings:                   # 語意記憶召回（見 8-26）
  enabled: false              # 啟用後訊息文字會送到下面這個外部端點
  base_url: https://api.openai.com/v1
  api_key_env: OPENAI_API_KEY
  model: text-embedding-3-small
  dimensions: 0               # 0 = provider 預設；改值會自動重嵌
  timeout_seconds: 5
  batch_size: 32              # 1–64
  top_n: 50                   # 1–200
  rrf_k: 60
  max_scan: 5000              # 向量掃描上限（最新 N 則）
  index_interval_seconds: 15
  price_input_per_mtok: 0     # 0 = 不估價（仍記 token）

server:
  listen: "127.0.0.1:8069"    # 唯讀儀表板（見 8-25）；預設只綁 loopback
  bearer_token_env: ""        # 綁非 loopback 位址時必填，指向存 token 的環境變數

webhook:
  enabled: false
  listen: "127.0.0.1:8787"    # 入站 webhook（見 8-11b）；綁非 loopback 位址時必須設 bearer_token_env
  bearer_token_env: ""
  max_body_bytes: 1048576
  rate_limit_per_minute: 30
  timestamp_skew_seconds: 300
  hooks: []                   # 每個 hook：name／secret_env／prompt（模板）／deliver_to／approval_mode
```

> 修改 `config.yaml` 後直接重新啟動即可；用 `config set` 修改則會先驗證再原子寫入。

### 8-9 MCP 外部工具

MCP（Model Context Protocol）讓你接上外部工具伺服器。支援兩種傳輸：

- `stdio`：啟動本機子程序，透過 stdin/stdout 通訊。
- `http`（含 `streamable-http`）：連到遠端 HTTP 端點。

```yaml
mcp_servers:
  filesystem:
    command: npx
    args: ["-y", "@modelcontextprotocol/server-filesystem", "C:/Users/you/project"]
    enabled: true
    include: ["read_*", "list_*"]   # 選填：只開放符合的工具
    exclude: ["*_delete"]           # 選填：排除符合的工具（優先於 include）
  docs:
    transport: http
    url: https://example.com/mcp
    headers:
      Authorization: "Bearer ${DOCS_TOKEN}"
    enabled: true
  remote-oauth:
    transport: http
    url: https://mcp.example.com/mcp
    oauth:                        # OAuth 2.1（authorization code + PKCE）
      client_id: ""               # 留空 = 使用動態用戶端註冊（DCR）
      client_secret_env: MCP_CLIENT_SECRET   # 選填；密鑰只放 .env
      scopes: ["mcp.read"]        # 選填；留空沿用伺服器公告的 scopes
      redirect_url: ""            # 留空 = http://127.0.0.1:<隨機埠>/callback
mcp:
  lazy_tools: true                  # 預設 true；false 會把每個工具直接放進工具清單
```

重點：

- 伺服器在**背景並行連線**：啟動與首字延遲不會被慢速 MCP 拖住，連上後立即可用。
- 預設以 **lazy 模式**暴露：Agent 的工具清單只有 `mcp_search`、`mcp_describe`、`mcp_call` 三個中介工具，不會把每個 MCP 工具的 schema 塞進每次提示詞。模型會先搜尋、讀 schema、再呼叫。
- 若設 `mcp.lazy_tools: false`，每個工具會以 `mcp_<伺服器名稱>_<工具名稱>` 直接出現在工具清單；但只在會話開始前已連線完成的伺服器才會被看見。
- `include` / `exclude` 是 glob（`*`、`?`、`[]`），可比對原始工具名稱或 `mcp_<伺服器>_<工具>` 名稱；`exclude` 優先。
- `env` 與 `headers` 支援 `${VAR}` 展開，來源是程序環境或 `.env`。
- **遠端 OAuth 2.1**：在伺服器設定加 `oauth` 後，第一次連線若收到 `401`，會依 MCP 授權規格探索授權伺服器、以 PKCE 完成 authorization code 流程；終端機會印出授權網址並嘗試開啟瀏覽器，回呼走本機 loopback（`127.0.0.1`）。`client_id` 留空時使用動態用戶端註冊；也可搭配 `client_secret_env` 使用預先註冊的 confidential client。
- OAuth 權杖（含 refresh token）保存在 `<home>/mcp_tokens.json`（權限 `0600`），存取權杖過期時會自動以 refresh token 續期並寫回；刪除該檔即可強制重新授權。請勿同時手動設定 `Authorization` header 與 `oauth`。
- 伺服器啟動失敗只會顯示警告，Agent 其他功能照常運作。
- 連線中斷時會在背景以指數退避自動重連。

### 8-10 背景行程：`process_manage`

Agent 可以啟動長時間執行的背景指令（例如開發伺服器、監看程式），並在稍後查看輸出或停止：

| 動作 | 說明 |
|---|---|
| `start` | 在背景啟動指令，回傳 process ID |
| `list` | 列出所有背景行程 |
| `logs` | 取得合併輸出的最後 N 行 |
| `stop` | 終止行程與其子行程 |
| `wait` | 等待行程結束或逾時 |

直接說「幫我在背景跑 `npm run dev`，然後看看有沒有編譯錯誤」即可。所有指令都會先經過審批守門員；若啟用 `sandbox.backend: docker`，`process_manage` 會自動停用，以確保所有指令都嚴格留在容器沙盒內。

**超大輸出不會被直接丟棄**：任何工具輸出超過 16 KB 或 200 行時，完整內容會寫入 `~/.go-agent/tmp/tool_<會話>_<呼叫>.log`，模型看到的是前 40 行＋後 60 行＋檔案路徑，可用 `read_file`（支援 `start_line`/`end_line`）或終端機查看被省略的中段。`read_file` 本身已有分頁機制，不受此分流影響。

### 8-11 Cron 定時任務

Cron 讓 Agent 在指定時間自動執行提示詞，並可把結果推播到 Discord／WhatsApp。

```bash
./go-agent cron add \
  --name "morning brief" \
  --schedule "0 9 * * *" \
  --timezone Asia/Taipei \
  --prompt "摘要這個 repo 昨晚的變更，列出需要我注意的三件事" \
  --deliver-platform discord \
  --deliver-target 123456789012345678
```

| 旗標 | 說明 |
|---|---|
| `--name` | 任務名稱（必填） |
| `--schedule` | 5 欄位 Cron 表達式、`@hourly`／`@daily`／`@every 5m`，或 `--once` 時的 RFC3339 時間 |
| `--once` | 只執行一次 |
| `--timezone` | 排程用的 IANA 時區（例如 `Asia/Taipei`）；未指定時以 UTC 計算 |
| `--prompt` | 時間到時要跑的提示詞（必填）；搭配 `--no-agent` 時改視為要執行的 shell 指令 |
| `--pre-check` | 喚醒前的零 token 閘門指令（見下） |
| `--pre-check-trigger` | `on_zero`（預設）或 `on_nonzero`，決定哪個 exit code 喚醒 Agent |
| `--no-agent` | 純腳本模式：直接執行 `--prompt`，不呼叫 LLM |
| `--script` | 純腳本模式：改執行這支指令（與 `--prompt`、`--no-agent` 互斥） |
| `--deliver-platform` | `whatsapp` 或 `discord`（需與 target 一起給） |
| `--deliver-target` | 目標聊天室／頻道 ID |
| `--allow-dangerous` | 這個任務執行時放行危險指令（等同該任務使用 yolo，請謹慎） |

管理指令：

```bash
./go-agent cron list
./go-agent cron run <id>                 # 立刻執行一次並印出結果
./go-agent cron history <id> --limit 10
./go-agent cron pause <id>
./go-agent cron resume <id>
./go-agent cron remove <id>
```

重要行為：

- **排程器只在 `go-agent gateway start` 執行期間運作**。只想要排程器就加 `--cron-only`。
- 任務預設使用 `deny-dangerous` 審批模式；加上 `--allow-dangerous` 才會全放行。
- 排程預設以 **UTC** 計算；用 `--timezone` 指定 IANA 時區，讓 `0 9 * * *` 落在該地的早上九點（時區資料已內嵌，Windows 也能用）。
- 推播目標：
  - Discord：填頻道 ID（右鍵頻道 → Copy Channel ID）。
  - WhatsApp：填聊天 JID，例如 `886912345678@s.whatsapp.net`。
- 推播時對應平台的 adapter 必須已啟用並成功啟動，否則任務會執行但投遞失敗。

**零 token 閘門與靜默模式**

- `--pre-check <指令>`：時間到時先執行（逾時預設 30 秒）。預設 **exit code 0 才會喚醒 Agent**，且 stdout 會以 `[pre-check output]` 區段注入提示詞；其他 exit code 只記一筆 `skipped` 歷史，0 Token。若你的腳本習慣「有問題才回非零」，改用 `--pre-check-trigger on_nonzero`。
- `--no-agent`：`--prompt` 直接當 shell 指令執行，完全不呼叫 LLM；或用 `--script` 指定另一支指令。輸出非空且不是 `[SILENT]` 就推播；非零 exit 記為錯誤。
- Agent 最終回覆若以 `[SILENT]` 結尾（或整段只有它），不推播、只寫入 `cron_runs` 歷史。

**失敗重試**：暫時性錯誤（連線被拒／中斷、逾時、429、5xx 等）會依 1 分 → 5 分 → 15 分退避重試，最多 3 次；重試期間紀錄狀態為 `retrying`、不推播，重試用盡才回報最終錯誤。連續相同的錯誤訊息只推播一次（成功一次後重新計算）。

Agent 自己也能透過 `cronjob_manage` 工具管理任務，例如「每天早上九點幫我摘要郵件並丟到 Discord 的 #daily 頻道」。

### 8-11b 外部 Webhook 觸發

Cron 是「時間驅動」，Webhook 是「事件驅動」：外部系統呼叫 `POST /hooks/{name}`，go-agent 驗簽後把 payload 套進模板，開一個 `source=webhook:<name>` 的會話跑一回合，必要時把結果推回聊天室。

**Step 1：設定 hook**

```yaml
# config.yaml
webhook:
  enabled: true
  listen: "127.0.0.1:8787"     # 預設只綁 loopback；綁其他位址必須設 bearer_token_env
  hooks:
    - name: github-push
      secret_env: GITHUB_WEBHOOK_SECRET   # 密鑰只放 .env
      prompt: |
        收到 GitHub 事件 {{.EventType}}（delivery {{.DeliveryID}}）：
        {{.Body}}
      deliver_to: "discord:123456789012345678"  # 選填：把結果推播到聊天室
      approval_mode: deny-dangerous             # 預設；yolo 請謹慎（見下方注意）
```

把密鑰放進 `~/.go-agent/.env`：

```sh
openssl rand -hex 32        # 產生密鑰
echo 'GITHUB_WEBHOOK_SECRET=<貼上剛才產生的密鑰>' >> ~/.go-agent/.env
```

**Step 2：啟動**

```bash
./go-agent gateway start          # 與 adapter、cron 一起跑
./go-agent webhook serve          # 或只跑 webhook 端點（不開 adapter、不跑 cron）
```

`gateway start` 即使沒有啟用任何聊天 adapter，只要 `webhook.enabled: true` 也能啟動；加 `--no-webhook` 可暫時跳過。`webhook serve` 不受 `webhook.enabled` 限制，但一樣需要 `secret_env` 指向的環境變數存在。

**Step 3：在 GitHub 設定**

Repo → Settings → Webhooks → Add webhook：

- **Payload URL**：`http://<你的主機>:8787/hooks/github-push`（本機測試可先用 tunnel；loopback 以外請設定 `bearer_token_env`，並自行加上 TLS／反向代理）。
- **Content type**：`application/json`
- **Secret**：貼上同一組密鑰。
- **Which events**：依需求勾選（例如 Just the push event）。

GitHub 會用 `X-Hub-Signature-256` 對 raw body 簽章；go-agent 不接受 sha1。

**手動測試（curl）**

```sh
body='{"action":"opened"}'
ts=$(date +%s)
sig=$(printf '%s' "$ts.$body" | openssl dgst -sha256 -hmac "$SECRET" -hex | sed 's/^.* //')
curl -X POST "http://127.0.0.1:8787/hooks/github-push" \
  -H "X-Webhook-Timestamp: $ts" -H "X-Webhook-Signature: sha256=$sig" \
  --data-binary "$body"
```

成功會回 `202 {"hook":"github-push","status":"accepted"}`；Agent 回合在背景執行。

**查看執行紀錄**

```bash
./go-agent webhook runs --hook github-push --limit 20
```

每次接受的執行都會寫入 `webhook_runs`（狀態、session 短 ID、耗時、錯誤）；`[SILENT]` 回覆不推播。

**常見錯誤**

| 回應 | 原因 |
|---|---|
| `401` | 簽章錯誤／缺簽章／時間戳超出 ±5 分鐘或未受通用簽章保護／bearer token 不符 |
| `404` | hook 名稱不存在或已停用（`enabled: false`） |
| `409` | 同一個 hook 上一回合還在執行；稍後重送 |
| `413` | body 超過 `max_body_bytes` |
| `429` | 超過 `rate_limit_per_minute`（預設每分鐘 30 次） |

**注意**

- `approval_mode: yolo` 會讓外部事件在無人看守下執行危險指令；除非充分信任來源，否則保持預設 `deny-dangerous`。若 profile 本身鎖定 `deny-dangerous`，hook 的 `yolo` 會被覆寫。
- GitHub 風格簽章不涵蓋時間戳，因此沒有可驗證的重放防護；重送的事件會各自產生新的執行紀錄（不做 delivery ID 去重）。
- Webhook 會跑完整 Agent 回合：事件量大時請在來源端節流。

### 8-12 子代理與上下文壓縮

- **子代理**：當工作可以拆成多個獨立子任務時，Agent 會用 `delegate_task` 分給隔離的子 Agent 並行處理。子 Agent 有獨立的上下文與工具，但**不能寫入記憶、不能管理 Cron**，也不會回頭問你問題。相關上限見 `subagent.*`。

#### 隔離執行：worktree 與背景任務

`delegate_task` 支援兩個選用參數：

- `worktree_isolation: true`：每個子任務在目前 Git 儲存庫建立獨立 worktree（`.worktrees/agent-<task_id>`）與分支 `agent/<task_id>`，子 Agent 的檔案與終端機工具都鎖定在該 worktree 內；完成後回報分支、路徑與 `git diff --stat`（也列出未追蹤的新檔案）。要合併或清理，直接請 Agent 執行 `git merge` 或 `git worktree remove`；建議把 `.worktrees/` 加進 `.gitignore`。
- `async: true`：子任務在背景執行，`delegate_task` 立刻回傳 job id，狀態寫入 `state.db` 的 `subagent_jobs`。用 `agent_manage`（Agent 工具）或 `/agents`（TUI）的 `list`／`status <id>`／`cancel <id>`／`steer <id> <訊息>` 檢視、取消或即時導引；引導訊息會在子 Agent 下一次呼叫模型前送達。背景任務上限 30 分鐘，關掉程式即中止。

背景任務需要 `subagent.max_depth > 0`；`guest` Profile 或設為 `0` 時 `agent_manage` 不會出現。
- **自動壓縮**：當估計上下文超過 `context_window × compress_threshold`（預設 `128000 × 0.65`），舊訊息會被摘要成一段，保留開頭 2 則與最後 `compression.protect_last_n`（預設 12）則訊息；工具呼叫與其結果永遠成對保留，不會被切開。若開啟 `memory.background_review`，壓縮前會先把即將被摘要的區段交給背景審查器提取持久事實。被壓縮的訊息仍留在 `state.db`，可用 `session_search` 搜尋，`/export` 也會包含。
- **手動壓縮**：`/compress`（終端機與聊天軟體都支援）。
- **輔助模型**：`auxiliary.compression`／`auxiliary.title`／`auxiliary.review` 可各自指定較便宜的 provider／model；未設定的欄位沿用主模型（壓縮另會沿用 `summary_model`）。設定 `auxiliary.title` 後，會話標題會在首次回合結束後於背景由該模型改寫，不會拖慢回覆。
- **防卡死**：同一批完全相同的工具呼叫連續重複且全部失敗 3 輪、成功重複 5 輪，或模型串流超過 `idle_timeout_seconds`（預設 120 秒）沒有任何輸出，本回合會自動中止並說明原因；已完成的訊息與工具結果都會保留。

### 8-13 網路搜尋與抓取

- `web_search`：依環境變數自動選後端——
  1. 有 `TAVILY_API_KEY` 就用 Tavily。
  2. 否則有 `BRAVE_API_KEY` 就用 Brave。
  3. 都沒有就用 DuckDuckGo（免金鑰）。
- `web_extract`：抓取 URL 並轉成可讀文字；會阻擋 localhost、私有網段、link-local 與雲端 metadata 位址，預設最多 16000 字元。

把金鑰放進 `.env`：

```dotenv
TAVILY_API_KEY=tvly-...
BRAVE_API_KEY=BSA...
```

### 8-14 自動重試與備援模型

`retry` 與 `fallback` 讓常見的暫時性失敗自動恢復，不需要你手動重送。

#### 自動重試（`retry`）

| 設定鍵 | 預設 | 說明 |
|---|---|---|
| `retry.max_retries` | `3` | 初次嘗試失敗後最多再試幾次；`0` 關閉 |
| `retry.initial_backoff_ms` | `500` | 第一次重試前等 0.5 秒，之後每次加倍 |
| `retry.max_backoff_ms` | `15000` | 退避上限 15 秒；伺服器回 `Retry-After` 時會尊重（仍受此上限約束） |

會重試的錯誤：

- HTTP `408`、`429`、`500`、`502`、`503`、`504`
- 網路連線錯誤、連線中斷、`EOF`／`unexpected EOF`

不會重試的錯誤：

- 其他 4xx（例如 401 金鑰錯誤、400 請求格式錯誤）
- 你主動取消（`Esc`／`Ctrl+C`）或逾時

> 重試只會在**尚未串流任何輸出**時發生，所以你不會看到重複的片段回覆。

#### 備援模型（`fallback`）

主要 provider 重試用完仍失敗時，可以自動切到另一組 provider／模型：

```yaml
retry:
  max_retries: 3
  initial_backoff_ms: 500
  max_backoff_ms: 15000

fallback:
  provider: anthropic
  model: claude-sonnet-4-5
  base_url: ""
  api_key_env: ANTHROPIC_API_KEY
```

規則：

- **`fallback.model` 是開關**：留空就完全停用備援，其他欄位有填也沒用。
- `fallback.provider` 必須是 `openai`、`anthropic`、`openrouter`、`ollama`、`lmstudio` 或 `custom`。
- `fallback.base_url` 留空時使用該 provider 的預設端點；OpenRouter 等相容端點請記得填。
- `fallback.api_key_env` 留空時，會依 provider 的慣例變數找金鑰（例如 Anthropic 用 `ANTHROPIC_API_KEY`）。
- 備援同樣只在「還沒串流輸出」時接手；如果 primary 已經吐出部分內容才失敗，不會重跑，避免重複輸出。

用 CLI 設定：

```bash
./go-agent config set retry.max_retries 5
./go-agent config set fallback.provider anthropic
./go-agent config set fallback.model claude-sonnet-4-5
./go-agent config set fallback.api_key_env ANTHROPIC_API_KEY
```

#### 仍然失敗時的手動策略

1. 用 `/model` 或 `go-agent model set` 換到較寬鬆的模型／供應商。
2. 用 OpenRouter 之類的多供應商端點，手動切換模型。
3. 用 `/compress` 降低上下文，或開新會話減少 token。
4. 檢查供應商後台的額度與帳單狀態。

---

### 8-15 用量帳本與費用上限

每一次 LLM 呼叫都會寫入 `state.db` 的 `usage_ledger`（來源、provider、模型、token、估算 USD）。查看：

```bash
go-agent usage              # 今日
go-agent usage --month      # 本月
go-agent usage --by-source  # 依來源（cli/discord/whatsapp/cron/subagent/review/compression/title/vision）
```

- 費用依內建常見模型價目表估算；其他模型可用 `budget.prices` 以模型前綴自訂（USD／百萬 token）。未知模型費用記為 0。
- `budget.daily_usd_limit` 與 `budget.session_usd_limit` 會在每次 API 呼叫前檢查；`on_exceed: pause` 直接拒絕並回報原因（gateway 會把錯誤送到聊天、cron 會記錄失敗並可觸發通知），`warn` 只提示一次並繼續。
- Gateway／Cron 的用量同樣寫入帳本，來源分別是平台名稱與 `cron`。

### 8-16 技能使用度、Curator 與寫入審批

Agent 的長期學習除了背景記憶審查（見 [6-1](#6-1-記憶memorymd-與-usermd)），還有技能使用度紀錄與可選的寫入審批。

**使用度紀錄**（`state.db` 的 `skill_meta`）：

- 每次 Agent 以 `skill_view` 讀取技能就記一次使用（`use_count`、`last_used_at`）。
- `origin` 分為 `user`（你安裝或手動放入）與 `agent`（Agent 用 `skill_manage` 建立）。
- `skills list` 會替 Agent 建立且久未使用的技能標上 `(stale)`。

**整理技能**：

```bash
./go-agent skills curate --dry-run   # 只報告
./go-agent skills curate             # 實際標記與封存
./go-agent skills restore <name>     # 從封存還原
```

- 只處理 Agent 建立的技能；使用者安裝的技能永遠不會被自動封存。
- 14 天未用 → `stale`；30 天未用 → 移到 `skills/.archive/`（保留分類路徑），不再出現在索引。
- 技能若又被使用，`stale` 標記會在下次 `curate` 時清除。
- `restore` 會搬回原本位置；同名技能已存在時拒絕覆蓋。

**寫入審批**（預設關閉）：

```bash
./go-agent config set memory.write_approval true
./go-agent config set skills.write_approval true

./go-agent memory pending            # 檢視暫存的記憶寫入與 diff
./go-agent memory approve all        # 或單一 <id>
./go-agent memory discard all
./go-agent skills pending
./go-agent skills approve <id|all>
./go-agent skills discard <id|all>
```

- 只有**背景審查**的寫入會暫存到 `memories/pending/`、`skills/.pending/`；你在對話中直接請 Agent 寫的內容照常立即生效。
- 暫存檔是 0600 JSON，包含動作、目標與 diff；核准後才透過正常的 Memory Store／Skills Manager 套用。
- TUI 內同樣可用 `/memory pending|approve|discard` 與 `/skills pending|approve|discard`。

**Agent 直接安裝與搜尋技能**：`skill_manage` 另外支援兩個動作——

- `install`：給 GitHub 來源（`owner/repo`、子目錄或 github.com URL），下載並安裝整包技能。內容一律先過安全 lint；**只要有警告就拒絕**，需由你親自檢視後執行 `go-agent skills install <source> --allow-warnings`。安裝不會覆蓋同名技能；上限 10 MiB／200 檔。
- `search`：以關鍵字（名稱、分類、描述、標籤，不分大小寫）過濾已安裝技能索引；`skills_list` 會全部列出，技能很多時用 `search` 找比較快。

`skills.write_approval: true` 時 Agent 的 `install` 一律被拒（改由你執行 CLI），背景審查者也無法安裝。

### 8-17 目標迴圈：`/goal` 與 `go-agent goal`

想要「自動修到驗證通過」時，除了下一道指令，還可以給一個**目標**加一條**驗證指令**：

```bash
./go-agent goal "讓測試全部通過" --verify "go test ./..." --max-cycles 10
```

TUI／Plain REPL 內也可以用 slash 指令：

```text
/goal "修好 lint 錯誤" --verify "golangci-lint run" --max-cycles 5
```

每一輪（cycle）的流程：

1. Agent 用正常的工具迴圈推進目標。
2. 該輪回覆結束後，自動在你目前的工作目錄執行 `--verify` 指令。
3. 結束碼 0 → 目標達成並停止。
4. 非 0 → 把結束碼與輸出尾段（stdout＋stderr 合併，最多約 8 KB）餵回下一輪，讓 Agent 針對失敗修復。
5. 直到通過、`--max-cycles`（預設 10，上限 50）用完，或 Agent 明確回覆 `[BLOCKED: 原因]`。

- 驗證指令與終端機工具使用同一個 shell：Windows 是 PowerShell，其他平台是 bash；單次驗證預設 10 分鐘逾時，逾時視為該輪失敗。
- 每一輪的模型呼叫照常計入用量帳本與 `budget.*` 上限；觸發 `pause` 時迴圈會停在該錯誤。
- TUI 的 `/goal` 在背景執行，畫面不會凍住；`go-agent goal` 的串流文字輸出到 stdout，工具動態與每輪通知輸出到 stderr。
- CLI 在未達成、逾時或被 `[BLOCKED]` 時以非 0 結束碼退出，方便放進 CI；TUI 只顯示摘要。
- 驗證指令請放可重複執行、無副作用的檢查（測試、lint、build），不要放會改動外部狀態的操作。

### 8-18 檔案時光機：checkpoint 與 `/rollback`

Agent 的 `write_file` 與 `patch` 工具在**實際改動檔案前**，會把原內容快照到 `<home>/checkpoints/<session_id>/<turn_id>/`，因此每一輪的檔案變更都能還原。`/rollback` 會把該回合碰過的檔案恢復成修改前狀態：原本存在的檔案寫回舊內容，該回合新建的檔案則刪除。

```text
/rollback list      # 列出本會話有哪些回合留下快照
/rollback           # 還原最新一個有快照的回合
/rollback 123       # 還原指定回合（turn_id 用 list 查）
```

- 搭配 `/undo` 使用：`/undo` 刪除該回合的對話，`/rollback` 還原該回合改過的檔案，兩者合起來就是完整回滾。
- 同一回合內同一檔案只保留第一份快照；單檔超過 5 MB 或非一般檔案不會快照，`/rollback` 會回報 skipped。
- 快照只在工具真的會改動內容時建立；把相同內容再寫一次不算變更。
- 子代理（`delegate_task`）繼承同一回合的快照，牠們的檔案修改也會被 `/rollback` 還原。
- 還原成功後該回合的快照會刪除；若有檔案還原失敗，快照會保留，修正問題後可再試一次。
- 快照目錄為 0700、內容檔為 0600；處理過機密檔案的會話仍建議定期清理 `<home>/checkpoints/`。
- 這個機制只涵蓋 `write_file` / `patch` 工具；透過終端機指令（例如 `git`、`sed`、`gofmt`）造成的檔案變更不在快照範圍。

### 8-19 語音訊息自動轉文字（STT）

啟用後，WhatsApp 語音訊息（`.ogg`／opus）與 Discord 語音附件會先送到 Whisper 相容端點轉錄，再以 `[語音轉錄] ...` 的形式送進 Agent，就像你打了一段文字。

```bash
# OpenAI Whisper
./go-agent config set stt.enabled true
./go-agent config set stt.language zh          # 選填；空 = 自動偵測
# 金鑰預設讀 OPENAI_API_KEY（可用 stt.api_key_env 指定其他變數）

# 或 Groq Whisper（速度快、價格低）
./go-agent config set stt.base_url https://api.groq.com/openai/v1
./go-agent config set stt.model whisper-large-v3
./go-agent config set stt.api_key_env GROQ_API_KEY
```

- 端點只需與 OpenAI `/audio/transcriptions` 相容；請求以 `multipart/form-data` 直接送到 `stt.base_url`（若已是完整端點則不重複拼接）。
- 只處理 `audio/*` 附件；單檔上限 16 MiB，一則訊息最多轉錄 2 個音訊附件。
- 轉錄失敗不會擋住其他內容：該段語音會被忽略，gateway 日誌會留下警告；沒有任何文字與附件的訊息不會送進 Agent。
- 音訊只在記憶體中處理，不寫入 `state.db`；轉錄文字會像一般訊息一樣進入會話紀錄。
- 目前只有 `gateway start` 的 WhatsApp／Discord 路徑會轉錄；終端機 `-q` 不支援音訊檔。

### 8-20 常駐服務：開機自啟與優雅關機

長期掛機時，與其開著一個終端機視窗，不如把 gateway 註冊成登入後自動啟動的服務：

```bash
go-agent service install     # 安裝、註冊並立即啟動
go-agent service status      # 是否已安裝、是否正在執行
go-agent service uninstall   # 停止並移除（可重複執行）
```

`install` 會依平台產生對應定義，並使用**目前這支執行檔的絕對路徑**與目前家目錄（寫入 `GO_AGENT_HOME`），所以搬家或換家目錄後要重新執行一次 `install`：

| 平台 | 產生的定義 | 行為與日誌 |
|---|---|---|
| Linux | `~/.config/systemd/user/go-agent.service`（或 `$XDG_CONFIG_HOME` 下） | `systemctl --user enable --now`；`Restart=on-failure`；`TimeoutStopSec=25`；日誌 `journalctl --user -u go-agent -f` |
| macOS | `~/Library/LaunchAgents/com.go-agent.gateway.plist` | `launchctl load -w`；`KeepAlive` 只在非正常結束時重啟；日誌 `log stream --predicate 'process == "go-agent"'` |
| Windows | Scheduled Task `go-agent-gateway`，定義檔在 `<home>/service/`（`.xml` + `.cmd` 啟動器） | 使用者登入時啟動；崩潰後每 1 分鐘重試，最多 3 次；不設執行時限 |

- 重複 `install` 會直接覆寫舊定義（重新載入或 `/F` 覆蓋），不會產生第二份。
- Windows 的工作以「使用者登入」為觸發條件；若要在未登入時就執行，需自行用服務帳號建立。`<home>/service/` 內的檔案不含金鑰，但仍屬私人設定，備份時一併處理即可。
- Linux 若沒有可用的 per-user systemd session，`enable` 會失敗並提示；headless 機器先執行一次 `loginctl enable-linger $USER`。

**優雅關機（SIGINT／SIGTERM）**：`gateway start` 收到 `Ctrl+C` 或系統終止訊號時，會先拒絕新訊息，等待進行中的 Agent 回覆、工具呼叫與其資料庫交易完成（最多 **15 秒**），逾時才取消剩餘工作並停止 adapter。systemd unit 的 `TimeoutStopSec=25` 比 15 秒長，避免關機時被 SIGKILL 打斷寫入。

**SQLite 強韌性**：所有連線固定套用 `busy_timeout=5000`（鎖住時最多等 5 秒）與 `foreign_keys=ON`。檔案型資料庫會嘗試啟用 WAL；若檔案系統不支援（常見於容器掛載的 virtiofs、NFS 或唯讀掛載），會自動降級為 `journal_mode=DELETE`，並在啟動時印出警告：

```text
warning: store: WAL journaling unavailable for …; using journal_mode=delete
```

功能不受影響，只是多程序同時寫入時的等待較明顯；看到這行不需處理，除非你預期該路徑支援 WAL。

### 8-21 用訂閱帳號登入（Claude／ChatGPT／Gemini／Antigravity）

如果你有 Claude、ChatGPT、Gemini 或 Antigravity 訂閱，可以不用 API Key，改以 OAuth 登入：

```bash
go-agent login claude       # 開瀏覽器授權，把頁面顯示的授權碼貼回終端機
go-agent login codex        # 自動開瀏覽器；本機 1455 埠接回呼
go-agent login gemini       # 貼上 Google 授權頁顯示的授權碼
go-agent login antigravity  # 自動開瀏覽器；本機 8085 埠接回呼
go-agent auth status        # 已登入的 provider、帳號、方案、到期時間
go-agent logout gemini      # 刪除憑證
```

登入成功後，在 `config.yaml` 選擇訂閱模式：

```yaml
provider: gemini          # claude/anthropic、codex、gemini、antigravity
model: gemini-3-flash     # 使用各 provider 目錄中的模型名稱
auth:
  mode: subscription
  provider: gemini        # 與 provider 對應
```

重點：

- 憑證存在 `<home>/auth/<provider>.json`（檔案 0600、目錄 0700），**不會**寫進 `state.db`、log 或 Git。備份家目錄時請排除 `auth/` 或自行加密。
- 權杖到期前 3 分鐘自動續期；同一個憑證檔同時只會有一次續期請求，避免 refresh token 輪替競爭。
- Claude／Codex 只有 HTTP 認證標頭不同：系統提示、工具定義與請求內容和 API Key 模式完全一致，因此 prompt cache 不受影響。
- Gemini／Antigravity 走 Google Cloud Code 的 `v1internal:streamGenerateContent` 協定：go-agent 會把中立訊息改寫成 Gemini 的 contents；Antigravity 還會在最前面加上其後端要求的 identity 前言，並固定送出 `toolConfig.mode=VALIDATED`。前言在 session 內固定，API Key 模式完全不受影響。
- 登入 Gemini／Antigravity 時會呼叫 `loadCodeAssist`／`onboardUser` 取得或建立 Cloud Code 專案並存進憑證。Gemini 沒有專案時會退回 AI Studio 端點；Antigravity 沒有專案則請求會失敗，請重新 `login antigravity`。
- 供應商回 `invalid_grant`（refresh token 被撤銷或輪替掉）時不會重試，而是明確要求重新 `login`；原本的憑證檔不會被清掉。
- Claude 走 Anthropic Messages 客戶端（加上 `oauth-2025-04-20` 等 beta 標頭）；Codex 走 Responses API（`chatgpt.com/backend-api/codex`，固定 `store:false`、`stream:true`）；Gemini／Antigravity 走 Cloud Code。Codex 因此不支援 Chat Completions 端點。
- 用 API Key 也能直接選用 Responses API：`provider: openai-responses`（預設端點 `https://api.openai.com/v1/responses`）。推理模型在工具迭代之間會帶回 `encrypted_content` reasoning item（請求固定 `store:false` 並加上 `include: ["reasoning.encrypted_content"]`），思考脈絡不中斷。
- 模型名稱直接透傳，請填 provider 目錄中的名稱；Antigravity 同一端點同時提供 Gemini 與 Claude 模型。
- OAuth client ID 與 Google client secret 都是官方 CLI 內建的公開值；依各家條款，訂閱額度未必授權給第三方客戶端，請自行確認再使用。
- 每個 Profile 有自己的 `<home>/auth/`，登入不會跨 Profile 共用；`--home` 指定的家目錄亦同。
- `login codex`／`login antigravity` 若發現回呼埠被占用（例如另一個 CLI 正在登入），會自動改用「貼上回呼網址」的方式完成。

### 8-22 生命週期 Hooks（on_tool_before／on_tool_after／on_cron_fail／on_budget_exceed）

`config.yaml` 的 `hooks` 區塊可讓外部程式在四個生命週期事件發生時收到通知；`on_tool_before` 的指令還能直接否決工具執行，適合自製審批政策、稽核或告警。

```yaml
hooks:
  on_tool_before:                 # 指令回傳非 0 即封鎖這次工具呼叫
    command: /usr/local/bin/policy-check
    args: ["--profile", "strict"]
    timeout_seconds: 10
  on_tool_after:
    webhook: https://hooks.example.com/go-agent
  on_cron_fail:
    command: notify-send
    args: ["Cron 失敗", "請檢查 go-agent cron history"]
  on_budget_exceed:
    webhook: https://hooks.example.com/budget
```

每個事件都會收到一份 JSON（指令從 stdin 讀取、Webhook 則是 POST body）；欄位依事件不同：

```json
{
  "event": "on_tool_before",
  "time": "2026-12-01T06:00:00Z",
  "session_id": "s-123",
  "tool": "terminal",
  "arguments": {"command": "rm -rf build"},
  "result": "…",
  "error": "…",
  "duration_ms": 812,
  "reason": "budget exceeded: daily budget $5.00 reached ($5.12 spent)",
  "on_exceed": "pause",
  "job_id": "j-1",
  "job_name": "daily-report",
  "run_id": 42,
  "run_status": "error"
}
```

重點：

- 指令以 `command` + `args` 直接執行（不經 shell），預設 10 秒逾時、上限 300 秒。
- `on_tool_before` 是唯一會改變行為的事件：指令 exit code 非 0 就封鎖工具；指令無法啟動或逾時也一律封鎖（fail closed）。子代理的工具呼叫同樣受管。
- `on_tool_before` 的 Webhook 只做通知，失敗不會封鎖；其他事件的指令或 Webhook 失敗只會被忽略，不影響回合結果。
- 事件內容送出前會先套用密鑰遮罩（`[REDACTED]`），過長的 `result`／`error` 會截斷。
- Webhook 必須是 `https://`；`http://` 只允許 loopback（本機服務）。不會跟隨重新導向，避免被降級成明文。
- `on_budget_exceed` 每個 session 只觸發一次，避免超支後每次 API 呼叫都洗版。

### 8-23 備份與還原：`go-agent backup`

```bash
go-agent backup                          # 產生 go-agent-backup-<時間戳>.tar.gz
go-agent backup -o D:\backups\agent.tar.gz
```

壓縮檔（`.tar.gz`）內含：

- `config.yaml`（不含 `.env`）、`SOUL.md`
- `memories/`（`MEMORY.md`、`USER.md` 等）
- `skills/`
- `state.db`：以 SQLite `VACUUM INTO` 產生的**一致性快照**，即使 gateway 正在寫入也不會拿到半截資料庫
- 若存在 `version-override.json` 也會一併打包

刻意**不會**打包：

- `.env`（API Key 等密鑰）
- `auth/`（Claude／Codex／Gemini／Antigravity 的訂閱 OAuth 憑證）
- `whatsapp.db`（WhatsApp 裝置身分與配對金鑰）
- `tmp/`（暫存與溢出的工具輸出）

還原步驟：

```bash
mkdir /path/to/new-home
tar -xzf go-agent-backup-20261201-120000.tar.gz -C /path/to/new-home
GO_AGENT_HOME=/path/to/new-home go-agent config show   # 確認設定
```

還原後需自行補回 `.env`、以 `go-agent login <provider>` 重新登入訂閱帳號，並重新配對 WhatsApp。若還原到原本的家目錄，請先停止 gateway。

### 8-24 版本資訊與自動發布

- `go-agent --version` 顯示版本：原始碼建置顯示 `dev`；GoReleaser 會以
  `-ldflags "-X go-agent/internal/cli.BuildVersion=vX.Y.Z"` 注入版本。
- 推送 `vX.Y.Z` tag 會觸發 `.github/workflows/release.yml`：先在 Ubuntu 跑
  `go test ./...`，再由 GoReleaser 以 `CGO_ENABLED=0` 交叉編譯四個平台
  （`linux/amd64`、`linux/arm64`、`windows/amd64`、`darwin/arm64`），產生
  `.tar.gz`（Windows 為 `.zip`）與 `checksums.txt`，附加到 GitHub Release。
- 發布前想在本機先驗證設定與打包：

  ```bash
  goreleaser check
  goreleaser release --snapshot --clean
  ```

  `dist/` 會出現四平台產物；`--snapshot` 不會建立 Release。

### 8-25 唯讀本機儀表板：`go-agent serve`

`go-agent serve` 會用內嵌的極簡網頁提供目前家目錄的唯讀檢視：

| 頁面 | 內容 |
|---|---|
| Overview | 最近會話、Cron 任務狀態、今日用量 |
| Sessions | 會話清單與分頁；點進去可看訊息（工具輸出過長會截斷） |
| Cron | 每個任務的排程、上次／下次執行與最近 5 次執行結果 |
| Usage | 今日與本月 token、快取命中率、估算花費，並依來源分組 |
| Memory | `memories/` 下的檔案清單與內容 |

```bash
./go-agent serve                       # 預設 http://127.0.0.1:8069
./go-agent config set server.listen 127.0.0.1:9100
```

- 儀表板只讀取 `state.db` 與記憶檔，**不會寫入任何資料**，也沒有聊天端點。
- 預設 `server.listen` 只綁 loopback。若要綁其他介面（例如 `0.0.0.0:8069`），
  必須設定 `server.bearer_token_env`，指向存放 token 的環境變數（token 放
  `.env`），啟動後每個請求都要帶 `Authorization: Bearer <token>`；否則
  `config set` 與 `serve` 都會直接拒絕。
- 回應帶有嚴格 CSP 與 `no-store`，頁面不載入任何外部資源。

### 8-26 語意記憶召回

`session_search` 預設是關鍵字全文搜尋（FTS5）：你問「quarkledger 索引」它找得到，但換句話說「那個資料表變慢的問題」就可能完全命中不了。啟用 `embeddings` 後，`session_search` 會同時做語意向量檢索，並用 RRF（Reciprocal Rank Fusion）把兩路結果融合——即使查詢字面上一個關鍵字都沒有，也能撈回語意相近的舊對話。

```bash
# 1. 選一個 OpenAI 相容的 /embeddings 端點與模型
./go-agent config set embeddings.base_url https://api.openai.com/v1
./go-agent config set embeddings.model text-embedding-3-small
./go-agent config set embeddings.api_key_env OPENAI_API_KEY   # 金鑰放 .env

# 2. 啟用
./go-agent config set embeddings.enabled true

# 3. 把既有歷史補上索引（可重複執行，已索引的不會重送）
./go-agent sessions reindex

# 只想補一部分、或換過模型後重建：
./go-agent sessions reindex --limit 1000
./go-agent sessions reindex --reset     # 先清掉其他模型留下的向量
```

之後新訊息會由背景索引器每 `embeddings.index_interval_seconds` 秒（預設 15）自動補嵌，不需要手動維護。

**會送出什麼、花多少錢**

- 只有 `user`、`assistant`、`summary` 三種角色的訊息會被嵌入；`tool` 輸出與 `system` 注入不送。每則內容截斷在 6000 字元（不切斷 UTF-8）。
- **啟用後訊息文字會送到 `embeddings.base_url` 指定的外部端點**——介意隱私就選本機端點（如 Ollama／LM Studio 的 OpenAI 相容介面），或維持關閉。
- 嵌入用量以 `embeddings` 為來源記進 `state.db` 的 `usage_ledger`，`./go-agent usage --by-source` 看得到 token；設了 `embeddings.price_input_per_mtok` 才會估算 USD。
- 背景索引每批之前會檢查 `budget.daily_usd_limit`：當日額度用完就暫停索引（查詢端的單次嵌入仍照做，成本可忽略）。這是刻意的設計——對話用的預算熔斷只在模型呼叫前檢查，索引器必須自己看額度。

**離線與失敗的降級行為**

- 端點斷線、逾時（預設 5 秒）、金鑰錯誤、維度不符：`session_search` 一律退回純 FTS，行為與未啟用時相同；同一個問題只警告一次，之後 5 分鐘內不再嘗試向量路徑，避免每次搜尋都卡一輪逾時。
- 索引器遇到嵌入失敗會停在原地、下一輪重試；同一則訊息連續失敗 3 次就跳過它（`reindex` 會回報跳過的數量），不會讓一則壞訊息永久卡住整個索引。
- 查詢向量只在 `max_scan`（預設 5000）則最新訊息內暴力比對；歷史超過這個量會警告一次「vector arm truncated」，較舊的訊息只能靠 FTS 命中。資料量大時可調高，但單一 SQLite 連線會被掃描佔住，不建議無限放大。
- 換模型時舊向量會自動重嵌（每則訊息只保留一列）。若 `dimensions` 設為 `0`（provider 預設）又遇到 provider 對同一模型改變維度，執行一次 `./go-agent sessions reindex --reset`。

**驗證是否生效**

```bash
./go-agent sessions reindex            # 應顯示 indexed N message(s)
./go-agent config show | grep -A3 embeddings
```

在對話中請模型用 `session_search` 以不同措辭找舊事；工具描述在啟用時會多一句「When semantic recall is enabled it also matches paraphrases.」，看到它代表混合搜尋已接上。

## 9. 常見問題排除

### Q1：點 Discord 邀請連結出現 `Integration requires code grant.`

到 Developer Portal → 你的 Application → **Bot** → **Authorization Flow** → 關閉 **Requires OAuth2 Code Grant**，儲存後重新開啟邀請連結。

### Q2：Bot 上線了，但在 Discord 裡完全不回話

依序檢查：

1. **你的 User ID 是否在白名單？**
   ```bash
   ./go-agent gateway status
   ```
   看 `allowlist users:` 是否大於 0。ID 必須是純數字 User ID，不是使用者名稱。
2. **是不是只用了 `setup` 自動填入的 Bot 擁有者 ID？** 如果你不是擁有者，改成自己的 User ID。
3. **在伺服器頻道是否有 @Bot？** 沒有的話，訊息會被忽略；或把該頻道加進 `allowed_channel_ids`。
4. **Message Content Intent 是否已開啟？** `setup` 會檢查並警告；手動設定的話回 Portal 確認。
5. **Token 是否放在正確的環境變數？** 預設 `DISCORD_BOT_TOKEN`；`gateway status` 會顯示 `token env: … (set/not set)`。
6. **Gateway 程序是否還在跑？** 改了設定要重啟 `gateway start`。
7. **你是不是用另一個 Bot 帳號在說話？** 其他 Bot 的訊息一律忽略。

### Q3：遇到 `429 Rate Limit`

先確認你用的是哪一種 429：

**模型供應商 429**（最常見）：代表請求太快或額度用完。

- 預設會自動重試 3 次（指數退避，第一次 0.5 秒，上限 15 秒），並尊重伺服器的 `Retry-After`。
- 如果重試後仍失敗，可以設定備援模型：
  ```bash
  ./go-agent config set fallback.provider anthropic
  ./go-agent config set fallback.model claude-sonnet-4-5
  ./go-agent config set fallback.api_key_env ANTHROPIC_API_KEY
  ```
- 也可以手動切換：`/model openai:gpt-4o-mini`、`./go-agent model set anthropic:claude-sonnet-4-5`，或這次執行臨時指定：
  ```bash
  ./go-agent --provider openrouter --model "openai/gpt-4o" -q "..."
  ```
- 用 `/compress` 或開新會話降低上下文。
- 到供應商後台確認額度、付款狀態與速率方案。
- 想關閉重試：`./go-agent config set retry.max_retries 0`。

**Discord 429**：通常是 Bot 短時間送太多分段訊息。稍等即可；Discord 客戶端會依 `Retry-After` 排隊。

### Q4：設定檔到底在哪裡？工作與個人怎麼分開？

預設位置：

- Windows：`C:\Users\<你的帳號>\.go-agent\`
- Linux／macOS：`~/.go-agent/`

家目錄優先順序：

1. `--home <路徑>` 旗標
2. 環境變數 `GO_AGENT_HOME`
3. `~/.go-agent`

查詢目前家目錄：

```bash
./go-agent config init      # 會印出 home: 路徑（已存在時只會 kept）
```

多環境推薦用 **Profile**：

```bash
./go-agent profile create work --copy-env
./go-agent --profile work
./go-agent profile use work      # 設為預設
./go-agent profile current
```

Profile 會把設定、歷史、記憶、技能與金鑰全部隔離，比手動切換 `--home` 更不容易搞混。詳見 [8-1](#8-1-多-profile-隔離與-guest-profile)。

備份：停止 `gateway start` 後，複製整個家目錄（包含 `config.yaml`、`.env`、`state.db`、`memories/`、`skills/`、`profiles/`）。

### Q5：`.env` 的密鑰安全要注意什麼？

- 只放在 `~/.go-agent/.env`，不要寫進 `config.yaml`、程式碼或 Git。
- 真正的程序環境變數優先於 `.env`；如果改了沒生效，先檢查 shell 裡的同名變數。
- `config show` 不會印 API Key；**Agent 的工具輸出與 `/export` 會自動把常見密鑰替換成 `[REDACTED]`**。
- 遮罩是防禦縱深：非標準格式的密鑰仍可能漏掉，不要故意叫 Agent 讀 `.env`。
- 懷疑外洩就立刻輪替 Key，並更新 `.env`。
- 備份檔若含 `.env`、`state.db`、`whatsapp.db`，請當成敏感資料保管。

### Q6：可以丟圖片給它看嗎？

**可以，終端機與聊天軟體都支援。**

- 終端機：`./go-agent -q "這張截圖錯在哪？" --image err.png`
- Discord／WhatsApp：直接貼圖。
- 格式：PNG／JPEG／WebP／GIF。
- 每則聊天訊息最多 4 張（WhatsApp 單一圖片訊息 1 張），每張上限 5 MiB。
- 圖片二進位不會存進歷史資料庫，只留檔名標記。

> 圖片會佔用大量上下文；看到回覆變慢或觸發壓縮是正常的。歷史裡的舊圖片內容不會重送，需要時請重新附上。

### Q7：`gateway whatsapp-login` 說已經配對，但我想換帳號

停止 gateway，備份後刪除 `~/.go-agent/whatsapp.db`，再重新執行 `gateway whatsapp-login`。詳見 [第 5 節](#5-whatsapp-設定指南)。

### Q8：Cron 任務沒有按時執行

1. `go-agent gateway start`（或 `--cron-only`）是否正在執行？排程器只在 gateway 程序裡跑。
2. `go-agent cron list` 看 `ENABLED` 與 `NEXT RUN`。
3. 任務是否被 `pause`？用 `cron resume <id>`。
4. 一次性任務的時間是否已過？過去的 `--once` 任務無法 resume，請重新建立。
5. 時區是否正確？排程預設用 UTC；需要當地時間請在任務上加 `--timezone Asia/Taipei` 這類 IANA 時區。
6. 手動測試：`go-agent cron run <id>`，看 `history` 的錯誤訊息。
7. 推播失敗：確認對應平台 adapter 已啟用、Token 正確、目標 ID 正確。

### Q9：在 `-q` 或 CI 裡指令被拒絕（`command denied` / `command refused`）

非互動 stdin（管線、CI）下，無法跳出互動審批視窗，因此 `ask` 模式會自動拒絕危險指令、`ask-all` 模式會拒絕所有指令，避免行程無限期卡住。解法：

- 在互動終端機執行；或
- 只讓 Agent 做唯讀操作；或
- 確定環境可信任時加 `--yolo`（風險自負）；或
- 改用 `sandbox.backend: docker` 限制影響範圍。

### Q10：Windows 終端機中文亂碼或 TUI 顯示不正常

- 使用 **Windows Terminal** + PowerShell 7。
- 設定 UTF-8：
  ```powershell
  chcp 65001
  [Console]::OutputEncoding = [Text.Encoding]::UTF8
  ```
- 視窗太小會讓 Markdown 與 QR Code 排版變形；放大視窗或字型。
- 如果在 IDE 的輸出視窗、CI 或管線中執行，程式會自動退回 `--plain`；也可以手動加 `--plain`。
- 不要在 PowerShell ISE 這類不支援全螢幕終端機的環境跑 TUI。

### Q11：會話、記憶、技能、Profile 可以刪除嗎？

| 資料 | 刪除方式 |
|---|---|
| 單一會話 | `go-agent sessions delete <id>` |
| 最近一個回合 | `/undo`（終端機） |
| 記憶項目 | 請 Agent `memory` 工具移除，或直接編輯 `memories/*.md` |
| 技能 | 請 Agent `skill_manage delete`，或刪除 `skills/` 下的資料夾 |
| 整個 Profile | `go-agent profile delete <name>`（使用中要加 `--force`） |
| 全部資料 | 停止 gateway 後刪除整個 `~/.go-agent`（**不可復原，先備份**） |

> `default` Profile 不能刪除；它就是你原本的家目錄。

### Q12：ACP 編輯器連不上 `go-agent`

1. 先在終端機執行 `./go-agent acp`：它應該安靜等待（stdin 模式），按 `Ctrl+C` 可結束。若直接報錯，就是執行檔路徑或權限問題。
2. 設定裡的 `command` 建議用**絕對路徑**；Windows 路徑用 `/` 或雙反斜線。
3. `args` 必須包含 `"acp"`；要指定 Profile 就加 `"--profile", "work"`。
4. 確認你使用的編輯器版本支援 ACP（Zed、JetBrains 的 ACP／外部 Agent、T3 Code 等）。
5. 看編輯器的 Agent 日誌；`go-agent` 的診斷訊息會寫到 stderr，不會污染 stdio 協定。

### Q13：`skills install` 被拒絕，說有 lint warnings

這是安全預設：掃到提示詞注入、`curl | sh`、讀取憑證檔等模式時會拒絕安裝。處理方式：

1. 先看警告內容，確認你信任這個 repo。
2. 確定可信後再加 `--allow-warnings`。
3. 若只是同名技能存在，用 `--overwrite`（或 `-f`）。
4. 路徑錯誤時確認格式：`owner/repo`、`owner/repo/sub/path`、`https://github.com/owner/repo/tree/<ref>`。

### Q14：啟用 Docker 沙盒後指令失敗

- 確認 Docker 已安裝且 `docker` 在 `PATH`：`docker version`。
- 預設映像 `alpine:3.20` 很精簡，沒有 `git`、`go`、`node`；請換成需要的映像：
  ```bash
  ./go-agent config set sandbox.image golang:alpine
  ```
- 預設 `network: none`，容器內無法下載套件；必要時調整 `sandbox.network`。
- 工作目錄會掛到 `/workspace`；如果專案不在目前目錄，確認 `--workdir`。
- 想看完整錯誤，先用一般模式（`sandbox.backend local`）重現一次。

### Q15：設定了 effort，但回覆感覺沒變

- 不是所有模型都支援推理參數；OpenAI 相容端點可能忽略 `reasoning_effort`。
- Anthropic 會轉成 `thinking.budget_tokens`；若模型不支援 extended thinking，效果有限。
- `xhigh` 只在支援的模型上有明顯差異。
- 確認設定生效：`./go-agent config get reasoning_effort`，或在會話中輸入 `/effort` 查看目前等級。
- 臨時測試：`./go-agent --effort high -q "..."`。

### Q16：要怎麼完全移除 `go-agent`？

1. 停止 `gateway start`。
2. 刪除執行檔。
3. 若不再需要資料，備份後刪除 `~/.go-agent`（或你的 `GO_AGENT_HOME`）。
4. 如果建立過 Profile，它們在 `~/.go-agent/profiles/` 底下，會隨著家目錄一起刪除。

---

## 10. 指令一頁速查

```text
# 新手引導
go-agent setup
go-agent setup --home D:\agent-home

# 初始化與設定
go-agent config init [--force]
go-agent config show
go-agent config get model
go-agent config set provider anthropic
go-agent config set model claude-sonnet-4-5
go-agent config set reasoning_effort medium
go-agent config set approval_mode ask
go-agent config set memory.background_review true
go-agent config set sandbox.backend docker
go-agent config set retry.max_retries 3
go-agent config set fallback.provider anthropic
go-agent config set fallback.model claude-sonnet-4-5
go-agent model show
go-agent model set anthropic:claude-sonnet-4-5

# Profile
go-agent profile list
go-agent profile current
go-agent profile create work --copy-env
go-agent profile create guest
go-agent profile create visitor --preset guest
go-agent profile use work
go-agent profile delete work --force
go-agent --profile work

# 對話
go-agent                          # 全螢幕 TUI
go-agent --plain                  # 逐行 REPL
go-agent -q "你好"                # 單次提問
go-agent -q -                     # 從 stdin 讀提示詞
go-agent -q "這張圖錯在哪？" --image err.png
go-agent --effort high -q "..."
go-agent --resume <session-id>
go-agent --provider openai --model gpt-4o-mini -q "..."
go-agent --yolo                   # 本次執行全放行
go-agent --workdir D:\project

# 目標迴圈（自動修到驗證通過）
go-agent goal "讓測試全部通過" --verify "go test ./..."
go-agent goal "修好 lint" --verify "golangci-lint run" --max-cycles 5

# ACP（由編輯器啟動）
go-agent acp
go-agent acp --profile work

# 會話與技能
go-agent sessions list --limit 20
go-agent sessions search "關鍵字" --limit 10
go-agent sessions delete <id>
go-agent skills list
go-agent skills view <name> [support-file]
go-agent skills install owner/repo
go-agent skills install owner/repo/sub/path --category devops
go-agent skills install owner/repo --overwrite
go-agent skills install owner/repo --allow-warnings

# Cron
go-agent cron list
go-agent cron add --name "..." --schedule "0 9 * * *" --prompt "..." \
  --deliver-platform discord --deliver-target <channel-id>
go-agent cron run <id>
go-agent cron history <id> --limit 10
go-agent cron pause|resume|remove <id>

# Gateway
go-agent gateway whatsapp-login
go-agent gateway start
go-agent gateway start --cron-only
go-agent gateway status

# 常駐服務（開機自啟、崩潰自動重啟）
go-agent service install
go-agent service status
go-agent service uninstall

# 多環境
go-agent --home D:\agent-home ...
GO_AGENT_HOME=~/agent-home go-agent
GO_AGENT_PROFILE=work go-agent
```

---

## 附錄：從零到第一個 Discord 回覆的檢查清單

- [ ] 已下載或建置 `go-agent`
- [ ] 已執行 `go-agent setup`（或手動 `config init` + 設定）
- [ ] `.env` 已填入模型 API Key
- [ ] `go-agent model show` 顯示正確 provider／model
- [ ] `go-agent -q "你好"` 有回覆
- [ ] Discord Application 已建立，Bot Token 已複製
- [ ] **Message Content Intent 已開啟**
- [ ] **Requires OAuth2 Code Grant 已關閉**
- [ ] `.env` 已填入 `DISCORD_BOT_TOKEN`
- [ ] `gateway.discord.enabled = true`
- [ ] `gateway.discord.allowed_user_ids` 已填入**你自己的** User ID
- [ ] 已用邀請連結把 Bot 拉進伺服器
- [ ] `go-agent gateway start` 正在執行
- [ ] 私訊 Bot 或在頻道 `@Bot` 有回覆

全部打勾，你就完成了。
