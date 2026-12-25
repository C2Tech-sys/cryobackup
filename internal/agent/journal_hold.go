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
//   - a run's row that could not be written, at its start or at its end, holds
//     them for journalHoldMin, doubling to journalHoldMax. Only a real start can
//     show that writing works again, so after the wait one is tried. A lost start
//     row is made good by the next row that is written, a lost result only by a
//     result that is stored (a good start says nothing about it: without this rule
//     a device that loses every result would run backup after backup, a minute
//     apart, and never alarm).
//
// Back up now is not held: it is tried once per press. A self-update is
// (updateHost.BackupDueWithin): an agent restarted on a damaged journal refuses to
// start, and so does the version a rollback would bring back.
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
	faultRow                             // a new run's row could not be written
	faultResult                          // a run's result could not be stored

	faultWrites = faultRow | faultResult
)

// journalHold is the state of one episode, from the first failure until nothing
// fails any more; the zero value is a journal that works. Guarded by Agent.mu.
type journalHold struct {
	bad       journalFault
	since     time.Time
	failures  int // in a row, of any kind
	wait      time.Duration
	notBefore time.Time // no scheduled start before it while a write is bad
	alarmed   bool
}

// verb words what fails, for the event.
func (h journalHold) verb() string {
	switch {
	case h.bad&faultRead == 0:
		return "written"
	case h.bad&faultWrites == 0:
		return "read"
	}
	return "read or written"
}

// journalFailed notes that one use of the journal failed. A failure that the
// service stop caused, or that comes after it, says nothing: nothing more is
// planned, and the next start checks the journal itself.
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
	if what != faultRead && !now.Before(h.notBefore) {
		h.wait = min(max(2*h.wait, journalHoldMin), journalHoldMax)
		h.notBefore = now.Add(h.wait)
	}
	alarm := !h.alarmed && h.failures >= journalAlarmAfter
	h.alarmed = h.alarmed || alarm
	s := *h
	a.mu.Unlock()

	if what != faultRead {
		a.log.Warn("scheduled backups are held: the journal cannot be written", "failures", s.failures,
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
	if h.bad&faultWrites == 0 {
		h.wait, h.notBefore = 0, time.Time{}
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
	h := a.jhold
	return h.bad&faultRead != 0 || h.bad&faultWrites != 0 && now.Before(h.notBefore)
}

// journalBad reports whether the journal has failed and not been seen to work
// since, also when the wait is over and the next try is still to come.
func (a *Agent) journalBad() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.jhold.bad != 0
}

// readFacts derives the scheduling facts from the journal, and whether any
// backup ever made a snapshot. An error means that neither is known: never "no
// runs". It reads both every time, so that a read that works is one a run's start
// can rely on.
func (a *Agent) readFacts(ctx context.Context) (f scheduler.Facts, hasSnapshot bool, err error) {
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
		a.journalFailed(ctx, faultRead)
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
	f, _, err := a.readFacts(ctx)
	return f, err
}

// The writes of a backup's row, each noted on the hold.

func (a *Agent) startRow(ctx context.Context, rec api.RunRecord) error {
	return a.noteRow(ctx, a.jr.StartRun(ctx, rec), faultRow, faultRow)
}

func (a *Agent) finishRow(ctx context.Context, rec api.RunRecord) error {
	return a.noteRow(ctx, a.jr.FinishRun(ctx, rec), faultResult, faultWrites)
}

// closedRow journals a run that never started restic (journal.InsertFinished):
// a new row and a result in one.
func (a *Agent) closedRow(ctx context.Context, rec api.RunRecord) error {
	return a.noteRow(ctx, a.jr.InsertFinished(ctx, rec), faultRow, faultWrites)
}

func (a *Agent) noteRow(ctx context.Context, err error, fault, disproves journalFault) error {
	if err != nil {
		a.journalFailed(ctx, fault)
	} else {
		a.journalWorked(disproves)
	}
	return err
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
