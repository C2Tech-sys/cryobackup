# Agent self-update: lab acceptance script (ADR 0041)

For the operator. Run it on a **lab VM, never a client PC**, against a real console with updates on, real releases built and
signed on the build PC, and a real Windows Installer: CLAUDE.md requires a phase to be exercised on real machines before it is
called done, and CI proves only part of it (the last section says which part). Hosts are described
generically; keep concrete addresses, certificate names and the lab key's location outside the repository.

Decisions this script checks: [ADR 0041](../decisions/0041-agents-are-updated-from-the-console.md) (all nine). The operator's
procedure it exercises is [`docs/runbooks/agent-releases.md`](../runbooks/agent-releases.md); the build variables and Event Log ids
are in [`deploy/windows/README.md`](../../deploy/windows/README.md), **Self-update**.

Each step has one **Evidence** line: fill it in when you run the step (PASS or FAIL, date, what you saw: the state and reason on
the device page, the Event Log ids, the version in Apps and Features). A step with an empty evidence line has not been run.
Record times from the clock, in UTC; the 30-minute guard deadline is measured, not estimated.

## Setup

- **Console** from the commit under test, schema 11, with `releases_dir` and `release_public_keys` set
  ([`deploy/systemd/README.md`](../../deploy/systemd/README.md)) and `cryo-console doctor` clean.
- **Two lab release keys**, made with `cryo-release keygen` on the build PC: **K1** and **K2**. The console lists both in
  `release_public_keys`. The agents are built with **K1 only** in `CRYO_RELEASE_PUBLIC_KEYS` (step 5 needs a key the console
  accepts and the agent does not). Lab keys only: never the production release key.
- **Two lab code-signing certificates** trusted on the lab VMs (a lab CA): **CERT-A**, whose CN is the publisher built into the agents
  (`CRYO_RELEASE_PUBLISHER`), and **CERT-B**, with another CN.
- **Two lab VMs** with the agent enrolled in one lab customer: **VM-P** on the pilot ring, **VM-S** on the stable ring. Both run
  a backup policy with a schedule you can move, and the **Update window** "any time" unless a step says otherwise.
- **Releases**, all built with `deploy\windows\build.ps1` from the commit under test unless a step says otherwise, each with its own
  `CRYO_MSI_VERSION`:

  | version | how | used in |
  | --- | --- | --- |
  | 0.5.0 | normal signed release (CERT-A, K1) | baseline, step 1 |
  | 0.5.1 | normal | step 3 |
  | 0.5.2 | normal | step 4 |
  | 0.5.3 | normal build, manifest signed with **K2** (`cryo-release sign --key K2` on the MSI) | step 5a |
  | 0.5.4 | normal | step 5b (its MSI is swapped after registration) |
  | 0.5.5 | built **without** `CRYO_SIGN_COMMAND` (no Authenticode signature), manifest signed with K1 by hand (`cryo-release sign`) | step 5d |
  | 0.5.6 | MSI signed with **CERT-B**, manifest with K1 (`CRYO_SIGN_COMMAND` pointing at CERT-B; build.ps1 refuses the publisher, so sign the manifest by hand) | step 5e |
  | 0.5.7 | **broken**: from a throwaway lab branch, never pushed, whose `cryo-agent run` exits at once after start | step 6 |
  | 0.6.0 to 0.6.6 | normal, one per step that needs a newer release | steps 7 to 13 |

- On each VM, an elevated PowerShell for `Get-WinEvent -FilterHashtable @{LogName='Application'; ProviderName='CryoBackup'; Id=1030..1039}`
  and `Get-ChildItem C:\ProgramData\CryoBackup\update -Recurse`.
- On the console host, `journalctl -fu cryo-console` for the `release-check` job.

## Step 1. The first self-updating agent, through the RMM wrapper; it places the rollback copy

| | |
| --- | --- |
| Do | On VM-P and VM-S, run `deploy\windows\rmm\install-cryobackup.ps1` as SYSTEM with `MsiPath` = the 0.5.0 MSI, `MsiPublisher` = CERT-A's CN, and the token (VM-S: install 0.4.x first, so this is an upgrade). Run it a second time. |
| Expect | First run: installs or upgrades, then `placed the rollback copy update\current\cryobackup-agent-0.5.0.msi (version 0.5.0, SHA-256 ...)`; on the upgrade also `removed N MSI(s) of another version` if there were any. `update\current\` holds exactly that one MSI, whose SHA-256 is the MSI's. Second run: `already installed and current`, `the rollback copy ... is already this MSI`; nothing changes. Exit 0 both times. `agent.log` shows no "self-update is off" line. |
| Fail if | No copy, a copy with another hash, a second MSI left in `update\current`, an exit code other than 0, or "self-update is off". |
| Evidence | |

## Step 2. Register a release

| | |
| --- | --- |
| Do | Put VM-P on the stable ring for this step (so it does not take the release before step 3). Copy 0.5.1's `.manifest.json` and `.manifest.sig` to `releases_dir` **without** its MSI (the wrong order, on purpose) and wait for the next `release-check` (at most 15 minutes). Then copy the MSI and wait for the next scan. For every later release use the order of runbook section 4 (MSI and `.sig` first, the manifest last or renamed into place). |
| Expect | After the first scan 0.5.1 is listed as refused, `msi_missing`, and is not registered. After the MSI arrives it is registered at the next scan, on the pilot ring, with no other action. VM-S (stable) and VM-P (stable for now) are not offered it. |
| Fail if | A release registers without its MSI, or a refused file is not listed with its reason. |
| Evidence | |

## Step 3. An update during a backup waits; Update now; a backup about to start holds it

| | |
| --- | --- |
| Do | Put VM-P back on the pilot ring. Start a backup on VM-P (**Back up now**), and while it runs press **Update now** for VM-P. Let the backup finish. Then on VM-S's policy, move the schedule so a backup is due in 20 minutes, and press **Update now** for VM-S on a pilot-visible release (temporarily **Pin version** VM-S to 0.5.1). |
| Expect | VM-P: **waiting**, `busy`, Event 1032 `... waits to install: busy` once; after the backup: Events 1030, 1031, 1033, then 1034 after the new agent checks in; state **updated**; Apps and Features shows 0.5.1; `update\current` holds only the 0.5.1 MSI; the backup's result is intact in the run history. VM-S: **waiting**, `before_backup` until that backup has run, then installs. Clear VM-S's pin (**Follow ring**) afterwards. |
| Fail if | An install starts while a backup runs or within 30 minutes of one; the backup is cut short; the old MSI stays in `update\current`. |
| Evidence | |

## Step 4. The update window

| | |
| --- | --- |
| Do | Set VM-P's policy **Update window** to a daily window that excludes now (for example a two-hour window starting six hours from now). Register 0.5.2. Wait for VM-P's next check-in. Then press **Update now**. Then set the window to "any time" again. |
| Expect | Before **Update now**: **waiting**, `window`, Event 1032 once. **Update now** installs at once (it ignores the window, not the idle rule): 1033, 1034, **updated** 0.5.2. A window that crosses midnight is accepted by the policy editor. |
| Fail if | It installs outside the window without **Update now**, or **Update now** waits for the window. |
| Evidence | |

## Step 5. Refusals: what the agent will not install

Run each on VM-P with **Update now** (pin VM-P to the release when the ring would not offer it). After each: the device keeps
running 0.5.2 and stays updatable; **Withdraw** the bad release before the next sub-step.

| | Release | Expect (state, reason, Event) | Evidence |
| --- | --- | --- | --- |
| 5a | 0.5.3, manifest signed with K2 (the console trusts K2, the agent does not) | **failed**, `unknown_key`, Event 1035 | |
| 5b | 0.5.4 registered while VM-P is on the stable ring, then its MSI in `releases_dir` replaced by another file (same name, different bytes); then VM-P back to pilot and **Update now** before the next scan | **failed**, `hash_mismatch` (or `size_mismatch` when the size differs), Event 1035; the console's next scan lists 0.5.4 as refused with the same reason. Record which answer the console gave the download | |
| 5c | pin VM-P to 0.5.1 (older than the 0.5.2 it runs) | **failed**, `downgrade_refused`, Event 1035; nothing downloaded | |
| 5d | 0.5.5, MSI not Authenticode-signed | **failed**, `authenticode_invalid`, Event 1035 | |
| 5e | 0.5.6, MSI signed by CERT-B | **failed**, `publisher_mismatch`, Event 1035 | |
| 5f | a manifest edited by one byte after signing (any release, copied to `releases_dir` under a new stem) | never offered: the console refuses it at the scan, `signature_invalid` | |

Fail if any of them installs, or the device shows another state or reason, or a refused release is offered again by a normal
check before its retry time.

## Step 6. A broken build rolls itself back; the block; Retry update

| | |
| --- | --- |
| Do | Register 0.5.7 (broken) and press **Update now** for VM-P. Note the time of Event 1033. Do not touch the VM. After the rollback, look at the device page; wait one normal check-in; then press **Retry update**; after the second rollback **Withdraw** 0.5.7. |
| Expect | 1033 at T. The new agent never checks in. Between T + 30 min and T + 40 min (the guard task fires at the deadline, then every 10 minutes): the guard stops the service, removes 0.5.7, reinstalls 0.5.2 from `update\current`, starts the service; the restored agent reports **rolled back**, `not_confirmed`, Event 1036. Apps and Features shows 0.5.2. The device page shows 0.5.7 blocked; a normal check-in does not offer it again. **Retry update** clears the block and the attempt runs again, with the same outcome. `logs\update-uninstall-0.5.7.log` and `update-reinstall-0.5.2.log` exist. |
| Fail if | No rollback by T + 40 min; the VM ends with no agent; 0.5.7 is installed again without **Retry update**. |
| Evidence | |

## Step 7. Power cut during the install

| | |
| --- | --- |
| Do | Register 0.6.0. Press **Update now** for VM-P and, as soon as Event 1033 appears and `msiexec.exe` runs, power the VM off hard (hypervisor reset, not a shutdown). Power it on. |
| Expect | One of two outcomes, both acceptable; record which: (a) Windows Installer rolled the install back: 0.5.2 runs and reports the attempt `failed` (`install_failed`) or **rolled back**; (b) the install completed: the new version starts, confirms itself, **updated**. In both cases the guard task fired at boot (`logs\update-tasks.log`), the service runs, and `update\handoff.json` is gone once the outcome is reported. |
| Fail if | No agent runs after the boot, or the VM stays with a hand-off that never ends. |
| Evidence | |

## Step 8. An offline PC catches up

| | |
| --- | --- |
| Do | Shut VM-P down. Register the next release (0.6.1) and **Promote to stable**. Power VM-P on after at least two hours. |
| Expect | At its first check-ins after the boot VM-P takes the newest release its ring sees, **updated**, with no operator action. |
| Fail if | It stays on the old version for more than two hours after the boot without a waiting reason. |
| Evidence | |

## Step 9. A withdrawn release

| | |
| --- | --- |
| Do | Register 0.6.2. Before VM-P takes it (set an update window that excludes now), **Withdraw** it. Wait two check-ins. Then on a device that already runs a release, withdraw that release. |
| Expect | VM-P's target goes back to the newest release that is not withdrawn; 0.6.2 is never downloaded. A device running a withdrawn release keeps it (no downgrade) and shows no error. |
| Fail if | A withdrawn release is installed, or a device is moved to an older version. |
| Evidence | |

## Step 10. Promote pilot to stable

| | |
| --- | --- |
| Do | Register 0.6.3. Watch both VMs for two check-ins. Then **Promote to stable**. (Earlier steps promoted nothing but 0.6.1, so VM-S runs 0.6.1 here.) |
| Expect | VM-P (pilot) takes 0.6.3; VM-S (stable) does not until the promotion, then takes it. Neither the manifest nor the signature changed (promotion needs no new signature). |
| Fail if | VM-S takes a pilot release before the promotion, or the promotion needs a new file. |
| Evidence | |

## Step 11. Pin version and Follow ring

| | |
| --- | --- |
| Do | **Pin version** VM-S to its current version. Register a newer release and promote it. Wait two check-ins. Then **Follow ring**. |
| Expect | Pinned: VM-S stays where it is, nothing downloaded; the device page says why. **Follow ring**: it takes the newest stable release. |
| Fail if | A pinned device moves, or **Follow ring** leaves it pinned. |
| Evidence | |

## Step 12. The RMM wrapper places a lost rollback copy; a withdrawn running version

| | |
| --- | --- |
| Do | On VM-P, elevated, delete `C:\ProgramData\CryoBackup\update\current\*.msi`. Register a newer release and press **Update now**. Then run the RMM wrapper with the MSI of the version VM-P runs. Press **Update now** again. Second part: after a confirmed update to version X, **Withdraw** X, delete the MSI in `update\current` again, and wait two hours. Then run the wrapper with X's MSI. |
| Expect | Without a copy: **failed**, `internal`, Event 1038 ("run the RMM installer once on this device"); nothing installed. The wrapper prints `placed the rollback copy ...`; **Update now** then installs. Second part: the agent cannot download the withdrawn running version, so it reports `failed` and Event 1038 about once an hour; after the wrapper run the copy is in place and the next attempt proceeds. During any **installing** state, a wrapper run prints `a self-update is in flight (update\handoff.json): update\ is left alone` and exits 0. |
| Fail if | An update starts without a rollback copy; the wrapper fails its run because of the copy; the wrapper touches `update\` during a hand-off. |
| Evidence | |

## Step 13. A 3010 install that is not rebooted within 30 minutes (observe and record)

| | |
| --- | --- |
| Do | On VM-P, elevated, hold `C:\Program Files\CryoBackup\restic.exe` open so Windows Installer must replace it at reboot: `$h = [IO.File]::Open('C:\Program Files\CryoBackup\restic.exe', 'Open', 'Read', 'Read')`. Register a newer release, press **Update now**, and do not reboot. After 45 minutes, `$h.Close()` and reboot. |
| Expect | Record what happens; this is the case ADR 0041 leaves to observation. msiexec exits 3010 (recorded as success); if the new agent cannot run before the reboot, it never confirms, and the guard rolls back at the deadline (`not_confirmed`, Event 1036). Record the exit code in `logs\update-install-<v>.log`, the state on the device page at +30 and +45 minutes, and the version after the reboot. |
| Fail if | The VM ends with no working agent after the reboot. |
| Evidence | |

## What CI proves, and what is left for the lab VM

CI's `selfupdate` job (`deploy/windows/ci/selfupdate.ps1`) runs the real agent service, Task Scheduler and Windows Installer on a
clean Windows Server machine, with a fake console, throwaway keys and a throwaway certificate. It never reboots, never cuts the
power, and moves the clock to the guard's deadline instead of waiting 30 minutes. The third column is what it showed; tick the rest
while the steps above run, with what you saw.

| # | Item | CI | How to see it | Evidence |
| --- | --- | --- | --- | --- |
| R1 | The guard and install tasks register and fire as SYSTEM: the install task at once, the guard at the deadline (hand-off + 30 min), then every 10 minutes, and at boot | Yes: both tasks run as SYSTEM and the guard fires by its own trigger at the deadline (clock moved). **Left:** the 10-minute repeat and the boot trigger firing (CI sees them registered) | During step 6: `schtasks /query /tn "CryoBackup Update Guard" /xml` and `"CryoBackup Update"` (principal SYSTEM, the triggers); Task Scheduler history; `logs\update-tasks.log` | |
| R2 | The MSI stops and restarts the service during a self-update | Yes: the new version runs as the service after each update and after the rollback. **Left:** the same on a client edition of Windows | Steps 3 and 6: System log, Service Control Manager events 7036 for `CryoBackup`; the service is Running afterwards | |
| R3 | msiexec allows read sharing on its package: the rollback copy is copied from `update\staging` while Windows Installer holds the MSI | In part: `update\current` holds the new MSI after the confirmation. **Left:** the copy while Windows Installer still holds the package | Step 3: the new MSI appears in `update\current` after the confirmation, with the manifest's SHA-256 | |
| R4 | `msiexec /x` of a product that is not installed (the guard after a failed install), then a reinstall of the same version | Yes: `/x` of a product that is not installed is 1605, a reinstall of the installed version is 0, and the guard removes and reinstalls. **Left:** the guard after an install that failed | Step 7 outcome (a) and step 6: the guard's `update-uninstall-*.log` exit code, then the reinstall's | |
| R5 | A reinstall without a token keeps the device's state: same device id, same configuration, no new enrollment | Yes: same device id, state directory and service configuration, no second enrollment. **Left:** the real console shows one device | Step 6: `cryo-agent status` before and after; the console shows one device, not two | |
| R6 | The hand-off lock (LockFileEx on `update\handoff.lock`) excludes across SYSTEM processes: the service, the install task and the guard never act on the record at once | No (exercised, not checked) | `logs\update-tasks.log` and `agent.log` around the hand-off in steps 6 and 7: no interleaved phase changes | |
| R7 | msiexec exit codes 3010 and 1641 are taken as success | 3010: yes, from an MSI that only asks for a reboot. **Left:** a 3010 that needs the reboot (step 13), and 1641 | Step 13 (3010); 1641 if a reboot is started by the install; the device's report | |
| R8 | Boot time after a real reboot: the guard's boot trigger runs, and its deadline arithmetic holds across the reboot | No | Step 7 and step 13: the guard's first run after boot in `update-tasks.log` | |
