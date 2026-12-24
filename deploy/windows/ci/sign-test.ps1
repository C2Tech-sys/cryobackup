# sign-test.ps1 - unit check of Invoke-CryoSign (sign.ps1).
#
#   powershell -NoProfile -ExecutionPolicy Bypass -File deploy\windows\ci\sign-test.ps1
#
# Its "signing commands" are scripts that sign nothing, so it needs no
# certificate and no elevation. smoke.ps1 runs it, so the CI MSI job does.
#
# Exit codes: 0 every case passed, 6 a case failed.

. (Join-Path $PSScriptRoot '..\sign.ps1')
$failed = 0
function Say($m) { Write-Host "sign-test: $m" }

# Test-Sign checks the answer as build.ps1 uses it ("if (-not (Invoke-CryoSign ...))")
# and that it is one value: a signer's own output in it made a failure read as true.
function Test-Sign($want, $command, $file, $m) {
    try { $r = @(Invoke-CryoSign $command $file) } catch { $r = @("threw: $($_.Exception.Message)") }
    if ($r.Count -eq 1 -and $r[0] -is [bool] -and $r[0] -eq $want) { Say "ok: $m" }
    else { Say "FAIL: $m ($($r.Count) value(s): $($r -join ' / '))"; $script:failed++ }
}

$tmp = Join-Path ([IO.Path]::GetTempPath()) ('cryo-sign-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
    $prints = Join-Path $tmp 'prints.ps1'
    $fails  = Join-Path $tmp 'fails.ps1'
    $native = Join-Path $tmp 'fails.cmd'
    Set-Content -LiteralPath $prints -Value 'Write-Output "Successfully signed"; exit 0'
    Set-Content -LiteralPath $fails -Value 'Write-Output "Submitting digest"; exit 1'
    Set-Content -LiteralPath $native -Value '@echo Submitting digest& @exit /b 1'
    $unsigned = Join-Path $tmp 'unsigned.dll'
    Set-Content -LiteralPath $unsigned -Value 'not signed'
    # Any file Windows calls validly signed; it is only read.
    $signed = Join-Path $PSHOME 'powershell.exe'
    # A validly signed file under restic's name: only the refusal can make this one a failure.
    $restic = Join-Path $tmp 'restic.exe'
    Copy-Item -LiteralPath $signed -Destination $restic
    if ((Get-AuthenticodeSignature -LiteralPath $restic).Status -ne 'Valid') { Say 'FAIL: the copy named restic.exe is not validly signed, so its case proves nothing'; $failed++ }

    Test-Sign $true  $prints $signed 'a signer that prints and succeeds, on a validly signed file, is a success'
    Test-Sign $false $fails $signed 'a script signer that prints and fails is a failure'
    Test-Sign $false $native $signed 'a program signer that prints and fails is a failure'
    Test-Sign $false $prints $unsigned 'a signer that says it succeeded but left the file unsigned is a failure'
    & cmd.exe /d /c 'exit 0'      # leaves $LASTEXITCODE 0, which a signer that never ran must not inherit
    Test-Sign $false (Join-Path $tmp 'missing.exe') $signed 'a signer that cannot be started is a failure'
    Test-Sign $false $prints $restic 'restic.exe is refused'
} finally {
    Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
}

if ($failed -gt 0) { Say "$failed case(s) failed"; exit 6 }
Say 'all cases passed'
exit 0
