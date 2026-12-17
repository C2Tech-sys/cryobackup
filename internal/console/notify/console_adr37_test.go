package notify

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/mail"
	"github.com/c2tech-sys/cryobackup/internal/console/probe"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0037: a critical banner of the console is an alarm episode of the subject "console", mailed
// after ConsoleMailAfter, with one recovery notice. Not knowing is no recovery.

const gatewayDown = "Gateway unreachable: no agent can back up. Last OK 3:00 PM CST."

// cw is a world whose view also carries the banners the test sets.
type cw struct {
	*world
	banners []state.Banner
	doubts  []state.Doubt
}

func newCW(t *testing.T) *cw {
	t.Helper()
	w := newWorld(t)
	w.recipient("ops@example.test", true, true)
	c := &cw{world: w}
	w.r.View = func(context.Context) (state.FleetView, error) { return c.view(), nil }
	return c
}

func (c *cw) view() state.FleetView {
	v := c.world.view()
	v.Banners = append([]state.Banner(nil), c.banners...)
	v.InDoubt = append([]state.Doubt(nil), c.doubts...)
	return v
}

func (c *cw) pass() PassResult {
	c.t.Helper()
	res, err := c.n.Pass(c.ctx, c.view())
	if err != nil {
		c.t.Fatalf("pass: %v", err)
	}
	return res
}

// show sets the banners of the next views, and clears their doubts.
func (c *cw) show(bs ...state.Banner) { c.banners, c.doubts = bs, nil }

// doubt sets the doubts of the next views (the banners stay as they are).
func (c *cw) doubt(ds ...state.Doubt) { c.doubts = ds }

func crit(id, text string) state.Banner {
	return state.Banner{ID: id, Severity: state.SeverityCritical, Text: text}
}
func warn(id, text string) state.Banner {
	return state.Banner{ID: id, Severity: state.SeverityAlarm, Text: text}
}

func (c *cw) consoleEpisodes() []store.Episode {
	c.t.Helper()
	all, err := c.st.ListOpenEpisodes(c.ctx, store.ScopeAll())
	if err != nil {
		c.t.Fatal(err)
	}
	var out []store.Episode
	for _, e := range all {
		if e.SubjectType == store.EpisodeConsole {
			out = append(out, e)
		}
	}
	return out
}

// mailed brings a condition to "alerted": the banner stands, two minutes pass, one alert goes out.
func (c *cw) mailed(b state.Banner) {
	c.t.Helper()
	c.show(b)
	c.pass()
	c.clk.Advance(ConsoleMailAfter)
	if res := c.pass(); res.Alerted != 1 || res.Sent != 1 {
		c.t.Fatalf("the alert of %s: %+v", b.ID, res)
	}
}

func (c *cw) subjects() []string {
	var s []string
	for _, m := range c.fake.Sent() {
		s = append(s, m.Subject)
	}
	return s
}

// Decision 2: an alert says what is wrong now. An upgrade starts the console before the worker, so the
// first pass can see the worker down; a pass later it answers. The episode ends with the first pass that
// has the evidence (the banner gone, nothing in doubt), long before two minutes: nothing is mailed.
func TestConsoleConditionGoneAfterTheFirstPassIsNotMailed(t *testing.T) {
	c := newCW(t)
	c.show(crit("C07", "Maintenance worker is not running."))
	c.pass()
	c.show() // the worker is up one pass later
	for i := 0; i < 8; i++ {
		c.clk.Advance(time.Minute)
		if res := c.pass(); res.Alerted != 0 || res.Messages != 0 {
			t.Fatalf("minute %d: mailed a condition that had ended: %+v", i+1, res)
		}
	}
	if eps := c.consoleEpisodes(); len(eps) != 0 {
		t.Fatalf("the episode outlived its evidence: %+v", eps)
	}
	if s := c.subjects(); len(s) != 0 {
		t.Fatalf("messages: %q, want none", s)
	}
}

// A doubt holds an open episode, opens none of its own, and is never mailed: with the banner gone and
// the condition in doubt for ten minutes, nothing goes out; when the doubt is gone the episode closes
// without a notice (its alert was never mailed).
func TestConsoleDoubtHoldsAnEpisodeWithoutMailingIt(t *testing.T) {
	c := newCW(t)
	c.show(crit("C07", "Maintenance worker is not running."))
	c.pass()
	c.show()
	c.doubt(state.Doubt{ID: "C07"})
	for i := 0; i < 10; i++ {
		c.clk.Advance(time.Minute)
		res := c.pass()
		if len(res.Sync.Closed) != 0 || res.Alerted != 0 || res.Messages != 0 || c.fake.Calls() != 0 {
			t.Fatalf("minute %d in doubt: %+v", i+1, res)
		}
	}
	if eps := c.consoleEpisodes(); len(eps) != 1 {
		t.Fatalf("episodes %+v, want the one held open", eps)
	}
	c.doubt()
	if res := c.pass(); len(res.Sync.Closed) != 1 || res.Messages != 0 || c.fake.Calls() != 0 {
		t.Fatalf("the doubt is gone: %+v", res)
	}
}

// A doubt alone opens nothing, whatever it is and however long it stands.
func TestConsoleDoubtAloneOpensNothing(t *testing.T) {
	c := newCW(t)
	c.doubt(state.Doubt{ID: "C01"}, state.Doubt{ID: "C05", Subject: state.SubjectGateway}, state.Doubt{ID: "C99"})
	for i := 0; i < 5; i++ {
		res := c.pass()
		if len(res.Sync.Opened) != 0 || res.Messages != 0 || len(c.consoleEpisodes()) != 0 {
			t.Fatalf("pass %d: %+v", i, res)
		}
		c.clk.Advance(ConsoleMailAfter)
	}
	if c.fake.Calls() != 0 {
		t.Fatalf("%d messages", c.fake.Calls())
	}
}

// An alert is due only while the banner is critical: an episode held open by a doubt, or by a warning,
// waits, and goes out when the banner is critical again.
func TestConsoleAlertWaitsWhileOnlyInDoubt(t *testing.T) {
	c := newCW(t)
	c.show(crit("C01", gatewayDown))
	c.pass()
	c.show()
	c.doubt(state.Doubt{ID: "C01"})
	c.clk.Advance(ConsoleMailAfter + time.Minute)
	if res := c.pass(); res.Alerted != 0 || res.Waiting != 1 {
		t.Fatalf("in doubt: %+v, want it waiting", res)
	}
	c.show(crit("C01", gatewayDown))
	if res := c.pass(); res.Alerted != 1 || res.Sent != 1 {
		t.Fatalf("critical again: %+v", res)
	}
}

// The same rule for a warning: an unmailed episode kept open by one, the alert waits
// while the condition is only a warning, and goes out when it is critical again.
func TestConsoleAlertWaitsUntilTheConditionIsCriticalAgain(t *testing.T) {
	for name, other := range map[string]state.Banner{"warning": warn("C11", "Database needs attention.")} {
		t.Run(name, func(t *testing.T) {
			c := newCW(t)
			c.show(crit("C11", "Database: integrity check failed."))
			c.pass()
			c.show(other)
			c.clk.Advance(ConsoleMailAfter + time.Minute)
			if res := c.pass(); res.Alerted != 0 || res.Waiting != 1 {
				t.Fatalf("not critical now: %+v, want it waiting", res)
			}
			c.show(crit("C11", "Database: integrity check failed."))
			c.clk.Advance(time.Minute)
			if res := c.pass(); res.Alerted != 1 || res.Sent != 1 {
				t.Fatalf("critical again: %+v, want one alert", res)
			}
		})
	}
}

// Decision 2: the episode opens at once and the alert is due at two minutes: 1:59 no, 2:00 yes.
func TestConsoleAlertIsDueAfterTwoMinutes(t *testing.T) {
	c := newCW(t)
	c.show(crit("C01", gatewayDown))
	res := c.pass()
	if len(res.Sync.Opened) != 1 || res.Sync.Opened[0].SubjectType != store.EpisodeConsole || res.Sync.Opened[0].AlarmType != "C01" || res.Waiting != 1 || res.Alerted != 0 || c.fake.Calls() != 0 {
		t.Fatalf("first pass %+v, calls %d", res, c.fake.Calls())
	}
	c.clk.Advance(ConsoleMailAfter - time.Second)
	if res := c.pass(); res.Alerted != 0 || res.Waiting != 1 || c.fake.Calls() != 0 {
		t.Fatalf("at 1:59 %+v, calls %d", res, c.fake.Calls())
	}
	c.clk.Advance(time.Second)
	res = c.pass()
	if res.Alerted != 1 || res.Sent != 1 || res.Waiting != 0 {
		t.Fatalf("at 2:00 %+v", res)
	}
	m := c.fake.Sent()[0]
	if m.Subject != "[CryoBackup] Gateway unreachable" || m.Kind != mail.KindAlert {
		t.Fatalf("subject %q kind %v", m.Subject, m.Kind)
	}
	for _, want := range []string{"Console\n", "[Gateway unreachable] since ", gatewayDown} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("text lacks %q:\n%s", want, m.Text)
		}
	}
	if strings.Contains(m.Text, "Acknowledge or snooze it") || !strings.Contains(m.Text, "cannot be acknowledged or snoozed") ||
		strings.Contains(m.HTML, "Acknowledge or snooze it") || !strings.Contains(m.HTML, "cannot be acknowledged or snoozed") {
		t.Errorf("the closing sentence of a console-only alert:\n%s", m.Text)
	}
	if !strings.Contains(m.HTML, gatewayDown) || !strings.Contains(m.HTML, "Gateway unreachable") {
		t.Errorf("the HTML lacks the title or the banner text:\n%s", m.HTML)
	}
	// Mailed once while it lasts.
	c.clk.Advance(time.Hour)
	if res := c.pass(); res.Messages != 0 || c.fake.Calls() != 1 {
		t.Fatalf("a later pass %+v, calls %d", res, c.fake.Calls())
	}
}

// A condition that ends before the two minutes is never mailed and owes no recovery.
func TestConsoleConditionEndedBeforeTwoMinutesIsSilent(t *testing.T) {
	c := newCW(t)
	c.show(crit("C07", "Maintenance worker is not running: retention, restore browsing and usage sampling are off."))
	c.pass()
	c.clk.Advance(90 * time.Second)
	if res := c.pass(); res.Waiting != 1 {
		t.Fatalf("at 1:30 %+v", res)
	}
	c.show()
	res := c.pass()
	if len(res.Sync.Closed) != 1 || res.Messages != 0 || res.Recovered != 0 {
		t.Fatalf("the end %+v", res)
	}
	c.clk.Advance(time.Hour)
	if res := c.pass(); res.Messages != 0 || c.fake.Calls() != 0 || len(c.deliveries()) != 0 {
		t.Fatalf("later %+v, calls %d, rows %d", res, c.fake.Calls(), len(c.deliveries()))
	}
}

// One recovery notice after a delivered alert, and not a second one.
func TestConsoleRecoveryNoticeOnce(t *testing.T) {
	c := newCW(t)
	c.mailed(crit("C01", gatewayDown))
	c.clk.Advance(3 * time.Minute)
	c.show()
	res := c.pass()
	if len(res.Sync.Closed) != 1 || res.Recovered != 1 || res.Sent != 1 {
		t.Fatalf("recovery pass %+v", res)
	}
	m := c.fake.Sent()[1]
	if m.Kind != mail.KindRecovery || m.Subject != "[CryoBackup] Resolved: gateway unreachable" {
		t.Fatalf("recovery message %q kind %v", m.Subject, m.Kind)
	}
	for _, want := range []string{"[RESOLVED] Gateway unreachable since ", "ended "} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("recovery text lacks %q:\n%s", want, m.Text)
		}
	}
	c.clk.Advance(time.Minute)
	if res := c.pass(); res.Messages != 0 || c.fake.Calls() != 2 {
		t.Fatalf("a second recovery pass %+v, calls %d", res, c.fake.Calls())
	}
}

// Decision 4: C03 and C06 open an episode and are never mailed; nor does their end send a recovery.
// C10 and C00 open nothing; warnings never open one.
func TestConsoleClasses(t *testing.T) {
	c := newCW(t)
	c.show(crit("C03", "Alert e-mail cannot be delivered: alarms may go unnoticed."), crit("C06", "Alerting is stalled."),
		crit("C10", "x"), crit("C00", "x"), warn("C01", "warning only"))
	res := c.pass()
	var types []string
	for _, e := range res.Sync.Opened {
		types = append(types, e.AlarmType)
	}
	sort.Strings(types)
	if strings.Join(types, ",") != "C03,C06" {
		t.Fatalf("opened %v, want C03 and C06", types)
	}
	c.clk.Advance(time.Hour)
	if res := c.pass(); res.Alerted != 0 || res.Messages != 0 || res.Waiting != 0 || c.fake.Calls() != 0 {
		t.Fatalf("an episode-only class was mailed: %+v", res)
	}
	if len(c.unnotified()) != 2 {
		t.Fatalf("%d unnotified episodes, want the two", len(c.unnotified()))
	}
	c.show()
	if res := c.pass(); len(res.Sync.Closed) != 2 || res.Messages != 0 || c.fake.Calls() != 0 || len(c.deliveries()) != 0 {
		t.Fatalf("their end %+v, calls %d", res, c.fake.Calls())
	}
}

// Decision 7: a critical banner this code does not know is mailed under its own text.
func TestConsoleUnknownCriticalBannerIsMailed(t *testing.T) {
	c := newCW(t)
	c.mailed(crit("C99", "Something new is wrong with the console."))
	m := c.fake.Sent()[0]
	if m.Subject != "[CryoBackup] Condition C99" || !strings.Contains(m.Text, "Something new is wrong with the console.") {
		t.Fatalf("message %q\n%s", m.Subject, m.Text)
	}
}

// A critical banner whose id the store would refuse as an alarm type (decision 7, L3) is mailed under a
// made-safe type: other characters become "_", the type is cut at 40, and the banner's own text goes out.
func TestConsoleOddBannerIdIsMailedUnderASafeType(t *testing.T) {
	long := "C" + strings.Repeat("x", 60)
	for _, tc := range []struct{ name, id, want string }{
		{"space and bang", "bad id!", "bad_id_"},
		{"dot", "a.b", "a_b"},
		{"non-ASCII: every byte is replaced", "übung", "__bung"},
		{"empty", "", "_"},
		{"too long", long, long[:40]},
		{"fits", "C99", "C99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCW(t)
			b := crit(tc.id, "Something odd is wrong with the console.")
			if got := ConsoleAlarmType(b); got != tc.want || !store.ValidConsoleAlarmType(got) {
				t.Fatalf("alarm type %q, want %q (valid)", got, tc.want)
			}
			c.mailed(b)
			eps := c.consoleEpisodes()
			if len(eps) != 1 || eps[0].AlarmType != tc.want {
				t.Fatalf("episodes %+v, want one of %q", eps, tc.want)
			}
			if m := c.fake.Sent()[0]; !strings.Contains(m.Text, "Something odd is wrong with the console.") || !strings.HasPrefix(m.Subject, "[CryoBackup] Condition ") {
				t.Fatalf("message %q\n%s", m.Subject, m.Text)
			}
			// It ends like any other: the banner gone, nothing in doubt, one recovery notice.
			c.clk.Advance(time.Minute)
			c.show()
			if res := c.pass(); len(res.Sync.Closed) != 1 || res.Recovered != 1 {
				t.Fatalf("the end: %+v", res)
			}
		})
	}
	// A C05 whose subject is odd keeps its "C05.<subject>" form, made safe.
	b := state.Banner{ID: "C05", Subject: "agent listener!", Severity: state.SeverityCritical, Text: "x"}
	if got := ConsoleAlarmType(b); got != "C05.agent_listener_" || !store.ValidConsoleAlarmType(got) {
		t.Fatalf("C05 type %q", got)
	}
	// A doubt of an odd id maps to the same type as its banner.
	c := newCW(t)
	c.show(crit("bad id!", "x"))
	c.pass()
	c.show()
	c.doubt(state.Doubt{ID: "bad id!"})
	if res := c.pass(); len(res.Sync.Closed) != 0 {
		t.Fatalf("the doubt of an odd id did not hold its episode: %+v", res)
	}
}

// A banner whose id is also a device state's name opens a console episode, never an acknowledgeable one.
func TestConsoleAlarmCannotBeAcknowledged(t *testing.T) {
	c := newCW(t)
	c.mailed(crit("C01", gatewayDown))
	for _, in := range []store.AckInput{
		{SubjectType: store.EpisodeConsole, SubjectID: store.ConsoleSubjectID, AlarmType: "C01"},
		{SubjectType: store.EpisodeDevice, SubjectID: "01TESTDEV00000000000000000", AlarmType: "C01"},
	} {
		if _, err := c.st.CreateAck(c.ctx, store.ScopeAll(), in, c.actor); err == nil {
			t.Errorf("an acknowledgement of %+v was accepted", in)
		}
	}
	if got := store.EpisodeAlarmTypes(store.EpisodeConsole); got != nil {
		t.Errorf("EpisodeAlarmTypes(console) = %v, want none", got)
	}
}

// C05 is one banner id for two certificates: two episodes, kept apart.
func TestConsoleCertificateEpisodesAreBySubject(t *testing.T) {
	c := newCW(t)
	gw := state.Banner{ID: "C05", Subject: state.SubjectGateway, Severity: state.SeverityCritical, Text: "Gateway certificate has expired: agents cannot back up through it."}
	ln := state.Banner{ID: "C05", Subject: state.SubjectAgentListener, Severity: state.SeverityCritical, Text: "Agent listener certificate expires in 3 days. Agents will stop checking in when it does."}
	c.show(gw, ln)
	res := c.pass()
	if len(res.Sync.Opened) != 2 || res.Sync.Opened[0].AlarmType != "C05.gateway" && res.Sync.Opened[1].AlarmType != "C05.gateway" {
		t.Fatalf("opened %+v", res.Sync.Opened)
	}
	c.clk.Advance(ConsoleMailAfter)
	res = c.pass()
	m := c.fake.Sent()[0]
	if res.Alerted != 2 || m.Subject != "[CryoBackup] 2 new alarms on the console" ||
		!strings.Contains(m.Text, gw.Text) || !strings.Contains(m.Text, ln.Text) {
		t.Fatalf("pass %+v message %q\n%s", res, m.Subject, m.Text)
	}
	// The gateway certificate is fixed: only its episode ends, and the listener's stays.
	c.clk.Advance(time.Minute)
	c.show(ln)
	res = c.pass()
	if len(res.Sync.Closed) != 1 || res.Sync.Closed[0].AlarmType != "C05.gateway" || len(c.consoleEpisodes()) != 1 {
		t.Fatalf("pass %+v", res)
	}
	if m := c.fake.Sent()[1]; m.Subject != "[CryoBackup] Resolved: certificate expiring" {
		t.Fatalf("recovery subject %q", m.Subject)
	}
}

// The ways a console episode stays open without its critical banner in the view (the condition still
// shown, at any severity), and what does not hold it. Each on its own; once none holds, the episode
// closes and one recovery notice goes out.
func TestConsoleKeepOpenReasons(t *testing.T) {
	gw := func(sev state.Severity) state.Banner {
		return state.Banner{ID: "C05", Subject: state.SubjectGateway, Severity: sev, Text: "Gateway certificate expires in 3 days."}
	}
	ln := state.Banner{ID: "C05", Subject: state.SubjectAgentListener, Severity: state.SeverityCritical, Text: "Agent listener certificate has expired."}
	cases := []struct {
		name   string
		open   state.Banner
		hold   []state.Banner
		closes bool // the held view does NOT keep it open (the opposite check)
	}{
		{"same banner at warning level", crit("C01", gatewayDown), []state.Banner{warn("C01", "Gateway unreachable.")}, false},
		{"unknown banner, same id at warning level", crit("C99", "x"), []state.Banner{warn("C99", "x")}, false},
		{"certificate: the same certificate at warning level", gw(state.SeverityCritical), []state.Banner{gw(state.SeverityAlarm)}, false},
		// A "not checked" twin is not the condition: what it leaves open the code that raises it says as a doubt.
		{"its not-checked twin does not hold it", crit("C01", gatewayDown), []state.Banner{warn("C01b", "Gateway not checked.")}, true},
		{"twin of a banner without a number does not hold it", crit("C07", "down"), []state.Banner{warn("C07b", "not checked")}, true},
		{"unknown banner, its twin does not hold it", crit("C99", "x"), []state.Banner{warn("C99b", "x")}, true},
		{"certificate: its not-checked twin does not hold it", gw(state.SeverityCritical), []state.Banner{{ID: "C05b", Subject: state.SubjectGateway, Severity: state.SeverityAlarm, Text: "x"}}, true},
		{"certificate: the other certificate does not hold it", gw(state.SeverityCritical), []state.Banner{ln}, true},
		{"certificate: another id does not hold it", gw(state.SeverityCritical), []state.Banner{crit("C06", "x")}, true},
		{"nothing relevant", crit("C01", gatewayDown), []state.Banner{warn("C10", "x"), warn("C11", "x"), crit("C03", "x")}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCW(t)
			c.mailed(tc.open)
			calls := c.fake.Calls()
			c.clk.Advance(10 * time.Minute)
			c.show(tc.hold...)
			res := c.pass()
			if tc.closes {
				if len(res.Sync.Closed) != 1 || res.Recovered != 1 {
					t.Fatalf("the held view should not keep it open: %+v", res)
				}
				return
			}
			if len(res.Sync.Closed) != 0 || res.Messages != 0 || c.fake.Calls() != calls || len(c.consoleEpisodes()) == 0 {
				t.Fatalf("lost sight of the condition was taken for its end: %+v", res)
			}
			c.clk.Advance(time.Minute)
			c.show()
			res = c.pass()
			if len(res.Sync.Closed) != 1 || res.Recovered != 1 || c.fake.Calls() != calls+1 || c.fake.Sent()[calls].Kind != mail.KindRecovery {
				t.Fatalf("with none left it should close and send one recovery: %+v", res)
			}
		})
	}
}

// A doubt keeps the open episode of its own condition and no other: the literal pairs below. Each
// is mailed first (so the end owes a recovery), then shown as a doubt only, then ended.
func TestConsoleDoubtKeepsItsOwnConditionOpen(t *testing.T) {
	gw := state.Banner{ID: "C05", Subject: state.SubjectGateway, Severity: state.SeverityCritical, Text: "Gateway certificate has expired."}
	ln := state.Banner{ID: "C05", Subject: state.SubjectAgentListener, Severity: state.SeverityCritical, Text: "Agent listener certificate has expired."}
	for _, tc := range []struct {
		name   string
		open   state.Banner
		doubt  state.Doubt
		alarm  string
		closes bool // the doubt is not this episode's: it closes
	}{
		{"C01 by its own doubt", crit("C01", gatewayDown), state.Doubt{ID: "C01"}, "C01", false},
		{"C02 by its own doubt", crit("C02", "Storage unreachable."), state.Doubt{ID: "C02"}, "C02", false},
		{"C08 by its own doubt", crit("C08", "No active devices enrolled."), state.Doubt{ID: "C08"}, "C08", false},
		{"C14 by its own doubt", crit("C14", "Daily digest was not delivered."), state.Doubt{ID: "C14"}, "C14", false},
		{"host_stalled by its own doubt", crit("host_stalled", "The host stalled."), state.Doubt{ID: "host_stalled"}, "host_stalled", false},
		{"worker mode by its own doubt", crit("worker_mode_mismatch", "Mismatch."), state.Doubt{ID: "worker_mode_mismatch"}, "worker_mode_mismatch", false},
		{"gateway certificate by its doubt", gw, state.Doubt{ID: "C05", Subject: state.SubjectGateway}, "C05.gateway", false},
		{"listener certificate by its doubt", ln, state.Doubt{ID: "C05", Subject: state.SubjectAgentListener}, "C05.agent_listener", false},
		{"gateway certificate, the listener's doubt", gw, state.Doubt{ID: "C05", Subject: state.SubjectAgentListener}, "C05.gateway", true},
		{"listener certificate, the gateway's doubt", ln, state.Doubt{ID: "C05", Subject: state.SubjectGateway}, "C05.agent_listener", true},
		{"gateway certificate, a C05 doubt without a subject", gw, state.Doubt{ID: "C05"}, "C05.gateway", true},
		{"C01, the doubt of C02", crit("C01", gatewayDown), state.Doubt{ID: "C02"}, "C01", true},
		{"C01, the doubt of its twin's id", crit("C01", gatewayDown), state.Doubt{ID: "C01b"}, "C01", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCW(t)
			c.mailed(tc.open)
			calls := c.fake.Calls()
			c.clk.Advance(10 * time.Minute)
			c.show()
			c.doubt(tc.doubt)
			res := c.pass()
			if tc.closes {
				if !closedOf(res, tc.alarm) || res.Recovered != 1 {
					t.Fatalf("a doubt of another condition held it: %+v", res)
				}
				return
			}
			if closedOf(res, tc.alarm) || res.Messages != 0 || c.fake.Calls() != calls {
				t.Fatalf("the doubt did not hold it: %+v", res)
			}
			c.doubt()
			if res := c.pass(); !closedOf(res, tc.alarm) || res.Recovered != 1 {
				t.Fatalf("without the doubt it should close: %+v", res)
			}
			if m := c.fake.Sent()[calls]; m.Kind != mail.KindRecovery {
				t.Fatalf("message %q", m.Subject)
			}
		})
	}
}

// A restart in the middle of a gateway outage: no recovery, no second alert, and the episode is the
// same one when the probes count up again. In the first minutes the new process has not run its probe
// (the view says C01 is in doubt, whatever the interval); the banner returns; the real end closes it.
func TestConsoleRestartMidOutage(t *testing.T) {
	c := newCW(t)
	c.mailed(crit("C01", gatewayDown))
	calls := c.fake.Calls()
	was := c.consoleEpisodes()[0]
	c.clk.Advance(30 * time.Minute)
	c.show() // the probe has failed no time yet: no banner at all, and the check says so
	c.doubt(state.Doubt{ID: "C01"})
	for i := 0; i < 20; i++ { // as long as an interval of 20 minutes
		c.clk.Advance(time.Minute)
		if res := c.pass(); len(res.Sync.Closed) != 0 || len(res.Sync.Opened) != 0 || c.fake.Calls() != calls {
			t.Fatalf("minute %d after the restart: %+v", i+1, res)
		}
	}
	c.show(crit("C01", gatewayDown)) // three failures counted again
	c.clk.Advance(time.Minute)
	res := c.pass()
	if len(res.Sync.Opened) != 0 || len(res.Sync.Closed) != 0 || res.Messages != 0 || c.fake.Calls() != calls {
		t.Fatalf("the banner is back: %+v", res)
	}
	if now := c.consoleEpisodes(); len(now) != 1 || now[0].ID != was.ID || !now[0].OpenedAt.Equal(was.OpenedAt) {
		t.Fatalf("episodes %+v, was %+v", now, was)
	}
	c.clk.Advance(time.Minute)
	c.show()
	if res := c.pass(); res.Recovered != 1 || c.fake.Calls() != calls+1 {
		t.Fatalf("the real end: %+v", res)
	}
}

// Console and device alarms of one pass share one message; the subject counts only.
// The console group comes first even when a customer sorts before the word "Console".
func TestConsoleAndDeviceInOneMessage(t *testing.T) {
	c := newCW(t)
	site := c.site("Acme Dental", 2)
	c.show(crit("C01", gatewayDown))
	c.pass()
	c.clk.Advance(ConsoleMailAfter)
	c.set(state.StateFailed, site[0], site[1])
	res := c.pass()
	if res.Alerted != 3 || res.Messages != 1 || res.Sent != 1 {
		t.Fatalf("pass %+v", res)
	}
	m := c.fake.Sent()[0]
	if m.Subject != "[CryoBackup] 3 new alarms: 1 on the console, 2 at 1 customer" {
		t.Fatalf("subject %q", m.Subject)
	}
	if i, j := strings.Index(m.Text, "\nConsole\n"), strings.Index(m.Text, "\nAcme Dental\n"); i < 0 || j < 0 || i > j {
		t.Fatalf("the console group should come first:\n%s", m.Text)
	}
	for _, want := range []string{"[Gateway unreachable] since ", gatewayDown, "[FAILED] ACM-PC-01", "Acknowledge or snooze a device or", "an alarm of the console cannot be"} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("text lacks %q:\n%s", want, m.Text)
		}
	}
	if strings.Contains(m.Subject, "Acme") || strings.Contains(m.Subject, "ACM-PC") {
		t.Errorf("a name in the subject: %q", m.Subject)
	}
	// Both end: one recovery notice for the three.
	c.clk.Advance(time.Minute)
	c.show()
	c.set(state.StateOK, site...)
	res = c.pass()
	if res.Recovered != 3 || res.Messages != 1 {
		t.Fatalf("recovery %+v", res)
	}
	if m := c.fake.Sent()[1]; m.Subject != "[CryoBackup] 3 alarms resolved: 1 on the console, 2 at 1 customer" || !strings.Contains(m.Text, "[RESOLVED] Gateway unreachable since ") {
		t.Fatalf("recovery %q\n%s", m.Subject, m.Text)
	}
}

// A message that carries no console alarm is the device message it always was: the exact bytes are
// pinned by the goldens (testdata/alert.*, recovery.*); here the pass-level subjects.
func TestConsoleFreeBatchKeepsTheDeviceWording(t *testing.T) {
	c := newCW(t)
	site := c.site("Summit Eye Care", 2)
	c.set(state.StateFailed, site...)
	c.show(warn("C01", "a warning only"), crit("C03", "never mailed"))
	c.pass()
	m := c.fake.Sent()[0]
	if m.Subject != "[CryoBackup] 2 new alarms at 1 customer" || strings.Contains(m.Text, "Console") || strings.Contains(m.HTML, "Console") ||
		!strings.Contains(m.Text, "Acknowledge or snooze it in the") {
		t.Fatalf("subject %q\n%s", m.Subject, m.Text)
	}
}

// Suspended customers mute their own alarms and never the console's.
func TestConsoleAlarmIsNotMutedBySuspendedCustomers(t *testing.T) {
	c := newCW(t)
	c.site("Northwind Dental", 1)
	c.muted[c.cust["Northwind Dental"]] = true
	c.mailed(crit("C01", gatewayDown))
	if res := c.pass(); res.Held != 0 {
		t.Fatalf("held %+v", res)
	}
}

// With no relay configured nothing is queued; what is still open goes out as one message when mail
// is set up.
func TestConsoleNoRelayThenRelay(t *testing.T) {
	c := newCW(t)
	c.n.Configured = false
	c.show(crit("C01", gatewayDown), crit("C07", "Maintenance worker is not running."))
	c.pass()
	c.clk.Advance(time.Hour)
	if res := c.pass(); res.Messages != 0 || c.fake.Calls() != 0 || len(c.deliveries()) != 0 || len(c.unnotified()) != 2 {
		t.Fatalf("no relay: %+v, calls %d, rows %d", res, c.fake.Calls(), len(c.deliveries()))
	}
	c.n.Configured = true
	c.clk.Advance(time.Minute)
	res := c.pass()
	if res.Alerted != 2 || res.Messages != 1 || c.fake.Calls() != 1 || c.fake.Sent()[0].Subject != "[CryoBackup] 2 new alarms on the console" {
		t.Fatalf("mail set up: %+v %v", res, c.subjects())
	}
	// One that ended while there was no relay owes nothing.
}

// An alert that ended while no relay was configured is never mailed, and owes no recovery.
func TestConsoleEndedWithoutRelayOwesNothing(t *testing.T) {
	c := newCW(t)
	c.n.Configured = false
	c.show(crit("C01", gatewayDown))
	c.pass()
	c.clk.Advance(time.Hour)
	c.show()
	c.pass()
	c.n.Configured = true
	c.clk.Advance(time.Minute)
	if res := c.pass(); res.Messages != 0 || c.fake.Calls() != 0 {
		t.Fatalf("%+v", res)
	}
}

// Two passes that overlap mail the console alarm once.
func TestConsoleOverlappingPassesMailOnce(t *testing.T) {
	c := newCW(t)
	c.show(crit("C01", gatewayDown))
	c.pass()
	c.clk.Advance(ConsoleMailAfter)
	var second PassResult
	c.n.beforeMark = func(string) error {
		c.n.beforeMark = nil
		var err error
		second, err = c.n.Pass(c.ctx, c.view())
		return err
	}
	first := c.pass()
	if c.fake.Calls() != 1 || second.Alerted != 1 || second.Sent != 1 || first.Alerted != 0 || first.Sent != 0 {
		t.Fatalf("first %+v second %+v calls %d", first, second, c.fake.Calls())
	}
}

// The retry of an alert whose banner has left the view: sent with the title alone while the episode
// is open; skipped as resolved once it closed.
func TestConsoleRetryWithTheBannerGoneFromTheView(t *testing.T) {
	c := newCW(t)
	c.show(crit("C01", gatewayDown))
	c.pass()
	c.clk.Advance(ConsoleMailAfter)
	c.fake.FailNext(1, &mail.SendError{Stage: mail.StageConnect, Class: mail.ClassTimeout, Temporary: true})
	if res := c.pass(); res.Failed != 1 {
		t.Fatalf("pass %+v", res)
	}
	c.show() // the view lost the banner, but the condition is in doubt: the episode is kept open
	c.doubt(state.Doubt{ID: "C01"})
	c.clk.Advance(time.Minute)
	if res := c.pass(); len(res.Sync.Closed) != 0 {
		t.Fatalf("pass %+v", res)
	}
	rr := c.retry()
	if rr.Sent != 1 {
		t.Fatalf("retry %+v", rr)
	}
	m := c.fake.Sent()[0]
	if m.Subject != "[CryoBackup] Gateway unreachable" || strings.Contains(m.Text, "no agent can back up") || !strings.Contains(m.Text, "[Gateway unreachable] since ") {
		t.Fatalf("retried message %q\n%s", m.Subject, m.Text)
	}

	// The same, but the episode has closed by the time of the retry: nothing is sent.
	d := newCW(t)
	d.show(crit("C01", gatewayDown))
	d.pass()
	d.clk.Advance(ConsoleMailAfter)
	d.fake.FailNext(1, &mail.SendError{Stage: mail.StageConnect, Class: mail.ClassTimeout, Temporary: true})
	d.pass()
	d.show()
	d.clk.Advance(time.Minute)
	d.pass()
	d.clk.Advance(time.Minute)
	if rr := d.retry(); rr.Sent != 0 || d.fake.Calls() != 1 {
		t.Fatalf("retry after the end %+v, calls %d", rr, d.fake.Calls())
	}
}

// A console alert that no recipient would receive (every row failed for good) leaves its end silent.
func TestConsoleRecoveryOnlyAfterADeliveredAlert(t *testing.T) {
	c := newCW(t)
	c.show(crit("C01", gatewayDown))
	c.pass()
	c.clk.Advance(ConsoleMailAfter)
	c.fake.FailNext(1, &mail.SendError{Stage: mail.StageRecipient, Class: mail.ClassRecipientRejected})
	if res := c.pass(); res.Failed != 1 {
		t.Fatalf("pass %+v", res)
	}
	c.show()
	c.clk.Advance(time.Minute)
	res := c.pass()
	if res.Recovered != 0 || res.RecoveryUnsent != 1 {
		t.Fatalf("recovery of an alert nobody received: %+v", res)
	}
}

// An unmuted pass with nothing but waiting episodes logs nothing (a held alarm alone is not news every minute).
func TestConsoleWaitingAloneDoesNotLog(t *testing.T) {
	c := newCW(t)
	c.show(crit("C01", gatewayDown))
	c.pass()
	if strings.Contains(c.logs.String(), "alert pass") {
		t.Fatalf("a waiting episode logged:\n%s", c.logs.String())
	}
	c.clk.Advance(ConsoleMailAfter)
	c.pass()
	if !strings.Contains(c.logs.String(), "alert pass") {
		t.Fatal("the mailing pass did not log")
	}
	c.noLeaks()
}

// Titles are one source: the board's label, in sentence case in the mail.
func TestConsoleTitlesFollowTheBoardLabels(t *testing.T) {
	for id, want := range map[string]string{
		"C01": "Gateway unreachable", "C04": "Agent API unreachable", "C07": "Maintenance worker down", "host_stalled": "Host stalled",
		"purge_not_finished": "Purge not finished", "C99": "Condition C99",
	} {
		if got := state.BannerTitle(id); got != want {
			t.Errorf("BannerTitle(%s) = %q, want %q", id, got, want)
		}
	}
	if lowerFirst("Agent API unreachable") != "agent API unreachable" || lowerFirst("API down") != "API down" {
		t.Error("lowerFirst")
	}
}

// End to end through the real evaluator (state.Evaluate under health.Evaluator): the gateway probe
// fails three times, the console mails after two minutes, the probe passes, one recovery follows.
func TestConsoleEndToEndThroughTheEvaluator(t *testing.T) {
	c := newCW(t)
	var gateway *state.ProbeRun
	view := func() state.FleetView {
		ev := evaluatorFor(c, func() state.ProbeFacts { // every check healthy (as in fixtures mode) but the gateway's
			p := health.FixtureProbes(c.clk.Now)()
			p.Gateway = gateway
			return p
		})
		f, err := ev.Alarms(c.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return f.View
	}
	probe := func(failures int) *state.ProbeRun {
		now := c.clk.Now()
		run := &state.ProbeRun{LastRunAt: state.Millis(now.UnixMilli()), ConsecutiveFailures: failures, CertNotAfter: state.Millis(now.Add(90 * 24 * time.Hour).UnixMilli())}
		if failures == 0 {
			run.LastOKAt = run.LastRunAt
		} else {
			run.LastOKAt = state.Millis(now.Add(-time.Hour).UnixMilli())
		}
		return run
	}
	pass := func() PassResult {
		t.Helper()
		res, err := c.n.Pass(c.ctx, view())
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	for failures := 0; failures <= 2; failures++ { // below the threshold: no banner, no episode
		gateway = probe(failures)
		if res := pass(); len(res.Sync.Opened) != 0 {
			t.Fatalf("%d failures opened %+v", failures, res.Sync.Opened)
		}
		c.clk.Advance(time.Minute)
	}
	gateway = probe(3)
	res := pass()
	if len(res.Sync.Opened) != 1 || res.Sync.Opened[0].AlarmType != "C01" || c.fake.Calls() != 0 {
		t.Fatalf("the third failure: %+v", res)
	}
	c.clk.Advance(ConsoleMailAfter)
	gateway = probe(5)
	if res := pass(); res.Alerted != 1 || res.Sent != 1 {
		t.Fatalf("two minutes later: %+v", res)
	}
	m := c.fake.Sent()[0]
	if m.Subject != "[CryoBackup] Gateway unreachable" || !strings.Contains(m.Text, "Gateway unreachable: no agent can back up.") {
		t.Fatalf("alert %q\n%s", m.Subject, m.Text)
	}
	c.clk.Advance(time.Minute)
	gateway = probe(0)
	if res := pass(); res.Recovered != 1 || res.Sent != 1 {
		t.Fatalf("the probe passes: %+v", res)
	}
	if m := c.fake.Sent()[1]; m.Subject != "[CryoBackup] Resolved: gateway unreachable" {
		t.Fatalf("recovery %q", m.Subject)
	}
	// A probe that is not checked (the prober stopped) is no recovery either.
	gateway = probe(3)
	c.clk.Advance(time.Minute)
	pass()
	c.clk.Advance(ConsoleMailAfter)
	gateway = probe(4)
	if res := pass(); res.Alerted != 1 {
		t.Fatalf("a second outage: %+v", res)
	}
	calls := c.fake.Calls()
	stale := probe(1)
	stale.LastRunAt = state.Millis(c.clk.Now().Add(-time.Hour).UnixMilli()) // no run for an hour: C01b
	gateway = stale
	c.clk.Advance(time.Minute)
	if res := pass(); len(res.Sync.Closed) != 0 || c.fake.Calls() != calls {
		t.Fatalf("a probe that stopped running was taken for a recovery: %+v", res)
	}
}

// evaluatorFor is the console's real evaluator over the test store, with the given probe facts.
func evaluatorFor(c *cw, probes func() state.ProbeFacts) *health.Evaluator {
	return &health.Evaluator{Store: c.st, Clock: c.clk.Now, MasterLoaded: func() bool { return true }, Probes: probes}
}

// closedOf reports whether the pass closed the console episode of alarm.
func closedOf(res PassResult, alarm string) bool {
	for _, e := range res.Sync.Closed {
		if e.SubjectType == store.EpisodeConsole && e.AlarmType == alarm {
			return true
		}
	}
	return false
}

// The agent listener's certificate runs out after the last passing self-probe: the view then shows C04
// and not C05 (EndpointBanners returns before it), and the open C05 alarm must not end with a "Resolved"
// at the moment the certificate expires. Through the real evaluator and the real endpoint banners.
func TestConsoleCertificateExpiringAfterTheLastProbeStaysOpen(t *testing.T) {
	c := newCW(t)
	notAfter := c.clk.Now().Add(5 * time.Minute)
	status := func() probe.Status { // the last run passed a minute ago and saw the certificate
		return probe.Status{Runs: true, Known: true, Interval: 3 * time.Minute, Started: c.clk.Now().Add(-time.Hour),
			Last: probe.Result{At: c.clk.Now().Add(-time.Minute), OK: true, NotAfter: notAfter}}
	}
	ev := evaluatorFor(c, health.FixtureProbes(c.clk.Now))
	ev.Endpoint = status
	pass := func() PassResult {
		t.Helper()
		f, err := ev.Alarms(c.ctx)
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.n.Pass(c.ctx, f.View)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	pass() // the certificate has five minutes left: C05 critical
	c.clk.Advance(ConsoleMailAfter)
	if res := pass(); res.Alerted != 1 || res.Sent != 1 {
		t.Fatalf("the certificate alert: %+v", res)
	}
	c.clk.Advance(5 * time.Minute) // the certificate has run out; the self-probe has not run since
	res := pass()
	if closedOf(res, "C05.agent_listener") || res.Recovered != 0 {
		t.Fatalf("the certificate expiry was taken for a recovery: %+v", res)
	}
	var types []string
	for _, e := range c.consoleEpisodes() {
		types = append(types, e.AlarmType)
	}
	sort.Strings(types)
	if strings.Join(types, ",") != "C04,C05.agent_listener" {
		t.Fatalf("open episodes %v, want C04 opened and the certificate's kept", types)
	}
}
