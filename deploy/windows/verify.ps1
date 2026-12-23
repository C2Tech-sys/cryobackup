# verify.ps1 - check a built CryoBackup agent MSI without installing it.
#
#   $env:CRYO_VERIFY_MSI = 'dist\windows\cryobackup-agent.msi'
#   $env:CRYO_VERIFY_SIGNED = '1'     # a signed release build; '0' or unset for an unsigned build
#   powershell -NoProfile -ExecutionPolicy Bypass -File deploy\windows\verify.ps1
#
# Runs after every build (build.ps1) and in CI. Needs no elevation: the files
# are taken out with an administrative extract (msiexec /a), nothing is
# installed. Checks:
#   - the package tables: fixed UpgradeCode, TOKEN and the configure action's
#     data hidden from the log, the configure action marked HideTarget;
#   - restic.exe in the package is byte-identical to the pinned upstream file;
#   - cryo-agent.exe in the package carries the same pin and runs;
#   - signatures: with CRYO_VERIFY_SIGNED=1 cryo-agent.exe and the MSI must be
#     Valid; restic.exe is never re-signed, so its signature is whatever
#     upstream shipped (it only has to match the pin);
#   - self-update trust anchors: with CRYO_RELEASE_PUBLIC_KEYS and
#     CRYO_RELEASE_PUBLISHER set (build.ps1's variables), cryo-agent.exe must
#     carry every key and the publisher;
#   - a signed release: when the MSI's folder holds <stem>.manifest.json or
#     <stem>.manifest.sig (stem = the MSI's name without .msi), both must be
#     there and "cryo-release verify --msi" must accept them with
#     CRYO_RELEASE_PUBLIC_KEYS, and the manifest's version and restic hash must
#     be the MSI's ProductVersion and the pin. cryo-release is built from this
#     checkout with go, or CRYO_VERIFY_RELEASE_TOOL names one.
# Exit codes: 0 verified, 2 bad input, 6 a check failed.

$Msi         = $env:CRYO_VERIFY_MSI
$WantSign    = ($env:CRYO_VERIFY_SIGNED -eq '1')
$ReleaseKeys = "$env:CRYO_RELEASE_PUBLIC_KEYS".Trim()
$Publisher   = "$env:CRYO_RELEASE_PUBLISHER".Trim()
$ReleaseTool = $env:CRYO_VERIFY_RELEASE_TOOL    # optional: a cryo-release.exe; default: built from this checkout

$UpgradeCode = '{04B03054-481B-47AA-A586-4F275F1D5A51}'
. (Join-Path $PSScriptRoot 'pin.ps1')

$script:failed = 0
function Say($m)  { Write-Host "verify: $m" }
function Bad($m)  { Write-Host "verify: FAIL: $m"; $script:failed++ }
function Good($m) { Write-Host "verify: ok: $m" }
# Every native call whose exit code decides ok or FAIL clears $LASTEXITCODE first
# and runs inside try/catch: a program that cannot be started is a
# non-terminating error here ('Continue') that leaves $LASTEXITCODE as the
# PREVIOUS program set it, so a stale 0 would print "ok" for a check that never
# ran. Cleared, it stays $null, which no "-eq 0" accepts.

# ---- discovery ---------------------------------------------------------------
$pin = Read-ResticPin (Join-Path $PSScriptRoot 'restic.pin')
if (-not $pin) { Say 'the restic pin file is missing or incomplete'; exit 2 }
if (-not $Msi -or -not (Test-Path -LiteralPath $Msi -PathType Leaf)) { Say 'CRYO_VERIFY_MSI does not name an MSI'; exit 2 }
$Msi = (Resolve-Path -LiteralPath $Msi).Path

# ---- package tables ----------------------------------------------------------
function Get-MsiRows($path, $sql) {
    $inst = New-Object -ComObject WindowsInstaller.Installer
    $db = $inst.GetType().InvokeMember('OpenDatabase', 'InvokeMethod', $null, $inst, @($path, 0))
    $view = $db.GetType().InvokeMember('OpenView', 'InvokeMethod', $null, $db, @($sql))
    $view.GetType().InvokeMember('Execute', 'InvokeMethod', $null, $view, $null) | Out-Null
    $rows = @()
    while ($true) {
        $rec = $view.GetType().InvokeMember('Fetch', 'InvokeMethod', $null, $view, $null)
        if ($null -eq $rec) { break }
        $n = $rec.GetType().InvokeMember('FieldCount', 'GetProperty', $null, $rec, $null)
        $row = @()
        for ($i = 1; $i -le $n; $i++) { $row += $rec.GetType().InvokeMember('StringData', 'GetProperty', $null, $rec, @($i)) }
        $rows += , $row
    }
    $view.GetType().InvokeMember('Close', 'InvokeMethod', $null, $view, $null) | Out-Null
    return , $rows
}
function Get-MsiProperty($path, $name) {
    $r = Get-MsiRows $path "SELECT ``Value`` FROM ``Property`` WHERE ``Property`` = '$name'"
    if ($r.Count -eq 0) { return $null }
    return $r[0][0]
}

$uc = Get-MsiProperty $Msi 'UpgradeCode'
if ($uc -eq $UpgradeCode) { Good "UpgradeCode $uc" } else { Bad "UpgradeCode is '$uc', must be $UpgradeCode" }
$pv = Get-MsiProperty $Msi 'ProductVersion'
Say "ProductVersion $pv"
$hidden = "$(Get-MsiProperty $Msi 'MsiHiddenProperties')".Split(';')
foreach ($p in @('TOKEN', 'CryoConfigure')) {
    if ($hidden -contains $p) { Good "$p is in MsiHiddenProperties" } else { Bad "$p is not in MsiHiddenProperties (its value would be logged)" }
}
$ca = Get-MsiRows $Msi "SELECT ``Type`` FROM ``CustomAction`` WHERE ``Action`` = 'CryoConfigure'"
if ($ca.Count -eq 1 -and (([int]$ca[0][0]) -band 0x2000)) { Good 'CryoConfigure is HideTarget' } else { Bad 'CryoConfigure is missing or not HideTarget (its data would be logged)' }

# The custom-action DLL lives in the Binary table, not among the files an
# administrative extract writes: read its stream out with the MSI API.
function Save-MsiBinary($path, $name, $out) {
    if (-not ('CryoMsiDb' -as [type])) {
        Add-Type -TypeDefinition @'
using System;
using System.IO;
using System.Runtime.InteropServices;
public static class CryoMsiDb {
    [DllImport("msi.dll", CharSet = CharSet.Unicode)] static extern uint MsiOpenDatabase(string path, IntPtr persist, out uint db);
    [DllImport("msi.dll", CharSet = CharSet.Unicode)] static extern uint MsiDatabaseOpenView(uint db, string query, out uint view);
    [DllImport("msi.dll")] static extern uint MsiViewExecute(uint view, uint record);
    [DllImport("msi.dll")] static extern uint MsiViewFetch(uint view, out uint record);
    [DllImport("msi.dll")] static extern uint MsiRecordReadStream(uint record, uint field, byte[] buf, ref uint size);
    [DllImport("msi.dll")] static extern uint MsiCloseHandle(uint h);
    public static bool Save(string msi, string name, string outFile) {
        uint db, view, rec;
        if (MsiOpenDatabase(msi, IntPtr.Zero, out db) != 0) return false;
        try {
            if (MsiDatabaseOpenView(db, "SELECT `Data` FROM `Binary` WHERE `Name` = '" + name.Replace("'", "") + "'", out view) != 0) return false;
            try {
                if (MsiViewExecute(view, 0) != 0 || MsiViewFetch(view, out rec) != 0) return false;
                try {
                    using (var f = File.Create(outFile)) {
                        var buf = new byte[65536];
                        while (true) {
                            uint n = (uint)buf.Length;
                            if (MsiRecordReadStream(rec, 1, buf, ref n) != 0) return false;
                            if (n == 0) break;
                            f.Write(buf, 0, (int)n);
                        }
                    }
                    return true;
                } finally { MsiCloseHandle(rec); }
            } finally { MsiCloseHandle(view); }
        } finally { MsiCloseHandle(db); }
    }
}
'@
    }
    return [CryoMsiDb]::Save($path, $name, $out)
}

# ---- files -------------------------------------------------------------------
$tmp = Join-Path ([IO.Path]::GetTempPath()) ('cryo-verify-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
    $log = Join-Path $tmp 'admin.log'
    $p = Start-Process -FilePath msiexec.exe -ArgumentList @('/a', "`"$Msi`"", '/qn', "TARGETDIR=`"$tmp\image`"", '/l*v', "`"$log`"") -Wait -PassThru
    if ($p.ExitCode -ne 0) {
        Bad "administrative extract exited $($p.ExitCode) (log: $log)"
    } else {
        $agent = Get-ChildItem -LiteralPath "$tmp\image" -Recurse -Filter 'cryo-agent.exe' | Select-Object -First 1
        $restic = Get-ChildItem -LiteralPath "$tmp\image" -Recurse -Filter 'restic.exe' | Select-Object -First 1
        if (-not $agent -or -not $restic) {
            Bad 'cryo-agent.exe or restic.exe is not in the package'
        } else {
            if ($agent.Directory.Name -ne 'CryoBackup' -or $restic.DirectoryName -ne $agent.DirectoryName) {
                Bad "the binaries are not both in a CryoBackup folder ($($agent.DirectoryName), $($restic.DirectoryName))"
            }
            $h = Get-Sha256 $restic.FullName
            if ($h -eq $pin.exe_sha256) { Good "restic.exe is byte-identical to restic $($pin.version) upstream ($h)" }
            else { Bad "restic.exe in the package is $h, the pin is $($pin.exe_sha256)" }

            $bytes = [IO.File]::ReadAllBytes($agent.FullName)
            $text = [Text.Encoding]::ASCII.GetString($bytes)
            if ($text.Contains($pin.exe_sha256)) { Good 'cryo-agent.exe carries the restic pin' }
            else { Bad 'cryo-agent.exe does not carry the restic pin (PinnedResticSHA256 ldflag missing)' }
            # The trust anchors are -X strings, stored as their bytes; Latin-1 maps
            # every byte to one character, so a non-ASCII publisher is found too.
            if ($ReleaseKeys -or $Publisher) {
                $raw = [Text.Encoding]::GetEncoding(28591).GetString($bytes)
                $want = @($ReleaseKeys.Split(',') | ForEach-Object { $_.Trim() } | Where-Object { $_ })
                if ($Publisher) { $want += [Text.Encoding]::GetEncoding(28591).GetString([Text.Encoding]::UTF8.GetBytes($Publisher)) }
                $missing = @($want | Where-Object { -not $raw.Contains($_) })
                if ($missing.Count -eq 0) { Good "cryo-agent.exe carries the self-update trust anchors ($($want.Count - [int][bool]$Publisher) key(s) and the publisher)" }
                else { Bad "cryo-agent.exe does not carry $($missing.Count) of the self-update trust anchors set in CRYO_RELEASE_PUBLIC_KEYS / CRYO_RELEASE_PUBLISHER" }
            }
            $ver = $null; $global:LASTEXITCODE = $null
            try { $ver = & $agent.FullName version } catch { $ver = "could not be started: $($_.Exception.Message)" }
            if ($LASTEXITCODE -eq 0 -and "$ver" -like 'cryo-agent *') { Good "cryo-agent.exe runs: $ver" } else { Bad "cryo-agent.exe version failed: $ver" }

            $dll = Join-Path $tmp 'cryoca.dll'
            if (Save-MsiBinary $Msi 'CryoCA' $dll) { Good 'cryoca.dll read from the Binary table' } else { Bad 'cryoca.dll could not be read from the Binary table' }
            $sa = Get-AuthenticodeSignature -LiteralPath $agent.FullName
            $sm = Get-AuthenticodeSignature -LiteralPath $Msi
            $sr = Get-AuthenticodeSignature -LiteralPath $restic.FullName
            $sd = $null; if (Test-Path -LiteralPath $dll) { $sd = Get-AuthenticodeSignature -LiteralPath $dll }
            if ($WantSign) {
                if ($sa.Status -eq 'Valid') { Good "cryo-agent.exe signature Valid ($($sa.SignerCertificate.Subject))" } else { Bad "cryo-agent.exe signature is $($sa.Status)" }
                if ($sd -and $sd.Status -eq 'Valid') { Good "cryoca.dll (as packed) signature Valid ($($sd.SignerCertificate.Subject))" } else { Bad "cryoca.dll (as packed) signature is $(if ($sd) { $sd.Status } else { 'missing' })" }
                if ($sm.Status -eq 'Valid') { Good "MSI signature Valid ($($sm.SignerCertificate.Subject))" } else { Bad "MSI signature is $($sm.Status)" }
                if ($sr.Status -eq 'Valid' -and $sa.Status -eq 'Valid' -and $sr.SignerCertificate.Thumbprint -eq $sa.SignerCertificate.Thumbprint) {
                    Bad 'restic.exe carries our signature: it must never be re-signed'
                }
            } else {
                Say "unsigned build: cryo-agent.exe $($sa.Status), cryoca.dll $(if ($sd) { $sd.Status } else { 'missing' }), MSI $($sm.Status) (expected NotSigned)"
                if ($sa.Status -eq 'Valid' -or $sm.Status -eq 'Valid') { Say 'note: a signature is present although signing was not requested' }
            }
            Say "restic.exe signature as shipped upstream: $($sr.Status)"
        }
    }
} finally {
    if ($script:failed -eq 0) { Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue }
    else { Say "extract kept for inspection: $tmp" }
}

# ---- signed release (manifest and signature beside the MSI) ------------------
$stem = [IO.Path]::GetFileNameWithoutExtension($Msi)
$manifest  = Join-Path (Split-Path -Parent $Msi) "$stem.manifest.json"
$signature = Join-Path (Split-Path -Parent $Msi) "$stem.manifest.sig"
$hasMan = Test-Path -LiteralPath $manifest -PathType Leaf
$hasSig = Test-Path -LiteralPath $signature -PathType Leaf
if (-not $hasMan -and -not $hasSig) {
    Say "no release manifest beside the MSI ($stem.manifest.json): not a signed release"
} elseif (-not ($hasMan -and $hasSig)) {
    Bad "only one of $stem.manifest.json and $stem.manifest.sig is beside the MSI: a release needs both (sign it again)"
} elseif (-not $ReleaseKeys) {
    Bad 'a release manifest is beside the MSI but CRYO_RELEASE_PUBLIC_KEYS is not set: it cannot be checked'
} else {
    $toolDir = $null
    if ($ReleaseTool) {
        # A named tool must be an existing file; it is used by its full path.
        if (Test-Path -LiteralPath $ReleaseTool -PathType Leaf) {
            $ReleaseTool = (Resolve-Path -LiteralPath $ReleaseTool).Path
        } else {
            Bad "CRYO_VERIFY_RELEASE_TOOL does not name a file: the release manifest was NOT checked"
            $ReleaseTool = $null
        }
    } else {
        $toolDir = Join-Path ([IO.Path]::GetTempPath()) ('cryo-verify-tool-' + [guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Path $toolDir | Out-Null
        $ReleaseTool = Join-Path $toolDir 'cryo-release.exe'
        $saved = @{ GOOS = $env:GOOS; GOARCH = $env:GOARCH }
        $env:GOOS = $null; $env:GOARCH = $null
        Push-Location (Join-Path $PSScriptRoot '..\..')
        $global:LASTEXITCODE = $null
        try { & go build -trimpath -o $ReleaseTool ./cmd/cryo-release }
        catch { Write-Host "verify: go could not be started: $($_.Exception.Message)" }
        finally { Pop-Location; $env:GOOS = $saved.GOOS; $env:GOARCH = $saved.GOARCH }
        if ($LASTEXITCODE -ne 0 -or -not (Test-Path -LiteralPath $ReleaseTool -PathType Leaf)) { $ReleaseTool = $null; Bad 'cryo-release could not be built to check the release (go build ./cmd/cryo-release)' }
    }
    try {
        if ($ReleaseTool) {
            $global:LASTEXITCODE = $null
            $launch = $null
            try { & $ReleaseTool verify --pub $ReleaseKeys --manifest $manifest --sig $signature --msi $Msi } catch { $launch = $_.Exception.Message }
            if ($launch -or $null -eq $LASTEXITCODE) { Bad "cryo-release could not be started ($ReleaseTool): the release manifest was NOT checked$(if ($launch) { " ($launch)" })" }
            elseif ($LASTEXITCODE -eq 0) { Good "the release manifest and signature verify against CRYO_RELEASE_PUBLIC_KEYS and match the MSI" }
            else { Bad "the release manifest or signature does not verify, or does not match the MSI (cryo-release exit $LASTEXITCODE)" }
            try {
                $m = [IO.File]::ReadAllText($manifest) | ConvertFrom-Json
                if ("$($m.version)" -eq "$pv") { Good "the manifest's version $($m.version) is the MSI's ProductVersion" }
                else { Bad "the manifest's version $($m.version) is not the MSI's ProductVersion $pv (the new agent would never confirm itself)" }
                if ("$($m.restic_sha256)" -eq $pin.exe_sha256) { Good 'the manifest names the pinned restic' }
                else { Bad "the manifest's restic_sha256 is not the pin's ($($pin.exe_sha256))" }
            } catch { Bad "the release manifest is not readable JSON: $($_.Exception.Message)" }
        }
    } finally {
        if ($toolDir) { Remove-Item -LiteralPath $toolDir -Recurse -Force -ErrorAction SilentlyContinue }
    }
}

# ---- report ------------------------------------------------------------------
if ($script:failed -gt 0) { Say "$($script:failed) check(s) failed"; exit 6 }
Say 'all checks passed'
exit 0
