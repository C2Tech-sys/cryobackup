# clock.ps1 - set the machine's clock for a moment and put it back; dot-sourced by
# selfupdate.ps1 (its header says why). Disposable CI machines only.
#
# The time service would correct the clock at once, so it is stopped meanwhile. The
# real time is kept by a Stopwatch, which a change of the clock does not affect,
# so Restore-ScenarioClock needs no network.

$script:clockReal  = $null     # the real UTC time when the Stopwatch started; $null: the clock is untouched
$script:clockWatch = $null
$script:clockTimeService = $false

function Set-ScenarioClock($utc) {
    if ($null -eq $script:clockReal) {
        $svc = Get-Service -Name w32time -ErrorAction SilentlyContinue
        if ($svc -and $svc.Status -eq 'Running') {
            Stop-Service -Name w32time -Force -NoWait -ErrorAction Stop
            $svc.WaitForStatus('Stopped', [TimeSpan]::FromSeconds(20))
            $script:clockTimeService = $true
        }
        $script:clockReal  = [DateTime]::UtcNow
        $script:clockWatch = [Diagnostics.Stopwatch]::StartNew()
    }
    Set-Date -Date $utc.ToLocalTime() -ErrorAction Stop | Out-Null
}

# Harmless when the clock was not set.
function Restore-ScenarioClock {
    if ($null -eq $script:clockReal) { return }
    Set-Date -Date ($script:clockReal + $script:clockWatch.Elapsed).ToLocalTime() -ErrorAction Stop | Out-Null
    $script:clockReal = $null
    if ($script:clockTimeService) { $script:clockTimeService = $false; Start-Service -Name w32time -ErrorAction SilentlyContinue }
}
