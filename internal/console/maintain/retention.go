package maintain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/policy"
	"github.com/c2tech-sys/cryobackup/internal/restic"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// Device retention (architecture §7.3 steps 0, 2-7 and 9; ADR 0034, which
// supersedes ADR 0026 ruling C7). For every device whose forget, prune or check
// is due (maintenance_schedule.next_*_after NULL or past) the retention step
// runs, serialised and holding one restic slot for the device's whole sequence:
//
//	a. forget --dry-run, then the SAFETY GUARD (forgetGuard): refused, nothing
//	   real runs, the run row is failed / guard_refused and MAINT_FAILED is raised;
//	b. forget (real, same flags, never --prune) only when the guard passed and
//	   the dry run removes something; a dry run that removes nothing is a
//	   successful forget and sets the forget-success time;
//	c. prune when due (policy maintenance.prune_every_days), never after a guard
//	   refusal;
//	d. check when due (policy maintenance.check_every_days), structure only;
//	e. `restic unlock` (stale locks only, never --remove-all) when a run may
//	   have left a lock behind (it was stopped, or ended without reaching
//	   restic's own lock release).
//
// Exit 11 is a deferral everywhere (outcome deferred, deferred_count + 1, after
// lockDeferralLimit of them a stale-lock unlock), never a failure; exit 3 on
// forget is partial. Each operation writes one runs row (origin console, trigger
// schedule, parsed counts only, never restic's text and never a path) and its
// maintenance_schedule columns.
//
// The step runs BESIDE the scheduler pass (Loop starts it every tick when none is
// running), not inside RunOnce: one prune can take hours, and the pass must keep
// finishing (banner C07 calls a scheduler that has not finished for 30 minutes
// stopped) and keep starting the self-backup and the usage refresh. It is
// bounded: at most retentionDevicesPerStep devices, and none started after
// retentionStepBudget. A worker in drill mode never runs it (DrillLoop starts no
// ticker, and RetentionStep refuses as well).

const (
	// guardMaxRemovePercent: a forget whose dry run would remove MORE than this
	// share of the device's snapshots is refused (architecture §7.3 step 3,
	// "proposed 50 %"). Exactly half is allowed. In steady state a weekly forget
	// removes far less (a week of new snapshots ages out of the keep windows),
	// so a larger share means a flood of snapshots, a policy edit that cuts the
	// windows, or a clock problem: a person looks first.
	guardMaxRemovePercent = 50
	// retentionDevicesPerStep bounds one retention step: the first step after the
	// upgrade finds every device due (next_* NULL), and prune and check of a
	// large repository take tens of minutes each. Three devices per step keeps a
	// step short enough to notice a shutdown or a lost lease between devices;
	// the next step starts on the next tick.
	retentionDevicesPerStep = 3
	// retentionStepBudget: no device's retention starts once the step has run
	// this long (a started operation runs to its own timeout).
	retentionStepBudget = time.Hour
	// retentionFailureRetry is how long after a failed operation (or a guard
	// refusal) it is tried again. The failed run row raises MAINT_FAILED at
	// once; retrying sooner would only add failed rows.
	retentionFailureRetry = 12 * time.Hour
	// retentionJitterMax caps the jitter taken off a cadence, so a fleet that
	// enrolled together does not prune together.
	retentionJitterMax = 12 * time.Hour
	// retentionFailureJitter spreads the failure retries.
	retentionFailureJitter = time.Hour
)

// Guard refusal reasons (runs.stats.guard and the log's "guard" field).
const (
	guardPassed         = "passed"
	guardFutureSnapshot = "future_snapshot"
	guardRemovesAll     = "removes_all"
	guardRemovesNewest  = "removes_newest"
	guardRemoveShare    = "remove_share"
	guardUnreadable     = "dry_run_unreadable"
)

// guardVerdict is what forgetGuard found in a dry run. Counts only.
type guardVerdict struct {
	Snapshots, Remove, Keep, Groups int
	// Refused is "" when the forget may run, else one of the guard reasons.
	Refused string
}

// forgetGuard is the safety guard of architecture §7.3 step 3. It refuses, in
// this order, a dry run whose newest snapshot is later than now plus
// state.FutureSkewAllowed (a snapshot "from the future" moves restic's keep
// windows, which are measured from the newest snapshot of each group, and lets
// real history age out); one that would remove every snapshot; one that would
// remove the newest snapshot of any group (restic's --keep-within is relative
// to that snapshot, so it never removes it: if it would, something is wrong);
// and one that would remove more than guardMaxRemovePercent of the device's
// snapshots. An empty dry run passes.
//
// "Implausibly old" (§7.3) is not a refusal: restic measures every keep rule
// from the newest snapshot of the group, not from now, so the snapshots of a
// device that stopped backing up are not aged out by forget, and a threshold on
// the newest snapshot's age would only alarm an offline device (STALE already
// does that).
func forgetGuard(groups []restic.ForgetGroup, now time.Time) guardVerdict {
	v := guardVerdict{Groups: len(groups)}
	var newest time.Time
	removesNewest := false
	for _, g := range groups {
		var gNewest time.Time
		for _, s := range g.Keep {
			if s.Time.After(gNewest) {
				gNewest = s.Time
			}
		}
		for _, s := range g.Remove {
			if s.Time.After(gNewest) {
				gNewest = s.Time
			}
		}
		for _, s := range g.Remove {
			if !s.Time.Before(gNewest) {
				removesNewest = true
			}
		}
		if gNewest.After(newest) {
			newest = gNewest
		}
		v.Keep += len(g.Keep)
		v.Remove += len(g.Remove)
	}
	v.Snapshots = v.Keep + v.Remove
	switch {
	case v.Snapshots == 0:
	case newest.After(now.Add(state.FutureSkewAllowed)):
		v.Refused = guardFutureSnapshot
	case v.Remove == v.Snapshots:
		v.Refused = guardRemovesAll
	case removesNewest:
		v.Refused = guardRemovesNewest
	case v.Remove*100 > v.Snapshots*guardMaxRemovePercent:
		v.Refused = guardRemoveShare
	}
	return v
}

// forgetStats is the runs.stats of a forget: counts only.
type forgetStats struct {
	Snapshots  int    `json:"snapshots"`
	Groups     int    `json:"groups"`
	Keep       int    `json:"keep"`
	Remove     int    `json:"remove"`  // what the dry run listed for removal
	Removed    int    `json:"removed"` // what the real forget reported removed
	Guard      string `json:"guard"`
	DryRunOnly bool   `json:"dry_run_only,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
}

// pruneStats is the runs.stats of a prune: restic.ParsePruneText's numbers.
type pruneStats struct {
	RepackBlobs        uint64  `json:"repack_blobs"`
	RepackBytes        uint64  `json:"repack_bytes"`
	RemoveBlobs        uint64  `json:"remove_blobs"`
	RemoveBytes        uint64  `json:"remove_bytes"`
	DeleteBlobs        uint64  `json:"delete_blobs"`
	DeleteBytes        uint64  `json:"delete_bytes"`
	TotalPruneBlobs    uint64  `json:"total_prune_blobs"`
	TotalPruneBytes    uint64  `json:"total_prune_bytes"`
	RemainingBlobs     uint64  `json:"remaining_blobs"`
	RemainingBytes     uint64  `json:"remaining_bytes"`
	UnusedBytesAfter   uint64  `json:"unused_bytes_after"`
	UnusedPercentAfter float64 `json:"unused_percent_after"`
	TimedOut           bool    `json:"timed_out,omitempty"`
}

// checkStats is the runs.stats of a check. suggest_repair_index and
// suggest_prune are shown, never acted on (§7.3 step 6).
type checkStats struct {
	NumErrors          int  `json:"num_errors"`
	BrokenPacks        int  `json:"broken_packs"`
	SuggestRepairIndex bool `json:"suggest_repair_index"`
	SuggestPrune       bool `json:"suggest_prune"`
	SummarySeen        bool `json:"summary_seen"`
	ReadData           bool `json:"read_data"`
	TimedOut           bool `json:"timed_out,omitempty"`
}

// opResult is what one retention operation did, for the scheduler.
type opResult struct {
	// ran: a run row was written (restic was started, or a refusal recorded).
	ran     bool
	outcome restic.Outcome
	class   restic.ErrorClass
	// guard is the guard verdict of a forget ("" for other operations).
	guard string
	// removed is the number of snapshots a forget removed.
	removed int
	// mayLock: the run may have left a lock object behind (it was stopped, or it
	// ended in a way restic does not release its lock on).
	mayLock bool
	// err: the operation could not run at all (no run row).
	err error
}

func (o opResult) deferred() bool { return o.ran && o.outcome == restic.OutcomeDeferred }
func (o opResult) success() bool  { return o.ran && o.outcome == restic.OutcomeSuccess }

// session is one device's repository, addressed with its unwrapped password,
// and one restic slot held for the length of the device's retention.
type session struct {
	t       *target
	release func()
	// onClose runs after the slot is given back (the RPC's device lease).
	onClose []func()
}

// openSession prepares the device (custody, step 0 eligibility, password) and
// takes one slot, waiting at most slotWait for it when slotWait > 0
// (adminpath.CodeBusy then). It is the ONE way into forget, prune and check,
// for the scheduler and the admin-path RPC alike: a retired, purging, disabled,
// archived-customer or unconfirmed device is refused here with
// adminpath.CodeNotApplicable before any restic call
// (store.MaintainableWhere, read fresh).
func (w *Worker) openSession(ctx context.Context, deviceID string, slotWait time.Duration) (*session, error) {
	t, err := w.prepareFor(ctx, deviceID, true)
	if err != nil {
		return nil, err
	}
	release, err := w.acquireSlot(ctx, slotWait)
	if err != nil {
		t.drop()
		return nil, err
	}
	return &session{t: t, release: release}, nil
}

func (s *session) close() {
	s.release()
	s.t.drop()
	for _, f := range s.onClose {
		f()
	}
}

// rpcHolder is the lease holder of one admin-path forget, prune or check call:
// unique per call, so the lease is not re-entrant (see Worker.rpcSeq).
func (w *Worker) rpcHolder() string {
	return fmt.Sprintf("%s-rpc-%d", w.holder, w.rpcSeq.Add(1))
}

// openRPCSession is openSession for an admin-path call: besides eligibility it
// takes the per-device lease the scheduler's retention and usage refresh also
// use (adminpath.CodeBusy when another holder has it), renews it while the call
// runs, and returns the context to run under (cancelled when the lease is
// lost). session.close gives the lease back. The eligibility is read again
// after the lease is held.
func (w *Worker) openRPCSession(ctx context.Context, deviceID string) (*session, context.Context, error) {
	s, err := w.openSession(ctx, deviceID, 0)
	if err != nil {
		return nil, ctx, err
	}
	holder := w.rpcHolder()
	leased, err := w.leaseDeviceAs(ctx, deviceID, holder, w.clock())
	if err != nil || !leased {
		s.close()
		if err != nil {
			return nil, ctx, w.storeErr(ctx, err)
		}
		return nil, ctx, adminpath.NewError(adminpath.CodeBusy, "")
	}
	dctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.renewDeviceLease(dctx, deviceID, holder, cancel)
	}()
	s.onClose = append(s.onClose, func() {
		cancel()
		<-done
		w.releaseDeviceAs(ctx, deviceID, holder)
	})
	if err := w.requireMaintained(dctx, deviceID); err != nil {
		s.close()
		return nil, ctx, err
	}
	return s, dctx, nil
}

// slotRoomLeft reports whether, with the caller's own slot held, at least one
// restic slot of Config.MaxConcurrent is free. The scheduled retention starts an
// operation (one that may run for hours) only then, so browse, usage refresh,
// escrow verify and purge are never all refused Busy for the length of a prune
// (Config.MaxStreams). Two downloads, the self-backup and the retention's own
// slot are all four slots at the default; the retention then defers, it does not
// fail. The check is made when each operation starts; a slot taken after that
// is somebody else's start, and is not the retention's to refuse.
func (w *Worker) slotRoomLeft() bool { return len(w.sem) < cap(w.sem) }

// mayHoldLock reports whether a finished run may have left its lock: it was
// stopped (timeout, cancel), or it exited with a code other than success (0),
// partial (3), and the three that fail before any lock is taken (10 repository
// missing, 11 locked by someone else, 12 wrong password).
func mayHoldLock(r execResult) bool {
	if r.Canceled || r.TimedOut {
		return true
	}
	switch r.Exit {
	case 0, 3, 10, 11, 12:
		return false
	}
	return true
}

// finishOp closes runID with the outcome of res and the stats, and returns the
// opResult. A run stopped by cancellation is "interrupted"; one stopped by its
// own timeout is failed with class unknown (stats.timed_out says why): an
// operation that never finishes must be loud.
func (w *Worker) finishOp(ctx context.Context, runID, deviceID string, kind restic.Kind, res execResult, stats any, counts map[string]int) opResult {
	o := opResult{ran: true, mayLock: mayHoldLock(res)}
	f := store.ConsoleRunResult{}
	switch {
	case res.Canceled:
		f.Outcome = string(restic.OutcomeInterrupted)
	case res.TimedOut:
		f.Outcome, f.ErrorClass = string(restic.OutcomeFailed), string(restic.ClassUnknown)
	default:
		f.Outcome = string(res.Result.Outcome)
		f.ErrorClass = string(res.Result.ErrorClass)
		f.DeferredReason = string(res.Result.DeferredReason)
		if res.Exit >= 0 {
			code := res.Exit
			f.ResticExitCode = &code
		}
	}
	if stats != nil {
		if b, err := json.Marshal(stats); err == nil {
			f.Stats = b
		}
	}
	if len(counts) > 0 {
		f.ErrorCounts = counts
	} else if len(res.Counts) > 0 {
		f.ErrorCounts = make(map[string]int)
		for c, n := range res.Counts.ByClass() {
			f.ErrorCounts[string(c)] = n
		}
	}
	w.finish(ctx, runID, deviceID, kind, f)
	o.outcome, o.class = restic.Outcome(f.Outcome), restic.ErrorClass(f.ErrorClass)
	return o
}

// forgetOptions maps a ForgetRequest onto restic.ForgetOptions: --host the
// device, --group-by host,paths, the keep counts, --keep-within (always: the
// builder refuses without it) and one --keep-tag per tag.
func forgetOptions(c restic.Common, req adminpath.ForgetRequest, dryRun bool) restic.ForgetOptions {
	return restic.ForgetOptions{
		Common:      c,
		Host:        req.DeviceID,
		GroupBy:     "host,paths",
		KeepLast:    req.Rules.KeepLast,
		KeepHourly:  req.Rules.KeepHourly,
		KeepDaily:   req.Rules.KeepDaily,
		KeepWeekly:  req.Rules.KeepWeekly,
		KeepMonthly: req.Rules.KeepMonthly,
		KeepYearly:  req.Rules.KeepYearly,
		KeepWithin:  req.KeepWithin,
		KeepTags:    req.KeepTags,
		DryRun:      dryRun,
	}
}

// forgetRequestFor builds the scheduler's ForgetRequest from a resolved policy.
func (w *Worker) forgetRequestFor(deviceID string, r policy.Rules) adminpath.ForgetRequest {
	return adminpath.ForgetRequest{
		DeviceRequest: adminpath.DeviceRequest{DeviceID: deviceID, RequestID: w.schedulerRequestID()},
		Rules: adminpath.KeepRules{
			KeepLast: r.KeepLast, KeepHourly: r.KeepHourly, KeepDaily: r.KeepDaily,
			KeepWeekly: r.KeepWeekly, KeepMonthly: r.KeepMonthly, KeepYearly: r.KeepYearly,
		},
		KeepWithin: r.KeepWithin,
		KeepTags:   r.KeepTags,
	}
}

func decodeForgetInto(dst *[]restic.ForgetGroup) func(io.Reader) error {
	return func(r io.Reader) error {
		g, err := restic.DecodeForget(r)
		*dst = g
		return err
	}
}

// forgetDryIn runs `forget --dry-run` only: no run row (it removes nothing).
func (w *Worker) forgetDryIn(ctx context.Context, s *session, req adminpath.ForgetRequest) (adminpath.ForgetResult, error) {
	cmd, err := restic.Forget(forgetOptions(w.common(), req, true))
	if err != nil {
		return adminpath.ForgetResult{}, adminpath.NewError(adminpath.CodeInvalidRequest, "")
	}
	var groups []restic.ForgetGroup
	res, err := w.execHeld(ctx, s.t, cmd, w.cfg.Timeouts.Forget, decodeForgetInto(&groups), nil)
	if err != nil {
		return adminpath.ForgetResult{}, err
	}
	if abort := abortError(ctx, res); abort != nil {
		return adminpath.ForgetResult{}, abort
	}
	out := adminpath.ForgetResult{ResultMeta: res.meta(), Groups: groups}
	if res.Exit == 0 && res.StdoutErr != nil {
		out.Outcome, out.ErrorClass, out.Groups = restic.OutcomeFailed, restic.ClassParse, nil
	}
	if out.Groups == nil {
		out.Groups = []restic.ForgetGroup{}
	}
	return out, nil
}

// forgetIn is steps a and b: the dry run, the guard, and the real forget, all
// recorded as ONE forget run row. It never runs the real forget when the dry
// run did not exit 0 with a readable document, or when the guard refuses.
func (w *Worker) forgetIn(ctx context.Context, s *session, req adminpath.ForgetRequest, trigger string) (adminpath.ForgetResult, opResult) {
	id := req.DeviceID
	dcmd, err := restic.Forget(forgetOptions(w.common(), req, true))
	if err != nil {
		return adminpath.ForgetResult{}, opResult{err: adminpath.NewError(adminpath.CodeInvalidRequest, "")}
	}
	rcmd, err := restic.Forget(forgetOptions(w.common(), req, false))
	if err != nil {
		return adminpath.ForgetResult{}, opResult{err: adminpath.NewError(adminpath.CodeInvalidRequest, "")}
	}
	runID, err := w.openRun(ctx, id, restic.KindForget, trigger)
	if err != nil {
		return adminpath.ForgetResult{}, opResult{err: err}
	}

	var groups []restic.ForgetGroup
	dres, err := w.execHeld(ctx, s.t, dcmd, w.cfg.Timeouts.Forget, decodeForgetInto(&groups), nil)
	if err != nil {
		w.abortRun(ctx, runID, id, restic.KindForget)
		return adminpath.ForgetResult{}, opResult{err: err}
	}
	st := forgetStats{Guard: guardUnreadable}
	if dres.Canceled || dres.TimedOut || dres.Exit != 0 {
		st.TimedOut = dres.TimedOut
		o := w.finishOp(ctx, runID, id, restic.KindForget, dres, st, nil)
		o.guard = guardUnreadable
		return adminpath.ForgetResult{ResultMeta: dres.meta(), Groups: []restic.ForgetGroup{}}, o
	}
	if dres.StdoutErr != nil {
		// Exit 0 without a readable document: the guard cannot judge, so nothing is removed.
		w.finish(ctx, runID, id, restic.KindForget, store.ConsoleRunResult{
			Outcome: string(restic.OutcomeFailed), ErrorClass: string(restic.ClassParse),
			ResticExitCode: intPtr(dres.Exit), Stats: mustJSON(st),
		})
		m := dres.meta()
		m.Outcome, m.ErrorClass = restic.OutcomeFailed, restic.ClassParse
		w.log.Warn("forget not run: the dry run answer could not be read", attrDevice(id), attrClass(string(restic.ClassParse)))
		return adminpath.ForgetResult{ResultMeta: m, Groups: []restic.ForgetGroup{}}, opResult{ran: true, outcome: restic.OutcomeFailed, class: restic.ClassParse, guard: guardUnreadable}
	}

	v := forgetGuard(groups, w.clock())
	st = forgetStats{Snapshots: v.Snapshots, Groups: v.Groups, Keep: v.Keep, Remove: v.Remove, Guard: guardPassed}
	if v.Refused != "" {
		st.Guard = v.Refused
		w.finish(ctx, runID, id, restic.KindForget, store.ConsoleRunResult{
			Outcome: string(restic.OutcomeFailed), ErrorClass: string(restic.ClassGuardRefused),
			ResticExitCode: intPtr(dres.Exit), Stats: mustJSON(st),
		})
		w.log.Warn("forget refused by the safety guard: nothing was removed",
			attrDevice(id), attrClass(string(restic.ClassGuardRefused)), attrGuard(v.Refused),
			attrSnapshots(v.Snapshots), attrRemove(v.Remove))
		m := dres.meta()
		m.Outcome, m.ErrorClass = restic.OutcomeFailed, restic.ClassGuardRefused
		return adminpath.ForgetResult{ResultMeta: m, Groups: groups}, opResult{ran: true, outcome: restic.OutcomeFailed, class: restic.ClassGuardRefused, guard: v.Refused}
	}
	if v.Remove == 0 {
		st.DryRunOnly = true
		o := w.finishOp(ctx, runID, id, restic.KindForget, dres, st, nil)
		o.guard = guardPassed
		return adminpath.ForgetResult{ResultMeta: dres.meta(), Groups: groups}, o
	}

	// The dry run took time and the guard passed: read step 0 again, fresh, before anything is
	// removed (a device retired or set purging meanwhile keeps its snapshots).
	if err := w.requireMaintained(ctx, id); err != nil {
		w.abortRun(ctx, runID, id, restic.KindForget)
		return adminpath.ForgetResult{}, opResult{err: err, guard: guardPassed}
	}
	var removed []restic.ForgetGroup
	rres, err := w.execHeld(ctx, s.t, rcmd, w.cfg.Timeouts.Forget, decodeForgetInto(&removed), nil)
	if err != nil {
		w.abortRun(ctx, runID, id, restic.KindForget)
		return adminpath.ForgetResult{}, opResult{err: err, guard: guardPassed}
	}
	st.TimedOut = rres.TimedOut
	if rres.StdoutErr == nil {
		for _, g := range removed {
			st.Removed += len(g.Remove)
		}
	} else if rres.Exit == 0 {
		st.Removed = v.Remove // exit 0 removed what was asked; the document was unreadable
	}
	// Exit 0 is restic's own word that the forget is done, so a count below the dry run's stays a
	// success. What is known: restic reported success; the real forget applies the same retention
	// policy as the dry run (it is not limited to the dry run's snapshot ids, so only the counts are
	// compared here); and the next pass plans again from a fresh dry run, so anything still due shows
	// here again, in the run's stats (remove against removed) and in the journal. No cause is
	// assumed. Failing the run would raise MAINT_FAILED and retry on the failure schedule for a
	// forget restic itself reported done. What must not happen is the silence: an empty answer used
	// to record removed 0 with no word said (P23-R1 LOW).
	if rres.Exit == 0 && !rres.TimedOut && !rres.Canceled && rres.StdoutErr == nil && st.Removed < v.Remove {
		w.log.Warn("forget exited 0 but removed fewer snapshots than the dry run planned",
			attrDevice(id), attrClass("forget_short"), logx.Count("planned", v.Remove), logx.Count("removed", st.Removed))
	}
	o := w.finishOp(ctx, runID, id, restic.KindForget, rres, st, nil)
	o.guard, o.removed = guardPassed, st.Removed
	out := removed
	if out == nil {
		out = []restic.ForgetGroup{}
	}
	return adminpath.ForgetResult{ResultMeta: rres.meta(), Groups: out}, o
}

// pruneIn is step c: `prune` (no JSON; numbers by restic.ParsePruneText), exit 0
// is success. One run row.
func (w *Worker) pruneIn(ctx context.Context, s *session, req adminpath.PruneRequest, trigger string) (adminpath.PruneResult, opResult) {
	id := req.DeviceID
	cmd, err := restic.Prune(restic.PruneOptions{
		Common: w.common(), MaxUnused: req.MaxUnused, RepackCacheableOnly: req.RepackCacheableOnly,
		MaxRepackSize: req.MaxRepackSize, DryRun: req.DryRun,
	})
	if err != nil {
		return adminpath.PruneResult{}, opResult{err: adminpath.NewError(adminpath.CodeInvalidRequest, "")}
	}
	if err := w.requireMaintained(ctx, id); err != nil { // fresh step 0, immediately before the prune
		return adminpath.PruneResult{}, opResult{err: err}
	}
	runID := ""
	if !req.DryRun {
		if runID, err = w.openRun(ctx, id, restic.KindPrune, trigger); err != nil {
			return adminpath.PruneResult{}, opResult{err: err}
		}
	}
	var ps restic.PruneStats
	res, err := w.execHeld(ctx, s.t, cmd, w.cfg.Timeouts.Prune, func(r io.Reader) error {
		ps = restic.ParsePruneText(r)
		return nil
	}, nil)
	if err != nil {
		if runID != "" {
			w.abortRun(ctx, runID, id, restic.KindPrune)
		}
		return adminpath.PruneResult{}, opResult{err: err}
	}
	out := adminpath.PruneResult{ResultMeta: res.meta(), Stats: ps}
	if runID == "" {
		return out, opResult{ran: false, outcome: res.Result.Outcome}
	}
	st := pruneStats{
		RepackBlobs: ps.RepackBlobs, RepackBytes: ps.RepackBytes, RemoveBlobs: ps.RemoveBlobs, RemoveBytes: ps.RemoveBytes,
		DeleteBlobs: ps.DeleteBlobs, DeleteBytes: ps.DeleteBytes, TotalPruneBlobs: ps.TotalPruneBlobs,
		TotalPruneBytes: ps.TotalPruneBytes, RemainingBlobs: ps.RemainingBlobs, RemainingBytes: ps.RemainingBytes,
		UnusedBytesAfter: ps.UnusedBytesAfter, UnusedPercentAfter: ps.UnusedPercentAfter, TimedOut: res.TimedOut,
	}
	return out, w.finishOp(ctx, runID, id, restic.KindPrune, res, st, nil)
}

// checkIn is step d: `check --json`, structure only (read-data is M5's). A
// summary with num_errors or broken packs makes the run failed with the count
// under class storage; a successful exit without a summary is failed/parse.
// suggest_repair_index and suggest_prune are recorded, never acted on.
func (w *Worker) checkIn(ctx context.Context, s *session, req adminpath.CheckRequest, trigger string) (adminpath.CheckResult, opResult) {
	id := req.DeviceID
	cmd, err := restic.Check(restic.CheckOptions{Common: w.common(), ReadDataSubset: req.ReadDataSubset, WithCache: req.WithCache})
	if err != nil {
		return adminpath.CheckResult{}, opResult{err: adminpath.NewError(adminpath.CodeInvalidRequest, "")}
	}
	if err := w.requireMaintained(ctx, id); err != nil { // fresh step 0, immediately before the check
		return adminpath.CheckResult{}, opResult{err: err}
	}
	runID, err := w.openRun(ctx, id, restic.KindCheck, trigger)
	if err != nil {
		return adminpath.CheckResult{}, opResult{err: err}
	}
	var sum restic.CheckSummary
	seen := false
	var ev restic.Evidence
	res, err := w.execHeld(ctx, s.t, cmd, w.cfg.Timeouts.Check, func(r io.Reader) error {
		dec := restic.NewDecoder(r).ForKind(restic.KindCheck)
		for {
			msg, derr := dec.Next()
			if derr != nil {
				if errors.Is(derr, io.EOF) {
					return nil
				}
				return derr
			}
			if m, ok := msg.(restic.CheckSummary); ok {
				sum, seen = m, true
				ev.CheckErrors = m.NumErrors + m.BrokenPacks
			}
		}
	}, &ev)
	if err != nil {
		w.abortRun(ctx, runID, id, restic.KindCheck)
		return adminpath.CheckResult{}, opResult{err: err}
	}
	st := checkStats{NumErrors: sum.NumErrors, BrokenPacks: sum.BrokenPacks, SuggestRepairIndex: sum.SuggestRepairIndex,
		SuggestPrune: sum.SuggestPrune, SummarySeen: seen, ReadData: req.ReadDataSubset != "", TimedOut: res.TimedOut}
	var counts map[string]int
	if n := sum.NumErrors + sum.BrokenPacks; n > 0 {
		counts = map[string]int{string(restic.ClassStorage): n}
	}
	if res.Exit == 0 && !res.Canceled && !res.TimedOut && (!seen || res.StdoutErr != nil) {
		res.Result = restic.Result{Outcome: restic.OutcomeFailed, ErrorClass: restic.ClassParse}
	}
	o := w.finishOp(ctx, runID, id, restic.KindCheck, res, st, counts)
	m := res.meta()
	m.Outcome, m.ErrorClass = o.outcome, o.class
	return adminpath.CheckResult{ResultMeta: m, Summary: sum}, o
}

// unlockIn is step e (and step 2's unlock after repeated deferrals) inside a
// session: `restic unlock`, stale locks only. One run row.
func (w *Worker) unlockIn(ctx context.Context, s *session, trigger string) opResult {
	id := s.t.dev.ID
	cmd, err := restic.Unlock(false, w.common())
	if err != nil {
		return opResult{err: adminpath.NewError(adminpath.CodeInvalidRequest, "")}
	}
	runID, err := w.openRun(ctx, id, restic.KindUnlock, trigger)
	if err != nil {
		return opResult{err: err}
	}
	res, err := w.execHeld(ctx, s.t, cmd, w.cfg.Timeouts.Unlock, nil, nil)
	if err != nil {
		w.abortRun(ctx, runID, id, restic.KindUnlock)
		return opResult{err: err}
	}
	return w.finishOp(ctx, runID, id, restic.KindUnlock, res, nil, nil)
}

// ---------------------------------------------------------------------------
// the scheduler step
// ---------------------------------------------------------------------------

// RetentionReport is what one retention step did, in counts only.
type RetentionReport struct {
	// Skipped: another retention step runs in this process, or the worker is in
	// drill mode. Nothing was read or run.
	Skipped bool
	// Due is the number of devices with a forget, prune or check due.
	Due int
	// Started is the number of devices whose retention ran.
	Started int
	// Bounded is the number of due devices left for a later step by the bound
	// (retentionDevicesPerStep, retentionStepBudget).
	Bounded int
	// Ineligible is the number of started devices (or operations) refused because
	// the device stopped being maintainable after step 0 read the candidates
	// (retired, purging, disabled, archived, customer-held): re-read fresh when
	// the session opened and before each destructive operation. Not a failure.
	Ineligible int
	// NoRoom is the number of operations deferred because running them would
	// have left no restic slot free for browse, usage refresh, escrow verify
	// and purge (slotRoomLeft). Not a failure; due again after 15 to 60 minutes.
	NoRoom int
	// Preflight is the number of due devices skipped by step 1 (a backup runs).
	Preflight int
	// Busy is the number of due devices whose lease is held elsewhere or for
	// which no restic slot came free within schedulerSlotWait.
	Busy int
	// Forgets, Prunes, Checks and Unlocks count the operations that succeeded.
	Forgets, Prunes, Checks, Unlocks int
	// Removed is the number of snapshots the forgets removed.
	Removed int
	// GuardRefused is the number of forgets the safety guard refused.
	GuardRefused int
	// Deferred is the number of operations deferred (exit 11, or storage away).
	Deferred int
	// Failed is the number of operations that failed (guard refusals included).
	Failed int
}

// dueOps says which of forget, prune and check are due for a device.
type dueOps struct{ forget, prune, check bool }

func (d dueOps) any() bool { return d.forget || d.prune || d.check }

// due reads the candidate's next_*_after: NULL or not later than now is due.
func (c candidate) due(now time.Time) dueOps {
	at := now.UnixMilli()
	return dueOps{
		forget: !c.nextForget.Valid || c.nextForget.Int64 <= at,
		prune:  !c.nextPrune.Valid || c.nextPrune.Int64 <= at,
		check:  !c.nextCheck.Valid || c.nextCheck.Int64 <= at,
	}
}

// retentionHolder is the per-device lease holder of the retention step: not the
// pass's (w.holder), so the usage refresh of the same process cannot take or
// release a device whose retention runs.
func (w *Worker) retentionHolder() string { return w.holder + "-retention" }

// RetentionStep is one retention step (Loop starts it every tick when none is
// running in this process): for each candidate of step 0 with an operation
// due, in device id order (enrollment order: ids are ULIDs), at most
// retentionDevicesPerStep devices and none started after retentionStepBudget,
// step 1 (pre-flight), the per-device lease (renewed while the device's
// operations run, so a long prune cannot outlive it), and steps a to e. The
// error is non-nil only when the candidates could not be read.
func (w *Worker) RetentionStep(ctx context.Context) (RetentionReport, error) {
	var rep RetentionReport
	if w.inDrill() || !w.retentionRunning.CompareAndSwap(false, true) {
		rep.Skipped = true
		return rep, nil
	}
	defer w.retentionRunning.Store(false)
	cands, err := w.candidates(ctx)
	if err != nil {
		return rep, w.storeErr(ctx, err)
	}
	start := w.clock()
	holder := w.retentionHolder()
	for _, c := range cands {
		if ctx.Err() != nil {
			break
		}
		now := w.clock()
		due := c.due(now)
		if !due.any() {
			continue
		}
		rep.Due++
		if rep.Started >= retentionDevicesPerStep || now.Sub(start) >= retentionStepBudget {
			rep.Bounded++
			continue
		}
		if w.deferredByPreflight(ctx, c.deviceID, now) {
			rep.Preflight++
			continue
		}
		leased, err := w.leaseDeviceAs(ctx, c.deviceID, holder, now)
		if err != nil || !leased {
			rep.Busy++
			continue
		}
		rep.Started++
		w.retainLeased(ctx, c, due, holder, &rep)
	}
	if rep.Due > 0 {
		w.log.Info("device retention step finished",
			logx.Count("due", rep.Due), logx.Count("started", rep.Started), logx.Count("bounded", rep.Bounded),
			logx.Count("ineligible", rep.Ineligible), logx.Count("no_room", rep.NoRoom),
			logx.Count("forgets", rep.Forgets), logx.Count("removed", rep.Removed), logx.Count("prunes", rep.Prunes),
			logx.Count("checks", rep.Checks), logx.Count("guard_refused", rep.GuardRefused),
			logx.Count("deferred", rep.Deferred), logx.Count("failed", rep.Failed))
	}
	return rep, nil
}

// retainLeased runs retain under the device lease held by holder, renewing it
// every third of its TTL; if another holder takes the lease the operations are
// stopped. The lease is released at the end.
func (w *Worker) retainLeased(ctx context.Context, c candidate, due dueOps, holder string, rep *RetentionReport) {
	dctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.renewDeviceLease(dctx, c.deviceID, holder, cancel)
	}()
	defer func() {
		cancel()
		<-done
		w.releaseDeviceAs(ctx, c.deviceID, holder)
	}()
	w.retain(dctx, c, due, rep)
}

// renewDeviceLease extends the device lease every third of leaseTTL until ctx
// ends; when the lease is no longer holder's it stops the work (stop).
func (w *Worker) renewDeviceLease(ctx context.Context, deviceID, holder string, stop context.CancelFunc) {
	every := w.renewEvery
	if every <= 0 {
		every = w.leaseTTL() / 3
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		until := w.clock().Add(w.leaseTTL()).UnixMilli()
		var n int64
		err := w.st.Write(ctx, func(tx *store.Tx) error {
			res, err := tx.Exec(`UPDATE maintenance_schedule SET lease_until = ?, updated_at = ? WHERE device_id = ? AND lease_holder = ?`,
				until, tx.Now().UnixMilli(), deviceID, holder)
			if err != nil {
				return err
			}
			n, err = res.RowsAffected()
			return err
		})
		if err == nil && n == 0 {
			w.log.Warn("device lease lost during retention; the operation was stopped", attrDevice(deviceID), attrClass("lease_lost"))
			stop()
			return
		}
	}
}

// retain is steps a to e for one leased device.
func (w *Worker) retain(ctx context.Context, c candidate, due dueOps, rep *RetentionReport) {
	id := c.deviceID
	now := w.clock()
	pol, _, _, err := w.st.EffectivePolicyFor(ctx, store.ScopeAll(), id)
	var rules policy.Rules
	if err == nil {
		rules, err = policy.Resolve(pol.Retention)
	}
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		w.log.Warn("device retention not run: the effective policy could not be read", attrDevice(id), attrClass(string(restic.ClassInternal)))
		w.recordRefusedOp(ctx, id, due, restic.ClassInternal, now, rep)
		return
	}
	s, err := w.openSession(ctx, id, schedulerSlotWait)
	if err != nil {
		var ae *adminpath.Error
		switch {
		case ctx.Err() != nil:
		case errors.As(err, &ae) && ae.Code == adminpath.CodeBusy:
			rep.Busy++ // every slot is taken (downloads, self-backup, the pass): a later step
			w.pushDue(ctx, id, due, w.retryDeferred(id, now))
		case errors.As(err, &ae) && ae.Code == adminpath.CodeNotApplicable:
			// Retired, purging, disabled, archived or unconfirmed since step 0 read the candidates:
			// nothing runs, nothing is recorded, the operations stay as they were.
			rep.Ineligible++
			w.log.Info("device retention not run: the device is no longer maintainable", attrDevice(id), attrClass("not_applicable"))
		case errors.As(err, &ae) && ae.Code == adminpath.CodeCustodyCustomerHeld:
			// Step 0 leaves these out; a custody change since then is not a failure.
			w.log.Info("device retention not run: the key is held by the customer", attrDevice(id), attrClass("custody_customer_held"))
			w.pushDue(ctx, id, due, w.retryFailed(id, now))
		default:
			class := restic.ClassInternal
			if errors.As(err, &ae) && ae.Class != "" {
				class = ae.Class
			}
			w.log.Warn("device retention not run: the repository could not be opened", attrDevice(id), attrClass(string(class)))
			w.recordRefusedOp(ctx, id, due, class, now, rep)
		}
		return
	}
	defer s.close()

	m := pol.Maintenance
	var (
		mayLock   bool
		deferred  bool
		succeeded bool
		stopAt    time.Time // when set, the operations not run are pushed to it
		skipPrune bool
	)
	// account books one operation: the report, the schedule columns, and whether
	// the sequence goes on.
	account := func(op string, o opResult, every int) bool {
		mayLock = mayLock || o.mayLock
		if ctx.Err() != nil {
			return false // shutting down or lease lost: the run row says interrupted; the op stays due
		}
		switch {
		case o.err != nil:
			var ae *adminpath.Error
			if errors.As(o.err, &ae) && ae.Code == adminpath.CodeNotApplicable {
				rep.Ineligible++ // retired (or similar) mid-step: no failure, the operation is not run, the rest stays due
				w.log.Info("device retention stopped: the device is no longer maintainable", attrKind(op), attrDevice(id), attrClass("not_applicable"))
				return false
			}
			if errors.As(o.err, &ae) && ae.Code == adminpath.CodeBusy {
				rep.Busy++
				stopAt = w.retryDeferred(id, now)
				w.pushDue(ctx, id, dueOps{forget: op == "forget", prune: op == "prune", check: op == "check"}, stopAt)
				return false
			}
			rep.Failed++
			w.log.Warn("retention operation could not run", attrKind(op), attrDevice(id), attrClass(string(restic.ClassInternal)))
			stopAt = w.retryFailed(id, now)
			w.noteOp(ctx, id, op, false, stopAt, false)
			return false
		case o.deferred():
			rep.Deferred++
			deferred = true
			stopAt = w.retryDeferred(id, now)
			w.noteOp(ctx, id, op, false, stopAt, false)
			return false
		case o.success():
			succeeded = true
			w.noteOp(ctx, id, op, true, w.nextAfter(id, op, now, every), true)
			return true
		}
		rep.Failed++
		next := w.retryFailed(id, now)
		w.noteOp(ctx, id, op, true, next, false)
		if o.guard != "" && o.guard != guardPassed && o.guard != guardUnreadable {
			rep.GuardRefused++
			skipPrune = true // nothing destructive after a refusal; check is read-only and still runs
			return true
		}
		if o.outcome == restic.OutcomePartial {
			return true // some snapshots stayed; prune and check are still safe
		}
		stopAt = next
		return false
	}
	// roomFor is checked before each operation: with this device's slot held, is one slot still
	// free for everything else (slotRoomLeft)? If not, the operation and the rest of the sequence
	// are deferred (not failed): due again after 15 to 60 minutes.
	roomed := false
	roomFor := func(op string) bool {
		if w.slotRoomLeft() {
			return true
		}
		if !roomed {
			roomed = true
			rep.NoRoom++
			w.log.Info("device retention deferred: no restic slot would stay free for other work",
				attrKind(op), attrDevice(id), attrClass("no_slot_room"))
		}
		stopAt = w.retryDeferred(id, now)
		w.pushDue(ctx, id, dueOps{forget: op == "forget", prune: op == "prune", check: op == "check"}, stopAt)
		return false
	}
	goOn := true
	if due.forget {
		if !roomFor("forget") {
			goOn = false
		} else {
			_, o := w.forgetIn(ctx, s, w.forgetRequestFor(id, rules), triggerSchedule)
			if o.success() || o.outcome == restic.OutcomePartial {
				rep.Removed += o.removed
			}
			if o.success() {
				rep.Forgets++
			}
			goOn = account("forget", o, m.ForgetEveryDays)
		}
	}
	if goOn && due.prune && !skipPrune {
		if !roomFor("prune") {
			goOn = false
		} else {
			_, o := w.pruneIn(ctx, s, adminpath.PruneRequest{
				DeviceRequest: adminpath.DeviceRequest{DeviceID: id, RequestID: w.schedulerRequestID()},
				MaxUnused:     m.MaxUnused, RepackCacheableOnly: m.RepackCacheableOnly,
			}, triggerSchedule)
			if o.success() {
				rep.Prunes++
			}
			goOn = account("prune", o, m.PruneEveryDays)
		}
	} else if due.prune && !stopAt.IsZero() {
		w.pushDue(ctx, id, dueOps{prune: true}, stopAt)
	} else if due.prune && skipPrune {
		w.pushDue(ctx, id, dueOps{prune: true}, w.retryFailed(id, now))
	}
	if goOn && due.check {
		if roomFor("check") {
			_, o := w.checkIn(ctx, s, adminpath.CheckRequest{
				DeviceRequest: adminpath.DeviceRequest{DeviceID: id, RequestID: w.schedulerRequestID()},
			}, triggerSchedule)
			if o.success() {
				rep.Checks++
			}
			account("check", o, m.CheckEveryDays)
		}
	} else if due.check && !stopAt.IsZero() {
		w.pushDue(ctx, id, dueOps{check: true}, stopAt)
	}

	if ctx.Err() != nil {
		return
	}
	// Step 2: lock deferrals; after lockDeferralLimit of them a stale-lock unlock.
	unlocked := false
	switch {
	case deferred:
		n := c.deferredCount + 1
		w.setDeferred(ctx, id, n, true)
		if n >= lockDeferralLimit {
			if o := w.unlockIn(ctx, s, triggerSchedule); o.success() {
				rep.Unlocks++
				unlocked = true
				w.setDeferred(ctx, id, 0, false)
			}
		}
	case succeeded && c.deferredCount > 0:
		w.setDeferred(ctx, id, 0, false)
	}
	// Step e: clear a lock this worker may have left (stale locks only).
	if mayLock && !unlocked {
		if o := w.unlockIn(ctx, s, triggerSchedule); o.success() {
			rep.Unlocks++
		}
	}
}

// recordRefusedOp makes an operation that could not start at all loud: one
// failed run row (the first due operation, class class) so MAINT_FAILED is
// raised, the failure counter, and every due operation retried after
// retentionFailureRetry.
func (w *Worker) recordRefusedOp(ctx context.Context, deviceID string, due dueOps, class restic.ErrorClass, now time.Time, rep *RetentionReport) {
	kind := restic.KindForget
	switch {
	case due.forget:
	case due.prune:
		kind = restic.KindPrune
	default:
		kind = restic.KindCheck
	}
	rep.Failed++
	if runID, err := w.openRun(ctx, deviceID, kind, triggerSchedule); err == nil {
		w.finish(ctx, runID, deviceID, kind, store.ConsoleRunResult{Outcome: string(restic.OutcomeFailed), ErrorClass: string(class)})
	}
	next := w.retryFailed(deviceID, now)
	w.noteOp(ctx, deviceID, string(kind), true, next, false)
	w.pushDue(ctx, deviceID, due, next)
}

// schedCols names the maintenance_schedule columns of each operation. Only
// these fixed strings are ever placed into SQL.
var schedCols = map[string]struct{ last, next string }{
	"forget": {"last_forget_at", "next_forget_after"},
	"prune":  {"last_prune_at", "next_prune_after"},
	"check":  {"last_check_at", "next_check_after"},
}

// noteOp writes one operation's schedule columns: next_<op>_after = next, and
// when it reached a result (last) last_<op>_at = now; success resets
// consecutive_failures, a failure (a result that is not success) increments it.
func (w *Worker) noteOp(ctx context.Context, deviceID, op string, last bool, next time.Time, success bool) {
	cols, ok := schedCols[op]
	if !ok {
		return
	}
	err := w.st.Write(ctx, func(tx *store.Tx) error {
		now := tx.Now().UnixMilli()
		q := `UPDATE maintenance_schedule SET ` + cols.next + ` = ?, updated_at = ?`
		args := []any{next.UnixMilli(), now}
		if last {
			q += `, ` + cols.last + ` = ?`
			args = append(args, now)
			if success {
				q += `, consecutive_failures = 0`
			} else {
				q += `, consecutive_failures = consecutive_failures + 1`
			}
		}
		q += ` WHERE device_id = ?`
		_, err := tx.Exec(q, append(args, deviceID)...)
		return err
	})
	if err != nil {
		w.log.Error("maintenance schedule not written", attrKind(op), attrDevice(deviceID))
	}
}

// pushDue moves the due operations' next_*_after to next without recording an
// attempt (no slot, an earlier operation of the sequence stopped it).
func (w *Worker) pushDue(ctx context.Context, deviceID string, due dueOps, next time.Time) {
	for op, d := range map[string]bool{"forget": due.forget, "prune": due.prune, "check": due.check} {
		if d {
			w.noteOp(ctx, deviceID, op, false, next, false)
		}
	}
}

// nextAfter is the jittered next due time after a success: the cadence minus up
// to a tenth of it (at most retentionJitterMax), so the next run is never later
// than the cadence (the forget-overdue alarm is at twice the cadence) and a
// fleet that enrolled together spreads out.
func (w *Worker) nextAfter(deviceID, op string, now time.Time, everyDays int) time.Time {
	if everyDays < 1 {
		everyDays = 1
	}
	every := time.Duration(everyDays) * 24 * time.Hour
	span := every / 10
	if span > retentionJitterMax {
		span = retentionJitterMax
	}
	return now.Add(every - jitter(deviceID+"/"+op, now, span))
}

// retryFailed is the next due time after a failure or a guard refusal.
func (w *Worker) retryFailed(deviceID string, now time.Time) time.Time {
	return now.Add(retentionFailureRetry - jitter(deviceID+"/retry", now, retentionFailureJitter))
}

// retryDeferred is the next due time after a deferral: 15 to 60 minutes, as
// step 1's reschedule.
func (w *Worker) retryDeferred(deviceID string, now time.Time) time.Time {
	return now.Add(preflightMin + jitter(deviceID+"/deferred", now, preflightSpan))
}

func intPtr(n int) *int {
	if n < 0 {
		return nil
	}
	return &n
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
