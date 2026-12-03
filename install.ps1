#Requires -Version 5.1
<#
.SYNOPSIS
  Install or update go-agent from GitHub releases.

.DESCRIPTION
  Downloads the latest stable go-agent release for Windows, verifies its
  SHA-256 against the release's checksums.txt, installs go-agent.exe, and
  makes it available on the user PATH.

  One-liner (installs to %LOCALAPPDATA%\Programs\go-agent):

    irm https://github.com/Miku0139oao/go-agent/releases/latest/download/install.ps1 | iex

  When piped through irm | iex, parameters are taken from the environment:

    GO_AGENT_INSTALL_DIR  install directory
                          (default: %LOCALAPPDATA%\Programs\go-agent)
    GO_AGENT_VERSION      release tag to install (default: latest stable,
                          e.g. v0.1.0)
    GO_AGENT_NO_PATH=1    leave the user PATH untouched

  To update a machine-wide copy, run from an elevated shell:

    $env:GO_AGENT_INSTALL_DIR = 'C:\Windows'
    irm https://github.com/Miku0139oao/go-agent/releases/latest/download/install.ps1 | iex

  The install fails with a clear message while a go-agent process is
  running from the target file; stop it (and any scheduled task or service
  that starts it) and run the installer again.
#>
[CmdletBinding()]
param(
    [string]$Version,
    [string]$InstallDir,
    [switch]$NoPath
)

# The body runs in its own scope so irm | iex cannot leak Set-StrictMode or
# preference changes into the caller's shell.
& {
    Set-StrictMode -Version Latest
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'

    if (-not $Version -and $env:GO_AGENT_VERSION) { $Version = $env:GO_AGENT_VERSION }
    if (-not $InstallDir -and $env:GO_AGENT_INSTALL_DIR) { $InstallDir = $env:GO_AGENT_INSTALL_DIR }
    if (-not $NoPath -and $env:GO_AGENT_NO_PATH -and $env:GO_AGENT_NO_PATH -notin @('0', 'false', 'False')) {
        $NoPath = $true
    }

    $repo = 'Miku0139oao/go-agent'

    $arch = [Runtime.InteropServices.RuntimeInformation]::OSArchitecture
    if ($arch -ne [Runtime.InteropServices.Architecture]::X64) {
        throw "go-agent: no Windows/$arch release build yet (windows/amd64 only)"
    }

    if (-not $InstallDir) {
        $InstallDir = Join-Path $env:LOCALAPPDATA 'Programs\go-agent'
    }
    $InstallDir = [IO.Path]::GetFullPath($InstallDir)

    $headers = @{ 'User-Agent' = 'go-agent-installer' }
    if (-not $Version) {
        $latest = Invoke-RestMethod -UseBasicParsing -Headers $headers `
            -Uri "https://api.github.com/repos/$repo/releases/latest"
        $Version = [string]$latest.tag_name
        if (-not $Version) { throw 'go-agent: the latest release has no tag name' }
    }
    $tag = $Version
    if (-not $tag.StartsWith('v')) { $tag = "v$tag" }
    $value = $tag.Substring(1)

    $asset = "go-agent_${value}_windows_amd64.zip"
    $base = "https://github.com/$repo/releases/download/$tag"
    $work = Join-Path ([IO.Path]::GetTempPath()) ("go-agent-install-" + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $work | Out-Null

    try {
        $zipPath = Join-Path $work $asset
        Write-Host "Downloading $asset ($tag) ..."
        Invoke-WebRequest -UseBasicParsing -Headers $headers -Uri "$base/$asset" -OutFile $zipPath
        $checksumsPath = Join-Path $work 'checksums.txt'
        Invoke-WebRequest -UseBasicParsing -Headers $headers -Uri "$base/checksums.txt" -OutFile $checksumsPath

        $expected = $null
        foreach ($line in Get-Content -Path $checksumsPath) {
            $parts = $line -split '\s+', 2
            if ($parts.Length -ge 2 -and $parts[1].TrimStart('*') -eq $asset) {
                $expected = $parts[0].ToLowerInvariant()
            }
        }
        if (-not $expected) { throw "go-agent: $asset is not listed in checksums.txt for $tag" }
        $actual = (Get-FileHash -Path $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actual -ne $expected) {
            throw "go-agent: checksum mismatch for $asset (expected $expected, got $actual)"
        }

        Expand-Archive -Path $zipPath -DestinationPath (Join-Path $work 'extract') -Force
        $exe = Join-Path $work 'extract\go-agent.exe'
        if (-not (Test-Path -Path $exe)) { throw 'go-agent: go-agent.exe is missing from the archive' }

        New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
        $target = Join-Path $InstallDir 'go-agent.exe'
        try {
            Copy-Item -Path $exe -Destination $target -Force
        } catch {
            throw "go-agent: could not replace $target - stop the running go-agent process, scheduled task or service and retry. ($($_.Exception.Message))"
        }
        Write-Host "Installed $target"

        if (-not $NoPath) {
            $dirNorm = $InstallDir.TrimEnd('\')
            $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
            try {
                $raw = ''
                $kind = [Microsoft.Win32.RegistryValueKind]::ExpandString
                if ($null -ne $key.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)) {
                    $raw = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
                    $kind = $key.GetValueKind('Path')
                }
                $entries = @($raw.Split(';') | Where-Object { $_ -ne '' })
                $present = $false
                foreach ($entry in $entries) {
                    if ($entry.TrimEnd('\') -ieq $dirNorm) { $present = $true }
                }
                if (-not $present) {
                    $newPath = (@($entries) + $InstallDir) -join ';'
                    $key.SetValue('Path', $newPath, $kind)
                    Write-Host "Added $InstallDir to the user PATH (open a new shell to pick it up)."
                }
            } finally {
                $key.Close()
            }
            $sessionEntries = @($env:Path.Split(';') | Where-Object { $_ -ne '' })
            $sessionPresent = $false
            foreach ($entry in $sessionEntries) {
                if ($entry.TrimEnd('\') -ieq $dirNorm) { $sessionPresent = $true }
            }
            if (-not $sessionPresent) {
                $env:Path = ($sessionEntries + $InstallDir) -join ';'
            }
        }

        & $target --version
    } finally {
        Remove-Item -Recurse -Force -Path $work -ErrorAction SilentlyContinue
    }
}
