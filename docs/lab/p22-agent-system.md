# P22-D - restore to the device as SYSTEM: lab checks of ADR 0027

Status: **run on the lab VM, 2026-12-01 to 2026-12-04: checks 1, 2 and 4 to 11 PASS, check 3 DEFERRED; results in the evidence table at the end.** When this file was written, the build PC of ticket P22-D gave no SYSTEM context that could be used
without a password or a download (the worker's shell was not elevated, so `schtasks /create /ru SYSTEM` was not
available). This file is the runnable script and the checklist for the lab VM. The operator runs it, records the
evidence in the table at the end and commits it. If a check fails, the device mode concerned does not ship in the
pilot and a new ADR records why; for check 10 the `GetFinalPathNameByHandle` fallback of ADR 0027 applies instead
(ADR 0027, "What spike P22-S1 showed, and what it could not").

What the non-elevated tests already show on NTFS (package `internal/agent/restoreplace`, `go test`): a junction on the
destination path is refused and nothing is written through it; a held parent and grandparent cannot be renamed
during a move; a lost no-replace race is skipped and never overwritten; an 8.3 short-name match and a stripped
trailing dot are refused; a file/folder type mismatch is refused; replace mode skips read-only and system files and
counts a locked file as `target_locked`; the moved file's descriptor drops staging's inherited entry and picks up the
new parent's, a protected one is unchanged; the clean-up walk and the side-folder reset delete junctions without
following them and leave the target's DACL unchanged; the root rule creates, verifies, refuses (grants others, not
protected, junction, wrong owner) and never repairs. Those are run as an ordinary user; the checks below are the
ones that need SYSTEM, a second account, a second volume or a real profile.

## The lab VM

- Windows 10 or 11, NTFS, a local administrator account `labadmin`, an ordinary local user `labuser` with a
  profile (log on once), a second NTFS volume `E:` (a second virtual disk), and, for check 11, a file-sync client
  with a cloud-only placeholder in `labuser`'s profile.
- The agent 0.4.0 MSI (P22-J) installed and enrolled against the lab console, its gateway reachable.
- Go and this repository at the commit under test (only to build the lab test binary).

## Script: the SYSTEM test binary through a one-shot scheduled task

Run in an **elevated** PowerShell 5.1 on the lab VM, from the repository root. Plain variables at the top; it
creates one scheduled task, runs it once, waits, prints the log, and deletes the task. Nothing else on the machine is
changed; the scratch folder is removed at the end.

```powershell
# --- settings ---------------------------------------------------------------
$Scratch   = 'C:\p22-lab'                         # removed at the end
$TaskName  = 'CryoBackup-P22-Lab-OneShot'
$UserSid   = (New-Object System.Security.Principal.NTAccount('labuser')).Translate([System.Security.Principal.SecurityIdentifier]).Value
$WaitMax   = 1800                                 # seconds (the attack tests take minutes)

# --- discovery ----------------------------------------------------------------
if (-not ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    Write-Output 'not elevated: run from an elevated PowerShell'; exit 2
}
if (Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue) { Write-Output "task $TaskName exists already"; exit 2 }
New-Item -ItemType Directory -Force $Scratch | Out-Null

# --- act ----------------------------------------------------------------------
& go test -c -o "$Scratch\restoreplace.test.exe" ./internal/agent/restoreplace
if ($LASTEXITCODE -ne 0) { Write-Output 'build failed'; exit 3 }
$cmd = "/c set CRYO_P22_LAB_SYSTEM=1&& set CRYO_P22_LAB_DIR=$Scratch\work&& set CRYO_P22_LAB_USER_SID=$UserSid&& " +
       "`"$Scratch\restoreplace.test.exe`" -test.v -test.count=1 > `"$Scratch\system.log`" 2>&1"
$action = New-ScheduledTaskAction -Execute 'cmd.exe' -Argument $cmd
Register-ScheduledTask -TaskName $TaskName -Action $action -User 'SYSTEM' -RunLevel Highest | Out-Null
Start-ScheduledTask -TaskName $TaskName
$t = 0
# 267011 = the task has not run yet, 267009 = it is running: wait through both.
do { Start-Sleep -Seconds 2; $t += 2; $info = Get-ScheduledTaskInfo -TaskName $TaskName } while (($info.LastTaskResult -eq 267009 -or $info.LastTaskResult -eq 267011) -and $t -lt $WaitMax)
if ($t -ge $WaitMax) {
    Write-Output "the task did not finish within $WaitMax s: stopping it and the test binary"
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    Get-Process -Name 'restoreplace.test' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
    $w = 0
    while ((Get-Process -Name 'restoreplace.test' -ErrorAction SilentlyContinue) -and $w -lt 30) { Start-Sleep -Seconds 1; $w++ }
}

# --- scrub --------------------------------------------------------------------
Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false

# --- verify / report ------------------------------------------------------------
Get-Content "$Scratch\system.log"
$ok = Select-String -Path "$Scratch\system.log" -Pattern '^ok ' -Quiet
Remove-Item -Recurse -Force $Scratch
if ($ok) { exit 0 } else { exit 1 }
```

The binary runs every test of the package as SYSTEM: the ordinary ones (they pass the lab trustee, which is then
SYSTEM's own SID) and the five `TestLabSystem*` tests, which use the production options (no lab trustee) and the
agent's backup and restore privileges. The verifier's attack regression tests (`TestV2*`, attack_windows_test.go)
run as SYSTEM too; for check 10 also run `TestLabSystemFlipProtected` (below), which flips against a target that only
Administrators may write. Their `LAB n` log lines are the evidence for checks 5, 6, 7 and 11.

## Checklist (ADR 0027 lab checks 1-11)

Each restore below is started from the lab console (P22-E) against the lab VM's device, unless the row says
otherwise. "Descriptor" means `icacls <path>` output before and after, or `(Get-Acl <path>).Sddl`.

| # | Check (ADR 0027) | How | Expected evidence |
|---|---|---|---|
| 1 | The blind-check case under a user profile: a selected existing folder and its existing subfolder | As `labuser`, create `C:\Users\labuser\Documents\p1\p2\f.txt` and `g.txt`; back up; delete `f.txt`; add a Guests read ACE to `p1` and `p2`; set the mtime of `p1`, `p2` to 2001-02-03; restore `.../Documents/p1` (original, keep) | `f.txt` back; `p1` and `p2`: DACL identical to before (Guests ACE kept), attributes unchanged; their mtime may change only by the add of `f.txt` to `p2`; record success, `files_skipped` counts `p1`, `g.txt` |
| 2 | Owner restore with SeRestorePrivilege | Back up a file owned by `labuser`; delete it; restore it (original) | the restored file's owner is `labuser` (`(Get-Acl).Owner`), not SYSTEM |
| 3 | What a SYSTEM backup records for inherited entries | `restic cat tree <snap>:/C/Users/labuser/Documents/p1` through the maintain path; decode `windows.security_descriptor` | note whether inherited ACEs are stored as explicit ones (spike item 2 showed explicit for a non-elevated user) |
| 4 | Profile junctions in both destinations | Select `/C/Users/labuser/Documents` and the legacy junction `/C/Users/labuser/My Documents` (or `/C/Documents and Settings`) in one restore, original then side | original: items under the junction counted `guard_refused`, nothing written through it; side: the junction node is removed, counted skipped, its target untouched |
| 5 | Reparse rule: links in staging and side folder removed unfollowed, incl. the symbolic link restic makes as SYSTEM for a snapshot junction; whether restic applies the junction node's attributes or times through the link | Back up a folder holding a junction to `C:\p22-victim`; record `C:\p22-victim`'s DACL, mtime, attributes; restore the folder (original, then side) | `C:\p22-victim` DACL, mtime and attributes unchanged; record counts the link as skipped; `TestLabSystemSymlink` `LAB 11`/clean-up lines pass |
| 6 | Creating the roots with the protected Administrators + SYSTEM descriptor; refusing a bad root; the side-folder owner (ruling D1); can a user open a restored side-folder file by full path | `TestLabSystemRootRule` and `TestLabSystemSideOwner` (`LAB 6` lines); then a side restore of a file `labuser` owns; `(Get-Acl <side file>).Owner`; as `labuser`, `Get-Content C:\CryoBackup-Restore\<id>\C\...\file` and `icacls <side file> /grant labuser:F` | created root `O:BA D:P(SY FA)(BA FA)`; user-owned root refused (`check=owner_not_administrators_or_system`), not changed; every side-folder entry owned by `BUILTIN\Administrators` with inherited entries only (the agent's check fails the restore otherwise); `labuser` is refused both the read and the grant |
| 7 | Descriptor rule after a move | `TestLabSystemDescriptorRule` (`LAB 7` lines); and one real original restore of a file whose parent hands down an extra ACE | staging's inherited entry gone, the new parent's present; a protected descriptor unchanged |
| 8 | Destination on another volume, staging on that volume | Back up `E:\data`; delete a file; restore it (original) | `E:\.cryobackup-restore` created with the root descriptor; restic target under it; nothing written to `C:\.cryobackup-restore`; staging removed after |
| 9 | Free-space refusal, both destinations | Fill `E:` to within 10 MB (a large file); restore a 50 MB file to `E:` (original); then fill `C:` and restore the same to the side folder | FAILED `disk`; `agent.log` line with `needed_bytes` and `free_bytes`; no staging or side root written |
| 10 | The hold as SYSTEM: another process, as `labuser` and as `labadmin`, cannot rename or remove a held folder; can a held empty folder be turned into a reparse point in place; a hard link to an outside file planted on the restore path is not replaced in replace mode | Start a replace-mode restore of a large selection under `C:\Users\labuser\Documents\big`; while the agent places (watch `agent.log`), as `labuser` and as `labadmin`: `Rename-Item C:\Users\labuser\Documents\big x`, `Remove-Item`; `fsutil reparsepoint` / `mklink /J` on an empty held folder; before the restore, `mklink /H C:\Users\labuser\Documents\big\h.txt C:\p22-outside.txt` | rename and remove refused (in use); the reparse attempt either refused or caught by the re-read (`guard_refused`); `C:\p22-outside.txt` content unchanged (the link is replaced as a directory entry, the outside file keeps its bytes); the flip attack as SYSTEM against a protected target: `TestLabSystemFlipProtected` (a scratch folder with an Administrators-only protected DACL stands in for a system folder) must log `entries_in_target=0`. |
| 11 | Name-surrogate check on a real symbolic link and a mounted folder; a cloud-file placeholder is not a surrogate | `TestLabSystemSymlink` (`LAB 11`); mount `E:` at `C:\mnt\e` and restore an item under `/C/mnt/e/...` (original); restore a file into a OneDrive folder holding placeholders | symbolic link and mount point refused (`guard_refused`); the placeholder folder is placed into normally |

Also untested in the spike and to be noted here: file symbolic links in a snapshot (`p22-spike.md:387-396`).

## Evidence (to be filled on the lab VM)

| # | Result | Evidence (log lines, descriptors, record) | Date / operator |
|---|---|---|---|
| 1 | PASS | Restore 01M90TSVMCG91KPS73CZSW62C9 (snapshot 5b671084, original, keep, p1 plus owned.txt). f.txt back, hash EQUAL. p1 and p2 SDDL identical to before, Guests (A;;FR;;;BG) kept; attributes unchanged; p1 mtime kept 2001-02-03; p2 mtime changed by the add of f.txt (allowed). Console says 2 restored, 3 skipped; agent log says restored 2, skipped 2 (finding: count mismatch, see backlog). agent.log has no paths. | 2026-12-04 / operator |
| 2 | PASS | Same restore as item 1. owned.txt restored; owner is the lab VM's labuser, not SYSTEM. | 2026-12-04 / operator |
| 3 | DEFERRED | Needs the repository password to run `restic cat tree`, and no console command exposes it. Informational only (no pass or fail), so not run. | 2026-12-04 / operator |
| 4 | PASS | The wizard refuses to select a link at all, which is stricter than this check assumed, so it was run on the three junctions inside Documents (My Music, Pictures, Videos). Original, keep 01M90YPRB9S67ZJZ38A5QF02SE: 0 restored, 8 skipped; the real Documents tree (6 of 6 entries) unchanged, SDDL same, junctions intact, targets untouched. Side 01M90YR6Q4DZ2HQXZW4F80XWXV: 5 restored, 3 skipped; the side tree has no reparse points (junctions removed), every entry owned by BUILTIN\Administrators. agent.log has no paths; staging empty. Findings (low, wording): the select step says a link is left out of a zip before a destination is chosen; the side result says the 3 skipped already exist when they were links removed. | 2026-12-04 / operator |
| 5 | PASS | Both halves. SYSTEM half: `TestLabSystemSymlink` `LAB 11` passed in the 2026-12-01 SYSTEM gate. Real-restore half (snapshot cbba9a26, folder holding a junction to an outside victim folder): original, keep 01M91EEJTTKJ5Y5F3ZB7KE0V4G: 1 restored, 2 skipped (the folder and the junction); the junction is still the original. Side 01M91EGCJ2MER6FZ70CEPAGD2Y: 2 restored, 1 skipped (junction removed); the side tree holds a.txt only, owner BA, 0 reparse points. The victim folder is identical to its baseline after both (SDDL incl. Guests, ReadOnly, 2001 mtime, file SDDL, mtime and hash, 1 item). Finding: the junction is counted as skipped because it already exists (restore-counts backlog). | 2026-12-04 (SYSTEM half 2026-12-01) / operator |
| 6 | PASS | SYSTEM half: `TestLabSystemRootRule` and `TestLabSystemSideOwner` `LAB 6` lines in the 2026-12-01 SYSTEM gate. Real half: restore 01M918XM7Y1R6MNS668GC7PXGX (labuser-owned owned.txt, side folder): 1 restored. Copy owner BUILTIN\Administrators; DACL inherited SY FA and BA FA only, no labuser entry; side root O:BA D:(OICIID SY FA)(OICIID BA FA); no reparse points. As labuser, `Get-Content` and `icacls /grant labuser:F` were both refused (Access is denied). The plain `TestRootRule` fails only as SYSTEM, see Known test fault below. | 2026-12-04 (SYSTEM half 2026-12-01) / operator |
| 7 | PASS | SYSTEM half: `LAB 7` lines in the 2026-12-01 SYSTEM gate. Real half: restore 01M911KMY5PTZQ4ESF0K0Y0QFS (snapshot da18169b, keep, inh7\x.txt): hash EQUAL; x.txt DACL is the new parent's inherited entries only, including (A;ID;0x1200a9;;;BG); no staging-inherited or explicit leftovers. | 2026-12-04 (SYSTEM half 2026-12-01) / operator |
| 8 | PASS | Restore 01M90TVC8SHMSN09659P7SKCG0 (E:\data\e1.txt, original): hash EQUAL. `E:\.cryobackup-restore` created with O:BA D:P(SY FA)(BA FA), empty afterwards; the C: staging folder untouched (last write is from the item 1 restore). agent.log has no paths. | 2026-12-04 / operator |
| 9 | PASS | Both drives. E: with 10 MB free, 50 MB file to original, restore 01M917KE24EAAP7ZSM6FYHZ8WF: FAILED class disk, 0 runs; agent.log `restore refused: not enough free space` volume E, needed_bytes 52428800, free_bytes 10485760; nothing staged, file not created. C: with about 20 MB free, same file to the side folder, restore 01M918A7PGEXPNNKVHY3SD0KZS: FAILED class disk; volume C, needed_bytes 52428800, free_bytes 20705280; no side root written. Fill files deleted afterwards. The banner wording is correct. Finding (UX backlog): the wizard does not show the fixed side-folder path at the destination step. | 2026-12-04 / operator |
| 10 | PASS, hold part not observable | Restore 01M911GZCW8J2FC8CCKFCP82EC (replace, Documents\big, 943 MB): the outside file kept its content; the planted hard link was replaced as a directory entry (single-link, original content); the 3 big files and h.txt hash EQUAL; 4 restored, 1 skipped. The rename and remove during the place step was NOT OBSERVABLE: the place window was about 190 ms (11:27:41.243 to .430) and the 300 ms rename watcher could not land inside it; all renames succeeded, all during staging download, which is not held. The evidence for the hold is `TestLabSystemFlipProtected` with `entries_in_target=0` in the 2026-12-01 SYSTEM gate. | 2026-12-04 (gate 2026-12-01) / operator |
| 11 | PASS, part N/A | Mount point: restore 01M917EZDZR4GBV38WNDNB4Q6S (snapshot da18169b, `C\mnt\e\data\e1.txt`, original, keep): FAILED `guard_refused`, 0 restored. restic staged 4 entries on C:; the place step refused; C: and E: staging empty afterwards; E:\data\e1.txt not recreated, E:\data mtime unchanged; agent.log has no path. Symbolic link: `TestLabSystemSymlink` `LAB 11` passed in the 2026-12-01 SYSTEM gate. OneDrive placeholder part N/A: no OneDrive on the lab VM. Finding (backlog): the `guard_refused` banner tells the operator to remove a leftover folder, but the cause here was a mount point and the log names no folder (by design). | 2026-12-04 (gate 2026-12-01) / operator |

### Known test fault

`TestRootRule` fails only when run as SYSTEM. It asserts that a "user-owned" root is refused, but under SYSTEM the creating user is SYSTEM, which is a legitimate owner, so the root is accepted. The operator ruled it a test defect and made no code change (2026-12-02). The SYSTEM gate of 2026-12-01 otherwise passed 32 of 33 tests, including every `TestLabSystem*` and `TestV2*` test.
