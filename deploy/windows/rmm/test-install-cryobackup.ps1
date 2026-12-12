# test-install-cryobackup.ps1 - unit and localhost checks of the RMM wrapper's MSI source logic (PL-O).
#
#   powershell -NoProfile -ExecutionPolicy Bypass -File deploy\windows\rmm\test-install-cryobackup.ps1
#
# Loads only the source functions of install-cryobackup.ps1 (parsed, not run: the
# wrapper itself needs elevation and an MSI) and checks them: the URL gate (scheme,
# http only with InsecureLab, no credentials or query), the .sha256 sidecar (missing,
# malformed, mismatching), an explicit MsiSha256, the Authenticode signature rule
# (unsigned refused unless InsecureLab), the MsiPublisher rule, the restricted
# download directory, and the cleanup on exit. Downloads come from an HttpListener on
# 127.0.0.1 only, serving files generated here: nothing leaves this machine, nothing
# is installed, and no elevation is needed. The one thing it cannot cover without a
# certificate bound to a local port is a real TLS handshake; the https gate itself is
# covered. Needs no test framework.
#
# Exit codes: 0 every case passed, 2 a function was not found or the local server did
# not start, 6 a case failed.

$Wrapper = $env:CRYO_WRAPPER   # optional: the wrapper to check; default .\install-cryobackup.ps1
if (-not $Wrapper) { $Wrapper = Join-Path $PSScriptRoot 'install-cryobackup.ps1' }

function Say($m) { Write-Host "test-install-cryobackup: $m" }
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
        'Resolve-CryoMsi', 'Invoke-Com', 'Get-CryoMsiVersion', 'Get-CryoMsiAction', 'Done', 'Say'
foreach ($name in $want) {
    $fn = $ast.Find({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $name }, $true)
    if (-not $fn) { Say "$name is not defined in $Wrapper"; exit 2 }
    if ($name -in 'Done', 'Say') { Set-Variable -Name "text_$name" -Value $fn.Extent.Text; continue }   # Done exits: run only in a child
    . ([scriptblock]::Create($fn.Extent.Text))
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

    # ---- restricted ACL (the production DACL, no extra SID) -----------------------
    $acl = Join-Path $root 'acltest'
    New-CryoRestrictedDir $acl $null
    $a = Get-Acl -LiteralPath $acl
    $ids = @($a.Access | ForEach-Object { $_.IdentityReference.Translate([Security.Principal.SecurityIdentifier]).Value })
    Check ($a.AreAccessRulesProtected) 'restricted dir: DACL is protected (no inheritance)'
    Check ($ids.Count -eq 2 -and $ids -contains 'S-1-5-18' -and $ids -contains 'S-1-5-32-544') "restricted dir: only SYSTEM and Administrators ($($ids -join ','))"
    Check (-not ($a.Access | Where-Object { $_.FileSystemRights -ne 'FullControl' })) 'restricted dir: both are FullControl'
    & icacls.exe $acl /grant "*${me}:(OI)(CI)F" | Out-Null      # test cleanup only: the owner takes its own directory back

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
    Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
}

# ---- report ------------------------------------------------------------------
if ($script:failed -gt 0) { Say "$($script:failed) of $($script:count) case(s) failed"; exit 6 }
Say "all $($script:count) cases passed"
exit 0
