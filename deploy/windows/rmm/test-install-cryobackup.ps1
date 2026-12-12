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
        'Test-CryoSignature', 'Set-CryoTls', 'Save-CryoUrl', 'New-CryoRestrictedDir', 'New-CryoDownloadDir', 'Resolve-CryoMsi', 'Done', 'Say'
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
