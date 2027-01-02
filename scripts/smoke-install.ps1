#!/usr/bin/env pwsh
# End-to-end smoke test for scripts/install.ps1: builds a fake release
# tree, serves it over local HTTP, and asserts the installer's behavior
# (flags, checksum verification, install locations, PATH handling,
# backup reaping). Mirror of scripts/smoke-install.sh.
#
# The installer runs against the local server via FSEND_RELEASE_BASE_URL,
# so no network and no real release is used. On Windows the installer is
# driven through the in-box PowerShell 5.1 (the documented install path);
# elsewhere pwsh. Non-Windows hosts simulate the Windows environment,
# since the installer targets Windows only.
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$installer = Join-Path $PSScriptRoot 'install.ps1'
$ver = '9.9.9'
$work = Join-Path ([System.IO.Path]::GetTempPath()) ("fsend-ps-smoke-" + [guid]::NewGuid().ToString('N'))
$onWindows = [System.Environment]::OSVersion.Platform -eq [System.PlatformID]::Win32NT
$passed = 0
$failed = 0

function Check($desc, $ok) {
    if ($ok) { Write-Host "ok   $desc"; $script:passed++ }
    else { Write-Host "FAIL $desc"; $script:failed++ }
}

# In-box PowerShell 5.1 on Windows, pwsh elsewhere.
$psCmd = Get-Command powershell -ErrorAction SilentlyContinue
$ps = if ($psCmd) { $psCmd.Source } else { (Get-Command pwsh).Source }

# The installer reads Windows-only env vars; simulate them off-Windows.
if (-not $env:PROCESSOR_ARCHITECTURE) {
    $osArch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()
    $env:PROCESSOR_ARCHITECTURE = if ($osArch -eq 'Arm64') { 'ARM64' } else { 'AMD64' }
}
$archToken = $env:PROCESSOR_ARCHITECTURE.ToLower()
$archive = "fsend_${ver}_windows_${archToken}.zip"

# Fixture release: stub binary zipped up, checksummed, plus the layout the
# "latest" redirect expects.
New-Item -ItemType Directory -Force -Path "$work/fixture/download/v$ver", "$work/fixture/latest/download" | Out-Null
$stub = Join-Path $work 'fixture/fsend.exe'
if ($onWindows) { Copy-Item (Get-Command hostname.exe).Source $stub }
else { Copy-Item '/bin/hostname' $stub -ErrorAction SilentlyContinue }
if (-not (Test-Path $stub)) { Copy-Item '/usr/bin/true' $stub }
Compress-Archive -Path $stub -DestinationPath "$work/fixture/download/v$ver/$archive"
$hash = (Get-FileHash -Algorithm SHA256 -Path "$work/fixture/download/v$ver/$archive").Hash.ToLower()
Set-Content -Path "$work/fixture/download/v$ver/checksums.txt" -Value "$hash  $archive" -NoNewline
Copy-Item "$work/fixture/download/v$ver/checksums.txt" "$work/fixture/latest/download/checksums.txt"

# Local release server.
$python = Get-Command python3 -ErrorAction SilentlyContinue
if (-not $python) { $python = Get-Command python }
$port = 18901
$serverArgs = @('-m', 'http.server', $port, '--bind', '127.0.0.1', '--directory', "$work/fixture")
# -WindowStyle is Windows-only in Start-Process.
$server = if ($onWindows) {
    Start-Process $python.Source -ArgumentList $serverArgs -PassThru -WindowStyle Hidden
} else {
    Start-Process $python.Source -ArgumentList $serverArgs -PassThru
}

$env:FSEND_RELEASE_BASE_URL = "http://127.0.0.1:$port"
$env:FSEND_PREFIX = $null
for ($i = 0; $i -lt 20; $i++) {
    try {
        Invoke-WebRequest "$($env:FSEND_RELEASE_BASE_URL)/latest/download/checksums.txt" -UseBasicParsing | Out-Null
        break
    } catch { Start-Sleep -Milliseconds 300 }
}

function Invoke-Installer([string[]]$installerArgs) {
    $out = @(& $ps -NoProfile -File $installer @installerArgs 2>&1)
    # A failing installer dumps its output here so CI logs show why.
    if ($LASTEXITCODE -ne 0) {
        Write-Host "--- installer output (exit $LASTEXITCODE) ---"
        $out | Select-Object -First 40 | ForEach-Object { Write-Host "  | $_" }
    }
    return $out
}

try {
    # 1. -Help exits 0.
    $out = Invoke-Installer @('-Help')
    Check "-Help exits 0" ($LASTEXITCODE -eq 0)

    # 2. pinned install into an explicit prefix, rc/PATH untouched. -Verbose
    # turns on the step narration (a PowerShell common parameter).
    $p1 = Join-Path $work 'bin1'
    $out = Invoke-Installer @('-Version', $ver, '-Prefix', $p1, '-NoModifyPath', '-Verbose')
    Check "pinned install exits 0" ($LASTEXITCODE -eq 0)
    Check "binary installed" (Test-Path (Join-Path $p1 'fsend.exe'))
    Check "verification line" ($null -ne ($out | Where-Object { $_ -like '*verified*' }))
    if (-not (Get-Command cosign -ErrorAction SilentlyContinue)) {
        Check "missing cosign notice" ($null -ne ($out | Where-Object { $_ -like '*cosign not installed*' }))
    }
    Check "verbose shows the steps" ($null -ne ($out | Where-Object { $_ -like '*downloading*' }))
    Check "outro printed" ($null -ne ($out | Where-Object { $_ -like "*fsend v$ver installed*" }))

    # 3. default prefix without %LOCALAPPDATA% errors cleanly.
    $savedLad = $env:LOCALAPPDATA
    Remove-Item Env:LOCALAPPDATA -ErrorAction SilentlyContinue
    $out = Invoke-Installer @('-Version', $ver, '-NoModifyPath')
    $env:LOCALAPPDATA = $savedLad
    Check "missing LOCALAPPDATA errors cleanly" (($LASTEXITCODE -ne 0) -and
        ($null -ne ($out | Where-Object { $_ -like '*LOCALAPPDATA*' })))

    # 4. default prefix install; user PATH (Windows only) and $GITHUB_PATH.
    $env:LOCALAPPDATA = Join-Path $work 'lad'
    New-Item -ItemType Directory -Force -Path $env:LOCALAPPDATA | Out-Null
    $ghFile = Join-Path $work 'gh_path.txt'
    $env:GITHUB_ACTIONS = 'true'
    $env:GITHUB_PATH = $ghFile
    $defaultArgs = @('-Version', $ver)
    if (-not $onWindows) { $defaultArgs += '-NoModifyPath' }  # registry is Windows-only
    $out = Invoke-Installer $defaultArgs
    $env:GITHUB_ACTIONS = $null
    $env:GITHUB_PATH = $null
    Check "default-prefix install exits 0" ($LASTEXITCODE -eq 0)
    Check "binary at %LOCALAPPDATA%\Programs\fsend" (Test-Path "$env:LOCALAPPDATA/Programs/fsend/fsend.exe")
    # `?` matches the path separator (backslash on Windows, slash elsewhere).
    Check "`$GITHUB_PATH populated" ($null -ne (Get-Content $ghFile | Where-Object { $_ -like '*Programs?fsend*' }))
    if ($onWindows) {
        $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
        Check "user PATH updated" ($userPath -like '*Programs\fsend*')
    }

    # 5. a previous install's .old backup is reaped on success.
    $p2 = Join-Path $work 'bin2'
    New-Item -ItemType Directory -Force -Path $p2 | Out-Null
    Copy-Item $stub (Join-Path $p2 'fsend.exe')
    Copy-Item $stub (Join-Path $p2 'fsend.exe.old')
    $out = Invoke-Installer @('-Version', $ver, '-Prefix', $p2, '-NoModifyPath')
    Check "reinstall exits 0" ($LASTEXITCODE -eq 0)
    Check ".old backup reaped" (-not (Test-Path (Join-Path $p2 'fsend.exe.old')))
    Check "replaced binary present" (Test-Path (Join-Path $p2 'fsend.exe'))
    Check "reinstall outro printed" ($null -ne ($out | Where-Object { $_ -like "*fsend v$ver installed*" }))
    # Positive control for the FSEND_UPDATE checks below: the sign-off (and
    # the newcomer pointers in it) really is printed on a normal reinstall.
    Check "clean reinstall prints the newcomer sign-off" ($null -ne ($out | Where-Object { $_ -like '*all options*' }))

    # ...but FSEND_UPDATE=1 — what `fsend --update` sets — drops the
    # "currently installed" preamble and the newcomer sign-off, because
    # fsend's own narration has already named both versions.
    $env:FSEND_UPDATE = '1'
    $out = Invoke-Installer @('-Version', $ver, '-Prefix', $p2, '-NoModifyPath')
    $env:FSEND_UPDATE = $null
    Check "FSEND_UPDATE=1 run exits 0" ($LASTEXITCODE -eq 0)
    Check "FSEND_UPDATE=1 trims the preamble" ($null -eq ($out | Where-Object { $_ -like '*currently installed*' }))
    Check "FSEND_UPDATE=1 trims the sign-off" ($null -eq ($out | Where-Object { $_ -like '*all options*' }))
    Check "FSEND_UPDATE=1 keeps the confirmation" ($null -ne ($out | Where-Object { $_ -like "*fsend v$ver installed*" }))
    if (-not (Get-Command cosign -ErrorAction SilentlyContinue)) {
        Check "FSEND_UPDATE=1 omits the duplicate missing-cosign notice" ($null -eq ($out | Where-Object { $_ -like '*cosign not installed*' }))
    }

    # 7. with cosign on PATH the signature gates the install (stub cosign:
    # the real one needs a Sigstore-signed fixture).
    $bundle = "$work/fixture/download/v$ver/checksums.txt.sigstore.json"
    Set-Content -Path $bundle -Value '{}'
    foreach ($stubCase in @(@{ dir = 'cosign-ok'; exit = 0 }, @{ dir = 'cosign-bad'; exit = 1 })) {
        $d = Join-Path $work $stubCase.dir
        New-Item -ItemType Directory -Force -Path $d | Out-Null
        if ($onWindows) {
            Set-Content -Path (Join-Path $d 'cosign.cmd') -Value "@exit /b $($stubCase.exit)"
        } else {
            Set-Content -Path (Join-Path $d 'cosign') -Value "#!/bin/sh`nexit $($stubCase.exit)"
            chmod 755 (Join-Path $d 'cosign')
        }
    }
    $savedPath = $env:PATH
    $sep = [System.IO.Path]::PathSeparator
    $env:PATH = (Join-Path $work 'cosign-ok') + $sep + $savedPath
    $out = Invoke-Installer @('-Version', $ver, '-Prefix', (Join-Path $work 'bin-signed'), '-NoModifyPath')
    Check "good signature installs" (($LASTEXITCODE -eq 0) -and
        ($null -ne ($out | Where-Object { $_ -like '*checksum and signature verified*' })))
    $env:PATH = (Join-Path $work 'cosign-bad') + $sep + $savedPath
    $out = Invoke-Installer @('-Version', $ver, '-Prefix', (Join-Path $work 'bin-badsig'), '-NoModifyPath')
    Check "bad signature refused" (($LASTEXITCODE -ne 0) -and
        -not (Test-Path (Join-Path $work 'bin-badsig/fsend.exe')))
    Remove-Item $bundle
    $env:PATH = (Join-Path $work 'cosign-ok') + $sep + $savedPath
    $out = Invoke-Installer @('-Version', $ver, '-Prefix', (Join-Path $work 'bin-unsigned'), '-NoModifyPath')
    Check "unsigned release refused when cosign present" (($LASTEXITCODE -ne 0) -and
        -not (Test-Path (Join-Path $work 'bin-unsigned/fsend.exe')))
    $env:PATH = $savedPath

    # 8. the documented one-liner, `irm <url> | iex`, runs in the caller's
    # own session. It must install and leave that session as it found it:
    # no strict mode, no $ErrorActionPreference = 'Stop', no silenced
    # progress, none of the installer's functions or variables.
    Copy-Item $installer "$work/fixture/install.ps1"
    $p8 = Join-Path $work 'bin-iex'
    $session = @"
`$ErrorActionPreference = 'Continue'; `$ProgressPreference = 'Continue'
`$env:FSEND_VERSION = '$ver'; `$env:FSEND_PREFIX = '$p8'; `$env:FSEND_NO_MODIFY_PATH = '1'
irm '$($env:FSEND_RELEASE_BASE_URL)/install.ps1' | iex
`$leaks = @()
if (`$ErrorActionPreference -ne 'Continue') { `$leaks += 'ErrorActionPreference' }
if (`$ProgressPreference -ne 'Continue') { `$leaks += 'ProgressPreference' }
foreach (`$n in 'Info', 'Ok', 'Warn', 'Err', 'Fetch', 'Download', 'Get-Arch', 'Verify-Signature') {
    if (Get-Command `$n -CommandType Function -ErrorAction SilentlyContinue) { `$leaks += `$n }
}
foreach (`$v in 'Repo', 'Binary', 'mark', 'tmp', 'arch', 'Prefix', 'Version') {
    if (Get-Variable `$v -Scope Global -ErrorAction SilentlyContinue) { `$leaks += ('`$' + `$v) }
}
try { `$null = `$notSetAnywhere } catch { `$leaks += 'StrictMode' }
'LEAKS:' + (`$leaks -join ',')
"@
    $out = @(& $ps -NoProfile -Command $session 2>&1)
    Check "one-liner installs" (Test-Path (Join-Path $p8 'fsend.exe'))
    $leakLine = $out | Where-Object { "$_" -like 'LEAKS:*' } | Select-Object -First 1
    Check "one-liner leaves the session unchanged ($leakLine)" ("$leakLine" -eq 'LEAKS:')
    $env:FSEND_VERSION = $null; $env:FSEND_PREFIX = $null; $env:FSEND_NO_MODIFY_PATH = $null

    # 9. a share code through the scriptblock form of the one-liner: the
    # install finishes, then fsend receives it (needs a console; without one
    # the command to run is printed instead).
    $p9 = Join-Path $work 'bin-code'
    $codeRun = @"
`$env:FSEND_VERSION = '$ver'; `$env:FSEND_PREFIX = '$p9'; `$env:FSEND_NO_MODIFY_PATH = '1'
& ([scriptblock]::Create((irm '$($env:FSEND_RELEASE_BASE_URL)/install.ps1'))) -Code 7K3M-9Q2X-4V8B-R5TY
"@
    $out = @(& $ps -NoProfile -Command $codeRun 2>&1)
    Check "-Code installs" (Test-Path (Join-Path $p9 'fsend.exe'))
    Check "-Code receives or says how" ($null -ne ($out | Where-Object { "$_" -like '*7K3M-9Q2X-4V8B-R5TY*' -or "$_" -like '*receiv*' }))
    Check "-Code skips the newcomer sign-off" ($null -eq ($out | Where-Object { "$_" -like '*all options*' }))
    $env:FSEND_VERSION = $null; $env:FSEND_PREFIX = $null; $env:FSEND_NO_MODIFY_PATH = $null

    # 10. the same through the line fsend prints for a Windows receiver
    # (installCommandPowerShell in cmd/fsend/send.go): the script expanded
    # into a block inside a string, then run with -Code. Shorter than the
    # scriptblock form, so it fits 80 columns under fsend's indent. It must
    # install, hand the code on, and - like the plain one-liner - leave
    # nothing of the installer behind in the session.
    $p10 = Join-Path $work 'bin-code-iex'
    $iexRun = @"
`$env:FSEND_VERSION = '$ver'; `$env:FSEND_PREFIX = '$p10'; `$env:FSEND_NO_MODIFY_PATH = '1'
iex "& {`$(irm '$($env:FSEND_RELEASE_BASE_URL)/install.ps1')} -Code 7K3M-9Q2X-4V8B-R5TY"
`$leaks = @()
foreach (`$n in 'Info', 'Ok', 'Warn', 'Err', 'Fetch', 'Download') {
    if (Get-Command `$n -CommandType Function -ErrorAction SilentlyContinue) { `$leaks += `$n }
}
foreach (`$v in 'Repo', 'Binary', 'mark', 'tmp', 'Code') {
    if (Get-Variable `$v -Scope Global -ErrorAction SilentlyContinue) { `$leaks += ('`$' + `$v) }
}
'LEAKS:' + (`$leaks -join ',')
"@
    $out = @(& $ps -NoProfile -Command $iexRun 2>&1)
    Check "iex -Code installs" (Test-Path (Join-Path $p10 'fsend.exe'))
    Check "iex -Code receives or says how" ($null -ne ($out | Where-Object { "$_" -like '*7K3M-9Q2X-4V8B-R5TY*' -or "$_" -like '*receiv*' }))
    Check "iex -Code skips the newcomer sign-off" ($null -eq ($out | Where-Object { "$_" -like '*all options*' }))
    $leakLine = $out | Where-Object { "$_" -like 'LEAKS:*' } | Select-Object -First 1
    Check "iex -Code leaves the session unchanged ($leakLine)" ("$leakLine" -eq 'LEAKS:')
    $env:FSEND_VERSION = $null; $env:FSEND_PREFIX = $null; $env:FSEND_NO_MODIFY_PATH = $null

    # Steps are narration: an empty gutter, never a marker of their own
    # (the binary's grid has six glyphs, and none of them is a step).
    $out = Invoke-Installer @('-Version', $ver, '-Prefix', (Join-Path $work 'bin-steps'), '-NoModifyPath')
    Check "step line has an empty gutter" ($null -ne ($out | Where-Object { "$_" -like "  installing fsend v$ver*" }))
    Check "no step marker" ($null -eq ($out | Where-Object { "$_" -match '^(›|>) ' }))

    # 6. a corrupted archive is rejected by the checksum. Runs last: it
    # poisons the shared fixture archive.
    $bytes = [System.IO.File]::ReadAllBytes("$work/fixture/download/v$ver/$archive")
    $bytes[50] = $bytes[50] -bxor 0xFF
    [System.IO.File]::WriteAllBytes("$work/fixture/download/v$ver/$archive", $bytes)
    $out = Invoke-Installer @('-Version', $ver, '-Prefix', (Join-Path $work 'bin3'), '-NoModifyPath')
    Check "corrupt archive rejected" (($LASTEXITCODE -ne 0) -and
        ($null -ne ($out | Where-Object { $_ -like '*checksum mismatch*' })))
}
finally {
    if ($server -and -not $server.HasExited) { Stop-Process -Id $server.Id -Force }
    Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue
}

if ($failed -gt 0) { exit 1 }
Write-Host "all $passed PS smoke scenario(s) passed"
