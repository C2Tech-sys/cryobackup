# build.ps1 - build the CryoBackup agent MSI (deploy/windows/README.md).
#
#   $env:CRYO_RESTIC_EXE = 'C:\path\to\restic_0.19.1_windows_amd64.exe'
#   powershell -NoProfile -ExecutionPolicy Bypass -File deploy\windows\build.ps1
#
# or "make msi". Steps: discovery (with the self-update trust anchors checked
# by cryo-release, when they are set) -> verify restic -> compile the Event Log
# message table (eventlog\build-messages.ps1) -> build cryo-agent.exe (the
# restic pin and the trust anchors compiled in) and the custom-action DLL ->
# sign them (only when a signing command is configured) -> build the MSI with
# WiX 5.0.2 -> sign it -> verify (deploy\windows\verify.ps1) -> sign the
# release manifest (only when CRYO_RELEASE_KEY is set) and verify it.
#
# Self-update (ADR 0041). CRYO_RELEASE_PUBLIC_KEYS and CRYO_RELEASE_PUBLISHER
# are the agent's trust anchors: both set, or neither. Neither (the default for
# anyone building from source, and CI) builds an agent that never updates
# itself; it is upgraded by a newer MSI through the RMM, as before. With
# CRYO_RELEASE_KEY the build is a release: the MSI is named
# cryobackup-agent-X.Y.Z.msi and gets cryobackup-agent-X.Y.Z.manifest.json and
# .manifest.sig beside it, the three files the console's releases directory
# takes as they are (docs/runbooks/agent-releases.md).
#
# Exit codes: 0 built (and verified), 2 a tool or input is missing, 3 restic.exe
# is not the pinned file, 4 a build step failed, 5 signing failed, 6 the built
# MSI did not verify, 7 the release manifest was not signed or did not verify.

# ---- configuration (environment, with defaults) ------------------------------
$ResticExe    = $env:CRYO_RESTIC_EXE          # required: restic.exe as unzipped from the pinned upstream release
$MsiVersion   = $env:CRYO_MSI_VERSION         # optional: X.Y.Z or X.Y.Z.N; default derived from git (see below)
$Manufacturer = $env:CRYO_MSI_MANUFACTURER    # optional: ARP publisher; default "CryoBackup"
$OutDir       = $env:CRYO_MSI_OUT             # optional: output folder; default <repo>\dist\windows
$SignCommand  = $env:CRYO_SIGN_COMMAND        # optional: signing command, called once per file with the file path (sign.ps1)
$WixCommand   = $env:CRYO_WIX                 # optional: a wix.exe / wix.dll 5.0.2 to use instead of "dotnet tool run wix"
$CCompiler    = $env:CC                       # optional: C compiler for the custom-action DLL; default gcc (MinGW-w64)
# Self-update (ADR 0041; README "Self-update"). Public values only: the private
# key stays in its passphrase-protected file and is read by cryo-release alone.
$ReleaseKeys  = $env:CRYO_RELEASE_PUBLIC_KEYS # optional: comma-separated release public keys the agent trusts ("cryo-release pubkey")
$Publisher    = $env:CRYO_RELEASE_PUBLISHER   # optional: the Authenticode signer CN or O the agent requires on an update MSI
$ReleaseKey   = $env:CRYO_RELEASE_KEY         # optional: the release key file; set it to sign the release manifest
# For throwaway CI and test keys only (the real-install CI job of UP-F uses it):
# cryo-release reads the passphrase from this file instead of asking for it. A
# real release key's passphrase is typed when cryo-release asks, never stored.
$PassFile     = $env:CRYO_RELEASE_PASSPHRASE_FILE

# Native tools report through exit codes, checked after every call; cmdlets that
# can fail are called with -ErrorAction Stop inside try.
$ErrorActionPreference = 'Continue'
$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$PinFile  = Join-Path $PSScriptRoot 'restic.pin'
$Module   = 'github.com/c2tech-sys/cryobackup'
$WixVersion = '5.0.2'
# MinGW-w64 GCC major versions cryoca.dll is built and tested with (README:
# "Build"): 16 on the release machine (WinLibs 16.2.0 UCRT), 15 on the CI runner
# (MinGW-Builds 15.2.0), where the MSI is installed for real. Another major is
# refused rather than shipped untested.
$GccMajors = @('15', '16')
if (-not $Manufacturer) { $Manufacturer = 'CryoBackup' }
if (-not $OutDir)       { $OutDir = Join-Path $RepoRoot 'dist\windows' }
if (-not $CCompiler)    { $CCompiler = 'gcc' }

function Say($m)  { Write-Host "build: $m" }
# cryo-release is built into a fresh temporary folder of its own (never a folder
# under CRYO_MSI_OUT, which may hold the operator's files), removed on every exit.
$script:ToolsDir = $null
function Remove-ToolsDir {
    if ($script:ToolsDir) { Remove-Item -LiteralPath $script:ToolsDir -Recurse -Force -ErrorAction SilentlyContinue; $script:ToolsDir = $null }
}
function Die($code, $m) { Write-Host "build: FAILED: $m"; Remove-ToolsDir; exit $code }
# Every native call whose exit code decides pass or fail clears $LASTEXITCODE
# first and runs inside try/catch. A program that cannot be started (missing,
# not executable) is a non-terminating error under 'Continue' that leaves
# $LASTEXITCODE as the PREVIOUS program set it, so a stale 0 would read as
# success; cleared, it stays $null, which every "-ne 0" check refuses. A
# terminating launch error is caught and dies with the step's own exit code.

. (Join-Path $PSScriptRoot 'pin.ps1')

# ---- discovery ---------------------------------------------------------------
$pin = Read-ResticPin $PinFile
if (-not $pin) { Die 2 "the restic pin file $PinFile is missing or incomplete" }

foreach ($tool in @('go', 'git', $CCompiler)) {
    if (-not (Get-Command $tool -ErrorAction SilentlyContinue)) { Die 2 "$tool is not on PATH" }
}
$ccMachine = "$(& $CCompiler -dumpmachine 2>$null)"
$ccVersion = "$(& $CCompiler -dumpfullversion 2>$null)"
$ccBanner  = "$(& $CCompiler --version 2>$null | Select-Object -First 1)"
Say "C compiler for cryoca.dll: $ccBanner (target $ccMachine, version $ccVersion)"
if ($ccMachine -notlike 'x86_64-w64-mingw32*') { Die 2 "the C compiler must be a MinGW-w64 gcc targeting x86_64-w64-mingw32 (it targets '$ccMachine')" }
if ($GccMajors -notcontains $ccVersion.Split('.')[0]) {
    Die 2 "MinGW-w64 gcc major version $($GccMajors -join ' or ') is required for cryoca.dll (README), found '$ccVersion'"
}
if (-not $WixCommand -and -not (Get-Command dotnet -ErrorAction SilentlyContinue)) {
    Die 2 'dotnet (the .NET SDK) is not on PATH; it restores WiX from .config\dotnet-tools.json (or set CRYO_WIX)'
}
if (-not $ResticExe) { Die 2 "CRYO_RESTIC_EXE is not set: point it at restic $($pin.version) windows amd64 (deploy\windows\fetch-restic.ps1 downloads and checks it)" }
if (-not (Test-Path -LiteralPath $ResticExe -PathType Leaf)) { Die 2 'CRYO_RESTIC_EXE does not name a file' }

# Version. A tag vX.Y.Z on HEAD gives X.Y.Z.0; N commits after it give X.Y.Z.N;
# no tag gives 0.0.0.N (N = commits in HEAD). Windows Installer compares only
# X.Y.Z, so builds that differ in N replace each other in place
# (AllowSameVersionUpgrades); a real release bumps X.Y.Z with a tag. The RMM
# wrapper (rmm\install-cryobackup.ps1) compares all four fields: it applies a
# higher N and refuses a lower one.
$describe = (& git -C $RepoRoot describe --tags --always --dirty 2>$null)
$commit   = (& git -C $RepoRoot rev-parse --short HEAD 2>$null)
if (-not $describe) { $describe = 'dev' }
if (-not $commit)   { $commit = 'unknown' }
if (-not $MsiVersion) {
    $tag = (& git -C $RepoRoot describe --tags --abbrev=0 --match 'v[0-9]*' 2>$null)
    if ($LASTEXITCODE -eq 0 -and $tag -match '^v(\d+)\.(\d+)\.(\d+)$') {
        $n = (& git -C $RepoRoot rev-list --count "$tag..HEAD")
        $MsiVersion = "$($Matches[1]).$($Matches[2]).$($Matches[3]).$n"
    } else {
        $n = (& git -C $RepoRoot rev-list --count HEAD)
        $MsiVersion = "0.0.0.$n"
    }
}
if ($MsiVersion -notmatch '^(\d+)\.(\d+)\.(\d+)(\.(\d+))?$' -or [int]$Matches[1] -gt 255 -or [int]$Matches[2] -gt 255 -or [int]$Matches[3] -gt 65535) {
    Die 2 "MSI version '$MsiVersion' is not X.Y.Z[.N] with X,Y <= 255 and Z <= 65535"
}

# The version the agent reports (cryo-agent status, "version", the enrollment and
# every heartbeat). A release is built with an explicit CRYO_MSI_VERSION: the
# agent then reports exactly that version, so the binary, the console and the MSI
# agree (M2 lab finding F6: the 0.2.0 MSI's agent reported its git describe,
# v0.1.0-83-g...). A build without one is a dev build and keeps the git describe
# string, which says which commit it is.
$AgentVersion = $describe
if ($env:CRYO_MSI_VERSION) { $AgentVersion = $MsiVersion }
Say "version $MsiVersion (agent reports $AgentVersion, git $describe, commit $commit)"

# ---- self-update trust anchors (ADR 0041) ------------------------------------
# Checked before anything is compiled: an agent that carries half of them, or a
# malformed key, would be shipped as an agent that can never update itself, and
# a release signed with a key the agents do not carry is refused by every one.
$ReleaseKeys = "$ReleaseKeys".Trim()
$Publisher   = "$Publisher".Trim()
$Releasing   = [bool]$ReleaseKey
$ReleaseTool = $null
if (-not $ReleaseKeys -and -not $Publisher) {
    if ($Releasing) { Die 2 'CRYO_RELEASE_KEY is set but CRYO_RELEASE_PUBLIC_KEYS and CRYO_RELEASE_PUBLISHER are not: every agent would refuse this release' }
    Write-Host ''
    Write-Host '*** NO SELF-UPDATE: CRYO_RELEASE_PUBLIC_KEYS and CRYO_RELEASE_PUBLISHER are not set. This agent will  ***'
    Write-Host '*** never update itself; it is upgraded only by a newer MSI through the RMM (ADR 0041, README).      ***'
    Write-Host ''
} elseif (-not $ReleaseKeys -or -not $Publisher) {
    Die 2 'set both CRYO_RELEASE_PUBLIC_KEYS and CRYO_RELEASE_PUBLISHER, or neither: an agent with only one of them never updates itself'
} else {
    # The publisher goes into -ldflags inside single quotes (go splits the flag
    # with its own quoting rules; Windows PowerShell 5.1 passes a double quote to
    # a native program unescaped), so neither quote may appear in it.
    if ($Publisher -match "['""]" -or $Publisher -match '[\x00-\x1F\x7F]') {
        Die 2 'CRYO_RELEASE_PUBLISHER must not contain a quote or a control character (it is the signer CN or O, for example "Example Corp")'
    }
    $dir = Join-Path ([IO.Path]::GetTempPath()) ('cryo-build-tools-' + [Guid]::NewGuid().ToString('N'))
    try { New-Item -ItemType Directory -Path $dir -ErrorAction Stop | Out-Null }
    catch { Die 4 "the tools folder could not be created: $($_.Exception.Message)" }
    $script:ToolsDir = $dir
    $ReleaseTool = Join-Path $dir 'cryo-release.exe'
    # cryo-release from this checkout, for this machine (not cross-compiled).
    $saved = @{ GOOS = $env:GOOS; GOARCH = $env:GOARCH; CGO_ENABLED = $env:CGO_ENABLED }
    $env:GOOS = $null; $env:GOARCH = $null; $env:CGO_ENABLED = '0'
    Push-Location $RepoRoot
    $rc = $null; $global:LASTEXITCODE = $null
    try {
        & go build -trimpath -o $ReleaseTool ./cmd/cryo-release
        $rc = $LASTEXITCODE
    } catch { $rc = $null; Write-Host "build: go could not be started: $($_.Exception.Message)"
    } finally {
        Pop-Location
        $env:GOOS = $saved.GOOS; $env:GOARCH = $saved.GOARCH; $env:CGO_ENABLED = $saved.CGO_ENABLED
    }
    if ($rc -ne 0 -or -not (Test-Path -LiteralPath $ReleaseTool -PathType Leaf)) { Die 4 'go build of cryo-release.exe failed' }
    # Canonical form, one per line; a malformed or repeated key is exit 2 here.
    $global:LASTEXITCODE = $null
    try { $canon = @(& $ReleaseTool keys --pub $ReleaseKeys) } catch { Die 4 "cryo-release could not be started: $($_.Exception.Message)" }
    if ($LASTEXITCODE -ne 0) { Die 2 'CRYO_RELEASE_PUBLIC_KEYS is not a list of release public keys (cryo-release keys says why, above)' }
    $ReleaseKeys = ($canon | ForEach-Object { "$_".Trim() } | Where-Object { $_ }) -join ','
    $ids = @($canon | ForEach-Object { ("$_".Trim() -split ':')[1] })
    Say "self-update trust anchors: release key(s) $($ids -join ', '); Authenticode publisher '$Publisher'"
    # A signed release: the version that goes into the MSI and the manifest must be
    # a release X.Y.Z, and the agent must report exactly it (it confirms itself by
    # that version). Only an explicit three-field CRYO_MSI_VERSION gives both: a
    # version taken from git always has four fields, and a tag without the "v"
    # makes the agent report the tag while the MSI gets 0.0.0.N.
    if ($Releasing -and (-not [regex]::IsMatch($MsiVersion, '^\d+\.\d+\.\d+$') -or $AgentVersion -ne $MsiVersion)) {
        Die 2 "a signed release needs CRYO_MSI_VERSION=X.Y.Z (three fields, ADR 0041 decision 8); this build's MSI would be '$MsiVersion' and its agent would report '$AgentVersion'"
    }
    if (-not [regex]::IsMatch($AgentVersion, '^\d+\.\d+\.\d+$')) {
        Write-Host "build: NOTE: the agent reports '$AgentVersion', which is not a release X.Y.Z: it carries the trust anchors but does not update itself (set CRYO_MSI_VERSION=X.Y.Z for a release)"
    }
    if ($Releasing) {
        if (-not $SignCommand) { Die 2 'CRYO_RELEASE_KEY is set but CRYO_SIGN_COMMAND is not: an agent installs only an Authenticode-signed MSI, so an unsigned release is refused by every agent' }
        if (-not (Test-Path -LiteralPath $ReleaseKey -PathType Leaf)) { Die 2 'CRYO_RELEASE_KEY does not name a file' }
        if ($PassFile -and -not (Test-Path -LiteralPath $PassFile -PathType Leaf)) { Die 2 'CRYO_RELEASE_PASSPHRASE_FILE does not name a file' }
        # The key file's public half needs no passphrase.
        $global:LASTEXITCODE = $null
        try { $signingPub = "$(& $ReleaseTool pubkey --key $ReleaseKey)".Trim() } catch { Die 4 "cryo-release could not be started: $($_.Exception.Message)" }
        if ($LASTEXITCODE -ne 0 -or -not $signingPub) { Die 2 'CRYO_RELEASE_KEY is not a release key file (cryo-release pubkey says why, above)' }
        if (@($canon | ForEach-Object { "$_".Trim() }) -notcontains $signingPub) {
            Die 2 "the release key $(($signingPub -split ':')[1]) is not among CRYO_RELEASE_PUBLIC_KEYS: an agent built without it refuses every release signed with it. Add its public key (cryo-release pubkey) first"
        }
        Say "release: will sign the manifest with key $(($signingPub -split ':')[1])"
    }
}

# ---- verify restic -----------------------------------------------------------
$got = (Get-FileHash -LiteralPath $ResticExe -Algorithm SHA256).Hash.ToLowerInvariant()
if ($got -ne $pin.exe_sha256) {
    Die 3 "restic.exe SHA-256 is $got, the pin is $($pin.exe_sha256) (restic $($pin.version)); refusing to package it"
}
Say "restic.exe matches the pin (restic $($pin.version), SHA-256 $got)"

# ---- build -------------------------------------------------------------------
$Stage = Join-Path $OutDir 'stage'
try {
    if (Test-Path -LiteralPath $Stage) { Remove-Item -LiteralPath $Stage -Recurse -Force -ErrorAction Stop }
    New-Item -ItemType Directory -Force -Path $Stage -ErrorAction Stop | Out-Null
} catch { Die 4 "the staging folder could not be prepared: $($_.Exception.Message)" }

# The Event Log message table, compiled from eventlog\messages.mc into the .syso
# go build links into cryo-agent.exe (the source's EventMessageFile). The
# committed .syso is regenerated here, so the MSI never ships a stale table.
$global:LASTEXITCODE = $null
try { & powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $PSScriptRoot 'eventlog\build-messages.ps1') }
catch { Die 4 "powershell could not be started for eventlog\build-messages.ps1: $($_.Exception.Message)" }
if ($LASTEXITCODE -ne 0) { Die 4 'the Event Log message table did not compile (eventlog\build-messages.ps1)' }

$date = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
$ldflags = "-s -w -X $Module/internal/buildinfo.Version=$AgentVersion -X $Module/internal/buildinfo.Commit=$commit -X $Module/internal/buildinfo.Date=$date -X $Module/internal/agent.PinnedResticSHA256=$($pin.exe_sha256)"
if ($ReleaseKeys) {
    # Checked above: canonical key strings (no blanks or quotes) and a publisher without quotes.
    $ldflags += " -X $Module/internal/buildinfo.ReleaseKeys=$ReleaseKeys -X '$Module/internal/buildinfo.Publisher=$Publisher'"
}
$saved = @{ GOOS = $env:GOOS; GOARCH = $env:GOARCH; CGO_ENABLED = $env:CGO_ENABLED }
$env:GOOS = 'windows'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
Push-Location $RepoRoot
$rc = $null; $global:LASTEXITCODE = $null
try {
    & go build -trimpath -ldflags $ldflags -o (Join-Path $Stage 'cryo-agent.exe') ./cmd/cryo-agent
    $rc = $LASTEXITCODE
} catch { $rc = $null; Write-Host "build: go could not be started: $($_.Exception.Message)"
} finally {
    Pop-Location
    $env:GOOS = $saved.GOOS; $env:GOARCH = $saved.GOARCH; $env:CGO_ENABLED = $saved.CGO_ENABLED
}
if ($rc -ne 0) { Die 4 'go build of cryo-agent.exe failed' }
Say 'cryo-agent.exe built with the restic pin'

$global:LASTEXITCODE = $null
try { & $CCompiler -O2 -Wall -Wextra -Werror -shared -s -static-libgcc -o (Join-Path $Stage 'cryoca.dll') (Join-Path $PSScriptRoot 'ca\cryoca.c') -lmsi -lbcrypt }
catch { Die 4 "the C compiler could not be started: $($_.Exception.Message)" }
if ($LASTEXITCODE -ne 0) { Die 4 'the custom-action DLL did not compile' }
Say 'cryoca.dll built'

try { Copy-Item -LiteralPath $ResticExe -Destination (Join-Path $Stage 'restic.exe') -ErrorAction Stop }
catch { Die 4 "restic.exe could not be staged: $($_.Exception.Message)" }
$staged = (Get-FileHash -LiteralPath (Join-Path $Stage 'restic.exe') -Algorithm SHA256).Hash.ToLowerInvariant()
if ($staged -ne $pin.exe_sha256) { Die 3 'the staged restic.exe changed while it was copied' }

# ---- sign what goes into the MSI (never restic.exe) --------------------------
. (Join-Path $PSScriptRoot 'sign.ps1')
$Signing = [bool]$SignCommand
if ($Signing) {
    foreach ($f in @('cryo-agent.exe', 'cryoca.dll')) {
        if (-not (Invoke-CryoSign $SignCommand (Join-Path $Stage $f))) { Die 5 "signing $f failed" }
    }
} else {
    Write-Host ''
    Write-Host '*** UNSIGNED BUILD: CRYO_SIGN_COMMAND is not set. cryo-agent.exe, cryoca.dll and the MSI ***'
    Write-Host '*** are NOT Authenticode-signed. Do not ship this build (ADR 0006: sign locally).    ***'
    Write-Host ''
}

# ---- MSI ---------------------------------------------------------------------
if ($WixCommand) {
    if ($WixCommand -like '*.dll') { $wix = @('dotnet', $WixCommand) } else { $wix = @($WixCommand) }
} else {
    Push-Location $RepoRoot
    $rc = $null; $global:LASTEXITCODE = $null
    try { & dotnet tool restore | Out-Host; $rc = $LASTEXITCODE } catch { $rc = $null; Write-Host "build: dotnet could not be started: $($_.Exception.Message)" } finally { Pop-Location }
    if ($rc -ne 0) { Die 2 'dotnet tool restore failed (WiX 5.0.2 from .config\dotnet-tools.json)' }
    # Run the restored wix.dll directly: "dotnet tool run wix" drops every repeated
    # "-d" after the first, so Manufacturer and StageDir never reached WiX.
    $nuget = $env:NUGET_PACKAGES; if (-not $nuget) { $nuget = Join-Path $env:USERPROFILE '.nuget\packages' }
    $wixDll = Join-Path $nuget "wix\$WixVersion\tools\net6.0\any\wix.dll"
    if (-not (Test-Path -LiteralPath $wixDll)) { Die 2 "WiX $WixVersion not found after restore: $wixDll" }
    $wix = @('dotnet', $wixDll)
}
$wixExe = $wix[0]; $wixPre = @(); if ($wix.Count -gt 1) { $wixPre = $wix[1..($wix.Count - 1)] }

Push-Location $RepoRoot
try { $wv = & $wixExe @wixPre --version 2>$null } finally { Pop-Location }
if (-not ("$wv" -like "$WixVersion*")) { Die 2 "WiX $WixVersion is required (ADR 0007), found '$wv'" }
Say "WiX $wv"

# A release's MSI carries its version in its name: the console's releases
# directory is flat and keeps every release side by side.
$MsiName = 'cryobackup-agent.msi'
if ($Releasing) { $MsiName = "cryobackup-agent-$MsiVersion.msi" }
$Msi = Join-Path $OutDir $MsiName
$Stem = [IO.Path]::GetFileNameWithoutExtension($MsiName)
$Manifest  = Join-Path $OutDir "$Stem.manifest.json"
$Signature = Join-Path $OutDir "$Stem.manifest.sig"
# A manifest and signature left from an earlier build describe the MSI that is
# replaced here, so they go with it (cryo-release never overwrites a file).
foreach ($old in @($Msi, $Manifest, $Signature)) {
    if (Test-Path -LiteralPath $old) { Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue }
    if (Test-Path -LiteralPath $old) { Die 4 "$old from an earlier build could not be removed" }
}
Push-Location $RepoRoot
$rc = $null; $global:LASTEXITCODE = $null
try {
    & $wixExe @wixPre build (Join-Path $PSScriptRoot 'CryoBackup.wxs') -arch x64 -pdbtype none `
        -d "Version=$MsiVersion" -d "Manufacturer=$Manufacturer" -d "StageDir=$Stage" -o $Msi
    $rc = $LASTEXITCODE
} catch { $rc = $null; Write-Host "build: wix could not be started: $($_.Exception.Message)"
} finally { Pop-Location }
if ($rc -ne 0 -or -not (Test-Path -LiteralPath $Msi)) { Die 4 'wix build failed' }
Say "MSI built: $Msi"

if ($Signing) {
    if (-not (Invoke-CryoSign $SignCommand $Msi)) { Die 5 'signing the MSI failed' }
}

# ---- verify ------------------------------------------------------------------
$env:CRYO_VERIFY_MSI = $Msi
$env:CRYO_VERIFY_SIGNED = $(if ($Signing) { '1' } else { '0' })
$global:LASTEXITCODE = $null
try { & powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $PSScriptRoot 'verify.ps1') }
catch { Die 6 "powershell could not be started for verify.ps1: $($_.Exception.Message)" }
if ($LASTEXITCODE -ne 0) { Die 6 'the built MSI did not verify' }

# ---- release manifest (only with CRYO_RELEASE_KEY) ---------------------------
if ($Releasing) {
    # Refuse what every agent would refuse: an MSI that is not Authenticode-signed
    # (verify.ps1 has checked it is Valid), or one whose signer is not the
    # publisher built into the agent. The agent's rule: the signer certificate's
    # subject CN or O equals the publisher, ordinal and case-insensitive. This is
    # a build-time sanity check on the operator's own certificate; the agent's
    # check is the gate.
    $sig = Get-AuthenticodeSignature -LiteralPath $Msi
    if ("$($sig.Status)" -ne 'Valid' -or -not $sig.SignerCertificate) { Die 7 "the MSI's Authenticode signature is $($sig.Status): every agent would refuse this release" }
    $names = @()
    $flags = [Security.Cryptography.X509Certificates.X500DistinguishedNameFlags]'UseNewLines, DoNotUseQuotes'
    foreach ($line in ($sig.SignerCertificate.SubjectName.Decode($flags) -split "`r?`n")) {
        if ($line -match '^\s*(CN|O)=(.*)$') { $names += $Matches[2].Trim() }
    }
    $hit = $false
    foreach ($n in $names) { if ([string]::Equals($n, $Publisher, [StringComparison]::OrdinalIgnoreCase)) { $hit = $true } }
    if (-not $hit) { Die 7 "the MSI is signed by '$($sig.SignerCertificate.Subject)', whose CN or O is not CRYO_RELEASE_PUBLISHER '$Publisher': every agent would refuse this release" }

    # The manifest's minimum Windows build is the MSI's own launch condition,
    # read from CryoBackup.wxs so the two cannot drift apart.
    $wxs = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'CryoBackup.wxs'))
    $m = [regex]::Match($wxs, 'CRYO_WINBUILD &gt;= (\d+)')
    if (-not $m.Success) { Die 7 'the minimum Windows build (CRYO_WINBUILD &gt;= N) was not found in CryoBackup.wxs' }
    $minBuild = $m.Groups[1].Value
    # cryo-release asks for the passphrase itself, on this console; this script
    # never sees it.
    $signArgs = @('sign', '--key', $ReleaseKey, '--msi', $Msi, '--version', $MsiVersion,
        '--restic-version', $pin.version, '--restic-sha256', $pin.exe_sha256,
        '--min-windows-build', $minBuild, '--out-dir', $OutDir)
    if ($PassFile) { $signArgs += @('--passphrase-file', $PassFile) }
    $global:LASTEXITCODE = $null
    try { & $ReleaseTool @signArgs } catch { Die 7 "cryo-release could not be started: $($_.Exception.Message)" }
    if ($LASTEXITCODE -ne 0) { Die 7 "cryo-release sign failed (exit $LASTEXITCODE)" }
    # Checked against the keys built into the agent, the way the agent checks it.
    $global:LASTEXITCODE = $null
    try { & $ReleaseTool verify --pub $ReleaseKeys --manifest $Manifest --sig $Signature --msi $Msi } catch { Die 7 "cryo-release could not be started: $($_.Exception.Message)" }
    if ($LASTEXITCODE -ne 0) { Die 7 'the signed release does not verify against the keys built into the agent' }
    Say "release signed: copy $MsiName and $Stem.manifest.sig first, then $Stem.manifest.json, to the console's releases directory"
}

# ---- report ------------------------------------------------------------------
Say "done: $Msi (version $MsiVersion, $(if ($Signing) { 'signed' } else { 'UNSIGNED' })$(if ($Releasing) { ', release manifest signed' }))"
Remove-ToolsDir
exit 0
