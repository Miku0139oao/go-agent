<img src="assets/icon.svg" width="64" height="64" alt="">

# go-agent

> 📘 **第一次使用？請看 [新手完全上手指南（Traditional Chinese User Guide）](docs/USER_GUIDE.md)** — 從下載、`go-agent setup`、第一次對話，到 Discord／WhatsApp、Profile、ACP 編輯器整合，一步步帶你完成。

A lean, pure-Go personal AI agent: full-screen TUI, streaming plain REPL,
headless single-query mode, persistent memory and skills, scheduled jobs, MCP
tool servers, and WhatsApp/Discord gateways — with **zero CGO**, so one static
binary runs on Windows, Linux and macOS.

## Highlights

- **Guided setup** — `go-agent setup` configures provider, model, effort, API
  key and approval mode, then optionally Discord (owner ID detection, Message
  Content Intent check, invite link) and WhatsApp pairing.
- **Three front ends + ACP** — Bubble Tea v2 TUI (pure-Go Markdown), `--plain`
  REPL (automatic when not a terminal), `-q` headless mode, and `go-agent acp`
  for Zed, JetBrains and T3 Code.
- **Isolated profiles** — `go-agent profile` gives each identity its own
  config, `.env`, sessions, memory and skills; the `guest` preset locks down
  dangerous commands, gateways, MCP and subagents.
- **Real agent loop** — streaming tool-calling, compression, prompt caching,
  subagents, vision (`--image`, chat attachments, and the `vision_analyze`
  tool for image files and URLs), effort `off` … `xhigh`, and the `run_go`
  tool for fast, type-checked Go scripts instead of ad-hoc Python.
- **Learning** — bounded `MEMORY.md`/`USER.md`, optional background review,
  progressive-disclosure skills, `go-agent skills install` from GitHub, and
  agent-driven `skill_manage` install/search (installs are lint-gated).
- **Conversation control** — `/undo`, `/retry`, `/rollback` (restore the
  files a turn changed), `/fork` (branch a session at a message seq),
  `/export`, plus `/model`, `/effort`, `/compress`, `/memory`; sessions live
  in pure-Go SQLite with FTS5. In the TUI and plain
  REPL, `@path`, `@"quoted path"`, `@dir/` and `@diff` attach workspace files,
  listings or the current git diff to a message (read-only, capped at 32 KiB
  per block and 128 KiB per message, secrets redacted).
- **Goal loops** — `go-agent goal "<task>" --verify "<cmd>"` (and `/goal`)
  repeats agent turns until a shell check exits 0, feeding each failure back
  and stopping on `[BLOCKED: reason]`, `--max-cycles`, or a budget pause.
- **Reliability & safety** — retry with backoff and `Retry-After`, fallback
  provider/model, Docker sandbox, deny-by-default allowlists, remote approvals,
  and automatic `[REDACTED]` secret masking in tool output and exports.
- **Gateways & automation** — WhatsApp (whatsmeow, QR pairing) and Discord
  (`disgoorg/disgo`, live-edited progress, native approval buttons), plus a
  cron scheduler that delivers results to either chat and a `service install`
  command (systemd/launchd/Scheduled Task) with 15s graceful shutdown. Optional
  Whisper-compatible STT turns voice messages into `[語音轉錄]` text. Gateway
  sessions can send generated files from the working directory back to the
  same chat with the `send_media` tool (images or documents). Event-driven
  webhooks with HMAC verification trigger agent turns from external systems.

## Quick start

```sh
go build -o go-agent ./cmd/agent     # add -ldflags "-s -w" for a smaller binary
./go-agent setup                     # guided first-time configuration
./go-agent                           # full-screen TUI
```

Prebuilt binaries for `linux/amd64`, `linux/arm64`, `windows/amd64` and
`darwin/arm64` (with `checksums.txt`) are attached to every tagged release;
pushing a `vX.Y.Z` tag runs GoReleaser through `.github/workflows/release.yml`.
`go-agent --version` reports the build version.

Manual path: `./go-agent config init` creates `~/.go-agent` (or `$GO_AGENT_HOME`);
edit `.env` and set `OPENAI_API_KEY` / `ANTHROPIC_API_KEY` / ...

Useful invocations:

```sh
./go-agent -q "summarize this repo"          # one prompt, streamed to stdout
echo "what changed today?" | ./go-agent -q - # prompt from stdin
./go-agent -q "what is wrong here?" --image err.png
./go-agent --effort high -q "find the race condition"
./go-agent --plain                           # streaming line REPL
./go-agent --resume <session-id>             # continue a saved session
./go-agent --yolo                            # auto-approve for this run
./go-agent --provider anthropic --model claude-sonnet-4-5
./go-agent goal "make the tests pass" --verify "go test ./..."   # fix until verified
./go-agent acp                               # ACP server for editors (stdio)
```

All state lives in one directory (`--home`, `$GO_AGENT_HOME`, or `~/.go-agent`):

```text
config.yaml   provider/model/agent settings      memories/   MEMORY.md, USER.md
.env          secrets (API keys, bot tokens)     skills/     user-installed skills
state.db      sessions, messages, cron jobs      profiles/   isolated profile homes
whatsapp.db   paired WhatsApp device keys        SOUL.md     agent personality
version-override.json  pinned WhatsApp web client version (see below)
auth/         subscription OAuth credentials (0600, never in Git)
tmp/          spilled tool output (over 16 KB or 200 lines)
checkpoints/  per-turn file snapshots for /rollback
service/      generated Windows Scheduled Task definition (service install)
```

Secrets belong in `.env`, never in `config.yaml`.

## Profiles

```sh
./go-agent profile list
./go-agent profile create work --copy-env    # LLM keys only, never gateway tokens
./go-agent --profile work                    # one run
./go-agent profile use work                  # make it the default
./go-agent profile create guest              # hardened, isolated guest preset
./go-agent profile delete work --force
```

Each profile is a self-contained home under `<home>/profiles/<name>`. The
`guest` preset forces `deny-dangerous` and disables gateways, MCP and subagents.

## Editor integration (ACP)

`go-agent acp` speaks ACP v1 over stdin/stdout. Example (Zed `settings.json`):

```json
{
  "agent_servers": {
    "go-agent": { "type": "custom", "command": "C:/path/to/go-agent.exe", "args": ["acp"] }
  }
}
```

Use `"args": ["acp", "--profile", "work"]` to scope it to a profile.

## Configuration

```sh
./go-agent config show                       # effective YAML (secrets redacted)
./go-agent config set model gpt-4o-mini
./go-agent config set reasoning_effort medium
./go-agent config set approval_mode deny-dangerous
./go-agent config set memory.background_review true
./go-agent config set sandbox.backend docker
./go-agent config set gateway.discord.allowed_user_ids "123456789012345678"
```

Approval modes: `ask` (ordinary commands run, dangerous ones prompt),
`ask-all` (prompt for every command), `deny-dangerous` (refuse dangerous),
`yolo` (allow all). Switch models with `./go-agent model set
anthropic:claude-sonnet-4-5` or `/model`.

Effort is `off`/`low`/`medium`/`high`/`xhigh` via `reasoning_effort`,
`--effort` or `/effort`: OpenAI-compatible providers receive
`reasoning_effort`, Anthropic receives matching `thinking.budget_tokens`.

`provider: openai-responses` speaks the OpenAI Responses API directly (default
endpoint `https://api.openai.com/v1/responses`). Reasoning models keep their
chain of thought across tool iterations: requests ask for
`include: ["reasoning.encrypted_content"]` and the returned reasoning items are
replayed verbatim on the next request even though `store` is always `false`.
The `codex` subscription provider uses the same wire format against
`chatgpt.com/backend-api/codex`.

`sandbox.backend: docker` runs terminal commands and `run_go` (with a Go-equipped
image such as `golang:alpine`) in a hardened container (read-only root, writable
`/tmp`, no network, memory/CPU/PID limits, workdir at `/workspace`); host
`process_manage` is automatically disabled under Docker sandbox. Transient LLM failures (408/429/5xx, resets, EOF)
retry with backoff; when retries run out an optional
`fallback.provider`/`fallback.model` takes over (empty model disables it).
Credentials in tool output, logs, web extractions and `/export` become
`[REDACTED]`.

Background work can use cheaper models: `auxiliary.compression`,
`auxiliary.title` and `auxiliary.review` each accept a `{provider, model}`
pair (for example `./go-agent config set auxiliary.review.model
claude-haiku-4-5`). Unset fields fall back to the main provider/model
(compression also honors `summary_model`). A model-generated session title is
only produced when `auxiliary.title` is configured; otherwise the title comes
from the first message with no API call.

Every API call is recorded in `state.db`'s `usage_ledger`; inspect it with
`./go-agent usage [--month|--by-source]` (tokens, estimated USD, cache hit
rate). Set `budget.daily_usd_limit` / `budget.session_usd_limit` to enforce a
spend cap: `budget.on_exceed: pause` (default) refuses further calls with an
explicit error, `warn` only notices once. Prices for models outside the
built-in table can be supplied under `budget.prices` (USD per million tokens,
keyed by model prefix).

### Semantic recall

`embeddings` adds semantic recall on top of full-text search: `session_search`
fuses FTS5 hits with nearest-neighbor hits over message embeddings using
reciprocal rank fusion, so a paraphrase with no keyword overlap can still find
the conversation where it happened. A background indexer embeds new
user/assistant/summary messages every `embeddings.index_interval_seconds`;
`./go-agent sessions reindex [--limit N] [--reset]` backfills existing history
and `--reset` drops rows from a previous model. Embedding spend is recorded in
`usage_ledger` under source `embeddings` and respects `budget.daily_usd_limit`.

```sh
./go-agent config set embeddings.enabled true
./go-agent config set embeddings.base_url https://api.openai.com/v1
./go-agent config set embeddings.api_key_env OPENAI_API_KEY
./go-agent config set embeddings.model text-embedding-3-small
./go-agent sessions reindex
```

It is **disabled by default** because enabling it sends message text to the
configured endpoint and bills that API key. Any endpoint failure — offline,
timeout, bad credentials, dimension changes — degrades `session_search` to the
previous pure-FTS behavior with a single warning, and the tool description and
output stay identical while it is off. The vector scan is bounded by
`embeddings.max_scan` (default 5000 newest messages); an index larger than that
warns once and ranks only the scanned window. With `embeddings.dimensions: 0`
the provider picks the width; if it ever changes width for the same model, run
`./go-agent sessions reindex --reset`.

### Lifecycle hooks

`hooks` runs an external command or an HTTPS webhook when a lifecycle event
fires. Each hook receives one JSON document (stdin for commands, POST body for
webhooks) describing the event: `event`, `time`, `session_id`, `tool`,
`arguments`, `result`, `error`, `duration_ms`, plus `reason`/`on_exceed` for
budget breaches and `job_id`/`job_name`/`run_id`/`run_status` for cron
failures. The document is redacted before it leaves the process.

```yaml
hooks:
  on_tool_before:            # a non-zero exit vetoes the tool call
    command: /usr/local/bin/policy-check
    args: ["--profile", "strict"]
    timeout_seconds: 10
  on_tool_after:
    webhook: https://hooks.example.com/go-agent
  on_cron_fail:
    command: notify-send
    args: ["cron failed"]
  on_budget_exceed:
    webhook: https://hooks.example.com/budget
```

Commands run without a shell, default to a 10s timeout (300s max) and fail
closed: a command that cannot start or times out also vetoes `on_tool_before`,
including tool calls made by subagents. Webhooks only notify and never veto;
plain `http` webhooks are accepted for loopback hosts only, and redirects are
not followed. `on_budget_exceed` fires at most once per session.

### Backup and restore

`go-agent backup` writes a `.tar.gz` containing `config.yaml`, `SOUL.md`,
`memories/`, `skills/` and a consistent snapshot of `state.db` (taken with
SQLite's `VACUUM INTO`, so a running gateway cannot produce a torn copy).

```sh
go-agent backup                          # go-agent-backup-<timestamp>.tar.gz
go-agent backup -o /backups/agent.tar.gz
```

Secrets and device state are excluded by design: `.env`, `auth/` (subscription
OAuth tokens), `whatsapp.db` (WhatsApp pairing) and `tmp/`. After extracting
the archive into a new home, re-create `.env`, run `go-agent login <provider>`
for subscription auth, and re-pair WhatsApp.

### Subscription logins

Claude, ChatGPT (Codex), Gemini and Antigravity subscriptions can be used in
place of API keys:

```sh
./go-agent login claude       # open the URL, then paste the code it shows
./go-agent login codex        # loopback callback on http://localhost:1455
./go-agent login gemini       # paste the Google authorization code
./go-agent login antigravity  # loopback callback on http://localhost:8085
./go-agent auth status
./go-agent logout gemini
```

Then select the mode in `config.yaml`:

```yaml
provider: gemini       # claude/anthropic, codex, gemini or antigravity
model: gemini-3-flash
auth:
  mode: subscription
  provider: gemini
```

Credentials live in `<home>/auth/<provider>.json` at 0600 and are refreshed
automatically before expiry (3-minute skew, single-flight per file). Tokens
never enter `state.db`, logs, or Git. Claude and Codex change only HTTP auth
headers, so the system prompt, tool definitions and request body are exactly
what API-key mode sends and prompt caching is unaffected. A revoked refresh
token (`invalid_grant`) is reported as "run `go-agent login <provider>`"
instead of being retried.

Provider wire formats: Claude reuses the Anthropic Messages client with the
`oauth-2025-04-20` beta headers; Codex talks the Responses API against
`chatgpt.com/backend-api/codex`; Gemini and Antigravity use Google's Cloud Code
`v1internal:streamGenerateContent` protocol. At login, go-agent provisions a
Cloud Code project (`loadCodeAssist`/`onboardUser`) and stores it with the
credential — Gemini without one falls back to the AI Studio endpoint, while
Antigravity requires one. Antigravity also prepends the identity preamble its
backend mandates and sends `toolConfig: VALIDATED`; that prefix is deterministic
for the session, never mixed into API-key mode. Model names are passed through,
so use the provider's catalog (`auth status` shows the resolved plan).

> The OAuth client IDs and Google client secrets are the public ones the
> official CLIs ship. Depending on provider terms, subscriptions may not be
> licensed for third-party clients; check before relying on this mode.

### Project instructions

At session start go-agent looks for `.go-agent.md`, `AGENTS.override.md`,
`AGENTS.md` or `CLAUDE.md` (in that priority order), walking from the working
directory up to the Git root, and folds the first hit into the system prompt.
During the session, reading a file in a deeper subdirectory loads that
directory's `AGENTS.md` / `.go-agent.md` once as a system message, so a monorepo
can keep rules next to the code.

### Goal loops

`go-agent goal "<task>" --verify "<shell command>"` (or `/goal "<task>"
--verify "<cmd>"` in the TUI/REPL) alternates agent turns with the verification
command: exit 0 ends the run, a failure feeds its exit code and output tail into
the next cycle, and `--max-cycles` (default 10, capped at 50), a
`[BLOCKED: reason]` reply or a budget pause stops it. The CLI exits non-zero
unless the goal was verified.

### File checkpoints

Before `write_file` or `patch` changes a file, the original content is
snapshotted under `<home>/checkpoints/<session_id>/<turn_id>/` (up to 5 MiB per
file). `/rollback` restores the newest checkpointed turn, `/rollback <turn_id>`
restores a specific one, and `/rollback list` shows what is available; pair it
with `/undo` for conversation-plus-files rollback. Subagent writes inherit the
turn's checkpoint hook. Terminal commands (`git`, `sed`, formatters) are not
covered.

### Sessions and skills

```sh
./go-agent sessions list --limit 20
./go-agent sessions search "postgres migration" --limit 10   # FTS5
./go-agent skills list
./go-agent skills install owner/repo
./go-agent skills install owner/repo/sub/path --category devops
./go-agent skills install owner/repo --overwrite --allow-warnings
```

The installer rejects symlinks, absolute paths and `..` traversal, lints for
prompt injection and credential access, and refuses on warnings unless
`--allow-warnings` is passed.

Skill usage is tracked in `state.db` (`skill_meta`). Agent-created skills unused
for 14 days are marked stale, and after 30 days `./go-agent skills curate` moves
them to `skills/.archive/` (restore with `./go-agent skills restore <name>`);
installed skills are never touched. With `memory.write_approval` /
`skills.write_approval` enabled, background-review writes are staged under
`memories/pending/` and `skills/.pending/` instead of being applied; review them
with `./go-agent memory pending` / `./go-agent skills pending`, then
`approve <id|all>` or `discard <id|all>`.

## Subagents

`delegate_task` runs isolated child agents. Pass `worktree_isolation: true` to
give each child its own Git worktree (`.worktrees/agent-<task_id>`, branch
`agent/<task_id>`, tools re-rooted inside it); the report includes the branch
and diff stat. Pass `async: true` to get job ids back immediately:
`agent_manage` (and `/agents` in the TUI) lists, inspects, cancels and steers
background jobs, whose state lives in `state.db`.

## Scheduled jobs

```sh
./go-agent cron add --name "morning brief" \
  --schedule "0 9 * * *" --timezone Asia/Taipei \
  --prompt "Summarize overnight changes in the repo" \
  --deliver-platform discord --deliver-target <channel-id>
./go-agent cron add --name "disk check" --schedule "*/30 * * * *" \
  --no-agent --prompt "df -h | tail -1"          # prompt runs as a command, zero LLM cost
./go-agent cron add --name "site watch" --schedule "*/10 * * * *" \
  --pre-check "curl -fsS https://example.com/health | grep -q ok" \
  --prompt "Check the site logs and report what changed" --deliver-platform discord --deliver-target <channel-id>
./go-agent cron list
./go-agent cron run <id>          # execute now
./go-agent cron history <id> --limit 10
./go-agent cron pause|resume|remove <id>
```

Schedules are 5-field cron expressions or `@hourly`, `@daily`, `@every 5m`;
`--once` takes an RFC3339 timestamp. Schedules are evaluated in UTC unless the
job sets `--timezone` (an IANA name such as `Asia/Taipei`). Jobs run with
`deny-dangerous` unless created with `--allow-dangerous`; the model can manage
them via `cronjob_manage`.

Two zero-token gates keep routine monitoring quiet (pre-check commands time out
after 30s):

- `--pre-check <command>` runs before the model. By default **exit code 0 wakes
  the agent** and the command's stdout is injected into the prompt; any other
  exit records a `skipped` run and the model is never called. Set
  `--pre-check-trigger on_nonzero` to flip the convention.
- `--no-agent` runs `--prompt` itself as a shell command (or `--script` runs a
  separate one) with no LLM. The output is delivered as the result, unless it
  is empty or contains the `[SILENT]` sentinel.

A job that fails with a transient error (connection refused, timeout, 429, …)
is retried after 1m, then 5m, then 15m (at most three retries); intermediate
attempts are recorded as `retrying` and do not notify. Notifications for
consecutive identical terminal errors are deduped, so a persistently broken
job posts its error once instead of every run.

Agent jobs can also end with `[SILENT]` (as the whole reply or its own first or
last line) to record a successful run without posting to chat. `[SILENT]` in
the middle of a report is treated as ordinary content and delivered.

## Inbound webhooks

`POST /hooks/{name}` triggers an agent turn from an external event (a GitHub
push, a CI failure, a monitoring alert). It complements cron: cron is
time-driven, webhooks are event-driven.

```yaml
# config.yaml
webhook:
  enabled: true
  listen: "127.0.0.1:8787"        # loopback by default; anything else needs bearer_token_env
  hooks:
    - name: github-push
      secret_env: GITHUB_WEBHOOK_SECRET   # put the secret in .env
      prompt: |
        GitHub event {{.EventType}} (delivery {{.DeliveryID}}):
        {{.Body}}
      deliver_to: "discord:123456789012345678"   # optional push of the result
      approval_mode: deny-dangerous               # or yolo (see below)
```

```sh
openssl rand -hex 32                       # generate the secret; add it to .env

go-agent gateway start                     # adapters + cron + webhook (--no-webhook skips it)
go-agent webhook serve                     # or serve the endpoint alone (no adapters, no cron)

go-agent webhook runs --hook github-push   # inspect executions
```

Requests must carry an HMAC-SHA256 signature: `X-Hub-Signature-256:
sha256=<hex>` over the raw body (GitHub style) and/or `X-Webhook-Signature`
over `timestamp.body` with `X-Webhook-Timestamp` (Stripe style, which is what
enables the ±5 minute replay window). A timestamp without the generic
signature is rejected, because the GitHub-style header does not cover it — so
GitHub-style deliveries have no timestamp-bound replay protection. Events run
one at a time per hook (a second event gets `409`), accepted events are rate
limited (`429`), and oversized bodies are refused (`413`). Each run is
recorded in `webhook_runs`; `[SILENT]` replies are not pushed. Non-loopback
listeners additionally require a bearer token (`bearer_token_env`). Hooks run
with `approval_mode: deny-dangerous` by default; `yolo` is available but lets
the triggered session run dangerous commands unattended.

## MCP servers

```yaml
mcp_servers:
  filesystem:
    command: npx
    args: ["-y", "@modelcontextprotocol/server-filesystem", "/home/me/project"]
    include: ["read_*", "list_*"]   # optional globs, matched on the remote or
    exclude: ["*_delete"]           # mcp_<server>_<tool> name; exclude wins
  docs:
    transport: http          # stdio (default), http
    url: https://example.com/mcp
    headers: { Authorization: "Bearer ${DOCS_TOKEN}" }
  remote-oauth:
    transport: http
    url: https://mcp.example.com/mcp
    oauth:                   # OAuth 2.1 + PKCE; empty client_id = dynamic registration
      client_secret_env: MCP_CLIENT_SECRET
      scopes: ["mcp.read"]
```

Remote servers that answer `401` are authorized through the MCP OAuth 2.1
flow: the authorization server is discovered, a loopback callback
(`127.0.0.1`) receives the code, and the URL is printed and opened in a
browser. Tokens, including refresh tokens, are cached in
`<home>/mcp_tokens.json` (0600) and refreshed automatically; delete the file to
force re-authorization. `client_id` / `client_secret_env` select a
pre-registered client instead of dynamic registration.

Servers connect in the background and in parallel, so a slow server never
delays startup or the first token. By default discovered tools are exposed
lazily through the `mcp_search`, `mcp_describe` and `mcp_call` meta tools, so
their schemas do not bloat every prompt; the model searches for a tool, reads
its schema, then calls it. Set `mcp: { lazy_tools: false }` to put every
discovered tool in the tool list directly instead (a session only sees servers
that finished connecting before it started). A failing server is reported as a
warning; the rest of the agent still starts. A dropped session is reconnected
in the background with exponential backoff. `env` and `headers` support
`${VAR}` expansion from the process environment or `.env`.

## WhatsApp and Discord gateway

One process serves both adapters plus the cron scheduler:

```sh
./go-agent gateway whatsapp-login                     # pair, then allowlist senders
./go-agent config set gateway.whatsapp.allowed_phones "+886912345678"
./go-agent config set gateway.whatsapp.enabled true
./go-agent config set gateway.whatsapp.allow_self_chat true

# Discord: create a bot, put DISCORD_BOT_TOKEN in .env, then allowlist users
./go-agent config set gateway.discord.enabled true
./go-agent config set gateway.discord.allowed_user_ids "123456789012345678"

./go-agent gateway start             # both adapters + cron
./go-agent gateway start --cron-only # scheduler only
./go-agent gateway status            # adapters, allowlists, cron count
./go-agent service install           # run at login, restart after a crash
./go-agent service status
./go-agent service uninstall
```

If WhatsApp closes the connection with a 405 ("client outdated"), the gateway
fetches the latest web client version, saves it to
`<home>/version-override.json` (so it survives restarts and upgrades) and
reconnects once. Manage the version yourself with:

```sh
./go-agent whatsapp version                    # built-in version and override
./go-agent whatsapp version --latest           # ask web.whatsapp.com
./go-agent whatsapp version --set 2.3000.1023  # pin a version
./go-agent whatsapp version --clear            # back to the built-in version
```

`service install` registers the gateway as a per-user login service — a
systemd `--user` unit on Linux, a LaunchAgent on macOS, or a Scheduled Task on
Windows — then starts it. Shutdown is graceful: on SIGINT/SIGTERM the gateway
refuses new messages, waits up to 15s for in-flight turns and their DB writes,
then stops. SQLite connections use `busy_timeout=5000` and `foreign_keys=ON`;
when WAL cannot be enabled (NFS, virtiofs, read-only mounts) it falls back to
`journal_mode=DELETE` and prints a startup warning.

Allowlists are **deny by default**. Dangerous commands prompt in the chat
(native buttons on Discord, `approve <id>` / `always <id>` / `deny <id>` on
either). Discord uses `disgoorg/disgo` for live progress edits. Chat commands
include `/stop`, `/new`, `/status`, `/model`, `/effort`, `/undo`, `/retry`,
`/export`, `/compress`, `/skills`, `/memory`, `/yolo` and `/help`. Cron jobs
with `--deliver-platform` and `--deliver-target` push results through the
running gateway.

Voice messages can be transcribed automatically: set `stt.enabled: true` and
point `stt.base_url` / `stt.model` at an OpenAI-Whisper compatible endpoint
(OpenAI `whisper-1`, or Groq `https://api.groq.com/openai/v1` with
`whisper-large-v3`). WhatsApp voice notes and Discord audio attachments then
reach the agent as `[語音轉錄] ...` text; the key comes from `stt.api_key_env`
(`OPENAI_API_KEY` by default). Audio is processed in memory only. `stt.language`
optionally pins the language (e.g. `zh`).

## Read-only dashboard

`go-agent serve` serves a small read-only page for the current home directory:
recent sessions and their messages, cron run history, usage statistics and the
memory files. It reads `state.db` and never writes; there is no chat endpoint.

```sh
./go-agent serve                       # http://127.0.0.1:8069
./go-agent config set server.listen 127.0.0.1:9100
```

The default `server.listen` is loopback only. Binding another interface (for
example `0.0.0.0:8069`) is refused unless `server.bearer_token_env` names an
environment variable that holds a token; every request must then send
`Authorization: Bearer <token>`. The token itself belongs in `.env`.

## Architecture

```text
cmd/agent          entrypoint → internal/cli (cobra, runtime wiring, subcommands)
internal/config    config.yaml + .env, profiles, dotted-path get/set
internal/store     SQLite: sessions, messages + FTS5, cron jobs/runs
internal/llm       streaming client, retries/fallback, effort mapping
internal/agent     prompt, ReAct loop, compression, subagents, review
internal/acp       ACP v1 stdio server for editor integrations
internal/{memory,skills,redact}   curated memory, skill loader/installer, masking
internal/tools     files, terminal, Docker sandbox, run_go, web, session search
internal/{mcp,cron,gateway}       MCP client, scheduler, WhatsApp/Discord (disgo)
internal/service   systemd/launchd/Scheduled Task install for the gateway
internal/server    optional read-only local dashboard (go-agent serve)
internal/tui       TUI, plain REPL, single-query runner, slash commands
```

## License

MIT — see [LICENSE](LICENSE). CI and release builds run on GitHub Actions
(`.github/workflows/`).
