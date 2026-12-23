package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/api"
)

// File names under update\ (doc.go has the layout and the formats).
const (
	fileState         = "state.json"
	filePending       = "pending.json"
	fileInstallResult = "install_result.json"
	fileConfirmed     = "confirmed.json"
	fileRolledBack    = "rolled_back.json"
	fileRollbackLock  = "rollback.lock"
	fileGuardFailed   = "guard_failed.json"
	// GuardExeName is the copy of the running agent that runs the two tasks.
	GuardExeName = "cryo-agent-guard.exe"
	partSuffix   = ".part"
)

// Paths is the self-update's file layout under one state directory.
type Paths struct {
	Layout config.Layout
}

func (p Paths) dir() string               { return p.Layout.UpdateDir() }
func (p Paths) StagingDir() string        { return p.Layout.UpdateStagingDir() }
func (p Paths) CurrentDir() string        { return p.Layout.UpdateCurrentDir() }
func (p Paths) GuardDir() string          { return p.Layout.UpdateGuardDir() }
func (p Paths) GuardExe() string          { return filepath.Join(p.GuardDir(), GuardExeName) }
func (p Paths) State() string             { return filepath.Join(p.dir(), fileState) }
func (p Paths) Pending() string           { return filepath.Join(p.dir(), filePending) }
func (p Paths) InstallResult() string     { return filepath.Join(p.dir(), fileInstallResult) }
func (p Paths) Confirmed() string         { return filepath.Join(p.dir(), fileConfirmed) }
func (p Paths) RolledBack() string        { return filepath.Join(p.dir(), fileRolledBack) }
func (p Paths) RollbackLock() string      { return filepath.Join(p.dir(), fileRollbackLock) }
func (p Paths) GuardFailed() string       { return filepath.Join(p.dir(), fileGuardFailed) }
func (p Paths) Staged(name string) string { return filepath.Join(p.StagingDir(), name) }
func (p Paths) Part(name string) string   { return filepath.Join(p.StagingDir(), name+partSuffix) }
func (p Paths) TaskXML(task string) string {
	return filepath.Join(p.dir(), "task-"+taskFileTag(task)+".xml")
}

// msiexec logs go to the device-local logs folder (never uploaded): they name
// product paths, never client files.
func (p Paths) installLog(version string) string {
	return filepath.Join(p.Layout.LogsDir(), "update-install-"+version+".log")
}
func (p Paths) uninstallLog(version string) string {
	return filepath.Join(p.Layout.LogsDir(), "update-uninstall-"+version+".log")
}
func (p Paths) reinstallLog(version string) string {
	return filepath.Join(p.Layout.LogsDir(), "update-reinstall-"+version+".log")
}

// ensure creates the update folders a self-update writes to. The layout
// creates them with the state directory's DACL at every start; this only
// covers a folder removed since.
func (p Paths) ensure() error {
	for _, d := range []string{p.dir(), p.StagingDir(), p.CurrentDir(), p.GuardDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// State is update\state.json: what the agent reports and remembers between
// starts.
type State struct {
	// Status is the heartbeat's Update field; nil = nothing to report.
	Status *api.UpdateStatus `json:"status,omitempty"`
	// Reported: a heartbeat carrying exactly Status was accepted.
	Reported bool `json:"reported,omitempty"`
	// NextAttempt: a failed attempt is not repeated by a normal check before it.
	NextAttempt time.Time `json:"next_attempt,omitempty"`
	// Forced is the version an update_agent command asked for: its attempt
	// ignores the update window and the retry backoff.
	Forced string `json:"forced,omitempty"`
	// RolledBack is the local record of decision 5: versions that rolled back
	// on this device, with the reason. A normal check never installs one of
	// them again; only update_agent naming the version clears it.
	RolledBack map[string]api.UpdateReason `json:"rolled_back,omitempty"`
}

// Pending is update\pending.json, written by the old agent at the hand-off
// and read by the install task, the guard and the new agent.
type Pending struct {
	From           string    `json:"from"`
	To             string    `json:"to"`
	MSI            string    `json:"msi"`
	MSISHA256      string    `json:"msi_sha256"`
	RollbackMSI    string    `json:"rollback_msi"`
	RollbackSHA256 string    `json:"rollback_sha256"`
	HandoffAt      time.Time `json:"handoff_at"`
	Deadline       time.Time `json:"deadline"`
	Attempt        int       `json:"attempt"`
}

// InstallResult is update\install_result.json, written by "update-install"
// when msiexec returned. ExitCode -1 means msiexec could not be run or ran
// out of its time limit.
type InstallResult struct {
	Version    string    `json:"version"`
	ExitCode   int       `json:"exit_code"`
	FinishedAt time.Time `json:"finished_at"`
}

// Confirmed is update\confirmed.json, written by the new agent after its
// first check-in the console accepted.
type Confirmed struct {
	Version     string    `json:"version"`
	ConfirmedAt time.Time `json:"confirmed_at"`
}

// RolledBack is update\rolled_back.json, written by the guard when it put the
// previous version back. The exit codes are msiexec's; InstallExitCode is the
// failed install's code (reason install_failed only).
type RolledBack struct {
	Version           string           `json:"version"`
	From              string           `json:"from"`
	Reason            api.UpdateReason `json:"reason"`
	InstallExitCode   *int             `json:"install_exit_code,omitempty"`
	UninstallExitCode int              `json:"uninstall_exit_code"`
	ReinstallExitCode int              `json:"reinstall_exit_code"`
	Attempt           int              `json:"attempt"`
	At                time.Time        `json:"at"`
}

// rollbackLock is update\rollback.lock: the guard's claim, created before it
// changes anything, so a confirmation that comes in during a rollback does not
// go ahead (and a guard does not roll back an update that was just confirmed).
type rollbackLock struct {
	At       time.Time `json:"at"`
	Attempts int       `json:"attempts"`
}

// maxLockAge: a claim older than the guard task's own time limit (two
// hours) belongs to a guard run that no longer exists.
const maxLockAge = 2 * time.Hour

// lockHeld reports whether update\rollback.lock is a live claim: readable,
// fewer than maxGuardAttempts attempts, and younger than maxLockAge. A
// stale claim (a guard that gave up, crashed or was killed) is removed, so it
// can never disable self-update for good.
func lockHeld(p Paths, now time.Time) bool {
	var l rollbackLock
	ok, err := readJSON(p.RollbackLock(), &l)
	if !ok && err == nil {
		return false
	}
	if err == nil && l.Attempts < maxGuardAttempts && now.Sub(l.At) < maxLockAge {
		return true
	}
	_ = removeFile(p.RollbackLock())
	return false
}

// GuardFailedRecord is update\guard_failed.json: the guard gave up after
// maxGuardAttempts rollbacks that did not complete. Reason is why it was
// rolling back (not_confirmed or install_failed); Step and ExitCode say where
// the rollback stopped.
type GuardFailedRecord struct {
	Version         string           `json:"version"`
	From            string           `json:"from"`
	Reason          api.UpdateReason `json:"reason"`
	InstallExitCode *int             `json:"install_exit_code,omitempty"`
	Step            string           `json:"step"`
	ExitCode        int              `json:"exit_code"`
	Attempts        int              `json:"attempts"`
	Attempt         int              `json:"attempt"`
	At              time.Time        `json:"at"`
}

// readJSON reads one record. ok is false when the file does not exist; a
// file that does not parse is an error.
func readJSON(path string, v any) (ok bool, err error) {
	b, err := os.ReadFile(path) //nolint:gosec // a fixed name under the protected state directory
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, errors.New("updater: " + filepath.Base(path) + " is not valid JSON")
	}
	return true, nil
}

// writeJSON writes one record atomically (temporary file, then rename).
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(path, append(b, '\n'), 0o600)
}

// removeFile removes a file; a file that is not there is not an error.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// emptyDir removes everything inside dir and keeps dir (the layout checks
// every update folder's DACL at each start, so they stay).
func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var first error
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// fileSHA256 is the lowercase hex SHA-256 of a file.
func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path) //nolint:gosec // a file under the protected update folder
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// copyFile copies src to dst through a temporary file and checks the copy
// against the source's hash before it is renamed into place.
func copyFile(src, dst string) (string, error) {
	want, _, err := fileSHA256(src)
	if err != nil {
		return "", err
	}
	in, err := os.Open(src) //nolint:gosec // the running agent's own executable
	if err != nil {
		return "", err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700) //nolint:gosec // under the protected update folder
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	got, _, err := fileSHA256(tmp)
	if err != nil || got != want {
		_ = os.Remove(tmp)
		if err == nil {
			err = errors.New("updater: the copy does not match its source")
		}
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return want, nil
}

// installSucceeded reports whether an msiexec exit code is a success:
// 0, or 3010 (success, a restart is needed to finish; /norestart was given).
func installSucceeded(code int) bool { return code == 0 || code == exitSuccessRebootRequired }

// msiexec exit codes the updater acts on.
const (
	exitSuccessRebootRequired = 3010 // ERROR_SUCCESS_REBOOT_REQUIRED
	exitRebootInitiated       = 1641 // ERROR_SUCCESS_REBOOT_INITIATED
	exitInstallBusy           = 1618 // ERROR_INSTALL_ALREADY_RUNNING
	exitUnknownProduct        = 1605 // ERROR_UNKNOWN_PRODUCT: nothing to uninstall
)
