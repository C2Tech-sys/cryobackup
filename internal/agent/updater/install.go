package updater

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// The two subcommands the scheduled tasks run from the guard copy of the old
// agent executable: "update-install" and "update-guard". Neither is a child
// of the service, neither is in its job object, and neither depends on the
// new build (ADR 0041 decisions 1 and 5).

// Time limits of the msiexec calls (each also writes a verbose log).
const (
	DefaultMsiexecTimeout = 20 * time.Minute
	defaultBusyRetries    = 10
	defaultBusyWait       = 30 * time.Second
	serviceStopTimeout    = 2 * time.Minute
	serviceStartTimeout   = 2 * time.Minute
	// maxGuardAttempts bounds the guard's retries of a rollback that fails
	// (one per run of the guard task: every GuardRepeat and at boot). After
	// that it gives up: the record ends in guard_failed for the agent to report,
	// the lock is released and the tasks go, so a broken device is not
	// reinstalled for ever and self-update stays usable. The Event Log says so.
	maxGuardAttempts = 3
	// maxEarlyWait: a guard run that comes this close before the deadline
	// (a trigger rounded to the second, a clock step) waits it out instead
	// of ending; one further out ends as not_yet and the repetition or the
	// next boot runs it again.
	maxEarlyWait = 2 * time.Minute
)

// ServiceControl stops and starts the agent's service for the guard.
type ServiceControl interface {
	Stop(ctx context.Context) error
	Start(ctx context.Context) error
}

// InstallOptions configures RunInstall and RunGuard.
type InstallOptions struct {
	Paths   Paths
	Runner  Runner
	Tasks   Tasks
	Service ServiceControl
	// Msiexec is msiexec.exe; empty means <system folder>\msiexec.exe.
	Msiexec string
	Clock   func() time.Time
	Log     *slog.Logger
	Event   func(level string, id uint32, msg string)

	// Test settings; zero means the production value.
	MsiexecTimeout time.Duration
	BusyRetries    int
	BusyWait       time.Duration
	// Sleep waits d or until ctx ends; nil = a real timer.
	Sleep func(ctx context.Context, d time.Duration) error
	// LockWait bounds the wait for the hand-off lock; zero means lockWait.
	LockWait time.Duration
}

func (o *InstallOptions) defaults() {
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Event == nil {
		o.Event = func(string, uint32, string) {}
	}
	if o.Msiexec == "" {
		o.Msiexec = filepath.Join(systemDir(), "msiexec.exe")
	}
	if o.MsiexecTimeout <= 0 {
		o.MsiexecTimeout = DefaultMsiexecTimeout
	}
	if o.BusyRetries <= 0 {
		o.BusyRetries = defaultBusyRetries
	}
	if o.BusyWait <= 0 {
		o.BusyWait = defaultBusyWait
	}
	if o.LockWait <= 0 {
		o.LockWait = lockWait
	}
	if o.Sleep == nil {
		o.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
}

// msiexec runs one msiexec call with its time limit; another installation
// in progress (1618) is waited out a bounded number of times. -1 means it
// could not run or ran out of time.
func (o InstallOptions) msiexec(ctx context.Context, args ...string) int {
	for i := 0; ; i++ {
		code, err := o.Runner.Run(ctx, o.MsiexecTimeout, o.Msiexec, args...)
		if err != nil {
			o.Log.Error("msiexec could not complete", "err", err.Error())
			return -1
		}
		if code != exitInstallBusy || i >= o.BusyRetries {
			return code
		}
		o.Log.Info("another installation is in progress; waiting", "wait_s", int(o.BusyWait/time.Second))
		if o.Sleep(ctx, o.BusyWait) != nil {
			return -1
		}
	}
}

// lockWait bounds how long a task waits for the hand-off lock (the other
// actors hold it for a read and a write, the guard for its rollback).
const lockWait = 5 * time.Minute

// RunInstall is "update-install --handoff <id>": msiexec /i of the staged
// MSI, quiet, no restart, verbose log, then the result into the record:
// installing -> installed, or install_failed with the exit code. Nothing to do
// unless the record is the hand-off id in phase installing. The staged MSI is
// checked against the record's hash before it is handed over.
func RunInstall(ctx context.Context, o InstallOptions, id string) error {
	o.defaults()
	p := o.Paths
	h, ok, err := p.readHandoff()
	if err != nil {
		return err
	}
	if !ok || h.ID != id || h.Phase != PhaseInstalling {
		o.Log.Info("update-install: this hand-off is not waiting for its install; nothing to do")
		return nil
	}
	code := -1
	if sum, _, err := fileSHA256(h.MSI); err != nil || sum != h.MSISHA256 {
		o.Log.Error("update-install: the staged MSI does not match the hand-off record; not installing", "to", h.To)
	} else {
		o.Log.Info("update-install: msiexec /i", "from", h.From, "to", h.To)
		code = o.msiexec(ctx, "/i", h.MSI, "/qn", "/norestart", "/l*v", p.installLog(h.To))
	}
	o.Log.Info("update-install: msiexec returned", "exit_code", code)
	lctx, cancel := context.WithTimeout(ctx, o.LockWait)
	defer cancel()
	// The new version may have confirmed itself already (Windows Installer
	// starts the service before msiexec returns), or the guard taken over:
	// then the record is not in installing any more and stays as it is.
	_, _, err = p.transition(lctx, id, []Phase{PhaseInstalling}, o.Clock(), func(r *Handoff) error {
		c := code
		r.InstallExitCode = &c
		if installSucceeded(code) {
			r.Phase = PhaseInstalled
		} else {
			r.Phase, r.Reason = PhaseInstallFailed, api.UpdateReasonInstallFailed
		}
		return nil
	})
	if errors.Is(err, errNoMatch) {
		return nil
	}
	return err
}

// GuardOutcome is what one guard run did.
type GuardOutcome string

// Guard outcomes.
const (
	GuardNothing    GuardOutcome = "nothing_to_do" // no hand-off with this id, or it has ended
	GuardConfirmed  GuardOutcome = "confirmed"     // the new version confirmed itself
	GuardEarly      GuardOutcome = "not_yet"       // the deadline has not passed (the boot trigger)
	GuardRolledBack GuardOutcome = "rolled_back"
	GuardFailed     GuardOutcome = "failed" // the rollback did not complete; the next run tries again
	GuardGaveUp     GuardOutcome = "gave_up"
)

// RunGuard is "update-guard --handoff <id>" (ADR 0041 decision 5). Past the
// deadline, with the record still this id in installing, installed,
// install_failed or rolling_back, it rolls back holding the hand-off lock
// throughout: rolling_back first, then stop the service, remove the new
// version (msiexec /x of the staged MSI), install the rollback copy (msiexec
// /i, no token: the device's state is kept), start the service, and
// rolled_back with the reason. A rollback that fails stays rolling_back for
// the next run (every GuardRepeat and at boot); the maxGuardAttempts-th
// failure ends in guard_failed. Both tasks are deleted when it ends. Every
// msiexec call has a time limit and a log file.
func RunGuard(ctx context.Context, o InstallOptions, id string) (GuardOutcome, error) {
	o.defaults()
	p := o.Paths
	h, ok, err := p.readHandoff()
	if err != nil {
		return GuardFailed, err
	}
	if !ok {
		o.Log.Info("update-guard: no hand-off; removing the tasks")
		deleteTasks(ctx, o)
		return GuardNothing, nil
	}
	if h.ID != id {
		// A task of an earlier hand-off: the record belongs to another one.
		o.Log.Info("update-guard: the hand-off record is another hand-off's; nothing to do")
		return GuardNothing, nil
	}
	switch {
	case h.Phase == PhaseConfirmed:
		return GuardConfirmed, nil
	case !slices.Contains(phasesGuard, h.Phase):
		return GuardNothing, nil // ended: the agent reports it
	}
	if now := o.Clock().UTC(); now.Before(h.Deadline) {
		left := h.Deadline.Sub(now)
		if left > maxEarlyWait {
			o.Log.Info("update-guard: the deadline has not passed", "deadline", h.Deadline.Format(time.RFC3339))
			return GuardEarly, nil
		}
		// A run just before the deadline waits for it; what it does after
		// the wait is decided on the record as it is then (below, under the
		// lock), never on the one read before the wait.
		if err := o.Sleep(ctx, left); err != nil {
			return GuardEarly, nil
		}
	}
	lctx, cancel := context.WithTimeout(ctx, o.LockWait)
	defer cancel()
	out := GuardNothing
	var gerr error
	err = p.withLock(lctx, func() error {
		h, ok, err := p.readHandoff()
		if err != nil {
			return err
		}
		now := o.Clock().UTC()
		switch {
		case !ok || h.ID != id:
			return nil
		case h.Phase == PhaseConfirmed:
			out = GuardConfirmed
			return nil
		case !slices.Contains(phasesGuard, h.Phase):
			return nil
		case now.Before(h.Deadline):
			out = GuardEarly
			return nil
		}
		if h.Phase != PhaseRollingBack {
			h.Reason = api.UpdateReasonNotConfirmed
			if h.Phase == PhaseInstallFailed {
				h.Reason = api.UpdateReasonInstallFailed
			}
		}
		h.Phase = PhaseRollingBack
		h.GuardAttempts++
		h.UpdatedAt = now
		if err := writeJSON(p.Handoff(), h); err != nil {
			return err
		}
		out, gerr = rollBack(ctx, o, &h)
		h.UpdatedAt = o.Clock().UTC()
		if h.Phase == PhaseRolledBack {
			// From here on no guard comes back: a power cut must find the
			// restored version on the disk, its service included.
			if err := o.Tasks.PersistInstall(); err != nil {
				o.Log.Warn("update-guard: the restored version could not be flushed to the disk", "err", err.Error())
			}
		}
		// Persist first, then act: the outcome is written (a short retry
		// for a rename that a scanner holds up) before the tasks go. If it
		// cannot be written, the tasks and rolling_back stay and the next
		// run finishes the job.
		if err := writeRetry(p.Handoff(), h); err != nil {
			o.Log.Error("update-guard: the outcome could not be written; the next run finishes", "err", err.Error())
			return err
		}
		switch h.Phase {
		case PhaseRolledBack:
			deleteTasks(ctx, o)
			o.Log.Warn("update-guard: rolled back", "removed", h.To, "restored", h.From, "reason", string(h.Reason))
			o.Event("warning", EventRolledBack, msgRolledBack(h.To, h.From, h.Reason))
		case PhaseGuardFailed:
			deleteTasks(ctx, o)
			o.Log.Error("update-guard: gave up after repeated failures; the agent reports it, the tasks are removed")
		}
		return nil
	})
	if err != nil {
		return GuardFailed, err
	}
	return out, gerr
}

// rollBack runs the rollback for h (phase rolling_back, the lock held) and
// sets its outcome on h: rolled_back, still rolling_back after a failure, or
// guard_failed at the last attempt. It deletes nothing: the caller writes the
// outcome first and then removes the tasks.
func rollBack(ctx context.Context, o InstallOptions, h *Handoff) (GuardOutcome, error) {
	p := o.Paths
	fail := func(step string, code int) (GuardOutcome, error) {
		o.Log.Error("update-guard: the rollback failed", "step", step, "exit_code", code, "attempt", h.GuardAttempts)
		o.Event("error", EventGuardFailed, msgGuardFailed(h.To, h.From, step, code))
		h.GuardStep, h.GuardExitCode = step, code
		if h.GuardAttempts < maxGuardAttempts {
			return GuardFailed, errors.New("update-guard: rollback failed at " + step)
		}
		h.Phase = PhaseGuardFailed
		return GuardGaveUp, errors.New("update-guard: gave up; rollback failed at " + step)
	}
	if sum, _, err := fileSHA256(h.RollbackMSI); err != nil || sum != h.RollbackSHA256 {
		return fail("rollback copy check", -1)
	}
	o.Log.Info("update-guard: rolling back", "from", h.To, "to", h.From, "reason", string(h.Reason))
	sctx, cancel := context.WithTimeout(ctx, serviceStopTimeout)
	if err := o.Service.Stop(sctx); err != nil {
		o.Log.Warn("update-guard: the service did not stop; Windows Installer stops it", "err", err.Error())
	}
	cancel()
	x := o.msiexec(ctx, "/x", h.MSI, "/qn", "/norestart", "/l*v", p.uninstallLog(h.To))
	h.UninstallExitCode = &x
	switch x {
	case 0, exitSuccessRebootRequired, exitRebootInitiated, exitUnknownProduct:
	default:
		return fail("uninstall", x)
	}
	i := o.msiexec(ctx, "/i", h.RollbackMSI, "/qn", "/norestart", "/l*v", p.reinstallLog(h.From))
	h.ReinstallExitCode = &i
	if !installSucceeded(i) && i != exitRebootInitiated {
		return fail("reinstall", i)
	}
	sctx, cancel = context.WithTimeout(ctx, serviceStartTimeout)
	if err := o.Service.Start(sctx); err != nil {
		o.Log.Warn("update-guard: the service could not be started after the reinstall", "err", err.Error())
	}
	cancel()
	h.Phase = PhaseRolledBack
	return GuardRolledBack, nil
}

// writeRetry writes a record (writeJSON already retries a failed rename).
func writeRetry(path string, v any) error { return writeJSON(path, v) }

func deleteTasks(ctx context.Context, o InstallOptions) {
	for _, name := range []string{TaskInstall, TaskGuard} {
		if err := o.Tasks.Delete(ctx, name); err != nil {
			o.Log.Warn("a scheduled task could not be deleted", "task", name, "err", err.Error())
		}
	}
}

// maxTaskLog is where logs\update-tasks.log starts again.
const maxTaskLog = 1 << 20

// OpenLog opens logs\update-tasks.log, the device-local log of the two task
// subcommands (the service's agent.log is the service's own). Lines carry
// versions and exit codes; the msiexec logs beside it carry product paths.
func OpenLog(p Paths) (*slog.Logger, func(), error) {
	if err := os.MkdirAll(p.Layout.LogsDir(), 0o700); err != nil {
		return nil, nil, err
	}
	path := filepath.Join(p.Layout.LogsDir(), "update-tasks.log")
	flags := os.O_CREATE | os.O_APPEND | os.O_WRONLY
	if st, err := os.Stat(path); err == nil && st.Size() > maxTaskLog {
		flags |= os.O_TRUNC // a few lines per update; a file this large is not worth keeping
	}
	f, err := os.OpenFile(path, flags, 0o600) //nolint:gosec // fixed name under the protected state directory
	if err != nil {
		return nil, nil, err
	}
	return slog.New(slog.NewTextHandler(f, nil)), func() { _ = f.Close() }, nil
}
