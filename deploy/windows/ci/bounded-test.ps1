# bounded-test.ps1 - unit check of Invoke-Bounded (bounded.ps1).
#
#   powershell -NoProfile -ExecutionPolicy Bypass -File deploy\windows\ci\bounded-test.ps1
#
# Starts only powershell.exe, needs no elevation and installs nothing. smoke.ps1
# runs it first, so the CI MSI job runs it.
#
# Exit codes: 0 every case passed, 6 a case failed.

. (Join-Path $PSScriptRoot 'bounded.ps1')
$failed = 0
function Say($m) { Write-Host "bounded-test: $m" }
function Check($ok, $m) { if ($ok) { Say "ok: $m" } else { Say "FAIL: $m"; $script:failed++ } }

$ps  = Join-Path $PSHOME 'powershell.exe'
$tmp = Join-Path ([IO.Path]::GetTempPath()) ('cryo-bounded-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
    $r = Invoke-Bounded $ps '-NoProfile -Command "exit 7"' 60
    Check ($r.Code -eq 7 -and -not $r.TimedOut -and -not $r.Error) "the exit code comes back (7, got $($r.Code))"

    $out = Join-Path $tmp 'out.txt'
    $env:CRYO_BOUNDED_TEST = 'inherited'
    $r = Invoke-Bounded $ps '-NoProfile -Command "Write-Output $env:CRYO_BOUNDED_TEST; [Console]::Error.WriteLine(''oops''); exit 0"' 60 $out
    $env:CRYO_BOUNDED_TEST = $null
    Check ($r.Code -eq 0 -and (Get-Content -LiteralPath $out) -eq 'inherited') 'the environment is inherited and the output is in the file'
    Check ((Get-Content -LiteralPath "$out.err") -eq 'oops') 'the errors are in the .err file'

    # A hang: ended at the limit, output so far kept, the process gone, no exit code.
    $watch = [Diagnostics.Stopwatch]::StartNew()
    $r = Invoke-Bounded $ps '-NoProfile -Command "Write-Output $PID; Start-Sleep -Seconds 120"' 8 $out
    Check ($r.TimedOut -and $null -eq $r.Code -and $watch.Elapsed.TotalSeconds -lt 30) "a hang ends at its limit without an exit code ($([int]$watch.Elapsed.TotalSeconds) s)"
    $child = [int](Get-Content -LiteralPath $out | Select-Object -First 1)
    Check ($child -gt 0 -and -not (Get-Process -Id $child -ErrorAction SilentlyContinue)) 'the hung process was stopped and its output kept'

    # Only the started process counts: one it leaves behind is neither waited for nor stopped.
    $watch = [Diagnostics.Stopwatch]::StartNew()
    $r = Invoke-Bounded $ps '-NoProfile -Command "(Start-Process powershell.exe -PassThru -WindowStyle Hidden -ArgumentList ''-NoProfile -Command Start-Sleep 60'').Id"' 40 $out
    $left = [int](Get-Content -LiteralPath $out | Select-Object -First 1)
    $alive = Get-Process -Id $left -ErrorAction SilentlyContinue
    Check ($r.Code -eq 0 -and $watch.Elapsed.TotalSeconds -lt 40 -and $alive) 'a process it left behind is not waited for and not stopped'
    if ($alive) { $alive.Kill() }

    $r = Invoke-Bounded (Join-Path $tmp 'missing.exe') 'x' 5
    Check ($r.Error -and $null -eq $r.Code -and -not $r.TimedOut) 'a program that cannot be started is an error without an exit code'
} finally {
    Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
}

if ($failed -gt 0) { Say "$failed case(s) failed"; exit 6 }
Say 'all cases passed'
exit 0
