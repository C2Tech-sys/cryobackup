package updater

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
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
	// that it gives up: guard_failed.json records the outcome for the agent,
	// the claim is released and the tasks go, so a broken device is not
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

// RunInstall is "update-install": msiexec /i of the staged MSI, quiet, no
// restart, verbose log, then its exit code in update\install_result.json for
// the old agent (if msiexec failed and it still runs) and the guard. Nothing
// to do without pending.json. The staged MSI is checked against the hash
// pending.json names before it is handed over.
func RunInstall(ctx context.Context, o InstallOptions) error {
	o.defaults()
	p := o.Paths
	var pend Pending
	ok, err := readJSON(p.Pending(), &pend)
	if err != nil {
		return err
	}
	if !ok {
		o.Log.Info("update-install: no hand-off pending; nothing to do")
		return nil
	}
	code := -1
	if sum, _, err := fileSHA256(pend.MSI); err != nil || sum != pend.MSISHA256 {
		o.Log.Error("update-install: the staged MSI does not match the hand-off record; not installing", "to", pend.To)
	} else {
		o.Log.Info("update-install: msiexec /i", "from", pend.From, "to", pend.To)
		code = o.msiexec(ctx, "/i", pend.MSI, "/qn", "/norestart", "/l*v", p.installLog(pend.To))
	}
	o.Log.Info("update-install: msiexec returned", "exit_code", code)
	return writeJSON(p.InstallResult(), InstallResult{Version: pend.To, ExitCode: code, FinishedAt: o.Clock().UTC()})
}

// GuardOutcome is what one guard run did.
type GuardOutcome string

// Guard outcomes.
const (
	GuardNothing    GuardOutcome = "nothing_to_do" // no hand-off, or already rolled back
	GuardConfirmed  GuardOutcome = "confirmed"     // the new version confirmed itself
	GuardEarly      GuardOutcome = "not_yet"       // the deadline has not passed (the boot trigger)
	GuardRolledBack GuardOutcome = "rolled_back"
	GuardFailed     GuardOutcome = "failed" // the rollback did not complete; retried at the next boot
)

// RunGuard is "update-guard" (ADR 0041 decision 5). With a hand-off pending,
// no confirmation and the deadline passed, it rolls back: claim the rollback
// (rollback.lock), stop the service, remove the new version (msiexec /x of the
// staged MSI), install the rollback copy (msiexec /i, no token: the device's
// state in the state directory is kept), start the service, write
// rolled_back.json and delete both tasks. Every msiexec call has a time limit
// and a log file.
func RunGuard(ctx context.Context, o InstallOptions) (GuardOutcome, error) {
	o.defaults()
	p := o.Paths
	var pend Pending
	ok, err := readJSON(p.Pending(), &pend)
	if err != nil {
		return GuardFailed, err
	}
	if !ok {
		o.Log.Info("update-guard: no hand-off pending; removing the tasks")
		deleteTasks(ctx, o)
		return GuardNothing, nil
	}
	var done RolledBack
	if ok, _ := readJSON(p.RolledBack(), &done); ok && done.Version == pend.To {
		deleteTasks(ctx, o)
		return GuardNothing, nil
	}
	var gaveUp GuardFailedRecord
	if ok, _ := readJSON(p.GuardFailed(), &gaveUp); ok && gaveUp.Version == pend.To {
		deleteTasks(ctx, o)
		return GuardNothing, nil
	}
	if confirmed(p, pend.To) {
		o.Log.Info("update-guard: the new version confirmed itself", "to", pend.To)
		return GuardConfirmed, nil
	}
	now := o.Clock().UTC()
	if now.Before(pend.Deadline) {
		left := pend.Deadline.Sub(now)
		if left > maxEarlyWait {
			o.Log.Info("update-guard: the deadline has not passed", "deadline", pend.Deadline.Format(time.RFC3339))
			return GuardEarly, nil
		}
		// A run just before the deadline waits for it: ending here would
		// leave the rollback to the next repetition at best.
		if err := o.Sleep(ctx, left); err != nil {
			return GuardEarly, nil
		}
		if confirmed(p, pend.To) {
			return GuardConfirmed, nil
		}
		now = o.Clock().UTC()
	}
	reason := api.UpdateReasonNotConfirmed
	var instExit *int
	var res InstallResult
	if ok, _ := readJSON(p.InstallResult(), &res); ok && res.Version == pend.To && !installSucceeded(res.ExitCode) {
		reason = api.UpdateReasonInstallFailed
		c := res.ExitCode
		instExit = &c
	}
	// Claim the rollback before anything changes, then look for a
	// confirmation once more: a confirmation written before the claim wins.
	var lock rollbackLock
	_, _ = readJSON(p.RollbackLock(), &lock)
	lock.At, lock.Attempts = now, lock.Attempts+1
	if err := writeJSON(p.RollbackLock(), lock); err != nil {
		return GuardFailed, err
	}
	if confirmed(p, pend.To) {
		_ = removeFile(p.RollbackLock())
		return GuardConfirmed, nil
	}
	fail := func(step string, code int) (GuardOutcome, error) {
		o.Log.Error("update-guard: the rollback failed", "step", step, "exit_code", code, "attempt", lock.Attempts)
		o.Event("error", EventGuardFailed, msgGuardFailed(pend.To, pend.From, step, code))
		if lock.Attempts >= maxGuardAttempts {
			// Give up with a record the agent reads at its next start (and
			// the running one at its next poll): failed with the reason,
			// the claim released, self-update usable again.
			o.Log.Error("update-guard: giving up after repeated failures; the outcome is left for the agent and the tasks are removed")
			rec := GuardFailedRecord{
				Version: pend.To, From: pend.From, Reason: reason, InstallExitCode: instExit,
				Step: step, ExitCode: code, Attempts: lock.Attempts, Attempt: pend.Attempt, At: o.Clock().UTC(),
			}
			if err := writeJSON(p.GuardFailed(), rec); err != nil {
				o.Log.Error("update-guard: guard_failed.json could not be written", "err", err.Error())
			}
			_ = removeFile(p.RollbackLock())
			deleteTasks(ctx, o)
		}
		return GuardFailed, errors.New("update-guard: rollback failed at " + step)
	}
	if sum, _, err := fileSHA256(pend.RollbackMSI); err != nil || sum != pend.RollbackSHA256 {
		return fail("rollback copy check", -1)
	}
	o.Log.Info("update-guard: rolling back", "from", pend.To, "to", pend.From, "reason", string(reason))
	sctx, cancel := context.WithTimeout(ctx, serviceStopTimeout)
	if err := o.Service.Stop(sctx); err != nil {
		o.Log.Warn("update-guard: the service did not stop; Windows Installer stops it", "err", err.Error())
	}
	cancel()
	x := o.msiexec(ctx, "/x", pend.MSI, "/qn", "/norestart", "/l*v", p.uninstallLog(pend.To))
	switch x {
	case 0, exitSuccessRebootRequired, exitRebootInitiated, exitUnknownProduct:
	default:
		return fail("uninstall", x)
	}
	i := o.msiexec(ctx, "/i", pend.RollbackMSI, "/qn", "/norestart", "/l*v", p.reinstallLog(pend.From))
	if !installSucceeded(i) && i != exitRebootInitiated {
		return fail("reinstall", i)
	}
	sctx, cancel = context.WithTimeout(ctx, serviceStartTimeout)
	if err := o.Service.Start(sctx); err != nil {
		o.Log.Warn("update-guard: the service could not be started after the reinstall", "err", err.Error())
	}
	cancel()
	rb := RolledBack{
		Version: pend.To, From: pend.From, Reason: reason, InstallExitCode: instExit,
		UninstallExitCode: x, ReinstallExitCode: i, Attempt: pend.Attempt, At: o.Clock().UTC(),
	}
	if err := writeJSON(p.RolledBack(), rb); err != nil {
		return GuardFailed, err
	}
	deleteTasks(ctx, o)
	_ = removeFile(p.RollbackLock())
	o.Log.Warn("update-guard: rolled back", "removed", pend.To, "restored", pend.From, "reason", string(reason))
	o.Event("warning", EventRolledBack, msgRolledBack(pend.To, pend.From, reason))
	return GuardRolledBack, nil
}

func confirmed(p Paths, version string) bool {
	var c Confirmed
	ok, _ := readJSON(p.Confirmed(), &c)
	return ok && c.Version == version
}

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
