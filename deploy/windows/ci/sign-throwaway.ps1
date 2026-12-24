# sign-throwaway.ps1 - CRYO_SIGN_COMMAND of the self-update CI job: sign one file
# with the throwaway certificate selfupdate-build.ps1 made on this runner.
#
#   sign-throwaway.ps1 <file>
#
#   $env:CRYO_CI_SIGN_THUMBPRINT   the certificate in Cert:\CurrentUser\My
#
# No timestamp: the certificate outlives the job, and nothing else trusts it.
# Exit codes: 0 signed, 1 not (sign.ps1 then checks the signature itself).

$file  = $args[0]
$thumb = $env:CRYO_CI_SIGN_THUMBPRINT
if (-not $file -or $thumb -notmatch '^[0-9A-F]{40}$') { Write-Host 'sign-throwaway: a file and CRYO_CI_SIGN_THUMBPRINT are needed'; exit 1 }
try {
    $cert = Get-Item -LiteralPath "Cert:\CurrentUser\My\$thumb" -ErrorAction Stop
    $sig = Set-AuthenticodeSignature -LiteralPath $file -Certificate $cert -HashAlgorithm SHA256 -ErrorAction Stop
    if ("$($sig.Status)" -eq 'Valid') { exit 0 }
    Write-Host "sign-throwaway: $($sig.Status) $($sig.StatusMessage)"
} catch { Write-Host "sign-throwaway: $($_.Exception.Message)" }
exit 1
