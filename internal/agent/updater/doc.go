// Package updater is the Windows agent's self-update (ADR 0041 decisions 1,
// 2, 4, 5 and 8): find a newer release, verify it twice, download it, wait
// for an allowed moment, hand the MSI to Windows Installer outside the
// service, confirm the new version, and roll a broken build back with a
// guard that does not depend on the new build.
//
// # On or off
//
// Evaluate decides from the build stamp (internal/buildinfo): on only for a
// release version X.Y.Z with at least one release key and an Authenticode
// publisher. Otherwise off, and update_agent is answered as failed
// (self_update_off). A misbuilt agent (a malformed key, keys without a
// publisher) says so as a warning in agent.log and Event Log 1037.
//
// # The steps
//
//  1. Check: at start after the first accepted check-in, every 60 minutes
//     +-10 %, when the policy's release_target names a newer release, and on
//     update_agent (check now; the attempt ignores the update window and the
//     retry backoff). GET /release?current=<running>; 204 is nothing newer.
//  2. First check: release.Verify with the built-in keys, then the product,
//     a version newer than the running one (downgrade_refused) and the
//     Windows build (unsupported_os).
//  3. Download, only while idle (no backup, restore or forget): resumable
//     with Range into update\staging\<name>.part, never past the manifest's
//     size; size and SHA-256 must match before the rename to <name>.
//  4. Second check: Authenticode (WinVerifyTrust, revocation for the whole
//     chain but the root) and a signer whose CN or O is the publisher
//     (ordinal, case-insensitive: the RMM wrapper's rule). A check that
//     cannot complete fails closed and is tried again later.
//  5. Wait: idle, no scheduled backup within 30 minutes, inside the update
//     window (unless forced). Status waiting with busy, before_backup or
//     window. Right before the install the console is asked again when its
//     last answer is a minute old: a release withdrawn while the device
//     waited is not installed, and neither is one while the console does not
//     answer with it (status pending, asked again every 5 minutes). From the
//     decision on, no new run starts.
//  6. Rollback copy: update\current\ must hold an MSI of the running version
//     (ProductVersion X.Y.Z) that passes the same Authenticode rule; without
//     one the update does not start (failed, internal; Event Log 1038). Every
//     check that finds nothing newer looks for it too: a copy still missing
//     at a second look 10 minutes later is reported then (failed, internal,
//     the running version as the target), not at the next update.
//  7. Hand-off: copy the running executable to update\guard\
//     cryo-agent-guard.exe, write update\handoff.json (phase installing, a
//     fresh random id), register the guard task (at the deadline, handoff +
//     30 min in whole seconds, then every 10 minutes, and at boot), write its
//     registration to the disk (a power cut would lose it otherwise), and
//     only then register the install task (at once). Both carry the id.
//     Status installing.
//  8. Install task (update-install): msiexec /i, then installing ->
//     installed or install_failed with the exit code. The old agent, if it
//     still runs, reports install_failed, flushes the volume and the registry
//     (Windows Installer has put the old version back) and clears the record.
//  9. Confirmation: the new agent finds the record naming its version (any
//     phase but rolling_back: that it runs proves no install failure and no
//     rollback removed it; msiexec 0, 3010 and 1641 are success) and, after
//     its first accepted check-in, flushes the volume and the registry (the
//     guard is no help from here on), moves it to confirmed, deletes both
//     tasks, keeps the new MSI as update\current\'s rollback copy, clears
//     staging and the guard copy and the record, and reports updated.
//  10. Guard (update-guard): nothing to do when confirmed, ended, another
//     hand-off's, or before the deadline (a run up to 2 minutes early waits
//     for it and then decides on the record as it is then). Otherwise, with
//     the lock held throughout: rolling_back, stop the service, msiexec /x
//     the new MSI, msiexec /i the rollback copy, start the service, flush
//     the volume and the registry, rolled_back, delete both tasks. A failed
//     rollback stays rolling_back for the next run; the third failure ends in
//     guard_failed. The agent that runs reports rolled_back (and keeps the
//     version in its local record: a normal check never installs it again;
//     only update_agent naming it clears it) or failed with the reason,
//     clears the record and stays updatable.
//
// handoff.go has the phase diagram. The record is the only hand-off state:
// one file written atomically (temporary file, flushed, renamed), changed only
// by a compare-and-swap on its id and phase under one exclusive OS lock
// (LockFileEx on update\handoff.lock), which the OS releases when its holder
// exits or crashes. Nothing about the lock is in a file's contents.
//
// Two rules hold everywhere. Persist first, then act: a record or state
// change is written (atomically, checked) before anything that depends on it
// is deleted or reported; a failed write deletes nothing, so the next run
// finishes the job, and a repeated report is harmless (state.json names the
// last hand-off reported). Never clear on an unproven error: only a record
// that is gone, another hand-off's or in a terminal phase is cleared; an I/O
// error keeps everything for later, and a record that does not parse is
// removed only after it is read again under the lock. While the running
// version is the record's target, the guard stays armed until its first
// accepted check-in.
//
// A release response that fails release.Verify is never trusted: its version
// appears only when it is a release X.Y.Z ("unknown" otherwise), it never
// clears a verified target, the forced flag or a retry time, and it has its
// own backoff.
//
// # update\ (under the state directory, the state directory's DACL)
//
//	state.json           State: the heartbeat's status, whether it was reported,
//	                     the retry time, the forced version, the rolled-back record
//	handoff.json         Handoff: id, phase, from, to, msi, msi_sha256, rollback_msi,
//	                     rollback_sha256, handoff_at, deadline, attempt, reason,
//	                     install_exit_code, guard_attempts, guard_step,
//	                     guard_exit_code, uninstall_exit_code, reinstall_exit_code,
//	                     updated_at
//	handoff.lock         the lock file (empty; the lock is the OS's)
//	staging\<name>.part  the download in progress
//	staging\<name>       the downloaded MSI, size and hash verified
//	current\<name>.msi   the running version's MSI: the rollback copy
//	guard\cryo-agent-guard.exe  the old agent executable the tasks run
//	task-*.xml           a task definition, only while schtasks reads it
//
// msiexec logs go to logs\update-install-<v>.log, update-uninstall-<v>.log and
// update-reinstall-<v>.log; the task subcommands log to logs\update-tasks.log.
//
// Everything that runs msiexec, schtasks, the service manager or
// WinVerifyTrust is behind an interface (Runner, Tasks, ServiceControl,
// Authenticode, Host, Console), so the state machine is tested without them.
// Off Windows the platform pieces fail closed and the package builds.
package updater
