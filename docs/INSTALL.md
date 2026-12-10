# Installing go-agent

go-agent is distributed as GitHub Releases (linux/amd64, linux/arm64,
darwin/arm64, windows/amd64) with a `checksums.txt` next to every archive.
Choose one of the four channels below. All of them require the public
repository `github.com/Miku0139oao/go-agent`.

## 1. One-line installers (recommended)

The installers resolve the latest release (or a pinned version), download the
archive for this platform, verify its SHA-256 against the release's
`checksums.txt`, install the binary, and print the PATH step if needed.

### Linux and macOS

```sh
curl -fsSL https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.sh | sh
```

Options (pass them after `sh -s --` when piping):

```sh
# Pin a release
curl -fsSL https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.sh \
  | sh -s -- --version v0.1.0

# Install somewhere else (default: ~/.local/bin)
curl -fsSL https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.sh \
  | sh -s -- --dir "$HOME/bin"
```

The script ends by running `go-agent --version`. If the install directory is
not already on `PATH`, it prints the `export PATH=...` line to add.

### Windows (PowerShell)

```powershell
irm https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.ps1 | iex
```

Or download `install.ps1` and pass parameters:

```powershell
.\install.ps1 -Version v0.1.0 -Dir C:\Tools\go-agent
```

The default directory is `%LOCALAPPDATA%\Programs\go-agent`; it is appended to
the **user** PATH (idempotently, no administrator rights). Restart the terminal
afterwards so the new PATH is visible, then run `go-agent --version`.

## 2. go install

With Go 1.26.3 or newer:

```sh
go install github.com/Miku0139oao/go-agent/cmd/agent@latest
```

`go install` names the binary after the package directory, so this installs
`agent` into `$(go env GOPATH)/bin`. Rename it if you want the release name:

```sh
mv "$(go env GOPATH)/bin/agent" "$(go env GOPATH)/bin/go-agent"
```

On Windows:

```powershell
Move-Item "$(go env GOPATH)\bin\agent.exe" "$(go env GOPATH)\bin\go-agent.exe"
```

Pin a release with `@v0.1.0` instead of `@latest`. Source builds report their
version as `dev`; `go-agent upgrade` accepts them only with `--force`.

## 3. Scoop (Windows)

```powershell
scoop bucket add go-agent https://github.com/Miku0139oao/scoop-bucket
scoop install go-agent
```

The bucket manifest carries `checkver` and `autoupdate` wired to the release
zip and to `checksums.txt`. Until the first release (`v0.1.0`) is tagged and
the manifest is refreshed it is a `0.0.0` placeholder, so the installer script
or `go install` is the working channel in the meantime. Afterwards:

```powershell
scoop update go-agent
```

## 4. Docker

The image is published as `ghcr.io/miku0139oao/go-agent` for linux/amd64 and
linux/arm64. It is a distroless static image running as the non-root user
`nonroot` (uid 65532); the go-agent home is `/home/nonroot/.go-agent`, the
entrypoint is `/go-agent`, and the default command is
`gateway start --cron-only` (a resident scheduler that needs no adapters).

A package pushed by the Release workflow's `GITHUB_TOKEN` starts out
**private**, even though the repository is public. After the first release,
make it public once: GitHub → your profile → **Packages** → `go-agent` →
**Package settings** → **Change visibility** → **Public**. Until then,
`docker login ghcr.io` with a personal access token that has `read:packages`
makes `docker pull` work.

```sh
docker pull ghcr.io/miku0139oao/go-agent:latest
```

Tags: `latest` and the release (`v0.1.0` and `0.1.0`). `:latest` follows the
newest stable release; prerelease tags and republished older tags do not move
it. The image pre-creates `/home/nonroot/.go-agent` with nonroot ownership, so
a fresh named volume mounted there is writable by the agent.

Configure a persistent home once (interactive `setup`):

```sh
docker run --rm -it -v go-agent-home:/home/nonroot/.go-agent \
  ghcr.io/miku0139oao/go-agent:latest setup
```

Run the default cron-only service:

```sh
docker run -d --name go-agent --restart unless-stopped \
  -v go-agent-home:/home/nonroot/.go-agent \
  ghcr.io/miku0139oao/go-agent:latest
```

Run the full messaging gateway instead (enable adapters and the webhook in the
home's `config.yaml` first, e.g. with one-shot
`docker run --rm -v go-agent-home:/home/nonroot/.go-agent ... config set gateway.discord.enabled true`):

```sh
docker run -d --name go-agent --restart unless-stopped \
  -v go-agent-home:/home/nonroot/.go-agent \
  -e DISCORD_BOT_TOKEN=... \
  ghcr.io/miku0139oao/go-agent:latest gateway start
```

Pair WhatsApp from the terminal (the data lives in the volume):

```sh
docker run --rm -it -v go-agent-home:/home/nonroot/.go-agent \
  ghcr.io/miku0139oao/go-agent:latest gateway whatsapp-login
```

The dashboard (`serve`) binds loopback by default. Publishing it from a
container requires a non-loopback listen address, which the binary refuses
unless `server.bearer_token_env` names an environment variable holding a
token; pass `--listen 0.0.0.0:8069`, set that variable, and publish port 8069.

## Profiles and per-chat routing

One gateway process can serve several profile homes: the base home
(`~/.go-agent`, or `GO_AGENT_HOME`) plus any `profiles/<name>` created with
`go-agent profile create`. Which chat runs on which profile is decided by
`gateway.profile_routes` in the **base home's** `config.yaml`. A routed chat's
sessions, messages, memory, skills, SOUL prompt, tools, MCP servers, workspace
and usage records live entirely in that profile's home; the base home keeps
the adapters, outbox, inbound cursors, cron scheduler and webhook.

```yaml
# ~/.go-agent/config.yaml (the BASE home)
gateway:
  multiplex_profiles: true            # default; false ignores every route
  profile_routing:
    on_unmatched: deny                # deny (default) or primary
    allow_local_unsandboxed_profiles: false   # see "Sandbox requirement"
  profile_routes:
    - name: whatsapp-guest
      platform: whatsapp
      profile: guest
      chat_id: "19048263893154@lid"   # LID-addressed chat
    - name: whatsapp-owner
      platform: whatsapp
      profile: default                # "default" means the base home
      user_id: "886912345678@s.whatsapp.net"
    - name: discord-guest
      platform: discord
      profile: guest
      chat_id: "858610110002888724"
  scale_to_zero:
    idle_timeout_minutes: 15          # absent = 15; explicit 0 = never unload
    max_resident_profiles: 4          # 1..16
```

Matching rules:

- Each route has exactly one discriminator: `chat_id` **or** `user_id`.
- WhatsApp `chat_id`: bare digits or `123@s.whatsapp.net` match the phone (PN)
  identity only — LID digits never count as a phone number. `123@lid` matches
  the LID identity. Groups (`...@g.us`), `status@broadcast` and newsletters
  match exactly. A chat known only by LID must be routed with an `@lid` route.
- WhatsApp `user_id` matches the sender the same way; a sender route outranks
  a chat route (specificity), and it applies in every chat that sender writes
  in, including groups.
- Discord IDs match the exact channel/user snowflake. Thread messages carry
  the **thread's own** channel ID; a route naming the parent channel will not
  match them (v1 has no parent fallback).
- `enabled: false` keeps a route in the file but skips it.
- Routes select a runtime, not authorization: the adapter allowlists still
  run first, and an unauthorized message never loads a profile.
- The table is static for the process; restart the gateway after editing it.
- `on_unmatched: deny` drops chats that match no route (no reply, no session).
  `primary` sends them to the base home instead (Hermes-style; operator's
  choice).
- A route whose profile cannot be served (missing home, home lock, sandbox
  violation, load failure, capacity) **fails closed**: no session, no
  fallback to the base home, one short "temporarily unavailable" notice per
  chat per 30 minutes, and the cause in the gateway log.

Sandbox requirement:

- A routed profile shares the gateway process, so the local exec backend
  would let its terminal and process tools read the base home's credentials
  and databases. Profiles therefore require `sandbox.backend: docker` or
  `ssh` in their own config. Setting
  `profile_routing.allow_local_unsandboxed_profiles: true` disables that gate
  and is only appropriate on a host where the profile's participants are
  trusted with the gateway user's whole session.

Lifecycle and operations:

- Profiles load lazily on the first routed message (config, store, MCP; MCP
  is bounded at 10 s so the first reply already sees the profile's tools).
  Up to `max_resident_profiles` stay loaded; a newly needed profile evicts
  the least-recently-used idle one, and if every resident profile is busy the
  message fails closed with a capacity error.
- Idle profiles unload after `idle_timeout_minutes` (default 15; explicit 0
  never unloads). Running background work (`/bg`, reviews) defers an unload.
  The next message after an unload is a cold start and takes noticeably
  longer; the profile's MCP connections and caches are rebuilt.
- One process per profile home: every non-base home is locked with
  `<profileHome>/.gateway-runtime.lock` (released by the OS even after a
  crash). While the gateway serves a profile home, running
  `go-agent --profile <name> ...` (TUI, chat, webhook) on the same home
  fails with a lock error — that is intentional. The base home is never
  locked; CLI and gateway keep sharing it.
- Profile cron and the profile webhook are **not executed** in this version.
  Cron jobs found in a profile's database are reported as a warning at load;
  keep scheduled work on the base home. A profile's `retention` policy does
  run one bounded sweep when the profile loads.
- In a chat, `/status` shows `Profile: <name>`. The gateway also maintains
  `<base>/gateway-state.json` (0600, refreshed on every profile lifecycle
  event and every minute); `go-agent gateway status` prints it and marks it
  stale when the recorded process is gone or the file stopped refreshing.
- Graceful shutdown has a single 45-second budget (router drain, scheduler,
  webhook, profile runtimes, store close). `go-agent service install` writes
  `TimeoutStopSec=60` for systemd; on launchd allow the equivalent before the
  job is killed, and on Windows give the Scheduled Task's "stop the task
  if it runs longer than" setting at least 60 seconds.
- Delete or rename a profile home only after disabling its route and
  restarting the gateway; removing it while routed makes that route fail
  closed until the route is fixed.

Migrating from `active_profile` / Hermes:

- Earlier builds started the gateway in whatever home `go-agent profile use`
  (or `GO_AGENT_PROFILE`) selected. The gateway now always runs from the base
  home: `--profile`, `GO_AGENT_PROFILE` and `active_profile` no longer select
  its home (`gateway start` and `service install` refuse them), and
  `profile use guest` can no longer crash-loop a gateway with no adapters.
  Profile selection for the CLI/TUI is unchanged.
- To reproduce the Hermes routing on this host, list its routes in the base
  config (values from the old Hermes `profile_routes`): LID chat IDs keep the
  `@lid` suffix, disabled Discord routes keep `enabled: false`.
- After switching, check `go-agent gateway status` (routes and resident
  profiles) and send `/status` in a routed chat.

## Upgrading

- Script and manual installs: `go-agent upgrade` (alias: `go-agent update`)
  replaces the binary with the latest release after verifying `checksums.txt`;
  `go-agent upgrade --check` only reports. Re-running the one-line installer
  with `--version` is always safe as well. On Windows the running executable
  is renamed aside and swapped in place (a watchdog restores it if the process
  dies mid-swap), so updating works even while go-agent is running — the irm
  installer refuses to replace a running executable instead.
- Source builds (`BuildVersion == "dev"`) are refused without `--force`.
- Scoop: `scoop update go-agent`. Docker: pull the new tag and recreate the
  container.

## Uninstalling

Delete the binary from wherever it was installed, then optionally delete the
home directory (`~/.go-agent`, or `%USERPROFILE%\.go-agent` on Windows; inside
Docker it is the mounted volume). Scoop: `scoop uninstall go-agent`.

## Publishing the first release (maintainer)

The repository intentionally has no tags yet. After the code is final and CI on
`master` is green, run:

```sh
git checkout master
git pull --ff-only
go test ./...
git tag -a v0.1.0 -m "go-agent v0.1.0"
git push origin v0.1.0
```

The Release workflow then:

1. validates the tag, checks out the tag, and runs `go test ./...`;
2. runs GoReleaser, which publishes the archives
   (`go-agent_<version>_<os>_<arch>.tar.gz`, and `.zip` on Windows) plus
   `checksums.txt`;
3. builds and pushes `ghcr.io/miku0139oao/go-agent:v0.1.0`,
   `ghcr.io/miku0139oao/go-agent:0.1.0`, and `:latest` for linux/amd64 and
   linux/arm64.

Verify:

```sh
gh release view v0.1.0
docker pull ghcr.io/miku0139oao/go-agent:v0.1.0   # if unauthorized: see the package-visibility note above
curl -fsSL https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.sh \
  | sh -s -- --version v0.1.0
```

Then refresh the Scoop manifest in `Miku0139oao/scoop-bucket` (from a clone of
that repository, on Windows with Scoop installed):

```powershell
scoop checkver go-agent -u
git commit -am "Update go-agent to 0.1.0"
git push
```

`checkver` reads the GitHub release and `autoupdate` takes the new hash from
the release's `checksums.txt`, so `scoop install go-agent` works from then on.

## Verifying a manual download

Every release publishes `checksums.txt`. To check an archive by hand:

```sh
sha256sum -c checksums.txt --ignore-missing
```

`go-agent upgrade` and both installers perform the same check automatically
and refuse a mismatched archive.
