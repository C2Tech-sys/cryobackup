package agentapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/jobs"
	"github.com/c2tech-sys/cryobackup/internal/console/mail"
	"github.com/c2tech-sys/cryobackup/internal/console/notify"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/restic"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0042: a short gap in the heartbeat's backups_blocked field is not a recovery. These tests go
// through the real heartbeat and run handlers, the alarm-evaluator job and the notifier.

// gapLab is one enrolled, healthy device, an alert recipient and the alarm-evaluator.
type gapLab struct {
	*harness
	ctx       context.Context
	dev, tok  string
	host      string
	actor     store.AuditActor
	fake      *mail.FakeSender
	evaluator *jobs.AlarmEvaluator
	notifier  *notify.Notifier
}

func newGapLab(t *testing.T) *gapLab {
	t.Helper()
	return newLab(t, true)
}

// newBlankLab is the same lab with a device that never backed up, inside its first-backup grace.
func newBlankLab(t *testing.T) *gapLab {
	t.Helper()
	return newLab(t, false)
}

func newLab(t *testing.T, backedUp bool) *gapLab {
	t.Helper()
	h := newHarness(t)
	e := h.enrolled()
	ctx := context.Background()
	admin, err := h.st.CreateAdmin(ctx, store.Admin{Username: "gap", Email: "gap@example.test", Role: "owner", PasswordHash: "$argon2id$test"})
	if err != nil {
		t.Fatal(err)
	}
	l := &gapLab{harness: h, ctx: ctx, dev: e.DeviceID, tok: string(e.DeviceToken), fake: mail.NewFakeSender(),
		actor: store.AuditActor{AdminID: admin.ID, Username: "gap", Method: "api"}}
	d, err := h.st.GetDevice(ctx, store.ScopeAll(), l.dev)
	if err != nil {
		t.Fatal(err)
	}
	l.host = d.Hostname
	if _, err := h.st.CreateRecipient(ctx, store.ScopeAll(), store.RecipientInput{Name: "Gap", Address: "gap@example.test", Alerts: true, Recoveries: true}, l.actor); err != nil {
		t.Fatal(err)
	}
	n := &notify.Notifier{Store: h.st, Configured: true, ConsoleURL: "https://console.example.test/",
		Dispatch: &notify.Dispatcher{Store: h.st, Sender: l.fake, From: "CryoBackup <console@example.test>"}}
	l.notifier = n
	ev := &health.Evaluator{Store: h.st, Clock: h.clk.Now}
	l.evaluator = &jobs.AlarmEvaluator{Store: h.st, Notify: jobs.NotifyStep(n),
		View: func(ctx context.Context) (state.FleetView, error) { f, err := ev.Alarms(ctx); return f.View, err }}
	if backedUp {
		l.run(restic.OutcomeSuccess)
	}
	l.beat("")
	l.pass()
	l.mails(0, 0, "a healthy device")
	return l
}

// beat is one heartbeat, a minute after the one before.
func (l *gapLab) beat(b api.BackupsBlocked) {
	l.t.Helper()
	l.clk.Advance(time.Minute)
	hb := hbReq(l.harness)
	hb.DeviceTime, hb.BackupsBlocked = l.clk.Now(), b
	body, err := json.Marshal(hb)
	if err != nil {
		l.t.Fatal(err)
	}
	if r := l.do("POST", api.RouteHeartbeat, l.tok, body); r.code != http.StatusOK {
		l.t.Fatalf("heartbeat: %d %s", r.code, r.body)
	}
}

// run posts one finished backup run, a few seconds after whatever came before.
func (l *gapLab) run(outcome restic.Outcome) {
	l.t.Helper()
	l.clk.Advance(5 * time.Second)
	rec := l.harness.run(outcome, time.Second)
	if outcome == restic.OutcomeFailed {
		rec.ErrorClass = restic.ClassInternal
	}
	if r := l.do("POST", api.RouteRuns, l.tok, api.RunsRequest{Runs: []api.RunRecord{rec}}); r.code != http.StatusOK || !strings.Contains(string(r.body), string(api.RunCreated)) {
		l.t.Fatalf("run: %d %s", r.code, r.body)
	}
}

func (l *gapLab) pass() {
	l.t.Helper()
	if err := l.evaluator.Run(l.ctx); err != nil {
		l.t.Fatal(err)
	}
}

// sent counts the alerts and the recoveries that name the device.
func (l *gapLab) sent() (alerts, recoveries int) {
	for _, m := range l.fake.Sent() {
		switch {
		case m.Kind == mail.KindAlert && strings.Contains(m.Text, l.host):
			alerts++
		case m.Kind == mail.KindRecovery && strings.Contains(m.Text, l.host):
			recoveries++
		}
	}
	return
}

func (l *gapLab) mails(alerts, recoveries int, when string) {
	l.t.Helper()
	if a, r := l.sent(); a != alerts || r != recoveries {
		l.t.Fatalf("%s: %d alerts and %d recoveries, want %d and %d", when, a, r, alerts, recoveries)
	}
}

// openFailed is the id of the device's open FAILED episode, "" when there is none.
func (l *gapLab) openFailed() string {
	l.t.Helper()
	return l.open(state.StateFailed)
}

// open is the id of the device's open episode of alarm, "" when there is none.
func (l *gapLab) open(alarm state.State) string {
	l.t.Helper()
	eps, err := l.st.ListOpenEpisodes(l.ctx, store.ScopeAll())
	if err != nil {
		l.t.Fatal(err)
	}
	for _, e := range eps {
		if e.SubjectID == l.dev && e.AlarmType == string(alarm) {
			return e.ID
		}
	}
	return ""
}

// ack acknowledges or snoozes one of the device's alarms, FAILED when in names none.
func (l *gapLab) ack(in store.AckInput) {
	l.t.Helper()
	in.SubjectType, in.SubjectID = store.EpisodeDevice, l.dev
	if in.AlarmType == "" {
		in.AlarmType = "failed"
	}
	if _, err := l.st.CreateAck(l.ctx, store.ScopeAll(), in, l.actor); err != nil {
		l.t.Fatal(err)
	}
}

func (l *gapLab) acked() bool {
	l.t.Helper()
	return l.ackedAs("failed")
}

func (l *gapLab) ackedAs(alarm string) bool {
	l.t.Helper()
	acks, err := l.st.ListActiveAcks(l.ctx, store.ScopeAll())
	if err != nil {
		l.t.Fatal(err)
	}
	for _, a := range acks {
		if a.SubjectID == l.dev && a.AlarmType == alarm {
			return true
		}
	}
	return false
}

// verdict is what the board says about the device now.
func (l *gapLab) verdict() state.DeviceState {
	l.t.Helper()
	f, err := l.st.LoadDeviceFacts(l.ctx, store.ScopeAll(), l.dev)
	if err != nil || !f.Complete {
		l.t.Fatalf("facts: %v (%s)", err, f.LoadErrorClass)
	}
	return state.Classify(f, l.clk.Now())
}

// blockedAndAlerted raises the block and mails its one alert.
func (l *gapLab) blockedAndAlerted() string {
	l.t.Helper()
	l.beat(api.BlockedJournal)
	l.pass()
	l.mails(1, 0, "the block")
	id := l.openFailed()
	if id == "" {
		l.t.Fatal("no open FAILED episode")
	}
	return id
}

// quietFor runs a minute of passes n times, with a heartbeat of value b each when beats is set.
func (l *gapLab) quietFor(n int, beats bool, b api.BackupsBlocked) {
	l.t.Helper()
	for range n {
		if beats {
			l.beat(b)
		} else {
			l.clk.Advance(time.Minute)
		}
		l.pass()
	}
}

func TestBlockedFieldAlternatingForAnHourMailsOnce(t *testing.T) {
	l := newGapLab(t)
	episode := l.blockedAndAlerted()
	for i := range 60 {
		b := api.BlockedJournal
		if i%2 == 0 {
			b = ""
		}
		l.beat(b)
		l.pass()
		l.mails(1, 0, "alternating")
		if got := l.openFailed(); got != episode {
			t.Fatalf("minute %d: episode %q, want %q", i, got, episode)
		}
	}
	l.quietFor(11, true, "")
	l.mails(1, 1, "gone after the hour")
	l.quietFor(20, true, "")
	l.mails(1, 1, "long after")
}

func TestOneGapInBlockedKeepsTheAcknowledgement(t *testing.T) {
	l := newGapLab(t)
	episode := l.blockedAndAlerted()
	l.ack(store.AckInput{})
	l.beat("")
	l.pass()
	if v := l.verdict(); v.Primary != state.StateOK || v.Detail.BackupsBlocked != "" {
		t.Fatalf("the board must stop saying FAILED with the first heartbeat without the field: %s %v", v.Primary, v.Flags)
	}
	if !l.acked() || l.openFailed() != episode {
		t.Fatal("in the gap: the acknowledgement or the episode is gone")
	}
	l.quietFor(8, true, "")                              // nine minutes after the first heartbeat without it
	l.ack(store.AckInput{Note: "still being looked at"}) // the open alarm can still be acknowledged
	l.beat(api.BlockedJournal)
	l.pass()
	if !l.acked() || l.openFailed() != episode {
		t.Fatal("the field is back: the acknowledgement or the episode is gone")
	}
	l.mails(1, 0, "one gap")
}

func TestBlockedGoneForGoodResolvesOnceAfterTenMinutes(t *testing.T) {
	for name, beats := range map[string]bool{"heartbeats go on": true, "silent after the clear": false} {
		t.Run(name, func(t *testing.T) {
			l := newGapLab(t)
			l.blockedAndAlerted()
			l.ack(store.AckInput{})
			l.beat("") // the first heartbeat without the field
			l.pass()
			l.quietFor(9, beats, "") // nine minutes on: later heartbeats must not restart the ten
			if !l.acked() || l.openFailed() == "" {
				t.Fatal("closed before ten minutes")
			}
			l.mails(1, 0, "nine minutes")
			l.quietFor(1, beats, "")
			if l.acked() || l.openFailed() != "" {
				t.Fatal("still open after ten minutes")
			}
			l.mails(1, 1, "ten minutes")
			l.quietFor(5, beats, "")
			l.mails(1, 1, "after")
		})
	}
}

func TestAFailedRunBesideTheBlock(t *testing.T) {
	t.Run("the block ends first, then the run succeeds", func(t *testing.T) {
		l := newGapLab(t)
		episode := l.blockedAndAlerted()
		l.run(restic.OutcomeFailed)
		l.quietFor(1, true, api.BlockedJournal)
		l.quietFor(3, true, "") // the failed run still makes it FAILED
		l.run(restic.OutcomeSuccess)
		l.quietFor(1, true, "")
		if l.openFailed() != episode || l.verdict().Primary != state.StateOK {
			t.Fatal("a success within ten minutes of the block: the episode must still be held")
		}
		l.mails(1, 0, "held")
		l.quietFor(6, true, "") // nine minutes after the first heartbeat without the field
		l.mails(1, 0, "still held")
		l.quietFor(1, true, "")
		l.mails(1, 1, "ten minutes after the block")
	})
	t.Run("the run succeeds first, then the block ends", func(t *testing.T) {
		l := newGapLab(t)
		episode := l.blockedAndAlerted()
		l.run(restic.OutcomeFailed)
		l.quietFor(1, true, api.BlockedJournal)
		l.run(restic.OutcomeSuccess)
		l.quietFor(12, true, api.BlockedJournal)
		l.quietFor(9, true, "")
		if l.openFailed() != episode {
			t.Fatal("closed early")
		}
		l.mails(1, 0, "held")
		l.quietFor(2, true, "")
		l.mails(1, 1, "gone")
	})
	t.Run("no block in the last ten minutes: a success resolves at once", func(t *testing.T) {
		l := newGapLab(t)
		l.blockedAndAlerted()
		l.run(restic.OutcomeFailed)
		l.quietFor(12, true, "")
		l.mails(1, 0, "the failed run stands")
		l.run(restic.OutcomeSuccess)
		l.pass()
		l.mails(1, 1, "the success")
	})
}

func TestPausedAndRetiredDevicesAreNotHeld(t *testing.T) {
	for name, park := range map[string]func(*gapLab) error{
		"paused": func(l *gapLab) error {
			_, err := l.st.PauseDeviceAudited(l.ctx, store.ScopeAll(), l.dev, store.PauseRequest{Reason: "test"}, l.actor)
			return err
		},
		"retired": func(l *gapLab) error {
			_, err := l.st.RetireDeviceAudited(l.ctx, store.ScopeAll(), l.dev, store.RetireRequest{Reason: "test"}, l.actor)
			return err
		},
	} {
		for kind, lab := range map[string]func(*testing.T) *gapLab{"backed up": newGapLab, "never backed up": newBlankLab} {
			t.Run(name+", "+kind, func(t *testing.T) {
				l := lab(t)
				l.blockedAndAlerted()
				l.ack(store.AckInput{})
				l.quietFor(1, true, "")
				if err := park(l); err != nil {
					t.Fatal(err)
				}
				l.pass()
				if l.openFailed() != "" || l.open(state.StateBlank) != "" || l.acked() {
					t.Fatal("a parked device was held")
				}
				l.mails(1, 1, "parked")
			})
		}
	}
}

func TestAClockSetBackDoesNotHold(t *testing.T) {
	l := newGapLab(t)
	l.blockedAndAlerted()
	l.quietFor(1, true, "")
	l.mails(1, 0, "held")
	l.clk.Advance(-5 * time.Minute) // the recorded clear time is now in the future
	l.pass()
	if l.openFailed() != "" {
		t.Fatal("held on a clear time in the future")
	}
	l.mails(1, 1, "clock set back")
}

// A time sync that sets the clock back by a second, or by two minutes, inside the gap is no reason
// to mail a recovery: the alarm is held as before and closes when the gap has lasted.
func TestASmallClockStepBackStillHolds(t *testing.T) {
	for _, back := range []time.Duration{time.Second, 2 * time.Minute} {
		l := newGapLab(t)
		episode := l.blockedAndAlerted()
		l.beat("")
		l.clk.Advance(-back)
		l.pass()
		if l.openFailed() != episode {
			t.Fatalf("%v back: not held", back)
		}
		l.mails(1, 0, "a small step back")
		l.clk.Advance(back + 11*time.Minute)
		l.pass()
		if l.openFailed() != "" {
			t.Fatalf("%v back: still open after the gap", back)
		}
		l.mails(1, 1, "gone for good")
	}
}

// The digest made in the gap lists the open alarm as a warning; once the alarm has closed it does not.
// (The lab's other devices have alarms of their own, so the headline is tested in the notify package.)
func TestTheDigestInTheGapNamesTheOpenAlarm(t *testing.T) {
	l := newGapLab(t)
	l.blockedAndAlerted()
	l.beat("")
	g := &notify.Digester{Store: l.st, Dispatch: l.notifier.Dispatch, Configured: true, View: l.evaluator.View}
	c, err := g.PreviewDigest(l.ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, warnings, _ := strings.Cut(c.Text, "\nWarnings\n")
	warnings, _, _ = strings.Cut(warnings, "\nParked")
	if !strings.Contains(warnings, "[FAILED] "+l.host) || !strings.Contains(warnings, "The FAILED alarm is still open") {
		t.Fatalf("in the gap: %s\n%s", c.Subject, c.Text)
	}
	l.clk.Advance(11 * time.Minute)
	l.beat("")
	l.pass()
	if c, err = g.PreviewDigest(l.ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.Text, l.host) {
		t.Fatalf("after the gap: %s\n%s", c.Subject, c.Text)
	}
}

// The evaluator takes its time before it reads the store: a heartbeat that lands between the two
// carries a clear time later than the view's, which is not a clock set back.
func TestAClearBetweenTheViewAndThePassIsHeld(t *testing.T) {
	l := newGapLab(t)
	episode := l.blockedAndAlerted()
	l.evaluator.View = func(ctx context.Context) (state.FleetView, error) {
		at := l.clk.Now()
		l.beat("")
		f, err := (&health.Evaluator{Store: l.st, Clock: func() time.Time { return at }}).Alarms(ctx)
		return f.View, err
	}
	l.pass()
	if l.openFailed() != episode {
		t.Fatal("closed by the heartbeat that arrived during the evaluation")
	}
	l.mails(1, 0, "raced")
}

// An alarm that was never mailed (no relay then) is not mailed for the first time in a gap.
func TestAnUnmailedAlarmIsNotMailedInTheGap(t *testing.T) {
	l := newGapLab(t)
	l.notifier.Configured = false
	l.beat(api.BlockedJournal)
	l.pass()
	l.notifier.Configured = true
	l.quietFor(3, true, "")
	l.mails(0, 0, "in the gap")
	l.quietFor(1, true, api.BlockedJournal)
	l.mails(1, 0, "the block is back")
}

// A snooze that lapses in a gap must not mail a new alert for a device the board calls healthy.
func TestASnoozeThatLapsesInTheGapMailsNothing(t *testing.T) {
	t.Run("until the next success", func(t *testing.T) {
		l := newGapLab(t)
		l.blockedAndAlerted()
		l.ack(store.AckInput{UntilNextSuccess: true})
		l.run(restic.OutcomeSuccess)
		l.quietFor(3, true, "")
		l.mails(1, 0, "lapsed in the gap")
		l.quietFor(9, true, "")
		l.mails(1, 1, "gone")
	})
	t.Run("dated, and the field comes back", func(t *testing.T) {
		l := newGapLab(t)
		l.blockedAndAlerted()
		until := l.clk.Now().Add(150 * time.Second)
		l.ack(store.AckInput{SnoozeUntil: &until})
		l.quietFor(5, true, "")
		l.mails(1, 0, "lapsed in the gap")
		l.quietFor(1, true, api.BlockedJournal)
		l.mails(2, 0, "the snooze is over and the block is back")
	})
}

// A device that never backed up: the block alone ended its grace, so BLANK flaps with the field
// unless it is held like FAILED.
func TestBlockedAlternatingOnANeverBackedUpDeviceMailsOnce(t *testing.T) {
	l := newBlankLab(t)
	l.blockedAndAlerted()
	blank, failed := l.open(state.StateBlank), l.openFailed()
	if blank == "" {
		t.Fatal("no open BLANK episode")
	}
	for i := range 60 {
		b := api.BlockedJournal
		if i%2 == 0 {
			b = ""
		}
		l.beat(b)
		l.pass()
		l.mails(1, 0, "alternating inside the grace")
		if l.open(state.StateBlank) != blank || l.openFailed() != failed {
			t.Fatalf("minute %d: another episode", i)
		}
	}
	l.quietFor(11, true, "")
	l.mails(1, 1, "gone after the hour")
	if v := l.verdict(); v.Primary != state.StatePendingFirst || l.open(state.StateBlank) != "" {
		t.Fatalf("after the hold: %s, BLANK %q", v.Primary, l.open(state.StateBlank))
	}
}

func TestOneGapKeepsTheAcknowledgedBlank(t *testing.T) {
	l := newBlankLab(t)
	l.blockedAndAlerted()
	blank := l.open(state.StateBlank)
	l.ack(store.AckInput{AlarmType: "blank"})
	l.quietFor(9, true, "")
	if v := l.verdict(); v.Primary != state.StatePendingFirst {
		t.Fatalf("in the gap the board says %s, want PENDING_FIRST", v.Primary)
	}
	if !l.ackedAs("blank") || l.open(state.StateBlank) != blank {
		t.Fatal("in the gap: the acknowledgement or the episode is gone")
	}
	l.quietFor(1, true, api.BlockedJournal)
	if !l.ackedAs("blank") || l.open(state.StateBlank) != blank {
		t.Fatal("the field is back: the acknowledgement or the episode is gone")
	}
	l.mails(1, 0, "one gap")
}

// A first backup is a real recovery: nothing is held.
func TestTheFirstBackupInTheGapResolvesAtOnce(t *testing.T) {
	l := newBlankLab(t)
	l.blockedAndAlerted()
	l.quietFor(2, true, "")
	l.mails(1, 0, "held")
	l.run(restic.OutcomeSuccess)
	l.pass()
	if l.open(state.StateBlank) != "" || l.openFailed() != "" {
		t.Fatal("held although the first backup came in")
	}
	l.mails(1, 1, "the first backup")
	l.quietFor(12, true, "")
	l.mails(1, 1, "after")
}

func TestTheGraceThatEndsInTheGapKeepsOneEpisode(t *testing.T) {
	l := newBlankLab(t)
	deadline := l.verdict().Detail.GraceDeadline
	if deadline.IsZero() {
		t.Fatal("no first-backup deadline")
	}
	l.clk.Advance(deadline.Sub(l.clk.Now()) - 4*time.Minute)
	l.blockedAndAlerted()
	blank, failed := l.open(state.StateBlank), l.openFailed()
	l.ack(store.AckInput{AlarmType: "blank"})
	l.quietFor(6, true, "") // across the deadline
	if v := l.verdict(); v.Primary != state.StateBlank {
		t.Fatalf("past the grace the board says %s, want BLANK", v.Primary)
	}
	if l.open(state.StateBlank) != blank || !l.ackedAs("blank") {
		t.Fatal("past the grace: another BLANK episode, or the acknowledgement is gone")
	}
	l.quietFor(1, true, api.BlockedJournal)
	if l.open(state.StateBlank) != blank || l.openFailed() != failed || !l.ackedAs("blank") {
		t.Fatal("the field is back: another episode, or the acknowledgement is gone")
	}
	l.mails(1, 0, "the grace ended in the gap")
}

// A held BLANK is neither mailed for the first time nor re-armed.
func TestAHeldBlankMailsNothing(t *testing.T) {
	t.Run("never mailed", func(t *testing.T) {
		l := newBlankLab(t)
		l.notifier.Configured = false
		l.beat(api.BlockedJournal)
		l.pass()
		blank := l.open(state.StateBlank)
		l.notifier.Configured = true
		l.quietFor(3, true, "")
		l.mails(0, 0, "in the gap")
		if blank == "" || l.open(state.StateBlank) != blank {
			t.Fatal("in the gap: the BLANK episode is gone")
		}
		l.quietFor(1, true, api.BlockedJournal)
		l.mails(1, 0, "the block is back")
	})
	t.Run("a snooze that lapses", func(t *testing.T) {
		l := newBlankLab(t)
		l.blockedAndAlerted()
		until := l.clk.Now().Add(150 * time.Second)
		l.ack(store.AckInput{SnoozeUntil: &until}) // FAILED
		l.ack(store.AckInput{AlarmType: "blank", SnoozeUntil: &until})
		l.quietFor(5, true, "")
		l.mails(1, 0, "lapsed in the gap")
		l.quietFor(1, true, api.BlockedJournal)
		l.mails(2, 0, "the snooze is over and the block is back")
	})
}
