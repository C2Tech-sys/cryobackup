package agent

import (
	"context"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/commands"
	"github.com/c2tech-sys/cryobackup/internal/agent/scheduler"
	"github.com/c2tech-sys/cryobackup/internal/agent/updater"
	"github.com/c2tech-sys/cryobackup/internal/buildinfo"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// Self-update wiring (ADR 0041, internal/agent/updater). The updater owns its
// state machine and its files under update\; this file gives it the agent's
// view of the world (idle, the next backup, the update window), the hold that
// keeps new runs from starting once it decides to install, and the hooks into
// the heartbeat, the policy and the update_agent command.

// updateTrust is the build's self-update stamp (a variable for the tests).
var updateTrust = func() (updater.Trust, updater.Mode) {
	return updater.Evaluate(buildinfo.Version, buildinfo.ReleaseKeys, buildinfo.Publisher)
}

// updateDeps are the platform pieces of the updater. Production leaves them
// nil (the real WinVerifyTrust, msi.dll, schtasks and RtlGetVersion); the
// tests of this package replace them through Options.updateDeps.
type updateDeps struct {
	auth       updater.Authenticode
	msiVersion func(path string) (string, error)
	tasks      updater.Tasks
	osBuild    func() int
	executable func() (string, error)
	checkEvery time.Duration
	advance    time.Duration
	poll       time.Duration
	trust      func() (updater.Trust, updater.Mode)
	// unprotectedOK lets a test hand off from an unverified state directory.
	unprotectedOK bool
}

// newUpdater builds the updater (New, after the uplink). Self-update off is
// said once: at INFO for a build that is meant to be upgraded by its RMM, as a
// warning in agent.log and the Event Log (1037) for a misbuilt one.
func (a *Agent) newUpdater() *updater.Updater {
	d := updateDeps{}
	if a.o.updateDeps != nil {
		d = *a.o.updateDeps
	}
	trustFn := updateTrust
	if d.trust != nil {
		trustFn = d.trust
	}
	trust, mode := trustFn()
	if !a.o.OneShot {
		switch mode.Level {
		case "info":
			a.log.Info(mode.Message)
		case "warning":
			a.log.Warn(mode.Message)
			a.eventLog("warning", updater.EventOff, mode.Message)
		}
	}
	paths := updater.Paths{Layout: a.layout}
	if d.auth == nil {
		d.auth = updater.WinTrust{}
	}
	if d.tasks == nil {
		d.tasks = updater.SchTasks{Runner: updater.ExecRunner{}, XMLPath: paths.TaskXML}
	}
	return updater.New(updater.Options{
		Paths: paths, StateDir: a.layout.Root, Trust: trust, Mode: mode, Passive: a.o.OneShot,
		Console: a.up, Host: updateHost{a}, Auth: d.auth, MSIVersion: d.msiVersion, Tasks: d.tasks,
		OSBuild: d.osBuild, Executable: d.executable, Protected: a.stateProtected,
		Clock: a.clock, Log: a.log, Event: a.eventLog,
		CheckEvery: d.checkEvery, AdvanceEvery: d.advance, InstallPoll: d.poll,
	})
}

// cmdUpdateAgent is the update_agent handler: check now, ignoring the update
// window; the outcome travels in the heartbeat.
func (a *Agent) cmdUpdateAgent(_ context.Context, version string) (bool, string) {
	if err := a.upd.RequestCheck(version); err != nil {
		a.log.Warn("update_agent refused: self-update is off on this agent")
		return false, commands.ReasonSelfUpdateOff
	}
	// The command's text is the console's claim: only a release X.Y.Z is
	// logged as it is.
	shown := "unknown"
	if release.IsRelease(version) {
		shown = version
	}
	a.log.Info("update_agent: checking for the release now", "version", shown)
	return true, ""
}

// updateHost is the agent as the updater sees it.
type updateHost struct{ a *Agent }

// Idle: no backup, restore (accepted or running) or forget (part of a backup
// run) is active, and the agent is not stopping.
func (h updateHost) Idle() bool {
	a := h.a
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running == nil && a.restoring == nil && !a.stopping
}

// BackupDueWithin asks the scheduler's own rules whether a backup starts
// within d: the plan for now as it stands, then the plan, with nothing
// running, at every minute up to now + d (and at each NextCheck the planner
// names in between). A start, or a slot waiting out its jitter, at any of
// them is a backup due within d. No policy, or an agent that is refused
// backups, has none due.
//
// While the journal fails the answer is yes (ADR 0042), so nothing is installed:
// the restart would find a damaged journal and refuse to start. It is also true:
// the backup that shows whether the journal works again comes first. On the wire
// the update waits with reason before_backup.
func (h updateHost) BackupDueWithin(now time.Time, d time.Duration) bool {
	in, ok := h.a.plannerInput(context.Background(), now) // reads the journal
	if h.a.journalBad() {
		return true
	}
	if !ok {
		return false
	}
	return backupDueWithin(in, now, d)
}

// dueStep is the widest step backupDueWithin takes between plans: the
// scheduler's tick, so no start between two plans is missed.
const dueStep = time.Minute

// backupDueWithin is BackupDueWithin on a planner input (pure).
func backupDueWithin(in scheduler.Input, now time.Time, d time.Duration) bool {
	due := func(out scheduler.Output) bool {
		return out.Action == scheduler.ActionStart || out.Reason == scheduler.ReasonJitter
	}
	if due(scheduler.Plan(in)) {
		return true
	}
	in.Running, in.ForceNow = false, false
	end := now.Add(d)
	for t := now; ; {
		in.Now = t.In(time.Local)
		out := scheduler.Plan(in)
		if due(out) {
			return true
		}
		if !t.Before(end) {
			return false
		}
		next := t.Add(dueStep)
		if nc := out.NextCheck; nc.After(t) && nc.Before(next) {
			next = nc
		}
		if next.After(end) {
			next = end
		}
		t = next
	}
}

// InUpdateWindow evaluates the policy's update window on device-local time.
// Without a policy there is no window ("any time", the default).
func (h updateHost) InUpdateWindow(now time.Time) bool {
	a := h.a
	a.mu.Lock()
	pol := a.pol
	a.mu.Unlock()
	if pol == nil {
		return true
	}
	return pol.Policy.Schedule.InUpdateWindow(now.In(time.Local))
}

// Hold sets the update hold when nothing runs: from here no backup or restore
// starts until Release (the hand-off is done or has failed).
func (h updateHost) Hold() bool {
	a := h.a
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running != nil || a.restoring != nil || a.stopping {
		return false
	}
	a.updateHold = true
	return true
}

// Release lifts the hold and lets the scheduler look again.
func (h updateHost) Release() {
	a := h.a
	a.mu.Lock()
	was := a.updateHold
	a.updateHold = false
	a.mu.Unlock()
	if was && a.sched != nil {
		a.sched.Notify(scheduler.TriggerPolicyChange)
	}
}

// stateProtected: the state directory was verified at start and has not
// changed since (the hand-off runs a file from it as SYSTEM).
func (a *Agent) stateProtected() bool {
	if a.o.updateDeps != nil && a.o.updateDeps.unprotectedOK {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stateVerified && a.stateErr == nil
}
