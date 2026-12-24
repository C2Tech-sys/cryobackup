# bounded.ps1 - run a program with a time limit; dot-sourced by smoke.ps1 and
# selfupdate.ps1. Defines functions only.
#
# Why: "Start-Process -Wait" and "& program" wait for ever (-Wait even for every
# process the program started). A CI run once hung in one of them until the job's
# own limit, which cancels the job and loses the logs. With a limit here the
# script fails itself, names the step and leaves its logs for upload-artifact.
#
# Time is measured with a Stopwatch, not with the clock: selfupdate.ps1 sets the
# clock.
#
# COM calls (Windows Installer, Task Scheduler) cannot be bounded this way: the
# CI step's timeout is their bound.

# Invoke-Bounded starts $file with $argLine and waits at most $seconds for that
# one process (not for what it started). With $outFile its output goes there and
# its errors to $outFile.err. It returns @{ Code; TimedOut; Error }: Code is the
# exit code, or $null when there is none (not started, timed out, unreadable),
# so a check for 0 fails closed. A process that runs out of time is stopped, and
# only that process: the one this call started, through its own handle, never
# one found by name (another msiexec.exe is Windows Installer's, or somebody
# else's). Arguments are never printed: they may hold an enrollment token.
function Invoke-Bounded($file, $argLine, $seconds, $outFile) {
    $r = @{ Code = $null; TimedOut = $false; Error = $null }
    $start = @{ FilePath = $file; ArgumentList = $argLine; PassThru = $true; ErrorAction = 'Stop' }
    if ($outFile) { $start += @{ WindowStyle = 'Hidden'; RedirectStandardOutput = $outFile; RedirectStandardError = "$outFile.err" } }
    try {
        $p = Start-Process @start
        $null = $p.Handle      # keeps the handle, without which 5.1 has no ExitCode afterwards
        if ($p.WaitForExit([int]($seconds * 1000))) {
            $r.Code = $p.ExitCode
        } else {
            $r.TimedOut = $true
            try { $p.Kill(); [void]$p.WaitForExit(10000) } catch { $r.Error = "it could not be stopped: $($_.Exception.Message)" }
        }
    } catch { $r.Error = $_.Exception.Message }
    return $r
}

# Invoke-BoundedOutput is Invoke-Bounded for a console tool whose output is read:
# it adds Out, the lines written and then the error lines. They go through two
# temporary files that it deletes (files, not pipes: a long output cannot block
# the program).
function Invoke-BoundedOutput($file, $argLine, $seconds) {
    $tmp = Join-Path ([IO.Path]::GetTempPath()) ('cryo-tool-' + [guid]::NewGuid().ToString('N'))
    $r = Invoke-Bounded $file $argLine $seconds $tmp
    $r.Out = @(Get-Content -LiteralPath $tmp, "$tmp.err" -ErrorAction SilentlyContinue)
    Remove-Item -LiteralPath $tmp, "$tmp.err" -Force -ErrorAction SilentlyContinue
    return $r
}

# Save-HangFacts writes what helps to explain a hang: which msiexec processes
# run (no command lines: they may hold a token), and the two services' states.
function Save-HangFacts($path) {
    $lines = @("UTC $([DateTime]::UtcNow.ToString('s'))")
    foreach ($p in @(Get-Process -Name msiexec, cryo-agent, cryo-agent-guard -ErrorAction SilentlyContinue)) {
        $lines += "process $($p.ProcessName) id $($p.Id) session $($p.SessionId) cpu $($p.CPU)"
    }
    foreach ($s in @(Get-Service -Name msiserver, CryoBackup -ErrorAction SilentlyContinue)) { $lines += "service $($s.Name) $($s.Status)" }
    Set-Content -LiteralPath $path -Value $lines
}

# Copy-AgentLogs copies the agent's own logs (path-free by design) and its
# update records out of the state directory, best effort.
function Copy-AgentLogs($stateDir, $dest) {
    New-Item -ItemType Directory -Force -Path $dest | Out-Null
    foreach ($g in @('logs\*.log', 'update\*.json')) {
        Copy-Item -Path (Join-Path $stateDir $g) -Destination $dest -Force -ErrorAction SilentlyContinue
    }
}
