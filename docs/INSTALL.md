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

## Upgrading

- Script and manual installs: `go-agent upgrade` replaces the binary with the
  latest release after verifying `checksums.txt`; `go-agent upgrade --check`
  only reports. Re-running the one-line installer with `--version` is always
  safe as well.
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
