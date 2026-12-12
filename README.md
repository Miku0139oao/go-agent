<img src="assets/icon.svg" width="64" height="64" alt="go-agent">

# go-agent

[English](README.md) | [繁體中文](README.zh-TW.md)

A personal AI agent written in pure Go (`CGO_ENABLED=0`). It compiles to a single static binary backed by `modernc.org/sqlite`, with no runtime dependencies.

See [docs/INSTALL.md](docs/INSTALL.md) for Scoop, Docker, and multi-profile gateway routing. See [docs/USER_GUIDE.md](docs/USER_GUIDE.md) for the full `config.yaml` reference, tools, and troubleshooting.

## Install

Linux / macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://github.com/Miku0139oao/go-agent/releases/latest/download/install.ps1 | iex
```

From source (Go 1.26.3+):

```sh
git clone https://github.com/Miku0139oao/go-agent
cd go-agent
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o go-agent ./cmd/agent
```

GitHub Releases ship prebuilt archives for `linux/amd64`, `linux/arm64`, `windows/amd64`, and `darwin/arm64` along with `checksums.txt`. Installed binaries update in place via `go-agent upgrade` (or `go-agent update`). Container images are published at `ghcr.io/miku0139oao/go-agent`.

## Quick start

Run the setup wizard, then start the TUI:

```sh
./go-agent setup
./go-agent
```

If you prefer writing config files yourself, `./go-agent config init` creates `~/.go-agent/config.yaml`, `SOUL.md`, and a `.env` template for keys (`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY`, etc.).

Common ways to run it:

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

Positional arguments act as a one-shot prompt (`./go-agent "hello"`), and `--plain` is selected automatically when stdin or stdout is not a terminal.

## How it runs

Running `go-agent` with no arguments launches a Bubble Tea v2 terminal UI with Markdown rendering, slash commands (`/model`, `/effort`, `/undo`, `/rollback`, `/fork`, `/compress`, `/export`), and context attachments (`@path`, `@dir/`, `@diff`, `@url:`).

Other modes built into the same binary:

- `go-agent -q "..."` runs a single prompt to stdout, with optional `--image` files.
- `go-agent goal "<task>" --verify "<cmd>"` alternates agent turns with a shell check until the command exits 0.
- `go-agent acp` speaks ACP v1 over stdio for editors such as Zed, JetBrains, and T3 Code.
- `go-agent gateway start` runs WhatsApp (`whatsmeow`) and Discord (`disgo`) adapters, the cron scheduler, and inbound webhooks (`POST /hooks/{name}`).
- `go-agent mcp serve` exposes a read-only `guest_ask` Streamable HTTP MCP endpoint (with an optional `/api/*` web backend).
- `go-agent serve` starts a read-only local dashboard (`127.0.0.1:8069`) for sessions, cron runs, usage, and memory files.

## Capabilities

**Models and budgets.** Supports `openai`, `openai-responses`, `anthropic` (`claude`), `openrouter`, `ollama`, `lmstudio`, `custom`, and OAuth subscription logins (`go-agent login claude|codex|gemini|antigravity`). Includes reasoning effort (`off` through `xhigh`/`max`), backoff retries, ordered fallback chains, separate auxiliary models for compression/titles/reviews, and USD spend caps (`go-agent usage`).

**Tools, memory, and skills.** Ships file read/write/patch/search (with pre-edit snapshots for `/rollback`), terminal execution, type-checked `run_go` scripts, web search/extract, `vision_analyze`, subagents (`delegate_task` with optional git worktrees and background jobs), `MEMORY.md` / `USER.md`, `AGENTS.md` / `CLAUDE.md` project rules, skill loading and GitHub installs (plus the built-in `grill-me` skill), and FTS5 + optional embedding `session_search`.

**Permissions and isolation.** Five approval modes (`ask`, `ask-all`, `deny-dangerous`, `yolo`, `plan`), command allowlists, signed `run_go` digests (`security allow-code`), `docker` and `ssh` command backends, `[REDACTED]` secret masking, lifecycle hooks, and isolated `profile` homes (including a restricted `guest` preset).

**Gateways and services.** Deny-by-default WhatsApp/Discord allowlists, Discord guild mode, multi-profile routing (`gateway.profile_routes`), optional Whisper-compatible voice transcription (`stt`), cron jobs with zero-token `--pre-check` and `--no-agent` modes, MCP client connections (`stdio`/`http` with OAuth 2.1), and `service install` for systemd, launchd, and Windows Task Scheduler.

## Home directory

All state lives in `~/.go-agent` (override with `$GO_AGENT_HOME` or `--home`):

```text
config.yaml    agent, provider, sandbox, gateway, and MCP settings
.env           API keys and bot tokens (kept out of config.yaml)
state.db       sessions, FTS5 index, cron jobs, usage ledger, webhook runs
SOUL.md        system personality prompt
memories/      MEMORY.md, USER.md, pending/
skills/        installed and agent-created skills (.pending/, .archive/)
auth/          OAuth subscription credentials (0600)
profiles/      isolated profile homes
checkpoints/   pre-edit file snapshots for /rollback
whatsapp.db    WhatsApp device pairing keys
tmp/           spilled tool output logs
```

Use `go-agent backup` for `.tar.gz` archives (which snapshot `state.db` via `VACUUM INTO` and omit `.env`, `auth/`, and `whatsapp.db`), and `go-agent db check|vacuum|restore` instead of copying database files while a process is running.

## Commands

Global flags: `--home <dir>`, `--profile <name>`, `--workdir <dir>`.

| Command | Purpose |
|---|---|
| `go-agent [flags] [prompt...]` | TUI, `--plain` REPL, or `-q` one-shot prompt |
| `go-agent setup` | Guided configuration wizard |
| `go-agent config init\|show\|get\|set` | Initialize, print, or edit `config.yaml` |
| `go-agent model show\|set` | Show or switch active provider and model |
| `go-agent login\|logout\|auth status` | Manage OAuth subscription credentials |
| `go-agent profile list\|current\|create\|use\|delete` | Manage isolated profile homes |
| `go-agent sessions list\|search\|archive\|unarchive\|prune\|delete\|reindex` | Manage saved sessions and embeddings |
| `go-agent memory pending\|approve\|discard` | Review staged memory writes |
| `go-agent skills list\|view\|install\|curate\|restore\|pending\|approve\|discard\|pin\|unpin\|lock\|unlock\|audit` | Manage skills |
| `go-agent goal "<task>" --verify "<cmd>"` | Loop turns until a shell command exits 0 |
| `go-agent cron list\|add\|run\|history\|pause\|resume\|remove` | Manage scheduled jobs |
| `go-agent gateway start\|whatsapp-login\|status` | Run chat adapters, cron, and webhooks |
| `go-agent webhook serve\|runs` | Run only `POST /hooks/{name}` or inspect runs |
| `go-agent mcp serve [--check]` | Run the guest-facing read-only MCP server |
| `go-agent serve [--listen ADDR]` | Read-only local dashboard (default `127.0.0.1:8069`) |
| `go-agent acp` | ACP v1 stdio server for editors |
| `go-agent service install\|uninstall\|status` | Install gateway or `mcp serve` as a login service |
| `go-agent backup [-o PATH]` | Archive config, memories, skills, and `state.db` |
| `go-agent db check\|vacuum\|restore` | Check, compact, or restore `state.db` |
| `go-agent security allow-code <file.go>` | Sign a `run_go` source digest for allowlisting |
| `go-agent usage [--today\|--month] [--by-source\|--by-session]` | Token counts, cache hit rate, and estimated USD |
| `go-agent whatsapp version` | Inspect or pin the WhatsApp web client version |
| `go-agent upgrade [--check\|--force]` | Self-update from GitHub Releases (alias `update`) |
| `go-agent version` | Print build version |

## Project layout

```text
cmd/agent           CLI entrypoint
internal/cli        cobra commands and runtime wiring
internal/config     config.yaml, .env, profiles, validation
internal/agent      prompt builder, ReAct loop, compression, subagents, goal loop
internal/llm        OpenAI, Responses, Anthropic, Gemini/Antigravity streaming clients
internal/tools      files, terminal, Docker/SSH backends, run_go, web, vision, session search
internal/store      SQLite store, FTS5 search, usage ledger, cron, outbox
internal/tui        Bubble Tea v2 TUI, plain REPL, slash commands, @ references
internal/acp        ACP v1 stdio server
internal/gateway    WhatsApp (whatsmeow) and Discord (disgo) adapters, router, outbox
internal/mcp        MCP client manager (stdio/http, OAuth 2.1, lazy tools)
internal/mcpserve   guest-facing MCP HTTP server and /api/* web backend
internal/server     read-only local dashboard
internal/{cron,webhook,hooks,embeddings,stt,memory,skills,curator,backup,service,redact}
```

## Development

```sh
go vet ./...
go test -count=1 -race ./...
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o go-agent ./cmd/agent
```

The codebase stays `CGO_ENABLED=0` with no cgo dependencies. Tagging `vX.Y.Z` triggers `.goreleaser.yaml` and `.github/workflows/release.yml` to build `linux/amd64`, `linux/arm64`, `windows/amd64`, and `darwin/arm64` releases.

## License

MIT ([LICENSE](LICENSE)). See [NOTICE](NOTICE) for terminal UI attribution.
