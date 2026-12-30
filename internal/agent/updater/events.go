package updater

import (
	"strconv"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// Event Log ids of the self-update (deploy/windows/eventlog/messages.mc,
// service.EventIDs). Every line carries versions, reason codes and exit codes
// only: never a path, never a client file.
const (
	EventFound       = 1030 // info: a newer release was found
	EventDownloaded  = 1031 // info: the MSI was downloaded and passed both checks
	EventWaiting     = 1032 // info: the install waits (busy, before_backup, window); once per reason
	EventInstalling  = 1033 // info: the MSI was handed to Windows Installer
	EventUpdated     = 1034 // info: the new version confirmed itself
	EventFailed      = 1035 // warning: the attempt failed; the old version still runs
	EventRolledBack  = 1036 // warning: the new version was removed and the old one put back
	EventOff         = 1037 // warning: self-update is off because the build is misbuilt
	EventNoRollback  = 1038 // warning: no verified rollback copy of the running version; no update starts
	EventGuardFailed = 1039 // error: the guard could not put the previous version back
)

func msgFound(from, to string) string {
	return "self-update: release " + to + " found (running " + from + ")"
}

func msgDownloaded(to string) string {
	return "self-update: release " + to + " downloaded; manifest, size, hash and Authenticode publisher verified"
}

func msgWaiting(to string, why api.UpdateReason) string {
	return "self-update: release " + to + " waits to install: " + string(why)
}

func msgInstalling(from, to string, attempt int) string {
	return "self-update: release " + to + " handed to Windows Installer (from " + from + ", attempt " + strconv.Itoa(attempt) + "); the guard rolls back if it is not confirmed within 30 minutes"
}

func msgUpdated(to string) string {
	return "self-update: updated to " + to + "; the new version checked in and confirmed itself"
}

func msgFailed(to string, why api.UpdateReason, attempt int, exit *int) string {
	m := "self-update: release " + to + " failed: " + string(why) + " (attempt " + strconv.Itoa(attempt)
	if exit != nil {
		m += ", msiexec exit " + strconv.Itoa(*exit)
	}
	return m + "); this version keeps running"
}

func msgRolledBack(to, from string, why api.UpdateReason) string {
	return "self-update: release " + to + " was rolled back (" + string(why) + "); " + from + " runs again and " + to + " is not installed again unless the operator retries it"
}

func msgNoRollback(to, running string) string {
	return "self-update: release " + to + " not started: no verified rollback copy of the running version " + running +
		" in the update\\current folder (run the RMM installer once on this device to provide it)"
}

func msgCopyLost(running string) string {
	return "self-update: no verified rollback copy of the running version " + running + " in the update\\current folder, so this agent cannot update itself; " +
		"run the RMM installer once on this device to provide it (checked about every hour, this warning at most hourly)"
}

func msgRollbackCopyPending(to string) string {
	return "self-update: " + to + " runs, but its MSI is not in the update\\current folder as the rollback copy; " +
		"it is downloaded again from the console and placed (tried every hour, this warning at most hourly), " +
		"and no further update starts until it is in place"
}

func msgGuardFailed(to, from string, step string, exit int) string {
	return "self-update guard: putting " + from + " back in place of " + to + " failed at " + step + " (msiexec exit " + strconv.Itoa(exit) +
		"); the guard tries again at its next run (every 10 minutes and at boot), " + strconv.Itoa(maxGuardAttempts) + " times in all"
}

func msgGuardFailedThenConfirmed(to, step string, exit int) string {
	return "self-update: an earlier rollback of " + to + " failed at " + step + " (msiexec exit " + strconv.Itoa(exit) +
		") and was given up; " + to + " runs and confirmed itself"
}
