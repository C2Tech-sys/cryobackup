package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/api"
)

// File names under update\ (doc.go has the layout and the formats).
const (
	fileState   = "state.json"
	fileHandoff = "handoff.json"
	fileLock    = "handoff.lock"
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
func (p Paths) Handoff() string           { return filepath.Join(p.dir(), fileHandoff) }
func (p Paths) Lock() string              { return filepath.Join(p.dir(), fileLock) }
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
	// Unverified: Status says failed for a release whose manifest did not
	// verify. That is no attempt: it counts none and holds none back.
	Unverified bool `json:"unverified,omitempty"`
	// CopyLost: Status says failed for the running version because its
	// rollback copy is gone (copyLostLocked). It holds until the copy is back.
	CopyLost bool `json:"copy_lost,omitempty"`
	// NextAttempt: a failed attempt is not repeated by a normal check before it.
	NextAttempt time.Time `json:"next_attempt,omitempty"`
	// Forced is the version an update_agent command asked for: its attempt
	// ignores the update window and the retry backoff.
	Forced string `json:"forced,omitempty"`
	// RolledBack is the local record of decision 5: versions that rolled back
	// on this device, with the reason. A normal check never installs one of
	// them again; only update_agent naming the version clears it.
	RolledBack map[string]api.UpdateReason `json:"rolled_back,omitempty"`
	// Handoff is the id of the last hand-off whose outcome was reported, so
	// a report repeated after a crash (persist first, then clear) is harmless.
	Handoff string `json:"handoff,omitempty"`
	// CopyPending is the confirmed hand-off whose rollback copy is not in
	// update\current yet (its record stays confirmed until it is).
	// CopyRetryAt is when the next attempt to get it back (a download from
	// the console) is due; CopyAlarmAt when Event 1038 may be written again.
	// Persisted, so a restart neither repeats the alarm nor hurries the
	// download.
	CopyPending string    `json:"copy_pending,omitempty"`
	CopyRetryAt time.Time `json:"copy_retry_at,omitempty"`
	CopyAlarmAt time.Time `json:"copy_alarm_at,omitempty"`
}

// readJSON reads one record. ok is false when the file does not exist; a
// file that does not parse is an error.
func readJSON(path string, v any) (ok bool, err error) {
	// A read that meets a rename in progress (another process replacing
	// the file) fails on Windows for a moment: a few short retries first.
	b, err := readFile(path)
	for i := 1; err != nil && !errors.Is(err, os.ErrNotExist) && i < 5; i++ {
		time.Sleep(time.Duration(i) * writeRetryDelay)
		b, err = readFile(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, fmt.Errorf("%w: %s", errParse, filepath.Base(path))
	}
	return true, nil
}

// errParse marks a record that was read and does not parse, as opposed to
// one that could not be read (an I/O error: try again later, keep it).
var errParse = errors.New("updater: a record is not valid JSON")

// readFile reads a record (a variable so tests can make a read fail).
var readFile = os.ReadFile

// writeFile writes a record atomically: a temporary file, flushed, renamed
// over the path. A variable so tests can make a write fail.
var writeFile = config.WriteFileAtomic

// writeJSON writes one record atomically (temporary file, then rename).
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	// A rename over a file a scanner or reader holds open fails on Windows
	// for a moment: a few short retries before the failure is returned.
	for i := 0; ; i++ {
		err = writeFile(path, append(b, '\n'), 0o600)
		if err == nil || i == 4 {
			return err
		}
		time.Sleep(time.Duration(i+1) * writeRetryDelay)
	}
}

// writeRetryDelay is the first pause between write attempts (a variable for
// tests).
var writeRetryDelay = 100 * time.Millisecond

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
	want, n, err := fileSHA256(src)
	if err != nil {
		return "", err
	}
	if err := copyChecked(src, dst, want, n); err != nil {
		return "", err
	}
	return want, nil
}

// openCopySource opens a copy's source (a variable so tests can make it fail
// as a file Windows Installer still holds open would).
var openCopySource = func(path string) (*os.File, error) { return os.Open(path) } //nolint:gosec // a file under the protected update folder or the agent's own executable

// errCopyMismatch: a copy is not the size or the SHA-256 it must be.
var errCopyMismatch = errors.New("updater: the copy does not match its expected size and hash")

// copyChecked copies src to dst: into a temporary file next to dst
// (dst + ".tmp", which no *.msi glob matches), flushed, checked against the
// size and the SHA-256 the caller expects (a download's: the manifest's),
// then renamed over dst (MoveFileEx with MOVEFILE_REPLACE_EXISTING on
// Windows). dst is never removed first: until the rename it is untouched,
// and after it it is the checked copy.
func copyChecked(src, dst, wantSHA256 string, wantSize int64) error {
	in, err := openCopySource(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700) //nolint:gosec // under the protected update folder
	if err != nil {
		return err
	}
	fail := func(err error) error {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return fail(err)
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	got, n, err := fileSHA256(tmp)
	if err == nil && (got != wantSHA256 || n != wantSize) {
		err = errCopyMismatch
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// installSucceeded reports whether an msiexec exit code is a success: 0,
// 3010 (success, a restart is needed to finish; expected with /norestart) or
// 1641 (success, the installer started a restart).
func installSucceeded(code int) bool {
	return code == 0 || code == exitSuccessRebootRequired || code == exitRebootInitiated
}

// msiexec exit codes the updater acts on.
const (
	exitSuccessRebootRequired = 3010 // ERROR_SUCCESS_REBOOT_REQUIRED
	exitRebootInitiated       = 1641 // ERROR_SUCCESS_REBOOT_INITIATED
	exitInstallBusy           = 1618 // ERROR_INSTALL_ALREADY_RUNNING
	exitUnknownProduct        = 1605 // ERROR_UNKNOWN_PRODUCT: nothing to uninstall
)
