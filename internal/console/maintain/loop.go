package maintain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// Names and tunables of the scheduler (architecture §7.3, §5.7).
const (
	// SchedulerJob is the job_state name of the maintenance scheduler; its lease
	// keeps two maintain processes from working at once, and its job_state row
	// is what banner C07 reads.
	SchedulerJob = "maintenance-scheduler"
	// lockDeferralLimit is the number of consecutive lock deferrals after which
	// step 2 runs `restic unlock` (stale locks only).
	lockDeferralLimit = 3
	// preflightMin and preflightSpan give the step 1 reschedule: 15 minutes plus
	// a per-device jitter of up to 45 more.
	preflightMin  = 15 * time.Minute
	preflightSpan = 45 * time.Minute
	// usageRefreshPerPass and usageRefreshBudget bound step 8 of one pass: at most
	// usageRefreshPerPass stats runs start, and none after usageRefreshBudget, so a
	// large fleet or a slow storage endpoint cannot keep one pass running past the
	// 30 minutes after which banner C07 calls the scheduler stopped. Devices left
	// over are counted in CycleReport.UsageDeferred and sampled by the next passes
	// (a sampled device is not due again for Config.UsageInterval).
	usageRefreshPerPass = 20
	usageRefreshBudget  = 5 * time.Minute
)

// schedulerSlotWait bounds how long one scheduler call (escrow cat config,
// usage stats) waits for a free concurrency slot (Config.MaxConcurrent, shared
// with the console's admin-path calls) before its own method timeout starts.
// A call that cannot get a slot in time is left for the next pass: a deferral,
// not a failure. A variable only so that a test can shorten it.
var schedulerSlotWait = 30 * time.Second

// CycleReport is what one scheduler pass did, in counts only.
type CycleReport struct {
	// Skipped is set when another process held the scheduler lease. A skipped pass
	// writes nothing to job_state.
	Skipped bool
	// Considered is the number of devices step 0 let through.
	Considered int
	// Preflight is the number of devices step 1 skipped (a backup is running or
	// a reschedule is pending).
	Preflight int
	// Sampled is the number of usage samples written (step 8).
	Sampled int
	// Deferred is the number of lock deferrals counted (step 2).
	Deferred int
	// Unlocked is the number of stale-lock unlocks run after repeated deferrals.
	Unlocked int
	// Failed is the number of devices whose usage refresh failed.
	Failed int
	// RetentionDue is the number of devices this pass saw with a forget, prune or
	// check due. The pass does not run them: the retention step does, beside the
	// pass (retention.go, ADR 0034), because a prune can outlast the 30 minutes
	// after which banner C07 calls a scheduler that has not finished stopped.
	RetentionDue int
	// EscrowVerified is the number of due escrowed keys this pass proved with
	// cat config (the escrow verifier, ADR 0030, escrowverify.go).
	EscrowVerified int
	// EscrowUnverified is the number of those verifications that did not succeed.
	EscrowUnverified int
	// EscrowDeferred is the number of due verifications left for a later pass
	// by the per-pass bound (escrowVerifyPerPass, escrowVerifyBudget), or all of
	// them when the verifier cannot run (no master key).
	EscrowDeferred int
	// UsageDeferred is the number of due usage refreshes left for a later pass by
	// the per-pass bound (usageRefreshPerPass, usageRefreshBudget), because no
	// concurrency slot came free within schedulerSlotWait, or because the device's
	// last stats run timed out a short while ago (delayUsage).
	UsageDeferred int
	// UsageTimedOut is the number of devices due for a usage refresh whose last
	// stats run timed out and that this pass did not measure, for whatever reason
	// (the delay, a running backup, a lease, a lock, no slot). With one of them
	// the pass is recorded as an error.
	UsageTimedOut int
	// LeaseLost is set when the scheduler lease could not be renewed during the
	// pass (another process took it): the pass stopped and wrote no job_state row.
	LeaseLost bool
	// ErrorClass is the dominant failure class (path-free), "" when none.
	ErrorClass restic.ErrorClass
}

// Loop runs the maintenance worker until ctx is done: it serves the admin-path
// socket (adminpath.Serve over the Worker as the Backend) and runs the
// scheduler every Config.TickEvery. It returns nil on a clean shutdown and an
// error when the socket server fails (the scheduler is then stopped too: a
// worker that cannot be reached by the console must not go quietly on, so the
// process exits and is restarted).
func (w *Worker) Loop(ctx context.Context) error {
	if w.cfg.SocketPath == "" {
		return cfgErr("SocketPath is required for Loop")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// stopping tells a download that ends in an error from now on that the shutdown
	// cut it (dumpEnd), so Drain removes the lock its killed restic left.
	w.stopping.Store(false)
	go func() {
		<-ctx.Done()
		w.stopping.Store(true)
	}()
	// A worker that died in the middle of a download (kill, power cut, a stop that did
	// not get to clean up) left a lock behind: removed once, in the background, a
	// short while after start (interruptedDumps).
	w.unlockInterruptedDumps(ctx)

	var wg sync.WaitGroup
	serveErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		err := adminpath.Serve(ctx, w.cfg.SocketPath, adminpath.Handler(w))
		serveErr <- err
		cancel()
	}()

	tick := time.NewTicker(w.cfg.TickEvery)
	defer tick.Stop()
	// The self-backup step (ADR 0029) runs beside the device pass, never inside
	// it: a backup or a weekly check --read-data can take longer than the 30
	// minutes after which C07 calls the scheduler stopped. It is started every
	// tick when none is running in this process and decides itself whether
	// anything is due. It runs restic only under selfSlotRoom, so beside
	// MaxStreams downloads it never holds the last free slot. That slot is not
	// this pass's alone: the device maintenance shares it, first come, with
	// browse, snapshots, the storage probe, escrow verify and purge.
	selfBackup := func() {
		if w.selfRunning.Load() {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.SelfBackupStep(ctx); err != nil && ctx.Err() == nil {
				w.log.Error("self backup step failed")
			}
		}()
	}
	// Device retention (forget, prune, check: retention.go, ADR 0034) runs
	// beside the pass for the same reason: one prune can take hours. One step at
	// a time in this process, bounded per step (retentionDevicesPerStep,
	// retentionStepBudget), holding at most one restic slot.
	retention := func() {
		if w.retentionRunning.Load() {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.RetentionStep(ctx); err != nil && ctx.Err() == nil {
				w.log.Error("device retention step failed")
			}
		}()
	}
	w.cycle(ctx) // one pass straight away: a restart must not wait a minute
	selfBackup()
	retention()
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-tick.C:
			w.cycle(ctx)
			selfBackup()
			retention()
		}
	}
	cancel()
	wg.Wait()
	if err := <-serveErr; err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("maintain: admin-path server: %w", err)
	}
	return nil
}

// The start-up unlock after an interrupted download (lab step 12: a worker stopped in
// the middle of a zip download left its restic lock in the device repository for
// days, because the idle watchdog's unlock dies with the process and nothing
// re-armed it). The console records no download as it starts, so the record used is
// what it writes when one fails: a restore_requests row of mode download_zip with a
// failure class and a finished_at (restores.failed; a worker that vanishes mid
// stream is class unavailable). Downloads that failed since the previous
// scheduler pass began belong to the process that died (that pass is the last thing
// the previous worker recorded); with no previous pass the last 24 hours count. The
// devices of those rows get one `restic unlock` (stale locks only) each, at most
// interruptedDumpDevices of them, in the background, after interruptedDumpDelay so
// that the console has recorded the failure of a worker restarted within a second.
// The delay and the unlocks end with Loop's context (a stop during them starts no
// restic run) as well as with Drain's, and Drain waits for them while they run.
// A download that failed for another reason (a browser that went away) leaves no
// stale lock, and unlock then removes nothing: the cost is one restic run.
const (
	interruptedDumpDevices  = 16
	interruptedDumpFallback = 24 * time.Hour
)

// interruptedDumpDelay is a variable so that a test can shorten it.
var interruptedDumpDelay = 30 * time.Second

// unlockInterruptedDumps reads when the previous scheduler pass began (it must run
// before this process's first pass overwrites it) and starts the background unlock.
func (w *Worker) unlockInterruptedDumps(ctx context.Context) {
	if w.inDrill() {
		return
	}
	since := w.clock().Add(-interruptedDumpFallback)
	if js, err := w.st.GetJobState(ctx, SchedulerJob); err == nil {
		switch {
		case js.LastStartedAt != nil:
			since = js.LastStartedAt.Add(-w.cfg.TickEvery)
		case js.LastFinishedAt != nil:
			since = js.LastFinishedAt.Add(-w.cfg.TickEvery)
		}
	}
	w.goBackground(func(bg context.Context) {
		// The delay and the unlocks end with Loop's context as well as with Drain's:
		// a stop within the delay starts no restic run, and Drain (tracked work) does
		// not wait out its grace for a wait that nobody needs any more.
		bg, stop := context.WithCancel(bg)
		defer stop()
		defer context.AfterFunc(ctx, stop)()
		timer := time.NewTimer(interruptedDumpDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-bg.Done():
			return
		}
		ids, err := w.interruptedDumps(bg, since)
		if err != nil {
			if bg.Err() == nil {
				w.log.Warn("interrupted downloads could not be looked up; their stale locks wait for the scheduled unlock step", attrClass(string(restic.ClassInternal)))
			}
			return
		}
		for _, id := range ids {
			if bg.Err() != nil {
				return
			}
			uctx, cancel := context.WithTimeout(bg, w.cfg.Timeouts.Unlock+closeTimeout)
			ur, err := w.unlock(uctx, id, false, triggerSchedule)
			cancel()
			switch {
			case err == nil && ur.Exit == 0:
				w.log.Info("stale lock removed after a download that failed before this start", attrDevice(id))
			case bg.Err() == nil:
				w.log.Warn("stale lock not removed after a download that failed before this start; the scheduled unlock step retries it",
					attrDevice(id), attrClass("dump_start_unlock"), attrExit(ur.Exit))
			}
		}
	})
}

// interruptedDumps lists the devices with a download that failed at or after since,
// at most interruptedDumpDevices, in id order.
func (w *Worker) interruptedDumps(ctx context.Context, since time.Time) ([]string, error) {
	var ids []string
	err := w.st.Read(ctx, func(tx *store.Tx) error {
		rows, err := tx.Query(`
			SELECT DISTINCT device_id FROM restore_requests
			WHERE mode = 'download_zip' AND error_class IS NOT NULL AND error_class <> '' AND finished_at >= ?
			ORDER BY device_id LIMIT ?`, since.UnixMilli(), interruptedDumpDevices)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

// cycle is RunOnce with the error logged: the loop must keep ticking.
func (w *Worker) cycle(ctx context.Context) {
	if _, err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
		w.log.Error("maintenance cycle failed")
	}
}

// RunOnce performs one scheduler pass (`cryo-console maintain --once`): it takes
// the maintenance-scheduler lease, applies steps 0 to 2 of architecture §7.3 to
// every device, performs step 8 (usage refresh) when due, counts the devices
// whose forget, prune or check is due (the retention step runs those, beside
// the pass: RetentionStep), and records the pass with store.RecordJobRun. A
// pass that finds the lease held elsewhere returns a CycleReport with Skipped set and writes nothing to job_state (C07
// reads that row, so only the lease holder may write it); it is logged locally.
// The returned error is non-nil only when the scheduler could not run at all
// (lease or database failure).
func (w *Worker) RunOnce(ctx context.Context) (CycleReport, error) {
	start := w.clock()
	var rep CycleReport
	got, err := w.st.AcquireJobLease(ctx, SchedulerJob, w.holder, w.leaseTTL())
	if err != nil {
		return rep, w.storeErr(ctx, err)
	}
	if !got {
		// The lease is held elsewhere. job_state is what banner C07 reads, and only
		// the lease holder may write it: a "skipped" row from this process would
		// refresh last_finished_at and overwrite the holder's "error" status, so a
		// failing scheduler would look alive. Log locally and write nothing.
		rep.Skipped = true
		w.log.Info("scheduler lease held by another process; pass skipped, job state untouched", attrOutcome("skipped"))
		return rep, nil
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		defer cancel()
		_ = w.st.ReleaseJobLease(rctx, SchedulerJob, w.holder)
	}()
	// The lease is renewed while the pass runs, so a long pass never outlives it
	// and lets a second maintain process start a pass of its own.
	outer := ctx
	ctx, stopPass := context.WithCancel(ctx)
	var lost atomic.Bool
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		w.renewLease(ctx, stopPass, &lost)
	}()
	defer func() { stopPass(); <-renewed }()
	leaseLost := func() bool {
		if !lost.Load() {
			return false
		}
		rep.LeaseLost = true
		w.log.Warn("scheduler lease lost during the pass; pass stopped, job state untouched", attrOutcome("skipped"))
		return true
	}

	cands, err := w.candidates(ctx)
	if err != nil {
		if leaseLost() {
			return rep, nil
		}
		w.recordJob(ctx, "error", string(restic.ClassInternal), start)
		return rep, w.storeErr(ctx, err)
	}
	// The escrow verifier first, over its own candidates (retired devices included),
	// bounded in count and time (escrowverify.go, ADR 0030).
	w.verifyEscrows(ctx, &rep)
	classes := make(restic.ErrorCounts)
	usageStart, usageRuns := w.clock(), 0
	for _, c := range cands {
		if ctx.Err() != nil {
			break
		}
		allow := usageRuns < usageRefreshPerPass && w.clock().Sub(usageStart) < usageRefreshBudget
		if w.step(ctx, c, &rep, classes, allow) {
			usageRuns++
		}
	}
	if leaseLost() {
		return rep, nil
	}
	rep.ErrorClass = ""
	if rep.Failed > 0 {
		rep.ErrorClass = classes.Dominant()
	}
	status, class := "ok", ""
	if rep.Failed > 0 {
		status, class = "error", string(rep.ErrorClass)
	} else if rep.UsageTimedOut > 0 {
		status, class = "error", string(restic.ClassInternal) // the class the timeout itself was recorded with
	}
	w.recordJob(ctx, status, class, start)
	return rep, outer.Err()
}

// renewLease renews the scheduler lease every leaseRenewEvery until ctx ends.
// When the store says another holder has it, the pass is stopped (stop) and
// lost is set; a store error is retried at the next tick (the lease outlives
// several of them).
func (w *Worker) renewLease(ctx context.Context, stop context.CancelFunc, lost *atomic.Bool) {
	every := w.renewEvery
	if every <= 0 {
		every = w.leaseTTL() / 3
	}
	w.renewJobLease(ctx, SchedulerJob, w.leaseTTL(), every, stop, lost)
}

// renewJobLease renews the lease on job name for ttl every period until ctx
// ends; when the store says another holder has it, it stops the work (stop)
// and sets lost. A store error is retried at the next tick.
func (w *Worker) renewJobLease(ctx context.Context, name string, ttl, every time.Duration, stop context.CancelFunc, lost *atomic.Bool) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		got, err := w.st.AcquireJobLease(ctx, name, w.holder, ttl)
		if err == nil && !got {
			lost.Store(true)
			stop()
			return
		}
	}
}

// leaseTTL is how long one pass may hold the scheduler lease: long enough for a
// run of every per-method timeout, short enough that a crashed worker's lease
// frees itself.
func (w *Worker) leaseTTL() time.Duration {
	ttl := 10 * w.cfg.TickEvery
	if ttl < 10*time.Minute {
		ttl = 10 * time.Minute
	}
	return ttl
}

// recordJob stores the pass in job_state (architecture §7.5: maintenance health
// is job_state rows, which feed C07).
func (w *Worker) recordJob(ctx context.Context, status, class string, start time.Time) {
	end := w.clock()
	next := end.Add(w.cfg.TickEvery)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	err := w.st.RecordJobRun(rctx, SchedulerJob, store.JobRun{
		Status: status, ErrorClass: class, StartedAt: start, FinishedAt: end, NextDueAt: &next,
	})
	if err != nil {
		w.log.Error("job state not recorded")
	}
}

// candidate is one device row of step 0.
type candidate struct {
	deviceID        string
	nextForget      sql.NullInt64
	nextPrune       sql.NullInt64
	nextCheck       sql.NullInt64
	deferredCount   int
	lastUsageSample sql.NullInt64
}

// candidates is architecture §7.3 step 0 (applicability): the devices that
// satisfy store.MaintainableWhere, the one definition of "maintainable" (see
// store/maintainable.go for the conditions). The same predicate guards every
// retention entry point (openSession, Store.DeviceMaintainable) and feeds the
// state engine's facts (store.factLoader, MaintFacts), so a device this query
// leaves out is also refused by the RPC and never shows a forget overdue. The
// store has no method for this read, so it is a query through store.Read.
func (w *Worker) candidates(ctx context.Context) ([]candidate, error) {
	var out []candidate
	err := w.st.Read(ctx, func(tx *store.Tx) error {
		rows, err := tx.Query(`
			SELECT d.id, m.next_forget_after, m.next_prune_after, m.next_check_after, m.deferred_count,
			       (SELECT MAX(u.sampled_at) FROM usage_samples u WHERE u.device_id = d.id)
			FROM ` + store.MaintainableFrom + `
			WHERE ` + store.MaintainableWhere + `
			ORDER BY d.id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.deviceID, &c.nextForget, &c.nextPrune, &c.nextCheck, &c.deferredCount, &c.lastUsageSample); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// step applies steps 1, 2 and 8 to one candidate and counts it in RetentionDue
// when a forget, prune or check is due (the retention step runs those).
// allowUsage is false once the pass's usage bound is reached: a due refresh is
// then deferred to a later pass, as it is for a while after a timeout. It reports whether it started a
// usage refresh (a stats run), which is what the bound counts.
func (w *Worker) step(ctx context.Context, c candidate, rep *CycleReport, classes restic.ErrorCounts, allowUsage bool) bool {
	now := w.clock()
	rep.Considered++
	if c.due(now).any() {
		rep.RetentionDue++
	}
	usageDue := !c.lastUsageSample.Valid || now.Sub(time.UnixMilli(c.lastUsageSample.Int64)) >= w.cfg.UsageInterval
	if !usageDue {
		return false
	}
	timedOut, delayed := w.usageTimedOut(c.deviceID, now)
	if timedOut {
		rep.UsageTimedOut++ // taken back below when a run ends in something other than a timeout
	}
	if delayed {
		rep.UsageDeferred++
		return false
	}
	if !allowUsage {
		rep.UsageDeferred++
		return false
	}

	// Step 1: pre-flight. A running backup or a pending reschedule skips the
	// device; the retry time is 15 to 60 minutes out, jittered per device.
	if w.deferredByPreflight(ctx, c.deviceID, now) {
		rep.Preflight++
		return false
	}
	// Per-device lease (maintenance_schedule.lease_*).
	leased, err := w.leaseDevice(ctx, c.deviceID, now)
	if err != nil || !leased {
		return false
	}
	defer w.releaseDevice(ctx, c.deviceID)

	// Step 8: usage refresh. Step 2: a lock (exit 11) is a deferral, never a failure.
	// The call waits at most schedulerSlotWait for a concurrency slot before its own timeout.
	stats, err := w.statsSlot(ctx, adminpath.StatsRequest{
		DeviceRequest: adminpath.DeviceRequest{DeviceID: c.deviceID, RequestID: w.schedulerRequestID()},
		Mode:          restic.StatsRawData,
	}, schedulerSlotWait)
	var ae *adminpath.Error
	ended := func() { // the run ended by itself: an earlier timeout is over
		if timedOut {
			rep.UsageTimedOut--
			w.clearUsageTimeout(c.deviceID)
		}
	}
	switch {
	case err == nil:
		ended()
		if err := w.recordUsage(ctx, c.deviceID, stats); err != nil {
			rep.Failed++
			classes.Add(restic.ErrorEvent{Class: restic.ClassInternal})
			return true
		}
		rep.Sampled++
		if c.deferredCount > 0 {
			w.setDeferred(ctx, c.deviceID, 0, false)
		}
	case errors.As(err, &ae) && ae.Code == adminpath.CodeLocked:
		rep.Deferred++
		n := c.deferredCount + 1
		w.setDeferred(ctx, c.deviceID, n, true)
		if n >= lockDeferralLimit {
			if _, uerr := w.unlock(ctx, c.deviceID, false, triggerSchedule); uerr == nil {
				rep.Unlocked++
				w.setDeferred(ctx, c.deviceID, 0, false)
			}
		}
	case ctx.Err() != nil:
		return true
	case errors.As(err, &ae) && ae.Code == adminpath.CodeBusy:
		rep.UsageDeferred++ // no slot came free in time: next pass
		return true
	default:
		class := restic.ClassUnknown
		if errors.As(err, &ae) {
			if ae.Code == adminpath.CodeTimeout {
				// It used its whole time: starting over on the next pass would keep
				// a slot and the storage busy without end. Quick failures retry at once.
				w.delayUsage(c.deviceID, w.clock())
			} else {
				ended()
			}
			switch {
			case ae.Code == adminpath.CodeCustodyCustomerHeld:
				return true // the key is the customer's: not a failure (step 0 already filters these)
			case ae.Class != "":
				class = ae.Class
			default:
				class = restic.ClassInternal
			}
		}
		rep.Failed++
		classes.Add(restic.ErrorEvent{Class: class})
		w.log.Warn("usage refresh failed", attrDevice(c.deviceID), attrClass(string(class)))
	}
	return true
}

func (w *Worker) schedulerRequestID() string {
	return fmt.Sprintf("sched-%d", w.seq.Add(1))
}

// deferredByPreflight is architecture §7.3 step 1: it reports whether the device
// must be skipped now, and arms the reschedule when it must. The checks are the
// latest heartbeat's service_state = running and an open backup run.
func (w *Worker) deferredByPreflight(ctx context.Context, deviceID string, now time.Time) bool {
	w.mu.Lock()
	until, pending := w.retryAfter[deviceID]
	w.mu.Unlock()
	if pending {
		if now.Before(until) {
			return true
		}
		w.mu.Lock()
		delete(w.retryAfter, deviceID)
		w.mu.Unlock()
	}
	busy := false
	err := w.st.Read(ctx, func(tx *store.Tx) error {
		var state string
		switch err := tx.QueryRow(`SELECT service_state FROM device_presence WHERE device_id = ?`, deviceID).Scan(&state); {
		case err == nil:
			busy = state == "running"
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if busy {
			return nil
		}
		var one int
		switch err := tx.QueryRow(`SELECT 1 FROM runs WHERE device_id = ? AND kind = 'backup' AND finished_at IS NULL LIMIT 1`, deviceID).Scan(&one); {
		case err == nil:
			busy = true
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		return nil
	})
	if err != nil {
		return true // cannot tell: do not touch the repository this pass
	}
	if busy {
		w.mu.Lock()
		w.retryAfter[deviceID] = now.Add(preflightMin + jitter(deviceID, now, preflightSpan))
		w.mu.Unlock()
	}
	return busy
}

// delayUsage keeps the usage refresh off a device for 15 to 60 minutes after a
// stats run that timed out. It is apart from retryAfter, which also holds back
// the device's retention. In memory only.
func (w *Worker) delayUsage(deviceID string, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.usageAfter[deviceID] = now.Add(preflightMin + jitter(deviceID, now, preflightSpan))
}

// usageTimedOut reports whether the device's last stats run timed out, and
// whether it is still in the delay after that. The mark outlives the delay.
func (w *Worker) usageTimedOut(deviceID string, now time.Time) (timedOut, delayed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	until, ok := w.usageAfter[deviceID]
	return ok, now.Before(until)
}

func (w *Worker) clearUsageTimeout(deviceID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.usageAfter, deviceID)
}

// jitter is a stable pseudo-random duration in [0, span) from the device id and
// the time's hour, so a fleet does not retry in lockstep.
func jitter(deviceID string, now time.Time, span time.Duration) time.Duration {
	h := fnv.New64a()
	_, _ = h.Write([]byte(deviceID))
	_, _ = fmt.Fprintf(h, "/%d", now.Unix()/3600)
	return time.Duration(h.Sum64() % uint64(span))
}

// leaseDevice takes the per-device lease on maintenance_schedule.
func (w *Worker) leaseDevice(ctx context.Context, deviceID string, now time.Time) (bool, error) {
	return w.leaseDeviceAs(ctx, deviceID, w.holder, now)
}

// leaseDeviceAs takes the per-device lease for holder until now + leaseTTL. The
// retention step leases under a holder of its own (retentionHolder), so the
// pass's usage refresh, which leases as w.holder, cannot take or release a
// device whose retention is running in the same process.
func (w *Worker) leaseDeviceAs(ctx context.Context, deviceID, holder string, now time.Time) (bool, error) {
	var got bool
	until := now.Add(w.leaseTTL()).UnixMilli()
	err := w.st.Write(ctx, func(tx *store.Tx) error {
		res, err := tx.Exec(`UPDATE maintenance_schedule SET lease_holder = ?, lease_until = ?, updated_at = ?
			WHERE device_id = ? AND (lease_holder IS NULL OR lease_until <= ? OR lease_holder = ?)`,
			holder, until, tx.Now().UnixMilli(), deviceID, now.UnixMilli(), holder)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		got = n == 1
		return err
	})
	return got, err
}

func (w *Worker) releaseDevice(ctx context.Context, deviceID string) {
	w.releaseDeviceAs(ctx, deviceID, w.holder)
}

func (w *Worker) releaseDeviceAs(ctx context.Context, deviceID, holder string) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	_ = w.st.Write(rctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE maintenance_schedule SET lease_holder = NULL, lease_until = NULL, updated_at = ?
			WHERE device_id = ? AND lease_holder = ?`, tx.Now().UnixMilli(), deviceID, holder)
		return err
	})
}

// setDeferred writes the lock-deferral counter (architecture §7.3 step 2);
// stamp also sets last_deferred_at.
func (w *Worker) setDeferred(ctx context.Context, deviceID string, n int, stamp bool) {
	err := w.st.Write(ctx, func(tx *store.Tx) error {
		now := tx.Now().UnixMilli()
		if stamp {
			_, err := tx.Exec(`UPDATE maintenance_schedule SET deferred_count = ?, last_deferred_at = ?, updated_at = ? WHERE device_id = ?`,
				n, now, now, deviceID)
			return err
		}
		_, err := tx.Exec(`UPDATE maintenance_schedule SET deferred_count = ?, updated_at = ? WHERE device_id = ?`, n, now, deviceID)
		return err
	})
	if err != nil {
		w.log.Error("deferral counter not written", attrDevice(deviceID))
	}
}

// recordUsage is architecture §7.3 step 8: one usage_samples row per device per
// hour bucket (an idempotent upsert), source restic_stats. stats --mode
// raw-data gives the repository size, the blob count and the snapshot count;
// the restore size is not measured in v0.
func (w *Worker) recordUsage(ctx context.Context, deviceID string, s restic.StatsResult) error {
	return w.st.Write(ctx, func(tx *store.Tx) error {
		now := tx.Now()
		bucket := now.Truncate(time.Hour).UnixMilli()
		_, err := tx.Exec(`INSERT INTO usage_samples (device_id, sampled_at, repo_bytes, restore_size_bytes, snapshot_count, blob_count, source, created_at, updated_at)
			VALUES (?, ?, ?, NULL, ?, ?, 'restic_stats', ?, ?)
			ON CONFLICT(device_id, sampled_at) DO UPDATE SET repo_bytes = excluded.repo_bytes, snapshot_count = excluded.snapshot_count,
				blob_count = excluded.blob_count, updated_at = excluded.updated_at`,
			deviceID, bucket, int64(s.TotalSize), s.SnapshotsCount, int64(s.TotalBlobCount), now.UnixMilli(), now.UnixMilli())
		return err
	})
}
