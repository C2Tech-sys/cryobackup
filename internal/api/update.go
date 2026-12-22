package api

import (
	"errors"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// UpdateState is where a device's self-update stands (ADR 0041 decision 6),
// as the agent reports it in HeartbeatRequest.Update. "Not seen" is the
// console's own state for a device that never reported one, so it is not here.
type UpdateState string

// Update states, in the order an update moves through them.
const (
	// UpdatePending: the agent knows its target and has not started.
	UpdatePending UpdateState = "pending"
	// UpdateWaiting: the agent may not start yet; Reason says why (busy,
	// window, before_backup).
	UpdateWaiting UpdateState = "waiting"
	// UpdateDownloading: the MSI is being fetched.
	UpdateDownloading UpdateState = "downloading"
	// UpdateVerifying: size, hash, Authenticode and publisher are being checked.
	UpdateVerifying UpdateState = "verifying"
	// UpdateInstalling: the MSI has been handed to Windows Installer.
	UpdateInstalling UpdateState = "installing"
	// UpdateUpdated: the target version runs and confirmed itself.
	UpdateUpdated UpdateState = "updated"
	// UpdateFailed: the attempt stopped; Reason is a failure reason and the
	// old version still runs.
	UpdateFailed UpdateState = "failed"
	// UpdateRolledBack: the new version was installed and then removed by the
	// guard (Reason not_confirmed) or by the MSI's own rollback (Reason
	// install_failed), and the previous version runs again (ADR 0041 decision 5).
	UpdateRolledBack UpdateState = "rolled_back"
)

// UpdateReason qualifies a waiting, failed or rolled-back update. Like every
// reason in this protocol it is a fixed code, never text.
type UpdateReason string

// Waiting reasons (UpdateWaiting), ADR 0041 decision 4.
const (
	// UpdateReasonBusy: a backup, restore or forget is running.
	UpdateReasonBusy UpdateReason = "busy"
	// UpdateReasonWindow: outside the policy's update window.
	UpdateReasonWindow UpdateReason = "window"
	// UpdateReasonBeforeBackup: a scheduled backup is due within 30 minutes.
	UpdateReasonBeforeBackup UpdateReason = "before_backup"
)

// Failure reasons (UpdateFailed; UpdateRolledBack takes only not_confirmed
// or install_failed). Three of them are the verification errors of
// internal/release, one to one: see ReleaseFailureReason.
const (
	UpdateReasonDownloadFailed      UpdateReason = "download_failed"      // the transfer failed after its retries
	UpdateReasonSizeMismatch        UpdateReason = "size_mismatch"        // the file is not the manifest's size
	UpdateReasonHashMismatch        UpdateReason = "hash_mismatch"        // the file's SHA-256 is not the manifest's
	UpdateReasonUnknownKey          UpdateReason = "unknown_key"          // release.ErrUnknownKey
	UpdateReasonSignatureInvalid    UpdateReason = "signature_invalid"    // release.ErrSignatureInvalid
	UpdateReasonManifestInvalid     UpdateReason = "manifest_invalid"     // release.ErrManifestInvalid
	UpdateReasonAuthenticodeInvalid UpdateReason = "authenticode_invalid" // the MSI's Authenticode signature does not verify
	UpdateReasonPublisherMismatch   UpdateReason = "publisher_mismatch"   // it verifies, but not as buildinfo.Publisher
	UpdateReasonDowngradeRefused    UpdateReason = "downgrade_refused"    // the target is not newer than the running version
	UpdateReasonUnsupportedOS       UpdateReason = "unsupported_os"       // the Windows build is below min_windows_build
	UpdateReasonDiskFull            UpdateReason = "disk_full"            // no room to stage the MSI and the rollback copy
	UpdateReasonInstallFailed       UpdateReason = "install_failed"       // msiexec failed; see install_exit_code
	UpdateReasonNotConfirmed        UpdateReason = "not_confirmed"        // the new version never checked in; the guard rolled it back
	UpdateReasonInternal            UpdateReason = "internal"             // anything else; the agent log has the detail
)

var (
	updateStates = []UpdateState{
		UpdatePending, UpdateWaiting, UpdateDownloading, UpdateVerifying,
		UpdateInstalling, UpdateUpdated, UpdateFailed, UpdateRolledBack,
	}
	updateWaitingReasons = []UpdateReason{UpdateReasonBusy, UpdateReasonWindow, UpdateReasonBeforeBackup}
	updateFailureReasons = []UpdateReason{
		UpdateReasonDownloadFailed, UpdateReasonSizeMismatch, UpdateReasonHashMismatch,
		UpdateReasonUnknownKey, UpdateReasonSignatureInvalid, UpdateReasonManifestInvalid,
		UpdateReasonAuthenticodeInvalid, UpdateReasonPublisherMismatch, UpdateReasonDowngradeRefused,
		UpdateReasonUnsupportedOS, UpdateReasonDiskFull, UpdateReasonInstallFailed,
		UpdateReasonNotConfirmed, UpdateReasonInternal,
	}
	updateRollbackReasons = []UpdateReason{UpdateReasonNotConfirmed, UpdateReasonInstallFailed}
)

// UpdateStatus is the agent's self-update state, the optional Update field of
// a heartbeat (ADR 0041 decision 6). An agent with nothing to update, or one
// that never updates itself (no release key built in), leaves it out; an
// older agent never sends it.
//
// TargetVersion is the release the attempt is about (a release X.Y.Z). Since
// is when the agent entered State. Attempt counts the attempts at this target,
// from 1. InstallExitCode is msiexec's exit code, sent only with the reason
// install_failed.
type UpdateStatus struct {
	TargetVersion   string       `json:"target_version"`
	State           UpdateState  `json:"state"`
	Reason          UpdateReason `json:"reason,omitempty"`
	Since           time.Time    `json:"since"`
	Attempt         int          `json:"attempt"`
	InstallExitCode *int         `json:"install_exit_code,omitempty"`
}

// Validate checks the update status. waiting needs a waiting reason, failed a
// failure reason, rolled_back not_confirmed or install_failed; every other
// state has no reason. install_exit_code comes only with install_failed.
func (s UpdateStatus) Validate() error {
	var c collector
	if !release.IsRelease(s.TargetVersion) {
		c.add("target_version", "must be a release version X.Y.Z")
	}
	c.notBeforeMin("since", s.Since)
	if s.Attempt < 1 {
		c.add("attempt", "must be at least 1")
	}
	known := has(updateWaitingReasons, s.Reason) || has(updateFailureReasons, s.Reason)
	switch {
	case !has(updateStates, s.State):
		c.add("state", msgUnknown)
	case s.Reason != "" && !known:
		c.add("reason", msgUnknown)
	case s.State == UpdateWaiting && !has(updateWaitingReasons, s.Reason):
		c.add("reason", "must be a waiting reason when state is waiting")
	case s.State == UpdateFailed && !has(updateFailureReasons, s.Reason):
		c.add("reason", "must be a failure reason when state is failed")
	case s.State == UpdateRolledBack && !has(updateRollbackReasons, s.Reason):
		c.add("reason", "must be not_confirmed or install_failed when state is rolled_back")
	case s.State != UpdateWaiting && s.State != UpdateFailed && s.State != UpdateRolledBack && s.Reason != "":
		c.add("reason", "is only allowed when state is waiting, failed or rolled_back")
	}
	if s.InstallExitCode != nil && s.Reason != UpdateReasonInstallFailed {
		c.add("install_exit_code", "is only allowed with reason install_failed")
	}
	return c.err()
}

// ReleaseFailureReason maps an error of release.Verify onto its update
// failure reason: unknown_key, signature_invalid or manifest_invalid, one to
// one; nil is ""; any other error is internal.
func ReleaseFailureReason(err error) UpdateReason {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, release.ErrUnknownKey):
		return UpdateReasonUnknownKey
	case errors.Is(err, release.ErrSignatureInvalid):
		return UpdateReasonSignatureInvalid
	case errors.Is(err, release.ErrManifestInvalid):
		return UpdateReasonManifestInvalid
	}
	return UpdateReasonInternal
}
