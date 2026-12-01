#Requires -Version 5.1
<#
.SYNOPSIS
  Install go-agent from GitHub Releases on Windows.

.DESCRIPTION
  Resolves the latest release (or the version given with -Version), downloads
  the windows/amd64 zip, verifies it against the release's checksums.txt, and
  installs go-agent.exe into %LOCALAPPDATA%\Programs\go-agent. The directory is
  added to the user PATH (no administrator rights needed) if it is missing.

.PARAMETER Version
  Release to install, with or without the leading "v" (default: latest).

.PARAMETER Dir
  Install directory (default: %LOCALAPPDATA%\Programs\go-agent).

.EXAMPLE
  irm https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.ps1 | iex

.EXAMPLE
  .\install.ps1 -Version v0.1.0 -Dir C:\Tools\go-agent
#>
[CmdletBinding()]
param(
    [string]$Version = "",
    [string]$Dir = ""
)

$ErrorActionPreference = "Stop"
$Repo = "Miku0139oao/go-agent"
$Binary = "go-agent"

if ($env:OS -ne "Windows_NT") {
    throw "install.ps1 targets Windows; use install.sh on Linux or macOS"
}
if ($env:PROCESSOR_ARCHITECTURE -ne "AMD64") {
    throw "only windows/amd64 builds are published (detected $env:PROCESSOR_ARCHITECTURE)"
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
    $release = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -Headers $headers
    if ([string]::IsNullOrWhiteSpace($release.tag_name)) {
        throw "could not determine the latest release"
    }
    return $release.tag_name
}

if ([string]::IsNullOrWhiteSpace($Version)) {
    $Version = Get-LatestTag
}
$tag = $Version.Trim()
if (-not $tag.StartsWith("v")) {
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
    $staged = Join-Path $Dir ".$Binary.$PID.tmp"
    Copy-Item -Path $exe -Destination $staged -Force
    try {
        Move-Item -Path $staged -Destination $target -Force
    }
    catch {
        Remove-Item -Path $staged -Force -ErrorAction SilentlyContinue
        throw "could not replace $target (is go-agent still running?): $($_.Exception.Message)"
    }

    Write-Host "Installed $(& $target --version) to $target"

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
finally {
    Remove-Item -Path $tmp -Recurse -Force -ErrorAction SilentlyContinue
}
