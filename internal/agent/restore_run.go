package agent

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/journal"
	"github.com/c2tech-sys/cryobackup/internal/agent/restoreplace"
	"github.com/c2tech-sys/cryobackup/internal/agent/supervisor"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// restoreRun runs restic restore for one group into target and judges it
// (ADR 0027: nothing matched is judged per restic run; errors are classified
// on the device). The command line is ADR 0027's:
//
//	restic restore --json -vv <snapshot>:/<L> --target <T> --include-file <F>
//
// (the builder renders it as "restore --json --target T --include-file F -vv
// SNAP"; it never emits --delete). It reports true when there are files to
// place or count; false when the run matched nothing (out.fatal unset) or the
// restore must stop (out.fatal set).
func (a *Agent) restoreRun(ctx context.Context, id, snap string, g restoreGroup, include, target string, out *restoreOutcome) bool {
	cmd, err := restic.Restore(restic.RestoreOptions{
		SnapshotID: snap + ":/" + g.key, Target: target, IncludeFile: include,
		Common: restic.Common{Extra: []string{"-vv"}},
	})
	if err != nil {
		a.log.Error("restore command could not be built", "restore", id, "drive", g.letter)
		out.fatal = api.RestoreResultOther
		return false
	}
	res, stopped, fatal := a.superviseRestore(ctx, id, cmd)
	exit := res.ExitCode
	out.exit = &exit
	if fatal != "" {
		out.fatal = fatal
		if stopped {
			a.restoreUnlock(id)
		}
		return false
	}
	out.runs++
	if matchedNothing(res.ExitCode, res.RestoreSummary) {
		out.nothing++
		a.log.Warn("restore run matched nothing", "restore", id, "drive", g.letter)
		return false
	}
	resticRestoreErrors(res.Counts, &out.counts)
	if res.ExitCode != 0 {
		out.resticNonZero = true
	}
	s := res.RestoreSummary
	if s == nil {
		// superviseRestore maps a run without a summary to a class; should one
		// get here, what the selection held is not known, and nothing is read
		// from the missing summary.
		out.resticUnknown = true
		a.log.Info("restore run finished", "restore", id, "drive", g.letter, "exit", res.ExitCode, "restic_summary", false)
		return true
	}
	out.resticRestored += s.FilesRestored
	out.resticItems += s.TotalFiles
	out.resticBytes += s.TotalBytes
	a.log.Info("restore run finished", "restore", id, "drive", g.letter, "exit", res.ExitCode,
		"restic_files_restored", s.FilesRestored, "restic_files_skipped", s.FilesSkipped, "restic_total_bytes", s.TotalBytes,
		"restic_bytes_restored", s.BytesRestored, "restic_bytes_skipped", s.BytesSkipped)
	return true
}

// restoreDryRun runs the same restore with --dry-run for the free-space check
// and returns total_bytes of its summary: the selection's size as restic will
// write it. It writes nothing and the target need not exist.
func (a *Agent) restoreDryRun(ctx context.Context, id, snap string, g restoreGroup, include, target string) (uint64, api.RestoreResultClass, *int) {
	cmd, err := restic.Restore(restic.RestoreOptions{
		SnapshotID: snap + ":/" + g.key, Target: target, IncludeFile: include, DryRun: true,
	})
	if err != nil {
		a.log.Error("restore size command could not be built", "restore", id, "drive", g.letter)
		return 0, api.RestoreResultOther, nil
	}
	res, stopped, fatal := a.superviseRestore(ctx, id, cmd)
	exit := res.ExitCode
	if fatal != "" {
		if stopped {
			a.restoreUnlock(id)
		}
		return 0, fatal, &exit
	}
	return res.RestoreSummary.TotalBytes, "", &exit
}

// superviseRestore runs one restic restore child under the restore watchdog
// and maps how it ended to a run-level class: cancelled (the operator),
// interrupted (the service stopping), repo_unreachable (the watchdog, or a
// repository that cannot be reached), auth (the gateway refused the login),
// guard_refused (the binary guard refused restic), other (anything else that
// left no summary). On "" the result has a restore summary. stopped reports
// that the agent stopped restic (watchdog or cancel).
func (a *Agent) superviseRestore(ctx context.Context, id string, cmd restic.Command) (res supervisor.Result, stopped bool, fatal api.RestoreResultClass) {
	spec, err := a.baseSpec(cmd)
	if err != nil {
		return res, false, api.RestoreResultOther
	}
	spec.RunLogPath = a.layout.RunLog(id) // restic's own stream: path-bearing, device-local only
	a.mu.Lock()
	if a.pol != nil {
		spec.MemoryLimitMiB = a.memoryCap(a.pol.Policy.Throttle)
	}
	a.mu.Unlock()

	wctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	bound := a.o.restoreIdle
	if bound <= 0 {
		bound = restoreIdleBound
	}
	moved := make(chan struct{}, 1)
	var lastFiles, lastBytes uint64
	spec.OnProgress = func(p supervisor.Progress) {
		_ = a.jr.Touch(context.WithoutCancel(ctx), id)
		if p.FilesDone != lastFiles || p.BytesDone != lastBytes {
			lastFiles, lastBytes = p.FilesDone, p.BytesDone
			select {
			case moved <- struct{}{}:
			default:
			}
		}
	}
	done := make(chan struct{})
	go func() {
		t := time.NewTimer(bound)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-moved:
				if !t.Stop() {
					select {
					case <-t.C:
					default:
					}
				}
				t.Reset(bound)
			case <-t.C:
				stop(errRestoreStalled)
				return
			}
		}
	}()
	res, runErr := a.runRestic(wctx, id, spec)
	close(done)
	switch {
	case runErr != nil:
		if errors.Is(runErr, supervisor.ErrCancelledBeforeStart) {
			if ctx.Err() != nil {
				return res, false, cancelClass(ctx)
			}
			return res, false, api.RestoreResultRepoUnreachable
		}
		a.log.Error("restic could not be run for the restore", "restore", id, "err", runErr.Error())
		if errors.Is(runErr, supervisor.ErrHashMismatch) || errors.Is(runErr, supervisor.ErrNotPinned) || errors.Is(runErr, supervisor.ErrVersionMismatch) {
			a.mu.Lock()
			a.resticErr = runErr
			a.mu.Unlock()
			return res, false, api.RestoreResultGuardRefused
		}
		return res, false, api.RestoreResultOther
	case ctx.Err() != nil:
		return res, true, cancelClass(ctx)
	case errors.Is(context.Cause(wctx), errRestoreStalled):
		a.log.Error("restore stopped: restic made no progress within the bound; the repository did not answer", "restore", id,
			"bound_s", int(bound/time.Second))
		return res, true, api.RestoreResultRepoUnreachable
	case res.RestoreSummary == nil && a.endedByStop(res):
		// restic.Map says interrupted or cancelled (restic's 130, or a child
		// the supervisor stopped), or any exit while the agent itself is
		// stopping: restic was stopped, the repository did not fail. Whatever
		// its stderr says (a stop can leave "context canceled" or a dropped
		// connection in it), this is interrupted (or cancelled), never
		// repo_unreachable.
		class := api.RestoreResultInterrupted
		if res.Restic.Outcome == restic.OutcomeCancelled {
			class = api.RestoreResultCancelled
		}
		a.log.Warn("restic restore was stopped", "restore", id, "exit", res.ExitCode, "result", string(class))
		return res, true, class
	case res.RestoreSummary == nil:
		class := restic.StderrClass(res.ExitError, res.Counts)
		a.log.Error("restic restore failed", "restore", id, "exit", res.ExitCode, "class", string(class))
		if res.ExitCode == 0 {
			return res, false, api.RestoreResultOther // exit 0 without a summary: an answer the agent does not understand
		}
		return res, false, fatalOfRestic(class)
	}
	return res, false, ""
}

// endedByStop reports that a restic restore which wrote no summary ended
// because it was stopped: restic.Map (the supervisor's res.Restic) says
// interrupted or cancelled, which is its reading of restic's 130 and of a
// child the supervisor stopped, or the agent was already stopping when it
// ended with any other non-zero exit. The exit-code rule is restic.Map's alone.
func (a *Agent) endedByStop(res supervisor.Result) bool {
	switch res.Restic.Outcome {
	case restic.OutcomeInterrupted, restic.OutcomeCancelled:
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopping && res.ExitCode != 0
}

// restoreUnlock runs "restic unlock" after a restic the agent stopped: a
// killed restic leaves its lock object in the repository
// (p22-spike.md:347-351), and the append-only gateway allows removing it. A
// success clears the unlock intent it was started for (the stopped restore's
// run among them when its restic had to be killed); a failure is logged and
// keeps the intent for the next start.
//
// While the agent is stopping, this runs inside the service stop, so it does
// the unlock alone: the lock check (a list and one read per lock) can take
// minutes on a slow gateway. The intent is kept whole, and the next start's
// startUnlock unlocks again and verifies. When the agent is not stopping (a
// restore cancelled while the service goes on) no start is coming, so the
// check and the clearing happen here.
func (a *Agent) restoreUnlock(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ids, _ := a.unlockIntent(ctx)
	a.mu.Lock()
	stopping := a.stopping
	a.mu.Unlock()
	if stopping && len(ids) > 0 {
		// An unlock for no entries verifies nothing (verifyUnlock).
		r, err := a.runUnlock(ctx, nil)
		if err != nil || r.exit != 0 {
			a.log.Warn("restic unlock after the stopped restore did not succeed", "restore", id, "exit", r.exit)
			return
		}
		a.log.Info("restic unlock after the stopped restore ran; the unlock intent is kept and the next agent start checks the locks it left",
			"restore", id, "runs", len(ids))
		return
	}
	r, err := a.runUnlock(ctx, ids)
	if err != nil || r.exit != 0 {
		a.log.Warn("restic unlock after the stopped restore did not succeed", "restore", id, "exit", r.exit)
		return
	}
	a.clearUnlockIntent(ctx, without(ids, r.kept))
	if len(r.kept) > 0 {
		a.log.Warn("restic unlock after the stopped restore ran but a lock of a stopped run remains; the next agent start tries again",
			"restore", id, "runs_left", len(r.kept))
		return
	}
	a.unlockSucceeded("restic unlock after the stopped restore removed stale repository locks",
		"restic unlock after the stopped restore ran and succeeded", r, "restore", id)
}

// startUnlockBackoff is the wait before each retry of the start-time unlock:
// the gateway or the network may not be up yet when the service starts after a
// power cut. Six attempts over about eight minutes, then it gives up (the
// console's lock handling and restic's own staleness rule remain).
var startUnlockBackoff = []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}

// startUnlockTimeout bounds one "restic unlock" attempt.
const startUnlockTimeout = 2 * time.Minute

// noteClosedAtStart is what the start does for one run OpenRunsOnStart closed
// because the previous process died without closing it (a power cut, a kill,
// a crash). A restore gets the Event Log 1021 the graceful path writes in
// runRestore, so an RMM watching the Event Log sees a restore that a power cut
// killed; exactly once: a run is closed once, and a restore whose 1021 the
// previous process already wrote although it could not close the run
// (journal.KVRestoreEventSent) gets none here. A backup or restore also means
// a restic child died with the process: backup and restore both take a
// repository lock, and a killed restic leaves it, so the run joins the
// persisted unlock intent that Run works off (startUnlock). A backup also gets
// the Event Log 1013 of ADR 0038, whichever of interrupted and abandoned it was
// closed as. A run closed by a graceful stop was closed by that process, not by
// this start, so it is not here.
func (a *Agent) noteClosedAtStart(ctx context.Context, r api.RunRecord) {
	switch r.Kind {
	case restic.KindRestore:
		sent, err := a.kvSetTake(ctx, journal.KVRestoreEventSent, r.ID)
		if err != nil {
			a.log.Warn("the record of restore events already written could not be read; writing the event", "restore", r.ID, "err", err.Error())
		}
		if !sent {
			a.eventLog("error", eventRestoreFailed, restoreFailedMessage(r))
		}
		a.addUnlockIntent(ctx, r.ID)
	case restic.KindBackup:
		// Interrupted or abandoned: the run was closed by this start, so this
		// start writes its one 1013 (a cancelled backup is never open here).
		a.eventLog("warning", eventBackupInterrupted, backupInterruptedMessage(r.Outcome))
		a.addUnlockIntent(ctx, r.ID)
	}
}

// startUnlock removes the stale repository locks of ids, the runs in the
// unlock intent when Run started. It runs in the background and never delays
// service start: the first attempt is at once, later ones wait out
// startUnlockBackoff (the gateway may not be reachable yet), and it ends at the
// first success, when ctx (the agent's stop context) ends, or after the last
// attempt. Only a success clears ids from the intent; a stop or a give-up
// leaves them for the next start. "restic unlock" without --remove-all
// removes stale locks only: a live lock (another device process, a running
// backup) is never removed. The log says outcome and class, and how many locks
// restic said it removed, never a path.
func (a *Agent) startUnlock(ctx context.Context, ids []string) {
	delays := a.o.startUnlockDelays
	if delays == nil {
		delays = startUnlockBackoff
	}
	run := a.o.startUnlockRun
	if run == nil {
		run = a.runStartUnlock
	}
	attempts := len(delays) + 1
	var r unlockResult
	for i := 0; i < attempts; i++ {
		if i > 0 {
			t := time.NewTimer(delays[i-1])
			select {
			case <-ctx.Done():
				t.Stop()
				a.log.Info("restic unlock at start stopped with the agent", "attempt", i)
				return
			case <-t.C:
			}
		}
		if ctx.Err() != nil {
			a.log.Info("restic unlock at start stopped with the agent", "attempt", i+1)
			return
		}
		var err error
		r, err = run(ctx, ids)
		if err == nil && r.exit == 0 && len(r.kept) == 0 {
			a.clearUnlockIntent(context.WithoutCancel(ctx), ids)
			a.unlockSucceeded("restic unlock at start removed stale repository locks", "restic unlock at start ran and succeeded",
				r, "attempt", i+1, "runs", len(ids))
			return
		}
		if err == nil && r.exit == 0 {
			// restic succeeded but a lock of a run it was meant for is still
			// there: those runs stay in the intent and are tried again.
			a.clearUnlockIntent(context.WithoutCancel(ctx), without(ids, r.kept))
			ids = r.kept
			r.class = restic.ClassLock
			if i+1 < attempts {
				a.log.Warn("restic unlock at start ran but a lock of a stopped run remains; will try again", "attempt", i+1, "runs_left", len(ids))
			}
			continue
		}
		if ctx.Err() != nil {
			a.log.Info("restic unlock at start stopped with the agent", "attempt", i+1)
			return
		}
		if err != nil {
			r.exit, r.class = -1, restic.ClassInternal
		}
		if i+1 < attempts {
			a.log.Warn("restic unlock at start did not succeed; will try again", "attempt", i+1, "exit", r.exit, "class", string(r.class))
		}
	}
	a.log.Warn("restic unlock at start gave up; a stale lock may remain until restic treats it as stale", "attempts", attempts,
		"exit", r.exit, "class", string(r.class))
}

// runStartUnlock is one start-time "restic unlock" for the intent entries ids,
// bounded by startUnlockTimeout and by ctx.
func (a *Agent) runStartUnlock(ctx context.Context, ids []string) (unlockResult, error) {
	actx, cancel := context.WithTimeout(ctx, startUnlockTimeout)
	defer cancel()
	return a.runUnlock(actx, ids)
}

// runUnlock is one "restic unlock" (never --remove-all) against the device
// repository. It reports the exit code, restic's dominant stderr class and the
// number of locks restic said it removed; err is set when restic could not be
// run at all (the binary guard, a missing binary). After an exit 0 it checks
// which of the intent entries ids still have a lock in the repository
// (verifyUnlock, unlockResult.kept). "restic unlock" takes no lock of its own,
// so it is run without a run id (runRestic).
func (a *Agent) runUnlock(ctx context.Context, ids []string) (unlockResult, error) {
	cmd, err := restic.Unlock(false, restic.Common{})
	if err != nil {
		return unlockResult{exit: -1, class: restic.ClassInternal, removed: -1}, err
	}
	spec, err := a.baseSpec(cmd)
	if err != nil {
		return unlockResult{exit: -1, class: restic.ClassInternal, removed: -1}, err
	}
	res, err := a.sup.Run(ctx, spec)
	if err != nil {
		return unlockResult{exit: -1, class: restic.ClassInternal, removed: -1}, err
	}
	r := unlockResult{exit: res.ExitCode, class: restic.StderrClass(res.ExitError, res.Counts), removed: unlockRemoved(res.Stdout)}
	if r.exit == 0 {
		r.kept = a.verifyUnlock(ctx, ids)
	}
	return r, nil
}

// ---- places on the device ---------------------------------------------------

// driveRoot is "<L>:\", the root a placement walks down from.
func (a *Agent) driveRoot(letter string) string {
	if a.o.restoreDriveRoot != nil {
		return a.o.restoreDriveRoot(letter)
	}
	return letter + `:\`
}

// stagingRoot is "<L>:\.cryobackup-restore" on the destination volume.
func (a *Agent) stagingRoot(letter string) string {
	if a.o.restoreStagingRoot != nil {
		return a.o.restoreStagingRoot(letter)
	}
	return a.driveRoot(letter) + ".cryobackup-restore"
}

// sideVolume is the system drive's letter, the volume the side folder is on.
func (a *Agent) sideVolume() string {
	sd := os.Getenv("SystemDrive")
	if len(sd) >= 1 && (sd[0] >= 'A' && sd[0] <= 'Z' || sd[0] >= 'a' && sd[0] <= 'z') {
		return strings.ToUpper(sd[:1])
	}
	return "C"
}

// sideRoot is "<SystemDrive>\CryoBackup-Restore" (ruling C2).
func (a *Agent) sideRoot() string {
	if a.o.restoreSideRoot != "" {
		return a.o.restoreSideRoot
	}
	return a.sideVolume() + `:\CryoBackup-Restore`
}

// freeBytes is the free space of the volume restic writes to: the destination
// volume, or for the side folder the volume of the side root.
func (a *Agent) freeBytes(vol string, side bool) (uint64, error) {
	if a.o.restoreFreeBytes != nil {
		return a.o.restoreFreeBytes(vol)
	}
	if side {
		return restoreplace.FreeBytes(sideParent(a.sideRoot()))
	}
	return restoreplace.FreeBytes(a.driveRoot(vol))
}

// sideParent is the folder holding the side root (which may not exist yet).
func sideParent(root string) string {
	if i := strings.LastIndexByte(root, '\\'); i > 0 {
		p := root[:i]
		if strings.HasSuffix(p, ":") {
			p += `\`
		}
		return p
	}
	return root
}

func (a *Agent) placeOptions() restoreplace.Options {
	return restoreplace.Options{LabTrustee: a.o.restoreLabTrustee}
}

func (a *Agent) restoreFetchFor() time.Duration {
	if a.o.restoreFetchFor > 0 {
		return a.o.restoreFetchFor
	}
	return restoreFetchFor
}

// errText renders a placement error for the device log. restoreplace errors
// carry no path; Windows errors are a number and a fixed text. A path error
// from the os package would carry its path, so only its inner error is kept.
func errText(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err.Error()
	}
	return err.Error()
}

// sweepRestoreStaging is the start-up sweep (ADR 0027): a staging folder left
// by a restore that was cut short is removed by the clean-up walk, after the
// root rule is applied to its root; a root that fails the rule is left alone
// and logged. The run itself was closed as interrupted by OpenRunsOnStart.
// Then sweepInterruptedSide removes the side folders of restores that did not succeed.
func (a *Agent) sweepRestoreStaging(ctx context.Context) {
	defer a.sweepInterruptedSide(ctx)
	letters := restoreplace.FixedDrives()
	if a.o.restoreSweepLetters != nil {
		letters = a.o.restoreSweepLetters()
	}
	for _, l := range letters {
		root, err := restoreplace.VerifyRoot(a.stagingRoot(l), a.placeOptions())
		if errors.Is(err, restoreplace.ErrNotExist) || errors.Is(err, restoreplace.ErrUnsupported) {
			continue
		}
		if err != nil {
			a.rootRefused("sweep", "staging", l, err)
			continue
		}
		names, err := root.Children()
		if err != nil {
			a.log.Warn("restore staging root could not be listed at start", "drive", l, "err", errText(err))
			root.Close()
			continue
		}
		for _, n := range names {
			links, err := a.removeUnderRoot(root, n)
			if err != nil {
				a.log.Error("a staging folder left by an interrupted restore could not be removed", "drive", l, "err", errText(err))
				a.eventLog("error", eventRestoreFailed, "a staging folder left by an interrupted restore could not be removed at start")
				continue
			}
			a.log.Warn("removed a staging folder left by an interrupted restore", "drive", l, "links_deleted", links, "folder", safeID(n))
		}
		root.Close()
	}
}

// sweepInterruptedSide removes, at start, the side folder of every restore
// that ended interrupted or with another non-success outcome (sweepSide;
// foreman rulings of 2026-11-25): such a folder may hold files that
// never got their inherit reset and owner change, and the operator is told to
// run the restore again.
// The side root must pass the root rule (a root that fails it is left alone
// and logged); each <restore id> folder is removed with the clean-up walk only
// when the journal holds a restore run of that id whose outcome sweepSide
// accepts. A successful or partial side restore's folder, or a folder the
// journal does not know, is never touched.
func (a *Agent) sweepInterruptedSide(ctx context.Context) {
	root, err := restoreplace.VerifyRoot(a.sideRoot(), a.placeOptions())
	if errors.Is(err, restoreplace.ErrNotExist) || errors.Is(err, restoreplace.ErrUnsupported) {
		return
	}
	if err != nil {
		a.rootRefused("sweep", "side", a.sideVolume(), err)
		return
	}
	defer root.Close()
	names, err := root.Children()
	if err != nil {
		a.log.Warn("restore side root could not be listed at start", "err", errText(err))
		return
	}
	for _, n := range names {
		if safeID(n) != n {
			continue
		}
		row, ok, err := a.jr.Run(ctx, n)
		if err != nil || !ok || row.Kind != restic.KindRestore || !sweepSide(row.Outcome) {
			continue
		}
		links, err := a.removeUnderRoot(root, n)
		if err != nil {
			a.log.Error("the side folder of a restore that did not succeed could not be removed", "restore", n, "err", errText(err))
			a.eventLog("error", eventRestoreFailed, "the side folder of a restore that did not succeed could not be removed at start")
			continue
		}
		a.log.Warn("removed the side folder of a restore that did not succeed; run the restore again", "restore", n, "links_deleted", links)
	}
}

// removeUnderRoot removes the entry name below a held root with the clean-up
// walk, relative to the root's handle, under the agent's privileges (fix
// batch 2, L1).
func (a *Agent) removeUnderRoot(root *restoreplace.Root, name string) (int, error) {
	var links int
	err := restoreplace.WithPrivileges(func() error {
		var err error
		links, err = root.RemoveChild(name)
		return err
	})
	return links, err
}

// sweepSide reports whether the start-up sweep removes the side folder of a
// restore run closed with outcome: every closed outcome but success and
// partial (foreman ruling, 2026-11-25). A partial side restore kept its
// folder only because every reset completed (removeSide); any other
// non-success one had its folder removed before its run was closed, so a
// folder still there is one that removal failed on, or one a crash or stop
// cut short (interrupted).
func sweepSide(o restic.Outcome) bool {
	switch o {
	case "", restic.OutcomeSuccess, restic.OutcomePartial:
		return false
	}
	return true
}

// safeID returns n when it looks like a restore id (a ULID), else "?": a
// folder name in the staging root is logged only when it is one of the
// agent's own.
func safeID(n string) string {
	if len(n) != 26 {
		return "?"
	}
	for i := 0; i < len(n); i++ {
		if c := n[i]; !(c >= '0' && c <= '9' || c >= 'A' && c <= 'Z') {
			return "?"
		}
	}
	return n
}
