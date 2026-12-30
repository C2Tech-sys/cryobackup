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
| Evidence | **PASS**, 2026-12-28 15:39 UTC, wrapper run as SYSTEM twice on each VM. VM-S: 0.4.0 upgraded to 0.5.0, same device id; VM-P: new install, enrolled. Both: `placed the rollback copy ... 0.5.0`, then `already installed and current` and `the rollback copy ... is already this MSI`; exit 0 all four times. `update\current` holds only the 0.5.0 MSI and its SHA-256 is the source's. Apps and Features 0.5.0; no "self-update is off" in `agent.log`. The console lists both on 0.5.0, one entry each. |

## Step 2. Register a release

| | |
| --- | --- |
| Do | Put VM-P on the stable ring for this step (so it does not take the release before step 3). Copy 0.5.1's `.manifest.json` and `.manifest.sig` to `releases_dir` **without** its MSI (the wrong order, on purpose) and wait for the next `release-check` (at most 15 minutes). Then copy the MSI and wait for the next scan. For every later release use the order of runbook section 4 (MSI and `.sig` first, the manifest last or renamed into place). |
| Expect | After the first scan 0.5.1 is listed as refused, `msi_missing`, and is not registered. After the MSI arrives it is registered at the next scan, on the pilot ring, with no other action. VM-S (stable) and VM-P (stable for now) are not offered it. |
| Fail if | A release registers without its MSI, or a refused file is not listed with its reason. |
| Evidence | **PASS**, 2026-12-28 UTC, both scans started with **Scan now**, not the 15-minute schedule. 15:53:05: 0.5.1 rejected, `msi_missing`, shown under Rejected files as "MSI missing"; no release registered. MSI copied 15:53:34; 15:53:55: `release registered on the pilot ring`, 0.5.1. VM-P and VM-S (both stable) each checked in after that (15:54:38 and 15:54:45): no target version, no request for the release, both still on 0.5.0. |

## Step 3. An update during a backup waits; Update now; a backup about to start holds it

| | |
| --- | --- |
| Do | Put VM-P back on the pilot ring. Start a backup on VM-P (**Back up now**), and while it runs press **Update now** for VM-P. Let the backup finish. Then on VM-S's policy, move the schedule so a backup is due in 20 minutes, and press **Update now** for VM-S on a pilot-visible release (temporarily **Pin version** VM-S to 0.5.1). |
| Expect | VM-P: **waiting**, `busy`, Event 1032 `... waits to install: busy` once; after the backup: Events 1030, 1031, 1033, then 1034 after the new agent checks in; state **updated**; Apps and Features shows 0.5.1; `update\current` holds only the 0.5.1 MSI; the backup's result is intact in the run history. VM-S: **waiting**, `before_backup` until that backup has run, then installs. Clear VM-S's pin (**Follow ring**) afterwards. |
| Fail if | An install starts while a backup runs or within 30 minutes of one; the backup is cut short; the old MSI stays in `update\current`. |
| Evidence | **PASS**, 2026-12-28 UTC; the busy wait was shown on VM-S, not VM-P. **VM-P:** Update now at 15:59:27 came 17 s after the backup had ended, so nothing waited: 1030, 1031, 1033, msiexec exit 0, 1034 at 15:59:50. **VM-S**, pinned to 0.5.1, backup due 16:45: manual backup 16:16:48 to 16:20:05 (21 GB added, success); Update now at 16:17:43: 1030 and 1032 `busy`, once; 16:20:43: 1031 and 1032 `before_backup`, once; scheduled backup 16:45:01 to 16:45:10, success; 1033 at 16:45:44, msiexec exit 0, 1034 at 16:46:07. Both: state updated, Apps and Features 0.5.1, `update\current` holds only the 0.5.1 MSI with the source's SHA-256, same device id. Seen on both: the first check-in after the restart is refused with 429 and the confirmation comes 20 s later. |

## Step 4. The update window

| | |
| --- | --- |
| Do | Set VM-P's policy **Update window** to a daily window that excludes now (for example a two-hour window starting six hours from now). Register 0.5.2. Wait for VM-P's next check-in. Then press **Update now**. Then set the window to "any time" again. |
| Expect | Before **Update now**: **waiting**, `window`, Event 1032 once. **Update now** installs at once (it ignores the window, not the idle rule): 1033, 1034, **updated** 0.5.2. A window that crosses midnight is accepted by the policy editor. |
| Fail if | It installs outside the window without **Update now**, or **Update now** waits for the window. |
| Evidence | **PASS**, 2026-12-28 UTC. The policy editor accepted 22:00 to 05:00 (crosses midnight); applied by VM-P at 17:30:50. 0.5.2 registered 17:37:48. VM-P asks for its release about hourly, so 18:09:48: 1030, 1031, 1032 `window` once; console **waiting**, `window`; still on 0.5.1 40 minutes later. Update now at 18:50:02: 1033 at once, msiexec exit 0, 1034 at 18:50:25, **updated** 0.5.2; Apps and Features 0.5.2; `update\current` holds only the 0.5.2 MSI. The window was set back to any time after that (18:58:00). VM-S (stable) stayed on 0.5.1. Noticed: the empty time boxes show example times that look filled in. |

## Step 5. Refusals: what the agent will not install

Run each on VM-P with **Update now** (pin VM-P to the release when the ring would not offer it). After each: the device keeps
running 0.5.2 and stays updatable; **Withdraw** the bad release before the next sub-step.

| | Release | Expect (state, reason, Event) | Evidence |
| --- | --- | --- | --- |
| 5a | 0.5.3, manifest signed with K2 (the console trusts K2, the agent does not) | **failed**, `unknown_key`, Event 1035 | **FAIL** on the report, 2026-12-28 UTC. 0.5.3 registered 19:00:28. Update now 19:04:54: the agent refused it at once, `unknown_key`, Event 1035, nothing downloaded, still 0.5.2. But the device page kept showing **updated** (0.5.2): the agent does not report a refused manifest as long as its last update state is updated, which lasts until its first hourly check that finds nothing newer. To be fixed and repeated **Repeat, PASS**, 2026-12-30 UTC, agent 0.7.0 and the console of a9f9cb3: 0.7.1, signed with K2, registered 06:45:04; **Update now**; refused 06:45:37 (Event 1035, `unknown_key`), the console showed **failed**, `unknown_key` at 06:45:44; still 0.7.0. |
| 5b | 0.5.4 registered while VM-P is on the stable ring, then its MSI in `releases_dir` replaced by another file (same name, different bytes); then VM-P back to pilot and **Update now** before the next scan | **failed**, `hash_mismatch` (or `size_mismatch` when the size differs), Event 1035; the console's next scan lists 0.5.4 as refused with the same reason. Record which answer the console gave the download | **PASS**, 2026-12-28 UTC. 0.5.4 registered 19:59:21, its MSI swapped at 19:59:22 (same name and size, last byte changed). The console's scan at 20:14:27 listed it as rejected, `hash_mismatch`, and went on offering it, so the agent's own check was still tested: VM-P to pilot, Update now 20:31:28: 1030, download answered 200 with the changed file, 1035 `hash_mismatch`; page **failed**, still 0.5.2, the file deleted from `update\staging` |
| 5c | pin VM-P to 0.5.1 (older than the 0.5.2 it runs) | **failed**, `downgrade_refused`, Event 1035; nothing downloaded | **SAFE, but not as expected here**, 2026-12-28 UTC. VM-P (0.5.2) pinned to 0.5.1, Update now 19:36:42: the console answered 204, it never offers a version that is not newer, so the agent had nothing to refuse: no state, no event, nothing downloaded, still 0.5.2. The page queued an Update now that could do nothing; fixed after this run (the page says why and disables the button). The agent's own `downgrade_refused` is shown by CI's `selfupdate` job |
| 5d | 0.5.5, MSI not Authenticode-signed | **failed**, `authenticode_invalid`, Event 1035 | **PASS**, 2026-12-28 UTC. Registered 20:53:39; VM-P pinned to it, Update now 20:55:46: 1030, 1035 `authenticode_invalid`, page **failed**, still 0.5.2, nothing left in `update\staging` |
| 5e | 0.5.6, MSI signed by CERT-B | **failed**, `publisher_mismatch`, Event 1035 | **PASS**, 2026-12-28 UTC. Registered 20:53:39; VM-P pinned to it, Update now 20:57:39: 1030, 1035 `publisher_mismatch`, page **failed**, still 0.5.2, nothing left in `update\staging` |
| 5f | a manifest edited by one byte after signing (any release, copied to `releases_dir` under a new stem) | never offered: the console refuses it at the scan, `signature_invalid` | **PASS**, 2026-12-28 19:00:28 UTC: 0.5.4's manifest with its version changed to 0.5.9, under a new stem: rejected at the scan, `signature_invalid`; not registered, so never offered |

Fail if any of them installs, or the device shows another state or reason, or a refused release is offered again by a normal
check before its retry time.

## Step 6. A broken build rolls itself back; the block; Retry update

| | |
| --- | --- |
| Do | Register 0.5.7 (broken) and press **Update now** for VM-P. Note the time of Event 1033. Do not touch the VM. After the rollback, look at the device page; wait one normal check-in; then press **Retry update**; after the second rollback **Withdraw** 0.5.7. |
| Expect | 1033 at T. The new agent never checks in. Between T + 30 min and T + 40 min (the guard task fires at the deadline, then every 10 minutes): the guard stops the service, removes 0.5.7, reinstalls 0.5.2 from `update\current`, starts the service; the restored agent reports **rolled back**, `not_confirmed`, Event 1036. Apps and Features shows 0.5.2. The device page shows 0.5.7 blocked; a normal check-in does not offer it again. **Retry update** clears the block and the attempt runs again, with the same outcome. `logs\update-uninstall-0.5.7.log` and `update-reinstall-0.5.2.log` exist. |
| Fail if | No rollback by T + 40 min; the VM ends with no agent; 0.5.7 is installed again without **Retry update**. |
| Evidence | **PASS**, 2026-12-28 UTC, both rounds. First round: 0.5.7's service says Running and ends at once. T = 1033 at 21:13:56; msiexec exit 0 at 21:13:59, service stopped (SCM 7023). Guard task: SYSTEM, at the deadline 21:43:56, then every 10 minutes, and at boot. 21:43:56 guard starts, 21:43:57 `rolled back`, removed 0.5.7, restored 0.5.2, service running; console **rolled back**, `not_confirmed` at 21:44:01; 0.5.7 blocked for the device; Apps and Features 0.5.2; same device id, still two devices; both tasks, the hand-off and the staged MSI are gone; `update-uninstall-0.5.7.log` and `update-reinstall-0.5.2.log` exist. Event 1036 is written twice, by the guard and by the restored agent. The restored agent's first request for a release was answered 204: not offered again. **Retry update** 22:01:35: block cleared, 1030, 1031, 1033 at once; guard 22:31:35, restored 22:31:36, **rolled back** and blocked again at 22:31:40. |

## Step 7. Power cut during the install

| | |
| --- | --- |
| Do | Register 0.6.0. Press **Update now** for VM-P and, as soon as Event 1033 appears and `msiexec.exe` runs, power the VM off hard (hypervisor reset, not a shutdown). Power it on. |
| Expect | One of two outcomes, both acceptable; record which: (a) Windows Installer rolled the install back: 0.5.2 runs and reports the attempt `failed` (`install_failed`) or **rolled back**; (b) the install completed: the new version starts, confirms itself, **updated**. In both cases the guard task fired at boot (`logs\update-tasks.log`), the service runs, and `update\handoff.json` is gone once the outcome is reported. |
| Fail if | No agent runs after the boot, or the VM stays with a hand-off that never ends. |
| Evidence | **FAIL, repeat needed with a fixed agent**, 2026-12-28 UTC. Outcome (a) was reached, but the guard task did not fire at boot, because it no longer existed. 0.5.2 handed 0.6.0 to msiexec at 23:01:27; power cut 23:01:30, VM started 23:01:43. Both update tasks were gone from Task Scheduler: their files in `System32\Tasks` were intact, their registry entries had not reached the disk. 0.5.2 started by itself (delayed automatic start) at 23:03:58 and closed the update at 23:46:29 as `failed` (`internal`, Event 1035); `handoff.json` gone, service running, same device entry. A cut a little later, with the old agent already removed, would have left no agent and no guard. Fix: the agent flushes the guard task to the disk before the install task is created, and does not start the update if that fails. Measured on VM-P with a test task and a power cut about 1 s after its registration: without the flush the task was lost in 4 of 4 cuts, with it 4 of 4 tasks survived and ran. Two or three cuts in a row, with or without the flush, can bring up Windows' Automatic Repair. The agent's own later retry installed 0.6.0 with no operator action; **updated** was reported by 2026-12-29 01:29 UTC, so the interrupted install was no obstacle. **Repeat with the fixed agent, PASS**, 2026-12-30 UTC. 0.7.0 handed 0.7.2 to msiexec at 07:04:12; power cut 07:04:15.8, Windows up 07:05:09. The guard task was still registered and ran at boot (07:05:13: `the deadline has not passed`). 0.7.0 started by itself 07:07:17 and checked in. At the deadline, 07:34:13, the guard rolled back (`not_confirmed`, Event 1036): 0.7.0 installed again and running at 07:34:16, console **rolled back**, `handoff.json` gone, same device entry. 0.7.2 is now blocked on this device until **Retry update**. A second cut, right after a confirmation (Event 1034 for 0.7.3, power cut 07:49:14): after the restart 0.7.3 runs and checks in, the rollback copy is 0.7.3's MSI, no hand-off is left, console **updated**, program files intact. Left over: both update tasks came back, because their deletion had not reached the disk; their program is gone, so each run fails (0x80070002) and does nothing. |

## Step 8. An offline PC catches up

| | |
| --- | --- |
| Do | Shut VM-P down. Register the next release (0.6.1) and **Promote to stable**. Power VM-P on after at least two hours. |
| Expect | At its first check-ins after the boot VM-P takes the newest release its ring sees, **updated**, with no operator action. |
| Fail if | It stays on the old version for more than two hours after the boot without a waiting reason. |
| Evidence | **PASS**, 2026-12-29 UTC. VM-P shut down 02:21:29 on 0.6.0. 0.6.1 registered 02:30:00 and promoted to stable. VM-P powered on 04:25:07, after 2 h 3 min off; the agent started 04:27:18, found and verified 0.6.1 and handed it over in the same second, and confirmed 0.6.1 at 04:27:42 (Events 1030, 1031, 1033, 1034, attempt 1), before the backup that was due at 04:29:21. No operator action, no waiting reason. VM-S (stable) took 0.6.1 from 0.5.1 by itself at its check at 03:03:47. Both rollback copies are the 0.6.1 MSI. |

## Step 9. A withdrawn release

| | |
| --- | --- |
| Do | Register 0.6.2. Before VM-P takes it (set an update window that excludes now), **Withdraw** it. Wait two check-ins. Then on a device that already runs a release, withdraw that release. |
| Expect | VM-P's target goes back to the newest release that is not withdrawn; 0.6.2 is never downloaded. A device running a withdrawn release keeps it (no downgrade) and shows no error. |
| Fail if | A withdrawn release is installed, or a device is moved to an older version. |
| Evidence | **PASS, with a gap found and fixed**, 2026-12-29 UTC. VM-P's update window set to 03:00-04:00 (applied 21:36:12), 0.6.2 registered 21:36:23. On purpose VM-P was left to find it first: 21:49:12 found, downloaded, verified, waiting (`window`), so "never downloaded" does not apply. 0.6.2 withdrawn 21:50:06; at its next check (22:44:36, answer 204) VM-P dropped it and stayed on 0.6.1. 0.6.1, which both run, withdrawn 23:06:34; VM-P (23:47:54) and VM-S (00:09:40) asked, got 204, kept 0.6.1, services running, no error events. Gap: between the withdrawal and the next hourly check a waiting device would still have installed the release once its window opened; the agent on main now asks the console again right before an install. Display faults of the lab's console build: the dropped 0.6.2 stayed "waiting" (fixed on main), and Running showed 1 for 0.6.1 instead of 2 (fix written). The staged 0.6.2 MSI stays in `update\staging`. **Repeat with the fixed agent and console, PASS**, 2026-12-30 UTC: VM-P (0.7.3, window 05:00-06:00 local) downloaded 0.7.4 at 08:52:41 and waited (`window`). 0.7.4 withdrawn 09:02:14; window opened, applied on the device 09:07:39; at 09:07:41 it asked again, got 204, and did not install: still 0.7.3, and the console no longer shows it as waiting. |

## Step 10. Promote pilot to stable

| | |
| --- | --- |
| Do | Register 0.6.3. Watch both VMs for two check-ins. Then **Promote to stable**. (Earlier steps promoted nothing but 0.6.1, so VM-S runs 0.6.1 here.) |
| Expect | VM-P (pilot) takes 0.6.3; VM-S (stable) does not until the promotion, then takes it. Neither the manifest nor the signature changed (promotion needs no new signature). |
| Fail if | VM-S takes a pilot release before the promotion, or the promotion needs a new file. |
| Evidence | **PASS**, 2026-12-30 UTC. 0.6.3 registered on the pilot ring 00:11:11. VM-P took it by itself 00:11:37, confirmed 00:12:00 (its policy had just changed, which started a check at once). VM-S asked 01:10:11: 204, stayed on 0.6.1. Promoted about 01:16; the MSI, the manifest and the signature in `releases_dir` have the same SHA-256 before and after. VM-S took 0.6.3 at its next check, 02:10:06, confirmed 02:10:30. |

## Step 11. Pin version and Follow ring

| | |
| --- | --- |
| Do | **Pin version** VM-S to its current version. Register a newer release and promote it. Wait two check-ins. Then **Follow ring**. |
| Expect | Pinned: VM-S stays where it is, nothing downloaded; the device page says why. **Follow ring**: it takes the newest stable release. |
| Fail if | A pinned device moves, or **Follow ring** leaves it pinned. |
| Evidence | **PASS**, 2026-12-30 UTC. VM-S pinned to 0.6.3, which it ran, at about 02:13:45; 0.6.4 promoted to stable 02:14. The device page: pinned version 0.6.3, target 0.6.3, a pinned device is offered only that version. VM-S asked at 03:08:10 and 04:07:15: both answered 204; still 0.6.3, nothing downloaded, no update events. **Follow ring** at about 06:02:30: VM-S took 0.6.4 by itself, confirmed by 06:14:32. |

## Step 12. The RMM wrapper places a lost rollback copy; a withdrawn running version

| | |
| --- | --- |
| Do | On VM-P, elevated, delete `C:\ProgramData\CryoBackup\update\current\*.msi`. Register a newer release and press **Update now**. Then run the RMM wrapper with the MSI of the version VM-P runs. Press **Update now** again. Second part: after a confirmed update to version X, **Withdraw** X, delete the MSI in `update\current` again, and wait two hours. Then run the wrapper with X's MSI. |
| Expect | Without a copy: **failed**, `internal`, Event 1038 ("run the RMM installer once on this device"); nothing installed. The wrapper prints `placed the rollback copy ...`; **Update now** then installs. Second part: the agent cannot download the withdrawn running version, so it reports `failed` and Event 1038 about once an hour; after the wrapper run the copy is in place and the next attempt proceeds. During any **installing** state, a wrapper run prints `a self-update is in flight (update\handoff.json): update\ is left alone` and exits 0. |
| Fail if | An update starts without a rollback copy; the wrapper fails its run because of the copy; the wrapper touches `update\` during a hand-off. |
| Evidence | **PASS, with one difference from the expectation**, 2026-12-30 UTC. Copy deleted 01:58:08. **Update now** 02:07:01: 0.6.4 downloaded and verified, then Event 1038 and **failed**, `internal` at 02:07:02; nothing installed. Wrapper with 0.6.3's MSI 02:07:31: `placed the rollback copy ...`, exit 0. **Update now** 02:12:49: 0.6.4 installed (attempt 2), confirmed 02:13:12. A wrapper run during that hand-off printed `a self-update is in flight ... left alone`, exit 0. Second part: 0.6.5 confirmed 02:14:43, withdrawn 02:15:35, copy deleted 02:15:47. **Difference:** up to 04:18 the agent wrote no Event 1038 and the console kept showing **updated**. The hourly repair runs only while a confirmed update still lacks its copy; a copy that is lost later goes unnoticed until the next update, which is then refused as in the first part. Wrapper with 0.6.5's MSI 04:20:43: copy placed, same SHA-256 as the source, exit 0. **Changed the same day:** the agent now looks for the copy at every check that finds nothing newer, and reports one still missing 10 minutes later. On VM-P with 0.9.3: installed by the wrapper, no report in 11 minutes; copy deleted 17:11:21, nothing at the first look, **failed** in the console by 17:22:29; copy placed by the wrapper, report gone at the next check (17:23:13). |

## Step 13. A 3010 install that is not rebooted within 30 minutes (observe and record)

| | |
| --- | --- |
| Do | On VM-P, elevated, hold `C:\Program Files\CryoBackup\restic.exe` open so Windows Installer must replace it at reboot: `$h = [IO.File]::Open('C:\Program Files\CryoBackup\restic.exe', 'Open', 'Read', 'Read')`. Register a newer release, press **Update now**, and do not reboot. After 45 minutes, `$h.Close()` and reboot. |
| Expect | Record what happens; this is the case ADR 0041 leaves to observation. msiexec exits 3010 (recorded as success); if the new agent cannot run before the reboot, it never confirms, and the guard rolls back at the deadline (`not_confirmed`, Event 1036). Record the exit code in `logs\update-install-<v>.log`, the state on the device page at +30 and +45 minutes, and the version after the reboot. |
| Fail if | The VM ends with no working agent after the reboot. |
| Evidence | **Observed; no agent lost, but a defect found**, 2026-12-30 UTC. First try, `restic.exe` held open by a program as described: the Restart Manager shut that program down, msiexec exited 0, 0.6.6 confirmed 05:24:19, so no 3010. Second try, held through the local SMB server (the holder is then System, which cannot be shut down): 0.6.6 to 0.7.0 at 06:15:30, msiexec exit 3010 (`update-install-0.7.0.log`), and the new agent ran and confirmed itself at 06:15:32, before any reboot. So the guard had nothing to do, and the +30 and +45 minute states were not waited for. **Defect:** the removal of the old version had scheduled `restic.exe` for deletion at the reboot, and the new version did not write its own copy because the file was still there and identical. After the reboot (06:17:28) `restic.exe` was gone. The agent ran, wrote Event 1001 and refused backups; the console showed **FAILED**, restic not verified, with the advice to reinstall. The RMM wrapper with the same version said `nothing to do` and did not repair it. `msiexec /fa` failed with 1603 (Error 1706: it looks for the package in the emptied `update\staging`); `msiexec /fvamus` with the MSI in `update\current` repaired it. **Fixed the same day**: the package sets `REINSTALLMODE=amus`, so the installer also schedules the new copy. Self-update 0.7.3 to 0.8.0 on VM-P with the same hold: exit 3010 (14:14:51), confirmed 14:15:11, and after the reboot (14:17:09) `restic.exe` was there with the right hash. The same held for an upgrade between two fixed packages, for the guard's sequence (`/x` new, `/i` old) and for an upgrade that failed. **Left:** if the holder lets go between the removal and the copy, the deletion stays scheduled and the reboot still deletes the file (reproduced). The RMM wrapper now repairs such a device: on VM-P with `restic.exe` deleted (Event 1001), an older MSI gave exit 4 and named the version, the 0.8.0 MSI put the file back, and a second run said `nothing to do`. |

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
