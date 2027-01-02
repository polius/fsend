<#
.SYNOPSIS
  fsend installer for Windows (PowerShell).

.DESCRIPTION
  Downloads the latest fsend release, verifies its SHA-256 checksum (and the
  release's Sigstore signature when cosign is installed), and installs
  fsend.exe into a directory on your PATH. PowerShell 5.1+ (in-box
  on Windows 10/11) is the only requirement - no Git Bash needed, and no
  admin rights: everything is per-user.

  Quick install:
    irm https://getfsend.alzina.dev/windows | iex

  With options, set env vars before piping:
    $env:FSEND_VERSION='1.2.3'; irm https://getfsend.alzina.dev/windows | iex

  Or download and run with parameters:
    .\install.ps1 -Prefix C:\tools\bin -Version 1.2.3 -NoModifyPath

.PARAMETER Prefix
  Install directory (default: %LOCALAPPDATA%\Programs\fsend). Env: FSEND_PREFIX.

.PARAMETER Version
  Version to install, e.g. 1.2.3 or v1.2.3 (default: latest). Env: FSEND_VERSION.

.PARAMETER Code
  A share code to receive right after installing. The one-liner can't pass
  parameters, so run the script as a block that can:
    iex "& {$(irm https://getfsend.alzina.dev/windows)} -Code 7K3M-9Q2X-4V8B-R5TY"
  (the line `fsend` prints for a receiver without it). The longer spelling
    & ([scriptblock]::Create((irm https://getfsend.alzina.dev/windows))) -Code 7K3M-9Q2X-4V8B-R5TY
  is the same call.

.PARAMETER NoModifyPath
  Don't add the install dir to your user PATH. Env: FSEND_NO_MODIFY_PATH=1.

.LINK
  https://github.com/polius/fsend/blob/main/scripts/install.ps1
#>

# The whole installer runs inside one script block. The one-liner pipes
# this file to Invoke-Expression, which runs it in the caller's own scope:
# without the block, strict mode, $ErrorActionPreference = 'Stop', the
# silenced progress bar and every helper below (Info, Ok, Fetch...) would
# stay behind in the user's session. @args (at the end) carries -Prefix
# and the rest through when the file is run with -File. The body is not
# indented, to keep its history readable.
& {
[CmdletBinding()]
param(
    [string]$Prefix  = $env:FSEND_PREFIX,
    [string]$Version = $env:FSEND_VERSION,
    [switch]$NoModifyPath = ($env:FSEND_NO_MODIFY_PATH -eq '1'),
    [switch]$Help,
    # A share code to receive with the fresh binary right after installing.
    [string]$Code
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$Repo   = 'polius/fsend'
$Binary = 'fsend.exe'

# Test seam: point the installer at a local HTTP server to exercise the
# full download -> verify -> install path without a real release.
$ReleaseBase = if ($env:FSEND_RELEASE_BASE_URL) {
    $env:FSEND_RELEASE_BASE_URL
} else {
    "https://github.com/$Repo/releases"
}

# Keyless-cosign identity of the release workflow that signs checksums.txt
# (signs: in .goreleaser.yml).
$CosignIdentity = '^https://github\.com/polius/fsend/\.github/workflows/release\.yml@refs/tags/v'
$CosignIssuer = 'https://token.actions.githubusercontent.com'

# PowerShell 5.1 renders Invoke-WebRequest progress byte-by-byte, which
# makes downloads orders of magnitude slower - silence it. curl.exe (the
# in-box fast path, see Download) draws its own progress bar.
$ProgressPreference = 'SilentlyContinue'
# Windows PowerShell 5.1 defaults to TLS 1.0/1.1; GitHub requires 1.2+.
# OR-ing preserves TLS 1.3 on hosts that already enable it.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

# Unicode markers on PowerShell 7+; ASCII-only on 5.1, which mangles
# Unicode on both delivery paths (`irm` decodes the charset-less release
# asset as ISO-8859-1; a BOM-less .ps1 file parses as ANSI).
$mark = if ($PSVersionTable.PSEdition -eq 'Core') {
    @{ ok = '✓'; warn = '!'; err = '✗' }
} else {
    @{ ok = 'OK'; warn = '!'; err = 'x' }
}

# The lines follow the fsend binary's grid: a status marker in column 0,
# the text from column 2. A step is narration, so it has no marker - an
# empty gutter, as the binary prints its own neutral lines - and reads as
# one block with what `fsend --update` prints ahead of it.
function Info($m) { Write-Host "  $m" }
function Ok($m)   { Write-Host "$($mark.ok) $m" -ForegroundColor Green }
function Warn($m) { Write-Host "$($mark.warn) $m" -ForegroundColor Yellow }
# -Verbose is a PowerShell common parameter (available via CmdletBinding):
# it flips $VerbosePreference, which is exactly the opt-in we want.
function VInfo($m) { if ($VerbosePreference -eq 'Continue') { Info $m } }

# throw, not exit: the install one-liner runs via `irm ... | iex` in the
# user's own PowerShell process, so `exit` would close their terminal. throw halts,
# shows the message in red, leaves an interactive window open, and still
# yields a non-zero exit code under `powershell -File install.ps1`.
function Err($m) { Write-Host "$($mark.err) $m" -ForegroundColor Red; throw $m }

function Show-Usage {
    Write-Host @'
fsend installer (Windows / PowerShell)

Usage:
  irm https://getfsend.alzina.dev/windows | iex
  .\install.ps1 [-Prefix DIR] [-Version VERSION] [-NoModifyPath] [-Help]

Parameters (or matching env var):
  -Prefix DIR        Install location    (default: %LOCALAPPDATA%\Programs\fsend; env FSEND_PREFIX)
  -Version VERSION   Version to install  (default: latest; env FSEND_VERSION)
  -NoModifyPath      Don't add the install dir to your user PATH (env FSEND_NO_MODIFY_PATH=1)
  -Code CODE         Receive this share code right after installing:
                       iex "& {$(irm https://getfsend.alzina.dev/windows)} -Code CODE"
  -Verbose           Show the individual install steps
  -Help              Show this help and exit

Per-user install: no admin rights needed.
More: https://github.com/polius/fsend#readme
'@
}

if ($Help) { Show-Usage; return }

# Broadcast WM_SETTINGCHANGE so Explorer hands a raw registry PATH write to
# the processes it launches (SetEnvironmentVariable does this; raw writes don't).
function Broadcast-EnvChange {
    if (-not ('Win32.EnvBroadcast' -as [type])) {
        Add-Type -Namespace Win32 -Name EnvBroadcast -MemberDefinition @'
[DllImport("user32.dll", SetLastError = true, CharSet = CharSet.Auto)]
public static extern IntPtr SendMessageTimeout(IntPtr hWnd, uint Msg, UIntPtr wParam, string lParam, uint fuFlags, uint uTimeout, out UIntPtr lpdwResult);
'@
    }
    $res = [UIntPtr]::Zero
    [Win32.EnvBroadcast]::SendMessageTimeout([IntPtr]0xffff, 0x1A, [UIntPtr]::Zero, 'Environment', 2, 5000, [ref]$res) | Out-Null
}

# Windows releases cover amd64/arm64/386 only. PROCESSOR_ARCHITECTURE reports
# the *process* arch, so a 32-bit PowerShell on 64-bit Windows would read x86 -
# PROCESSOR_ARCHITEW6432 carries the true machine arch in that case.
function Get-Arch {
    $a = $env:PROCESSOR_ARCHITECTURE
    if ($env:PROCESSOR_ARCHITEW6432) { $a = $env:PROCESSOR_ARCHITEW6432 }
    switch ($a) {
        'AMD64' { 'amd64' }
        'ARM64' { 'arm64' }
        'x86'   { '386' }
        default { Err "unsupported architecture: $a" }
    }
}

# Verify-Signature checks the release's keyless Sigstore signature on
# checksums.txt when cosign is installed. A bad signature, or a missing
# bundle when cosign is present, aborts — never downgrade to checksum-only.
# Returns $true only if a signature was checked.
function Verify-Signature($sums, $tag, $dir) {
    $cosign = Get-Command cosign -ErrorAction SilentlyContinue
    if (-not $cosign) {
        # `fsend --update` already printed this notice before invoking us.
        if ($env:FSEND_UPDATE -ne '1') {
            Info 'cosign not installed; release signature not verified - continuing with checksum verification'
        }
        return $false
    }
    $bundle = Join-Path $dir 'checksums.txt.sigstore.json'
    if (-not (Fetch "$ReleaseBase/download/$tag/checksums.txt.sigstore.json" $bundle)) {
        Err "release $tag has no signature bundle - refusing to install (cosign is installed)"
    }
    # PS 5.1 turns a native command's redirected stderr into a terminating
    # error under EAP=Stop; judge by the exit code instead.
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    & $cosign.Source verify-blob --bundle $bundle `
        --certificate-identity-regexp $CosignIdentity `
        --certificate-oidc-issuer $CosignIssuer $sums *> $null
    $code = $LASTEXITCODE
    $ErrorActionPreference = $prevEAP
    if ($code -ne 0) { Err 'signature verification failed for checksums.txt - refusing to install' }
    return $true
}

function Download($url, $out) {
    if (-not (Fetch $url $out)) { Err "download failed: $url" }
}

# Fetch downloads $url to $out and returns whether it succeeded.
function Fetch($url, $out) {
    # curl.exe ships in-box since Windows 10 1803; Invoke-WebRequest is the
    # fallback for stripped-down hosts. Quiet: downloads are small and the
    # outro narrates the result - a progress meter is noise.
    $curl = Get-Command curl.exe -ErrorAction SilentlyContinue
    if ($curl) {
        # HTTPS-only pin, except through the test seam (FSEND_RELEASE_BASE_URL):
        # a caller that redirects the release source owns its transport —
        # same rule as install.sh.
        $curlArgs = @('-fsSL', '--tlsv1.2')
        if (-not $env:FSEND_RELEASE_BASE_URL) { $curlArgs += @('--proto', '=https') }
        $curlArgs += @('-o', $out, $url)
        & $curl.Source @curlArgs
        return ($LASTEXITCODE -eq 0)
    }
    try {
        Invoke-WebRequest -Uri $url -OutFile $out -UseBasicParsing
        return $true
    } catch {
        return $false
    }
}

$arch = Get-Arch

$tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("fsend-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force -Path $tmp | Out-Null

try {
    # Upgrade awareness: say what's already installed before touching it.
    # Same PS 5.1 pitfall as the other native calls below: redirected native
    # stderr under EAP=Stop aborts a good run, so relax EAP around them.
    # try/catch on top keeps a broken binary from aborting the installer.
    # Under FSEND_UPDATE (set by `fsend --update`) the caller has already
    # printed the missing-cosign notice and named both versions, so the
    # preamble would only repeat it.
    $existing = Get-Command fsend -ErrorAction SilentlyContinue
    if ($existing -and $env:FSEND_UPDATE -ne '1') {
        $prevEAP = $ErrorActionPreference
        $ErrorActionPreference = 'Continue'
        $cur = $null
        try { $cur = (& $existing.Source --version 2>$null | Select-Object -First 1) } catch { $cur = $null }
        $ErrorActionPreference = $prevEAP
        if ($cur) { Write-Host "currently installed: $cur ($($existing.Source))" }
    }

    $checksums = Join-Path $tmp 'checksums.txt'

    if (-not $Version -or $Version -eq 'latest') {
        # Resolve "latest" through the release-asset redirect, not the GitHub
        # API (unauthenticated API is capped at 60/hr per IP). checksums.txt is
        # needed anyway, and the version is recovered from the archive names in
        # it - tags are always v-prefixed.
        VInfo 'resolving the latest release...'
        Download "$ReleaseBase/latest/download/checksums.txt" $checksums
        $line = Get-Content $checksums | Where-Object { $_ -match 'fsend_([^_]+)_' } | Select-Object -First 1
        if ($line -match 'fsend_([^_]+)_') { $vnum = $Matches[1] } else { Err 'could not resolve the latest version' }
        $Version = "v$vnum"
    } else {
        # Accept "1.2.3" and "v1.2.3" alike: tags are v-prefixed, archive names are not.
        $vnum = $Version -replace '^v', ''
        $Version = "v$vnum"
        VInfo 'downloading checksums'
        Download "$ReleaseBase/download/$Version/checksums.txt" $checksums
    }

    # %LOCALAPPDATA%\Programs (per-user, no admin) - deliberately NOT under
    # %LOCALAPPDATA%\fsend, which is the config dir: `fsend --uninstall`
    # RemoveAll's the config dir, and Windows can't delete a running .exe
    # nested inside it ("Access is denied"). Keep the two trees separate.
    if (-not $Prefix) {
        if (-not $env:LOCALAPPDATA) { Err '%LOCALAPPDATA% is not set - pass -Prefix explicitly' }
        $Prefix = Join-Path $env:LOCALAPPDATA 'Programs\fsend'
    }
    Info "installing fsend $Version (windows-$arch)"

    $archive = "fsend_${vnum}_windows_${arch}.zip"
    VInfo "downloading $archive"
    Download "$ReleaseBase/download/$Version/$archive" (Join-Path $tmp $archive)

    # The checksum catches corruption and truncation; the signature (when
    # cosign is installed) ties checksums.txt to the release workflow.
    VInfo 'verifying checksum'
    $signed = Verify-Signature $checksums $Version $tmp
    $row = Get-Content $checksums | Where-Object { $_ -match ("\s" + [regex]::Escape($archive) + "$") } | Select-Object -First 1
    if (-not $row) { Err "no checksum found for $archive" }
    $expected = (($row -split '\s+') | Where-Object { $_ })[0].ToLower()
    $actual   = (Get-FileHash -Algorithm SHA256 -Path (Join-Path $tmp $archive)).Hash.ToLower()
    if ($actual -ne $expected) { Err "checksum mismatch: expected $expected, got $actual" }
    if ($signed) { Ok 'checksum and signature verified' } else { Ok 'checksum verified' }

    VInfo 'extracting'
    Expand-Archive -LiteralPath (Join-Path $tmp $archive) -DestinationPath $tmp -Force
    $src = Join-Path $tmp $Binary
    if (-not (Test-Path $src)) { Err "binary $Binary not found in archive" }

    New-Item -ItemType Directory -Force -Path $Prefix | Out-Null
    $dst = Join-Path $Prefix $Binary
    $oldDst = Join-Path $Prefix ($Binary + '.old')
    try {
        if (Test-Path -LiteralPath $dst) {
            # A running .exe can't be overwritten but can be renamed; moving it
            # aside keeps the no-binary window to two adjacent moves. `fsend
            # --update` restores from .old if this script dies in between.
            Move-Item -Force -Path $dst -Destination $oldDst
        }
        Move-Item -Force -Path $src -Destination $dst
    } catch {
        if (-not (Test-Path -LiteralPath $dst) -and (Test-Path -LiteralPath $oldDst)) {
            Move-Item -Force -Path $oldDst -Destination $dst
        }
        Err "could not install into $Prefix : $($_.Exception.Message)"
    }

    # Persist Prefix on the user's PATH (no admin needed). The registry round-trip
    # preserves REG_EXPAND_SZ (SetEnvironmentVariable flattens it) + broadcasts.
    if (-not $NoModifyPath) {
        $envKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
        try {
            $kind = [Microsoft.Win32.RegistryValueKind]::ExpandString
            $userPath = ''
            if ($null -ne $envKey.GetValue('Path', $null)) {
                $kind = $envKey.GetValueKind('Path')
                $userPath = [string]$envKey.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            }
            # TrimEnd: `...\fsend` and `...\fsend\` are the same dir to Windows.
            $entries = ($userPath -split ';') | Where-Object { $_ } | ForEach-Object { $_.TrimEnd('\') }
            if ($entries -notcontains $Prefix.TrimEnd('\')) {
                $envKey.SetValue('Path', ($userPath.TrimEnd(';') + ';' + $Prefix).TrimStart(';'), $kind)
                Broadcast-EnvChange
                $env:PATH = $env:PATH + ';' + $Prefix
                # Run as a file, the installer is a child process: only new
                # terminals see the change. Through the one-liner it shares
                # the user's process, whose PATH was just patched above.
                if ($PSCommandPath) { Ok 'PATH updated - open a new terminal to use fsend' }
                else { Ok 'PATH updated - fsend works in this window and new ones' }
            }
        } finally {
            $envKey.Close()
        }
    }

    # GitHub Actions: expose the install dir to later steps of the workflow.
    if ($env:GITHUB_ACTIONS -eq 'true' -and $env:GITHUB_PATH) {
        Add-Content -Path $env:GITHUB_PATH -Value $Prefix
        Ok "added $Prefix to `$GITHUB_PATH"
    }

    # Best-effort smoke check that the fresh binary runs. Quiet on success -
    # the outro below is the install confirmation. EAP=Continue covers the
    # PS 5.1 native-stderr abort; try/catch covers a binary that cannot
    # execute at all - neither may abort the tail of the install (backup
    # reaping, outro). A statement-terminating error here would otherwise
    # unwind the try block and exit 0 with the work silently half-done.
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    $ver = $null
    try { $ver = (& $dst --version 2>$null | Select-Object -First 1) } catch { $ver = $null }
    $ErrorActionPreference = $prevEAP
    if (-not $ver) { Warn 'the installed binary did not respond to --version' }

    # Reap the backup from a previous install. During `fsend --update` it is
    # the running image (locked) and skips silently; the updater reaps it.
    Remove-Item -LiteralPath $oldDst -Force -ErrorAction SilentlyContinue

    Ok "fsend $Version installed -> $dst"
    # Run as a file, this installer is a child process, so the caller's
    # window never sees the PATH change; through the one-liner it does,
    # unless PATH was left alone. Either way, one line fixes this window.
    $onPath = @(($env:PATH -split ';') | Where-Object { $_ -and $_.TrimEnd('\') -eq $Prefix.TrimEnd('\') }).Count -gt 0
    if (($PSCommandPath -or -not $onPath) -and $env:FSEND_UPDATE -ne '1' -and $env:GITHUB_ACTIONS -ne 'true') {
        Write-Host "  To use it in this window: `$env:PATH += ';$Prefix'"
    }
    if ($Code) {
        if ([Console]::IsInputRedirected) {
            Warn "no console to answer fsend's prompt - to receive, run: & '$dst' $Code"
            return
        }
        Write-Host ''
        # The code goes in FSEND_CODE, not the command line, where other
        # local users could read it; restored after.
        $prevCode = $env:FSEND_CODE
        $env:FSEND_CODE = $Code
        try { & $dst --receive } finally { $env:FSEND_CODE = $prevCode }
        if ($PSCommandPath -and $LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
        return
    }
    # Newcomer pointers are for a first install; an update already knows them.
    if ($env:FSEND_UPDATE -ne '1') {
        Write-Host ''
        Write-Host '  fsend <path>    send a file'
        Write-Host '  fsend --help    all options'
        Write-Host "  docs:           https://github.com/$Repo#readme"
    }
}
finally {
    Remove-Item -Recurse -Force -Path $tmp -ErrorAction SilentlyContinue
}
} @args
