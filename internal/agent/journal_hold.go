package agent

import (
	"context"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/scheduler"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// The journal hold (ADR 0042).
//
// Whether a backup is due is worked out from the journal's backup rows at every
// plan. A journal that cannot be read then looks like a device that never backed
// up, and a row that cannot be written leaves the backup as due as it was: either
// way every plan starts a backup, and every end of one asks for the next plan. So
// a journal that fails holds the scheduled starts (schedule, catch-up, retry, boot
// and wake), in memory only, since the journal is what cannot be used:
//
//   - a failed read holds them until a read works. It needs no waiting time of
//     its own: the scheduler and the heartbeat each read about once a minute, and
//     a read starts nothing;
//   - a start that came to nothing holds them for journalHoldMin, doubling to
//     journalHoldMax: its row could not be written, or its facts could not be read
//     although the plan's could. A read that works proves nothing here (reads that
//     fail now and then would start run after run); only a row that is written
//     does, so after the wait one real start is tried;
//   - a result that could not be stored leaves its backup open in the journal, as
//     if it had never ended, and most schedules make it again. The agent keeps the
//     closing record and tries to store it on the same ladder, before it plans
//     anything. After a try that fails, a journal that still takes a whole run
//     (journal.ProbeRun) gives one start until the next try, if anything is due:
//     one bad row must not stop the backups for good. Nothing else changes: the
//     alarm and the ladder go on until the result is stored, or that of a newer
//     backup is, so a journal that loses every result gets one backup per step and
//     no loop. The service stop tries once more; after that the next start closes
//     the run as interrupted or abandoned.
//
// Back up now is not held: it is tried once per press. A self-update is, while a
// hold runs or the alarm is on (updateHost.BackupDueWithin): an agent restarted on
// a damaged journal refuses to start, and so does the version a rollback would
// bring back. One failure whose wait is over does not stop it: nothing may be due,
// or the device may be paused, and then nothing would ever show that the journal
// works.
//
// At the second failure in a row the agent says so: Event Log 1014, once per
// episode, and backups_blocked = journal in the heartbeat until the episode ends.

// eventJournalUnusable is Event Log 1014, an error: the scheduled backups are
// held because the journal cannot be read or written.
const eventJournalUnusable = 1014

const (
	journalHoldMin = time.Minute
	journalHoldMax = 30 * time.Minute
	// journalAlarmAfter is how many failures in a row make the alarm.
	journalAlarmAfter = 2
)

// journalFault is a set of the ways the journal fails.
type journalFault uint8

const (
	faultRead   journalFault = 1 << iota // the backup rows could not be read
	faultStart                           // a run gave up its start because of a failed read
	faultRow                             // a new run's row could not be written
	faultResult                          // a run's result could not be stored

	faultReads  = faultRead | faultStart
	faultWrites = faultRow | faultResult
	// faultHolds hold on the ladder, not until the next good read.
	faultHolds = faultStart | faultWrites
)

// journalHold is the state of one episode, from the first failure until nothing
// fails any more; the zero value is a journal that works. Guarded by Agent.mu.
type journalHold struct {
	bad       journalFault
	since     time.Time
	failures  int // in a row, of any kind
	wait      time.Duration
	notBefore time.Time // the next try while one of faultHolds is bad
	// startUntil: one start is allowed before it although a result is lost. It is
	// the notBefore of the step that gave it, and zero once used.
	startUntil time.Time
	alarmed    bool
}

// verb words what fails, for the event.
func (h journalHold) verb() string {
	switch {
	case h.bad&faultReads == 0:
		return "written"
	case h.bad&faultWrites == 0:
		return "read"
	}
	return "read or written"
}

// holds reports whether no scheduled backup may start at now. A lost result has
// no "after the wait": storing it again comes first, and gives the one start.
func (h journalHold) holds(now time.Time) bool {
	if h.bad&faultRead == 0 && now.Before(h.startUntil) {
		return false
	}
	return h.bad&(faultRead|faultResult) != 0 || h.bad&faultHolds != 0 && now.Before(h.notBefore)
}

// journalFailed notes that one use of the journal failed, with every fault that
// makes: it is one failure. A failure that the service stop caused, or that comes
// after it, says nothing: nothing more is planned, and the next start checks the
// journal itself.
func (a *Agent) journalFailed(ctx context.Context, what journalFault) {
	now := a.clock()
	a.mu.Lock()
	if ctx.Err() != nil || a.stopping {
		a.mu.Unlock()
		return
	}
	h := &a.jhold
	if h.bad == 0 {
		h.since = now
	}
	h.bad |= what
	h.failures++
	// A failure inside a running wait (a Back up now) does not lengthen it.
	if what&faultHolds != 0 && !now.Before(h.notBefore) {
		h.wait = min(max(2*h.wait, journalHoldMin), journalHoldMax)
		h.notBefore = now.Add(h.wait)
	}
	if what&faultResult != 0 {
		h.startUntil = time.Time{} // a run that ran past its step does not use the next one's start
	}
	// A check-in next to the service leaves the event to the service.
	alarm := !h.alarmed && h.failures >= journalAlarmAfter && !a.o.OneShot
	h.alarmed = h.alarmed || alarm
	s := *h
	a.mu.Unlock()

	if what&faultHolds != 0 {
		a.log.Warn("scheduled backups are held: the journal cannot be "+journalHold{bad: what}.verb(), "failures", s.failures,
			"next_try_in_s", int(s.notBefore.Sub(now)/time.Second))
	} else if s.failures == 1 {
		a.log.Warn("scheduled backups are held until the journal can be read")
	}
	if alarm {
		a.eventLog("error", eventJournalUnusable, "the agent's journal cannot be "+s.verb()+
			"; scheduled backups are held until it works again; check this device's disk and its free space")
		kick(a.kickHeartbeat)
	}
}

// journalWorked notes that a use of the journal succeeded, which ends the faults
// it disproves; the episode ends with the last one.
func (a *Agent) journalWorked(what journalFault) {
	a.mu.Lock()
	h := &a.jhold
	if h.bad&what == 0 {
		a.mu.Unlock()
		return
	}
	h.bad &^= what
	if h.bad&faultHolds == 0 {
		h.wait, h.notBefore, h.startUntil = 0, time.Time{}, time.Time{}
	}
	s := *h
	if s.bad == 0 {
		*h = journalHold{}
	}
	a.mu.Unlock()
	if s.bad != 0 {
		return
	}
	a.log.Info("the journal works again; scheduled backups resume", "held_for", a.clock().Sub(s.since).Round(time.Second).String())
	if s.alarmed {
		kick(a.kickHeartbeat)
	}
}

// journalHeld reports whether no scheduled backup may start at now.
func (a *Agent) journalHeld(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.jhold.holds(now)
}

// journalStopsUpdate reports whether a self-update has to wait at now: a hold
// runs, or the alarm is on. The one start a lost result leaves is for a backup, not
// for an update.
func (a *Agent) journalStopsUpdate(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.jhold.alarmed || a.jhold.bad&faultResult != 0 || a.jhold.holds(now)
}

// readFacts derives the scheduling facts from the journal, and whether any
// backup ever made a snapshot. An error means that neither is known: never "no
// runs". It reads both every time, so that a read that works is one a run's start
// can rely on. onError is what a failure means to the caller (faultRead, with
// faultStart for a scheduled run that then does not start).
func (a *Agent) readFacts(ctx context.Context, onError journalFault) (f scheduler.Facts, hasSnapshot bool, err error) {
	// The heartbeat, the planner input and a backup's start all come here on
	// goroutines Run started after it set a.sched; markSchedulerUp checks that
	// a.sched is set before it publishes it, so a call before Run cannot.
	a.markSchedulerUp()
	rows, err := a.jr.RecentRuns(ctx, restic.KindBackup, 100)
	if err == nil {
		hasSnapshot, err = a.jr.HasSnapshot(ctx)
	}
	if err == nil && a.o.journalReadFault != nil {
		err = a.o.journalReadFault()
	}
	if err != nil {
		a.log.Error("journal read failed", "err", err.Error())
		a.journalFailed(ctx, onError)
		return scheduler.Facts{}, false, err
	}
	a.journalWorked(faultRead)
	a.mu.Lock()
	pol := a.pol
	a.mu.Unlock()
	if pol == nil {
		pol = &api.PolicyResponse{}
	}
	return scheduler.FactsFromRuns(rows, pol.Policy), hasSnapshot, nil
}

// facts is readFacts without the snapshot question.
func (a *Agent) facts(ctx context.Context) (scheduler.Facts, error) {
	f, _, err := a.readFacts(ctx, faultRead)
	return f, err
}

// The writes of a backup's row, each noted on the hold.

// startRow opens a run's row (journal.StartRun).
func (a *Agent) startRow(ctx context.Context, rec api.RunRecord) error {
	return a.noteRow(ctx, a.jr.StartRun(ctx, rec))
}

// closedRow journals a run that never started restic (journal.InsertFinished).
func (a *Agent) closedRow(ctx context.Context, rec api.RunRecord) error {
	return a.noteRow(ctx, a.jr.InsertFinished(ctx, rec))
}

func (a *Agent) noteRow(ctx context.Context, err error) error {
	if err != nil {
		a.journalFailed(ctx, faultRow)
	} else {
		a.journalWorked(faultStart | faultRow)
	}
	return err
}

// finishRow stores a run's result (journal.FinishRun). One that is not stored is
// kept for retryLostResults. One that is stored ends the hold, and the older
// results still kept get their last try.
func (a *Agent) finishRow(ctx context.Context, rec api.RunRecord) error {
	a.lostMu.Lock()
	defer a.lostMu.Unlock()
	if err := a.jr.FinishRun(ctx, rec); err != nil {
		a.lost = append(a.lost, rec)
		a.journalFailed(ctx, faultResult)
		return err
	}
	if a.storeLost(ctx); len(a.lost) > 0 {
		a.log.Error("older results stay unknown until the next start closes their runs", "runs", len(a.lost))
		a.lost = nil
	}
	a.journalWorked(faultHolds)
	return nil
}

// retryLostResults tries again to store the results the journal did not take,
// when the hold's wait is over. The scheduler calls it before every plan.
func (a *Agent) retryLostResults(ctx context.Context, now time.Time) {
	a.mu.Lock()
	due := a.jhold.bad&faultResult != 0 && !now.Before(a.jhold.notBefore)
	a.mu.Unlock()
	if !due {
		return
	}
	a.lostMu.Lock()
	defer a.lostMu.Unlock()
	takesRuns := a.storeLost(ctx)
	if len(a.lost) == 0 {
		a.journalWorked(faultHolds)
		return
	}
	a.journalFailed(ctx, faultResult)
	if takesRuns {
		a.mu.Lock()
		a.jhold.startUntil = a.jhold.notBefore
		a.mu.Unlock()
	}
}

// storeLostAtStop is the last try, when no run and no loop is active any more.
func (a *Agent) storeLostAtStop(ctx context.Context) {
	a.lostMu.Lock()
	defer a.lostMu.Unlock()
	a.storeLost(ctx)
}

// storeLost tries to store every kept result once and keeps those that fail. The
// events of a run were written when it ended, except the 1013 of an interrupted
// one, which belongs to the process that closes the run (ADR 0038).
//
// After the first that fails it asks whether the journal takes a run at all, and
// returns that (true when nothing failed). If not, the rest is not tried: each try
// on a locked journal takes 5 seconds, and there can be many. The caller holds
// lostMu.
func (a *Agent) storeLost(ctx context.Context) (takesRuns bool) {
	var left []api.RunRecord
	for i, rec := range a.lost {
		if err := a.storeResult(ctx, rec); err != nil {
			if left = append(left, rec); len(left) > 1 {
				continue
			}
			a.log.Error("the result of a backup still cannot be stored", "run", rec.ID, "kept", len(a.lost), "err", err.Error())
			if perr := a.jr.ProbeRun(ctx); perr != nil {
				a.log.Error("the journal takes no run at all", "err", perr.Error())
				a.lost = append(left, a.lost[i+1:]...)
				return false
			}
			continue
		}
		a.log.Info("the result of a backup is stored now", "run", rec.ID, "outcome", string(rec.Outcome))
		if rec.Outcome == restic.OutcomeInterrupted {
			a.eventLog("warning", eventBackupInterrupted, backupInterruptedMessage(rec.Outcome))
		}
		kick(a.kickOutbox)
	}
	a.lost = left
	return true
}

// storeResult closes a run whose first try failed. A write that reported an error
// may have been stored all the same, and the damage may have taken the open row:
// both are looked up, so a run never gets a second result.
func (a *Agent) storeResult(ctx context.Context, rec api.RunRecord) error {
	err := a.jr.FinishRun(ctx, rec)
	if err == nil {
		return nil
	}
	switch row, found, rerr := a.jr.Run(ctx, rec.ID); {
	case rerr != nil:
		return err
	case !found:
		return a.jr.InsertFinished(ctx, rec)
	case row.FinishedAt != nil:
		return nil
	}
	return err
}

// checkInRetry is the wait between the two tries of a check-in's checkJournal.
const checkInRetry = 2 * time.Second

// checkJournal is what "cryo-agent check-in" does before its one heartbeat: a
// process of its own, it cannot see the service's hold, and a heartbeat without
// the reason would tell the console that the device is well. A try reads the facts
// and makes the writes of a run (journal.ProbeRun). Two failed tries make the
// heartbeat say journal; one may be a moment in which the service holds the lock.
// A journal that works costs nothing, one that fails at once 2 seconds, and one
// that stays locked 12 to 22: SQLite waits 5 seconds for each lock.
func (a *Agent) checkJournal(ctx context.Context) {
	try := func() error {
		if _, err := a.facts(ctx); err != nil {
			return err
		}
		err := a.jr.ProbeRun(ctx)
		if err != nil {
			a.log.Error("the journal cannot be written", "err", err.Error())
		}
		return err
	}
	err := try()
	if err != nil && sleepOrKick(ctx, checkInRetry, nil) {
		err = try()
	}
	if err != nil && ctx.Err() == nil {
		a.mu.Lock()
		a.jhold.bad, a.jhold.alarmed = a.jhold.bad|faultStart, true // a good read must not end it
		a.mu.Unlock()
	}
}

// backupsBlocked is the heartbeat's reason for starting no scheduled backup at
// all: a fault on the device, first match wins. The journal's is reported from
// the moment of its Event Log entry.
func (a *Agent) backupsBlocked() api.BackupsBlocked {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.stateErr != nil:
		return api.BlockedStateDir
	case a.repoMissing:
		return api.BlockedRepoKey
	case a.resticErr != nil:
		return api.BlockedRestic
	case a.jhold.alarmed:
		return api.BlockedJournal
	}
	return ""
}
