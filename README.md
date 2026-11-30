<img src="assets/icon.svg" width="64" height="64" alt="">

# go-agent

A lean, pure-Go personal AI agent: a full-screen terminal UI, a streaming
plain REPL, headless single-query mode, persistent memory and skills, scheduled
jobs, MCP tool servers, and WhatsApp/Discord gateways — with **zero CGO** so a
single static binary runs on Windows, Linux and macOS.

## Highlights

- **Three front ends** — Bubble Tea v2 full-screen TUI (with built-in pure-Go
  Markdown rendering), line-oriented `--plain` REPL (automatic when
  stdin/stdout is not a terminal), and `-q` headless mode.
- **Real agent loop** — streaming tool-calling with automatic context
  compression, prompt caching, and delegated subagents (`delegate_task`).
- **Learning** — bounded curated memory (`MEMORY.md` / `USER.md`) and
  progressive-disclosure skills (`SKILL.md` + support files).
- **Persistence** — pure-Go SQLite (`modernc.org/sqlite`) holding sessions,
  messages with an FTS5 index, cron jobs and run history.
- **Tools** — files, patch, search, terminal with an approval guard, background
  process management (`process_manage`), web search and extraction,
  cross-session recall, memory/skill management, MCP servers.
- **Automation** — cron scheduler that runs agent prompts and delivers results
  to WhatsApp or Discord.
- **Gateways** — WhatsApp (whatsmeow, QR pairing) and Discord (discordgo),
  deny-by-default allowlists, remote approvals.

## Quick start

```sh
go build -o go-agent ./cmd/agent     # add -ldflags "-s -w" for a smaller binary
./go-agent config init               # creates ~/.go-agent (or $GO_AGENT_HOME)
# edit ~/.go-agent/.env and set OPENAI_API_KEY / ANTHROPIC_API_KEY / ...
./go-agent                           # full-screen TUI
```

Useful invocations:

```sh
./go-agent -q "summarize this repo"          # one prompt, streamed to stdout
echo "what changed today?" | ./go-agent -q - # prompt from stdin
./go-agent --plain                           # streaming line REPL
./go-agent --resume <session-id>             # continue a saved session
./go-agent --yolo                            # auto-approve commands for this run
./go-agent --provider anthropic --model claude-sonnet-4-5
```

All state lives in one directory (`--home`, `$GO_AGENT_HOME`, or `~/.go-agent`):

```text
config.yaml   provider/model/agent settings
.env          secrets (API keys, bot tokens)
state.db      sessions, messages, cron jobs
whatsapp.db   paired WhatsApp device keys
SOUL.md       agent personality
memories/     MEMORY.md and USER.md
skills/       user-installed skills
```

Secrets belong in `.env`, never in `config.yaml`.

## Configuration

```sh
./go-agent config show                       # effective YAML (secrets redacted)
./go-agent config get model
./go-agent config set model gpt-4o-mini
./go-agent config set approval_mode deny-dangerous
./go-agent config set gateway.discord.allowed_user_ids "123456789012345678"
./go-agent config set mcp_servers.docs.url https://example.com/mcp
```

Approval modes: `ask` (run ordinary commands immediately, prompt on
classified-dangerous ones), `ask-all` (prompt for every command),
`deny-dangerous` (allow ordinary commands, refuse dangerous ones), `yolo`
(allow all). Switch models with `./go-agent model set anthropic:claude-sonnet-4-5`
or the in-session `/model` command.

### Sessions and skills

```sh
./go-agent sessions list --limit 20
./go-agent sessions search "postgres migration" --limit 10   # FTS5 across all history
./go-agent sessions delete <id>
./go-agent skills list
./go-agent skills view <name> [references/file.md]
```

## Scheduled jobs

```sh
./go-agent cron add --name "morning brief" \
  --schedule "0 9 * * *" --prompt "Summarize overnight changes in the repo" \
  --deliver-platform discord --deliver-target <channel-id>
./go-agent cron list
./go-agent cron run <id>          # execute now
./go-agent cron history <id> --limit 10
./go-agent cron pause|resume|remove <id>
```

Schedules are standard 5-field cron expressions or descriptors such as
`@hourly`, `@daily`, `@every 5m`; `--once` takes an RFC3339 timestamp. Jobs run
with `deny-dangerous` approval unless created with `--allow-dangerous`. The
model can manage jobs itself through the `cronjob_manage` tool.

## MCP servers

```yaml
mcp_servers:
  filesystem:
    command: npx
    args: ["-y", "@modelcontextprotocol/server-filesystem", "/home/me/project"]
  docs:
    transport: http          # stdio (default), http
    url: https://example.com/mcp
    headers:
      Authorization: "Bearer ${DOCS_TOKEN}"
    enabled: true
```

Every discovered tool is exposed as `mcp_<server>_<tool>`. A server that fails
to start is reported as a warning; the rest of the agent still starts. `env`
and `headers` values support `${VAR}` expansion from the process environment
or `.env`.

## WhatsApp and Discord gateway

One process serves both adapters plus the cron scheduler:

```sh
# WhatsApp: pair once, then allowlist who may talk to the bot
./go-agent gateway whatsapp-login
./go-agent config set gateway.whatsapp.allowed_phones "+886912345678"
./go-agent config set gateway.whatsapp.enabled true
./go-agent config set gateway.whatsapp.allow_self_chat true

# Discord: create a bot, put the token in .env, allowlist users/channels
# DISCORD_BOT_TOKEN=...
./go-agent config set gateway.discord.enabled true
./go-agent config set gateway.discord.allowed_user_ids "123456789012345678"

./go-agent gateway start             # both adapters + cron
./go-agent gateway start --cron-only # scheduler only
./go-agent gateway status            # enabled adapters, allowlists, cron count
```

Allowlists are **deny by default**: WhatsApp ignores senders not listed in
`allowed_phones`/`allowed_jids`; Discord ignores everyone until a user ID is
allowed. Dangerous commands trigger an approval prompt in the chat (buttons on
Discord, `approve <id>` / `always <id>` / `deny <id>` replies on either).
Chat commands include `/stop`, `/new`, `/status`, `/model`, `/compress`,
`/skills`, `/memory`, `/yolo` and `/help`.

Cron jobs that set both `--deliver-platform` and `--deliver-target` push their
results to that chat through the running gateway.

## Architecture

```text
cmd/agent          entrypoint → internal/cli
internal/cli       cobra commands, runtime wiring, config/model/sessions/
                   skills/cron/gateway subcommands
internal/config    config.yaml + .env loading, defaults, dotted-path get/set
internal/store     SQLite (pure Go): sessions, messages + FTS5, cron jobs/runs
internal/llm       provider-neutral streaming client (OpenAI-compatible, Anthropic)
internal/agent     system prompt, ReAct loop, compression, subagents, tools registry
internal/memory    bounded MEMORY.md / USER.md store
internal/skills    skill discovery/loading + privileged manager
internal/tools     file, terminal, web, memory, skill, session-search, delegate tools
internal/mcp       MCP client manager exposing remote tools
internal/cron      scheduler, job executor interface, cronjob_manage tool
internal/gateway   router, approval broker, WhatsApp and Discord adapters
internal/tui       Bubble Tea TUI, plain REPL, single-query runner, slash commands
```

Verification used by the project:

```sh
go mod tidy
go vet ./...
go test -count=1 -race ./...
CGO_ENABLED=0 go build ./cmd/agent
```
