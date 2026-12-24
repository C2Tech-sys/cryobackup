# selfupdate-build.ps1 - build the signed releases selfupdate.ps1 installs (CI).
#
# Runs the operator's real release path (docs/runbooks/agent-releases.md) with
# throwaway secrets: "cryo-release keygen", then build.ps1 with CRYO_RELEASE_KEY,
# which signs the binaries, the MSI and the release manifest and verifies them.
#
# It makes a self-signed code-signing certificate and TRUSTS it on this machine
# (LocalMachine Root and TrustedPublisher), because the agent accepts only an MSI
# with a valid Authenticode signature. So it runs only on a disposable machine:
# under GitHub Actions, or with CRYO_CI_DISPOSABLE=1. The private key is not
# exportable and is deleted at the end, like the release key and its passphrase,
# which stay in a temporary folder outside the output: nothing secret can end up
# in an artifact or a log. selfupdate.ps1 needs the trusted certificate, so it
# must run on this same machine.
#
#   $env:CRYO_RESTIC_EXE      the pinned restic.exe (fetch-restic.ps1 sets it)
#   $env:CRYO_SELFUPDATE_OUT  output folder; default <repo>\dist\selfupdate
#
# Output: per version cryobackup-agent-X.Y.Z.msi, .manifest.json, .manifest.sig;
# set.json (which version is what, read by selfupdate.ps1); fakeconsole.exe;
# build-X.Y.Z.log.
#
#   base    0.9.1  the installed agent (N)
#   next    0.9.2  a good newer release (N+1)
#   reboot  0.9.3  a good release whose MSI asks for a restart (msiexec exit 3010)
#   broken  0.9.4  a release whose agent never checks in
#   old     0.9.0  a genuine, signed, older release: the downgrade
#
# Exit codes: 0 built, 1 not elevated or not a disposable machine, 2 a tool or
# input is missing, 4 a step failed or ran out of its time.

$OutDir     = $env:CRYO_SELFUPDATE_OUT
$BuildLimit = 300     # seconds for one build.ps1 (about 60 for the first, 35 after)
$Publisher  = 'CryoBackup CI Throwaway'

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..\..\..')).Path
if (-not $OutDir) { $OutDir = Join-Path $RepoRoot 'dist\selfupdate' }
$Set = [ordered]@{ publisher = $Publisher; base = '0.9.1'; next = '0.9.2'; reboot = '0.9.3'; broken = '0.9.4'; old = '0.9.0' }

. (Join-Path $PSScriptRoot '..\pin.ps1')
. (Join-Path $PSScriptRoot '..\sign.ps1')
. (Join-Path $PSScriptRoot 'bounded.ps1')
. (Join-Path $PSScriptRoot 'msi-reboot.ps1')

function Say($m) { Write-Host "selfupdate-build: $m" }
# Every failure is thrown, so that the secrets are deleted in one place.
function Stop-Build($m) { throw "FAILED: $m" }
function Get-Stem($version) { return (Join-Path $OutDir "cryobackup-agent-$version") }

# One native call; its exit code decides. $LASTEXITCODE is cleared first: a
# program that cannot be started leaves the previous one's.
function Invoke-Tool($what, $exe, $argList) {
    $global:LASTEXITCODE = $null
    try { $out = & $exe @argList } catch { Stop-Build "$what could not be started: $($_.Exception.Message)" }
    if ($LASTEXITCODE -ne 0) { Stop-Build "$what exited $LASTEXITCODE" }
    return $out
}

# build.ps1 for one version, bounded; $goflags only for the broken release.
function Invoke-ReleaseBuild($version, $goflags) {
    $env:CRYO_MSI_VERSION = $version
    $saved = $env:GOFLAGS
    if ($goflags) { $env:GOFLAGS = $goflags }
    $log = Join-Path $OutDir "build-$version.log"
    $r = Invoke-Bounded 'powershell.exe' "-NoProfile -ExecutionPolicy Bypass -File `"$RepoRoot\deploy\windows\build.ps1`"" $BuildLimit $log
    $env:GOFLAGS = $saved
    Get-Content -LiteralPath $log, "$log.err" -ErrorAction SilentlyContinue | ForEach-Object { Write-Host $_ }
    if ($r.TimedOut) { Stop-Build "HUNG: build.ps1 for $version did not end within $BuildLimit s" }
    if ($r.Code -ne 0) { Stop-Build "build.ps1 for $version exited $($r.Code) $($r.Error)" }
}

# cryo-release sign over an MSI that did not come from build.ps1 as it is.
function New-Manifest($version) {
    $stem = Get-Stem $version
    Remove-Item -LiteralPath "$stem.manifest.json", "$stem.manifest.sig" -Force -ErrorAction SilentlyContinue
    Invoke-Tool 'cryo-release sign' $Tool @('sign', '--key', $KeyFile, '--passphrase-file', $PassFile, '--msi', "$stem.msi", '--version', $version,
        '--restic-version', $pin.version, '--restic-sha256', $pin.exe_sha256) | ForEach-Object { Say $_ }
}

# ---- discovery ---------------------------------------------------------------
if ($env:GITHUB_ACTIONS -ne 'true' -and $env:CRYO_CI_DISPOSABLE -ne '1') { Say 'this script trusts a throwaway certificate on this machine: disposable CI machines only'; exit 1 }
$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Say 'must run elevated'; exit 1 }
$pin = Read-ResticPin (Join-Path $PSScriptRoot '..\restic.pin')
if (-not $pin) { Say 'the restic pin file is missing or incomplete'; exit 2 }
if (-not $env:CRYO_RESTIC_EXE) { Say 'CRYO_RESTIC_EXE is not set (run fetch-restic.ps1)'; exit 2 }
if ($OutDir -match '\s') { Say 'the output folder must have no blank in its path (GOFLAGS is split at blanks)'; exit 2 }

$secrets  = Join-Path ([IO.Path]::GetTempPath()) ('cryo-selfupdate-' + [guid]::NewGuid().ToString('N'))
$KeyFile  = Join-Path $secrets 'release.key'
$PassFile = Join-Path $secrets 'passphrase'
$Tool     = Join-Path $secrets 'cryo-release.exe'
$cert = $null
$keyName = $null
$code = 0
try {
    if (Test-Path -LiteralPath $OutDir) { Remove-Item -LiteralPath $OutDir -Recurse -Force -ErrorAction Stop }
    New-Item -ItemType Directory -Force -Path $OutDir, $secrets -ErrorAction Stop | Out-Null
    Push-Location $RepoRoot

    # ---- throwaway secrets ---------------------------------------------------
    Invoke-Tool 'go build cryo-release' 'go' @('build', '-trimpath', '-o', $Tool, './cmd/cryo-release')
    Invoke-Tool 'go build fakeconsole' 'go' @('build', '-o', (Join-Path $OutDir 'fakeconsole.exe'), './deploy/windows/ci/fakeconsole')
    [IO.File]::WriteAllText($PassFile, [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N'))
    $pub = "$(Invoke-Tool 'cryo-release keygen' $Tool @('keygen', '--out', $KeyFile, '--passphrase-file', $PassFile))".Trim()

    $cert = New-SelfSignedCertificate -Type CodeSigningCert -Subject "CN=$Publisher" -CertStoreLocation Cert:\CurrentUser\My `
        -KeyExportPolicy NonExportable -HashAlgorithm SHA256 -NotAfter (Get-Date).AddDays(2) -ErrorAction Stop
    # The private key's name, to see at the end that it is gone.
    $rsa = [Security.Cryptography.X509Certificates.RSACertificateExtensions]::GetRSAPrivateKey($cert)
    $keyName = $rsa.Key.KeyName
    $keyProvider = $rsa.Key.Provider
    $rsa.Dispose()
    if (-not $keyName) { Stop-Build 'the name of the throwaway signing key cannot be read, so its deletion could not be checked' }
    $public = New-Object Security.Cryptography.X509Certificates.X509Certificate2 (, $cert.RawData)     # without the private key
    foreach ($name in @('Root', 'TrustedPublisher')) {
        $store = New-Object Security.Cryptography.X509Certificates.X509Store $name, 'LocalMachine'
        $store.Open('ReadWrite')
        try { $store.Add($public) } finally { $store.Close() }
    }
    Say "throwaway certificate CN=$Publisher trusted on this machine (thumbprint $($cert.Thumbprint))"

    # ---- the releases, through build.ps1 ---------------------------------------
    $signer = Join-Path $PSScriptRoot 'sign-throwaway.ps1'
    $env:CRYO_CI_SIGN_THUMBPRINT      = $cert.Thumbprint
    $env:CRYO_SIGN_COMMAND            = $signer
    $env:CRYO_MSI_OUT                 = $OutDir
    $env:CRYO_RELEASE_PUBLIC_KEYS     = $pub
    $env:CRYO_RELEASE_PUBLISHER       = $Publisher
    $env:CRYO_RELEASE_KEY             = $KeyFile
    $env:CRYO_RELEASE_PASSPHRASE_FILE = $PassFile
    foreach ($v in @($Set.base, $Set.next, $Set.reboot)) { Invoke-ReleaseBuild $v $null }

    # The broken one: the same source plus never-checks-in.go.txt, compiled in with
    # an overlay (build.ps1's "go build" reads GOFLAGS); the tree is not touched.
    $overlay = Join-Path $OutDir 'overlay.json'
    $added = Join-Path $RepoRoot 'cmd\cryo-agent\never_checks_in.go'
    $json = @{ Replace = @{ $added = (Join-Path $PSScriptRoot 'never-checks-in.go.txt') } } | ConvertTo-Json
    [IO.File]::WriteAllText($overlay, $json)      # no byte order mark: go reads it as JSON
    Invoke-ReleaseBuild $Set.broken "-overlay=$overlay"

    # ---- two variants of finished MSIs -------------------------------------------
    # 3010: a ScheduleReboot row in the MSI, then signed again, MSI and manifest.
    $msi = "$(Get-Stem $Set.reboot).msi"
    Add-ScheduleReboot $msi
    if (-not @(Invoke-CryoSign $signer $msi)[-1]) { Stop-Build 'the MSI with ScheduleReboot could not be signed again' }
    New-Manifest $Set.reboot
    # The downgrade: refused before anything is downloaded, so the MSI's content
    # does not matter; the manifest and its signature are genuine.
    Copy-Item -LiteralPath "$(Get-Stem $Set.base).msi" -Destination "$(Get-Stem $Set.old).msi" -ErrorAction Stop
    New-Manifest $Set.old

    foreach ($v in @($Set.old, $Set.base, $Set.next, $Set.reboot, $Set.broken)) {
        $stem = Get-Stem $v
        Invoke-Tool "cryo-release verify $v" $Tool @('verify', '--pub', $pub, '--manifest', "$stem.manifest.json", '--sig', "$stem.manifest.sig", '--msi', "$stem.msi") | ForEach-Object { Say $_ }
    }
    [IO.File]::WriteAllText((Join-Path $OutDir 'set.json'), ($Set | ConvertTo-Json))
} catch {
    Say $_.Exception.Message
    $code = 4
} finally {
    # ---- scrub -----------------------------------------------------------------
    Pop-Location -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $secrets -Recurse -Force -ErrorAction SilentlyContinue
    if ($cert) {
        $entry = "Cert:\CurrentUser\My\$($cert.Thumbprint)"
        Remove-Item -LiteralPath $entry -DeleteKey -Force -ErrorAction SilentlyContinue
        try { $left = (Test-Path -LiteralPath $entry) -or ($keyName -and [Security.Cryptography.CngKey]::Exists($keyName, $keyProvider)) } catch { $left = $true; Say $_.Exception.Message }
        if ($left) { Say 'FAILED: the throwaway signing certificate or its private key could not be deleted'; $code = 4 }
    }
    if (Test-Path -LiteralPath $secrets) { Say 'FAILED: the folder with the throwaway keys could not be deleted'; $code = 4 }
}

# ---- report --------------------------------------------------------------------
if ($code -eq 0) { Say "done: 5 signed releases in $OutDir; the throwaway keys are deleted" }
exit $code
