package updater

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/uplink"
	"github.com/c2tech-sys/cryobackup/internal/api"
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

	mu         sync.Mutex
	st         State
	target     *target
	installing *Pending // the old agent's hand-off in progress
	confirming *Pending // the new agent, waiting for its first accepted check-in
	lastWait   api.UpdateReason
	routeGone  bool // the console has no release route (logged once)
	// A response that failed release.Verify has its own backoff: what the
	// console says unsigned never drives the attempt bookkeeping.
	verifyFails int
	verifyNext  time.Time
	successLog  bool // the install task reported success (logged once)
	badStatus   bool // a status that does not validate (logged once)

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

func (u *Updater) saveLocked() {
	if u.o.Passive {
		return
	}
	if err := u.o.Paths.ensure(); err != nil {
		u.o.Log.Error("self-update: the update folder cannot be created", "err", err.Error())
		return
	}
	if err := writeJSON(u.o.Paths.State(), u.st); err != nil {
		u.o.Log.Error("self-update: state.json could not be written", "err", err.Error())
	}
}

// setLocked moves the status to state (with reason, attempt and exit code).
// Since changes only when the state, reason, target or attempt does.
func (u *Updater) setLocked(version string, state api.UpdateState, reason api.UpdateReason, attempt int, exit *int) {
	if attempt < 1 {
		attempt = 1
	}
	cur := u.st.Status
	if cur != nil && cur.TargetVersion == version && cur.State == state && cur.Reason == reason &&
		cur.Attempt == attempt && sameExit(cur.InstallExitCode, exit) {
		return
	}
	u.st.Status = &api.UpdateStatus{
		TargetVersion: version, State: state, Reason: reason, Since: u.now(), Attempt: attempt, InstallExitCode: exit,
	}
	u.st.Reported = false
	u.badStatus = false
	if state != api.UpdateWaiting {
		u.lastWait = ""
	}
	u.saveLocked()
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
	if cur == nil || cur.TargetVersion != version {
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
func (u *Updater) failLocked(version string, reason api.UpdateReason, attempt int, exit *int) {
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
		u.saveLocked()
		return
	}
	u.setLocked(version, api.UpdateFailed, reason, attempt, exit)
	u.saveLocked()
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
	defer u.mu.Unlock()
	if sent != nil && u.st.Status != nil && !u.st.Reported && sameStatus(*sent, *u.st.Status) {
		u.st.Reported = true
		u.saveLocked()
	}
	if u.confirming != nil {
		u.confirmLocked(context.Background())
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
			nextCheck = u.o.Clock().Add(u.jittered())
		}
		if ctx.Err() != nil {
			return
		}
		u.mu.Lock()
		installing, hasTarget := u.installing != nil, u.target != nil
		u.mu.Unlock()
		wait := nextCheck.Sub(u.o.Clock())
		if wait < 0 {
			wait = 0
		}
		switch {
		case installing:
			u.PollInstall(ctx)
			wait = min(wait, u.o.InstallPoll)
		case hasTarget:
			u.Advance(ctx)
			wait = min(wait, u.o.AdvanceEvery)
		}
		if !u.o.Mode.On && !installing {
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
	if !u.o.Mode.On || u.o.Passive {
		return
	}
	u.mu.Lock()
	busy := u.installing != nil || u.confirming != nil
	u.mu.Unlock()
	if busy {
		return // a hand-off is under way: nothing new is looked for
	}
	resp, ok, err := u.o.Console.GetRelease(ctx, u.o.Trust.Version)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		var ue *uplink.Error
		if errors.As(err, &ue) && ue.Status == http.StatusNotFound {
			u.mu.Lock()
			if !u.routeGone {
				u.routeGone = true
				u.o.Log.Info("self-update: the console does not offer releases (no release route)")
			}
			u.mu.Unlock()
			return
		}
		u.o.Log.Warn("self-update: release check failed; asking again at the next check", "err", err.Error())
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.routeGone = false
	if !ok {
		u.nothingNewerLocked()
		return
	}
	m, verr := release.Verify(u.o.Trust.Keys, resp.Manifest, resp.Signature)
	if verr != nil {
		u.unverifiedLocked(resp.Version, api.ReleaseFailureReason(verr), forced)
		return
	}
	u.verifyFails, u.verifyNext = 0, time.Time{}
	if forced {
		u.st.Forced = m.Version
	}
	isForced := forced || u.st.Forced == m.Version
	attempt, skip := u.attemptLocked(m.Version, isForced)
	if skip {
		return
	}
	if reason := u.firstCheckLocked(m); reason != "" {
		u.failLocked(m.Version, reason, attempt, nil)
		return
	}
	if why, refused := u.st.RolledBack[m.Version]; refused {
		// ADR 0041 decision 5: not installed again until the operator retries.
		u.target = nil
		if cur := u.st.Status; cur == nil || cur.TargetVersion != m.Version || cur.State != api.UpdateRolledBack {
			u.setLocked(m.Version, api.UpdateRolledBack, why, max(attempt-1, 1), nil)
		}
		return
	}
	art, _ := m.MSI()
	prev := u.target
	t := &target{m: m, art: art, forced: isForced}
	if prev != nil && prev.m.Version == m.Version && prev.art == art {
		t.staged, t.signed = prev.staged, prev.signed
	}
	u.target = t
	cur := u.st.Status
	if cur == nil || cur.TargetVersion != m.Version || cur.State == api.UpdateFailed ||
		cur.State == api.UpdateRolledBack || cur.State == api.UpdateUpdated {
		if cur == nil || cur.TargetVersion != m.Version {
			u.o.Log.Info("self-update: release found", "running", u.o.Trust.Version, "target", m.Version)
			u.o.Event("info", EventFound, msgFound(u.o.Trust.Version, m.Version))
		}
		u.setLocked(m.Version, api.UpdatePending, "", attempt, nil)
	}
}

// unverifiedVersion names a release in the log, the Event Log and the status
// when a response did not verify and its version is not even a release.
const unverifiedVersion = "unknown"

// unverifiedLocked handles a response that failed release.Verify. Nothing in
// it is trusted: its version is used only when it is a release X.Y.Z (else
// "unknown"), it never clears a verified target, the forced flag or the retry
// time of a verified attempt, and it is logged at most once per its own
// backoff (one hour doubling to a day; update_agent logs it again at once).
// The status says failed only when there is no other attempt to report:
// no status yet, or a failed one for the same version.
func (u *Updater) unverifiedLocked(raw string, reason api.UpdateReason, forced bool) {
	v := raw
	if !release.IsRelease(v) {
		v = unverifiedVersion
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
	u.o.Log.Warn("self-update: the release the console offers does not verify; not used", "target", v,
		"reason", string(reason), "retry_after_s", int(d/time.Second))
	u.o.Event("warning", EventFailed, msgFailed(v, reason, u.verifyFails, nil))
	if u.target != nil || v == unverifiedVersion {
		return
	}
	cur := u.st.Status
	switch {
	case cur == nil:
		u.setLocked(v, api.UpdateFailed, reason, 1, nil)
	case cur.TargetVersion == v && cur.State == api.UpdateFailed:
		u.setLocked(v, api.UpdateFailed, reason, cur.Attempt, nil)
	}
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
	switch cur.State {
	case api.UpdateUpdated, api.UpdateRolledBack, api.UpdateFailed:
		if !u.st.Reported {
			return
		}
	}
	u.st.Status, u.st.Reported, u.st.Forced, u.st.NextAttempt = nil, false, "", time.Time{}
	u.saveLocked()
}

// Advance moves the known target one step: download (idle only), verify,
// then the waiting rules, then the hand-off.
func (u *Updater) Advance(ctx context.Context) {
	if u.o.Passive {
		return
	}
	u.mu.Lock()
	t := u.target
	if u.installing != nil || u.confirming != nil {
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

// rollbackCopy finds the running version's MSI in update\current: the first
// *.msi whose ProductVersion (X.Y.Z, a fourth field ignored) is the running
// version and that passes the same Authenticode + publisher rule as a
// download. It returns the path and its SHA-256.
func (u *Updater) rollbackCopy() (string, string, error) {
	entries, err := os.ReadDir(u.o.Paths.CurrentDir())
	if err != nil {
		return "", "", errNoRollbackCopy
	}
	run, err := release.ParseVersion(u.o.Trust.Version)
	if err != nil {
		return "", "", errNoRollbackCopy
	}
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".msi") {
			continue
		}
		path := filepath.Join(u.o.Paths.CurrentDir(), e.Name())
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
			continue
		}
		sum, _, err := fileSHA256(path)
		if err != nil {
			continue
		}
		return path, sum, nil
	}
	return "", "", errNoRollbackCopy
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
// executable, pending.json, then the guard task and the install task. It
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
	for _, f := range []string{p.Confirmed(), p.InstallResult(), p.RolledBack(), p.RollbackLock()} {
		_ = removeFile(f)
	}
	// Whole seconds: the guard task's StartBoundary has no fraction, so the
	// trigger and pending.json's deadline are exactly the same instant.
	now := u.now().Truncate(time.Second)
	pend := Pending{
		From: running, To: t.m.Version, MSI: staged, MSISHA256: t.art.SHA256,
		RollbackMSI: rb, RollbackSHA256: rbSum, HandoffAt: now, Deadline: now.Add(ConfirmWindow), Attempt: attempt,
	}
	if err := writeJSON(p.Pending(), pend); err != nil {
		u.o.Log.Error("self-update: pending.json could not be written", "err", err.Error())
		u.abortHandoff(ctx, t, attempt, failReason(err))
		return false
	}
	// installing is persisted before the install task exists: the task
	// stops this service within moments of its registration.
	u.mu.Lock()
	u.installing = &pend
	u.successLog = false
	u.setLocked(t.m.Version, api.UpdateInstalling, "", attempt, nil)
	u.mu.Unlock()
	args := func(cmd string) []string { return []string{cmd, "--state-dir", u.o.StateDir} }
	if err := u.o.Tasks.Create(ctx, TaskGuard, TaskDef{
		Exe: p.GuardExe(), Args: args("update-guard"), WorkDir: p.GuardDir(), At: pend.Deadline, AtBoot: true,
		RepeatEvery: GuardRepeat,
	}); err != nil {
		u.o.Log.Error("self-update: the guard task could not be created", "err", err.Error())
		u.abortHandoff(ctx, t, attempt, api.UpdateReasonInternal)
		return false
	}
	u.o.Log.Info("self-update: handing the MSI to Windows Installer", "from", running, "to", t.m.Version, "attempt", attempt,
		"deadline", pend.Deadline.Format(time.RFC3339))
	u.o.Event("info", EventInstalling, msgInstalling(running, t.m.Version, attempt))
	if err := u.o.Tasks.Create(ctx, TaskInstall, TaskDef{
		Exe: p.GuardExe(), Args: args("update-install"), WorkDir: p.GuardDir(), AtRegistration: true,
	}); err != nil {
		u.o.Log.Error("self-update: the install task could not be created", "err", err.Error())
		u.abortHandoff(ctx, t, attempt, api.UpdateReasonInternal)
		return false
	}
	return true
}

// abortHandoff undoes a hand-off that did not reach Windows Installer.
func (u *Updater) abortHandoff(ctx context.Context, t *target, attempt int, why api.UpdateReason) {
	u.deleteTasks(ctx)
	p := u.o.Paths
	_ = removeFile(p.Pending())
	_ = emptyDir(p.GuardDir())
	u.mu.Lock()
	u.installing = nil
	if u.target == t {
		u.failLocked(t.m.Version, why, attempt, nil)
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

// PollInstall is the old agent's watch on the install task while it still
// runs: a failed msiexec (this service was never stopped, or Windows
// Installer's rollback started it again) ends the attempt as install_failed
// and lets runs start again.
func (u *Updater) PollInstall(ctx context.Context) {
	u.mu.Lock()
	pend := u.installing
	u.mu.Unlock()
	if pend == nil {
		return
	}
	var gf GuardFailedRecord
	if ok, _ := readJSON(u.o.Paths.GuardFailed(), &gf); ok && gf.Version == pend.To {
		u.guardGaveUp(ctx, gf)
		u.endInstall(ctx, pend, "", nil)
		return
	}
	var r InstallResult
	ok, err := readJSON(u.o.Paths.InstallResult(), &r)
	if err != nil {
		u.o.Log.Warn("self-update: install_result.json is unreadable", "err", err.Error())
	}
	if ok && r.Version == pend.To {
		if !installSucceeded(r.ExitCode) {
			u.endInstall(ctx, pend, api.UpdateReasonInstallFailed, &r.ExitCode)
			return
		}
		u.mu.Lock()
		if !u.successLog {
			u.successLog = true
			u.o.Log.Info("self-update: msiexec reported success; Windows Installer is replacing this agent", "exit_code", r.ExitCode)
		}
		u.mu.Unlock()
	}
	if u.now().After(pend.Deadline.Add(installGrace)) {
		u.o.Log.Error("self-update: still the old version well past the deadline, with no rollback; giving the hand-off up")
		u.endInstall(ctx, pend, api.UpdateReasonInternal, nil)
	}
}

// endInstall ends a hand-off that left this (old) agent running: both tasks
// and the staged files go, the attempt is failed, runs may start again.
func (u *Updater) endInstall(ctx context.Context, pend *Pending, why api.UpdateReason, exit *int) {
	u.deleteTasks(ctx)
	p := u.o.Paths
	_ = emptyDir(p.StagingDir())
	_ = emptyDir(p.GuardDir())
	_ = removeFile(p.InstallResult())
	_ = removeFile(p.Pending())
	u.mu.Lock()
	u.installing = nil
	u.target = nil
	if why != "" {
		u.failLocked(pend.To, why, pend.Attempt, exit)
	}
	u.mu.Unlock()
	u.o.Host.Release()
}

// guardGaveUp reports a guard that gave up after repeated rollbacks that did
// not complete (guard_failed.json): failed, with the reason it was rolling
// back for, and the normal retry backoff. The record goes; self-update stays
// usable.
func (u *Updater) guardGaveUp(_ context.Context, gf GuardFailedRecord) {
	reason := gf.Reason
	if reason != api.UpdateReasonNotConfirmed && reason != api.UpdateReasonInstallFailed {
		reason = api.UpdateReasonNotConfirmed
	}
	var exit *int
	if reason == api.UpdateReasonInstallFailed && gf.InstallExitCode != nil {
		c := *gf.InstallExitCode
		exit = &c
	}
	u.o.Log.Error("self-update: the guard could not roll the update back and gave up", "target", gf.Version,
		"reason", string(reason), "step", gf.Step, "exit_code", gf.ExitCode, "attempts", gf.Attempts)
	u.mu.Lock()
	u.failLocked(gf.Version, reason, max(gf.Attempt, 1), exit)
	u.mu.Unlock()
	_ = removeFile(u.o.Paths.GuardFailed())
}

// ---- start and confirmation --------------------------------------------

// Startup reads what an earlier process left in update\: a rollback the
// guard finished, a hand-off this (old) agent started, or one whose new
// version this is and that must confirm itself. Call it once, before the
// first heartbeat.
func (u *Updater) Startup(ctx context.Context) {
	if u == nil || u.o.Passive {
		return
	}
	p := u.o.Paths
	if err := p.ensure(); err != nil {
		u.o.Log.Error("self-update: the update folder cannot be created", "err", err.Error())
	}
	running := u.o.Trust.Version
	var rb RolledBack
	if ok, err := readJSON(p.RolledBack(), &rb); err != nil {
		u.o.Log.Error("self-update: rolled_back.json is unreadable", "err", err.Error())
	} else if ok {
		u.restoredAfterRollback(ctx, rb)
		return
	}
	var gf GuardFailedRecord
	if ok, err := readJSON(p.GuardFailed(), &gf); err != nil {
		u.o.Log.Error("self-update: guard_failed.json is unreadable", "err", err.Error())
		_ = removeFile(p.GuardFailed())
	} else if ok {
		u.guardGaveUp(ctx, gf)
		u.clearHandoff(ctx)
		return
	}
	if lockHeld(p, u.now()) {
		// A guard run is rolling back right now (it stops this service
		// first); leave its files alone.
		u.o.Log.Warn("self-update: the guard is rolling an update back")
	}
	var pend Pending
	ok, err := readJSON(p.Pending(), &pend)
	if err != nil {
		u.o.Log.Error("self-update: pending.json is unreadable; clearing the hand-off", "err", err.Error())
	}
	if !ok {
		u.mu.Lock()
		if cur := u.st.Status; cur != nil && cur.State == api.UpdateInstalling {
			// A hand-off that never wrote pending.json, or whose records
			// were removed: it did not happen.
			u.failLocked(cur.TargetVersion, api.UpdateReasonInternal, cur.Attempt, nil)
		}
		u.mu.Unlock()
		return
	}
	switch running {
	case pend.To:
		var c Confirmed
		if ok, _ := readJSON(p.Confirmed(), &c); ok && c.Version == pend.To {
			// Confirmed by an earlier start that stopped before cleaning up.
			u.mu.Lock()
			u.confirming = &pend
			u.confirmLocked(ctx)
			u.mu.Unlock()
			return
		}
		u.mu.Lock()
		u.confirming = &pend
		u.setLocked(pend.To, api.UpdateInstalling, "", pend.Attempt, nil)
		u.mu.Unlock()
		u.o.Log.Info("self-update: this is the new version; it confirms itself after its first accepted check-in",
			"from", pend.From, "deadline", pend.Deadline.Format(time.RFC3339))
	case pend.From:
		// The old agent started again during its own hand-off (a reboot,
		// or Windows Installer's rollback): hold the runs and watch for the
		// install task's result.
		u.o.Host.Hold()
		u.mu.Lock()
		u.installing = &pend
		u.setLocked(pend.To, api.UpdateInstalling, "", pend.Attempt, nil)
		u.mu.Unlock()
	default:
		u.o.Log.Warn("self-update: a hand-off record names neither this version nor its target; clearing it",
			"from", pend.From, "to", pend.To, "running", running)
		u.clearHandoff(ctx)
	}
}

// restoredAfterRollback is the previous version, put back by the guard: it
// reports rolled_back, keeps the local record so a normal check never offers
// the version again, and clears the hand-off.
func (u *Updater) restoredAfterRollback(ctx context.Context, rb RolledBack) {
	reason := rb.Reason
	if reason != api.UpdateReasonNotConfirmed && reason != api.UpdateReasonInstallFailed {
		reason = api.UpdateReasonNotConfirmed
	}
	var exit *int
	if reason == api.UpdateReasonInstallFailed && rb.InstallExitCode != nil {
		c := *rb.InstallExitCode
		exit = &c
	}
	u.mu.Lock()
	if u.st.RolledBack == nil {
		u.st.RolledBack = map[string]api.UpdateReason{}
	}
	u.st.RolledBack[rb.Version] = reason
	u.st.Forced = ""
	if release.IsRelease(rb.Version) {
		u.setLocked(rb.Version, api.UpdateRolledBack, reason, rb.Attempt, exit)
	}
	u.saveLocked()
	u.mu.Unlock()
	u.o.Log.Warn("self-update: the guard rolled the update back", "target", rb.Version, "reason", string(reason),
		"uninstall_exit_code", rb.UninstallExitCode, "reinstall_exit_code", rb.ReinstallExitCode)
	u.o.Event("warning", EventRolledBack, msgRolledBack(rb.Version, u.o.Trust.Version, reason))
	u.clearHandoff(ctx)
	_ = removeFile(u.o.Paths.RolledBack())
}

// clearHandoff removes every hand-off record and file and both tasks.
func (u *Updater) clearHandoff(ctx context.Context) {
	u.deleteTasks(ctx)
	p := u.o.Paths
	for _, f := range []string{p.Pending(), p.InstallResult(), p.Confirmed(), p.RollbackLock(), p.GuardFailed()} {
		_ = removeFile(f)
	}
	_ = emptyDir(p.StagingDir())
	_ = emptyDir(p.GuardDir())
}

// confirmLocked is the new version's confirmation (ADR 0041 decision 5):
// confirmed.json first (the guard reads it), then both tasks go, the new MSI
// becomes the rollback copy (the old copy is removed only after the new one
// is in place), and the guard copy and staging are cleared. A guard that has
// already claimed the rollback wins: then nothing is confirmed.
func (u *Updater) confirmLocked(ctx context.Context) {
	pend := u.confirming
	p := u.o.Paths
	if lockHeld(p, u.now()) {
		u.o.Log.Warn("self-update: the guard is rolling this version back; not confirming")
		return
	}
	if err := writeJSON(p.Confirmed(), Confirmed{Version: pend.To, ConfirmedAt: u.now()}); err != nil {
		u.o.Log.Error("self-update: confirmed.json could not be written; trying again at the next check-in", "err", err.Error())
		return
	}
	if lockHeld(p, u.now()) {
		// The guard claimed the rollback while this wrote: it did not see
		// the confirmation, so withdraw it and let the rollback run.
		_ = removeFile(p.Confirmed())
		u.o.Log.Warn("self-update: the guard claimed the rollback during the confirmation; not confirming")
		return
	}
	u.deleteTasks(ctx)
	if _, err := os.Stat(pend.MSI); err == nil {
		dst := filepath.Join(p.CurrentDir(), filepath.Base(pend.MSI))
		_ = removeFile(dst)
		if err := os.Rename(pend.MSI, dst); err != nil {
			u.o.Log.Warn("self-update: the new MSI could not be kept as the rollback copy; the next update needs the RMM installer once", "err", err.Error())
		} else if entries, err := os.ReadDir(p.CurrentDir()); err == nil {
			for _, e := range entries {
				if e.Name() != filepath.Base(dst) {
					_ = os.RemoveAll(filepath.Join(p.CurrentDir(), e.Name()))
				}
			}
		}
	}
	_ = emptyDir(p.StagingDir())
	_ = emptyDir(p.GuardDir())
	_ = removeFile(p.InstallResult())
	if err := removeFile(p.Pending()); err == nil {
		_ = removeFile(p.Confirmed())
	}
	u.confirming = nil
	u.st.Forced, u.st.NextAttempt = "", time.Time{}
	u.setLocked(pend.To, api.UpdateUpdated, "", pend.Attempt, nil)
	u.o.Log.Info("self-update: updated and confirmed", "from", pend.From, "to", pend.To)
	u.o.Event("info", EventUpdated, msgUpdated(pend.To))
}
