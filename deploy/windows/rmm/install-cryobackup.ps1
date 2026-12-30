# install-cryobackup.ps1 - install, upgrade or enroll the CryoBackup agent from an RMM.
#
# Runs as SYSTEM (or an elevated administrator). Idempotent: run it as often as
# you like; it installs when the agent is missing, upgrades when the package is
# newer, repairs when the installed version is the package's but restic.exe or
# cryo-agent.exe is gone, enrolls when a token is given and the device is not
# enrolled yet, and otherwise only reports. After an install or upgrade, and when the installed
# version is the package's, it leaves the MSI where the agent's self-update
# looks for its rollback copy (below).
#
# The enrollment token is never put on a command line, in an environment
# variable or in a file, and never printed: the MSI is installed through the
# Windows Installer API (MsiInstallProduct) from this process, not by starting
# msiexec.exe with TOKEN=... in its arguments, and a later enrollment writes it
# to the stdin of "cryo-agent.exe msi-configure", as the MSI itself does. (If
# the RMM puts the token into CRYO_ENROLL_TOKEN rather than a script variable,
# that environment variable is the RMM's doing; this script clears it.)
#
# Where the MSI comes from: MsiPath is a local or UNC path, or an https:// URL
# (for example https://<console-host>/agent/cryobackup-agent.msi, a stable name
# that always serves the latest signed installer). Point every RMM run at that
# one URL and a re-run upgrades the agent to whatever the URL serves, with no
# change to the RMM script variables. The script downloads on every run (the
# installer is about 14 MB; there is no cache), then applies the usual rule:
# higher version upgrades, equal is current, lower is never applied.
#
# Self-update (ADR 0041). An agent built with the release trust anchors updates
# itself from the console; one built without them never does. The first
# self-updating agent reaches each PC through one run of this script, and the
# script stays the fallback: run it on a schedule from the RMM, and it brings
# back an agent whose self-update failed or was switched off.
#   - Rollback copy. Before it installs an update, the agent requires an MSI of
#     the version it runs in %ProgramData%\CryoBackup\update\current\ (Authenticode
#     Valid, signed by its publisher); without one it does not update (state
#     failed, reason internal, Event Log 1038). After an install or upgrade, and
#     when the installed version equals the package's, this script places the
#     MSI it verified there: under the state-directory rule below (an existing
#     CryoBackup, update or current directory must be trusted; a missing one is
#     created restricted), copied under a temporary name, checked (size and
#     SHA-256), renamed to cryobackup-agent-<version>.msi, checked again, and
#     only then are MSIs of another version removed (never one of the same
#     version, and nothing once update\handoff.json has appeared). An MSI already
#     there with the same SHA-256 is kept as it is. It says what it did.
#   - update\handoff.json present means a self-update is in flight: update\ is
#     left alone, the output says so, and the run does not fail for it.
#   - A copy that fails, an untrusted directory, or an MSI whose signature is
#     not Valid (a lab build) is a warning line, never a failed run: the agent
#     reports the missing copy until a later run places it.
#   - Repair. A missing restic.exe or cryo-agent.exe (a file deleted at a restart,
#     or by hand) is put back by Windows Installer from the package, when its
#     version is the installed one. While update\handoff.json is present the files
#     are the updater's to place: the run says so, repairs nothing and does not
#     fail for a missing restic.exe. That ends when the record is over three
#     hours old and the PC has been up that long: the updater gives up on a rollback
#     after 2 h 10 min, so such a record is taken as left over. A package older than the installed version
#     cannot repair it: exit 4, naming the version that can.
#   - A URL must be https://. Plain http:// is refused unless InsecureLab is '1'
#     (the same rule as ServerUrl). It must carry no credentials, query or
#     fragment. Redirects are followed one hop at a time (at most 4) and every
#     hop must be https too, so an https -> http -> https chain is refused.
#   - The download goes to a fresh directory under %ProgramData%\CryoBackup\download\
#     whose ACL is SYSTEM and Administrators only (never a %TEMP% another user
#     can write), over TLS 1.2 or newer (forced for Windows PowerShell 5.1). It
#     is deleted on every exit path. No enrollment token is involved in the
#     download: the token is neither sent to the URL nor written there.
#     An existing %ProgramData%\CryoBackup or download directory is used only if it
#     is owned by SYSTEM or Administrators, is not a link and grants write access
#     to nobody else (the agent's own state-directory rule); otherwise exit 2. The
#     script never re-ACLs a directory the agent owns. What it creates is owned
#     by BUILTIN\Administrators (set explicitly: an administrator's new objects can
#     otherwise be owned by that user's own SID, which the agent refuses) and has
#     exactly the DACL of the agent's state-directory rule (protected, SYSTEM and
#     Administrators full control, nothing else), so a state root created here
#     before the first install is accepted by the MSI and the agent. A folder a non-admin
#     pre-created there is refused the same way (exit 2, loudly) rather than
#     downloaded into: remove it, or fix its owner and ACL, as an administrator.
#     The directory is checked again after it is created or found, and so is the
#     fresh per-run directory. If the delete at exit fails (an antivirus scanner
#     holding the file), a warning names the directory that was left; the exit
#     code does not change.
#   - Hash. MsiSha256, when set, is the expected SHA-256 of the MSI (for a path
#     or a URL). When it is empty and MsiPath is a URL, the script fetches the
#     sidecar <url>.sha256 (first whitespace-separated token: 64 hex digits, so
#     "sha256sum" output works) and requires the download to match it. A missing
#     or unreadable or malformed sidecar is exit 2, never a silent skip. A hash
#     fetched from the same server proves only that the transfer was intact (not
#     that the server is honest), which is why the signature check below exists;
#     pin MsiSha256 in the RMM when you want a hash the server cannot change.
#   - Signature (URL and path alike). The MSI's Authenticode signature must be
#     Valid, else exit 2; only InsecureLab '1' accepts an unsigned or untrusted
#     lab build, and the output says so. MsiPublisher, when set, is the signer
#     certificate's subject CN or O that must match exactly (case-insensitive),
#     else exit 2. The name is read from the certificate's DER encoding, not from
#     a text rendering: only values of the CN and O attributes count, a value with
#     a control, format (soft hyphen, zero-width joiner, right-to-left override,
#     BOM ...), line or paragraph separator character, an unpaired surrogate or
#     U+FFFD never matches, and a name that is not plain DER matches nothing. The
#     comparison is ordinal and case-insensitive (no culture rules: "Strasse" is
#     not the sharp-s spelling); with MsiPublisher set an MSI without a signer certificate is
#     refused even in a lab. Set it: a signature from any trusted CA is Valid.
#     (Checking the signature may need the machine to reach the certificate
#     revocation servers.)
#
# Variables: set them as RMM script variables (the token as a secret / password
# variable); anything left unset falls back to the environment variable named.
#   $MsiPath      CRYO_MSI_PATH      path or https:// URL of cryobackup-agent.msi (required)
#   $MsiSha256    CRYO_MSI_SHA256    expected SHA-256 of that file (recommended; for a URL
#                                    the <url>.sha256 sidecar is used when this is empty)
#   $MsiPublisher CRYO_MSI_PUBLISHER required signer CN or O of the MSI (recommended)
#   $ServerUrl    CRYO_SERVER        console agent URL, https://host:port (with a token)
#   $EnrollToken  CRYO_ENROLL_TOKEN  enrollment token (secret; omit to install unenrolled)
#   $InsecureLab  CRYO_INSECURE_LAB  '1' allows a plain-http console or MSI URL and an
#                                    unsigned MSI, lab only
#   $LogPath      CRYO_MSI_LOG       verbose MSI log (default %windir%\Temp\cryobackup-install.log)
#
# Exit codes: 0 done (installed, upgraded, repaired, enrolled or already current; a
# rollback copy that could not be placed is a warning, not a failure),
# 1 not elevated or not 64-bit Windows, 2 bad input (an MSI path that is not
# there, a refused URL, a download or sidecar that fails, a hash mismatch, an
# MSI whose signature or publisher is refused), 3 the MSI failed, 4 the result
# did not verify (also: restic.exe or cryo-agent.exe is missing and this run could
# not put it back), 5 enrollment failed.

if (-not $MsiPath)     { $MsiPath     = $env:CRYO_MSI_PATH }
if (-not $MsiSha256)   { $MsiSha256   = $env:CRYO_MSI_SHA256 }
if (-not $MsiPublisher) { $MsiPublisher = $env:CRYO_MSI_PUBLISHER }
if (-not $ServerUrl)   { $ServerUrl   = $env:CRYO_SERVER }
if (-not $EnrollToken) { $EnrollToken = $env:CRYO_ENROLL_TOKEN }
$env:CRYO_ENROLL_TOKEN = $null   # read once; no child process inherits it
if (-not $InsecureLab) { $InsecureLab = $env:CRYO_INSECURE_LAB }
if (-not $LogPath)     { $LogPath     = $env:CRYO_MSI_LOG }
if (-not $LogPath)     { $LogPath     = Join-Path $env:windir 'Temp\cryobackup-install.log' }

$UpgradeCode = '{04B03054-481B-47AA-A586-4F275F1D5A51}'
$ServiceName = 'CryoBackup'
# The 64-bit Program Files also from a 32-bit RMM host (Program Files is not
# redirected for file access; only its name in $env:ProgramFiles differs).
$AgentExe    = Join-Path $env:ProgramW6432 'CryoBackup\cryo-agent.exe'
$ResticExe   = Join-Path $env:ProgramW6432 'CryoBackup\restic.exe'
# The agent's state directory (the service runs with --state-dir C:\ProgramData\CryoBackup).
$StateRoot   = Join-Path $env:ProgramData 'CryoBackup'

function Say($m) { Write-Output "cryobackup: $m" }

# Scrub: the token leaves this process's memory and environment on every exit,
# and the downloaded MSI (if any) is deleted with its directory.
$DownloadDir = $null
function Remove-CryoDownloadDir($dir) {
    if (-not $dir) { return }
    Remove-Item -LiteralPath $dir -Recurse -Force -ErrorAction SilentlyContinue -ErrorVariable rmErr
    if (Test-Path -LiteralPath $dir) {
        # no exit-code change: say where the MSI was left (our own path, under ProgramData)
        $why = ''
        if ($rmErr) { $why = " ($(@($rmErr)[0].Exception.Message))" }
        Say "warning: the downloaded MSI could not be deleted and was left in $dir$why; delete that directory as an administrator"
        return
    }
    # the "download" parent too when it is now empty (never the state directory)
    $parent = Split-Path -Parent $dir
    if ($parent -and (Test-Path -LiteralPath $parent) -and -not (Get-ChildItem -LiteralPath $parent -Force -ErrorAction SilentlyContinue)) {
        Remove-Item -LiteralPath $parent -Force -ErrorAction SilentlyContinue
    }
}
function Done($code, $m) {
    if ($m) { Say $m }
    $script:EnrollToken = $null
    $env:CRYO_ENROLL_TOKEN = $null
    Remove-CryoDownloadDir $script:DownloadDir
    exit $code
}

# ---- MSI source: path or https URL -------------------------------------------
# Everything below returns a value (an error text, or a result object) and never
# exits, so that deploy\windows\rmm\test-install-cryobackup.ps1 can run it
# without elevation. Notes are collected, not printed (Say writes to the output
# stream, which would become part of a function's return value).

# 'url' for anything that starts with a scheme and ://, else 'path' (C:\x, \\host\x).
function Get-CryoSourceKind($src) {
    if ($src -match '^[A-Za-z][A-Za-z0-9+.\-]*://') { return 'url' }
    return 'path'
}

# $null when the URL is acceptable, else why not. Never echoes the URL (it could
# carry credentials; those are refused here).
function Test-CryoUrl($url, $lab) {
    $u = $null
    if (-not [Uri]::TryCreate($url, [UriKind]::Absolute, [ref]$u)) { return 'MsiPath is not a valid URL' }
    if ($u.Scheme -eq 'http') {
        if ($lab -ne '1') { return 'MsiPath must start with https:// (plain http only with CRYO_INSECURE_LAB=1, lab only)' }
    } elseif ($u.Scheme -ne 'https') {
        return "MsiPath scheme '$($u.Scheme)' is not supported: use https://, or a local or UNC path"
    }
    if (-not $u.Host) { return 'MsiPath is not a valid URL (no host)' }
    if ($u.UserInfo -or $url.Contains('?') -or $url.Contains('#')) {
        return 'the MsiPath URL must not carry credentials, a query or a fragment (the hash sidecar is <url>.sha256)'
    }
    return $null
}

# The first whitespace-separated token of a .sha256 sidecar, upper-cased, when it
# is 64 hex digits; else $null.
function Get-CryoSha256FromText($text) {
    if ($null -eq $text) { return $null }
    $tok = @(($text -replace [string][char]0xFEFF, '') -split '\s+' | Where-Object { $_ })
    if ($tok.Count -gt 0 -and $tok[0] -match '^[0-9A-Fa-f]{64}$') { return $tok[0].ToUpperInvariant() }
    return $null
}

# One DER header at $pos inside $b[0..$end): @{ Tag; Start; Len; Next }. Throws on
# anything but plain DER: a high tag number, an indefinite or non-minimal length,
# a length of more than two bytes (a name is never 64 KB), or a value that runs
# past $end.
function Read-CryoDerHeader($b, $pos, $end) {
    if ($pos + 2 -gt $end) { throw 'DER: truncated header' }
    $tag = [int]$b[$pos]
    if (($tag -band 0x1F) -eq 0x1F) { throw 'DER: high tag number' }
    $len = [int]$b[$pos + 1]
    $p = $pos + 2
    if ($len -ge 0x80) {
        $n = $len -band 0x7F
        if ($n -eq 0 -or $n -gt 2) { throw 'DER: unsupported length form' }
        if ($p + $n -gt $end) { throw 'DER: truncated length' }
        $len = 0
        for ($i = 0; $i -lt $n; $i++) { $len = ($len -shl 8) -bor [int]$b[$p + $i] }
        $p += $n
        if ($len -lt 0x80 -or ($n -eq 2 -and $len -lt 0x100)) { throw 'DER: non-minimal length' }
    }
    if ($p + $len -gt $end) { throw 'DER: value runs past its container' }
    return @{ Tag = $tag; Start = $p; Len = $len; Next = $p + $len }
}

# The text of a DER string value, by its tag; strict, so bytes that do not belong
# to the type throw. Any other tag throws too.
function ConvertFrom-CryoDerString($b, $h) {
    $v = New-Object byte[] $h.Len
    [Array]::Copy($b, $h.Start, $v, 0, $h.Len)
    $thr = New-Object Text.EncoderExceptionFallback
    $dec = New-Object Text.DecoderExceptionFallback
    switch ($h.Tag) {
        0x0C { return (New-Object Text.UTF8Encoding($false, $true)).GetString($v) }                  # UTF8String
        0x13 { return [Text.Encoding]::GetEncoding('us-ascii', $thr, $dec).GetString($v) }            # PrintableString
        0x16 { return [Text.Encoding]::GetEncoding('us-ascii', $thr, $dec).GetString($v) }            # IA5String
        0x14 { return [Text.Encoding]::GetEncoding(28591, $thr, $dec).GetString($v) }                 # T61String, as Latin-1
        0x1E {                                                                                        # BMPString
            if ($v.Length % 2 -ne 0) { throw 'DER: odd BMPString length' }
            return (New-Object Text.UnicodeEncoding($true, $false, $true)).GetString($v)
        }
    }
    throw "DER: unsupported string type $($h.Tag)"
}

# $true when $text has none of: Cc, Cf, Zl, Zp, an unpaired surrogate, U+FFFD.
function Test-CryoPlainText($text) {
    $i = 0
    while ($i -lt $text.Length) {
        $c = $text[$i]
        if ([char]::IsHighSurrogate($c)) {
            if ($i + 1 -ge $text.Length -or -not [char]::IsLowSurrogate($text[$i + 1])) { return $false }
            $i += 2; continue
        }
        if ([char]::IsLowSurrogate($c) -or [int]$c -eq 0xFFFD) { return $false }
        $cat = [Globalization.CharUnicodeInfo]::GetUnicodeCategory($c)
        if ($cat -in 'Control', 'Format', 'LineSeparator', 'ParagraphSeparator') { return $false }
        $i++
    }
    return $true
}

# Values of one attribute ('CN' or 'O') of an X.500 subject, from the DER of the
# name itself (RawData of an X500DistinguishedName, or of a string that Windows
# parses into one), never from a text rendering of it. The name is walked as
# SEQUENCE OF RDN (SET OF SEQUENCE { OID, string }); only a value whose OID is
# 2.5.4.3 (CN) or 2.5.4.10 (O) is returned, decoded by its string tag. Fails
# closed: a name that is not plain DER, or has a CN or O of an unsupported string
# type, yields no values at all. A single value is left out when it contains a
# control character (Unicode Cc: CR, LF, NUL, TAB ...), a format character (Cf:
# soft hyphen, zero-width joiner, right-to-left override, BOM ...), a line or
# paragraph separator (Zl, Zp), an unpaired surrogate or U+FFFD. Other
# characters are returned as they are and the caller compares them exactly
# (ordinal, case-insensitive; see Test-CryoSignature).
function Get-CryoSubjectValues($dn, $attr) {
    if ($attr -ne 'CN' -and $attr -ne 'O') { return @() }
    $vals = @()
    try {
        if ($dn -is [string]) { $dn = New-Object Security.Cryptography.X509Certificates.X500DistinguishedName($dn) }
        $b = [byte[]]$dn.RawData
        $top = Read-CryoDerHeader $b 0 $b.Length
        if ($top.Tag -ne 0x30 -or $top.Next -ne $b.Length) { throw 'DER: not a Name' }
        $p = $top.Start
        while ($p -lt $top.Next) {
            $rdn = Read-CryoDerHeader $b $p $top.Next
            if ($rdn.Tag -ne 0x31 -or $rdn.Len -eq 0) { throw 'DER: not an RDN' }
            $q = $rdn.Start
            while ($q -lt $rdn.Next) {
                $atv = Read-CryoDerHeader $b $q $rdn.Next
                if ($atv.Tag -ne 0x30) { throw 'DER: not an AttributeTypeAndValue' }
                $oid = Read-CryoDerHeader $b $atv.Start $atv.Next
                if ($oid.Tag -ne 0x06) { throw 'DER: no attribute type' }
                $val = Read-CryoDerHeader $b $oid.Next $atv.Next
                if ($val.Next -ne $atv.Next) { throw 'DER: trailing bytes in an attribute' }
                # Every CN and O value is decoded, whichever one is asked for, so that
                # an undecodable one anywhere in the name fails the whole name.
                $kind = $null
                if ($oid.Len -eq 3 -and $b[$oid.Start] -eq 0x55 -and $b[$oid.Start + 1] -eq 0x04) {
                    if ($b[$oid.Start + 2] -eq 0x03) { $kind = 'CN' } elseif ($b[$oid.Start + 2] -eq 0x0A) { $kind = 'O' }
                }
                if ($kind) {
                    $text = ConvertFrom-CryoDerString $b $val
                    if ((Test-CryoPlainText $text) -and $kind -eq $attr) { $vals += $text }
                }
                $q = $atv.Next
            }
            $p = $rdn.Next
        }
    } catch {
        return @()
    }
    return $vals
}

# Judge a Get-AuthenticodeSignature result (anything with Status and
# SignerCertificate). Returns @{ Error = text or $null; Notes = @(...) }.
function Test-CryoSignature($sig, $publisher, $lab) {
    $r = New-Object psobject -Property @{ Error = $null; Notes = @() }
    $status = "$($sig.Status)"
    $cert = $sig.SignerCertificate
    $cn = ''
    $dn = $null
    if ($cert) { $dn = $cert.SubjectName; if (-not $dn) { $dn = "$($cert.Subject)" } }
    if ($cert) { $cn = (@(Get-CryoSubjectValues $dn 'CN') + @('(no CN)'))[0] }
    if ($status -ne 'Valid') {
        if ($lab -ne '1') {
            $r.Error = "the MSI's Authenticode signature is $status, not Valid: refusing it (CRYO_INSECURE_LAB=1 accepts an unsigned lab build, lab only)"
            return $r
        }
        $r.Notes += "the MSI's Authenticode signature is $status; accepted only because CRYO_INSECURE_LAB=1 (lab only)"
    }
    if ($publisher) {
        $want = $publisher.Trim()
        if (-not $cert) {
            $r.Error = "MsiPublisher (CRYO_MSI_PUBLISHER) is set but the MSI has no signer certificate: refusing it"
            return $r
        }
        $names = @(Get-CryoSubjectValues $dn 'CN') + @(Get-CryoSubjectValues $dn 'O')
        $hit = $false
        foreach ($n in $names) { if ([string]::Equals($n, $want, [StringComparison]::OrdinalIgnoreCase)) { $hit = $true } }   # ordinal: -ieq is culture-aware (ss = U+00DF, soft hyphens ignored)
        if (-not $hit) {
            $r.Error = "the MSI is signed by '$cn', which is not the required publisher (MsiPublisher / CRYO_MSI_PUBLISHER): refusing it"
            return $r
        }
        $r.Notes += "signer '$cn' matches MsiPublisher"
    }
    if ($status -eq 'Valid') { $r.Notes = @("MSI Authenticode signature is Valid (signer: $cn)") + @($r.Notes) }
    return $r
}

function Invoke-Com($obj, $name, $kind, $argv) { return $obj.GetType().InvokeMember($name, $kind, $null, $obj, $argv) }

# One value of an MSI's Property table, or $null when it cannot be read (not a
# Windows Installer package, no such file, no such property). The path goes to
# COM as a plain [string]: a PSObject-wrapped string (what Join-Path and a
# property of a result object can hand over) is DISP_E_TYPEMISMATCH. Every COM
# object is released before this returns, so the caller may delete the file.
function Get-CryoMsiProperty($path, $name) {
    $installer = $null; $db = $null; $view = $null; $rec = $null
    try {
        $installer = New-Object -ComObject WindowsInstaller.Installer
        $db = Invoke-Com $installer 'OpenDatabase' 'InvokeMethod' @([string]$path, 0)
        $view = Invoke-Com $db 'OpenView' 'InvokeMethod' @("SELECT ``Value`` FROM ``Property`` WHERE ``Property`` = '$name'")
        Invoke-Com $view 'Execute' 'InvokeMethod' $null | Out-Null
        $rec = Invoke-Com $view 'Fetch' 'InvokeMethod' $null
        if (-not $rec) { return $null }
        $text = [string](Invoke-Com $rec 'StringData' 'GetProperty' @(1))
        Invoke-Com $view 'Close' 'InvokeMethod' $null | Out-Null
        return $text
    } catch {
        return $null
    } finally {
        foreach ($o in @($rec, $view, $db, $installer)) {
            if ($o) { [void][Runtime.InteropServices.Marshal]::ReleaseComObject($o) }
        }
        [GC]::Collect(); [GC]::WaitForPendingFinalizers()
    }
}

# The ProductVersion of an MSI as a [version], or $null when it cannot be read.
function Get-CryoMsiVersion($path) {
    $text = Get-CryoMsiProperty $path 'ProductVersion'
    if (-not $text) { return $null }
    try { return [version]$text } catch { return $null }
}

# TLS 1.2 (and 1.3 where this .NET has it) only, for Windows PowerShell 5.1,
# whose default may still be TLS 1.0/1.1.
function Set-CryoTls {
    try { [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]3072 -bor [Net.SecurityProtocolType]12288 }
    catch { [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]3072 }
}

# A redirect target must be https (http only in a lab) and carry no credentials.
function Test-CryoRedirectTarget($uri, $lab) {
    if ($uri.Scheme -ne 'https' -and -not ($uri.Scheme -eq 'http' -and $lab -eq '1')) { return "the server redirected to a non-https URL ($($uri.Scheme)://$($uri.Host)): refusing it" }
    if ($uri.UserInfo) { return 'the server redirected to a URL with credentials: refusing it' }
    return $null
}

# GET $url into the new file $dest. Returns $null, or an error text. At most
# $maxBytes, within 10 minutes. Redirects are followed here, one hop at a time
# (at most 4), and every hop must pass Test-CryoRedirectTarget, so an
# https -> http -> https chain is refused at the http hop.
function Save-CryoUrl($url, $dest, $lab, $maxBytes) {
    $resp = $null
    try {
        $cur = $url
        for ($hop = 0; $hop -le 4; $hop++) {
            $req = [Net.HttpWebRequest]::Create($cur)
            $req.Method = 'GET'
            $req.Timeout = 60000
            $req.ReadWriteTimeout = 60000
            $req.UserAgent = 'CryoBackup-rmm-wrapper'
            $req.AllowAutoRedirect = $false
            $resp = $req.GetResponse()
            $code = [int]$resp.StatusCode
            if ($code -notin 301, 302, 303, 307, 308) { break }
            $loc = $resp.Headers['Location']
            $resp.Close(); $resp = $null
            if (-not $loc) { return 'the server sent a redirect without a Location' }
            $next = $null
            if (-not [Uri]::TryCreate([Uri]$cur, [string]$loc, [ref]$next)) { return 'the server sent an invalid redirect' }
            $e = Test-CryoRedirectTarget $next $lab
            if ($e) { return $e }
            $cur = $next.AbsoluteUri
        }
        if (-not $resp) { return 'too many redirects (more than 4)' }
        if ($code -ne 200) { return "the server answered $code" }
        $in = $resp.GetResponseStream()
        $out = [IO.File]::Open($dest, [IO.FileMode]::CreateNew, [IO.FileAccess]::Write, [IO.FileShare]::None)
        try {
            $buf = New-Object byte[] 81920
            $total = [long]0
            $deadline = (Get-Date).AddMinutes(10)
            while (($n = $in.Read($buf, 0, $buf.Length)) -gt 0) {
                $total += $n
                if ($total -gt $maxBytes) { return "the download is larger than $maxBytes bytes: refusing it" }
                if ((Get-Date) -gt $deadline) { return 'the download took longer than 10 minutes' }
                $out.Write($buf, 0, $n)
            }
            if ($total -eq 0) { return 'the server returned an empty file' }
        } finally { $out.Dispose(); $in.Dispose() }
    } catch {
        return "download failed: $($_.Exception.Message)"
    } finally { if ($resp) { $resp.Close() } }
    return $null
}

# The descriptor of every directory this script creates, as SDDL: owner
# BUILTIN\Administrators, a protected DACL with SYSTEM and Administrators full
# control, inherited by children. The DACL is exactly the one the agent's own
# state-directory rule accepts (internal/agent/config SDDLStateDir and
# CheckStateSDDL: owner SYSTEM or BA, protected, those two ACEs and nothing
# else), so a state root created here before the first install is accepted by
# the MSI and the agent, which then set SYSTEM as owner. The owner is explicit
# because an administrator's new objects can be owned by that user's own SID
# (the "default owner" policy), which the agent refuses. $extraSid and
# $ownerSid are for the tests only (an extra ACE; another owner).
function Get-CryoDirSddl($extraSid, $ownerSid) {
    $owner = 'BA'
    if ($ownerSid) { $owner = $ownerSid } elseif ($extraSid) { $owner = $extraSid }
    $sddl = 'O:' + $owner + 'D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)'
    if ($extraSid) { $sddl += '(A;OICI;FA;;;' + $extraSid + ')' }
    return $sddl
}

# Create $path (which must not exist) with that descriptor. Windows applies the
# owner only when the caller may assign it (an elevated administrator may assign
# BUILTIN\Administrators; otherwise: "This security ID may not be assigned as
# the owner"). In that case the directory is created with the DACL alone and the
# owner is set afterwards, best effort; Test-CryoDirTrust then judges the
# result, so an owner that could not be set is a loud refusal, never a silent
# one.
function New-CryoRestrictedDir($path, $extraSid, $ownerSid) {
    $sec = New-Object Security.AccessControl.DirectorySecurity
    $sec.SetSecurityDescriptorSddlForm((Get-CryoDirSddl $extraSid $ownerSid))
    try { [void][IO.Directory]::CreateDirectory($path, $sec) }
    catch {
        $full = Get-CryoDirSddl $extraSid $ownerSid
        $sec2 = New-Object Security.AccessControl.DirectorySecurity
        $sec2.SetSecurityDescriptorSddlForm($full.Substring($full.IndexOf('D:')))
        [void][IO.Directory]::CreateDirectory($path, $sec2)
        $o = New-Object Security.AccessControl.DirectorySecurity
        $o.SetOwner((New-Object Security.Principal.SecurityIdentifier('S-1-5-32-544')))
        try { [IO.Directory]::SetAccessControl($path, $o) } catch { }
    }
}

# $null when the existing directory $path may hold the download, else why not.
# Mirrors the agent's state-directory rule (internal/agent/config: owner SYSTEM
# or BUILTIN\Administrators, no reparse point, nobody else with write rights),
# but only reads: a directory that fails is reported, never re-ACLed. $extraSid
# is for the tests only (see New-CryoRestrictedDir).
function Test-CryoDirTrust($path, $extraSid) {
    $ok = @('S-1-5-18', 'S-1-5-32-544', 'S-1-3-0')            # SYSTEM, Administrators, CREATOR OWNER
    if ($extraSid) { $ok += $extraSid }
    try {
        $item = Get-Item -LiteralPath $path -Force -ErrorAction Stop
        if (-not $item.PSIsContainer) { return "$path is not a directory" }
        if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { return "$path is a reparse point (link or junction)" }
        $acl = Get-Acl -LiteralPath $path -ErrorAction Stop
        $owner = $acl.GetOwner([Security.Principal.SecurityIdentifier]).Value
        if ($owner -notin @('S-1-5-18', 'S-1-5-32-544') -and $owner -ne $extraSid) { return "$path is owned by $owner, not SYSTEM or Administrators" }
        # write, append, extended attributes, attributes, delete child, delete, change permissions, take ownership, generic write and all
        $write = 0x2 -bor 0x4 -bor 0x10 -bor 0x40 -bor 0x100 -bor 0x10000 -bor 0x40000 -bor 0x80000 -bor 0x40000000 -bor 0x10000000
        foreach ($ace in $acl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier])) {
            if ($ace.AccessControlType -ne 'Allow') { continue }
            $sid = $ace.IdentityReference.Value
            if ($sid -in $ok -or $sid.StartsWith('S-1-5-80-')) { continue }   # S-1-5-80-: NT SERVICE\*, TrustedInstaller
            if ([int]$ace.FileSystemRights -band $write) { return "$path grants write access to $sid" }
        }
    } catch {
        return "$path cannot be checked: $($_.Exception.Message)"
    }
    return $null
}

# A fresh restricted directory under $base (default %ProgramData%\CryoBackup\download);
# any missing ancestor up to the first existing one is created restricted too, so
# the state directory, when this runs before the first install, is already
# SYSTEM + Administrators only when the MSI finds it.
function New-CryoDownloadDir($base, $extraSid) {
    $parent = Split-Path -Parent $base
    $levels = @()                    # missing directories, top-down
    $d = $base
    while ($d -and -not (Test-Path -LiteralPath $d)) { $levels = @($d) + $levels; $d = Split-Path -Parent $d }
    # The state directory and the download directory are used only when trusted,
    # and never silently re-ACLed (the agent owns them). Each is checked after it
    # is found or created: CreateDirectory succeeds without changing anything when
    # someone created the folder between the Test-Path above and this call, so a
    # non-admin who pre-creates it gets exit 2 here, not a download into it.
    foreach ($c in @($parent, $base)) {
        if ($c -and ($levels -notcontains $c)) { Assert-CryoDirTrusted $c $extraSid }
    }
    foreach ($m in $levels) {
        New-CryoRestrictedDir $m $extraSid
        if ($m -eq $parent -or $m -eq $base) { Assert-CryoDirTrusted $m $extraSid }
    }
    $dir = Join-Path $base ([Guid]::NewGuid().ToString('N'))
    if (Test-Path -LiteralPath $dir) { throw "the download directory $dir already exists" }
    New-CryoRestrictedDir $dir $extraSid
    Assert-CryoDirTrusted $dir $extraSid
    return $dir
}

function Assert-CryoDirTrusted($path, $extraSid) {
    $e = Test-CryoDirTrust $path $extraSid
    if ($e) { throw "the directory is not trusted: $e. Remove it, or fix its owner and ACL (SYSTEM and Administrators only), as an administrator, then run this again" }
}

# Resolve MsiPath to a verified local file. Returns an object: Error (text or
# $null), Path (the file to install), Dir (the download directory to delete, or
# $null), Notes (lines to print).
function Resolve-CryoMsi($src, $sha256, $publisher, $lab, $base, $extraSid) {
    $r = New-Object psobject -Property @{ Error = $null; Path = $null; Dir = $null; Notes = @(); Sha256 = $null; Signed = $false }
    try {
        if (-not $src) { $r.Error = 'MsiPath (CRYO_MSI_PATH) is not set'; return $r }
        $expected = $null
        if ($sha256) { $expected = $sha256.Trim().ToUpperInvariant() }
        if ((Get-CryoSourceKind $src) -eq 'url') {
            $e = Test-CryoUrl $src $lab
            if ($e) { $r.Error = $e; return $r }
            Set-CryoTls
            if (-not $base) { $base = Join-Path $env:ProgramData 'CryoBackup\download' }
            try { $r.Dir = New-CryoDownloadDir $base $extraSid }
            catch { $r.Error = "cannot use the download directory under ${base}: $($_.Exception.Message)"; return $r }
            $file = Join-Path $r.Dir 'cryobackup-agent.msi'
            $e = Save-CryoUrl $src $file $lab 1073741824
            if ($e) { $r.Error = "the MSI at the MsiPath URL: $e"; return $r }
            $r.Notes += "downloaded the MSI ($((Get-Item -LiteralPath $file).Length) bytes)"
            if (-not $expected) {
                $side = $src + '.sha256'
                $sfile = Join-Path $r.Dir 'cryobackup-agent.msi.sha256'
                $e = Save-CryoUrl $side $sfile $lab 4096
                if ($e) { $r.Error = "no usable hash: the sidecar $side could not be fetched ($e). Refusing to install without a hash; publish the sidecar or set MsiSha256 (CRYO_MSI_SHA256)"; return $r }
                $expected = Get-CryoSha256FromText ([IO.File]::ReadAllText($sfile))
                if (-not $expected) { $r.Error = "the sidecar $side does not start with a 64-digit hex SHA-256: refusing it"; return $r }
                $r.Notes += 'using the .sha256 sidecar (it proves the transfer, not the server; the signature check below is what proves the publisher)'
            }
            $r.Path = [string]$file
        } else {
            if (-not (Test-Path -LiteralPath $src -PathType Leaf)) { $r.Error = 'MsiPath (CRYO_MSI_PATH) does not name the MSI'; return $r }
            $r.Path = [string](Resolve-Path -LiteralPath $src).Path
        }
        # Always hashed: the rollback copy (Set-CryoRollbackCopy) must be these bytes.
        $h = (Get-FileHash -LiteralPath $r.Path -Algorithm SHA256).Hash
        if ($expected) {
            if ($h -ne $expected) { $r.Error = "the MSI's SHA-256 is $h, expected ${expected}: refusing it"; return $r }
            $r.Notes += 'MSI SHA-256 matches'
        }
        $r.Sha256 = $h
        $sig = Get-AuthenticodeSignature -LiteralPath $r.Path
        $j = Test-CryoSignature $sig $publisher $lab
        $r.Notes += @($j.Notes)
        if ($j.Error) { $r.Error = $j.Error; return $r }
        $r.Signed = ("$($sig.Status)" -eq 'Valid')
    } catch {
        $r.Error = "unexpected error while preparing the MSI: $($_.Exception.Message)"
    }
    return $r
}

# ---- the self-update's rollback copy (ADR 0041) --------------------------------
# The agent's updater (internal/agent/updater, rollbackCopy) installs an update
# only while update\current\ under its state directory holds an MSI of the
# version it runs that passes Authenticode and its publisher check, so that its
# guard can put that version back. A self-update keeps that copy current; this
# places the first one (and replaces a lost one) from the MSI this run verified.
#
# Set-CryoRollbackCopy copies $msi (SHA-256 $sha256, ProductVersion $version)
# into <stateRoot>\update\current\. Returns @{ Error; Notes; Skipped }: Error
# is a warning for the caller to print (never a failed run), Skipped is $true
# when a self-update is in flight and nothing was touched. Order, so that the
# directory never lacks a usable copy: the directories are trusted (an existing
# one is checked, never re-ACLed; a missing one is created restricted and
# checked); an MSI already there with these bytes is kept; otherwise the file is
# copied to a name the agent does not read (not *.msi), checked (size and
# SHA-256), renamed to cryobackup-agent-<version>.msi (a new name when that one
# is taken), checked again; only then are older MSIs removed. Removal is narrow,
# because the agent may start a hand-off at any moment and record one of these
# files as its rollback copy (updater.go, handoff): handoff.json is checked
# again immediately before, and nothing is removed once it has appeared; and only
# an MSI whose ProductVersion X.Y.Z differs from $version is removed. An MSI of
# the same version with other bytes (the agent's own copy, a rebuilt package) or
# one whose version cannot be read stays: the agent can use the one, ignores the
# other. The agent checks the copy's signature itself whenever it uses it.
# $extraSid is for the tests only (see New-CryoRestrictedDir).
function Set-CryoRollbackCopy($msi, $sha256, $version, $stateRoot, $extraSid) {
    $r = New-Object psobject -Property @{ Error = $null; Notes = @(); Skipped = $false }
    $update  = Join-Path $stateRoot 'update'
    $current = Join-Path $update 'current'
    $tmp = $null
    try {
        if (Test-Path -LiteralPath (Join-Path $update 'handoff.json')) {
            $r.Skipped = $true
            $r.Notes += 'a self-update is in flight (update\handoff.json): update\ is left alone; the agent keeps its own rollback copy'
            return $r
        }
        foreach ($d in @($stateRoot, $update, $current)) {
            if (Test-Path -LiteralPath $d) { Assert-CryoDirTrusted $d $extraSid; continue }
            New-CryoRestrictedDir $d $extraSid
            Assert-CryoDirTrusted $d $extraSid       # also catches a folder someone else created in the gap
            $r.Notes += "created $d (SYSTEM and Administrators only)"
        }
        $want = "$sha256".ToUpperInvariant()
        $size = (Get-Item -LiteralPath $msi -ErrorAction Stop).Length
        $existing = @(Get-ChildItem -LiteralPath $current -Force -File -ErrorAction Stop | Where-Object { $_.Extension -ieq '.msi' })
        $keep = $null
        foreach ($f in $existing) {
            if ($f.Length -eq $size -and (Get-FileHash -LiteralPath $f.FullName -Algorithm SHA256).Hash -eq $want) { $keep = $f.Name; break }
        }
        if ($keep) {
            $r.Notes += "the rollback copy update\current\$keep is already this MSI (version $version)"
        } else {
            $tmp = Join-Path $current ('cryobackup-agent-' + [Guid]::NewGuid().ToString('N') + '.partial')
            [IO.File]::Copy([string]$msi, $tmp, $false)
            $t = Get-Item -LiteralPath $tmp
            if ($t.Length -ne $size -or (Get-FileHash -LiteralPath $tmp -Algorithm SHA256).Hash -ne $want) {
                throw 'the copy is not the verified MSI (size or SHA-256 differ)'
            }
            $keep = "cryobackup-agent-$version.msi"
            if (Test-Path -LiteralPath (Join-Path $current $keep)) { $keep = "cryobackup-agent-$version-$([Guid]::NewGuid().ToString('N').Substring(0, 8)).msi" }
            $final = Join-Path $current $keep
            [IO.File]::Move($tmp, $final)
            $tmp = $null
            $f = Get-Item -LiteralPath $final
            if ($f.Length -ne $size -or (Get-FileHash -LiteralPath $final -Algorithm SHA256).Hash -ne $want) {
                $tmp = $final                         # removed below; the older copies stay
                throw 'the placed copy is not the verified MSI (size or SHA-256 differ)'
            }
            $r.Notes += "placed the rollback copy update\current\$keep (version $version, SHA-256 $want)"
        }
        # Only now, with a checked copy in place: MSIs of other versions, and what
        # an earlier run of this script left half-copied. Not if a hand-off began
        # since the check at the top: its record may name one of these files.
        if (Test-Path -LiteralPath (Join-Path $update 'handoff.json')) {
            $r.Notes += 'a self-update started while the copy was placed (update\handoff.json): no older MSI is removed this run'
            return $r
        }
        $v = [version]"$version"
        $removed = 0
        foreach ($f in @(Get-ChildItem -LiteralPath $current -Force -File -ErrorAction Stop)) {
            $old = $f.Name -like 'cryobackup-agent-*.partial'
            if (-not $old -and $f.Extension -ieq '.msi' -and $f.Name -ne $keep) {
                $fv = Get-CryoMsiVersion $f.FullName
                $old = $fv -and ($fv.Major -ne $v.Major -or $fv.Minor -ne $v.Minor -or [Math]::Max($fv.Build, 0) -ne [Math]::Max($v.Build, 0))
            }
            if (-not $old) { continue }
            try { Remove-Item -LiteralPath $f.FullName -Force -ErrorAction Stop; if ($f.Extension -ieq '.msi') { $removed++ } }
            catch { $r.Notes += "warning: update\current\$($f.Name) could not be removed: $($_.Exception.Message)" }
        }
        if ($removed -gt 0) { $r.Notes += "removed $removed MSI(s) of another version from update\current" }
    } catch {
        $r.Error = "the self-update's rollback copy was not placed in $current ($($_.Exception.Message)). The agent does not update itself until a copy of the version it runs is there (Event Log 1038); run this script again"
        if ($tmp) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
    }
    return $r
}

# ---- discovery ---------------------------------------------------------------
$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { Done 1 'must run as SYSTEM or an elevated administrator' }
if (-not [Environment]::Is64BitOperatingSystem) { Done 1 'CryoBackup needs 64-bit Windows' }

$src = Resolve-CryoMsi $MsiPath $MsiSha256 $MsiPublisher $InsecureLab $null $null
$script:DownloadDir = $src.Dir
foreach ($n in $src.Notes) { Say $n }
if ($src.Error) { Done 2 $src.Error }
$MsiPath = [string]$src.Path
$MsiSha  = [string]$src.Sha256
$MsiSigned = [bool]$src.Signed
if ($EnrollToken -and -not $ServerUrl) { Done 2 'a token was given without ServerUrl (CRYO_SERVER)' }
if ($ServerUrl -and -not $EnrollToken) { Done 2 'ServerUrl was given without a token (CRYO_ENROLL_TOKEN)' }
if ($ServerUrl -and -not $ServerUrl.StartsWith('https://', [StringComparison]::OrdinalIgnoreCase) -and $InsecureLab -ne '1') {
    Done 2 'ServerUrl must start with https:// (plain http only with CRYO_INSECURE_LAB=1, lab only)'
}
foreach ($v in @($ServerUrl, $EnrollToken)) {
    if ($v -and $v.Contains('"')) { Done 2 'ServerUrl and the token must not contain a double quote' }
}

# A package whose version cannot be read must never be classified: it would
# look like a downgrade and exit 0 with nothing done.
$pkgVersion = Get-CryoMsiVersion $MsiPath
if (-not $pkgVersion) { Done 2 'cannot read the ProductVersion of the MSI: it is not a readable Windows Installer package' }
$installer = New-Object -ComObject WindowsInstaller.Installer

$installed = $null
$installedCode = $null
foreach ($pc in (Invoke-Com $installer 'RelatedProducts' 'GetProperty' @($UpgradeCode))) {
    $v = [version](Invoke-Com $installer 'ProductInfo' 'GetProperty' @($pc, 'VersionString'))
    if (-not $installed -or $v -gt $installed) { $installed = $v; $installedCode = [string]$pc }
}
$svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue

function Test-Enrolled {
    if (-not (Test-Path -LiteralPath $AgentExe)) { return $false }
    $st = & $AgentExe status 2>$null
    return [bool]($st | Where-Object { $_ -match '^enrolled:\s+yes' })
}

Say "package $pkgVersion; installed $(if ($installed) { $installed } else { 'none' }); service $(if ($svc) { $svc.Status } else { 'absent' })"

# ---- act ---------------------------------------------------------------------
# All four version fields count. Windows Installer itself compares only X.Y.Z,
# but CryoBackup.wxs sets AllowSameVersionUpgrades, so a package with the same
# X.Y.Z replaces the installed one whatever its fourth field: an untagged
# build 0.0.0.217 does replace 0.0.0.214 (and 0.0.0.214 would replace 0.0.0.217,
# which is why this wrapper refuses it). Higher: upgrade. Lower: no downgrade.
# Equal: current. deploy/windows/ci/wrapper-version.ps1 tests this function.
function Get-CryoMsiAction($pkg, $inst) {
    if (-not $pkg) { return 'unreadable' }
    if (-not $inst) { return 'install' }
    $p = [version]"$($pkg.Major).$($pkg.Minor).$([Math]::Max($pkg.Build, 0)).$([Math]::Max($pkg.Revision, 0))"
    $i = [version]"$($inst.Major).$($inst.Minor).$([Math]::Max($inst.Build, 0)).$([Math]::Max($inst.Revision, 0))"
    if ($p -gt $i) { return 'upgrade' }
    if ($p -lt $i) { return 'downgrade' }
    return 'current'
}

# What to do about program files that are gone. '' nothing (none is, or the MSI is
# about to run and brings them); 'repair' put them back from this package; 'wait'
# a self-update is in flight and places them itself; 'other-msi' this package is
# not the installed version.
function Get-CryoRepairPlan($action, $missing, $inFlight) {
    if (@($missing).Count -eq 0 -or $action -eq 'install' -or $action -eq 'upgrade') { return '' }
    if ($inFlight) { return 'wait' }
    if ($action -eq 'current') { return 'repair' }
    return 'other-msi'
}

# Whether update\handoff.json means a self-update in flight. The updater's guard rolls
# back at 30 minutes, or soon after the next boot, and a rollback is given up after
# 2 h 10 min; a record still there after three hours of a running PC is left over
# (without cryo-agent.exe nothing clears it).
function Test-CryoHandoffActive($path, $now, $boot) {
    $f = Get-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue
    if (-not $f) { return $false }
    $since = $f.LastWriteTimeUtc
    if ($boot -gt $since) { $since = $boot }
    return ($now - $since).TotalHours -lt 3
}

# The MSI properties of a repair. The installed product itself is reinstalled from
# this file (v), every file and all registration written (amus). Another build of the
# same version is another product to Windows Installer: a plain install replaces it.
function Get-CryoRepairProps($packageCode, $installedCode) {
    if ($packageCode -and $packageCode -eq $installedCode) { return 'REBOOT=ReallySuppress REINSTALL=ALL REINSTALLMODE=vamus' }
    return 'REBOOT=ReallySuppress'
}

# Runs the package through the Windows Installer API, silently, with a verbose log.
function Invoke-CryoMsi($path, $props) {
    if (-not ('CryoMsi' -as [type])) {
        Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class CryoMsi {
    [DllImport("msi.dll", CharSet = CharSet.Unicode)] public static extern int MsiSetInternalUI(int level, IntPtr window);
    [DllImport("msi.dll", CharSet = CharSet.Unicode)] public static extern uint MsiEnableLog(uint mode, string file, uint attributes);
    [DllImport("msi.dll", CharSet = CharSet.Unicode)] public static extern uint MsiInstallProduct(string package, string properties);
}
'@
    }
    [CryoMsi]::MsiSetInternalUI(2, [IntPtr]::Zero) | Out-Null          # INSTALLUILEVEL_NONE
    [CryoMsi]::MsiEnableLog(0x1FFF, $LogPath, 0) | Out-Null            # verbose; TOKEN is a hidden property
    return [CryoMsi]::MsiInstallProduct([string]$path, $props)
}

$action = Get-CryoMsiAction $pkgVersion $installed
if ($action -eq 'unreadable') { Done 2 'cannot read the ProductVersion of the MSI' }
$needMsi = $action -eq 'install' -or $action -eq 'upgrade'
if ($installed -and -not $needMsi -and -not $svc) {
    Done 4 "CryoBackup $installed is registered but its service is missing: uninstall it (msiexec /x {product code} or Apps and Features) and run this again; the device state in ProgramData is kept"
}
if ($action -eq 'downgrade') {
    Say "a newer version ($installed) is installed; this package ($pkgVersion) is not applied (no downgrade)"
}

$missing = @(@($AgentExe, $ResticExe) | Where-Object { -not (Test-Path -LiteralPath $_) } | ForEach-Object { Split-Path -Leaf $_ })
$inFlight = $false
if ($missing.Count -gt 0) {
    $now = [DateTime]::UtcNow
    $boot = $now   # unreadable: as if just started, so a record counts as active
    try { $boot = (Get-CimInstance Win32_OperatingSystem -ErrorAction Stop).LastBootUpTime.ToUniversalTime() } catch { }
    $inFlight = Test-CryoHandoffActive (Join-Path $StateRoot 'update\handoff.json') $now $boot
}
$repair = Get-CryoRepairPlan $action $missing $inFlight
if ($repair -eq 'wait') {
    Say "warning: $($missing -join ' and ') missing, and a self-update is in flight (update\handoff.json): nothing is repaired this run; run this script again when it has finished"
} elseif ($repair -eq 'repair') {
    Say "$($missing -join ' and ') missing: repairing CryoBackup $installed from this package (log: $LogPath)"
    $rc = Invoke-CryoMsi $MsiPath (Get-CryoRepairProps (Get-CryoMsiProperty $MsiPath 'ProductCode') $installedCode)
    if ($rc -eq 3010) { Say 'the MSI asks for a reboot (suppressed)' }
    elseif ($rc -ne 0) { Done 3 "the repair failed with $rc; the reason is in $LogPath (search for 'Return value 3')" }
    Say 'repair applied'
}

if ($needMsi) {
    $props = 'REBOOT=ReallySuppress'
    $enrolledBefore = Test-Enrolled
    if ($EnrollToken -and -not $enrolledBefore) {
        $props += ' SERVER="' + $ServerUrl + '" TOKEN="' + $EnrollToken + '"'
        if ($InsecureLab -eq '1') { $props += ' CRYO_INSECURE_LAB=1' }
    }
    Say "running the MSI (log: $LogPath)"
    $rc = Invoke-CryoMsi $MsiPath $props
    $props = $null
    if ($rc -eq 3010) { Say 'the MSI asks for a reboot (suppressed)' }
    elseif ($rc -ne 0) { Done 3 "the MSI failed with $rc; the reason is in $LogPath (search for 'CryoBackup:' and 'Return value 3')" }
    Say 'MSI applied'
} elseif ($EnrollToken -and (Test-Path -LiteralPath $AgentExe) -and -not (Test-Enrolled)) {
    # Installed and current but not enrolled: enroll now, the way the MSI does
    # (cryo-agent msi-configure, the request and the token on its stdin only;
    # it prepares the state directory and the service as "install" does).
    $rng = New-Object Security.Cryptography.RNGCryptoServiceProvider
    $nb = New-Object byte[] 16; $rng.GetBytes($nb)
    $nonce = -join ($nb | ForEach-Object { $_.ToString('x2') })
    $lab = ''; if ($InsecureLab -eq '1') { $lab = '1' }
    $psi = New-Object Diagnostics.ProcessStartInfo
    $psi.FileName = $AgentExe
    $psi.Arguments = 'msi-configure'
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.RedirectStandardInput = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $p = [Diagnostics.Process]::Start($psi)
    $p.StandardInput.Write("server=$ServerUrl`ntoken=$EnrollToken`nlab=$lab`nrepair=`nnonce=$nonce`n")
    $p.StandardInput.Close()
    $errTask = $p.StandardError.ReadToEndAsync()
    $out = $p.StandardOutput.ReadToEnd()
    $p.WaitForExit()
    $code = $p.ExitCode
    "$out`n$($errTask.Result)".Split("`n") | Where-Object { $_.Trim() } | ForEach-Object { Say "agent: $($_.TrimEnd())" }
    & $AgentExe msi-commit | Out-Null
    if ($code -ne 0) { Done 5 "enrollment failed (cryo-agent exit $code)" }
    Start-Service -Name $ServiceName -ErrorAction SilentlyContinue
} elseif (-not $repair) {
    Say 'already installed and current; nothing to do'
}

# The rollback copy of the installed version (see the header). Never fails the
# run: a warning line, and the agent reports the missing copy itself.
if ($action -eq 'downgrade') {
    Say 'update\current is not changed: this package is not the installed version'
} elseif (-not $MsiSigned) {
    Say "warning: the self-update's rollback copy was not placed: this MSI's Authenticode signature is not Valid, and the agent accepts only a signed copy"
} else {
    $copy = Set-CryoRollbackCopy $MsiPath $MsiSha $pkgVersion $StateRoot $null
    foreach ($n in $copy.Notes) { Say $n }
    if ($copy.Error) { Say "warning: $($copy.Error)" }
}

# ---- verify ------------------------------------------------------------------
$svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if (-not $svc) { Done 4 "the $ServiceName service is missing after the run" }
foreach ($f in @($AgentExe, $ResticExe)) {
    if (Test-Path -LiteralPath $f) { continue }
    if ($repair -eq 'other-msi') { Done 4 "$f is missing, so this device cannot back up; run this with the MSI of the installed version ($installed) or a newer one to repair it" }
    if ($repair -eq 'wait' -and $f -eq $ResticExe) { continue }   # said above; the self-update places it
    Done 4 "$f is missing after the run, so this device cannot back up"
}
$enrolled = Test-Enrolled
if ($enrolled) {
    if ($svc.Status -ne 'Running') { Start-Service -Name $ServiceName -ErrorAction SilentlyContinue }
    $deadline = (Get-Date).AddSeconds(60)
    while ((Get-Date) -lt $deadline -and (Get-Service -Name $ServiceName).Status -ne 'Running') { Start-Sleep -Seconds 2 }
    if ((Get-Service -Name $ServiceName).Status -ne 'Running') { Done 4 "the device is enrolled but the $ServiceName service is not running (see the Application Event Log, source CryoBackup)" }
}

# ---- report ------------------------------------------------------------------
if ($enrolled) {
    Done 0 "CryoBackup is installed, enrolled and running"
}
Done 0 "CryoBackup is installed but NOT ENROLLED: run this again with ServerUrl and EnrollToken, or run 'cryo-agent enroll' elevated"
