<img src="assets/icon.svg" width="64" height="64" alt="">

# go-agent

> 📘 **New here? Read the [complete user guide](docs/USER_GUIDE.md)** — installation, `go-agent setup`, the TUI and REPL, every `config.yaml` field, memory and skills, cron and webhooks, MCP, WhatsApp/Discord, and troubleshooting.

A lean personal AI agent written in pure Go: a full-screen TUI, a streaming
plain REPL, headless single-query mode, persistent memory and skills, scheduled
jobs, MCP tool servers, and WhatsApp/Discord gateways — with **zero CGO**, so
one static binary runs on Windows, Linux and macOS with a small memory
footprint and no interpreter or runtime dependencies.

## Highlights

- **Guided setup** — `go-agent setup` configures provider, model, reasoning
  effort, API key and approval mode, then optionally Discord (token probe,
  Message Content Intent check, invite link, owner-ID suggestion) and WhatsApp
  (self-chat, phone allowlist, optional QR pairing).
- **Three front ends + ACP** — Bubble Tea v2 TUI (pure-Go Markdown renderer),
  `--plain` REPL (selected automatically when stdin or stdout is not a
  terminal), `-q` headless mode, and `go-agent acp` for Zed, JetBrains and
  T3 Code.
- **Isolated profiles** — `go-agent profile` gives each identity its own
  config, `.env`, sessions, memory and skills. Profiles inherit the base
  home's LLM endpoint settings and always receive a copy of its subscription
  OAuth credentials (files copied at 0600 — never symlinked or shared); the
  `guest` preset locks down dangerous commands, gateways, MCP and subagents.
- **Real agent loop** — streaming tool calling, prompt-cache-aware history,
  compression, subagents, vision (`--image`, chat attachments, and the
  `vision_analyze` tool for image files and URLs), effort `off` … `xhigh`,
  and the `run_go` tool for fast, type-checked Go scripts instead of ad-hoc
  Python.
- **Learning** — bounded `MEMORY.md`/`USER.md`, optional background review,
  progressive-disclosure skills, `go-agent skills install` from GitHub, and an
  agent-facing `skill_manage` (installs are lint-gated). Curation is explicit:
  `go-agent skills curate` marks agent-created skills stale after 14 unused days
  and archives them after 30; nothing is archived behind your back.
- **Conversation control** — `/undo`, `/retry`, `/rollback` (restore the files
  a turn changed), `/fork` (branch a session at a message seq), `/export`,
  plus `/model`, `/effort`, `/compress`, `/memory`. Sessions live in pure-Go
  SQLite with FTS5. In the TUI and plain REPL, `@path`, `@"quoted path"`,
  `@dir/` and `@diff` attach workspace files, listings or the current git diff
  to a message (read-only, 32 KiB per block, 128 KiB per message, secrets
  redacted).
- **Goal loops** — `go-agent goal "<task>" --verify "<cmd>"` (and `/goal`)
  repeats agent turns until a shell check exits 0, feeding each failure back
  and stopping on `[BLOCKED: reason]`, `--max-cycles`, or a budget pause.
- **Reliability & safety** — retry with jittered exponential backoff and
  `Retry-After`, fallback provider/model, Docker sandbox, deny-by-default
  allowlists, remote approvals, and automatic `[REDACTED]` secret masking in
  tool output, exports and gateway replies.
- **Gateways & automation** — WhatsApp (whatsmeow, QR pairing, 405
  self-healing via a pinned client version) and Discord (disgo, live-edited
  progress message, native approval buttons, per-channel FIFO ordering), plus
  a cron scheduler that delivers results to either chat and a `service install`
  command (systemd/launchd/Scheduled Task) with a graceful drain (15s for
  in-flight turns). Optional
  Whisper-compatible STT turns voice messages into `[語音轉錄] …` text. Gateway
  sessions can send generated files from the working directory back to the
  same chat with the `send_media` tool. Inbound webhooks with HMAC
  verification trigger agent turns from external systems.

## Quick start

Requires Go 1.26.3 or newer (pure Go; `CGO_ENABLED=0`).

```sh
git clone https://github.com/Miku0139oao/go-agent
cd go-agent
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o go-agent ./cmd/agent
./go-agent setup        # guided first-time configuration
./go-agent              # full-screen TUI
```

`go-agent setup` walks through six steps: home/SOUL, provider (OpenAI,
Anthropic, OpenRouter or any OpenAI-compatible endpoint) with base URL, model,
effort and hidden API-key prompt, approval mode + background learning, optional
Discord, optional WhatsApp, then writes `config.yaml` (and `.env` only when you
entered an API key or bot token).

Prebuilt archives for `linux/amd64`, `linux/arm64`, `windows/amd64` and
`darwin/arm64`, with `checksums.txt`, are attached to every tagged release;
pushing a `vX.Y.Z` tag runs GoReleaser through `.github/workflows/release.yml`.
Archives contain the binary as `go-agent.exe` (Windows) or `go-agent`.
`go-agent --version` reports `go-agent version <version>` (`dev` for source
builds).

On Windows the latest release installs without Go:

```powershell
irm https://github.com/Miku0139oao/go-agent/releases/latest/download/install.ps1 | iex
```

The script verifies `checksums.txt`, installs into
`%LOCALAPPDATA%\Programs\go-agent` and adds that directory to the user PATH.
`-Version`, `-Dir` and `-NoPath` — or `GO_AGENT_VERSION`,
`GO_AGENT_INSTALL_DIR` and `GO_AGENT_NO_PATH` with `irm | iex` — override the
defaults, and `go-agent upgrade` later fetches the newest stable release.
Linux and macOS use `install.sh` from the repository root.

Manual path: `./go-agent config init` creates the home directory (default
`~/.go-agent`, or `$GO_AGENT_HOME`/`--home`), a commented `config.yaml`,
`SOUL.md` and an `.env` template. Add a key to `.env` — `OPENAI_API_KEY`,
`ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY`, … — then start the agent.

Useful invocations:

```sh
./go-agent -q "summarize this repo"            # one prompt, answer streamed to stdout
echo "what changed today?" | ./go-agent -q -   # prompt from stdin
./go-agent -q "what is wrong here?" --image err.png
./go-agent --effort high -q "find the race condition"
./go-agent --plain                             # streaming line REPL
./go-agent --resume <session-id>               # continue a saved session (full UUID)
./go-agent --yolo                              # auto-approve for this run
./go-agent --provider anthropic --model claude-sonnet-4-5
./go-agent goal "make the tests pass" --verify "go test ./..."   # fix until verified
./go-agent acp                                 # ACP server for editors (stdio)
```

Positional words are also a prompt: `./go-agent "hello"` behaves like
`-q "hello"` (and accepts `--image`). Anything that is not a registered
subcommand is sent to the model, not rejected.

## Command overview

Global flags on every command: `--home <dir>` (default `$GO_AGENT_HOME`, else
`~/.go-agent`), `--profile <name>`, `--workdir <dir>` (roots file and terminal
tools). Root-only flags: `-q/--query`, `--plain`, `--resume`, `--yolo`,
`--provider`, `--model`, `--effort`, `--image` (repeatable), `--max-iterations`.

| Command | Purpose |
|---|---|
| `go-agent [flags] [prompt…]` | Root chat: full-screen TUI, `--plain` REPL, or headless with `-q` |
| `go-agent setup` | Six-step guided configuration wizard |
| `go-agent config init [--force]` | Create home, `config.yaml`, `SOUL.md`, `.env` template |
| `go-agent config show` | Print the effective config (MCP secrets redacted) |
| `go-agent config get <dot.key>` | Print one value |
| `go-agent config set <dot.key> <value>` | Validate and save one value (rewrites the file) |
| `go-agent model show` / `model set [provider:]<model>` | Inspect or set the active model |
| `go-agent login <provider>` / `logout <provider>` | Subscription OAuth login (claude, codex, gemini, antigravity) |
| `go-agent auth status` | List subscription credentials, expiry and plan |
| `go-agent profile list\|current\|create\|use\|delete` | Isolated homes under `<home>/profiles/<name>` |
| `go-agent sessions list\|search\|delete\|reindex` | Browse, FTS5-search, delete, embed history |
| `go-agent memory pending\|approve\|discard` | Review staged background-review memory writes |
| `go-agent skills list\|view\|install\|curate\|restore\|pending\|approve\|discard` | Skill management |
| `go-agent goal "<goal>" --verify "<cmd>"` | Alternate agent turns with a shell check until it passes |
| `go-agent cron add\|list\|run\|history\|pause\|resume\|remove` | Scheduled agent/script jobs |
| `go-agent gateway start [--cron-only] [--no-webhook]` | WhatsApp/Discord adapters + cron + webhook endpoint |
| `go-agent gateway whatsapp-login` | Terminal QR pairing for WhatsApp |
| `go-agent gateway status` | Allowlists, cron counts, session-db presence (no connection) |
| `go-agent whatsapp version [--latest\|--set V\|--clear]` | Inspect/pin the WhatsApp web client version |
| `go-agent webhook serve` / `webhook runs` | Serve only the inbound `POST /hooks/{name}` endpoint, or inspect runs |
| `go-agent serve [--listen ADDR]` | Read-only local dashboard (default `127.0.0.1:8069`) |
| `go-agent acp` | ACP v1 JSON-RPC agent server on stdio |
| `go-agent service install\|uninstall\|status` | Per-user login service for the gateway |
| `go-agent backup [-o PATH]` | Archive config, SOUL, memories, skills and a consistent `state.db` snapshot |
| `go-agent usage [--today\|--month] [--by-source]` | Token usage, estimated USD, cache hit rate |
| `go-agent completion bash\|fish\|powershell\|zsh` | Shell completion script |
| `go-agent --version` | Build version |

## The home directory

All state lives in one directory (`--home`, `$GO_AGENT_HOME`, or `~/.go-agent`):

```text
config.yaml   provider/model/agent settings      memories/   MEMORY.md, USER.md, pending/
.env          secrets (API keys, bot tokens)     skills/     skills, .pending/, .archive/
state.db      sessions, messages, FTS5, cron,    profiles/   isolated profile homes
              usage ledger, webhook runs, jobs   SOUL.md     agent personality
whatsapp.db   paired WhatsApp device keys        auth/       subscription OAuth credentials
version-override.json  pinned WhatsApp client version        (dirs 0700, files 0600)
mcp_tokens.json  MCP OAuth token cache           tmp/        spilled tool output (>16 KB / 200 lines)
checkpoints/  per-turn snapshots for /rollback (created on the first mutating turn)
service/      Windows Scheduled Task definition (created by service install)
```

`config.yaml` never stores API keys; secrets belong in `.env`, which is loaded
before the config and never overrides an already-set process variable.
`config init` creates the skeleton (`memories/`, `skills/`, `tmp/`, `auth/`)
plus the three starter files; everything else is created on first use. Many
commands run the same directory bootstrap, so even `go-agent serve` or
`go-agent sessions list` creates `auth/`, `memories/`, `skills/`, `tmp/` and
`state.db` in a fresh home. Spill files in `tmp/` are never cleaned
automatically and are safe to delete while no turn is running.

## Profiles

```sh
./go-agent profile list
./go-agent profile create work --copy-env   # LLM keys only, never gateway tokens
./go-agent --profile work                   # one run
./go-agent profile use work                 # make it the default
./go-agent profile create guest             # hardened guest preset
./go-agent profile delete work --force
```

A profile is a self-contained home under `<home>/profiles/<name>`; `default` is
the base home itself. Creation inherits `provider`, `model`, `base_url`,
`api_key_env`, `retry` and `fallback` from the base config, and **always copies
`<home>/auth/`** (subscription credentials, 0600) into the new profile.
`--copy-env` copies only `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`,
`OPENROUTER_API_KEY` and the configured key-variable names — gateway tokens are
never copied. The `guest` preset forces `deny-dangerous`, disables background
review, gateways and subagents (`subagent.max_depth: 0`), empties
`mcp_servers`, and installs a restricted guest `SOUL.md`.

## Configuration

```sh
./go-agent config show                       # effective YAML (MCP secrets redacted)
./go-agent config set model gpt-4o-mini
./go-agent config set reasoning_effort medium
./go-agent config set approval_mode deny-dangerous
./go-agent config set memory.background_review true
./go-agent config set sandbox.backend docker
./go-agent config set gateway.discord.allowed_user_ids "123456789012345678"
```

`config set` validates the whole config and saves atomically, but rewrites the
entire file from the merged struct: comments and unknown keys are dropped and
every default is written out. `webhook.hooks` and other structs or slices of
structs cannot be set from the CLI — edit YAML for those (plain `[]string`
values are settable, comma-separated).

Approval modes: `ask` (ordinary commands run, dangerous ones prompt), `ask-all`
(prompt for every command), `deny-dangerous` (refuse dangerous commands),
`yolo` (run everything). Switch models with `./go-agent model set
anthropic:claude-sonnet-4-5` or `/model`. The full field-by-field reference —
every section of `config.yaml` — is in the [user guide](docs/USER_GUIDE.md#3-configuration-reference).

A narrower alternative to `yolo` for routine work: keep `deny-dangerous` and
pre-approve specific actions.

```yaml
approval_mode: deny-dangerous
security:
  allow_commands:                 # whole-command globs, like deny_commands
    - "systemctl --user restart go-agent"
    - "rm -rf /tmp/*"
  allow_go_code:                  # exact run_go source digests, no globs
    - "sha256:…"                  # from `go-agent security allow-code cleanup.go`
  allow_go_risks:                 # pre-approve run_go by risk category instead
    - file-write                  # file-write has no path confinement — see guide
    - file-delete
```

Allowlisted commands run without asking in `ask`/`deny-dangerous` modes; the
list can never lift the hardline floor, `security.network: off`,
`security.deny_commands` or plan mode, `ask-all` still asks about everything,
and every grant is logged. `"*"` is equivalent to yolo. A `run_go` source
runs under `allow_go_risks` only when every category the classifier finds in
it (`file-write`, `file-delete`, `process-exec`, `network`, `unsafe`) is
listed; `network` is never honored while `security.network: off`.


Effort is `off`/`low`/`medium`/`high`/`xhigh` via `reasoning_effort`,
`--effort` or `/effort`. OpenAI Chat Completions receives `reasoning_effort`;
the Responses API receives `reasoning.effort`; Anthropic receives matching
`thinking.budget_tokens` (2048/8192/16384/32768); Gemini/Antigravity receive
`thinkingBudget` (1024/8192/16384/24576).

Providers: `openai` (default), `openrouter`, `ollama`, `lmstudio`, `custom`
(all speaking OpenAI Chat Completions against `base_url`), `anthropic` (alias
`claude`), `openai-responses`, `codex`, `gemini` and `antigravity`.
`openai-responses` speaks the Responses API directly (default endpoint
`https://api.openai.com/v1/responses`); reasoning models keep their chain of
thought across tool iterations via `include: ["reasoning.encrypted_content"]`
with `store: false`. The `codex` subscription provider uses the same wire
format against `chatgpt.com/backend-api/codex`. `gemini`/`antigravity` require
a subscription login.

`sandbox.backend: docker` runs terminal commands and `run_go` (with a
Go-equipped image such as `golang:alpine`) in a hardened container — read-only
root, writable `/tmp`, no network, memory/CPU/PID limits, workdir at
`/workspace`. Host `process_manage` is automatically disabled under Docker
sandbox. Transient LLM failures (HTTP 408/429/500/502/503/504, network errors,
EOF) retry with jittered exponential backoff honoring `Retry-After`; once the
retry budget is exhausted an optional `fallback.provider`/`fallback.model`
takes over (an empty `fallback.model` disables fallback). Retries and fallbacks
happen only while nothing has been streamed. Credentials in tool output, web
extractions and `/export` become `[REDACTED]`.

Background work can use cheaper models: `auxiliary.compression`,
`auxiliary.title` and `auxiliary.review` each accept a `{provider, model}`
pair (for example `./go-agent config set auxiliary.review.model
claude-haiku-4-5`). Unset fields fall back to the main provider/model; the
review and compression roles also honor `summary_model`. A model-generated
session title is produced only when `auxiliary.title` is configured; otherwise
the title is the first message shortened to 60 runes.

Every API call is recorded in `state.db`'s `usage_ledger`; inspect it with
`./go-agent usage [--today|--month] [--by-source]` (tokens, estimated USD,
cache hit rate). Set `budget.daily_usd_limit` / `budget.session_usd_limit` to
enforce a spend cap: `budget.on_exceed: pause` (default) refuses further calls
with an explicit error, `warn` notices once and continues. Costs are estimated
from a built-in price table (USD per million tokens); models outside it cost
`$0` and therefore never trigger a cap — add prices under `budget.prices`
(keyed by model prefix). Anthropic-style usage (`input_tokens` exclusive of
cache) and OpenAI-style usage (`prompt_tokens` inclusive of cached tokens) are
billed according to the provider that reported them. A relay that speaks the
OpenAI schema but bills Anthropic-style can therefore be mispriced; set
`provider: anthropic` when the endpoint really is Anthropic.

### Semantic recall

`embeddings` adds semantic recall on top of full-text search: `session_search`
fuses FTS5 hits with nearest-neighbor hits over message embeddings using
reciprocal rank fusion, so a paraphrase with no keyword overlap can still find
the conversation where it happened. A background indexer embeds new
user/assistant/summary messages every `embeddings.index_interval_seconds`;
`./go-agent sessions reindex [--limit N] [--reset]` backfills existing history.
Embedding spend is recorded in `usage_ledger` under source `embeddings`
(counts toward the daily cap; an explicit `sessions reindex` backfill ignores
the cap while still recording usage).

```sh
./go-agent config set embeddings.enabled true
./go-agent config set embeddings.base_url https://api.openai.com/v1
./go-agent config set embeddings.api_key_env OPENAI_API_KEY
./go-agent config set embeddings.model text-embedding-3-small
./go-agent sessions reindex
```

It is **disabled by default** because enabling it sends message text to the
configured endpoint and bills that API key. Any endpoint failure — offline,
timeout, bad credentials — degrades `session_search` to pure FTS with a single
warning and a five-minute cooldown, and the tool description and output stay
identical while it is off. The vector scan is bounded by `embeddings.max_scan`
(default 5000 newest messages); a larger index warns once and ranks only the
scanned window. `--reset` drops only rows from a *different model*. With
`embeddings.dimensions: 0` the provider picks the vector width; if it ever
changes width for the same model, the old rows are silently excluded from
vector search — set `embeddings.dimensions` to the new width (which triggers
re-embedding) or delete those rows; `reindex --reset` will not repair them.

### Lifecycle hooks

`hooks` runs an external command or an HTTPS webhook when a lifecycle event
fires. Each hook receives one JSON document (stdin for commands, POST body for
webhooks): `event`, `time`, `session_id`, `tool`, `arguments`, `result`,
`error`, `duration_ms`, plus `reason`/`on_exceed` for budget breaches and
`job_id`/`job_name`/`run_id`/`run_status` for cron failures. The document is
redacted before it leaves the process.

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

Commands run directly (no shell), default to a 10s timeout (300s max) and fail
closed: a command that cannot start or times out also vetoes `on_tool_before`,
including tool calls made by subagents. Webhooks only notify and never veto;
plain `http` webhooks are accepted for loopback hosts only, and redirects are
not followed. `on_budget_exceed` fires at most once per session runner.

### Project instructions

At session start go-agent looks for `.go-agent.md`, `AGENTS.override.md`,
`AGENTS.md` or `CLAUDE.md` (in that priority order), walking from the working
directory up to the Git root, and folds the first hit into the system prompt.
During the session, reading a file in a deeper subdirectory loads that
directory's `AGENTS.md` / `.go-agent.md` once as a system message, so a
monorepo can keep rules next to the code.

### Goal loops

`go-agent goal "<task>" --verify "<shell command>"` (or `/goal "<task>"
--verify "<cmd>"` in the TUI/REPL) alternates agent turns with the verification
command: exit 0 ends the run, a failure feeds its exit code and the last 8000
bytes of output into the next cycle, and `--max-cycles` (default 10, capped at
50), a `[BLOCKED: reason]` reply or a budget pause stops it. A verification
timeout is not fatal: it counts as a failed cycle and the loop continues. The
CLI exits non-zero unless the goal was verified.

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
./go-agent sessions search "postgres migration" --limit 10   # FTS5, quoted
./go-agent skills list
./go-agent skills install owner/repo
./go-agent skills install owner/repo/sub/path --category devops
./go-agent skills install owner/repo --overwrite --allow-warnings
./go-agent skills curate --dry-run
```

The installer rejects symlinks, absolute paths and `..` traversal, lints for
prompt injection and credential access, and refuses on warnings unless
`--allow-warnings` is passed.

Skill usage is tracked in `state.db` (`skill_meta`). `./go-agent skills curate`
marks agent-created skills stale after 14 unused days and moves them to
`skills/.archive/` after 30 (restore with `./go-agent skills restore <name>`);
curation runs only when you invoke it, and CLI-installed/user-origin skills and
extra skill roots are never touched. With `memory.write_approval` /
`skills.write_approval` enabled, background-review writes are staged under
`memories/pending/` and `skills/.pending/` instead of being applied; review
them with `./go-agent memory pending` / `./go-agent skills pending`, then
`approve <id|all>` or `discard <id|all>`. The interactive agent's own `memory`
and `skill_manage` writes are not staged.

## Subagents

`delegate_task` runs isolated child agents. Pass `worktree_isolation: true` to
give each child its own Git worktree (`.worktrees/agent-<task_id>`, branch
`agent/<task_id>`, file tools confined to it; `terminal` and `run_go` are
re-rooted there); the report includes the branch and diff stat. Pass
`async: true` to get job ids back immediately: `agent_manage` (and `/agents`
in the TUI and REPL) lists, inspects, cancels and steers background jobs, whose
state lives in `state.db`. Background results are not injected into the parent
conversation — retrieve them with `agent_manage status <id>` when you want
them. Synchronous tasks return their report inline.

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
./go-agent cron run <id>          # execute now (never delivers)
./go-agent cron history <id> --limit 10
./go-agent cron pause|resume|remove <id>
```

Schedules are 5-field cron expressions (`*`, ranges, lists, steps), the
descriptors `@yearly`/`@annually`, `@monthly`, `@weekly`, `@daily`/`@midnight`,
`@hourly` and `@every <Go duration>` (e.g. `@every 90s`), optionally prefixed
with `TZ=<IANA>` / `CRON_TZ=<IANA>` to override the job timezone. Schedules
are evaluated in UTC unless the job sets `--timezone` (an IANA name such as
`Asia/Taipei`). `--once` selects a one-shot job; pass the timestamp through
`--schedule`, either an RFC3339 timestamp or `"2006-01-02 15:04:05"`
interpreted in the job timezone (UTC when unset); the time must be in the
future. Jobs run with `deny-dangerous` unless created with
`--allow-dangerous` (ignored when the active profile is itself locked to
`deny-dangerous`); the model can manage them via `cronjob_manage`.

Two zero-token gates keep routine monitoring quiet (pre-check commands time out
after 30s, script bodies after 2m):

- `--pre-check <command>` runs before the model. By default **exit code 0 wakes
  the agent** and the command's stdout is injected into the prompt; any other
  exit records a `skipped` run and the model is never called. Set
  `--pre-check-trigger on_nonzero` to flip the convention. Script/no-agent jobs
  ignore `--pre-check`.
- `--no-agent` runs `--prompt` itself as a shell command (or `--script` runs a
  separate one) with no LLM. The output is delivered as the result, unless it
  is empty or is the `[SILENT]` sentinel — the sentinel must be the whole
  output or its own first/last line (`[SILENT]`, `SILENT`, `[NO_REPLY]`,
  `NO_REPLY`, `NO REPLY`, case-insensitive). A mention in the middle of a
  report is ordinary content and is delivered.

A job that fails with a transient error (connection refused, timeout, 429, …)
is retried after 1m, then 5m, then 15m (at most three retries); intermediate
attempts are recorded as `retrying` and do not notify. Notifications for
consecutive identical terminal errors are deduped, so a persistently broken
job posts its error once instead of every run. The scheduler runs only inside
`gateway start` (or `gateway start --cron-only`); `cron add` and friends only
edit `state.db`. A job left due while the process was down runs once at the
next start (the claim is at-most-once across processes sharing the database).

Agent jobs can also end with `[SILENT]` (same rule) to record a successful run
without posting to chat.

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
      approval_mode: deny-dangerous               # or yolo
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
limited to 30 per minute per hook (a config value of `0` means the default 30,
not unlimited), and oversized bodies are refused (`413`). Each run is recorded
in `webhook_runs`; `[SILENT]` replies are not pushed. Non-loopback listeners
additionally require a bearer token (`bearer_token_env`). Hooks run with
`approval_mode: deny-dangerous` by default; `yolo` is available but lets the
triggered session run dangerous commands unattended. `deliver_to` needs a
running gateway adapter — use `gateway start`, not `webhook serve`, for pushes.

## MCP servers

```yaml
mcp_servers:
  filesystem:
    command: npx
    args: ["-y", "@modelcontextprotocol/server-filesystem", "/home/me/project"]
    include: ["read_*", "list_*"]   # optional globs, matched on the remote or
    exclude: ["*_delete"]           # mcp_<server>_<tool> name; exclude wins
  docs:
    transport: http                 # stdio (inferred from command) or http
    url: https://example.com/mcp
    headers: { Authorization: "Bearer ${DOCS_TOKEN}" }
  remote-oauth:
    transport: http
    url: https://mcp.example.com/mcp
    oauth:                   # OAuth 2.1 + PKCE; empty client_id = dynamic registration
      client_secret_env: MCP_CLIENT_SECRET
      scopes: ["mcp.read"]
```

Transports are `stdio` (default when `command` is set) and `http`
(`streamable-http`/`streamable` are aliases; `sse` is not accepted —
use `http`). Tool names are sanitized to `mcp_<server>_<tool>` (every
non-alphanumeric character becomes `_`). `include`/`exclude` globs are matched
at discovery time against both the remote name and the exposed name, and
`exclude` wins. `env`, `headers`, `url` and `oauth.redirect_url` are the only
config fields that support `${VAR}` expansion (recursive for `env`/`headers`,
resolved from `.env`/process env).

Remote servers that answer `401` are authorized through the MCP OAuth 2.1
flow: the authorization server is discovered, a loopback callback
(`127.0.0.1`, ephemeral port) receives the code, and the URL is printed and
opened in a browser. Tokens, including refresh tokens, are cached in
`<home>/mcp_tokens.json` (0600) and refreshed automatically; delete the file to
force re-authorization. `client_id` / `client_secret_env` select a
pre-registered client instead of dynamic registration.

Servers connect in the background and in parallel, so a slow server never
delays startup or the first token; a server that fails to connect does not
block the agent, its tools are simply absent (the connection error may not
surface in every front end). A dropped session is reconnected in the
background with exponential backoff (6 attempts). By default discovered tools
are exposed lazily through the `mcp_search`, `mcp_describe` and `mcp_call` meta
tools, so their schemas do not bloat every prompt; the model searches for a
tool, reads its schema, then calls it. Set `mcp: { lazy_tools: false }` to put
every discovered tool in the tool list directly instead (a session only sees
servers that finished connecting before its registry was built).

## WhatsApp and Discord gateway

One process serves the enabled chat adapters, the cron scheduler, and the
inbound webhook endpoint when `webhook.enabled` is true:

```sh
./go-agent gateway whatsapp-login                     # pair, then allowlist senders
./go-agent config set gateway.whatsapp.allowed_phones "+886912345678"
./go-agent config set gateway.whatsapp.enabled true
./go-agent config set gateway.whatsapp.allow_self_chat true

# Discord: create a bot, enable Message Content Intent, put DISCORD_BOT_TOKEN
# in .env, then allowlist users
./go-agent config set gateway.discord.enabled true
./go-agent config set gateway.discord.allowed_user_ids "123456789012345678"

./go-agent gateway start             # adapters + cron + webhook
./go-agent gateway start --cron-only # scheduler only
./go-agent gateway status            # adapters, allowlists, cron count (no connect)
./go-agent service install           # run at login, restart after a crash
./go-agent service status
./go-agent service uninstall
```

Allowlists are **deny by default**: an empty list ignores everyone silently.
WhatsApp matches senders by digits-only phone comparison or full JID and only
answers self-chat when `allow_self_chat` is true. Discord requires the author
ID in `allowed_user_ids`; DMs need nothing else, while guild messages need an
`@mention` unless the channel ID is listed in `allowed_channel_ids` (listing a
channel removes the mention requirement — it does not restrict the bot to it).
Dangerous commands prompt in the chat (native buttons on Discord,
`approve <id>` / `always <id>` / `deny <id>` on either). Chat commands include
`/stop`, `/steer`, `/new` (alias `/reset`), `/status`, `/model`, `/effort`,
`/undo`, `/retry`, `/export`, `/compress`, `/skills`, `/memory`, `/yolo` and
`/help` (alias `/?`). Cron jobs with `--deliver-platform` and
`--deliver-target` push results through the running gateway.

If WhatsApp closes the connection with a 405 ("client outdated"), the gateway
fetches the latest web client version, saves it to
`<home>/version-override.json` (so it survives restarts and upgrades) and
reconnects once per start. Manage the version yourself with:

```sh
./go-agent whatsapp version                    # built-in version and override
./go-agent whatsapp version --latest           # ask web.whatsapp.com
./go-agent whatsapp version --set 2.3000.1023  # pin a version
./go-agent whatsapp version --clear            # back to the built-in version
```

`service install` registers the gateway as a per-user login service — a
systemd `--user` unit on Linux, a LaunchAgent on macOS, or a Scheduled Task on
Windows — then starts it. Shutdown is graceful: on SIGINT/SIGTERM the gateway
refuses new messages and waits up to 15s for in-flight turns and their DB
writes; adapter shutdown gets the remaining budget (at least 1s), the webhook
server adds its own 10s shutdown and 5s drain, and runtime close allows 10s
more, so a worst-case stop is additive and can approach 40s; the systemd unit's
`TimeoutStopSec=25` is longer than the turn drain but can still SIGKILL a
worst-case stop (raise it, e.g. to 45s, if every stage must finish). SQLite connections use
`busy_timeout=5000` and `foreign_keys=ON`; WAL is attempted on every open, and
when SQLite cannot switch the journal mode the store falls back to
`journal_mode=DELETE` — commands that build an agent runtime (`-q`, TUI/REPL,
`gateway start`, `webhook serve`, `cron run`, `goal`, `acp`) print a startup
warning, while administrative commands stay silent. Discord uses
`disgoorg/disgo` for live progress edits; WhatsApp has no editable message, so
only the final answer is sent.

Voice messages can be transcribed automatically: set `stt.enabled: true` and
point `stt.base_url` / `stt.model` at an OpenAI-Whisper compatible endpoint
(OpenAI `whisper-1`, or Groq `https://api.groq.com/openai/v1` with
`whisper-large-v3`). WhatsApp voice notes and Discord audio attachments then
reach the agent as `[語音轉錄] …` text; the key comes from `stt.api_key_env`
(`OPENAI_API_KEY` by default). Audio is processed in memory only.
`stt.language` optionally pins the language (e.g. `zh`).

## Read-only dashboard

`go-agent serve` serves a small read-only page for the current home directory:
recent sessions and their messages, cron run history, usage statistics and the
memory files. It issues only reads and never modifies your data, but it does
open `state.db` (creating it and running migrations in a fresh home), and there
is no chat endpoint. Routes are `/`, `/sessions`, `/sessions/view?id=`, `/cron`,
`/usage` and `/memory`; an unknown GET path renders the overview, other methods
get 405, and a session view shows at most the last 200 messages.

```sh
./go-agent serve                       # http://127.0.0.1:8069
./go-agent config set server.listen 127.0.0.1:9100
```

The default `server.listen` is loopback only. Binding another interface (for
example `0.0.0.0:8069`) is refused unless `server.bearer_token_env` names an
environment variable that holds a token; every request must then send
`Authorization: Bearer <token>`. The token itself belongs in `.env`.

## Editor integration (ACP)

`go-agent acp` speaks ACP v1 over stdin/stdout. Example (Zed `settings.json`):

```json
{
  "agent_servers": {
    "go-agent": { "type": "custom", "command": "C:/path/to/go-agent.exe", "args": ["acp"] }
  }
}
```

Use `"args": ["acp", "--profile", "work"]` to scope it to a profile; JetBrains
and T3 Code use the same command/args pair.

## Backup and restore

`go-agent backup` writes a `.tar.gz` containing `config.yaml`, `SOUL.md`,
`version-override.json` (when present), `memories/`, `skills/` and a consistent
snapshot of `state.db` (taken with SQLite's `VACUUM INTO`, so a running gateway
cannot produce a torn copy). It refuses to overwrite an existing file.

```sh
go-agent backup                          # go-agent-backup-<timestamp>.tar.gz
go-agent backup -o /backups/agent.tar.gz
```

The archive is an allow-list, so everything else in the home is left out:
`.env`, `auth/` (subscription OAuth tokens), `whatsapp.db` and its `-wal`/`-shm`
files, `tmp/`, and also `mcp_tokens.json`, `checkpoints/`, `active_profile`,
`profiles/` and `service/`. After extracting the archive into a new home,
re-create `.env`, run `go-agent login <provider>` for subscription auth, and
re-pair WhatsApp; MCP servers re-authorize on first use.

## Subscription logins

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
automatically before expiry (3-minute skew, single-flight per file plus a
cross-process lock). Tokens never enter `state.db`, command output, or Git. For Claude
subscriptions the Messages URL also gains `?beta=true` and the OAuth beta
headers; Codex adds its CLI originator/account headers. The system prompt, tool
definitions and request body are otherwise exactly what API-key mode sends, so
prompt caching is unaffected. A revoked refresh token (`invalid_grant`) is
reported as `auth: subscription credentials need a new login: …` and is not
retried; run `go-agent login <provider>` again.

Provider wire formats: Claude reuses the Anthropic Messages client with the
`oauth-2025-04-20` beta headers; Codex talks the Responses API against
`chatgpt.com/backend-api/codex`; Gemini and Antigravity use Google's Cloud Code
`v1internal:streamGenerateContent` protocol. At login, go-agent provisions a
Cloud Code project (`loadCodeAssist`/`onboardUser`) and stores it with the
credential — Gemini without one falls back to the AI Studio endpoint, while
Antigravity requires one. Antigravity also prepends the identity preamble its
backend mandates and sends `toolConfig: VALIDATED`; that prefix is deterministic
for the session, never mixed into API-key mode. Model names are passed through,
so use the provider's catalog (`auth status` shows the resolved plan; the PLAN
column is populated only for Codex and Gemini/Antigravity).

> The OAuth client IDs and Google client secrets are the public ones the
> official CLIs ship. Depending on provider terms, subscriptions may not be
> licensed for third-party clients; check before relying on this mode.

## Architecture

```text
cmd/agent          entrypoint → internal/cli (cobra, runtime wiring, subcommands)
internal/config    config.yaml + .env, profiles, dotted-path get/set
internal/store     SQLite: sessions, messages + FTS5, cron, usage, webhook runs
internal/llm       streaming clients (OpenAI/Anthropic/Responses/Gemini), retries, fallback
internal/agent     prompt, ReAct loop, compression, subagents, goal, review
internal/acp       ACP v1 stdio server for editor integrations
internal/{memory,skills,redact}   curated memory, skill loader/installer, masking
internal/tools     files, terminal, Docker sandbox, run_go, web, vision, session search
internal/{mcp,cron,gateway,hooks,webhook,embeddings,stt}   integrations
internal/backup    allow-list archive + VACUUM INTO state.db snapshot
internal/service   systemd/launchd/Scheduled Task install for the gateway
internal/server    optional read-only local dashboard (go-agent serve)
internal/tui       TUI, plain REPL, single-query runner, slash commands
```

## Development

```sh
go vet ./...
go test -count=1 -race ./...      # what CI runs on Ubuntu and Windows
go build ./cmd/agent              # quick build
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o go-agent ./cmd/agent
```

Cross-builds for release are plain `CGO_ENABLED=0 GOOS=… GOARCH=… go build
-trimpath -ldflags "-s -w" ./cmd/agent`; CI builds `linux/amd64`,
`linux/arm64`, `windows/amd64` and `darwin/arm64` on every push and pull
request. Releases are cut by tagging `vX.Y.Z`, which runs GoReleaser
(`.goreleaser.yaml`): `CGO_ENABLED=0`, `-trimpath`, `-s -w`, and
`-X go-agent/internal/cli.BuildVersion={{ .Version }}` so `--version` reports
the tag without its leading `v`.

The repository has no CGO and no cgo-only dependencies; keep it that way (the
SQLite driver is `modernc.org/sqlite`, a pure-Go translation).

## License

MIT — see [LICENSE](LICENSE). CI and release builds run on GitHub Actions
(`.github/workflows/`).
