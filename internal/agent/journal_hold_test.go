package agent

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/diag"
	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/agent/scheduler"
	"github.com/c2tech-sys/cryobackup/internal/agent/supervisor"
	"github.com/c2tech-sys/cryobackup/internal/agent/updater"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// UP-I (ADR 0042): a journal that cannot be read or written holds the
// scheduled backups instead of starting one after the other, and says so.

// Faults put into the journal file from outside, as SQL, with the SQL that
// heals them.
type jFault struct{ name, breakSQL, healSQL string }

var (
	breakReads = jFault{"reads", "ALTER TABLE runs RENAME COLUMN reject_reason TO rr_gone",
		"ALTER TABLE runs RENAME COLUMN rr_gone TO reject_reason"}
	breakInserts = jFault{"inserts", "CREATE TRIGGER upi_ins BEFORE INSERT ON runs BEGIN SELECT RAISE(ABORT, 'disk full'); END",
		"DROP TRIGGER upi_ins"}
	breakFinishes = jFault{"finishes", "CREATE TRIGGER upi_fin BEFORE UPDATE OF finished_at ON runs BEGIN SELECT RAISE(ABORT, 'disk full'); END",
		"DROP TRIGGER upi_fin"}
	breakKV = jFault{"kv", `CREATE TRIGGER upi_kvi BEFORE INSERT ON kv BEGIN SELECT RAISE(ABORT, 'disk full'); END;
		CREATE TRIGGER upi_kvu BEFORE UPDATE ON kv BEGIN SELECT RAISE(ABORT, 'disk full'); END;
		CREATE TRIGGER upi_kvd BEFORE DELETE ON kv BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
		"DROP TRIGGER upi_kvi; DROP TRIGGER upi_kvu; DROP TRIGGER upi_kvd"}
)

// holdWait is how long these tests wait for something that must happen. It is
// long because it only runs out on a hang (then waitFor prints every
// goroutine): a loaded PC took more than 20 s for a step that takes 1.
const holdWait = 2 * time.Minute

// holdRig is a running agent whose first backup has succeeded, with a clock
// the test moves, a planner that looks about once a second, and a journal the
// test can break.
type holdRig struct {
	*powerRig
	t   *testing.T
	a   *Agent
	ev  *plbEventSink
	dir string
}

func newHoldRig(t *testing.T, mutate ...func(*Options)) *holdRig {
	t.Helper()
	h := &holdRig{t: t, ev: &plbEventSink{}}
	h.powerRig = newPowerRig(t, true, func(o *Options) {
		o.schedTick = 50 * time.Millisecond // the loop's floor is 1 s
		o.eventHook = h.ev.hook
		h.dir = o.StateDir
		for _, m := range mutate {
			m(o)
		}
	})
	h.a = h.r.a
	return h
}

func journalSQL(t *testing.T, a *Agent, q string) {
	t.Helper()
	db, err := sql.Open("sqlite", a.layout.JournalFile())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA busy_timeout=5000; " + q); err != nil {
		t.Fatal(err)
	}
}

func (h *holdRig) breakIt(f jFault) { h.t.Helper(); journalSQL(h.t, h.a, f.breakSQL) }
func (h *holdRig) heal(f jFault)    { h.t.Helper(); journalSQL(h.t, h.a, f.healSQL) }
func (h *holdRig) forward(d time.Duration) {
	h.offset.Add(int64(d))
	h.a.sched.Notify(scheduler.TriggerTick)
}

// tries counts the backups that got as far as their run row since the rig's
// first one: started, or given up because the row could not be written.
func (h *holdRig) tries() int {
	log := h.log.String()
	return strings.Count(log, "backup starting") + strings.Count(log, "run row could not be written") - 1
}

// settle gives a loop time to show itself: the planner is asked again and
// again, as every run's end asks it.
func (h *holdRig) settle() {
	for range 15 {
		h.a.sched.Notify(scheduler.TriggerTick)
		time.Sleep(50 * time.Millisecond)
	}
}

// ended waits until no run is active: a run that fails at its end has failed
// by then, so the test may move the clock.
func (h *holdRig) ended() {
	h.t.Helper()
	waitFor(h.t, "the end of the run", holdWait, updateHost{h.a}.Idle)
}

// want lets the active run end, settles and checks the number of tries.
func (h *holdRig) want(what string, n int) {
	h.t.Helper()
	h.ended()
	h.settle()
	if got := h.tries(); got != n {
		h.t.Fatalf("%s: %d backups tried, want %d", what, got, n)
	}
}

func (h *holdRig) waitTries(what string, n int) {
	h.t.Helper()
	waitFor(h.t, what, holdWait, func() bool { return h.tries() >= n })
}

func (h *holdRig) lastBlocked() api.BackupsBlocked {
	hb := h.fc.heartbeatList()
	return hb[len(hb)-1].BackupsBlocked
}

// The measured fault: after a good backup, one look at the schedule started
// backup after backup. Nothing is due here except in the "due" cases.
func TestABrokenJournalStartsNoBackupLoop(t *testing.T) {
	for _, c := range []struct {
		name  string
		fault *jFault
		due   bool
		tries int
	}{
		{"control, nothing due", nil, false, 0},
		{"control, due", nil, true, 1},
		{"reads fail, nothing due", &breakReads, false, 0},
		{"reads fail, due", &breakReads, true, 0},
		{"inserts fail, due", &breakInserts, true, 1},
		{"finishes fail, due", &breakFinishes, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHoldRig(t)
			leases := len(h.fc.leaseRequests())
			if c.fault != nil {
				h.breakIt(*c.fault)
			}
			if c.due {
				h.forward(25 * time.Hour)
			}
			if c.tries > 0 {
				h.waitTries("the one try", c.tries)
			}
			h.want("held", c.tries)
			if got := len(h.fc.leaseRequests()) - leases; got != c.tries {
				t.Errorf("%d start leases requested, want %d: none while held", got, c.tries)
			}
		})
	}
}

// A start refused before restic (here: the exclude file cannot be written)
// whose row is lost has no retry ladder to wait on: the hold is what stops it.
func TestARefusedStartWhoseRowIsLostIsHeld(t *testing.T) {
	h := newHoldRig(t)
	if err := os.Remove(h.a.layout.ExcludeFile()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.a.layout.ExcludeFile()+string(os.PathSeparator)+"x", 0o700); err != nil {
		t.Fatal(err)
	}
	refused := func() int { return strings.Count(h.log.String(), "backup refused before start") }
	h.breakIt(breakInserts)
	h.forward(25 * time.Hour)
	waitFor(t, "the refused start", holdWait, func() bool { return refused() >= 1 })
	h.ended()
	h.settle()
	if n := refused(); n != 1 {
		t.Fatalf("%d refused starts, want 1 and then a hold", n)
	}
	// Written again, the row's own backoff takes over and the hold is over.
	h.heal(breakInserts)
	h.forward(61 * time.Second)
	waitFor(t, "the second refused start", holdWait, func() bool { return refused() >= 2 })
	waitFor(t, "the end of the hold", holdWait, func() bool { return strings.Contains(h.log.String(), "the journal works again") })
}

// A read failure ends with the first good read, and the backup that was due
// all along runs then, as what it is: not the first of the device.
func TestAReadFailureEndsWithAGoodRead(t *testing.T) {
	h := newHoldRig(t)
	h.breakIt(breakReads)
	h.forward(25 * time.Hour)
	waitFor(t, "a heartbeat that says journal", holdWait, func() bool { return h.lastBlocked() == api.BlockedJournal })
	h.want("held", 0)
	h.heal(breakReads)
	waitFor(t, "the backup after the recovery", holdWait, func() bool { return len(h.fc.closedRuns()) == 2 })
	run := h.fc.closedRuns()[1]
	if run.Initial || run.Attempt != 1 || run.Trigger == api.TriggerManual || run.Outcome != restic.OutcomeSuccess {
		t.Errorf("run after the recovery = %+v", run)
	}
	waitFor(t, "a heartbeat without the reason", holdWait, func() bool { return h.lastBlocked() == "" })
	h.want("after the recovery", 1)
}

// A write failure ends with a good try. The tries come after 1, 2, 4 minutes.
func TestAWriteFailureIsTriedAgainOnTheLadderAndEndsWithAGoodStart(t *testing.T) {
	h := newHoldRig(t)
	h.breakIt(breakInserts)
	h.forward(25 * time.Hour)
	h.waitTries("the first try", 1)
	h.want("held for a minute", 1)
	h.forward(61 * time.Second)
	h.waitTries("the second try", 2)
	h.want("held for two minutes", 2)
	h.forward(61 * time.Second)
	h.want("one minute into the second wait", 2)
	h.heal(breakInserts) // healed, but nothing tries before the wait is over
	h.want("healed, still waiting", 2)
	h.forward(61 * time.Second)
	waitFor(t, "the backup after the recovery", holdWait, func() bool { return len(h.fc.closedRuns()) == 2 })
	waitFor(t, "a heartbeat without the reason", holdWait, func() bool { return h.lastBlocked() == "" })
	h.want("after the recovery", 3)
}

// Event Log 1014: on the second failure in a row, once per episode, no path;
// the heartbeat says journal from the same moment; an INFO line ends it.
func TestTheJournalAlarmIsWrittenOncePerEpisode(t *testing.T) {
	for _, f := range []jFault{breakReads, breakInserts, breakFinishes} {
		t.Run(f.name, func(t *testing.T) {
			h := newHoldRig(t)
			ended := func() int { return strings.Count(h.log.String(), "the journal works again") }
			for episode := 1; episode <= 2; episode++ {
				tries := h.tries()
				h.breakIt(f)
				h.forward(25 * time.Hour)
				if f.name != "reads" {
					h.waitTries("the first try", tries+1)
					h.want("the first failure", tries+1)
					if n := len(h.ev.with(1014)); n != episode-1 {
						t.Fatalf("episode %d: 1014 after one failure (%d in all)", episode, n)
					}
					if b := h.lastBlocked(); b != "" {
						t.Fatalf("the heartbeat says %q after one failure", b)
					}
					h.forward(61 * time.Second)
				}
				waitFor(t, "the event", holdWait, func() bool { return len(h.ev.with(1014)) == episode })
				waitFor(t, "a heartbeat that says journal", holdWait, func() bool { return h.lastBlocked() == api.BlockedJournal })
				h.forward(5 * time.Minute) // more failures, no more events
				h.settle()
				if got := h.ev.with(1014); len(got) != episode {
					t.Fatalf("1014 lines after more failures = %q, want %d", got, episode)
				}
				h.heal(f)
				h.forward(31 * time.Minute)
				waitFor(t, "the end of the episode in the log", holdWait, func() bool { return ended() == episode })
				waitFor(t, "a heartbeat without the reason", holdWait, func() bool { return h.lastBlocked() == "" })
				h.ended()
			}
			for _, l := range h.ev.with(1014) {
				if !strings.HasPrefix(l, "error 1014 ") {
					t.Errorf("event = %q, want an error", l)
				}
			}
			pltNoPath(t, h.ev.with(1014))
		})
	}
}

// Back up now is tried once per press, whatever the journal does.
func TestBackupNowIsTriedOncePerPressWhileTheJournalFails(t *testing.T) {
	for _, f := range []jFault{breakReads, breakInserts, breakFinishes} {
		t.Run(f.name, func(t *testing.T) {
			h := newHoldRig(t)
			h.breakIt(f)
			h.settle()
			for press := 1; press <= 2; press++ {
				h.fc.enqueue(command(press, api.CommandBackupNow, ""))
				h.waitTries("the press", press)
				h.want("after the press", press)
			}
			if f.name != "reads" {
				return
			}
			waitFor(t, "both runs at the console", holdWait, func() bool { return len(h.fc.closedRuns()) == 3 })
			if r := h.fc.closedRuns()[2]; r.Trigger != api.TriggerManual || r.Initial || r.Attempt != 1 || r.Outcome != restic.OutcomeSuccess {
				t.Errorf("run = %+v; want manual, success, not called the first", r)
			}
		})
	}
}

// The updater installs nothing while the journal fails, also when no backup
// is due: a restarted agent refuses a damaged journal.
func TestNoUpdateIsInstalledWhileTheJournalFails(t *testing.T) {
	for _, f := range []jFault{breakReads, breakInserts} {
		t.Run(f.name, func(t *testing.T) {
			h := newHoldRig(t)
			host := updateHost{h.a}
			due := func() bool { return host.BackupDueWithin(h.a.clock(), updater.BeforeBackup) }
			if due() {
				t.Fatal("a backup is due right after one")
			}
			h.breakIt(f)
			if f.name == "inserts" {
				h.fc.enqueue(command(1, api.CommandBackupNow, "")) // the failing try
				h.waitTries("the press", 1)
				waitFor(t, "idle", holdWait, host.Idle)
			}
			if !due() {
				t.Error("the updater may install while the journal fails")
			}
			h.forward(40 * time.Minute) // past any wait
			if f.name == "inserts" {
				// One failure whose wait is over does not stop updates for good
				// (nothing may be due, or the device paused); the alarm does.
				if due() {
					t.Error("a single failure still stops the updater after its wait")
				}
				h.fc.enqueue(command(2, api.CommandBackupNow, ""))
				h.waitTries("the second press", 2)
				h.ended()
				h.forward(40 * time.Minute)
			}
			if !due() {
				t.Error("the updater may install while the alarm is on")
			}
			h.heal(f)
			if f.name == "inserts" {
				h.fc.enqueue(command(3, api.CommandBackupNow, ""))
				waitFor(t, "the good try", holdWait, func() bool { return len(h.fc.closedRuns()) == 2 })
				waitFor(t, "idle", holdWait, host.Idle)
			}
			if due() {
				t.Error("the updater still waits after the recovery")
			}
		})
	}
}

// "cryo-agent status" claims no planned start while the backups are held,
// also when the plan in the journal could not be deleted.
func TestStatusClaimsNoPlannedStartWhileHeld(t *testing.T) {
	h := newHoldRig(t)
	planned := func() time.Time {
		rep, err := diag.Status(context.Background(), h.dir, h.a.clock())
		if err != nil {
			t.Fatal(err)
		}
		return rep.PlannedAt
	}
	waitFor(t, "the plan of the next backup", holdWait, func() bool { return !planned().IsZero() })
	h.breakIt(breakKV)
	h.breakIt(breakInserts)
	h.forward(25 * time.Hour)
	h.waitTries("the failing try", 1)
	h.settle()
	if at := planned(); !at.IsZero() {
		t.Errorf("status claims a start at %v while held", at)
	}
}

// The read a service stop cancels says nothing about the journal.
func TestAReadCancelledByTheStopIsNoJournalFailure(t *testing.T) {
	fc := newFakeConsole(t)
	fakerestic.Use(t, "backup_ok")
	o := fakeOptions(t, enroll(t, fc))
	ev := &plbEventSink{}
	o.eventHook = ev.hook
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, stop := context.WithCancel(context.Background())
	stop()
	for range 3 {
		if _, ok := a.plannerInput(ctx, time.Now()); ok {
			t.Fatal("the planner ran on a cancelled read")
		}
		if hb := a.buildHeartbeat(ctx); hb.BackupsBlocked != "" {
			t.Fatalf("a cancelled read is reported as %q", hb.BackupsBlocked)
		}
	}
	if got := ev.with(1014); len(got) != 0 {
		t.Errorf("a cancelled read wrote %q", got)
	}
	if _, ok := a.plannerInput(context.Background(), time.Now()); !ok {
		t.Error("the cancelled read holds the backups")
	}
}

// Every way a scheduled run ends whose row is lost: the next plan is held for
// a minute. None is planned as if nothing had happened.
func TestALostRowHoldsTheNextStart(t *testing.T) {
	scheduled := scheduler.Output{Action: scheduler.ActionStart, Trigger: api.TriggerBoot}
	for _, c := range []struct {
		name  string
		fault jFault
		cause error // ends the run's context before it starts
		lease int32
		fin   bool // a run reaches restic
	}{
		{"read fails after the plan", breakReads, nil, leaseGrant, false},
		{"run row", breakInserts, nil, leaseGrant, false},
		{"cancelled before restic", breakInserts, supervisor.ErrCancelled, leaseGrant, false},
		{"refused by the fleet cap", breakInserts, nil, leaseRefused, false},
		{"finish", breakFinishes, nil, leaseGrant, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fc := newFakeConsole(t)
			fc.leaseMode.Store(c.lease)
			fc.leaseRetryS.Store(1)
			fakerestic.Use(t, "backup_ok")
			o := fakeOptions(t, enroll(t, fc))
			now := time.Now()
			o.Clock = func() time.Time { return now }
			o.leaseWait = func(time.Duration) time.Duration { return 0 }
			a, err := New(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			journalSQL(t, a, c.fault.breakSQL)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if c.cause != nil {
				cancel(c.cause)
			}
			a.bootPending = false // as startBackup leaves it
			a.runBackup(ctx, newULID(), scheduled)
			if _, ok := a.plannerInput(context.Background(), now); ok {
				t.Error("the next start is planned at once")
			}
			if c.fault.name == "reads" {
				if n := len(fc.leaseRequests()); n != 0 {
					t.Errorf("%d leases requested for a start that is held", n)
				}
				journalSQL(t, a, c.fault.healSQL)
				rows, err := a.jr.RecentRuns(context.Background(), restic.KindBackup, 5)
				if err != nil || len(rows) != 0 {
					t.Errorf("rows = %+v, %v; a held start leaves none", rows, err)
				}
			}
			now = now.Add(61 * time.Second)
			if c.fin {
				if _, ok := a.plannerInput(context.Background(), now); ok {
					t.Error("a backup is planned although its last result is not stored")
				}
				journalSQL(t, a, c.fault.healSQL)
				a.retryLostResults(context.Background(), now)
			}
			in, ok := a.plannerInput(context.Background(), now)
			if !ok {
				t.Fatal("still held after a minute")
			}
			if in.BootPending == c.fin {
				t.Errorf("boot label pending = %v, want %v", in.BootPending, !c.fin)
			}
		})
	}
}
