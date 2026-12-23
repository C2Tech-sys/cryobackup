package updater

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// The hand-off's state is one record, update\handoff.json, written atomically
// (a temporary file, flushed, then renamed over it), and one exclusive OS
// lock, LockFileEx on update\handoff.lock. Every actor (the old agent, the
// install task, the guard, the new agent) changes the record only through
// transition: take the lock, read the record again, check its id and its
// phase, write the next phase, let go. Nothing about the lock lives in a
// file's contents, so a crashed actor leaves nothing stale: the OS releases
// its lock, and its half-written temporary file is never read.
//
//	installing ──(install task: msiexec ok)──▶ installed
//	installing ──(install task: msiexec failed)──▶ install_failed
//	installing | installed | install_failed* | rolled_back* | guard_failed* ──(new agent's first accepted check-in)──▶ confirmed
//	installing | installed | install_failed | rolling_back ──(guard, past the deadline)──▶ rolling_back
//	rolling_back ──(guard: reinstalled)──▶ rolled_back
//	rolling_back ──(guard: 3rd attempt failed)──▶ guard_failed
//	installing | installed ──(old agent, deadline + 15 min, nothing happened)──▶ install_failed (reason internal)
//
//	(* only with the new version running.) msiexec 0, 3010 and 1641 are
//	success. The terminal phases install_failed, confirmed, rolled_back and
//	guard_failed are reported by the agent that runs (persisted first, keyed
//	on id + phase so a repeat reports nothing twice) and then cleared: the
//	record is removed. A rolled_back whose uninstall or reinstall asked for a
//	restart (3010, 1641) is kept, untouched, until the machine has restarted.

// Phase is where a hand-off stands.
type Phase string

// Hand-off phases.
const (
	PhaseInstalling    Phase = "installing"     // the old agent registered the tasks; msiexec runs
	PhaseInstalled     Phase = "installed"      // msiexec succeeded; the new version must confirm
	PhaseInstallFailed Phase = "install_failed" // msiexec failed (or the hand-off was given up)
	PhaseConfirmed     Phase = "confirmed"      // the new version checked in
	PhaseRollingBack   Phase = "rolling_back"   // the guard is putting the old version back
	PhaseRolledBack    Phase = "rolled_back"    // the guard put the old version back
	PhaseGuardFailed   Phase = "guard_failed"   // the guard gave up after maxGuardAttempts
)

// Handoff is update\handoff.json.
type Handoff struct {
	// ID is random per hand-off; the two tasks carry it (--handoff) and act
	// only on a record with the same id.
	ID             string    `json:"id"`
	Phase          Phase     `json:"phase"`
	From           string    `json:"from"`
	To             string    `json:"to"`
	MSI            string    `json:"msi"`
	MSISHA256      string    `json:"msi_sha256"`
	MSISize        int64     `json:"msi_size"` // the manifest's; with MSISHA256 it checks the rollback copy made from MSI
	RollbackMSI    string    `json:"rollback_msi"`
	RollbackSHA256 string    `json:"rollback_sha256"`
	HandoffAt      time.Time `json:"handoff_at"`
	Deadline       time.Time `json:"deadline"` // whole seconds, the guard trigger's StartBoundary
	Attempt        int       `json:"attempt"`
	// Reason: why it was rolled back or ended (not_confirmed, install_failed,
	// internal). InstallExitCode is msiexec's code from the install task.
	Reason            api.UpdateReason `json:"reason,omitempty"`
	InstallExitCode   *int             `json:"install_exit_code,omitempty"`
	GuardAttempts     int              `json:"guard_attempts,omitempty"`
	GuardStep         string           `json:"guard_step,omitempty"`
	GuardExitCode     int              `json:"guard_exit_code,omitempty"`
	UninstallExitCode *int             `json:"uninstall_exit_code,omitempty"`
	ReinstallExitCode *int             `json:"reinstall_exit_code,omitempty"`
	UpdatedAt         time.Time        `json:"updated_at"`
}

// ErrLockBusy: another actor holds the hand-off lock past the wait.
var ErrLockBusy = errors.New("updater: the hand-off lock is held by another process")

// lockPoll is how often a waiting actor tries the lock again.
const lockPoll = 50 * time.Millisecond

// withLock runs fn holding the exclusive hand-off lock, waiting for it until
// ctx ends (ErrLockBusy).
func (p Paths) withLock(ctx context.Context, fn func() error) error {
	if err := os.MkdirAll(p.dir(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p.Lock(), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // fixed name under the protected update folder
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		busy, err := tryLock(f)
		if err != nil {
			return err
		}
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			return ErrLockBusy
		case <-time.After(lockPoll):
		}
	}
	defer unlock(f)
	return fn()
}

// readHandoff reads the record. ok is false when there is none. Readers that
// act on what they read do it through transition, never on this alone.
func (p Paths) readHandoff() (Handoff, bool, error) {
	var h Handoff
	ok, err := readJSON(p.Handoff(), &h)
	return h, ok, err
}

// errNoMatch: the record is not the one the caller started with (another id,
// or gone) or not in a phase the caller may move it from.
var errNoMatch = errors.New("updater: the hand-off record changed")

// transition is the compare-and-swap of the hand-off: under the lock, read
// the record; when its id is id and its phase one of from, let fn change it
// and write it back. fn returning an error writes nothing. The record as it
// stands afterwards is returned either way (ok false when there is none).
func (p Paths) transition(ctx context.Context, id string, from []Phase, now time.Time, fn func(*Handoff) error) (Handoff, bool, error) {
	var out Handoff
	var have bool
	err := p.withLock(ctx, func() error {
		h, ok, err := p.readHandoff()
		if err != nil {
			return err
		}
		out, have = h, ok
		if !ok || h.ID != id || !slices.Contains(from, h.Phase) {
			return errNoMatch
		}
		if err := fn(&h); err != nil {
			return err
		}
		h.UpdatedAt = now.UTC()
		if err := writeJSON(p.Handoff(), h); err != nil {
			return err
		}
		out = h
		return nil
	})
	return out, have, err
}

// clearRecord removes the record under the lock when it is still id in one of
// the phases given. A record that cannot be read, or does not parse, is not
// provably id's and stays (the error is returned): only removeUnparsable
// removes a record that does not parse.
func (p Paths) clearRecord(ctx context.Context, id string, phases []Phase) error {
	return p.withLock(ctx, func() error {
		h, ok, err := p.readHandoff()
		if err != nil {
			return err
		}
		if !ok || h.ID != id || !slices.Contains(phases, h.Phase) {
			return errNoMatch
		}
		return removeFile(p.Handoff())
	})
}

// removeUnparsable removes the record only if, read again under the lock, it
// still does not parse (removed reports whether it did). An I/O error, or a
// record that parses now, keeps it.
func (p Paths) removeUnparsable(ctx context.Context) (removed bool, err error) {
	err = p.withLock(ctx, func() error {
		_, _, rerr := p.readHandoff()
		if !errors.Is(rerr, errParse) {
			return rerr
		}
		if err := removeFile(p.Handoff()); err != nil {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}

// sweepTemp removes temporary files a crashed writer left in update\ (under
// the lock, so no live write is cut).
func (p Paths) sweepTemp(ctx context.Context) {
	_ = p.withLock(ctx, func() error {
		entries, err := os.ReadDir(p.dir())
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".tmp-") {
				_ = os.Remove(filepath.Join(p.dir(), e.Name()))
			}
		}
		return nil
	})
}

// newHandoffID is 16 random hex characters.
func newHandoffID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// IsHandoffID accepts exactly what newHandoffID makes (a task argument).
func IsHandoffID(s string) bool {
	if len(s) != 16 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

var (
	// phasesInFlight: the hand-off has not ended; the old agent holds its runs.
	phasesInFlight = []Phase{PhaseInstalling, PhaseInstalled, PhaseRollingBack}
	// phasesTerminal are reported by the agent that runs and then cleared.
	phasesTerminal = []Phase{PhaseInstallFailed, PhaseConfirmed, PhaseRolledBack, PhaseGuardFailed}
	// phasesGuard: the guard rolls these back once the deadline passed.
	phasesGuard = []Phase{PhaseInstalling, PhaseInstalled, PhaseInstallFailed, PhaseRollingBack}
	// phasesConfirm: the new version, running, may confirm every phase but
	// rolling_back (the guard is at work) and confirmed itself. That it runs
	// proves the install did not fail (install_failed: Windows Installer's
	// exit code was wrong about it) and that no rollback removed it
	// (rolled_back, guard_failed).
	phasesConfirm = []Phase{PhaseInstalling, PhaseInstalled, PhaseInstallFailed, PhaseRolledBack, PhaseGuardFailed}
)
