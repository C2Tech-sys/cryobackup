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
//     window. From the decision on, no new run starts.
//  6. Rollback copy: update\current\ must hold an MSI of the running version
//     (ProductVersion X.Y.Z) that passes the same Authenticode rule; without
//     one the update does not start (failed, internal; Event Log 1038).
//  7. Hand-off: copy the running executable to update\guard\
//     cryo-agent-guard.exe, write pending.json, register the guard task (at
//     the deadline, handoff + 30 min in whole seconds, then every 10
//     minutes, and at boot) and the install task (at once). Status installing. If msiexec fails while this agent still
//     runs, install_result.json says so: failed, install_failed with the exit
//     code; both tasks and the staged files go.
//  8. Confirmation: the new agent finds pending.json naming its version and,
//     after its first accepted check-in, writes confirmed.json, deletes both
//     tasks, keeps the new MSI as update\current\'s rollback copy, clears
//     staging and the guard copy, and reports updated.
//  9. Guard (update-guard): nothing to do when confirmed or before the
//     deadline (a run up to 2 minutes early waits for it). Otherwise roll back (stop the service, msiexec /x the new
//     MSI, msiexec /i the rollback copy, start the service), write
//     rolled_back.json and delete both tasks. The restored agent reports
//     rolled_back and keeps the version in its local record: a normal check
//     never installs it again; only update_agent naming it clears it. A
//     rollback that fails 3 times ends in guard_failed.json: the agent
//     reports failed with the reason and stays updatable; a claim
//     (rollback.lock) past 3 attempts or 2 hours old is stale and ignored.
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
//	staging\<name>.part  the download in progress
//	staging\<name>       the downloaded MSI, size and hash verified
//	current\<name>.msi   the running version's MSI: the rollback copy
//	guard\cryo-agent-guard.exe  the old agent executable the tasks run
//	pending.json         Pending: from, to, msi, msi_sha256, rollback_msi,
//	                     rollback_sha256, handoff_at, deadline, attempt
//	install_result.json  InstallResult: version, exit_code, finished_at
//	confirmed.json       Confirmed: version, confirmed_at
//	rolled_back.json     RolledBack: version, from, reason, install_exit_code,
//	                     uninstall_exit_code, reinstall_exit_code, attempt, at
//	rollback.lock        the guard's claim: at, attempts
//	guard_failed.json    GuardFailedRecord: version, from, reason, install_exit_code,
//	                     step, exit_code, attempts, attempt, at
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
