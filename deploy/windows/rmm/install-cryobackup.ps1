# install-cryobackup.ps1 - install, upgrade or enroll the CryoBackup agent from an RMM.
#
# Runs as SYSTEM (or an elevated administrator). Idempotent: run it as often as
# you like; it installs when the agent is missing, upgrades when the package is
# newer, enrolls when a token is given and the device is not enrolled yet, and
# otherwise only reports.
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
# higher version upgrades, equal is current, lower is never applied. The agent
# does not update itself: run this script on a schedule from the RMM to keep
# agents current.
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
#     script never re-ACLs a directory the agent owns.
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
#     else exit 2; with MsiPublisher set an MSI without a signer certificate is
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
# Exit codes: 0 done (installed, upgraded, enrolled or already current),
# 1 not elevated or not 64-bit Windows, 2 bad input (an MSI path that is not
# there, a refused URL, a download or sidecar that fails, a hash mismatch, an
# MSI whose signature or publisher is refused), 3 the MSI failed, 4 the result
# did not verify, 5 enrollment failed.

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

function Say($m) { Write-Output "cryobackup: $m" }

# Scrub: the token leaves this process's memory and environment on every exit,
# and the downloaded MSI (if any) is deleted with its directory.
$DownloadDir = $null
function Remove-CryoDownloadDir($dir) {
    if (-not $dir) { return }
    Remove-Item -LiteralPath $dir -Recurse -Force -ErrorAction SilentlyContinue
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

# Values of one attribute (CN, O) of an X.500 subject. $dn is an
# X500DistinguishedName (a certificate's SubjectName) or its string form. The
# name is decoded by Windows, one RDN per line and without quoting, and only the
# attribute name before the first "=" of each line counts: a comma or an
# "CN=..." inside another attribute's value (O="Evil, CN=Example Corp, Ltd") is
# that value's text, never a CN.
function Get-CryoSubjectValues($dn, $attr) {
    if ($dn -is [string]) { $dn = New-Object Security.Cryptography.X509Certificates.X500DistinguishedName($dn) }
    $flags = [Security.Cryptography.X509Certificates.X500DistinguishedNameFlags]::UseNewLines -bor
             [Security.Cryptography.X509Certificates.X500DistinguishedNameFlags]::DoNotUseQuotes -bor
             [Security.Cryptography.X509Certificates.X500DistinguishedNameFlags]::DoNotUsePlusSign
    $vals = @()
    foreach ($line in ($dn.Decode($flags) -split '\r?\n')) {
        $i = $line.IndexOf('=')
        if ($i -gt 0 -and $line.Substring(0, $i).Trim() -ieq $attr) { $vals += $line.Substring($i + 1).Trim() }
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
        foreach ($n in $names) { if ($n -ieq $want) { $hit = $true } }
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

# The ProductVersion of an MSI as a [version], or $null when it cannot be read
# (not a Windows Installer package, no such file, no version). The path goes to
# COM as a plain [string]: a PSObject-wrapped string (what Join-Path and a
# property of a result object can hand over) is DISP_E_TYPEMISMATCH. Every COM
# object is released before this returns, so the caller may delete the file.
function Get-CryoMsiVersion($path) {
    $installer = $null; $db = $null; $view = $null; $rec = $null
    try {
        $installer = New-Object -ComObject WindowsInstaller.Installer
        $db = Invoke-Com $installer 'OpenDatabase' 'InvokeMethod' @([string]$path, 0)
        $view = Invoke-Com $db 'OpenView' 'InvokeMethod' @("SELECT ``Value`` FROM ``Property`` WHERE ``Property`` = 'ProductVersion'")
        Invoke-Com $view 'Execute' 'InvokeMethod' $null | Out-Null
        $rec = Invoke-Com $view 'Fetch' 'InvokeMethod' $null
        if (-not $rec) { return $null }
        $text = [string](Invoke-Com $rec 'StringData' 'GetProperty' @(1))
        Invoke-Com $view 'Close' 'InvokeMethod' $null | Out-Null
        return [version]$text
    } catch {
        return $null
    } finally {
        foreach ($o in @($rec, $view, $db, $installer)) {
            if ($o) { [void][Runtime.InteropServices.Marshal]::ReleaseComObject($o) }
        }
        [GC]::Collect(); [GC]::WaitForPendingFinalizers()
    }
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

# Create $path (which must not exist) with a protected DACL: SYSTEM and
# Administrators full control, no inheritance from the parent (the same DACL the
# agent's state directory has). $extraSid is for the tests only: an extra SID
# that is also granted access so that an unelevated test can use the directory.
function New-CryoRestrictedDir($path, $extraSid) {
    $sddl = 'D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)'
    if ($extraSid) { $sddl += '(A;OICI;FA;;;' + $extraSid + ')' }
    $sec = New-Object Security.AccessControl.DirectorySecurity
    $sec.SetSecurityDescriptorSddlForm($sddl)
    [void][IO.Directory]::CreateDirectory($path, $sec)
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
    # An existing state directory or download directory is used only when it is
    # trusted; it is never silently re-ACLed (the agent owns it).
    foreach ($existing in @($base, (Split-Path -Parent $base))) {
        if ($existing -and (Test-Path -LiteralPath $existing)) {
            $e = Test-CryoDirTrust $existing $extraSid
            if ($e) { throw "the existing directory is not trusted: $e. Fix its owner and ACL (SYSTEM and Administrators only) or remove it, then run this again" }
        }
    }
    $missing = @()
    $d = $base
    while ($d -and -not (Test-Path -LiteralPath $d)) { $missing = @($d) + $missing; $d = Split-Path -Parent $d }
    foreach ($m in $missing) { New-CryoRestrictedDir $m $extraSid }
    $dir = Join-Path $base ([Guid]::NewGuid().ToString('N'))
    New-CryoRestrictedDir $dir $extraSid
    return $dir
}

# Resolve MsiPath to a verified local file. Returns an object: Error (text or
# $null), Path (the file to install), Dir (the download directory to delete, or
# $null), Notes (lines to print).
function Resolve-CryoMsi($src, $sha256, $publisher, $lab, $base, $extraSid) {
    $r = New-Object psobject -Property @{ Error = $null; Path = $null; Dir = $null; Notes = @() }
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
        if ($expected) {
            $h = (Get-FileHash -LiteralPath $r.Path -Algorithm SHA256).Hash
            if ($h -ne $expected) { $r.Error = "the MSI's SHA-256 is $h, expected ${expected}: refusing it"; return $r }
            $r.Notes += 'MSI SHA-256 matches'
        }
        $sig = Get-AuthenticodeSignature -LiteralPath $r.Path
        $j = Test-CryoSignature $sig $publisher $lab
        $r.Notes += @($j.Notes)
        if ($j.Error) { $r.Error = $j.Error; return $r }
    } catch {
        $r.Error = "unexpected error while preparing the MSI: $($_.Exception.Message)"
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
foreach ($pc in (Invoke-Com $installer 'RelatedProducts' 'GetProperty' @($UpgradeCode))) {
    $v = [version](Invoke-Com $installer 'ProductInfo' 'GetProperty' @($pc, 'VersionString'))
    if (-not $installed -or $v -gt $installed) { $installed = $v }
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
$action = Get-CryoMsiAction $pkgVersion $installed
if ($action -eq 'unreadable') { Done 2 'cannot read the ProductVersion of the MSI' }
$needMsi = $action -eq 'install' -or $action -eq 'upgrade'
if ($installed -and -not $needMsi -and -not $svc) {
    Done 4 "CryoBackup $installed is registered but its service is missing: uninstall it (msiexec /x {product code} or Apps and Features) and run this again; the device state in ProgramData is kept"
}
if ($action -eq 'downgrade') {
    Say "a newer version ($installed) is installed; this package ($pkgVersion) is not applied (no downgrade)"
}

if ($needMsi) {
    Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class CryoMsi {
    [DllImport("msi.dll", CharSet = CharSet.Unicode)] public static extern int MsiSetInternalUI(int level, IntPtr window);
    [DllImport("msi.dll", CharSet = CharSet.Unicode)] public static extern uint MsiEnableLog(uint mode, string file, uint attributes);
    [DllImport("msi.dll", CharSet = CharSet.Unicode)] public static extern uint MsiInstallProduct(string package, string properties);
}
'@
    $props = 'REBOOT=ReallySuppress'
    $enrolledBefore = Test-Enrolled
    if ($EnrollToken -and -not $enrolledBefore) {
        $props += ' SERVER="' + $ServerUrl + '" TOKEN="' + $EnrollToken + '"'
        if ($InsecureLab -eq '1') { $props += ' CRYO_INSECURE_LAB=1' }
    }
    [CryoMsi]::MsiSetInternalUI(2, [IntPtr]::Zero) | Out-Null          # INSTALLUILEVEL_NONE
    [CryoMsi]::MsiEnableLog(0x1FFF, $LogPath, 0) | Out-Null            # verbose; TOKEN is a hidden property
    Say "running the MSI (log: $LogPath)"
    $rc = [CryoMsi]::MsiInstallProduct([string]$MsiPath, $props)
    $props = $null
    if ($rc -eq 3010) { Say 'the MSI asks for a reboot (suppressed)' }
    elseif ($rc -ne 0) { Done 3 "the MSI failed with $rc; the reason is in $LogPath (search for 'CryoBackup:' and 'Return value 3')" }
    Say 'MSI applied'
} elseif ($EnrollToken -and -not (Test-Enrolled)) {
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
} else {
    Say 'already installed and current; nothing to do'
}

# ---- verify ------------------------------------------------------------------
$svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if (-not $svc) { Done 4 "the $ServiceName service is missing after the run" }
if (-not (Test-Path -LiteralPath $AgentExe)) { Done 4 "$AgentExe is missing after the run" }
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
