package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/uplink"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/policy"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// Timing of the self-update (ADR 0041 decisions 4 and 5).
const (
	// DefaultCheckEvery is the period of the release check, with
	// +-checkJitter of it at random so a fleet does not ask at once.
	DefaultCheckEvery = 60 * time.Minute
	checkJitter       = 0.1
	// defaultAdvanceEvery re-evaluates a known target (download, waiting
	// rules) between checks.
	defaultAdvanceEvery = time.Minute
	// defaultInstallPoll is how often the old agent looks for the install
	// task's result while it still runs.
	defaultInstallPoll = 15 * time.Second
	// ConfirmWindow is how long the new version has to confirm itself before
	// the guard rolls it back.
	ConfirmWindow = 30 * time.Minute
	// BeforeBackup: no install starts this close to a scheduled backup.
	BeforeBackup = 30 * time.Minute
	// installGrace: an old agent still alive this long after the deadline,
	// with no result and no rollback, gives the hand-off up as failed
	// (internal) instead of holding its runs for ever.
	installGrace = 15 * time.Minute
	// Retry backoff of a failed attempt: defaultBackoff doubling per
	// attempt, at most maxBackoff. Never a tight loop.
	defaultBackoff = time.Hour
	maxBackoff     = 24 * time.Hour
)

// ErrOff answers update_agent on an agent whose self-update is off.
var ErrOff = errors.New("updater: self-update is off on this agent")

// Console is the agent API the updater uses (internal/agent/uplink.Client).
type Console interface {
	GetRelease(ctx context.Context, current string) (api.ReleaseResponse, bool, error)
	DownloadReleaseArtifact(ctx context.Context, version, name string, offset, size int64,
		open func(start int64) (io.Writer, error)) (int64, error)
}

// Host is what the updater needs from the agent around it.
type Host interface {
	// Idle reports that no backup, restore or forget is running.
	Idle() bool
	// BackupDueWithin reports that a scheduled backup is due within d of now.
	BackupDueWithin(now time.Time, d time.Duration) bool
	// InUpdateWindow reports that the policy's update window contains now
	// (device-local time).
	InUpdateWindow(now time.Time) bool
	// Hold stops new runs from starting, atomically with the idle check: it
	// reports false (and holds nothing) when a run is active.
	Hold() bool
	// Release lets runs start again.
	Release()
}

// Options configures New.
type Options struct {
	Paths Paths
	// StateDir is passed to the two tasks as --state-dir.
	StateDir string
	Trust    Trust
	Mode     Mode
	// Passive: a one-shot process next to the service ("check-in"). It reads
	// the status for its heartbeat and changes nothing.
	Passive bool

	Console    Console
	Host       Host
	Auth       Authenticode
	MSIVersion func(path string) (string, error)
	Tasks      Tasks
	OSBuild    func() int
	Executable func() (string, error)
	// Protected reports that the state directory is verified as SYSTEM +
	// Administrators only. The tasks run a file from it as SYSTEM, so a
	// hand-off from an unverified one (a lab run) is refused. nil = verified.
	Protected func() bool

	Clock func() time.Time
	Log   *slog.Logger
	Event func(level string, id uint32, msg string)

	// Test settings; zero means the production value.
	CheckEvery   time.Duration
	AdvanceEvery time.Duration
	InstallPoll  time.Duration
	Backoff      time.Duration
	Rand         func() float64
	// LockWait bounds the agent's wait for the hand-off lock; zero means
	// agentLockWait.
	LockWait time.Duration
	// BootTime is when the machine started (a rollback whose msiexec asked
	// for a restart is acted on only after it); nil means the platform's.
	BootTime func() time.Time
	// writeHook wraps the download's file writer (tests: a full disk).
	writeHook func(io.Writer) io.Writer
}

// target is the release a check found and verified (the first check).
type target struct {
	m      release.Manifest
	art    release.Artifact
	staged bool // staging\<name> exists with the manifest's size and hash
	signed bool // and passed the Authenticode + publisher check
	forced bool // update_agent: the update window does not apply
}

// Updater is the agent's self-update state machine (ADR 0041). One goroutine
// runs it (Run); the agent calls Status, CheckedIn, RequestCheck and
// NotifyTarget from its own loops. Those, Startup and Run accept a nil
// *Updater (an agent assembled without one: self-update off).
type Updater struct {
	o Options

	flushMu   sync.Mutex // held through a flush of the install; never taken under mu
	flushKey  string     // the hand-off and phase flushed last
	flushLeft int        // tries left for it

	mu         sync.Mutex
	st         State
	target     *target
	installing *Handoff // the old agent's hand-off in progress (its id)
	confirming *Handoff // the new agent's hand-off, waiting for its first accepted check-in
	lastWait   api.UpdateReason
	routeGone  bool      // the console has no release route (logged once)
	offered    string    // the verified version of the console's last answer, "" for none
	offeredAt  time.Time // when it answered
	reaskedAt  time.Time // when it was last asked again before an install, in vain
	// A response that failed release.Verify has its own backoff: what the
	// console says unsigned never drives the attempt bookkeeping.
	verifyFails int
	verifyNext  time.Time
	successLog  bool // the install task reported success (logged once)
	// retryStartup: Startup could not read the hand-off record (an I/O
	// error); Run looks again.
	retryStartup bool
	rebootLogged string // the hand-off whose wait for a restart was logged
	// aheadKey is the record and its time that recordAge does not believe, and aheadSince when it first
	// saw it so (with its monotonic reading).
	aheadKey   string
	aheadSince time.Time
	// copyWait: a confirmed hand-off waits for its rollback copy
	// (State.CopyPending); repairCopy gets it back.
	copyWait bool
	// copyGoneAt: when a check first found no rollback copy of the running
	// version (zero: the last look found one, could not tell, or was not
	// taken). copyLook: the second look, copyGrace later, is still to be
	// planned.
	copyGoneAt time.Time
	copyLook   bool
	badStatus  bool // a status that does not validate (logged once)

	kick        chan struct{}
	kickForced  bool
	checkedIn   chan struct{}
	checkedOnce sync.Once
}

// New loads update\state.json and returns the updater. A state file that
// cannot be read is logged and replaced: losing it loses a status, never a
// working agent.
func New(o Options) *Updater {
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Event == nil {
		o.Event = func(string, uint32, string) {}
	}
	if o.CheckEvery <= 0 {
		o.CheckEvery = DefaultCheckEvery
	}
	if o.AdvanceEvery <= 0 {
		o.AdvanceEvery = defaultAdvanceEvery
	}
	if o.InstallPoll <= 0 {
		o.InstallPoll = defaultInstallPoll
	}
	if o.Backoff <= 0 {
		o.Backoff = defaultBackoff
	}
	if o.Rand == nil {
		o.Rand = rand.Float64
	}
	if o.LockWait <= 0 {
		o.LockWait = agentLockWait
	}
	if o.BootTime == nil {
		o.BootTime = BootTime
	}
	if o.OSBuild == nil {
		o.OSBuild = OSBuild
	}
	if o.Executable == nil {
		o.Executable = os.Executable
	}
	if o.MSIVersion == nil {
		o.MSIVersion = MSIProductVersion
	}
	u := &Updater{o: o, kick: make(chan struct{}, 1), checkedIn: make(chan struct{})}
	if _, err := readJSON(o.Paths.State(), &u.st); err != nil {
		o.Log.Warn("self-update state is unreadable; starting from none", "err", err.Error())
		u.st = State{}
	}
	return u
}

// On reports whether self-update is on in this build.
func (u *Updater) On() bool { return u != nil && u.o.Mode.On }

func (u *Updater) now() time.Time { return u.o.Clock().UTC() }

// Status is the heartbeat's Update field: nil when there is nothing to
// report. A status that does not validate is never sent (it would make the
// whole heartbeat invalid); it is logged once.
func (u *Updater) Status() *api.UpdateStatus {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.st.Status == nil {
		return nil
	}
	s := *u.st.Status
	if s.InstallExitCode != nil {
		c := *s.InstallExitCode
		s.InstallExitCode = &c
	}
	if err := s.Validate(); err != nil {
		if !u.badStatus {
			u.badStatus = true
			u.o.Log.Error("self-update status does not validate; not reported", "err", err.Error())
		}
		return nil
	}
	return &s
}

// ---- persisted status --------------------------------------------------

// saveLocked writes update\state.json and returns the failure: a caller
// that deletes or reports something on the strength of the new state checks
// it first (persist first, then act).
func (u *Updater) saveLocked() error {
	if u.o.Passive {
		return nil
	}
	if err := u.o.Paths.ensure(); err != nil {
		u.o.Log.Error("self-update: the update folder cannot be created", "err", err.Error())
		return err
	}
	if err := writeJSON(u.o.Paths.State(), u.st); err != nil {
		u.o.Log.Error("self-update: state.json could not be written", "err", err.Error())
		return err
	}
	return nil
}

// setLocked moves the status to state (with reason, attempt and exit code).
// Since changes only when the state, reason, target or attempt does.
func (u *Updater) setLocked(version string, state api.UpdateState, reason api.UpdateReason, attempt int, exit *int) error {
	if attempt < 1 {
		attempt = 1
	}
	cur := u.st.Status
	if cur != nil && !u.st.Unverified && cur.TargetVersion == version && cur.State == state && cur.Reason == reason &&
		cur.Attempt == attempt && sameExit(cur.InstallExitCode, exit) {
		return u.saveLocked()
	}
	u.st.Status = &api.UpdateStatus{
		TargetVersion: version, State: state, Reason: reason, Since: u.now(), Attempt: attempt, InstallExitCode: exit,
	}
	u.st.Reported, u.st.Unverified, u.st.CopyLost = false, false, false
	u.badStatus = false
	if state != api.UpdateWaiting {
		u.lastWait = ""
	}
	return u.saveLocked()
}

func sameExit(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// attemptLocked is the attempt number for version, and whether a normal
// check must leave it alone (a failed attempt inside its backoff).
func (u *Updater) attemptLocked(version string, forced bool) (attempt int, skip bool) {
	cur := u.st.Status
	if cur == nil || cur.TargetVersion != version || u.st.Unverified {
		return 1, false
	}
	switch cur.State {
	case api.UpdateFailed:
		if !forced && u.now().Before(u.st.NextAttempt) {
			return cur.Attempt, true
		}
		return cur.Attempt + 1, false
	case api.UpdateRolledBack:
		return cur.Attempt + 1, false
	case api.UpdateUpdated:
		return 1, false
	}
	return cur.Attempt, false
}

// failLocked ends the attempt as failed: the old version keeps running, the
// target is dropped, and a normal check does not try again before the
// backoff for this attempt has passed.
func (u *Updater) failLocked(version string, reason api.UpdateReason, attempt int, exit *int) error {
	u.target = nil
	u.st.Forced = ""
	d := u.o.Backoff
	for i := 1; i < attempt && d < maxBackoff; i++ {
		d *= 2
	}
	if d > maxBackoff {
		d = maxBackoff
	}
	u.st.NextAttempt = u.now().Add(d)
	u.o.Log.Warn("self-update failed", "target", version, "reason", string(reason), "attempt", attempt, "retry_after_s", int(d/time.Second))
	u.o.Event("warning", EventFailed, msgFailed(version, reason, attempt, exit))
	if !release.IsRelease(version) {
		// The status needs a release version; without one the failure is
		// in the log and the Event Log only, and the status stays as it was.
		return u.saveLocked()
	}
	return u.setLocked(version, api.UpdateFailed, reason, attempt, exit)
}

// ---- requests from the agent -------------------------------------------

// RequestCheck is the update_agent command (ADR 0041 decision 4): check now,
// and let the attempt ignore the update window and the retry backoff. A
// version that rolled back here is cleared from the local record when the
// command names it exactly (the operator's Retry, decision 5). The outcome
// travels in the heartbeat.
func (u *Updater) RequestCheck(version string) error {
	if !u.On() {
		return ErrOff
	}
	u.mu.Lock()
	if _, ok := u.st.RolledBack[version]; ok {
		delete(u.st.RolledBack, version)
		u.o.Log.Info("self-update: the operator retries a version that rolled back", "version", version)
		u.saveLocked()
	}
	u.kickForced = true
	u.mu.Unlock()
	select {
	case u.kick <- struct{}{}:
	default:
	}
	return nil
}

// NotifyTarget is the policy's release_target: a release newer than the
// running one, not rolled back here, makes the updater check now.
func (u *Updater) NotifyTarget(version string) {
	if !u.On() || version == "" {
		return
	}
	v, err := release.ParseVersion(version)
	if err != nil {
		return
	}
	run, err := release.ParseVersion(u.o.Trust.Version)
	if err != nil || release.Compare(v, run) <= 0 {
		return
	}
	u.mu.Lock()
	_, refused := u.st.RolledBack[version]
	u.mu.Unlock()
	if refused {
		return
	}
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

// CheckedIn is called after every heartbeat the console accepted, with the
// Update field it carried. The first one starts the checks; a status that
// went out exactly is marked reported; a new version waiting for its
// confirmation confirms itself now (ADR 0041 decision 5).
func (u *Updater) CheckedIn(sent *api.UpdateStatus) {
	if u == nil {
		return
	}
	u.checkedOnce.Do(func() { close(u.checkedIn) })
	if u.o.Passive {
		return
	}
	u.mu.Lock()
	if sent != nil && u.st.Status != nil && !u.st.Reported && sameStatus(*sent, *u.st.Status) {
		u.st.Reported = true
		u.saveLocked()
	}
	mine := u.confirming
	u.mu.Unlock()
	if mine != nil {
		u.confirm(context.Background(), mine)
	}
}

func sameStatus(a, b api.UpdateStatus) bool {
	return a.TargetVersion == b.TargetVersion && a.State == b.State && a.Reason == b.Reason &&
		a.Since.Equal(b.Since) && a.Attempt == b.Attempt && sameExit(a.InstallExitCode, b.InstallExitCode)
}

// ---- the loop ----------------------------------------------------------

// Run checks for releases and moves a found one along until ctx ends. The
// first check waits for the first check-in the console accepted. A process
// in the middle of a hand-off polls the install task's result instead.
func (u *Updater) Run(ctx context.Context) {
	if u == nil || u.o.Passive {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-u.checkedIn:
	}
	nextCheck := u.o.Clock() // the first check right after the first check-in
	for {
		now := u.o.Clock()
		forced := false
		kicked := false
		select {
		case <-u.kick:
			kicked = true
		default:
		}
		if kicked {
			u.mu.Lock()
			forced, u.kickForced = u.kickForced, false
			u.mu.Unlock()
		}
		if kicked || !now.Before(nextCheck) {
			u.Check(ctx, forced)
			nextCheck = u.o.Clock().Add(u.untilNextCheck())
		}
		if ctx.Err() != nil {
			return
		}
		u.mu.Lock()
		retry := u.retryStartup
		u.mu.Unlock()
		if retry {
			u.Startup(ctx)
		}
		u.mu.Lock()
		installing, hasTarget := u.installing != nil, u.target != nil
		copying := u.copyWait && u.confirming != nil
		retry = u.retryStartup
		u.mu.Unlock()
		wait := nextCheck.Sub(u.o.Clock())
		if wait < 0 {
			wait = 0
		}
		switch {
		case installing:
			u.PollInstall(ctx)
			wait = min(wait, u.o.InstallPoll)
		case copying:
			u.repairCopy(ctx)
			wait = min(wait, u.o.AdvanceEvery)
		case hasTarget:
			u.Advance(ctx)
			wait = min(wait, u.o.AdvanceEvery)
		}
		if retry {
			wait = min(wait, u.o.AdvanceEvery)
		}
		if !u.o.Mode.On && !installing && !retry {
			// Off: nothing to check. A confirmation needs no loop
			// (CheckedIn does it).
			return
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-u.kick:
			t.Stop()
			// Put the kick back for the top of the loop.
			select {
			case u.kick <- struct{}{}:
			default:
			}
		}
	}
}

func (u *Updater) jittered() time.Duration {
	f := 1 + (u.o.Rand()*2-1)*checkJitter
	return time.Duration(float64(u.o.CheckEvery) * f)
}

// Check is one release check (GET /release?current=): verify the manifest
// with the built-in keys, then product, version and Windows build (the first
// of the two checks). 204 means nothing newer. A transport failure changes
// no status: the next check asks again.
func (u *Updater) Check(ctx context.Context, forced bool) {
	if err := u.check(ctx, forced); err != nil && ctx.Err() == nil {
		u.o.Log.Warn("self-update: release check failed; asking again at the next check", "err", err.Error())
	}
}

// check is Check without the log line of a console that did not answer.
func (u *Updater) check(ctx context.Context, forced bool) error {
	if !u.o.Mode.On || u.o.Passive {
		return nil
	}
	// A confirmed hand-off still missing its rollback copy is finished
	// first; until it is, nothing new is looked for (it could not be handed
	// off: there would be nothing to roll back to).
	u.repairCopy(ctx)
	u.mu.Lock()
	busy := u.installing != nil || u.confirming != nil || u.retryStartup
	u.mu.Unlock()
	if busy {
		return nil // a hand-off is under way, or its record unread: nothing new is looked for
	}
	resp, ok, err := u.o.Console.GetRelease(ctx, u.o.Trust.Version)
	if err != nil {
		var ue *uplink.Error
		if errors.As(err, &ue) && ue.Status == http.StatusNotFound {
			u.mu.Lock()
			if !u.routeGone {
				u.routeGone = true
				u.o.Log.Info("self-update: the console does not offer releases (no release route)")
			}
			u.mu.Unlock()
			return nil
		}
		return err
	}
	var cerr error
	if !ok {
		// Before the lock: it hashes the MSI and checks its signature.
		_, _, cerr = u.rollbackCopy()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.routeGone = false
	u.offered, u.offeredAt = "", u.now()
	if !ok {
		switch {
		case cerr == nil:
			u.copyGoneAt = time.Time{}
			u.nothingNewerLocked()
		case errors.Is(cerr, errCopyUnchecked) || !u.copyGoneLocked():
			if errors.Is(cerr, errCopyUnchecked) {
				u.copyGoneAt = time.Time{}
			}
			// Not known, or not for long enough: a standing report stays, and
			// none is made.
			if u.copyReportStandsLocked() {
				u.target = nil
			} else {
				u.nothingNewerLocked()
			}
		default:
			u.copyLostLocked()
		}
		return nil
	}
	u.copyGoneAt = time.Time{} // looked at by the hand-off
	m, verr := release.Verify(u.o.Trust.Keys, resp.Manifest, resp.Signature)
	if verr != nil {
		u.unverifiedLocked(resp.Version, api.ReleaseFailureReason(verr), forced)
		return nil
	}
	u.verifyFails, u.verifyNext = 0, time.Time{}
	u.offered = m.Version
	if forced {
		u.st.Forced = m.Version
	}
	isForced := forced || u.st.Forced == m.Version
	attempt, skip := u.attemptLocked(m.Version, isForced)
	if skip {
		return nil
	}
	if reason := u.firstCheckLocked(m); reason != "" {
		u.failLocked(m.Version, reason, attempt, nil)
		return nil
	}
	if why, refused := u.st.RolledBack[m.Version]; refused {
		// ADR 0041 decision 5: not installed again until the operator retries.
		u.target = nil
		if cur := u.st.Status; cur == nil || cur.TargetVersion != m.Version || cur.State != api.UpdateRolledBack {
			u.setLocked(m.Version, api.UpdateRolledBack, why, max(attempt-1, 1), nil)
		}
		return nil
	}
	art, _ := m.MSI()
	if t := u.target; t != nil && t.m.Version == m.Version && t.art == art {
		t.m, t.forced = m, isForced // the same target: Advance may be at work on it
	} else {
		u.target = &target{m: m, art: art, forced: isForced}
	}
	cur := u.st.Status
	if cur == nil || cur.TargetVersion != m.Version || cur.State == api.UpdateFailed ||
		cur.State == api.UpdateRolledBack || cur.State == api.UpdateUpdated {
		if cur == nil || cur.TargetVersion != m.Version {
			u.o.Log.Info("self-update: release found", "running", u.o.Trust.Version, "target", m.Version)
			u.o.Event("info", EventFound, msgFound(u.o.Trust.Version, m.Version))
		}
		u.setLocked(m.Version, api.UpdatePending, "", attempt, nil)
	}
	return nil
}

// unverifiedVersion names a release in the log, the Event Log and the status
// when a response did not verify and its version is not even a release.
const unverifiedVersion = "unknown"

// unverifiedLocked handles a response that failed release.Verify. Nothing in
// it is trusted: its version is used only when it is a release X.Y.Z (else
// "unknown"), it never clears a verified target, the forced flag or the retry
// time of a verified attempt, and it is logged at most once per its own
// backoff (one hour doubling to a day; update_agent logs it again at once).
// The status says failed at once, also inside the log's backoff, when no other
// attempt is left to report: there is no status, or it is a final result the
// console has (updated, rolled_back), or it is another refusal like this one or
// the report of a missing rollback copy.
// An unfinished or failed attempt of a verified release stays.
func (u *Updater) unverifiedLocked(raw string, reason api.UpdateReason, forced bool) {
	v := raw
	if !release.IsRelease(v) {
		v = unverifiedVersion
	}
	if cur := u.st.Status; u.target == nil && v != unverifiedVersion && (cur == nil || u.st.Unverified || u.st.CopyLost || cur.TargetVersion != v && u.st.Reported &&
		(cur.State == api.UpdateUpdated || cur.State == api.UpdateRolledBack)) {
		if cur == nil || cur.TargetVersion != v || cur.Reason != reason || !u.st.Unverified {
			u.setLocked(v, api.UpdateFailed, reason, 1, nil)
			u.st.Unverified = true
			u.saveLocked()
		}
	}
	now := u.now()
	if !forced && now.Before(u.verifyNext) {
		return
	}
	u.verifyFails++
	d := u.o.Backoff
	for i := 1; i < u.verifyFails && d < maxBackoff; i++ {
		d *= 2
	}
	d = min(d, maxBackoff)
	u.verifyNext = now.Add(d)
	// Marked unverified wherever it is shown: the version is the console's
	// claim, not a signed one.
	shown := v + " (unverified)"
	u.o.Log.Warn("self-update: the release the console offers does not verify; not used", "target", shown,
		"reason", string(reason), "retry_after_s", int(d/time.Second))
	u.o.Event("warning", EventFailed, msgFailed(shown, reason, u.verifyFails, nil))
}

// firstCheckLocked applies the manifest rules beyond the signature: the
// product, a version newer than the running one (never a downgrade or the
// same version), the Windows build, one MSI artifact.
func (u *Updater) firstCheckLocked(m release.Manifest) api.UpdateReason {
	if m.Product != release.Product {
		return api.UpdateReasonManifestInvalid
	}
	if _, ok := m.MSI(); !ok {
		return api.UpdateReasonManifestInvalid
	}
	tv, err := release.ParseVersion(m.Version)
	if err != nil {
		return api.UpdateReasonManifestInvalid
	}
	rv, err := release.ParseVersion(u.o.Trust.Version)
	if err != nil || release.Compare(tv, rv) <= 0 {
		return api.UpdateReasonDowngradeRefused
	}
	if b := u.o.OSBuild(); b <= 0 || b < m.MinWindowsBuild {
		return api.UpdateReasonUnsupportedOS
	}
	return ""
}

// nothingNewerLocked handles a 204. A finished state (updated, rolled back,
// failed) is dropped once a heartbeat carried it; a state of an attempt that
// had not finished is dropped at once (the release was withdrawn). A
// hand-off under way is never touched.
func (u *Updater) nothingNewerLocked() {
	u.target = nil
	cur := u.st.Status
	if cur == nil || cur.State == api.UpdateInstalling {
		return
	}
	if u.st.CopyLost {
		// The copy is there again, or the report is about a version that no
		// longer runs: dropped at once, and a later loss has its own event.
		u.o.Log.Info("self-update: the report of a missing rollback copy ends", "reported", cur.TargetVersion, "running", u.o.Trust.Version)
		u.st.CopyAlarmAt = time.Time{}
	} else if finished(cur.State) && !u.st.Reported {
		return
	}
	u.st.Status, u.st.Reported, u.st.CopyLost, u.st.Forced, u.st.NextAttempt = nil, false, false, "", time.Time{}
	u.saveLocked()
}

// finished: the state is a result, which a heartbeat has to carry once.
func finished(s api.UpdateState) bool {
	return s == api.UpdateUpdated || s == api.UpdateRolledBack || s == api.UpdateFailed
}

// copyGrace is how long the rollback copy has to be missing before it is
// reported, and when it is looked for again. An install by the RMM starts the
// service before the installer places the copy, and a virus scanner can hold
// the file for a moment: neither is a lost copy.
const copyGrace = 10 * time.Minute

// copyReportStandsLocked: the status is the report about the running version.
func (u *Updater) copyReportStandsLocked() bool {
	return u.st.CopyLost && u.st.Status != nil && u.st.Status.TargetVersion == u.o.Trust.Version
}

// copyGoneLocked notes a look that found no copy and says whether it counts as
// lost: it has been missing for copyGrace, or that is already reported.
func (u *Updater) copyGoneLocked() bool {
	now := u.now()
	if u.copyGoneAt.IsZero() || now.Before(u.copyGoneAt) {
		u.copyGoneAt, u.copyLook = now, true
		u.o.Log.Info("self-update: no rollback copy of the running version in update\\current; looking again before it is reported", "again_after_s", int(copyGrace/time.Second))
	}
	return u.copyReportStandsLocked() || now.Sub(u.copyGoneAt) >= copyGrace
}

// untilNextCheck is the time to the next check: about CheckEvery, or copyGrace,
// once, after a check that first found no rollback copy. Once only: with the
// console unreachable then, the look after that is the next normal check.
func (u *Updater) untilNextCheck() time.Duration {
	u.mu.Lock()
	look := u.copyLook && !u.copyGoneAt.IsZero() && !u.copyReportStandsLocked()
	u.copyLook = false
	u.mu.Unlock()
	if look {
		return copyGrace
	}
	return u.jittered()
}

// copyLostLocked handles a 204 on a device without a rollback copy of the
// version it runs (deleted since the last update, or never placed): it could
// not take the next update, and nobody would know until there is one. The
// status says failed with the running version as its target, as for a copy that
// is missing right after an update, until a check finds the copy; Event 1038
// comes at most hourly. Here nothing can fetch it again (the record with its
// size and hash is gone): the RMM installer places it. A result the console has
// not seen yet, and a hand-off under way, go first.
func (u *Updater) copyLostLocked() {
	u.target = nil
	if cur := u.st.Status; cur != nil && !u.st.CopyLost &&
		(cur.State == api.UpdateInstalling || finished(cur.State) && !u.st.Reported) {
		return
	}
	running := u.o.Trust.Version
	u.st.Forced, u.st.NextAttempt = "", time.Time{}
	_ = u.setLocked(running, api.UpdateFailed, api.UpdateReasonInternal, 1, nil)
	if !u.st.CopyLost {
		u.st.CopyLost = true
		_ = u.saveLocked()
	}
	if u.copyAlarmLocked(msgCopyLost(running)) {
		u.o.Log.Warn("self-update: no verified rollback copy of the running version in update\\current; this device cannot update until the RMM installer places it", "running", running)
	}
}

// Advance moves the known target one step: download (idle only), verify,
// then the waiting rules, then the hand-off.
func (u *Updater) Advance(ctx context.Context) {
	if u.o.Passive {
		return
	}
	u.mu.Lock()
	t := u.target
	if u.installing != nil || u.confirming != nil || u.retryStartup {
		t = nil
	}
	u.mu.Unlock()
	if t == nil {
		return
	}
	attempt := u.attempt()
	if !t.staged {
		if !u.o.Host.Idle() {
			u.wait(t, api.UpdateReasonBusy, attempt)
			return
		}
		u.set(t, api.UpdateDownloading, attempt)
		reason, err := u.download(ctx, t)
		if ctx.Err() != nil {
			return // stopping: the .part file resumes at the next start
		}
		if reason != "" {
			if err != nil {
				u.o.Log.Warn("self-update: download failed", "target", t.m.Version, "err", err.Error())
			}
			u.fail(t, reason, attempt, nil)
			return
		}
		u.mu.Lock()
		t.staged = true
		u.mu.Unlock()
	}
	if !t.signed {
		u.set(t, api.UpdateVerifying, attempt)
		staged := u.o.Paths.Staged(t.art.Name)
		switch err := u.o.Auth.Verify(staged, u.o.Trust.Publisher); {
		case err == nil:
			u.mu.Lock()
			t.signed = true
			u.mu.Unlock()
			u.o.Log.Info("self-update: release downloaded and verified", "target", t.m.Version)
			u.o.Event("info", EventDownloaded, msgDownloaded(t.m.Version))
		case errors.Is(err, ErrPublisherMismatch):
			_ = removeFile(staged)
			u.fail(t, api.UpdateReasonPublisherMismatch, attempt, nil)
			return
		case errors.Is(err, ErrAuthenticodeIncomplete):
			// Fail closed, keep the file: the next attempt checks it again.
			u.o.Log.Warn("self-update: the Authenticode check could not complete (revocation unreachable?); trying again later", "target", t.m.Version)
			u.fail(t, api.UpdateReasonAuthenticodeInvalid, attempt, nil)
			return
		default:
			_ = removeFile(staged)
			u.fail(t, api.UpdateReasonAuthenticodeInvalid, attempt, nil)
			return
		}
	}
	now := u.o.Clock()
	switch {
	case !u.o.Host.Idle():
		u.wait(t, api.UpdateReasonBusy, attempt)
		return
	case u.o.Host.BackupDueWithin(now, BeforeBackup):
		u.wait(t, api.UpdateReasonBeforeBackup, attempt)
		return
	case !t.forced && !u.o.Host.InUpdateWindow(now):
		u.wait(t, api.UpdateReasonWindow, attempt)
		return
	}
	if !u.stillOffered(ctx, t, attempt) {
		return
	}
	// The decision to install: no new run starts from here until the
	// hand-off is done or has failed.
	if !u.o.Host.Hold() {
		u.wait(t, api.UpdateReasonBusy, attempt)
		return
	}
	if !u.handoff(ctx, t, attempt) {
		u.o.Host.Release()
	}
}

// stillOffered: the console offers t now. A device can wait with a release
// until its next check an hour later, and the operator can withdraw it
// meanwhile, so an answer older than offerFresh is asked for again right
// before the install. No answer is no: a version that cannot reach the
// console would not be confirmed either. It is asked for again after
// offerRetry.
func (u *Updater) stillOffered(ctx context.Context, t *target, attempt int) bool {
	within := func(since time.Time, d time.Duration) bool { // false also when the clock was set back
		age := u.now().Sub(since)
		return age >= 0 && age < d
	}
	u.mu.Lock()
	fresh, asked := within(u.offeredAt, offerFresh), within(u.reaskedAt, offerRetry)
	u.mu.Unlock()
	var err error
	ask := !fresh && !asked
	if ask {
		if err = u.check(ctx, false); ctx.Err() != nil {
			return false // stopping
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.target != t {
		return false // withdrawn, or another release: the next step takes it
	}
	if u.offered == t.m.Version && within(u.offeredAt, offerFresh) {
		return true
	}
	// Not "waiting" with the reason of a wait that is over.
	u.setLocked(t.m.Version, api.UpdatePending, "", attempt, nil)
	if ask {
		u.reaskedAt = u.now()
		why := "it answered without it"
		if err != nil {
			why = err.Error()
		}
		u.o.Log.Warn("self-update: ready to install, but the console did not confirm that it still offers the release; not installing", "target", t.m.Version,
			"retry_after_s", int(offerRetry/time.Second), "err", why)
	}
	return false
}

const (
	offerFresh = time.Minute     // how old the console's answer may be at the install
	offerRetry = 5 * time.Minute // between two questions the console did not answer with the release
)

func (u *Updater) attempt() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.st.Status != nil {
		return u.st.Status.Attempt
	}
	return 1
}

func (u *Updater) set(t *target, state api.UpdateState, attempt int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.target == t {
		u.setLocked(t.m.Version, state, "", attempt, nil)
	}
}

func (u *Updater) wait(t *target, why api.UpdateReason, attempt int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.target != t {
		return
	}
	u.setLocked(t.m.Version, api.UpdateWaiting, why, attempt, nil)
	if u.lastWait != why {
		u.lastWait = why
		u.o.Log.Info("self-update: waiting to install", "target", t.m.Version, "reason", string(why))
		u.o.Event("info", EventWaiting, msgWaiting(t.m.Version, why))
	}
}

func (u *Updater) fail(t *target, why api.UpdateReason, attempt int, exit *int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.target != t {
		return
	}
	u.failLocked(t.m.Version, why, attempt, exit)
}

// ---- download ----------------------------------------------------------

// download fetches the MSI into staging\<name>.part, resuming a partial file
// with Range, never past the manifest's size, then checks size and SHA-256
// and renames it to staging\<name>. It returns the failure reason, "" when the
// file is staged (or ctx ended).
func (u *Updater) download(ctx context.Context, t *target) (api.UpdateReason, error) {
	p := u.o.Paths
	if err := p.ensure(); err != nil {
		return failReason(err), err
	}
	final, part := p.Staged(t.art.Name), p.Part(t.art.Name)
	if sum, n, err := fileSHA256(final); err == nil {
		if n == t.art.Size && sum == t.art.SHA256 {
			return "", nil
		}
		_ = removeFile(final)
	}
	// Files of an earlier target go: staging holds one release at a time.
	if entries, err := os.ReadDir(p.StagingDir()); err == nil {
		for _, e := range entries {
			if n := e.Name(); n != t.art.Name+partSuffix {
				_ = os.RemoveAll(filepath.Join(p.StagingDir(), n))
			}
		}
	}
	var off int64
	if st, err := os.Stat(part); err == nil {
		off = st.Size()
	}
	if off > t.art.Size {
		_ = removeFile(part)
		off = 0
	}
	if off < t.art.Size {
		f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // under the protected update folder
		if err != nil {
			return failReason(err), err
		}
		_, derr := u.o.Console.DownloadReleaseArtifact(ctx, t.m.Version, t.art.Name, off, t.art.Size,
			func(start int64) (io.Writer, error) {
				if err := f.Truncate(start); err != nil {
					return nil, err
				}
				if _, err := f.Seek(start, io.SeekStart); err != nil {
					return nil, err
				}
				if u.o.writeHook != nil {
					return u.o.writeHook(f), nil
				}
				return f, nil
			})
		serr := f.Sync()
		cerr := f.Close()
		if derr == nil {
			derr = errors.Join(serr, cerr)
		}
		if derr != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			switch {
			case isDiskFull(derr):
				_ = removeFile(part) // give the space back
				return api.UpdateReasonDiskFull, derr
			case errors.Is(derr, uplink.ErrArtifactTooLarge), errors.Is(derr, uplink.ErrBadContentRange):
				_ = removeFile(part)
				return api.UpdateReasonSizeMismatch, derr
			}
			var ue *uplink.Error
			if errors.As(derr, &ue) && ue.Status == http.StatusRequestedRangeNotSatisfiable {
				_ = removeFile(part)
			}
			return api.UpdateReasonDownloadFailed, derr // the .part stays: the next attempt resumes it
		}
	}
	sum, n, err := fileSHA256(part)
	if err != nil {
		return api.UpdateReasonDownloadFailed, err
	}
	if n != t.art.Size {
		_ = removeFile(part)
		return api.UpdateReasonSizeMismatch, nil
	}
	if sum != t.art.SHA256 {
		_ = removeFile(part)
		return api.UpdateReasonHashMismatch, nil
	}
	if err := os.Rename(part, final); err != nil {
		return failReason(err), err
	}
	return "", nil
}

func failReason(err error) api.UpdateReason {
	if isDiskFull(err) {
		return api.UpdateReasonDiskFull
	}
	return api.UpdateReasonInternal
}

// ---- the hand-off ------------------------------------------------------

// errNoRollbackCopy: update\current holds no MSI of the running version that
// passes the Authenticode + publisher check.
var errNoRollbackCopy = errors.New("updater: no verified rollback copy of the running version")

// errCopyUnchecked: nobody can say now whether there is one. A file could not be
// read (another program holds it), or its Authenticode check could not complete
// (revocation unreachable). Not good enough for a hand-off, and no proof of a
// lost copy.
var errCopyUnchecked = errors.New("updater: the rollback copy could not be checked")

// rollbackCopy finds the running version's MSI in update\current: the first
// *.msi whose ProductVersion (X.Y.Z, a fourth field ignored) is the running
// version and that passes the same Authenticode + publisher rule as a
// download. It returns the path and its SHA-256, else errNoRollbackCopy or
// errCopyUnchecked.
func (u *Updater) rollbackCopy() (string, string, error) {
	entries, err := os.ReadDir(u.o.Paths.CurrentDir())
	if errors.Is(err, os.ErrNotExist) {
		return "", "", errNoRollbackCopy
	}
	if err != nil {
		u.o.Log.Warn("self-update: update\\current could not be read", "err", err.Error())
		return "", "", errCopyUnchecked
	}
	run, err := release.ParseVersion(u.o.Trust.Version)
	if err != nil {
		return "", "", errNoRollbackCopy
	}
	none := errNoRollbackCopy
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".msi") {
			continue
		}
		path := filepath.Join(u.o.Paths.CurrentDir(), e.Name())
		// Windows Installer calls a file that another program holds no
		// readable package: whether it can be opened is asked first.
		if f, err := os.Open(path); err != nil {
			u.o.Log.Warn("self-update: a file in update\\current could not be opened", "err", err.Error())
			none = errCopyUnchecked
			continue
		} else {
			_ = f.Close()
		}
		pv, err := u.o.MSIVersion(path)
		if err != nil {
			u.o.Log.Warn("self-update: a file in update\\current is not a readable MSI", "err", err.Error())
			continue
		}
		v, ok := versionCore(pv)
		if !ok || release.Compare(v, run) != 0 {
			continue
		}
		if err := u.o.Auth.Verify(path, u.o.Trust.Publisher); err != nil {
			u.o.Log.Warn("self-update: the rollback copy fails the Authenticode check", "err", err.Error())
			if errors.Is(err, ErrAuthenticodeIncomplete) {
				none = errCopyUnchecked
			}
			continue
		}
		sum, _, err := fileSHA256(path)
		if err != nil {
			none = errCopyUnchecked // there, and not readable at the moment
			continue
		}
		return path, sum, nil
	}
	return "", "", none
}

// versionCore reads X.Y.Z out of an MSI ProductVersion (X.Y.Z or X.Y.Z.N).
func versionCore(pv string) (release.Version, bool) {
	parts := strings.Split(strings.TrimSpace(pv), ".")
	if len(parts) == 4 {
		parts = parts[:3]
	}
	v, err := release.ParseVersion(strings.Join(parts, "."))
	return v, err == nil
}

// handoff runs ADR 0041 decision 5's preparation and hands the MSI to the
// install task: the verified rollback copy, the guard copy of this
// executable, handoff.json, then the guard task, flushed to the disk, and the install
// task. It
// reports whether the hand-off happened (the caller releases the hold when
// not).
func (u *Updater) handoff(ctx context.Context, t *target, attempt int) bool {
	running := u.o.Trust.Version
	p := u.o.Paths
	if u.o.Protected != nil && !u.o.Protected() {
		u.o.Log.Error("self-update: the update does not start: the state directory is not verified as SYSTEM and Administrators only")
		u.fail(t, api.UpdateReasonInternal, attempt, nil)
		return false
	}
	rb, rbSum, err := u.rollbackCopy()
	if err != nil {
		u.o.Log.Error("self-update: the update does not start: no verified rollback copy of the running version in update\\current (run the RMM installer once to provide it)",
			"running", running, "target", t.m.Version)
		u.o.Event("warning", EventNoRollback, msgNoRollback(t.m.Version, running))
		u.fail(t, api.UpdateReasonInternal, attempt, nil)
		return false
	}
	staged := p.Staged(t.art.Name)
	if sum, n, err := fileSHA256(staged); err != nil || n != t.art.Size || sum != t.art.SHA256 {
		_ = removeFile(staged)
		u.fail(t, api.UpdateReasonHashMismatch, attempt, nil)
		return false
	}
	exe, err := u.o.Executable()
	if err == nil {
		_, err = copyFile(exe, p.GuardExe())
	}
	if err != nil {
		u.o.Log.Error("self-update: the guard copy of the agent could not be made", "err", err.Error())
		u.fail(t, failReason(err), attempt, nil)
		return false
	}
	// One record for the whole hand-off, with a fresh id the tasks carry. It
	// replaces whatever record is left (no hand-off runs in this process, so
	// any other record is stale). Whole seconds: the guard task's
	// StartBoundary has no fraction, so the trigger and the deadline are the
	// same instant.
	id, err := newHandoffID()
	if err != nil {
		u.fail(t, api.UpdateReasonInternal, attempt, nil)
		return false
	}
	now := u.now().Truncate(time.Second)
	h := Handoff{
		ID: id, Phase: PhaseInstalling, From: running, To: t.m.Version, MSI: staged, MSISHA256: t.art.SHA256, MSISize: t.art.Size,
		RollbackMSI: rb, RollbackSHA256: rbSum, HandoffAt: now, Deadline: now.Add(ConfirmWindow), Attempt: attempt, UpdatedAt: now,
	}
	lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
	err = p.withLock(lctx, func() error {
		// Never over a record that cannot be read, or one whose hand-off
		// has not ended: only an ended (terminal) one is replaced.
		old, have, rerr := p.readHandoff()
		if rerr != nil {
			return rerr
		}
		if have && !slices.Contains(phasesTerminal, old.Phase) {
			return errHandoffLive
		}
		return writeJSON(p.Handoff(), h)
	})
	cancel()
	if err != nil {
		u.o.Log.Error("self-update: handoff.json could not be written", "err", err.Error())
		_ = emptyDir(p.GuardDir())
		u.fail(t, failReason(err), attempt, nil)
		return false
	}
	// installing is persisted before the install task exists: the task
	// stops this service within moments of its registration.
	u.mu.Lock()
	u.installing = &h
	u.successLog = false
	serr := u.setLocked(t.m.Version, api.UpdateInstalling, "", attempt, nil)
	u.mu.Unlock()
	if serr != nil {
		u.abortHandoff(ctx, t, &h, attempt)
		return false
	}
	args := func(cmd string) []string { return []string{cmd, "--state-dir", u.o.StateDir, "--handoff", id} }
	if err := u.o.Tasks.Create(ctx, TaskGuard, TaskDef{
		Exe: p.GuardExe(), Args: args("update-guard"), WorkDir: p.GuardDir(), At: h.Deadline, AtBoot: true,
		RepeatEvery: GuardRepeat,
	}); err != nil {
		u.o.Log.Error("self-update: the guard task could not be created", "err", err.Error())
		u.abortHandoff(ctx, t, &h, attempt)
		return false
	}
	// A power cut during the install must not take the guard with it: Windows
	// writes a new task's registration to the disk only some time later.
	if err := u.o.Tasks.Persist(TaskGuard); err != nil {
		u.o.Log.Error("self-update: the guard task could not be written to the disk", "err", err.Error())
		u.abortHandoff(ctx, t, &h, attempt)
		return false
	}
	u.o.Log.Info("self-update: handing the MSI to Windows Installer", "from", running, "to", t.m.Version, "attempt", attempt,
		"handoff", id, "deadline", h.Deadline.Format(time.RFC3339))
	u.o.Event("info", EventInstalling, msgInstalling(running, t.m.Version, attempt))
	if err := u.o.Tasks.Create(ctx, TaskInstall, TaskDef{
		Exe: p.GuardExe(), Args: args("update-install"), WorkDir: p.GuardDir(), AtRegistration: true,
	}); err != nil {
		u.o.Log.Error("self-update: the install task could not be created", "err", err.Error())
		u.abortHandoff(ctx, t, &h, attempt)
		return false
	}
	return true
}

// errRebootPending: the record waits for the restart its rollback asked for.
var errRebootPending = errors.New("updater: the rollback waits for a restart")

// errNotTarget: the record's target is not the version that runs.
var errNotTarget = errors.New("updater: the running version is not the hand-off's target")

// errHandoffLive: a new hand-off found the record of one that has not ended.
var errHandoffLive = errors.New("updater: another hand-off has not ended")

// reportKey names one outcome of one hand-off in state.json (State.Handoff):
// the id and the phase, so a second outcome of the same hand-off is reported
// too.
func reportKey(r Handoff) string { return r.ID + "/" + string(r.Phase) }

// rebootPending: the guard's msiexec asked for a restart (3010 or 1641) and
// the machine has not restarted since, so which version runs is not known
// yet (or the boot time is not known). Such a record is kept, and acted on
// after the restart.
func (u *Updater) rebootPending(r Handoff) bool {
	if r.Phase != PhaseRolledBack {
		return false
	}
	asks := func(c *int) bool { return c != nil && (*c == exitSuccessRebootRequired || *c == exitRebootInitiated) }
	if !asks(r.UninstallExitCode) && !asks(r.ReinstallExitCode) {
		return false
	}
	// A boot time that is not known proves no restart: still pending.
	boot := u.o.BootTime()
	return boot.IsZero() || !boot.After(r.UpdatedAt)
}

// waitForReboot keeps a rollback that waits for its restart: the record and
// the files stay, runs are not held, nothing new starts, and the record is
// looked at again (Run retries Startup; the restart starts a new process).
func (u *Updater) waitForReboot(r Handoff) {
	u.mu.Lock()
	was := u.installing != nil
	u.installing, u.confirming = nil, nil
	if u.rebootLogged != r.ID {
		u.rebootLogged = r.ID
		u.o.Log.Warn("self-update: the rollback asked for a restart; its outcome is reported after the restart", "target", r.To)
	}
	u.retryStartup = true
	u.mu.Unlock()
	if was {
		u.o.Host.Release()
	}
}

// agentLockWait bounds the agent's wait for the hand-off lock. The guard
// holds it through a rollback; an agent that cannot get it tries again at its
// next poll or check-in.
const agentLockWait = 5 * time.Second

// abortHandoff undoes a hand-off that did not reach Windows Installer.
func (u *Updater) abortHandoff(ctx context.Context, t *target, h *Handoff, attempt int) {
	u.deleteTasks(ctx)
	lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
	_ = u.o.Paths.clearRecord(lctx, h.ID, []Phase{PhaseInstalling})
	cancel()
	_ = emptyDir(u.o.Paths.GuardDir())
	u.mu.Lock()
	u.installing = nil
	if u.target == t {
		u.failLocked(t.m.Version, api.UpdateReasonInternal, attempt, nil)
	}
	u.mu.Unlock()
}

func (u *Updater) deleteTasks(ctx context.Context) {
	for _, name := range []string{TaskInstall, TaskGuard} {
		if err := u.o.Tasks.Delete(ctx, name); err != nil {
			u.o.Log.Warn("self-update: a scheduled task could not be deleted", "task", name, "err", err.Error())
		}
	}
}

// staleRollback: a record in rolling_back that nobody holds the lock for
// this long (the guard holds it for a whole rollback) has no guard coming
// back: the task time limit, plus one repetition.
const staleRollback = 2*time.Hour + GuardRepeat

// PollInstall is the old agent's watch on its hand-off while it still runs:
// it reports and clears an ended hand-off (install_failed, rolled_back,
// guard_failed) and lets runs start again. A hand-off still installing well
// past the deadline, with no rollback, is given up (install_failed, reason
// internal) instead of holding the runs for ever.
func (u *Updater) PollInstall(ctx context.Context) {
	u.mu.Lock()
	mine := u.installing
	u.mu.Unlock()
	if mine == nil {
		return
	}
	p := u.o.Paths
	r, ok, err := p.readHandoff()
	switch {
	case errors.Is(err, errParse):
		lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
		removed, rerr := p.removeUnparsable(lctx)
		cancel()
		if !removed {
			if rerr != nil {
				u.o.Log.Warn("self-update: handoff.json could not be checked again; trying later", "err", rerr.Error())
			}
			return
		}
		u.o.Log.Error("self-update: handoff.json did not parse and was removed; the hand-off is given up")
		ok = false
	case err != nil:
		u.o.Log.Warn("self-update: handoff.json could not be read; trying later", "err", err.Error())
		return // an I/O error proves nothing: keep everything
	}
	if !ok || r.ID != mine.ID {
		// The record is gone or another hand-off's: this one ended without
		// a word. Say so (persisted first) and carry on.
		u.mu.Lock()
		ferr := u.failLocked(mine.To, api.UpdateReasonInternal, mine.Attempt, nil)
		u.mu.Unlock()
		if ferr == nil {
			u.endOld(ctx)
		}
		return
	}
	switch r.Phase {
	case PhaseInstalled:
		u.mu.Lock()
		if !u.successLog {
			u.successLog = true
			u.o.Log.Info("self-update: msiexec reported success; Windows Installer is replacing this agent")
		}
		u.mu.Unlock()
	case PhaseRollingBack:
		u.staleRollbackCheck(ctx, r)
		return
	}
	if u.rebootPending(r) {
		u.waitForReboot(r)
		return
	}
	if slices.Contains(phasesTerminal, r.Phase) {
		u.reportOld(ctx, r)
		return
	}
	now := u.now()
	if u.recordAge(r, r.HandoffAt) > r.Deadline.Sub(r.HandoffAt)+installGrace {
		lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
		r2, _, err := p.transition(lctx, r.ID, []Phase{PhaseInstalling, PhaseInstalled}, now, func(h *Handoff) error {
			h.Phase, h.Reason = PhaseInstallFailed, api.UpdateReasonInternal
			return nil
		})
		cancel()
		if err == nil {
			u.o.Log.Error("self-update: still the old version well past the deadline, with no rollback; giving the hand-off up")
			u.reportOld(ctx, r2)
		}
	}
}

// recordAge is how long ago at, a time in the record r, was. A time ahead of the clock (policy.Ahead)
// is not believed: the clock was wrong and has been set back, and the record would keep the backups
// held until the clock caught up (ADR 0043). Its age then counts from when this process first saw it
// so, so that an install that really runs still gets its full time.
func (u *Updater) recordAge(r Handoff, at time.Time) time.Duration {
	now := u.o.Clock()
	if !policy.Ahead(at, now.Round(0)) {
		return now.Round(0).Sub(at)
	}
	key := r.ID + " " + at.UTC().Format(time.RFC3339Nano)
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.aheadKey != key {
		u.aheadKey, u.aheadSince = key, now
	}
	return now.Sub(u.aheadSince)
}

// staleRollbackCheck ends a rolling_back record that no guard holds and none
// will come back for (staleRollback): guard_failed, which the agent running
// reports. The tasks stay until that report (or the confirmation).
func (u *Updater) staleRollbackCheck(ctx context.Context, r Handoff) {
	now := u.now()
	if u.recordAge(r, r.UpdatedAt) < staleRollback {
		return
	}
	lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
	defer cancel()
	_, _, err := u.o.Paths.transition(lctx, r.ID, []Phase{PhaseRollingBack}, now, func(h *Handoff) error {
		if !h.UpdatedAt.Equal(r.UpdatedAt) {
			return errNoMatch // a guard came back for it
		}
		h.Phase, h.GuardStep = PhaseGuardFailed, "abandoned"
		return nil
	})
	if err == nil {
		u.o.Log.Error("self-update: a rollback was left unfinished by its guard; reporting it as failed")
	}
}

// reportOld is the old version running after its hand-off ended. Persist
// first, then act: the outcome (install_failed, rolled_back with the local
// no-retry record, guard_failed as failed with the reason) is written to
// state.json, then the record is cleared (a compare-and-swap on its id and
// phase), then both tasks and the staged files go and runs may start again.
// A failed write keeps everything for the next poll; a repeat after a crash
// reports nothing twice (state.json names the hand-off already reported).
func (u *Updater) reportOld(ctx context.Context, r Handoff) {
	var exit *int
	if r.InstallExitCode != nil && r.Reason == api.UpdateReasonInstallFailed {
		c := *r.InstallExitCode
		exit = &c
	}
	reason := r.Reason
	u.mu.Lock()
	done := u.st.Handoff == reportKey(r)
	var serr error
	if done && r.Phase == PhaseRolledBack {
		// Reported already; the no-retry record is applied whatever else
		// was reported for this hand-off before.
		if _, have := u.st.RolledBack[r.To]; !have {
			if reason != api.UpdateReasonInstallFailed {
				reason = api.UpdateReasonNotConfirmed
			}
			if u.st.RolledBack == nil {
				u.st.RolledBack = map[string]api.UpdateReason{}
			}
			u.st.RolledBack[r.To] = reason
			serr = u.saveLocked()
		}
	}
	if !done {
		u.st.Handoff = reportKey(r)
		switch r.Phase {
		case PhaseInstallFailed:
			if reason == "" {
				reason = api.UpdateReasonInstallFailed
			}
			serr = u.failLocked(r.To, reason, r.Attempt, exit)
		case PhaseRolledBack:
			if reason != api.UpdateReasonInstallFailed {
				reason = api.UpdateReasonNotConfirmed
			}
			if u.st.RolledBack == nil {
				u.st.RolledBack = map[string]api.UpdateReason{}
			}
			u.st.RolledBack[r.To] = reason
			u.st.Forced = ""
			if serr = u.setLocked(r.To, api.UpdateRolledBack, reason, r.Attempt, exit); serr == nil {
				u.o.Log.Warn("self-update: the guard rolled the update back", "target", r.To, "reason", string(reason))
				u.o.Event("warning", EventRolledBack, msgRolledBack(r.To, u.o.Trust.Version, reason))
			}
		case PhaseGuardFailed:
			if reason != api.UpdateReasonInstallFailed {
				reason = api.UpdateReasonNotConfirmed
			}
			u.o.Log.Error("self-update: the guard could not roll the update back and gave up", "target", r.To,
				"reason", string(reason), "step", r.GuardStep, "exit_code", r.GuardExitCode, "attempts", r.GuardAttempts)
			serr = u.failLocked(r.To, reason, r.Attempt, exit)
		default: // confirmed, and yet the old version runs (put back by hand?)
			u.o.Log.Warn("self-update: the update was confirmed, but the old version runs; reporting it as failed", "target", r.To)
			serr = u.failLocked(r.To, api.UpdateReasonInternal, r.Attempt, nil)
		}
		if serr != nil {
			u.st.Handoff = "" // not reported: the next poll tries again
		}
	}
	u.mu.Unlock()
	if serr != nil {
		return
	}
	u.flushInstall(r.ID, r.Phase) // an install that failed has put the old version back
	lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
	err := u.o.Paths.clearRecord(lctx, r.ID, []Phase{r.Phase})
	cancel()
	if err != nil && !errors.Is(err, errNoMatch) {
		u.o.Log.Warn("self-update: the hand-off record could not be cleared; trying again", "err", err.Error())
		return
	}
	if errors.Is(err, errNoMatch) && u.sameHandoffStillThere(r.ID) {
		return // it moved to another phase meanwhile: the next poll reports that
	}
	u.endOld(ctx)
}

// sameHandoffStillThere reports whether the record still is hand-off id
// (in whatever phase), or cannot be read: either way not ended.
func (u *Updater) sameHandoffStillThere(id string) bool {
	r, ok, err := u.o.Paths.readHandoff()
	return err != nil || ok && r.ID == id
}

// endOld clears what the old agent's hand-off left and lets runs start.
func (u *Updater) endOld(ctx context.Context) {
	u.deleteTasks(ctx)
	_ = emptyDir(u.o.Paths.StagingDir())
	_ = emptyDir(u.o.Paths.GuardDir())
	u.mu.Lock()
	was := u.installing != nil
	u.installing = nil
	u.target = nil
	u.mu.Unlock()
	if was {
		u.o.Host.Release()
	}
}

// ---- start and confirmation --------------------------------------------

// Startup reads the hand-off record an earlier process left: a hand-off this
// (old) agent started, one whose new version this is and that must confirm
// itself, or one that has ended and is reported now. Call it once, before
// the first heartbeat; a record that cannot be read (an I/O error) is looked
// at again by Run until it can.
func (u *Updater) Startup(ctx context.Context) {
	if u == nil || u.o.Passive {
		return
	}
	u.mu.Lock()
	u.retryStartup = false
	u.mu.Unlock()
	p := u.o.Paths
	if err := p.ensure(); err != nil {
		u.o.Log.Error("self-update: the update folder cannot be created", "err", err.Error())
	}
	sctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
	p.sweepTemp(sctx)
	cancel()
	running := u.o.Trust.Version
	r, ok, err := p.readHandoff()
	switch {
	case errors.Is(err, errParse):
		lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
		removed, rerr := p.removeUnparsable(lctx)
		cancel()
		if !removed {
			u.o.Log.Warn("self-update: handoff.json did not parse; looking again later")
			_ = rerr
			u.mu.Lock()
			u.retryStartup = true
			u.mu.Unlock()
			return
		}
		u.o.Log.Error("self-update: handoff.json did not parse and was removed")
		ok = false
	case err != nil:
		u.o.Log.Warn("self-update: handoff.json could not be read; looking again later", "err", err.Error())
		u.mu.Lock()
		u.retryStartup = true
		u.mu.Unlock()
		return
	}
	if !ok {
		u.mu.Lock()
		if cur := u.st.Status; cur != nil && cur.State == api.UpdateInstalling {
			// A hand-off whose record is gone: it did not happen.
			_ = u.failLocked(cur.TargetVersion, api.UpdateReasonInternal, cur.Attempt, nil)
		}
		u.mu.Unlock()
		return
	}
	if u.rebootPending(r) {
		u.waitForReboot(r)
		return
	}
	switch {
	case running == r.To:
		// The target version runs: whatever the record says, the guard
		// stays armed until this version's first accepted check-in.
		switch r.Phase {
		case PhaseConfirmed:
			u.mu.Lock()
			u.confirming = &r
			u.mu.Unlock()
			u.finishConfirm(ctx, r, PhaseConfirmed) // an earlier start stopped before cleaning up
		case PhaseRollingBack:
			u.mu.Lock()
			u.confirming = &r // confirms only if the rollback ends without removing it
			u.mu.Unlock()
			u.staleRollbackCheck(ctx, r)
			u.o.Log.Warn("self-update: the guard is rolling this version back")
		default:
			u.mu.Lock()
			u.confirming = &r
			_ = u.setLocked(r.To, api.UpdateInstalling, "", r.Attempt, nil)
			u.mu.Unlock()
			u.o.Log.Info("self-update: this is the new version; it confirms itself after its first accepted check-in",
				"from", r.From, "phase", string(r.Phase), "deadline", r.Deadline.Format(time.RFC3339))
		}
	case running == r.From:
		// The old agent started again during or after its own hand-off.
		u.o.Host.Hold()
		u.mu.Lock()
		u.installing = &r
		if !slices.Contains(phasesTerminal, r.Phase) {
			_ = u.setLocked(r.To, api.UpdateInstalling, "", r.Attempt, nil)
		}
		u.mu.Unlock()
		u.PollInstall(ctx)
	default:
		u.clearStale(ctx, r)
	}
}

// clearStale removes a record that names neither this version nor its
// target (the running version is neither side of it, so no guard is needed
// for it).
func (u *Updater) clearStale(ctx context.Context, r Handoff) {
	u.o.Log.Warn("self-update: a hand-off record this version has nothing to do with; clearing it",
		"from", r.From, "to", r.To, "phase", string(r.Phase), "running", u.o.Trust.Version)
	lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
	err := u.o.Paths.clearRecord(lctx, r.ID, []Phase{r.Phase})
	cancel()
	if err != nil {
		return
	}
	u.deleteTasks(ctx)
	_ = emptyDir(u.o.Paths.StagingDir())
	_ = emptyDir(u.o.Paths.GuardDir())
	u.mu.Lock()
	if cur := u.st.Status; cur != nil && cur.State == api.UpdateInstalling {
		_ = u.failLocked(cur.TargetVersion, api.UpdateReasonInternal, cur.Attempt, nil)
	}
	u.mu.Unlock()
}

// flushInstall puts what Windows Installer left on the disk: from here on the
// guard does nothing, so a power cut must find the running version, its
// service included. It is expensive and a hand-off can stay open for days, so
// it runs once per hand-off and phase (a check-in can come before msiexec is
// done). A second check-in waits for a flush that is running: it must not end
// the hand-off before that. A failure does not hold the update open.
func (u *Updater) flushInstall(id string, phase Phase) {
	u.flushMu.Lock()
	defer u.flushMu.Unlock()
	if key := id + " " + string(phase); u.flushKey != key {
		u.flushKey, u.flushLeft = key, maxFlushTries
	}
	if u.flushLeft == 0 {
		return
	}
	if err := u.o.Tasks.PersistInstall(); err != nil {
		u.flushLeft--
		u.o.Log.Warn("self-update: the installed version "+notFlushed, "err", err.Error())
		return
	}
	u.flushLeft = 0
}

// maxFlushTries bounds the flushes of one phase where they always fail.
const maxFlushTries = 3

// notFlushed is in the log line of every failed PersistInstall; CI's
// selfupdate job looks for it.
const notFlushed = "could not be flushed to the disk"

// confirm is the new version's confirmation (ADR 0041 decision 5), after its
// first accepted check-in: a compare-and-swap of its own record (same id,
// any phase but rolling_back and confirmed) to confirmed. A guard that holds
// the lock or is rolling back wins: then nothing is confirmed and the next
// check-in looks again (a rollback its guard abandoned is ended first). Only
// a record that is gone or another hand-off's ends the wait; any other error
// keeps it for the next check-in.
func (u *Updater) confirm(ctx context.Context, mine *Handoff) {
	p := u.o.Paths
	var prev Phase
	phase := Phase("")
	if r, ok, err := p.readHandoff(); err == nil && ok {
		phase = r.Phase
	}
	u.flushInstall(mine.ID, phase)
	lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
	r, ok, err := p.transition(lctx, mine.ID, phasesConfirm, u.now(), func(h *Handoff) error {
		// Only the target version confirms, and a rollback that waits for
		// its restart is left to the rollback path (rolled_back is
		// confirmable only once the machine restarted after it).
		if h.To != u.o.Trust.Version {
			return errNotTarget
		}
		if u.rebootPending(*h) {
			return errRebootPending
		}
		prev = h.Phase
		h.Phase = PhaseConfirmed
		return nil
	})
	cancel()
	switch {
	case err == nil:
	case errors.Is(err, errRebootPending):
		u.waitForReboot(r)
		return
	case errors.Is(err, errNotTarget):
		u.o.Log.Warn("self-update: this version is not the hand-off's target; not confirming")
		u.mu.Lock()
		if u.confirming == mine {
			u.confirming = nil
		}
		u.mu.Unlock()
		return
	case errors.Is(err, errNoMatch) && ok && r.ID == mine.ID && r.Phase == PhaseRollingBack:
		u.o.Log.Warn("self-update: the guard is rolling this version back; not confirming")
		u.staleRollbackCheck(ctx, r)
		return
	case errors.Is(err, errNoMatch) && ok && r.ID == mine.ID && r.Phase == PhaseConfirmed:
		prev = PhaseConfirmed
	case errors.Is(err, errNoMatch):
		u.o.Log.Warn("self-update: the hand-off record is gone or another hand-off's; nothing to confirm")
		u.mu.Lock()
		if u.confirming == mine {
			u.confirming = nil
		}
		u.mu.Unlock()
		return
	default:
		u.o.Log.Warn("self-update: the confirmation could not be written; trying at the next check-in", "err", err.Error())
		return
	}
	u.finishConfirm(ctx, r, prev)
}

// errCopyPending: the confirmed version's rollback copy is not in place
// yet; the record stays confirmed.
var errCopyPending = errors.New("updater: the rollback copy is not in place yet")

// errNoSource: no file on this device has the confirmed MSI's size and
// SHA-256 (the staged one was removed or changed: an antivirus quarantine, a
// manual clean-up); it has to be downloaded again.
var errNoSource = errors.New("updater: no copy of the confirmed version's MSI is left on this device")

// placeRollbackCopy makes the confirmed hand-off's MSI update\current's
// rollback copy. Any file whose size and SHA-256 are the record's (the
// manifest's) will do: one already in update\current (an earlier try, or the
// RMM installer's for the same version) is kept as it is; else one in
// staging (the staged MSI, or one downloaded again) is copied by
// copyChecked (a temporary file, flushed, checked, renamed over its final
// name). Only then are the other, older copies removed (best effort), so
// update\current is never without a rollback copy.
func placeRollbackCopy(p Paths, r Handoff) error {
	if r.MSISHA256 == "" || r.MSISize <= 0 {
		return errNoSource // a record without the manifest's size cannot check a copy
	}
	matches := func(path string) bool {
		sum, n, err := fileSHA256(path)
		return err == nil && sum == r.MSISHA256 && n == r.MSISize
	}
	msis := func(dir string) []string {
		entries, _ := os.ReadDir(dir)
		var out []string
		for _, e := range entries {
			if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ".msi") {
				out = append(out, e.Name())
			}
		}
		return out
	}
	keep := ""
	for _, n := range msis(p.CurrentDir()) {
		if matches(filepath.Join(p.CurrentDir(), n)) {
			keep = n
			break
		}
	}
	if keep == "" {
		src := ""
		for _, n := range append([]string{filepath.Base(r.MSI)}, msis(p.StagingDir())...) {
			if c := filepath.Join(p.StagingDir(), n); matches(c) {
				src = c
				break
			}
		}
		if src == "" {
			return errNoSource
		}
		keep = filepath.Base(r.MSI)
		if err := copyChecked(src, filepath.Join(p.CurrentDir(), keep), r.MSISHA256, r.MSISize); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(p.CurrentDir())
	if err != nil {
		return nil // the copy is in place; the older ones go next time
	}
	for _, e := range entries {
		if e.Name() != keep {
			_ = os.RemoveAll(filepath.Join(p.CurrentDir(), e.Name()))
		}
	}
	return nil
}

// finishConfirm completes a confirmed hand-off. Persist first: confirmed is
// in the record already; updated is written to state.json before the record
// is cleared, so a crash or a failed write in between finishes at the next
// start or check-in, and reports nothing twice (state.json names the
// hand-off). Then both tasks go, a checked copy of the new MSI becomes
// update\current's rollback copy (placeRollbackCopy; until it is in place
// the record stays confirmed), staging and the guard copy are cleared and the
// record removed. A rollback
// that had failed before (guard_failed) is reported separately in the log and
// the Event Log.
func (u *Updater) finishConfirm(ctx context.Context, r Handoff, prev Phase) error {
	p := u.o.Paths
	key := r.ID + "/" + string(PhaseConfirmed)
	u.mu.Lock()
	done := u.st.Handoff == key
	var serr error
	if !done {
		u.st.Handoff = key
		u.st.Forced, u.st.NextAttempt = "", time.Time{}
		if serr = u.setLocked(r.To, api.UpdateUpdated, "", r.Attempt, nil); serr != nil {
			u.st.Handoff = ""
		}
	}
	// A hand-off waiting for its rollback copy deleted its tasks already.
	tasksGone := u.st.CopyPending == r.ID
	u.mu.Unlock()
	if serr != nil {
		return serr // the record stays confirmed; the next check-in or start finishes
	}
	if !done {
		if prev == PhaseGuardFailed {
			u.o.Log.Warn("self-update: an earlier rollback of this version failed and was given up; this version runs and confirmed itself",
				"step", r.GuardStep, "exit_code", r.GuardExitCode, "attempts", r.GuardAttempts)
			u.o.Event("warning", EventGuardFailed, msgGuardFailedThenConfirmed(r.To, r.GuardStep, r.GuardExitCode))
		}
		u.o.Log.Info("self-update: updated and confirmed", "from", r.From, "to", r.To)
		u.o.Event("info", EventUpdated, msgUpdated(r.To))
	}
	// The clean-up runs under the lock, on the record read again: only a
	// record that still is this hand-off, confirmed, lets anything go.
	lctx, cancel := context.WithTimeout(ctx, u.o.LockWait)
	err := p.withLock(lctx, func() error {
		cur, ok, err := p.readHandoff()
		if err != nil {
			return err
		}
		if !ok || cur.ID != r.ID || cur.Phase != PhaseConfirmed {
			return errNoMatch
		}
		if !tasksGone {
			u.deleteTasks(ctx)
		}
		// Invariant I5: update\current holds the running version's MSI
		// before the record goes. Windows Installer may still hold the
		// staged MSI open (the new service starts before msiexec exits), so
		// it is copied, not moved; a copy that fails keeps the record
		// confirmed (the guard stays disarmed) and is tried again at the
		// next check-in or start.
		if err := placeRollbackCopy(p, r); err != nil {
			return fmt.Errorf("%w: %w", errCopyPending, err)
		}
		_ = emptyDir(p.StagingDir()) // best effort: msiexec may still hold it; the next download empties it
		_ = emptyDir(p.GuardDir())
		return removeFile(p.Handoff())
	})
	cancel()
	if errors.Is(err, errCopyPending) {
		u.copyMissing(r, err)
		return err
	}
	if err != nil && !errors.Is(err, errNoMatch) {
		u.o.Log.Warn("self-update: the confirmed hand-off could not be cleaned up; trying again", "err", err.Error())
		return err
	}
	if errors.Is(err, errNoMatch) && u.sameHandoffStillThere(r.ID) {
		return err
	}
	u.mu.Lock()
	u.confirming = nil
	u.copyWait = false
	if err == nil && u.st.CopyPending == r.ID {
		// The rollback copy is back: the status says updated again, and a
		// later hand-off whose copy goes missing starts with a fresh alarm.
		u.st.CopyPending, u.st.CopyRetryAt, u.st.CopyAlarmAt = "", time.Time{}, time.Time{}
		_ = u.setLocked(r.To, api.UpdateUpdated, "", r.Attempt, nil)
		u.o.Log.Info("self-update: the rollback copy is in place; updated", "to", r.To)
	}
	u.mu.Unlock()
	return nil
}

// copyRetryEvery paces the attempts to get a missing rollback copy back and
// the Event Log alarm about it.
const copyRetryEvery = time.Hour

// copyMissing notes a confirmed hand-off whose rollback copy could not be
// put in place: the record stays confirmed, repairCopy gets the copy back
// (first at once), and the alarm is raised at most once per copyRetryEvery.
func (u *Updater) copyMissing(r Handoff, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.copyWait = true
	if u.st.CopyPending != r.ID {
		u.st.CopyPending, u.st.CopyRetryAt = r.ID, time.Time{}
		u.o.Log.Warn("self-update: the new MSI could not be kept as the rollback copy yet; getting it back", "err", err.Error())
		_ = u.saveLocked()
	}
	u.copyAlarmLocked(msgRollbackCopyPending(r.To))
}

// copyAlarmLocked writes Event 1038 about a missing rollback copy, at most
// once per copyRetryEvery (the time is persisted: a restart does not repeat
// it), and reports whether it did.
func (u *Updater) copyAlarmLocked(msg string) bool {
	now := u.now()
	if now.Before(u.st.CopyAlarmAt) {
		return false
	}
	u.st.CopyAlarmAt = now.Add(copyRetryEvery)
	_ = u.saveLocked()
	u.o.Event("warning", EventNoRollback, msg)
	return true
}

// repairCopy gets a confirmed hand-off's missing rollback copy back, when its
// attempt is due (State.CopyRetryAt): a matching file that appeared is used
// as it is; with none left, the running version's MSI is downloaded again
// from the console (the same capped, resumable download, checked against the
// record's size and SHA-256) and placed. From the first attempt that does not
// put it in place, and for as long as it is missing, the heartbeat says
// failed with the running version as its target: download_failed once a
// download failed, else internal (nothing on the device to copy, or the copy
// fails), so the console sees it whether or not the agent is busy. A busy
// agent only defers the download (looked at again in copyBusyRetry); an
// attempt that ran is repeated an hour later.
func (u *Updater) repairCopy(ctx context.Context) {
	u.mu.Lock()
	mine := u.confirming
	due := u.copyWait && mine != nil && !u.now().Before(u.st.CopyRetryAt)
	u.mu.Unlock()
	if !due {
		return
	}
	r := *mine
	err := u.finishConfirm(ctx, r, PhaseConfirmed)
	if !errors.Is(err, errCopyPending) {
		return // done, or the record changed (finishConfirm said why)
	}
	reason, retry := api.UpdateReasonInternal, copyRetryEvery
	if errors.Is(err, errNoSource) {
		name := filepath.Base(r.MSI)
		switch {
		case !validArtifact(name, r.MSISize, r.MSISHA256):
			err = fmt.Errorf("%w: the record's MSI is not a release artifact (name, size or hash)", err)
		case !u.o.Host.Idle():
			// The download waits for an idle agent; the status says what is
			// wrong meanwhile (a download that failed before stays the
			// reason).
			retry = copyBusyRetry
			u.mu.Lock()
			if cur := u.st.Status; cur != nil && cur.TargetVersion == r.To && cur.State == api.UpdateFailed {
				reason = cur.Reason
			}
			u.mu.Unlock()
			err = fmt.Errorf("%w (the download waits for the running backup or restore)", err)
		default:
			t := &target{
				m:   release.Manifest{Version: r.To},
				art: release.Artifact{Name: name, Kind: release.ArtifactKindMSI, Size: r.MSISize, SHA256: r.MSISHA256},
			}
			why, derr := u.download(ctx, t)
			if ctx.Err() != nil {
				return
			}
			if why == "" {
				if err = u.finishConfirm(ctx, r, PhaseConfirmed); !errors.Is(err, errCopyPending) {
					return
				}
			} else {
				reason = api.UpdateReasonDownloadFailed
				if derr != nil {
					err = fmt.Errorf("%w (%s): %w", err, why, derr)
				} else {
					err = fmt.Errorf("%w (%s)", err, why)
				}
			}
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.confirming != mine {
		return
	}
	u.st.CopyRetryAt = u.now().Add(retry)
	if cur := u.st.Status; retry == copyRetryEvery || cur == nil || cur.State != api.UpdateFailed || cur.Reason != reason {
		u.o.Log.Warn("self-update: the rollback copy of this version is still missing", "version", r.To,
			"reason", string(reason), "retry_after_s", int(retry/time.Second), "err", err.Error())
	}
	_ = u.setLocked(r.To, api.UpdateFailed, reason, r.Attempt, nil)
	u.copyAlarmLocked(msgRollbackCopyPending(r.To))
}

// copyBusyRetry: how soon a rollback-copy download deferred by a busy agent
// is looked at again.
const copyBusyRetry = 5 * time.Minute

// validArtifact applies the release manifest's artifact rule
// (internal/release, Artifact.validate) to what a hand-off record says, before
// the record's MSI name is put into a download route: 1 to 128 of
// A-Z a-z 0-9 . _ -, ending in ".msi" after at least one character; a size
// of 1 byte to release.MaxArtifactSize; a SHA-256 of 64 lowercase hex.
func validArtifact(name string, size int64, sha string) bool {
	if len(name) < len("x.msi") || len(name) > 128 || !strings.HasSuffix(name, ".msi") {
		return false
	}
	for _, c := range name {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	if size <= 0 || size > release.MaxArtifactSize || len(sha) != 64 {
		return false
	}
	for _, c := range sha {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
