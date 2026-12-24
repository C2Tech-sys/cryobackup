# msi-reboot.ps1 - dot-sourced by selfupdate-build.ps1. Defines one function.
#
# Add-ScheduleReboot adds Windows Installer's standard ScheduleReboot action to an
# MSI, after InstallFinalize and not for an uninstall. Installed with /norestart
# such a package succeeds with exit code 3010 (a restart is needed) and does not
# restart: the way to see how the self-update takes 3010 without a restart. The
# edit breaks the MSI's Authenticode signature, so it must be signed again.
# It edits the file only (msi.dll's database functions); nothing is installed.
function Add-ScheduleReboot($path) {
    $com = @()
    function Invoke-Com($obj, $name, $kind, $argv) { return $obj.GetType().InvokeMember($name, $kind, $null, $obj, $argv) }
    try {
        $inst = New-Object -ComObject WindowsInstaller.Installer; $com += $inst
        $db = Invoke-Com $inst 'OpenDatabase' 'InvokeMethod' @([string]$path, 1); $com += $db      # 1: transacted
        $view = Invoke-Com $db 'OpenView' 'InvokeMethod' @("SELECT ``Sequence`` FROM ``InstallExecuteSequence`` WHERE ``Action`` = 'InstallFinalize'"); $com += $view
        Invoke-Com $view 'Execute' 'InvokeMethod' $null | Out-Null
        $rec = Invoke-Com $view 'Fetch' 'InvokeMethod' $null
        if (-not $rec) { throw 'the MSI has no InstallFinalize action' }
        $com += $rec
        $seq = [int](Invoke-Com $rec 'IntegerData' 'GetProperty' @(1)) + 1
        Invoke-Com $view 'Close' 'InvokeMethod' $null | Out-Null
        $add = Invoke-Com $db 'OpenView' 'InvokeMethod' @("INSERT INTO ``InstallExecuteSequence`` (``Action``, ``Condition``, ``Sequence``) VALUES ('ScheduleReboot', 'NOT REMOVE', $seq)"); $com += $add
        Invoke-Com $add 'Execute' 'InvokeMethod' $null | Out-Null
        Invoke-Com $add 'Close' 'InvokeMethod' $null | Out-Null
        Invoke-Com $db 'Commit' 'InvokeMethod' $null | Out-Null
    } finally {
        # Released last to first, so that the file is closed when this returns.
        for ($i = $com.Count - 1; $i -ge 0; $i--) { [void][Runtime.InteropServices.Marshal]::ReleaseComObject($com[$i]) }
        [GC]::Collect(); [GC]::WaitForPendingFinalizers()
    }
}
