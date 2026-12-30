# test-install-cryobackup.ps1 - unit and localhost checks of the RMM wrapper's MSI source logic (PL-O).
#
#   powershell -NoProfile -ExecutionPolicy Bypass -File deploy\windows\rmm\test-install-cryobackup.ps1
#
# Loads only the source functions of install-cryobackup.ps1 (parsed, not run: the
# wrapper itself needs elevation and an MSI) and checks them: the URL gate (scheme,
# http only with InsecureLab, no credentials or query), the .sha256 sidecar (missing,
# malformed, mismatching), an explicit MsiSha256, the Authenticode signature rule
# (unsigned refused unless InsecureLab), the MsiPublisher rule, the restricted
# download directory, the cleanup on exit, and the self-update's rollback copy in
# update\current (placed, kept, replaced, skipped while a self-update is in flight,
# refused in an untrusted directory: all in temp directories, never the real
# ProgramData), and when a missing program file is repaired. Downloads come from an HttpListener on
# 127.0.0.1 only, serving files generated here: nothing leaves this machine, nothing
# is installed, and no elevation is needed. The one thing it cannot cover without a
# certificate bound to a local port is a real TLS handshake; the https gate itself is
# covered. Needs no test framework.
#
# Exit codes: 0 every case passed, 2 a function was not found or the local server did
# not start, 6 a case failed.

$Wrapper = $env:CRYO_WRAPPER   # optional: the wrapper to check; default .\install-cryobackup.ps1
if (-not $Wrapper) { $Wrapper = Join-Path $PSScriptRoot 'install-cryobackup.ps1' }

$script:said = @()
function Say($m) { $script:said += "$m"; Write-Host "test-install-cryobackup: $m" }
$script:failed = 0
$script:count = 0
function Check($ok, $what) {
    $script:count++
    if ($ok) { Say "ok: $what" } else { Say "FAIL: $what"; $script:failed++ }
}

# ---- discovery: load the functions -------------------------------------------
$tokens = $null; $errors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile((Resolve-Path -LiteralPath $Wrapper).Path, [ref]$tokens, [ref]$errors)
if ($errors.Count -gt 0) { Say "$Wrapper does not parse: $($errors[0].Message)"; exit 2 }
$want = 'Remove-CryoDownloadDir', 'Get-CryoSourceKind', 'Test-CryoUrl', 'Get-CryoSha256FromText', 'Get-CryoSubjectValues',
        'Test-CryoSignature', 'Set-CryoTls', 'Test-CryoRedirectTarget', 'Save-CryoUrl', 'New-CryoRestrictedDir', 'Test-CryoDirTrust', 'New-CryoDownloadDir',
        'Resolve-CryoMsi', 'Invoke-Com', 'Get-CryoMsiProperty', 'Get-CryoMsiVersion', 'Get-CryoMsiAction', 'Get-CryoRepairPlan', 'Test-CryoHandoffActive', 'Get-CryoRepairProps', 'Invoke-CryoMsi', 'Set-CryoRollbackCopy', 'Assert-CryoDirTrusted', 'Done', 'Say'
$funcs = $ast.FindAll({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $true)
foreach ($name in $want) {
    if (-not ($funcs | Where-Object { $_.Name -eq $name })) { Say "$name is not defined in $Wrapper"; exit 2 }
}
foreach ($fn in $funcs) {
    if ($fn.Name -in 'Done', 'Say') { Set-Variable -Name "text_$($fn.Name)" -Value $fn.Extent.Text; continue }   # Done exits: run only in a child
    if ($fn.Name -like '*-Cryo*' -or $fn.Name -eq 'Invoke-Com') { . ([scriptblock]::Create($fn.Extent.Text)) }
}

$root = Join-Path ([IO.Path]::GetTempPath()) ("cryo-test-" + [Guid]::NewGuid().ToString('N').Substring(0, 8))
$www = Join-Path $root 'www'
$base = Join-Path $root 'state\download'
New-Item -ItemType Directory -Path $www | Out-Null
$me = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value   # the tests' extra SID (never the wrapper's)

# ---- local server --------------------------------------------------------------
$port = Get-Random -Minimum 20000 -Maximum 40000
$prefix = "http://127.0.0.1:$port/"
$srv = [powershell]::Create()
[void]$srv.AddScript({
    param($prefix, $www)
    $l = New-Object Net.HttpListener
    $l.Prefixes.Add($prefix)
    $l.Start()
    while ($true) {
        $c = $l.GetContext()
        $p = $c.Request.Url.AbsolutePath
        if ($p -eq '/__stop') { $c.Response.Close(); break }
        if ($p -eq '/redir') { $c.Response.StatusCode = 302; $c.Response.RedirectLocation = $prefix + 'good/cryobackup-agent.msi'; $c.Response.Close(); continue }
        if ($p -eq '/redir-rel') { $c.Response.StatusCode = 302; $c.Response.RedirectLocation = 'good/cryobackup-agent.msi'; $c.Response.Close(); continue }
        if ($p -eq '/redir-ftp') { $c.Response.StatusCode = 302; $c.Response.RedirectLocation = 'ftp://example.invalid/a.msi'; $c.Response.Close(); continue }
        if ($p -eq '/loop') { $c.Response.StatusCode = 302; $c.Response.RedirectLocation = $prefix + 'loop'; $c.Response.Close(); continue }
        $f = Join-Path $www ($p.TrimStart('/').Replace('/', '\'))
        if (-not $p.Contains('..') -and (Test-Path -LiteralPath $f -PathType Leaf)) {
            $b = [IO.File]::ReadAllBytes($f)
            $c.Response.ContentLength64 = $b.Length
            $c.Response.OutputStream.Write($b, 0, $b.Length)
            $c.Response.Close()
        } else { $c.Response.StatusCode = 404; $c.Response.Close() }
    }
    $l.Stop()
}).AddArgument($prefix).AddArgument($www)
$job = $srv.BeginInvoke()
$up = $false
for ($i = 0; $i -lt 30 -and -not $up; $i++) {
    Start-Sleep -Milliseconds 200
    try { $c = New-Object Net.Sockets.TcpClient; $c.Connect('127.0.0.1', $port); $c.Close(); $up = $true } catch { }
}
if (-not $up) { Say 'the local HttpListener did not start'; $srv.Dispose(); Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue; exit 2 }

try {
    function Publish($dir, $bytes, $sidecar) {   # $sidecar: $null = none, else the text of <file>.sha256
        $d = Join-Path $www $dir
        New-Item -ItemType Directory -Path $d -Force | Out-Null
        [IO.File]::WriteAllBytes((Join-Path $d 'cryobackup-agent.msi'), $bytes)
        if ($null -ne $sidecar) { [IO.File]::WriteAllText((Join-Path $d 'cryobackup-agent.msi.sha256'), $sidecar) }
    }
    function Sha($bytes) { $h = [Security.Cryptography.SHA256]::Create(); (($h.ComputeHash($bytes) | ForEach-Object { $_.ToString('X2') }) -join '') }
    function Resolve($url, $sha, $pub, $lab) { Resolve-CryoMsi $url $sha $pub $lab $base $me }
    function Leftovers() { @(Get-ChildItem -LiteralPath $base -Force -ErrorAction SilentlyContinue).Count }

    $unsigned = [Text.Encoding]::ASCII.GetBytes('not an msi, not signed ' + ('x' * 2000))
    $unsignedSha = Sha $unsigned

    # a Valid-signed file (a Windows-catalog-signed binary) and its signer, read at run time
    $signedSrc = Join-Path $env:windir 'System32\notepad.exe'
    $signedSig = Get-AuthenticodeSignature -LiteralPath $signedSrc
    $haveSigned = ("$($signedSig.Status)" -eq 'Valid' -and $signedSig.SignerCertificate)

    # ---- source kind / URL gate -------------------------------------------------
    Check ((Get-CryoSourceKind 'https://h/a.msi') -eq 'url') 'kind: https URL'
    Check ((Get-CryoSourceKind 'ftp://h/a.msi') -eq 'url') 'kind: ftp URL (refused later)'
    Check ((Get-CryoSourceKind 'C:\x\a.msi') -eq 'path') 'kind: drive path'
    Check ((Get-CryoSourceKind '\\srv\share\a.msi') -eq 'path') 'kind: UNC path'
    Check ($null -eq (Test-CryoUrl 'https://example.invalid/agent/a.msi' '')) 'https accepted'
    Check ($null -eq (Test-CryoUrl 'http://127.0.0.1:1/a.msi' '1')) 'http accepted with InsecureLab=1'
    $e = Test-CryoUrl 'http://127.0.0.1:1/a.msi' ''
    Check ($e -and $e -match 'https://' -and $e -match 'INSECURE_LAB') 'http refused without InsecureLab'
    $e = Test-CryoUrl 'http://127.0.0.1:1/a.msi' '0'
    Check ($e) 'http refused when InsecureLab is 0'
    $e = Test-CryoUrl 'ftp://example.invalid/a.msi' '1'
    Check ($e -and $e -match 'not supported') 'ftp refused even with InsecureLab=1'
    $e = Test-CryoUrl 'file:///C:/x/a.msi' '1'
    Check ($e -and $e -match 'not supported') 'file:// refused even with InsecureLab=1'
    $e = Test-CryoUrl 'https://user:pw@example.invalid/a.msi' ''
    Check ($e -and $e -match 'credentials' -and $e -notmatch 'pw') 'credentials in the URL refused, not echoed'
    Check (Test-CryoUrl 'https://example.invalid/a.msi?x=1' '') 'query refused'
    Check (Test-CryoUrl 'https://example.invalid/a.msi#f' '') 'fragment refused'
    $r = Resolve 'ftp://example.invalid/a.msi' '' '' ''
    Check ($r.Error -match 'not supported' -and -not $r.Dir -and (Leftovers) -eq 0) 'Resolve: bad scheme -> Error, nothing created'
    $r = Resolve "${prefix}good/cryobackup-agent.msi" '' '' ''
    Check ($r.Error -match 'https://' -and -not $r.Dir -and (Leftovers) -eq 0) 'Resolve: http without InsecureLab -> Error, nothing created'
    $r = Resolve 'C:\definitely\not\there.msi' '' '' ''
    Check ($r.Error -match 'does not name the MSI') 'Resolve: missing local path -> Error'

    # ---- sidecar parsing ---------------------------------------------------------
    $hex = 'ab' * 32
    Check ((Get-CryoSha256FromText "$hex  cryobackup-agent.msi`n") -eq $hex.ToUpperInvariant()) 'sidecar: sha256sum form'
    Check ((Get-CryoSha256FromText "  `r`n$($hex.ToUpperInvariant())") -eq $hex.ToUpperInvariant()) 'sidecar: leading blanks, upper case, bare hash'
    Check ((Get-CryoSha256FromText ([string][char]0xFEFF + $hex)) -eq $hex.ToUpperInvariant()) 'sidecar: BOM'
    Check ($null -eq (Get-CryoSha256FromText ('ab' * 31))) 'sidecar: 62 digits -> null'
    Check ($null -eq (Get-CryoSha256FromText ('ab' * 33))) 'sidecar: 66 digits -> null'
    Check ($null -eq (Get-CryoSha256FromText ('zz' * 32))) 'sidecar: non-hex -> null'
    Check ($null -eq (Get-CryoSha256FromText '')) 'sidecar: empty -> null'
    Check ($null -eq (Get-CryoSha256FromText "<html>404</html> $hex")) 'sidecar: hash not first -> null'

    # ---- download cases (localhost) ----------------------------------------------
    Publish 'nosidecar' $unsigned $null
    $r = Resolve "${prefix}nosidecar/cryobackup-agent.msi" '' '' '1'
    Check ($r.Error -match 'sidecar' -and $r.Error -match '404') 'sidecar missing -> Error (exit 2), not a silent skip'
    Check ($r.Dir -and (Test-Path -LiteralPath $r.Dir)) 'download directory exists until Done cleans it'
    Remove-CryoDownloadDir $r.Dir
    Check ((Leftovers) -eq 0 -and -not (Test-Path -LiteralPath $r.Dir)) 'Remove-CryoDownloadDir removes the directory and the empty download parent'
    New-Item -ItemType Directory -Path $base -Force | Out-Null

    Publish 'malformed' $unsigned "this is not a hash`n"
    $r = Resolve "${prefix}malformed/cryobackup-agent.msi" '' '' '1'
    Check ($r.Error -match '64-digit') 'malformed sidecar -> Error'
    Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null

    Publish 'mismatch' $unsigned (('0' * 64) + "  cryobackup-agent.msi`n")
    $r = Resolve "${prefix}mismatch/cryobackup-agent.msi" '' '' '1'
    Check ($r.Error -match 'SHA-256 is' -and $r.Error -match 'refusing') 'sidecar hash mismatch -> Error'
    Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null

    Publish 'good' $unsigned ("$($unsignedSha.ToLowerInvariant())  cryobackup-agent.msi`n")
    $r = Resolve "${prefix}good/cryobackup-agent.msi" ('0' * 64) '' '1'
    Check ($r.Error -match 'SHA-256 is') 'explicit MsiSha256 mismatch -> Error (sidecar not consulted)'
    Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null

    $r = Resolve "${prefix}good/cryobackup-agent.msi" '' '' ''
    Check ($r.Error -match 'https://') 'good http file, no InsecureLab -> refused at the URL gate'
    $r = Resolve "${prefix}good/cryobackup-agent.msi" '' '' '1'
    Check (-not $r.Error -and ($r.Notes -join ' ') -match 'SHA-256 matches' -and ($r.Notes -join ' ') -match 'accepted only because CRYO_INSECURE_LAB=1') 'unsigned + correct sidecar hash + InsecureLab=1 (the lab switch also allows http): accepted, and says so'
    Say "lab result: Notes=[$($r.Notes -join ' | ')]"
    Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null

    # unsigned local file (path source): refused without InsecureLab, accepted with it
    $local = Join-Path $www 'good\cryobackup-agent.msi'
    $r = Resolve $local '' '' ''
    Check ($r.Error -match 'Authenticode signature is' -and $r.Error -match 'not Valid') 'unsigned local path refused without InsecureLab'
    $r = Resolve $local $unsignedSha '' '1'
    Check (-not $r.Error -and $r.Path -eq (Resolve-Path -LiteralPath $local).Path) 'unsigned local path accepted with InsecureLab=1'
    $r = Resolve $local ('0' * 64) '' '1'
    Check ($r.Error -match 'SHA-256 is') 'local path: MsiSha256 mismatch -> Error'
    $r = Resolve $local '' 'Example Corp' '1'
    Check ($r.Error -match 'no signer certificate') 'unsigned local path with MsiPublisher set refused even with InsecureLab=1'

    Publish 'good2' $unsigned ("$unsignedSha`n")
    $r = Resolve "${prefix}good2/cryobackup-agent.msi" $unsignedSha '' '1'
    Check ($r.Path -and (Test-Path -LiteralPath $r.Path)) 'download lands in the restricted directory'
    Check ($r.Path.StartsWith($base, [StringComparison]::OrdinalIgnoreCase)) 'download path is under the download base'
    Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null

    $r = Resolve "${prefix}redir" '' '' '1'
    Check ($r.Error -notmatch 'redirect' -and $r.Notes -match 'downloaded') 'a redirect that stays on http (lab) is followed'
    Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null

    # ---- signature rule (unit, fake and real signature objects) -----------------
    $none = New-Object psobject -Property @{ Status = 'NotSigned'; SignerCertificate = $null }
    $j = Test-CryoSignature $none '' ''
    Check ($j.Error -match 'NotSigned' -and $j.Error -match 'refusing') 'unsigned refused without InsecureLab'
    $j = Test-CryoSignature $none '' '1'
    Check (-not $j.Error -and ($j.Notes -join ' ') -match 'accepted only because CRYO_INSECURE_LAB=1') 'unsigned accepted with InsecureLab=1, and the output says so'
    $j = Test-CryoSignature $none 'Example Corp' '1'
    Check ($j.Error -match 'no signer certificate') 'unsigned with MsiPublisher set refused even with InsecureLab=1'
    $fake = New-Object psobject -Property @{ Status = 'Valid'; SignerCertificate = (New-Object psobject -Property @{ Subject = 'CN="Example Corp, Inc.", O=Example Holdings, L=Town, S=ST, C=US' }) }
    Check (-not (Test-CryoSignature $fake 'Example Corp, Inc.' '').Error) 'publisher match on CN (quoted, with a comma)'
    Check (-not (Test-CryoSignature $fake 'example holdings' '').Error) 'publisher match on O, case-insensitive'
    $j = Test-CryoSignature $fake 'Other Corp' ''
    Check ($j.Error -match 'not the required publisher') 'publisher mismatch -> Error'
    $j = Test-CryoSignature $fake 'Example' ''
    Check ($j.Error) 'publisher must be an exact match, not a prefix'
    $j = Test-CryoSignature $fake 'Town' ''
    Check ($j.Error) 'publisher does not match other attributes (L=)'
    $j = Test-CryoSignature $fake 'Other Corp' '1'
    Check ($j.Error) 'publisher mismatch is refused even with InsecureLab=1'
    $badSig = New-Object psobject -Property @{ Status = 'HashMismatch'; SignerCertificate = $fake.SignerCertificate }
    Check ((Test-CryoSignature $badSig '' '').Error -match 'HashMismatch') 'a tampered signature (HashMismatch) is refused'

    if ($haveSigned) {
        $cert = $signedSig.SignerCertificate
        $cn = @(Get-CryoSubjectValues $cert.Subject 'CN')[0]
        $o = @(Get-CryoSubjectValues $cert.Subject 'O')[0]
        Check (-not (Test-CryoSignature $signedSig $cn '').Error) 'real Valid signature: publisher = its CN matches'
        Check (-not (Test-CryoSignature $signedSig $cn.ToUpperInvariant() '').Error) 'real Valid signature: CN match is case-insensitive'
        if ($o) { Check (-not (Test-CryoSignature $signedSig $o '').Error) 'real Valid signature: publisher = its O matches' }
        $j = Test-CryoSignature $signedSig "Not $cn" ''
        Check ($j.Error -match 'not the required publisher') 'real Valid signature: publisher mismatch -> Error'
        # end to end: serve the signed file under the MSI name, sidecar from its real hash
        $sb = [IO.File]::ReadAllBytes($signedSrc)
        Publish 'signed' $sb ((Sha $sb) + "`n")
        $r = Resolve "${prefix}signed/cryobackup-agent.msi" '' "Not $cn" '1'
        Say "end-to-end signed + wrong publisher: Error=[$($r.Error)]"
        Check ($r.Error -match 'not the required publisher' -or $r.Error -match 'Authenticode') 'end to end: wrong publisher (or a copy that loses its catalog signature) -> Error'
        Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null
    } else { Say 'skip: no Valid-signed system binary to read a real signer from' }

    # ---- redirects, hop by hop -----------------------------------------------------
    $r = Resolve "${prefix}redir-rel" '' '' '1'
    Check ($r.Notes -match 'downloaded') 'a relative redirect is followed'
    Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null
    $r = Resolve "${prefix}redir-ftp" '' '' '1'
    Check ($r.Error -match 'non-https') 'a redirect hop to ftp:// is refused'
    Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null
    $r = Resolve "${prefix}loop" '' '' '1'
    Check ($r.Error -match 'too many redirects') 'a redirect loop stops after 4 hops'
    Remove-CryoDownloadDir $r.Dir; New-Item -ItemType Directory -Path $base -Force | Out-Null
    Check ((Test-CryoRedirectTarget ([Uri]'http://example.invalid/x') '') -match 'non-https') 'redirect hop: http refused without InsecureLab (so https -> http -> https fails at the http hop)'
    Check ($null -eq (Test-CryoRedirectTarget ([Uri]'https://example.invalid/x?sig=1') '')) 'redirect hop: https with a query is fine (signed CDN URLs)'
    Check ($null -eq (Test-CryoRedirectTarget ([Uri]'http://example.invalid/x') '1')) 'redirect hop: http allowed with InsecureLab=1'
    Check ((Test-CryoRedirectTarget ([Uri]'https://u:p@example.invalid/x') '') -match 'credentials') 'redirect hop: credentials refused'

    # ---- publisher parsing: only real CN and O attributes count (verifier MEDIUM-2) --
    $evil = 'CN=Mallory Ltd, O="Mallory, CN=Example Corp, Ltd", C=US'
    $evilSig = New-Object psobject -Property @{ Status = 'Valid'; SignerCertificate = (New-Object psobject -Property @{ Subject = $evil }) }
    Check ((@(Get-CryoSubjectValues $evil 'CN') -join '|') -eq 'Mallory Ltd') 'subject parsing: the only CN is "Mallory Ltd", not the CN inside O'
    Check ((@(Get-CryoSubjectValues $evil 'O') -join '|') -eq 'Mallory, CN=Example Corp, Ltd') 'subject parsing: O keeps its comma and the text after it'
    Check ((Test-CryoSignature $evilSig 'Example Corp' '').Error -match 'not the required publisher') 'MsiPublisher "Example Corp" does not match a CN written inside another value'
    Check (-not (Test-CryoSignature $evilSig 'Mallory Ltd' '').Error) 'MsiPublisher matches the real CN'
    Check (-not (Test-CryoSignature $evilSig 'mallory, cn=example corp, ltd' '').Error) 'MsiPublisher matches the whole O value, case-insensitive'
    Check ((Test-CryoSignature $evilSig 'Mallory' '').Error) 'MsiPublisher is not a prefix match'

    # ---- package version: a real MSI through the real COM path (verifier CRITICAL-1) ---
    function New-TestMsi($path, $ver) {
        $inst = New-Object -ComObject WindowsInstaller.Installer
        $db = Invoke-Com $inst 'OpenDatabase' 'InvokeMethod' @([string]$path, 3)      # msiOpenDatabaseModeCreate (a Join-Path result must be cast: DISP_E_TYPEMISMATCH)
        foreach ($q in @('CREATE TABLE `Property` (`Property` CHAR(72) NOT NULL, `Value` LONGCHAR NOT NULL PRIMARY KEY `Property`)',
                         "INSERT INTO ``Property`` (``Property``, ``Value``) VALUES ('ProductVersion', '$ver')")) {
            $v = Invoke-Com $db 'OpenView' 'InvokeMethod' @($q)
            Invoke-Com $v 'Execute' 'InvokeMethod' $null | Out-Null
            Invoke-Com $v 'Close' 'InvokeMethod' $null | Out-Null
            [void][Runtime.InteropServices.Marshal]::ReleaseComObject($v)
        }
        Invoke-Com $db 'Commit' 'InvokeMethod' $null | Out-Null
        [void][Runtime.InteropServices.Marshal]::ReleaseComObject($db); [void][Runtime.InteropServices.Marshal]::ReleaseComObject($inst)
        [GC]::Collect(); [GC]::WaitForPendingFinalizers()
    }
    $msiFile = Join-Path $root 'test.msi'
    New-TestMsi $msiFile '1.2.3.4'
    Check ((Get-CryoMsiVersion $msiFile) -eq [version]'1.2.3.4') 'Get-CryoMsiVersion reads ProductVersion 1.2.3.4 from a real MSI database (local path)'
    $msiBytes = [IO.File]::ReadAllBytes($msiFile)
    $msiSha = Sha $msiBytes
    Publish 'msi' $msiBytes "$msiSha  cryobackup-agent.msi`n"
    $r = Resolve "${prefix}msi/cryobackup-agent.msi" '' '' '1'
    Check (-not $r.Error -and $r.Path) 'URL source: the MSI downloads and verifies (sidecar, lab signature rule)'
    Check ((Get-CryoMsiVersion $r.Path) -eq [version]'1.2.3.4') 'URL source: the downloaded file opens with WindowsInstaller COM and reads ProductVersion 1.2.3.4'
    # the exact call the wrapper makes, on the value Resolve-CryoMsi handed over
    $p = [string]$r.Path
    $inst = New-Object -ComObject WindowsInstaller.Installer
    $db = $null
    try { $db = Invoke-Com $inst 'OpenDatabase' 'InvokeMethod' @($p, 0) } catch { }
    Check ($null -ne $db) 'URL source: OpenDatabase on the resolved path does not throw (no DISP_E_TYPEMISMATCH)'
    if ($db) { [void][Runtime.InteropServices.Marshal]::ReleaseComObject($db) }
    [void][Runtime.InteropServices.Marshal]::ReleaseComObject($inst); [GC]::Collect(); [GC]::WaitForPendingFinalizers()
    $v = Get-CryoMsiVersion $r.Path
    Check ((Get-CryoMsiAction $v $null) -eq 'install' -and (Get-CryoMsiAction $v ([version]'1.2.3.3')) -eq 'upgrade' -and (Get-CryoMsiAction $v ([version]'1.2.3.4')) -eq 'current') 'URL source: the version drives install / upgrade / current'
    # cleanup after COM opened the file: Done's directory removal must succeed
    Remove-CryoDownloadDir $r.Dir
    Check (-not (Test-Path -LiteralPath $r.Dir)) 'cleanup succeeds after OpenDatabase opened the downloaded MSI (COM objects released)'
    New-Item -ItemType Directory -Path $base -Force | Out-Null

    $junk = Join-Path $root 'junk.msi'
    [IO.File]::WriteAllBytes($junk, $unsigned)
    Check ($null -eq (Get-CryoMsiVersion $junk)) 'an unreadable package (not an MSI) gives a null version'
    Check ($null -eq (Get-CryoMsiVersion (Join-Path $root 'nope.msi'))) 'a missing file gives a null version'
    Check ($null -eq (Get-CryoMsiVersion $null)) 'a null path gives a null version'
    foreach ($c in @(@('current', 0, $false, ''), @('current', 0, $true, ''), @('downgrade', 0, $false, ''), @('install', 2, $false, ''), @('upgrade', 1, $false, ''), @('upgrade', 1, $true, ''),
                     @('current', 1, $false, 'repair'), @('current', 2, $false, 'repair'), @('current', 1, $true, 'wait'), @('downgrade', 1, $true, 'wait'), @('downgrade', 1, $false, 'other-msi'))) {
        $gone = @('restic.exe', 'cryo-agent.exe' | Select-Object -First $c[1])
        $got = Get-CryoRepairPlan $c[0] $gone $c[2]
        Check ($got -eq $c[3]) "repair plan: $($c[0]), $($c[1]) file(s) missing, in flight $($c[2]) -> '$got'"
    }
    $hf = Join-Path $root 'handoff.json'
    $t = [DateTime]::UtcNow
    Check (-not (Test-CryoHandoffActive $hf $t $t)) 'hand-off: no record, nothing in flight'
    Set-Content -LiteralPath $hf -Value '{}'
    foreach ($c in @(@(0, 100, $true), @(2.5, 100, $true), @(4, 100, $false), @(50, 2.5, $true), @(50, 4, $false))) {
        (Get-Item -LiteralPath $hf).LastWriteTimeUtc = $t.AddHours(-$c[0])
        Check ((Test-CryoHandoffActive $hf $t $t.AddHours(-$c[1])) -eq $c[2]) "hand-off: a record $($c[0]) h old, PC up $($c[1]) h -> in flight $($c[2])"
    }
    Remove-Item -LiteralPath $hf
    Check ((Get-CryoRepairProps '{A}' '{A}') -match 'REINSTALL=ALL REINSTALLMODE=vamus$') 'repair: the installed product is reinstalled, every file written'
    Check ((Get-CryoRepairProps '{A}' '{B}') -notmatch 'REINSTALL' -and (Get-CryoRepairProps $null $null) -notmatch 'REINSTALL') 'repair: another build of the version is a plain install, which replaces it'
    Check ((Get-CryoMsiAction $null $null) -eq 'unreadable' -and (Get-CryoMsiAction $null ([version]'0.4.0')) -eq 'unreadable') 'a null package version is "unreadable", never "downgrade"'

    # the whole wrapper, unelevated (elevation check cut out of a copy), on an unreadable MSI: exit 2
    $wtext = [IO.File]::ReadAllText((Resolve-Path -LiteralPath $Wrapper).Path)
    $cut = "if (-not `$principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Done 1 'must run as SYSTEM or an elevated administrator' }"
    if (-not $wtext.Contains($cut)) { Check $false 'test setup: the elevation line was not found in the wrapper' }
    else {
        $copy = Join-Path $root 'wrapper-copy.ps1'
        [IO.File]::WriteAllText($copy, $wtext.Replace($cut, ''))
        $env:CRYO_MSI_PATH = $junk; $env:CRYO_INSECURE_LAB = '1'
        $o = & powershell -NoProfile -ExecutionPolicy Bypass -File $copy 2>&1
        $code = $LASTEXITCODE
        $env:CRYO_MSI_PATH = $null; $env:CRYO_INSECURE_LAB = $null
        Check ($code -eq 2 -and ($o -join ' ') -match 'cannot read the ProductVersion') "wrapper on an unreadable MSI: exit 2, loud message (exit $code)"
        Check (($o -join ' ') -notmatch 'nothing to do|not applied') 'wrapper on an unreadable MSI: no "downgrade" or "nothing to do" text'
    }

    # ---- an existing state directory is checked, never re-ACLed (verifier LOW-4) ---------
    $ex = Join-Path $root 'existing'
    New-CryoRestrictedDir $ex $me
    Check ($null -eq (Test-CryoDirTrust $ex $me)) 'trust: a directory with the wrapper ACL (plus the test SID) is trusted'
    Check ((Test-CryoDirTrust $ex $null) -match 'owned by|grants write') 'trust: the same directory is refused when the extra SID is not blessed (owner / write by a non-admin)'
    $users = Join-Path $root 'usersw'
    New-CryoRestrictedDir $users $me
    & icacls.exe $users /grant '*S-1-5-32-545:(OI)(CI)M' | Out-Null
    $t = Test-CryoDirTrust $users $me
    Check ($t -match 'S-1-5-32-545') "trust: a directory writable by Users is refused ($t)"
    $everyone = Join-Path $root 'everyonew'
    New-CryoRestrictedDir $everyone $me
    & icacls.exe $everyone /grant '*S-1-1-0:(OI)(CI)W' | Out-Null
    Check ((Test-CryoDirTrust $everyone $me) -match 'S-1-1-0') 'trust: a directory writable by Everyone is refused'
    $ro = Join-Path $root 'usersr'
    New-CryoRestrictedDir $ro $me
    & icacls.exe $ro /grant '*S-1-5-32-545:(OI)(CI)RX' | Out-Null
    Check ($null -eq (Test-CryoDirTrust $ro $me)) 'trust: read and execute for Users is fine'
    $plain = Join-Path $root 'plain'
    New-Item -ItemType Directory -Path $plain | Out-Null
    Check ((Test-CryoDirTrust $plain $null) -match 'owned by|grants write') 'trust: an ordinary user-owned directory is refused'
    $lnk = Join-Path $root 'junction'
    & cmd.exe /c mklink /J "$lnk" "$ex" | Out-Null
    Check ((Test-CryoDirTrust $lnk $me) -match 'reparse point') 'trust: a junction is refused'
    Check ((Test-CryoDirTrust (Join-Path $root 'absent') $me) -match 'cannot be checked') 'trust: a directory that cannot be read is refused'
    # New-CryoDownloadDir: refuses an untrusted existing base, leaves its ACL alone, and uses a trusted one
    $before = (Get-Acl -LiteralPath $users).Sddl
    $threw = $null
    try { [void](New-CryoDownloadDir $users $me) } catch { $threw = $_.Exception.Message }
    Check ($threw -match 'not trusted' -and $threw -match 'S-1-5-32-545') 'New-CryoDownloadDir refuses an untrusted existing download directory'
    Check ((Get-Acl -LiteralPath $users).Sddl -eq $before -and @(Get-ChildItem -LiteralPath $users -Force).Count -eq 0) 'New-CryoDownloadDir leaves the untrusted directory unchanged (no re-ACL, nothing created in it)'
    $good = New-CryoDownloadDir $ex $me
    Check ($good -and (Test-Path -LiteralPath $good)) 'New-CryoDownloadDir uses a trusted existing directory'
    $r = Resolve-CryoMsi "${prefix}good/cryobackup-agent.msi" '' '' '1' $users $me
    Check ($r.Error -match 'cannot use the download directory' -and $r.Error -match 'not trusted' -and -not $r.Dir) 'Resolve-CryoMsi: an untrusted existing directory is an Error (exit 2), nothing downloaded'

    # ---- publisher parsing from DER: newline injection, multi-valued RDN, BMPString, malformed (re-verifier MEDIUM) ----
    function Tlv($tag, [byte[]]$v) {
        $l = $v.Length
        if ($l -lt 128) { [byte[]]$h = @($tag, $l) } elseif ($l -lt 256) { [byte[]]$h = @($tag, 0x81, $l) } else { [byte[]]$h = @($tag, 0x82, [byte]($l -shr 8), [byte]($l -band 255)) }
        ,([byte[]]($h + $v))
    }
    $oidCN = [byte[]]@(0x55, 4, 3); $oidO = [byte[]]@(0x55, 4, 10); $oidOU = [byte[]]@(0x55, 4, 11)
    function Atv($oid, [byte[]]$val, $strTag) { ,(Tlv 0x30 ([byte[]]((Tlv 6 $oid) + (Tlv $strTag $val)))) }
    function Utf8($t) { ,([Text.Encoding]::UTF8.GetBytes($t)) }
    function Bmp($t) { ,((New-Object Text.UnicodeEncoding($true, $false)).GetBytes($t)) }
    function Rdn($atvs) { $b = [byte[]]@(); foreach ($a in $atvs) { $b += $a }; ,(Tlv 0x31 $b) }
    function NameBytes($rdns) { $b = [byte[]]@(); foreach ($r in $rdns) { $b += $r }; ,(Tlv 0x30 $b) }
    # a real X500DistinguishedName where Windows accepts the bytes, else a stand-in with only RawData
    function Dn($raw) {
        try { New-Object Security.Cryptography.X509Certificates.X500DistinguishedName(,[byte[]]$raw) }
        catch { New-Object psobject -Property @{ RawData = [byte[]]$raw } }
    }
    function FakeSig($raw) {
        New-Object psobject -Property @{ Status = 'Valid'; SignerCertificate = (New-Object psobject -Property @{ SubjectName = (Dn $raw); Subject = 'unused' }) }
    }
    # a function that throws instead of refusing counts as "accepted" / "THREW": the case then fails
    function Accepts($raw, $publisher) { try { $x = Test-CryoSignature (FakeSig $raw) $publisher ''; -not $x.Error } catch { $true } }
    function Vals($raw, $attr) { try { (@(Get-CryoSubjectValues (Dn $raw) $attr)) -join '|' } catch { 'THREW' } }

    $mal = Rdn @(Atv $oidCN (Utf8 'Mallory Ltd') 0x0C)
    $nlCrLf = NameBytes @($mal, (Rdn @(Atv $oidO (Utf8 "Mallory`r`nCN=Example Corp") 0x0C)))
    $nlLf   = NameBytes @($mal, (Rdn @(Atv $oidO (Utf8 "Mallory`nCN=Example Corp") 0x0C)))
    Check (-not (Accepts $nlCrLf 'Example Corp')) 'DER: CRLF inside O cannot fake a CN: publisher "Example Corp" refused'
    Check (-not (Accepts $nlLf 'Example Corp')) 'DER: bare LF inside O cannot fake a CN: publisher "Example Corp" refused'
    Check ((Vals $nlCrLf 'CN') -eq 'Mallory Ltd' -and (Vals $nlCrLf 'O') -eq '') 'DER: the CRLF O value is dropped, the real CN stays'
    Check (Accepts $nlCrLf 'Mallory Ltd') 'DER: the real CN still matches next to a bad O'
    Check (-not (Accepts (NameBytes @((Rdn @(Atv $oidCN (Utf8 "Example Corp`0") 0x0C)))) 'Example Corp')) 'DER: a NUL in the CN never matches'
    Check ((Vals (NameBytes @((Rdn @(Atv $oidCN (Utf8 "Example$([char]0x2028)Corp") 0x0C)))) 'CN') -eq '') 'DER: U+2028 in a CN is a control character: dropped'
    Check ((Vals (NameBytes @((Rdn @(Atv $oidO (Utf8 "Tab`there") 0x0C)))) 'O') -eq '') 'DER: a TAB in an O is dropped'
    $multi = NameBytes @((Rdn @((Atv $oidCN (Utf8 'Mallory Ltd') 0x0C), (Atv $oidO (Utf8 'Example Corp') 0x0C))))
    Check ((Vals $multi 'CN') -eq 'Mallory Ltd' -and (Vals $multi 'O') -eq 'Example Corp') 'DER: a multi-valued RDN (CN+O in one SET) yields both attributes'
    Check ((Accepts $multi 'Example Corp') -and (Accepts $multi 'Mallory Ltd')) 'DER: multi-valued RDN: each real attribute matches'
    $ou = NameBytes @((Rdn @(Atv $oidOU (Utf8 'Example Corp') 0x0C)), $mal)
    Check (-not (Accepts $ou 'Example Corp')) 'DER: an OU of "Example Corp" is not a CN or O'
    $bmp = NameBytes @((Rdn @(Atv $oidCN (Bmp 'Example Corp') 0x1E)))
    Check ((Vals $bmp 'CN') -eq 'Example Corp' -and (Accepts $bmp 'example corp')) 'DER: a BMPString CN decodes and matches case-insensitively'
    $prt = NameBytes @((Rdn @(Atv $oidCN ([Text.Encoding]::ASCII.GetBytes('Example Corp')) 0x13)))
    $ia5 = NameBytes @((Rdn @(Atv $oidO ([Text.Encoding]::ASCII.GetBytes('Example Corp')) 0x16)))
    Check ((Accepts $prt 'Example Corp') -and (Accepts $ia5 'Example Corp')) 'DER: PrintableString and IA5String values decode'
    $utf = NameBytes @((Rdn @(Atv $oidCN (Utf8 ("Caf" + [char]0xE9 + " Corp")) 0x0C)))
    Check ((Vals $utf 'CN') -eq ("Caf" + [char]0xE9 + " Corp")) 'DER: UTF8String with a non-ASCII letter decodes'
    Check (-not (Accepts (NameBytes @((Rdn @(Atv $oidCN (Utf8 'Example Corp ') 0x0C)))) 'Example Corp')) 'DER: a trailing space in the CN is not "Example Corp" (exact match)'
    $long = NameBytes @((Rdn @(Atv $oidCN (Utf8 ('A' * 300)) 0x0C)))     # a 0x82 two-byte length
    Check ((Vals $long 'CN') -eq ('A' * 300)) 'DER: a two-byte length is read'

    # malformed DER: no values, so no publisher matches and the wrapper exits 2
    $good = [byte[]](NameBytes @((Rdn @(Atv $oidCN (Utf8 'Example Corp') 0x0C))))
    Check ((Vals $good 'CN') -eq 'Example Corp') 'DER: the well-formed baseline decodes'
    $inner = [byte[]]$good[2..($good.Length - 1)]
    $bad = [ordered]@{
        'truncated by one byte'           = [byte[]]($good[0..($good.Length - 2)])
        'trailing garbage after the Name' = [byte[]]($good + [byte[]]@(0))
        'indefinite length'               = [byte[]](@(0x30, 0x80) + $inner + @(0, 0))
        'three-byte length form'          = [byte[]](@(0x30, 0x83, 0, 0, $inner.Length) + $inner)
        'non-minimal length'              = [byte[]](@(0x30, 0x81, $inner.Length) + $inner)
        'high tag number'                 = [byte[]](@(0x1F) + $good[1..($good.Length - 1)])
        'RDN is not a SET'                = [byte[]](Tlv 0x30 ([byte[]](Tlv 0x30 ([byte[]](Atv $oidCN (Utf8 'Example Corp') 0x0C)))))
        'empty input'                     = [byte[]]@()
        'length beyond the data'          = [byte[]]@(0x30, 0x20, 0x31, 0x02, 0x30, 0x00)
        'odd-length BMPString'            = [byte[]](NameBytes @((Rdn @(Atv $oidCN ([byte[]]@(0, 69, 0)) 0x1E))))
        'invalid UTF-8 in a UTF8String'   = [byte[]](NameBytes @((Rdn @(Atv $oidCN ([byte[]]@(0xC3, 0x28)) 0x0C))))
        'non-ASCII in a PrintableString'  = [byte[]](NameBytes @((Rdn @(Atv $oidCN ([byte[]]@(0xC3, 0xA9)) 0x13))))
        'NumericString CN (unsupported)'  = [byte[]](NameBytes @((Rdn @(Atv $oidCN ([Text.Encoding]::ASCII.GetBytes('Example Corp')) 0x12))))
    }
    foreach ($k in $bad.Keys) {
        $raw = [byte[]]$bad[$k]
        Check ((Vals $raw 'CN') -eq '' -and (Vals $raw 'O') -eq '' -and -not (Accepts $raw 'Example Corp')) "DER malformed ($k): no values, publisher refused"
    }
    # one malformed attribute poisons the whole name (fail closed), even next to a good CN
    $poison = NameBytes @((Rdn @(Atv $oidCN (Utf8 'Example Corp') 0x0C)), (Rdn @(Atv $oidO ([byte[]]@(0xC3, 0x28)) 0x0C)))
    Check (-not (Accepts $poison 'Example Corp')) 'DER: a CN next to an undecodable O is refused (fail closed)'
    # the string form goes through Windows parsing, then the same DER walk
    Check ((@(Get-CryoSubjectValues 'CN=Mallory Ltd, O="Mallory, CN=Example Corp, Ltd", C=US' 'CN')) -join '|' -eq 'Mallory Ltd') 'DER: the quoted-comma subject, string form: one CN'
    # a real certificate object with a CRLF in O (CertificateRequest needs .NET 4.7.2+)
    if ('System.Security.Cryptography.X509Certificates.CertificateRequest' -as [type]) {
        $rsa = [Security.Cryptography.RSA]::Create(1024)
        $dnR = New-Object Security.Cryptography.X509Certificates.X500DistinguishedName(,[byte[]]$nlCrLf)
        $req = New-Object Security.Cryptography.X509Certificates.CertificateRequest($dnR, $rsa, [Security.Cryptography.HashAlgorithmName]::SHA256, [Security.Cryptography.RSASignaturePadding]::Pkcs1)
        $cert = $req.CreateSelfSigned([DateTimeOffset]::Now.AddDays(-1), [DateTimeOffset]::Now.AddDays(1))
        $rs = New-Object psobject -Property @{ Status = 'Valid'; SignerCertificate = $cert }
        Check ((Test-CryoSignature $rs 'Example Corp' '').Error -match 'not the required publisher') 'DER: a real X509Certificate2 with a CRLF in O: "Example Corp" refused'
        Check (-not (Test-CryoSignature $rs 'Mallory Ltd' '').Error) 'DER: the same real certificate: its real CN matches'
        $cert.Dispose(); $rsa.Dispose()
    } else { Say 'skip: CertificateRequest is not available here' }

    # ---- a folder that appears between Test-Path and CreateDirectory (re-verifier LOW) ----
    $origNew = ${function:New-CryoRestrictedDir}
    $script:raceFor = $null; $script:raceAcl = $false
    function New-CryoRestrictedDir($path, $extraSid) {
        if ($script:raceFor -and $path -eq $script:raceFor) {                        # a non-admin wins the race
            New-Item -ItemType Directory -Path $path | Out-Null
            if ($script:raceAcl) { & icacls.exe $path /grant '*S-1-5-32-545:(OI)(CI)M' | Out-Null }
        }
        & $origNew $path $extraSid
    }
    $script:raceFor = Join-Path $root 'race1'                      # the state directory itself
    $threw = $null
    try { [void](New-CryoDownloadDir (Join-Path $root 'race1\download') $null) } catch { $threw = $_.Exception.Message }
    Check ($threw -match 'not trusted') "race: a state directory created by someone else in the gap is refused ($threw)"
    Check (-not (Test-Path -LiteralPath (Join-Path $root 'race1\download'))) 'race: nothing was created below the untrusted directory'
    $rb2 = Join-Path $root 'race2'
    & $origNew $rb2 $me                                            # a trusted state directory (the test SID is blessed)
    $script:raceFor = Join-Path $rb2 'download'                    # the download directory is pre-created, Users may write
    $script:raceAcl = $true
    $threw = $null
    try { [void](New-CryoDownloadDir (Join-Path $rb2 'download') $me) } catch { $threw = $_.Exception.Message }
    Check ($threw -match 'not trusted' -and $threw -match 'S-1-5-32-545') "race: a download directory created by someone else in the gap is refused ($threw)"
    $script:raceFor = $null; $script:raceAcl = $false
    Set-Item -Path function:New-CryoRestrictedDir -Value $origNew   # the real function again

    # ---- a failed delete says where the MSI was left; no exit-code change (re-verifier INFO) ----
    $ld = Join-Path $base 'locked'
    New-Item -ItemType Directory -Path $ld -Force | Out-Null
    $lf = Join-Path $ld 'cryobackup-agent.msi'
    $hold = [IO.File]::Open($lf, [IO.FileMode]::Create, [IO.FileAccess]::Write, [IO.FileShare]::None)
    $script:said = @()
    try { Remove-CryoDownloadDir $ld } finally { $hold.Dispose() }
    Check ((Test-Path -LiteralPath $lf) -and ($script:said -join ' ') -match 'warning: the downloaded MSI could not be deleted and was left in' -and ($script:said -join ' ').Contains($ld)) 'a delete that fails prints a warning naming the directory that was left'
    $script:said = @()
    Remove-CryoDownloadDir $ld
    Check (-not (Test-Path -LiteralPath $ld) -and -not (($script:said -join ' ') -match 'warning')) 'a delete that succeeds prints no warning'
    New-Item -ItemType Directory -Path $base -Force | Out-Null

    # ---- exact publisher comparison: ordinal, no invisible characters (round 4 MEDIUM / LOW) ----
    function CnName($t) { NameBytes @((Rdn @(Atv $oidCN (Utf8 $t) 0x0C))) }
    $ss = "Stra" + [char]0xDF + "e GmbH"
    Check (-not (Accepts (CnName $ss) 'Strasse GmbH')) 'ordinal: CN "Stra<sharp s>e GmbH" does not match "Strasse GmbH"'
    Check (Accepts (CnName $ss) $ss) 'ordinal: the same CN matches itself'
    Check (Accepts (CnName 'Example Corp') 'EXAMPLE CORP') 'ordinal ignore-case: still case-insensitive'
    foreach ($inv in @(@('soft hyphen', [char]0x00AD), @('RLO', [char]0x202E), @('ZWJ', [char]0x200D), @('BOM', [char]0xFEFF), @('ZWSP', [char]0x200B), @('LRM', [char]0x200E))) {
        $mid = CnName ("Exam" + $inv[1] + "ple Corp"); $lead = CnName ([string]$inv[1] + "Example Corp")
        Check (-not (Accepts $mid 'Example Corp') -and -not (Accepts $lead 'Example Corp')) "invisible $($inv[0]) in a CN never matches the visible name"
        Check ((Vals $mid 'CN') -eq '' -and -not (Accepts $mid ("Exam" + $inv[1] + "ple Corp"))) "invisible $($inv[0]): the value is dropped, even a publisher with the same character does not match"
    }
    Check ((Vals (NameBytes @((Rdn @(Atv $oidO (Utf8 "Example$([char]0x2029)Corp") 0x0C)))) 'O') -eq '') 'a paragraph separator (Zp) in an O is dropped'
    Check ((Vals (CnName ("Example" + [char]0xFFFD + "Corp")) 'CN') -eq '') 'U+FFFD in a CN is dropped'
    Check ((Vals (CnName ("Smile " + [char]::ConvertFromUtf32(0x1F600))) 'CN') -ne '') 'a valid surrogate pair (astral character) is kept'
    if (-not (Get-Command Test-CryoPlainText -ErrorAction SilentlyContinue)) { Check $false 'Test-CryoPlainText exists' }
    else {
        Check (-not (Test-CryoPlainText ("a" + [char]0xD800))) 'plain text: a lone high surrogate is refused'
        Check (-not (Test-CryoPlainText ([char]0xDC00 + "a"))) 'plain text: a lone low surrogate is refused'
        Check ((Test-CryoPlainText 'Example Corp, Inc. (Test) ' + [char]0xE9) -and (Test-CryoPlainText '')) 'plain text: ordinary text and the empty string are fine'
    }

    # ---- ownership and DACL of what the wrapper creates (round 4 item 3) ----
    $gocfg = Join-Path $PSScriptRoot '..\..\..\internal\agent\config\config.go'
    if (-not (Get-Command Get-CryoDirSddl -ErrorAction SilentlyContinue)) { Check $false 'Get-CryoDirSddl exists' }
    else {
        function AgentAccepts($sddl) {      # a port of config.CheckStateSDDL: owner SY or BA, protected DACL, exactly the two full-control ACEs
            if ($sddl -notmatch '^O:([^GD]+?)(G:[^D]*?)?D:(.*)$') { return 'unparsable' }
            if ($Matches[1] -notin 'SY', 'BA') { return "owner $($Matches[1])" }
            $dacl = $Matches[3]; $i = $dacl.IndexOf('(')
            if ($i -lt 0) { return 'empty DACL' }
            if (-not $dacl.Substring(0, $i).Contains('P')) { return 'not protected' }
            $aces = $dacl.Substring($i)
            if ($aces -ne '(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)' -and $aces -ne '(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)') { return "DACL $aces" }
            return $null
        }
        $prod = Get-CryoDirSddl $null $null
        Check ($prod -eq 'O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)') "the wrapper's descriptor is O:BA + the protected SY/BA DACL ($prod)"
        Check ($null -eq (AgentAccepts $prod)) "the agent's rule (ported) accepts the wrapper's descriptor as is"
        Check ($null -eq (AgentAccepts 'O:SYG:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)') -and (AgentAccepts 'O:S-1-5-21-1-2-3-1001D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)') -match 'owner') 'the ported rule accepts the agent SDDL and refuses a user owner (so it can fail)'
        if (Test-Path -LiteralPath $gocfg) {
            $go = [IO.File]::ReadAllText($gocfg)
            if ($go -match 'SDDLStateDir\s*=\s*"([^"]+)"') {
                $goDacl = $Matches[1].Substring($Matches[1].IndexOf('D:'))
                Check ($prod.Substring($prod.IndexOf('D:')) -eq $goDacl) "the wrapper's DACL equals the agent's SDDLStateDir DACL read from config.go ($goDacl)"
                Check ($null -eq (AgentAccepts $Matches[1])) 'the ported rule accepts config.go SDDLStateDir (sanity)'
            } else { Check $false 'SDDLStateDir found in config.go' }
        } else { Say 'skip: internal/agent/config/config.go not found next to the wrapper' }
        Check ((AgentAccepts (Get-CryoDirSddl $me $null)) -match 'owner|DACL') 'the tests-only extra ACE would be refused by the agent (it is never used by the wrapper)'
        # what Windows stores for a directory created with this descriptor (owner = the test user: the only owner an unelevated user may assign)
        $rt = Join-Path $root 'sddl-roundtrip'
        $secRt = New-Object Security.AccessControl.DirectorySecurity
        $secRt.SetSecurityDescriptorSddlForm((Get-CryoDirSddl $null $me))
        [void][IO.Directory]::CreateDirectory($rt, $secRt)
        $stored = (Get-Acl -LiteralPath $rt).Sddl
        $storedDacl = $stored.Substring($stored.IndexOf('D:'))
        Check ($storedDacl -eq 'D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)') "Windows stores exactly the agent's DACL ($storedDacl)"
        Check ((AgentAccepts ("O:BA" + $storedDacl)) -eq $null -and (AgentAccepts $stored) -match 'owner') 'stored DACL passes the agent rule; the user owner is the only difference'
        # the owner in the descriptor is honoured at creation (not the process default)
        $own = Join-Path $root 'own-honoured'
        New-CryoRestrictedDir $own $null $me
        Check ((Get-Acl -LiteralPath $own).GetOwner([Security.Principal.SecurityIdentifier]).Value -eq $me) 'New-CryoRestrictedDir applies the descriptor owner at creation'
        # the real thing: the wrapper creates its state root with owner BA
        $elev = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
        $own2 = Join-Path $root 'own2\download'
        $threw = $null; $dir2 = $null
        try { $dir2 = New-CryoDownloadDir $own2 $null } catch { $threw = $_.Exception.Message }
        if ($elev) {
            $ow = (Get-Acl -LiteralPath (Split-Path -Parent $own2)).GetOwner([Security.Principal.SecurityIdentifier]).Value
            Check ($dir2 -and $ow -eq 'S-1-5-32-544') "elevated: the state root is owned by BUILTIN\Administrators ($ow) and the re-check passes"
        } else {
            Check ($threw -match 'not trusted' -and $threw -match 'owned by') "unelevated: Windows will not assign BA as owner, so the wrapper refuses loudly instead of leaving a user-owned root ($threw)"
            Say 'NOT RUN (needs an elevated token): creating the state root with owner BUILTIN\Administrators and reading it back; the SetOwner fallback; the owner policy "object creator"'
        }
    }

    # ---- restricted ACL (the production DACL, no extra SID) -----------------------
    $acl = Join-Path $root 'acltest'
    New-CryoRestrictedDir $acl $null
    $a = Get-Acl -LiteralPath $acl
    $ids = @($a.Access | ForEach-Object { $_.IdentityReference.Translate([Security.Principal.SecurityIdentifier]).Value })
    Check ($a.AreAccessRulesProtected) 'restricted dir: DACL is protected (no inheritance)'
    Check ($ids.Count -eq 2 -and $ids -contains 'S-1-5-18' -and $ids -contains 'S-1-5-32-544') "restricted dir: only SYSTEM and Administrators ($($ids -join ','))"
    Check (-not ($a.Access | Where-Object { $_.FileSystemRights -ne 'FullControl' })) 'restricted dir: both are FullControl'
    & icacls.exe $acl /grant "*${me}:(OI)(CI)F" | Out-Null      # test cleanup only: the owner takes its own directory back

    # ---- the self-update's rollback copy in update\current (ADR 0041) -------------
    function Files($d) { @(Get-ChildItem -LiteralPath $d -Force -File -ErrorAction SilentlyContinue | ForEach-Object { $_.Name } | Sort-Object) }
    $rbMsi = Join-Path $root 'rb-new.msi'
    New-TestMsi $rbMsi '1.2.4'
    $rbSha = Sha ([IO.File]::ReadAllBytes($rbMsi))
    $sr = Join-Path $root 'rbstate'
    New-CryoRestrictedDir $sr $me                                   # an installed agent's state directory
    $cur = Join-Path $sr 'update\current'

    # in flight: handoff.json present -> nothing touched, not an error
    New-CryoRestrictedDir (Join-Path $sr 'update') $me
    Set-Content -LiteralPath (Join-Path $sr 'update\handoff.json') -Value '{}'
    $c = Set-CryoRollbackCopy $rbMsi $rbSha '1.2.4' $sr $me
    Check ($c.Skipped -and -not $c.Error -and ($c.Notes -join ' ') -match 'in flight' -and -not (Test-Path -LiteralPath $cur)) 'rollback copy: update\handoff.json present -> update\ left alone, said so, no error'
    Remove-Item -LiteralPath (Join-Path $sr 'update\handoff.json')
    Remove-Item -LiteralPath (Join-Path $sr 'update') -Recurse -Force

    # first placement: update and current are missing and created restricted
    $c = Set-CryoRollbackCopy $rbMsi $rbSha '1.2.4' $sr $me
    Check (-not $c.Error -and -not $c.Skipped) "rollback copy: placed without an error ($($c.Error))"
    Check ((Files $cur) -join '|' -eq 'cryobackup-agent-1.2.4.msi') "rollback copy: update\current holds exactly cryobackup-agent-1.2.4.msi ($((Files $cur) -join '|'))"
    Check ((Sha ([IO.File]::ReadAllBytes((Join-Path $cur 'cryobackup-agent-1.2.4.msi')))) -eq $rbSha) 'rollback copy: the placed file is the verified MSI, byte for byte'
    Check ((Get-CryoMsiVersion (Join-Path $cur 'cryobackup-agent-1.2.4.msi')) -eq [version]'1.2.4') 'rollback copy: the placed file reads as ProductVersion 1.2.4 (what the agent matches)'
    Check ($null -eq (Test-CryoDirTrust (Join-Path $sr 'update') $me) -and $null -eq (Test-CryoDirTrust $cur $me)) 'rollback copy: the created update and current directories pass the state-directory rule'
    $a = Get-Acl -LiteralPath $cur
    Check ($a.AreAccessRulesProtected) 'rollback copy: update\current has a protected DACL'
    Check (($c.Notes -join ' ') -match 'placed the rollback copy' -and ($c.Notes -join ' ') -match 'created') 'rollback copy: says what it did (created, placed)'

    # idempotent: the same MSI again -> kept, nothing copied
    $before = (Get-Item -LiteralPath (Join-Path $cur 'cryobackup-agent-1.2.4.msi')).LastWriteTimeUtc
    $c = Set-CryoRollbackCopy $rbMsi $rbSha '1.2.4' $sr $me
    Check (-not $c.Error -and ($c.Notes -join ' ') -match 'already this MSI' -and (Files $cur).Count -eq 1 -and (Get-Item -LiteralPath (Join-Path $cur 'cryobackup-agent-1.2.4.msi')).LastWriteTimeUtc -eq $before) 'rollback copy: a second run keeps the copy as it is'

    # an agent-kept copy under another name with these bytes is kept; an MSI of another version is removed
    Rename-Item -LiteralPath (Join-Path $cur 'cryobackup-agent-1.2.4.msi') -NewName 'agent-kept.msi'
    New-TestMsi (Join-Path $cur 'cryobackup-agent-1.2.3.msi') '1.2.3'
    Set-Content -LiteralPath (Join-Path $cur 'notes.txt') -Value 'not an msi'
    $c = Set-CryoRollbackCopy $rbMsi $rbSha '1.2.4' $sr $me
    Check (-not $c.Error -and (Files $cur) -join '|' -eq 'agent-kept.msi|notes.txt') "rollback copy: an MSI with the same bytes is kept under its name; the MSI of another version is removed, other files stay ($((Files $cur) -join '|'))"
    Check (($c.Notes -join ' ') -match 'removed 1 MSI\(s\) of another version') 'rollback copy: says how many MSIs of another version it removed'

    # an upgrade: the new MSI is placed first, then the older one (and a stale partial) removed
    $rbMsi2 = Join-Path $root 'rb-newer.msi'
    New-TestMsi $rbMsi2 '1.2.5'
    $rbSha2 = Sha ([IO.File]::ReadAllBytes($rbMsi2))
    Set-Content -LiteralPath (Join-Path $cur 'cryobackup-agent-0123.partial') -Value 'left by a crashed run'
    $c = Set-CryoRollbackCopy $rbMsi2 $rbSha2 '1.2.5' $sr $me
    Check (-not $c.Error -and (Files $cur) -join '|' -eq 'cryobackup-agent-1.2.5.msi|notes.txt') "rollback copy: after an upgrade only the new version's MSI remains ($((Files $cur) -join '|'))"

    # the name is taken by a same-version MSI with other bytes (the agent's own copy, or a rebuilt
    # package): the new copy gets a new name, and the same-version file the wrapper did not place stays
    Remove-Item -LiteralPath (Join-Path $cur 'cryobackup-agent-1.2.5.msi')
    New-TestMsi (Join-Path $cur 'cryobackup-agent-1.2.4.msi') '1.2.4.7'                 # same X.Y.Z, other bytes
    $agentSha = Sha ([IO.File]::ReadAllBytes((Join-Path $cur 'cryobackup-agent-1.2.4.msi')))
    [IO.File]::WriteAllBytes((Join-Path $cur 'unreadable.msi'), $unsigned)              # no readable ProductVersion
    $c = Set-CryoRollbackCopy $rbMsi $rbSha '1.2.4' $sr $me
    $names = @(Files $cur | Where-Object { $_ -like '*.msi' })
    $placed = @($names | Where-Object { $_ -match '^cryobackup-agent-1\.2\.4-[0-9a-f]{8}\.msi$' })
    Check (-not $c.Error -and $placed.Count -eq 1 -and (Sha ([IO.File]::ReadAllBytes((Join-Path $cur $placed[0])))) -eq $rbSha) "rollback copy: a taken name with other bytes gets a new name ($($names -join '|'))"
    Check ($names -contains 'cryobackup-agent-1.2.4.msi' -and (Sha ([IO.File]::ReadAllBytes((Join-Path $cur 'cryobackup-agent-1.2.4.msi')))) -eq $agentSha) 'rollback copy: a same-version MSI the wrapper did not place is never removed (it may be the copy a hand-off recorded)'
    Check ($names -contains 'unreadable.msi') 'rollback copy: an MSI whose version cannot be read is not removed'
    Remove-Item -LiteralPath (Join-Path $cur 'unreadable.msi'), (Join-Path $cur 'cryobackup-agent-1.2.4.msi')

    # a copy that does not match the verified hash (the source changed): warning, the temp file goes, the old copy stays
    $keepName = $placed[0]
    $c = Set-CryoRollbackCopy $rbMsi2 ('0' * 64) '1.2.5' $sr $me
    Check ($c.Error -match 'not placed' -and $c.Error -match '1038' -and (Files $cur) -join '|' -eq "$keepName|notes.txt") "rollback copy: a copy that fails its check is an error text, leaves no partial file and keeps the existing copy ($((Files $cur) -join '|'))"
    # a missing source: warning, nothing removed
    $c = Set-CryoRollbackCopy (Join-Path $root 'gone.msi') $rbSha '1.2.4' $sr $me
    Check ($c.Error -match 'not placed' -and (Files $cur) -join '|' -eq "$keepName|notes.txt") 'rollback copy: a missing source is an error text and removes nothing'

    # a hand-off that starts while the copy is placed (handoff.json appears after the first check):
    # the copy is placed, nothing is removed. Get-FileHash is wrapped to plant handoff.json when the
    # placed file is checked, the step right before the removal.
    $rbMsi3 = Join-Path $root 'rb-race.msi'
    New-TestMsi $rbMsi3 '1.2.6'
    $rbSha3 = Sha ([IO.File]::ReadAllBytes($rbMsi3))
    $script:plantHandoff = Join-Path $sr 'update\handoff.json'
    function Get-FileHash($LiteralPath, $Algorithm) {
        if ($script:plantHandoff -and "$LiteralPath" -like '*\cryobackup-agent-1.2.6.msi') { Set-Content -LiteralPath $script:plantHandoff -Value '{}' }
        Microsoft.PowerShell.Utility\Get-FileHash -LiteralPath $LiteralPath -Algorithm $Algorithm
    }
    try { $c = Set-CryoRollbackCopy $rbMsi3 $rbSha3 '1.2.6' $sr $me } finally { Remove-Item -Path function:Get-FileHash; $script:plantHandoff = $null }
    Check (-not $c.Error -and (Test-Path -LiteralPath (Join-Path $sr 'update\handoff.json')) -and (Files $cur) -join '|' -eq "$keepName|cryobackup-agent-1.2.6.msi|notes.txt") "rollback copy: a hand-off that began during the run: the copy is placed, the other-version MSI is NOT removed ($((Files $cur) -join '|'))"
    Check (($c.Notes -join ' ') -match 'no older MSI is removed') 'rollback copy: says it removed nothing because a self-update started'
    Remove-Item -LiteralPath (Join-Path $sr 'update\handoff.json'), (Join-Path $cur 'cryobackup-agent-1.2.6.msi')

    # untrusted update\current (Users may write): refused, unchanged
    $sr2 = Join-Path $root 'rbstate2'
    New-CryoRestrictedDir $sr2 $me
    New-CryoRestrictedDir (Join-Path $sr2 'update') $me
    New-CryoRestrictedDir (Join-Path $sr2 'update\current') $me
    & icacls.exe (Join-Path $sr2 'update\current') /grant '*S-1-5-32-545:(OI)(CI)M' | Out-Null
    $sd = (Get-Acl -LiteralPath (Join-Path $sr2 'update\current')).Sddl
    $c = Set-CryoRollbackCopy $rbMsi $rbSha '1.2.4' $sr2 $me
    Check ($c.Error -match 'not trusted' -and $c.Error -match 'S-1-5-32-545' -and (Files (Join-Path $sr2 'update\current')).Count -eq 0 -and (Get-Acl -LiteralPath (Join-Path $sr2 'update\current')).Sddl -eq $sd) 'rollback copy: an untrusted update\current is refused, not re-ACLed, nothing copied'
    # update\ is a junction: refused
    $sr3 = Join-Path $root 'rbstate3'
    New-CryoRestrictedDir $sr3 $me
    & cmd.exe /c mklink /J "$(Join-Path $sr3 'update')" "$(Join-Path $sr 'update')" | Out-Null
    $c = Set-CryoRollbackCopy $rbMsi $rbSha '1.2.4' $sr3 $me
    Check ($c.Error -match 'reparse point') 'rollback copy: update\ as a junction is refused'
    # an untrusted state root is refused before anything is created in it
    $sr4 = Join-Path $root 'rbstate4'
    New-Item -ItemType Directory -Path $sr4 | Out-Null
    $c = Set-CryoRollbackCopy $rbMsi $rbSha '1.2.4' $sr4 $null
    Check ($c.Error -match 'not trusted' -and -not (Test-Path -LiteralPath (Join-Path $sr4 'update'))) 'rollback copy: an untrusted state directory is refused and nothing is created in it'

    # Resolve-CryoMsi hands over the hash and whether the signature is Valid
    $r = Resolve $local $unsignedSha '' '1'
    Check (-not $r.Error -and $r.Sha256 -eq $unsignedSha -and $r.Signed -eq $false) 'Resolve-CryoMsi: an unsigned lab MSI reports its SHA-256 and Signed = false (no rollback copy is placed for it)'
    if ($haveSigned) {
        $r = Resolve $signedSrc '' '' ''
        Check (-not $r.Error -and $r.Signed -eq $true -and $r.Sha256 -eq (Sha ([IO.File]::ReadAllBytes($signedSrc)))) 'Resolve-CryoMsi: a Valid-signed file reports Signed = true and its SHA-256'
    }
    # the main flow places the copy only from the verified, signed MSI and never fails the run for it
    Check ($wtext.Contains('$copy = Set-CryoRollbackCopy $MsiPath $MsiSha $pkgVersion $StateRoot $null') -and $wtext.Contains('elseif (-not $MsiSigned)')) 'wrapper: the main flow calls Set-CryoRollbackCopy with the verified MSI and skips an unsigned one'
    Check (-not $wtext.Contains('does not update itself: run this script')) 'wrapper header: no longer says the agent does not update itself'

    # ---- Done: cleanup on the exit path, in a child process ------------------------
    $dd = Join-Path $base 'donecheck'
    New-Item -ItemType Directory -Path $dd -Force | Out-Null
    Set-Content -LiteralPath (Join-Path $dd 'cryobackup-agent.msi') -Value 'x'
    $env:CRYO_ENROLL_TOKEN = 'must-be-cleared'
    $child = Join-Path $root 'done-child.ps1'
    $code = @"
$text_Say
$(( $ast.Find({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Remove-CryoDownloadDir' }, $true)).Extent.Text)
$text_Done
`$EnrollToken = 'secret'
`$DownloadDir = '$dd'
Done 2 'bad input'
"@
    Set-Content -LiteralPath $child -Value $code
    $out = & powershell -NoProfile -ExecutionPolicy Bypass -File $child
    Check ($LASTEXITCODE -eq 2) "Done 2 exits 2 (got $LASTEXITCODE)"
    Check (-not (Test-Path -LiteralPath $dd)) 'Done removes the download directory'
    Check (($out -join ' ') -notmatch 'secret|must-be-cleared') 'Done prints no token'
    $env:CRYO_ENROLL_TOKEN = $null
}
catch { Check $false "the test run aborted: $($_.Exception.Message) at line $($_.InvocationInfo.ScriptLineNumber)" }
finally {
    try { (New-Object Net.WebClient).DownloadString("${prefix}__stop") | Out-Null } catch { }
    Start-Sleep -Milliseconds 300
    $srv.Dispose()
    & icacls.exe $root /grant "*${me}:(OI)(CI)F" /T /C /Q 2>&1 | Out-Null     # restricted test directories shut their owner out
    Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
}

# ---- report ------------------------------------------------------------------
if ($script:failed -gt 0) { Say "$($script:failed) of $($script:count) case(s) failed"; exit 6 }
Say "all $($script:count) cases passed"
exit 0
