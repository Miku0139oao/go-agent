#Requires -Version 5.1
<#
.SYNOPSIS
  Install go-agent from GitHub Releases on Windows.

.DESCRIPTION
  Resolves the latest release (or the version given with -Version), downloads
  the windows/amd64 zip, verifies it against the release's checksums.txt, and
  installs go-agent.exe into %LOCALAPPDATA%\Programs\go-agent. The directory is
  added to the user PATH (no administrator rights needed) if it is missing.

  One-liner (latest stable release):

    irm https://github.com/Miku0139oao/go-agent/releases/latest/download/install.ps1 | iex

  Through irm | iex, parameters come from the environment:

    GO_AGENT_VERSION       release to install, with or without the leading "v"
                           (default: the latest release)
    GO_AGENT_INSTALL_DIR   install directory
                           (default: %LOCALAPPDATA%\Programs\go-agent)
    GO_AGENT_NO_PATH=1     leave the user PATH untouched

  Updating a running go-agent fails cleanly; stop the process (and any
  scheduled task or service that starts it) and run the installer again.

.PARAMETER Version
  Release to install, with or without the leading "v" (default: latest).

.PARAMETER Dir
  Install directory (default: %LOCALAPPDATA%\Programs\go-agent). Accepts the
  alias -InstallDir and $env:GO_AGENT_INSTALL_DIR.

.PARAMETER NoPath
  Do not add the install directory to the user PATH.

.EXAMPLE
  irm https://github.com/Miku0139oao/go-agent/releases/latest/download/install.ps1 | iex

.EXAMPLE
  .\install.ps1 -Version v0.1.0 -Dir C:\Tools\go-agent

.EXAMPLE
  # Elevated shell: update a machine-wide copy on PATH.
  $env:GO_AGENT_INSTALL_DIR = 'C:\Windows'
  irm https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.ps1 | iex
#>
[CmdletBinding()]
param(
    [string]$Version = "",
    [Alias("InstallDir")]
    [string]$Dir = "",
    [switch]$NoPath
)

# The body runs in its own scope so that irm | iex cannot leak preference
# changes such as $ErrorActionPreference into the caller's shell.
& {
    $ErrorActionPreference = "Stop"
    $Repo = "Miku0139oao/go-agent"
    $Binary = "go-agent"

    if ([string]::IsNullOrWhiteSpace($Version) -and $env:GO_AGENT_VERSION) {
        $Version = $env:GO_AGENT_VERSION
    }
    if ([string]::IsNullOrWhiteSpace($Dir) -and $env:GO_AGENT_INSTALL_DIR) {
        $Dir = $env:GO_AGENT_INSTALL_DIR
    }
    if (-not $NoPath -and $env:GO_AGENT_NO_PATH -and $env:GO_AGENT_NO_PATH -notin @("0", "false", "False")) {
        $NoPath = $true
    }

    if ($env:OS -ne "Windows_NT") {
        throw "install.ps1 targets Windows; use install.sh on Linux or macOS"
    }
    $machineArch = if ([string]::IsNullOrWhiteSpace($env:PROCESSOR_ARCHITEW6432)) { $env:PROCESSOR_ARCHITECTURE } else { $env:PROCESSOR_ARCHITEW6432 }
    if ($machineArch -notin @("AMD64", "ARM64")) {
        throw "only windows/amd64 builds are published (detected $machineArch)"
    }

    if ($PSVersionTable.PSVersion.Major -lt 6) {
        # GitHub requires TLS 1.2; Windows PowerShell 5.1 may not enable it.
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    }

    function Get-LatestTag {
        $headers = @{
            "User-Agent" = "go-agent-installer"
            "Accept"     = "application/vnd.github+json"
        }
        try {
            $release = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -Headers $headers
            if (-not [string]::IsNullOrWhiteSpace($release.tag_name)) {
                return $release.tag_name
            }
        }
        catch {
            # Rate limit or API outage: fall through to the API-free redirect.
        }
        try {
            $req = [System.Net.HttpWebRequest]::Create("https://github.com/$Repo/releases/latest")
            $req.AllowAutoRedirect = $false
            $req.UserAgent = "go-agent-installer"
            $req.Method = "HEAD"
            try {
                $resp = $req.GetResponse()
            }
            catch [System.Net.WebException] {
                $resp = $_.Exception.Response
            }
            if ($null -ne $resp -and $resp.Headers["Location"]) {
                if ($resp.Headers["Location"] -match '/tag/(.+)$') {
                    return $Matches[1]
                }
            }
        }
        catch {
        }
        throw "could not determine the latest release"
    }

    if ([string]::IsNullOrWhiteSpace($Version)) {
        $Version = Get-LatestTag
    }
    $tag = $Version.Trim()
    if ($tag.StartsWith("v", [StringComparison]::OrdinalIgnoreCase)) {
        $tag = "v" + $tag.Substring(1)
    }
    else {
        $tag = "v$tag"
    }
    $ver = $tag.Substring(1)

    $asset = "${Binary}_${ver}_windows_amd64.zip"
    $baseUrl = "https://github.com/$Repo/releases/download/$tag"

    $tmp = Join-Path $env:TEMP ("go-agent-install-" + [guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Force -Path $tmp | Out-Null
    try {
        Write-Host "Downloading $asset ..."
        $zip = Join-Path $tmp $asset
        $checksums = Join-Path $tmp "checksums.txt"
        Invoke-WebRequest -UseBasicParsing -Uri "$baseUrl/$asset" -OutFile $zip
        Invoke-WebRequest -UseBasicParsing -Uri "$baseUrl/checksums.txt" -OutFile $checksums

        $entry = Get-Content -Path $checksums |
            Where-Object { ($_ -split '\s+')[-1] -eq $asset } |
            Select-Object -First 1
        if (-not $entry) {
            throw "checksums.txt has no entry for $asset"
        }
        $expected = ($entry -split '\s+')[0].ToLowerInvariant()
        $actual = (Get-FileHash -Path $zip -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actual -ne $expected) {
            throw "checksum mismatch for $asset (expected $expected, got $actual)"
        }

        Expand-Archive -Path $zip -DestinationPath $tmp -Force
        $exe = Join-Path $tmp "$Binary.exe"
        if (-not (Test-Path $exe)) {
            throw "archive does not contain $Binary.exe"
        }

        if ([string]::IsNullOrWhiteSpace($Dir)) {
            $Dir = Join-Path $env:LOCALAPPDATA "Programs\go-agent"
        }
        New-Item -ItemType Directory -Force -Path $Dir | Out-Null

        $target = Join-Path $Dir "$Binary.exe"
        # Stage inside a fresh private directory. A predictable name like
        # ".$Binary.$PID.tmp.exe" could already exist as a hard or symbolic link to
        # the installed binary, and Copy-Item -Force would write through it,
        # destroying the working install before the probe below could protect it.
        $stageDir = Join-Path $Dir (".$Binary-install." + [guid]::NewGuid().ToString("N"))
        try {
            New-Item -ItemType Directory -Path $stageDir | Out-Null
            $staged = Join-Path $stageDir "$Binary.exe"
            Copy-Item -Path $exe -Destination $staged
            # Prove the downloaded binary runs before replacing anything, so a
            # broken or wrong-architecture build never takes out a working install.
            try {
                $null = & $staged --version
                if ($LASTEXITCODE -ne 0) {
                    throw "downloaded $Binary.exe cannot run on this machine (exit code $LASTEXITCODE); $target was left unchanged"
                }
            }
            catch {
                Remove-Item -Path $stageDir -Recurse -Force -ErrorAction SilentlyContinue
                throw
            }
            try {
                Move-Item -Path $staged -Destination $target -Force
            }
            catch {
                Remove-Item -Path $stageDir -Recurse -Force -ErrorAction SilentlyContinue
                throw "could not replace $target (is go-agent still running?): $($_.Exception.Message)"
            }
        }
        finally {
            # Interruptions (Ctrl+C, Stop-Process, a crash) never reach the catch
            # blocks above; the finally still reclaims the staged copy.
            Remove-Item -Path $stageDir -Recurse -Force -ErrorAction SilentlyContinue
        }

        $installedVersion = & $target --version
        if ($LASTEXITCODE -ne 0) {
            throw "installed binary at $target cannot run (exit code $LASTEXITCODE)"
        }
        Write-Host "Installed $installedVersion to $target"

        if (-not $NoPath) {
            $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
            if ($null -eq $userPath) { $userPath = "" }
            $normalized = @($userPath -split ";" | Where-Object { $_ -and $_.Trim() } | ForEach-Object { $_.Trim().TrimEnd('\') })
            if ($normalized -notcontains $Dir.TrimEnd('\')) {
                $newPath = (@($userPath -split ";" | Where-Object { $_ -and $_.Trim() }) + $Dir) -join ";"
                [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
                Write-Host ""
                Write-Host "Added $Dir to the user PATH. Restart your terminal (or sign out and back in) to use it."
            }
        }
    }
    finally {
        Remove-Item -Path $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}
