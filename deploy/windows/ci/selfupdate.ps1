# selfupdate.ps1 - the agent's self-update with real installs (CI, ADR 0041).
#
# An installed agent service, a fake console on loopback, Windows Installer, Task
# Scheduler and the service manager; everything the product does, it does itself.
#
#   $env:CRYO_SELFUPDATE_DIR       output of selfupdate-build.ps1, built on this machine
#   $env:CRYO_SELFUPDATE_SCENARIO  update or rollback
#   $env:CRYO_SELFUPDATE_LOGS      folder for the logs (uploaded by CI)
#
#   update    0.9.1 refuses a manifest with a bad signature, an MSI with a wrong
#             hash and a downgrade; then updates to 0.9.2, and from there to 0.9.3,
#             whose MSI ends with exit code 3010.
#   rollback  0.9.1 updates to 0.9.4, which never checks in; the guard puts 0.9.1
#             back at its deadline.
#
# Needs an elevated, disposable Windows machine with no CryoBackup on it. It
# installs services and tasks, and the rollback scenario SETS THE CLOCK: the guard
# acts 30 minutes after the hand-off, nothing in the product shortens that, and
# 30 minutes of a Windows runner on every push are not worth waiting out. The
# clock goes to shortly before the deadline, for the few seconds until the guard
# has begun, and is then put back. Nothing the product reads is edited: the
# record, the deadline in it, the task and its trigger are the agent's own, and
# Task Scheduler starts the guard at the time the agent registered.
#
# At its end, also after a failed check, a scenario uninstalls and deletes what it
# installed, so that the other one can run on the same machine.
#
# Every wait has its own limit, and all of them together $Budget: the script ends
# by itself, naming the step, well inside the CI step's timeout.
#
# Exit codes: 0 every check passed, 1 not elevated or the machine is not clean,
# 2 bad input, 6 a check failed or a step ran out of its time.

$Dir      = $env:CRYO_SELFUPDATE_DIR
$Scenario = $env:CRYO_SELFUPDATE_SCENARIO
$Logs     = $env:CRYO_SELFUPDATE_LOGS

$Budget       = 480    # seconds for the scenario; the clean-up after it has $CleanLimit
$CleanLimit   = 90
$MsiLimit     = 120
$WrapperLimit = 180
$ReportLimit  = 90     # the agent's answer to an update_agent command
$InstallLimit = 150    # download, checks, hand-off and msiexec
$ToolLimit    = 30     # sc.exe, schtasks.exe, cryo-agent status

$ServiceName = 'CryoBackup'
$UpgradeCode = '{04B03054-481B-47AA-A586-4F275F1D5A51}'
$DeviceId    = '01JB0000000000000000000M51'
$StateDir    = Join-Path $env:ProgramData 'CryoBackup'
$UpdateDir   = Join-Path $StateDir 'update'
$AgentExe    = Join-Path $env:ProgramFiles 'CryoBackup\cryo-agent.exe'
$Sentinel    = Join-Path $StateDir 'selfupdate-sentinel.txt'
$TaskLog     = Join-Path $StateDir 'logs\update-tasks.log'
$InstallTask = 'CryoBackup Update'
$GuardTask   = 'CryoBackup Update Guard'
$ConsolePort = 18080
$ConsoleUrl  = "http://127.0.0.1:$ConsolePort"
$Wrapper     = Join-Path $PSScriptRoot '..\rmm\install-cryobackup.ps1'

. (Join-Path $PSScriptRoot '..\pin.ps1')
. (Join-Path $PSScriptRoot 'bounded.ps1')
. (Join-Path $PSScriptRoot 'clock.ps1')
$script:failed = 0
$script:watch  = [Diagnostics.Stopwatch]::StartNew()     # not the clock, which this script sets
function Say($m)  { Write-Host "selfupdate: [$([int]$script:watch.Elapsed.TotalSeconds) s] $m" }
function Bad($m)  { Say "FAIL: $m"; $script:failed++ }
function Check($ok, $m) { if ($ok) { Say "ok: $m" } else { Bad $m } }
# A check without which the following steps mean nothing: it ends the scenario.
function Assert-Step($ok, $m) { Check $ok $m; if (-not $ok) { throw 'stop' } }
# What is left of a step's own limit and the budget, in seconds (at least 1).
function Get-Limit($seconds) { return [Math]::Max(1, [Math]::Min($seconds, $Budget - $script:watch.Elapsed.TotalSeconds)) }

# Wait-Until polls $cond until it is true; else the step is named and the scenario ends.
function Wait-Until($what, $seconds, $cond) {
    $limit = Get-Limit $seconds
    $w = [Diagnostics.Stopwatch]::StartNew()
    while ($true) {
        if (& $cond) { Say "ok: $what"; return }
        if ($w.Elapsed.TotalSeconds -ge $limit) { break }
        Start-Sleep -Milliseconds 500
    }
    Bad "TIMEOUT: $what - not within $([int]$limit) s"
    throw 'stop'
}

# One console tool with its limit; its output lines. One that hangs, or cannot be
# run, ends the scenario and is named.
function Get-ToolOutput($step, $file, $argLine, $seconds) {
    $r = Invoke-BoundedOutput $file $argLine $seconds
    if ($r.TimedOut -or $null -eq $r.Code) {
        if ($r.TimedOut) { Bad "HUNG: $step did not end within $([int]$seconds) s; the process this script started was stopped" }
        else { Bad "$step could not be run: $($r.Error)" }
        Save-HangFacts (Join-Path $Logs 'hang-facts.txt')
        throw 'stop'
    }
    return $r.Out
}

# ---- the fake console ----------------------------------------------------------
function Get-Console { return Invoke-RestMethod -UseBasicParsing -TimeoutSec 10 -Uri "$ConsoleUrl/ci/state" }
function Send-Console($path) { Invoke-RestMethod -UseBasicParsing -TimeoutSec 10 -Method Post -Uri "$ConsoleUrl/ci/$path" | Out-Null }
function Get-LastSeq { $r = @((Get-Console).reports); if ($r.Count -gt 0) { return $r[-1].seq } return 0 }

# Wait-Report waits for a report after $after that says $version is $state (and
# $reason). It asks for a check-in every 5 seconds: the heartbeat's own minute is
# not what is tested here. Another final state ends the wait at once.
function Wait-Report($after, $agent, $version, $state, $reason, $seconds) {
    $want = "$agent reports $version as $state $reason".Trim()
    $limit = Get-Limit $seconds
    $w = [Diagnostics.Stopwatch]::StartNew()
    $nextAsk = 0
    $seen = @()
    while ($w.Elapsed.TotalSeconds -lt $limit) {
        $c = Get-Console
        $new = @($c.reports | Where-Object { $_.seq -gt $after -and $_.update })
        $seen = @($new | ForEach-Object { "$($_.agent_version): $($_.update.target_version) $($_.update.state) $($_.update.reason)".Trim() })
        foreach ($r in $new) {
            $u = $r.update
            if ($r.agent_version -eq $agent -and $u.target_version -eq $version -and $u.state -eq $state -and "$($u.reason)" -eq $reason) { Say "ok: $want"; return }
            if ($u.state -in 'failed', 'updated', 'rolled_back') { Bad "$want; reported instead: $($seen -join '; ')"; throw 'stop' }
        }
        if ($w.Elapsed.TotalSeconds -ge $nextAsk -and $c.pending -eq 0) { Send-Console 'command?type=check_in'; $nextAsk = $w.Elapsed.TotalSeconds + 5 }
        Start-Sleep -Milliseconds 500
    }
    Bad "TIMEOUT: $want - not within $([int]$limit) s; reported: $($seen -join '; ')"
    throw 'stop'
}

# ---- the machine -----------------------------------------------------------------
function Get-Svc { return Get-Service -Name $ServiceName -ErrorAction SilentlyContinue }
function Test-Running { $s = Get-Svc; return [bool]($s -and $s.Status -eq 'Running') }
function Get-SvcPid { return [int](Get-CimInstance -ClassName Win32_Service -Filter "Name='$ServiceName'" -OperationTimeoutSec 20 -ErrorAction SilentlyContinue).ProcessId }
function Get-Products {
    $inst = New-Object -ComObject WindowsInstaller.Installer
    $out = @()
    foreach ($pc in $inst.GetType().InvokeMember('RelatedProducts', 'GetProperty', $null, $inst, @($UpgradeCode))) {
        $out += [pscustomobject]@{ Code = $pc; Version = $inst.GetType().InvokeMember('ProductInfo', 'GetProperty', $null, $inst, @($pc, 'VersionString')) }
    }
    return , $out
}
function Test-Installed($version) { $p = Get-Products; return ($p.Count -eq 1 -and $p[0].Version -eq $version) }
function Get-InstalledText { $p = Get-Products; return "have: $(@($p | ForEach-Object { $_.Version }) -join ', ')" }
# The settings the MSI and the agent put on the service, to compare before and after.
function Get-ServiceConfig {
    $pre = (Get-ItemProperty -LiteralPath "HKLM:\SYSTEM\CurrentControlSet\Services\$ServiceName" -Name PreshutdownTimeout -ErrorAction SilentlyContinue).PreshutdownTimeout
    $qc = @(Get-ToolOutput 'sc.exe qc' 'sc.exe' "qc $ServiceName" (Get-Limit $ToolLimit))
    $qf = @(Get-ToolOutput 'sc.exe qfailure' 'sc.exe' "qfailure $ServiceName" (Get-Limit $ToolLimit))
    return ($qc + $qf + "preshutdown $pre") -join "`n"
}
function Get-Sha($path) { if (Test-Path -LiteralPath $path) { return Get-Sha256 $path } return '' }
function Get-ReleaseMsi($version) { return (Join-Path $Dir "cryobackup-agent-$version.msi") }

# update\handoff.json, or $null. Opened with every sharing mode, so that reading it
# never holds up the agent's atomic replace of it. $null also when it cannot be read
# just now: Test-HandoffFile says whether there is one.
function Get-Handoff {
    try {
        $f = New-Object IO.FileStream (Join-Path $UpdateDir 'handoff.json'), 'Open', 'Read', 'ReadWrite, Delete'
        try { return (New-Object IO.StreamReader $f).ReadToEnd() | ConvertFrom-Json } finally { $f.Dispose() }
    } catch { return $null }
}
function Test-HandoffFile { return (Test-Path -LiteralPath (Join-Path $UpdateDir 'handoff.json')) }
function ConvertTo-Utc($text) { return [DateTimeOffset]::Parse($text, [Globalization.CultureInfo]::InvariantCulture).UtcDateTime }
function Test-LogHas($path, $text) { return [bool](Select-String -LiteralPath $path -SimpleMatch $text -Quiet -ErrorAction SilentlyContinue) }

# A registered task of the root folder, or $null when there is none. Any other
# error is thrown: a Task Scheduler that does not answer must not pass as "no task".
function Get-UpdateTask($name) {
    $s = New-Object -ComObject Schedule.Service
    $s.Connect()
    $root = $s.GetFolder('\')
    try { return $root.GetTask($name) } catch {
        if ($_.Exception.GetBaseException().HResult -eq -2147024894) { return $null }    # 0x80070002, not found
        throw
    }
}

# Exactly one MSI is update\current's rollback copy, and it is $version's.
function Test-RollbackCopy($version) {
    $m = @(Get-ChildItem -LiteralPath (Join-Path $UpdateDir 'current') -Filter '*.msi' -File -ErrorAction SilentlyContinue)
    return ($m.Count -eq 1 -and (Get-Sha $m[0].FullName) -eq (Get-Sha (Get-ReleaseMsi $version)))
}

function Invoke-Msi($name, $msiArgs, $seconds) {
    $r = Invoke-Bounded 'msiexec.exe' "$msiArgs /qn /norestart /l*v `"$(Join-Path $Logs "$name.log")`"" $seconds
    if ($r.TimedOut) { Bad "HUNG: $name (msiexec) did not end within $([int]$seconds) s; the process this script started was stopped"; Save-HangFacts (Join-Path $Logs 'hang-facts.txt'); throw 'stop' }
    if ($null -eq $r.Code) { Bad "$name (msiexec) could not be run: $($r.Error)"; throw 'stop' }
    Say "$name -> msiexec exit $($r.Code)"
    return $r.Code
}

# ---- steps both scenarios share ----------------------------------------------------
# The first self-updating agent arrives through the RMM wrapper, which also places
# the first rollback copy.
function Install-Base {
    $env:CRYO_MSI_PATH = Get-ReleaseMsi $Set.base
    $env:CRYO_MSI_PUBLISHER = $Set.publisher
    $env:CRYO_SERVER = $ConsoleUrl
    $env:CRYO_ENROLL_TOKEN = $EnrollToken
    $env:CRYO_INSECURE_LAB = '1'          # plain http to the fake console; the MSI is signed
    $env:CRYO_MSI_LOG = Join-Path $Logs 'install-base.log'
    $file = Join-Path $Logs 'install-base.out'
    $r = Invoke-Bounded 'powershell.exe' "-NoProfile -ExecutionPolicy Bypass -File `"$Wrapper`"" (Get-Limit $WrapperLimit) $file
    foreach ($n in 'PATH', 'PUBLISHER', 'LOG') { Remove-Item "Env:CRYO_MSI_$n" }
    foreach ($n in 'SERVER', 'ENROLL_TOKEN', 'INSECURE_LAB') { Remove-Item "Env:CRYO_$n" }
    Get-Content -LiteralPath $file, "$file.err" -ErrorAction SilentlyContinue | ForEach-Object { Say "wrapper: $_" }
    if ($r.TimedOut) { Save-HangFacts (Join-Path $Logs 'hang-facts.txt') }
    Assert-Step ($r.Code -eq 0) "the RMM wrapper installs and enrolls $($Set.base) (exit $($r.Code)$(if ($r.TimedOut) { ', HUNG and stopped' }))"
    Assert-Step (Test-Installed $Set.base) "$($Set.base) is installed ($(Get-InstalledText))"
    Assert-Step (Test-RollbackCopy $Set.base) "update\current holds the $($Set.base) MSI, the rollback copy"
    Wait-Until "the $($Set.base) service checks in" 60 { (Test-Running) -and (Get-Console).heartbeats.($Set.base) -gt 0 }
    Set-Content -LiteralPath $Sentinel -Value 'kept by the self-update'
}

function Send-Update($version) { Send-Console "command?type=update_agent&version=$version" }

# The hand-off has reached $phase: the record names the versions and the installer's
# result, both tasks are registered as SYSTEM, the way back is there.
function Wait-Installed($from, $to, $exit) {
    Wait-Until "$to is installed by the update task and waits for its first check-in" $InstallLimit {
        $h = Get-Handoff
        if ($h -and $h.phase -in 'install_failed', 'rolling_back', 'rolled_back', 'guard_failed') { Bad "the hand-off is in phase $($h.phase), msiexec exit $($h.install_exit_code)"; throw 'stop' }
        $h -and $h.to -eq $to -and $h.phase -eq 'installed'
    }
    $h = Get-Handoff
    Check ($h.from -eq $from -and $h.install_exit_code -eq $exit) "the record says $($h.from) -> $($h.to), msiexec exit $($h.install_exit_code) (expected $from, $exit)"
    Assert-Step (Test-Installed $to) "exactly one product is registered, $to ($(Get-InstalledText))"
    Wait-Until "the $to service runs" 30 { Test-Running }      # the MSI starts it and does not wait
    Check (Test-LogHas (Join-Path $StateDir "logs\update-install-$to.log") 'UserSID = S-1-5-18') "the $InstallTask task ran msiexec as SYSTEM (its log says so)"
    Check (Test-RollbackCopy $from) "update\current still holds the $from MSI, the way back"
    return $h
}

function Test-GuardTask($h) {
    $t = Get-UpdateTask $GuardTask
    Assert-Step ([bool]$t) "the task '$GuardTask' is registered"
    $x = ([xml]$t.Xml).Task
    $p = $x.Principals.Principal
    Check ($p.UserId -in 'S-1-5-18', 'SYSTEM', 'NT AUTHORITY\SYSTEM' -and $p.RunLevel -eq 'HighestAvailable') "the guard task runs as SYSTEM ($($p.UserId), $($p.RunLevel))"
    Check ($x.Actions.Exec.Command -eq (Join-Path $UpdateDir 'guard\cryo-agent-guard.exe') -and $x.Actions.Exec.Arguments -match "^update-guard .*--handoff $($h.id)$") 'the guard task runs the copy of the old agent for this hand-off'
    $tt = $x.Triggers.TimeTrigger
    $min = ((ConvertTo-Utc $h.deadline) - (ConvertTo-Utc $h.handoff_at)).TotalMinutes
    Check ($min -eq 30 -and (ConvertTo-Utc $tt.StartBoundary) -eq (ConvertTo-Utc $h.deadline)) "its trigger is the record's deadline, $min minutes after the hand-off ($($tt.StartBoundary))"
    Check ($tt.Repetition.Interval -eq 'PT10M' -and $null -ne $x.Triggers.BootTrigger) 'it repeats every 10 minutes and also runs at boot'
}

# The update has ended: no record, no tasks, no guard copy.
function Wait-HandoffGone($what) {
    Wait-Until "$what - the hand-off record and both tasks are gone" 60 {
        -not (Test-HandoffFile) -and -not (Get-UpdateTask $InstallTask) -and -not (Get-UpdateTask $GuardTask)
    }
}

function Test-DeviceKept($label, $config) {
    $st = ''
    if (Test-Path -LiteralPath $AgentExe) { $st = @(Get-ToolOutput 'cryo-agent status' $AgentExe 'status' (Get-Limit $ToolLimit)) -join "`n" }
    Check ($st -match 'enrolled:\s+yes' -and $st.Contains($DeviceId)) "$label - the device is still enrolled as itself"
    Check ((Get-Console).enrolls -eq 1) "$label - it did not enroll again"
    Check (Test-Path -LiteralPath $Sentinel) "$label - the state directory is kept"
    $now = Get-ServiceConfig
    Check ($now -eq $config) "$label - the service configuration is unchanged"
    if ($now -ne $config) { Say "before:`n$config`nafter:`n$now" }
}

# ---- scenario: update ----------------------------------------------------------------
function Test-Refusal($what, $offer, $version, $reason) {
    $before = Get-Console
    $svcPid = Get-SvcPid
    $seq = Get-LastSeq
    Send-Console "offer?$offer"
    Send-Update $version
    Wait-Report $seq $Set.base $version 'failed' $reason $ReportLimit
    Check (Test-Installed $Set.base) "$what - $($Set.base) is still the installed version ($(Get-InstalledText))"
    Check ($svcPid -gt 0 -and (Get-SvcPid) -eq $svcPid) "$what - the service was not restarted"
    Check (-not (Test-HandoffFile) -and -not (Get-UpdateTask $InstallTask) -and -not (Get-UpdateTask $GuardTask)) "$what - nothing was handed to Windows Installer"
    Check (@(Get-ChildItem -LiteralPath (Join-Path $UpdateDir 'staging') -File -ErrorAction SilentlyContinue).Count -eq 0) "$what - nothing is left in update\staging"
    return (@((Get-Console).downloads).Count - @($before.downloads).Count)
}

function Invoke-UpdateScenario {
    Install-Base
    $config = Get-ServiceConfig

    # The order matters for the first: the agent reports an unverified offer only
    # while it has nothing else to report.
    $n = Test-Refusal 'bad signature' "version=$($Set.next)&tamper=manifest" $Set.next 'signature_invalid'
    Check ($n -eq 0) "bad signature - nothing was downloaded ($n)"
    $n = Test-Refusal 'wrong hash' "version=$($Set.next)&tamper=artifact" $Set.next 'hash_mismatch'
    Check ($n -eq 1) "wrong hash - the MSI was downloaded and thrown away ($n download)"
    $n = Test-Refusal 'downgrade' "version=$($Set.old)&force=1" $Set.old 'downgrade_refused'
    Check ($n -eq 0) "downgrade - nothing was downloaded ($n)"

    # N -> N+1. The console turns the new version's heartbeats away until the time
    # between the install and its confirmation has been looked at.
    $seq = Get-LastSeq
    Send-Console "hold?version=$($Set.next)"
    Send-Console "offer?version=$($Set.next)"
    Send-Update $Set.next
    $h = Wait-Installed $Set.base $Set.next 0
    Test-GuardTask $h
    # Started before its deadline (as at a boot), the guard leaves the update alone.
    [void](Get-UpdateTask $GuardTask).Run($null)
    Wait-Until 'the guard task, started before the deadline, does nothing' 45 { Test-LogHas $TaskLog 'the deadline has not passed' }
    Check ((Get-Handoff).phase -eq 'installed' -and (Test-Installed $Set.next)) "$($Set.next) is still installed and unconfirmed"
    Send-Console 'hold?version='
    Wait-Report $seq $Set.next $Set.next 'updated' '' $ReportLimit
    Wait-HandoffGone 'confirmed'
    Check (Test-RollbackCopy $Set.next) "update\current now holds the $($Set.next) MSI only"
    Test-DeviceKept "updated to $($Set.next)" $config
    $ev = @(Get-WinEvent -FilterHashtable @{ LogName = 'Application'; ProviderName = 'CryoBackup'; Id = 1034 } -ErrorAction SilentlyContinue)
    Check ($ev.Count -ge 1 -and "$($ev[0].Message)" -match [regex]::Escape("updated to $($Set.next)")) 'Event Log 1034 says so'

    # 3010: a restart is asked for, not made. It counts as installed, and the new
    # version confirms itself without the restart.
    $seq = Get-LastSeq
    Send-Console "hold?version=$($Set.reboot)"
    Send-Console "offer?version=$($Set.reboot)"
    Send-Update $Set.reboot
    [void](Wait-Installed $Set.next $Set.reboot 3010)
    Send-Console 'hold?version='
    Wait-Report $seq $Set.reboot $Set.reboot 'updated' '' $ReportLimit
    Wait-HandoffGone 'confirmed after exit code 3010'
    Test-DeviceKept "updated to $($Set.reboot)" $config
}

# ---- scenario: rollback -----------------------------------------------------------------
function Invoke-RollbackScenario {
    Install-Base
    $config = Get-ServiceConfig
    $seq = Get-LastSeq
    Send-Console "offer?version=$($Set.broken)"
    Send-Update $Set.broken
    $h = Wait-Installed $Set.base $Set.broken 0
    Test-GuardTask $h

    # To 20 seconds before the deadline, so that Task Scheduler reaches the trigger
    # by itself (a start it has missed it makes up for only after 10 minutes), and
    # back as soon as the guard has written that it is rolling back.
    Set-ScenarioClock (ConvertTo-Utc $h.deadline).AddSeconds(-20)
    Say 'the clock is 20 seconds before the deadline'
    $begun = { (Get-Handoff).phase -in 'rolling_back', 'rolled_back', 'guard_failed' }
    $w = [Diagnostics.Stopwatch]::StartNew()
    $limit = Get-Limit 80
    while (-not (& $begun) -and $w.Elapsed.TotalSeconds -lt $limit) { Start-Sleep -Milliseconds 250 }
    $fired = [bool](& $begun)
    Check $fired "Task Scheduler started the guard at its deadline ($([int]$w.Elapsed.TotalSeconds) s after the clock was set)"
    if (-not $fired) {
        # A failed check already. Start the registered task, past its deadline, to
        # see whether the rollback itself works.
        [void](Get-UpdateTask $GuardTask).Run($null)
        Wait-Until 'the guard, started by hand, begins the rollback' 30 $begun
    }
    Restore-ScenarioClock
    Say 'the clock is back'

    Wait-Until "$($Set.base) is installed again" 120 { (Test-Installed $Set.base) -and (Test-Running) }
    Wait-Report $seq $Set.base $Set.broken 'rolled_back' 'not_confirmed' 120
    Wait-HandoffGone 'rolled back'
    Check ($null -eq (Get-Console).requests.($Set.broken)) "$($Set.broken) never spoke to the console"
    Check (Test-LogHas (Join-Path $StateDir "logs\update-uninstall-$($Set.broken).log") 'UserSID = S-1-5-18') "the guard task removed $($Set.broken) as SYSTEM (its log says so)"
    Check (Test-Path -LiteralPath (Join-Path $StateDir "logs\update-reinstall-$($Set.base).log")) "and reinstalled $($Set.base)"
    Check (Test-RollbackCopy $Set.base) "update\current holds the $($Set.base) MSI"
    Test-DeviceKept 'rolled back' $config

    # The two installer calls a guard may meet after an install that failed: /x of a
    # product that is not installed, and /i of the version that is.
    $c = Invoke-Msi 'remove-not-installed' "/x `"$(Get-ReleaseMsi $Set.broken)`"" (Get-Limit $MsiLimit)
    Check ($c -eq 1605) "msiexec /x of a product that is not installed is 1605, which the guard accepts (got $c)"
    $c = Invoke-Msi 'install-same-version' "/i `"$(Get-ReleaseMsi $Set.base)`"" (Get-Limit $MsiLimit)
    Check ($c -eq 0 -and (Test-Installed $Set.base)) "msiexec /i of the installed version succeeds (got $c, $(Get-InstalledText))"
    Wait-Until 'the service runs after it' 60 { Test-Running }
    Test-DeviceKept 'reinstalled' $config
}

# Puts the machine back for the other scenario (and copies the evidence first).
function Clear-Machine {
    Copy-AgentLogs $StateDir (Join-Path $Logs 'agent')
    foreach ($name in $InstallTask, $GuardTask) {
        # A failure here is reported and the clean-up goes on.
        try { $there = [bool](Get-UpdateTask $name) } catch { $there = $true; Bad "clean-up: the task '$name' could not be looked up: $($_.Exception.Message)" }
        if ($there) { try { [void](Get-ToolOutput "schtasks.exe /Delete '$name'" 'schtasks.exe' "/Delete /TN `"$name`" /F" $ToolLimit) } catch { if ($_.Exception.Message -ne 'stop') { Bad "clean-up: $($_.Exception.Message)" } } }
    }
    foreach ($p in (Get-Products)) {
        $r = Invoke-Bounded 'msiexec.exe' "/x $($p.Code) /qn /norestart /l*v `"$(Join-Path $Logs "clean-$($p.Version).log")`"" $CleanLimit
        Say "clean-up: uninstall $($p.Version) -> msiexec exit $($r.Code)$(if ($r.TimedOut) { ' (HUNG, stopped)' })"
    }
    for ($i = 0; $i -lt 5 -and (Test-Path -LiteralPath $StateDir); $i++) {
        if ($i) { Start-Sleep -Seconds 2 }       # a process that just ended may still hold a file
        Remove-Item -LiteralPath $StateDir -Recurse -Force -ErrorAction SilentlyContinue
    }
    if ((Get-Svc) -or (Get-Products).Count -gt 0 -or (Test-Path -LiteralPath $StateDir)) { Bad 'clean-up: CryoBackup is still on this machine; the next scenario will refuse to run' }
}

# ---- discovery -----------------------------------------------------------------------------
$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Say 'must run elevated'; exit 1 }
if ($Scenario -notin 'update', 'rollback') { Say 'CRYO_SELFUPDATE_SCENARIO must be update or rollback'; exit 2 }
if (-not $Logs) { Say 'CRYO_SELFUPDATE_LOGS is not set'; exit 2 }
if (-not $Dir -or -not (Test-Path -LiteralPath (Join-Path $Dir 'set.json'))) { Say 'CRYO_SELFUPDATE_DIR holds no set.json (run selfupdate-build.ps1)'; exit 2 }
$Dir = (Resolve-Path -LiteralPath $Dir).Path
$Set = [IO.File]::ReadAllText((Join-Path $Dir 'set.json')) | ConvertFrom-Json
New-Item -ItemType Directory -Force -Path $Logs | Out-Null
if ((Get-Svc) -or (Test-Path -LiteralPath $StateDir) -or (Get-Products).Count -gt 0) { Say 'this machine already has CryoBackup on it; the test needs a clean one'; exit 1 }

# ---- act and verify --------------------------------------------------------------------------
$EnrollToken = 'selfupdate-' + [guid]::NewGuid().ToString('N')
$fake = $null
try {
    $env:CRYO_FAKE_TOKEN = $EnrollToken
    $fake = Start-Process -FilePath (Join-Path $Dir 'fakeconsole.exe') -ArgumentList "-listen 127.0.0.1:$ConsolePort -releases `"$Dir`"" -PassThru -WindowStyle Hidden `
        -RedirectStandardOutput (Join-Path $Logs 'fakeconsole.out') -RedirectStandardError (Join-Path $Logs 'fakeconsole.err')
    $env:CRYO_FAKE_TOKEN = $null
    Wait-Until 'the fake console answers' 30 { try { [bool](Get-Console) } catch { $false } }
    if ($Scenario -eq 'update') { Invoke-UpdateScenario } else { Invoke-RollbackScenario }
    # A failed flush does not stop an update, so nothing else would show it.
    foreach ($log in @($TaskLog, (Join-Path $StateDir 'logs\agent.log'))) {
        Check ((Test-Path -LiteralPath $log) -and -not (Test-LogHas $log 'could not be flushed to the disk')) "$(Split-Path -Leaf $log): every flush to the disk succeeded"
    }
} catch {
    # 'stop' has been reported where it was thrown.
    if ($_.Exception.Message -ne 'stop') { Bad "unexpected: $($_.Exception.Message) ($($_.InvocationInfo.ScriptName):$($_.InvocationInfo.ScriptLineNumber))" }
    $h = Get-Handoff
    if ($h) { Say "the hand-off record: $($h.from) -> $($h.to), phase $($h.phase), reason $($h.reason), msiexec exit $($h.install_exit_code)" }
    try { Say "the console saw: $(Get-Console | ConvertTo-Json -Depth 6 -Compress)" } catch { Say 'the fake console does not answer' }
} finally {
    try { Restore-ScenarioClock } catch { Bad "the clock could not be put back: $($_.Exception.Message)" }
    $env:CRYO_FAKE_TOKEN = $null; $env:CRYO_ENROLL_TOKEN = $null
    Clear-Machine
    if ($fake -and -not $fake.HasExited) { Stop-Process -Id $fake.Id -Force }
}

# ---- report ------------------------------------------------------------------------------------
if ($script:failed -gt 0) { Say "scenario ${Scenario}: $($script:failed) check(s) failed"; exit 6 }
Say "scenario ${Scenario}: all checks passed"
exit 0
