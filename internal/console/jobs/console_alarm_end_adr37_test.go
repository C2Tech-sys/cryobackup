package jobs

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/mail"
	"github.com/c2tech-sys/cryobackup/internal/console/notify"
	"github.com/c2tech-sys/cryobackup/internal/console/probe"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0037 decision 3, end to end: the real HealthProber, health.Evaluator, Notifier and store, one
// fake clock. An open console alarm ends only when the newest check of its condition passed, however the
// console restarted or crashed and whatever the probe interval; and it can end.

type alarmRig struct {
	*proberRig
	t    *testing.T
	n    *notify.Notifier
	ev   *health.Evaluator
	fake *mail.FakeSender
	t0   time.Time
	ep   func() probe.Status // the agent endpoint's self-probe; nil: healthy
	// lastView is the view of the newest pass.
	lastView state.FleetView
}

func newAlarmRig(t *testing.T, interval time.Duration) *alarmRig {
	t.Helper()
	r := newProberRig(t, false)
	v := &alarmRig{proberRig: r, t: t, fake: mail.NewFakeSender(), t0: r.clk.Now()}
	r.hp.Interval = interval
	r.hp.Started = r.clk.Now()
	adm, err := r.st.CreateAdmin(r.ctx, store.Admin{Username: "root", Email: "root@example.test", Role: "owner", PasswordHash: "$argon2id$test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.CreateRecipient(r.ctx, store.ScopeAll(), store.RecipientInput{Name: "Ops", Address: "ops@example.test", Alerts: true, Recoveries: true},
		store.AuditActor{AdminID: adm.ID, Username: "root", Method: "api"}); err != nil {
		t.Fatal(err)
	}
	v.wire(true)
	return v
}

// wire builds the notifier and the evaluator of one console process over the current prober.
func (v *alarmRig) wire(mailConfigured bool) {
	log := logx.New(v.logs, logx.LevelDebug)
	v.n = &notify.Notifier{Store: v.st, Configured: mailConfigured, Log: log,
		Dispatch: &notify.Dispatcher{Store: v.st, Sender: v.fake, From: "CryoBackup <c@example.test>", Log: log}}
	v.ev = &health.Evaluator{Store: v.st, Clock: v.clk.Now, MasterLoaded: func() bool { return true },
		Probes: func() state.ProbeFacts {
			p := v.hp.Facts()
			p.Digest = &state.DigestFacts{NotInBuild: true}
			p.Database.SelfBackup = &state.SelfBackupFacts{NotInBuild: true}
			p.LoginFile = &state.LoginFileFacts{}
			return p
		},
		Endpoint: func() probe.Status {
			if v.ep != nil {
				return v.ep()
			}
			return probe.Status{Runs: true, Known: true, Interval: 3 * time.Minute, Started: v.clk.Now().Add(-time.Hour),
				Last: probe.Result{At: v.clk.Now(), OK: true, NotAfter: v.clk.Now().Add(900 * time.Hour)}}
		}}
}

// restart is a new process: a new prober (its facts start from zero) and a new notifier over the same store.
// crash leaves the dead process's probe lease behind, with leaseLeft of it to run.
func (v *alarmRig) restart(leaseLeft time.Duration) {
	old := v.hp
	old.Stop()
	if leaseLeft > 0 {
		if got, err := v.st.AcquireJobLease(v.ctx, ProbeLease, "dead-process", leaseLeft); err != nil || !got {
			v.t.Fatal(got, err)
		}
	}
	nh := &HealthProber{Store: v.st, Backend: v.be, Master: v.mk, Clock: v.clk.Now, Started: v.clk.Now(), Interval: old.Interval, Log: old.Log,
		Gateway: old.Gateway, SMTP: old.SMTP}
	v.hp = nh
	v.t.Cleanup(nh.Stop)
	v.wire(v.n.Configured)
}

// pass is one evaluator pass: the heartbeats the runner would have written, the view, the notifier.
func (v *alarmRig) pass() notify.PassResult {
	v.t.Helper()
	at := v.clk.Now()
	for _, j := range []string{NameAlarmEvaluator, NameAlarmEvaluatorOK, health.SchedulerJob} {
		if err := v.st.RecordJobRun(v.ctx, j, store.JobRun{Status: "ok", StartedAt: at, FinishedAt: at}); err != nil {
			v.t.Fatal(err)
		}
	}
	f, err := v.ev.Alarms(v.ctx)
	if err != nil {
		v.t.Fatal(err)
	}
	v.lastView = f.View
	res, err := v.n.Pass(v.ctx, f.View)
	if err != nil {
		v.t.Fatal(err)
	}
	return res
}

// loop runs d of console time: a prober tick every interval, an evaluator pass every minute (30 s after
// the minute, so a tick and a pass never share an instant).
func (v *alarmRig) loop(d time.Duration, each func(elapsed time.Duration)) {
	v.t.Helper()
	start := v.clk.Now()
	next := time.Duration(0)
	for el := time.Duration(0); el < d; el += time.Minute {
		if each != nil {
			each(v.clk.Now().Sub(start))
		}
		if v.clk.Now().Sub(start) >= next {
			v.run(v.t)
			next += v.hp.interval()
		}
		v.clk.Advance(30 * time.Second)
		v.pass()
		v.clk.Advance(30 * time.Second)
	}
}

func (v *alarmRig) subjects() []string {
	var s []string
	for _, m := range v.fake.Sent() {
		s = append(s, m.Subject)
	}
	return s
}

// want fails unless exactly these subjects went out, in order.
func (v *alarmRig) want(what string, subjects ...string) {
	v.t.Helper()
	if got := v.subjects(); strings.Join(got, "|") != strings.Join(subjects, "|") {
		v.t.Fatalf("%s: messages %q, want %q", what, got, subjects)
	}
}

const (
	mailGatewayDown      = "[CryoBackup] Gateway unreachable"
	mailGatewayResolved  = "[CryoBackup] Resolved: gateway unreachable"
	mailCertificate      = "[CryoBackup] Certificate expiring"
	mailCertificateEnded = "[CryoBackup] Resolved: certificate expiring"
)

func (v *alarmRig) worker(up bool) {
	if up {
		v.be.Errors = nil
		return
	}
	v.be.Errors = map[string]error{adminpath.MethodPing: adminpath.ErrUnavailable, adminpath.MethodCatConfig: adminpath.ErrUnavailable}
}

// A console that has settled has nothing in doubt: a doubt that never ends would hold an alarm forever.
func TestAlarmRigHealthyConsoleHasNothingInDoubt(t *testing.T) {
	for _, iv := range []time.Duration{time.Minute, 5 * time.Minute} {
		v := newAlarmRig(t, iv)
		v.loop(3*iv+2*time.Minute, nil)
		if d := v.lastView.InDoubt; len(d) != 0 {
			t.Fatalf("interval %v: a healthy console, after %v, has %v in doubt (banners %v)", iv, 3*iv+2*time.Minute, d, v.lastView.Banners)
		}
		v.want("a healthy console")
	}
}

// The gateway is stopped; the alert goes out; the console restarts cleanly (its probe facts start from
// zero) at every interval the prober can have; the gateway is still down: no recovery, no second alert,
// whatever the interval. The gateway answers: one recovery.
func TestAlarmGatewayOutageAcrossACleanRestart(t *testing.T) {
	for _, iv := range []time.Duration{time.Minute, 3 * time.Minute, 5 * time.Minute} {
		t.Run(iv.String(), func(t *testing.T) {
			v := newAlarmRig(t, iv)
			v.loop(2*time.Minute, nil)
			v.status.Store(502)
			v.loop(3*iv+4*time.Minute, nil)
			v.want("the outage", mailGatewayDown)
			v.restart(0)
			v.loop(4*iv+9*time.Minute, nil)
			v.want("after the restart, the gateway still down", mailGatewayDown)
			v.status.Store(404)
			v.loop(2*iv+2*time.Minute, nil)
			v.want("the gateway answers", mailGatewayDown, mailGatewayResolved)
		})
	}
}

// H1: the console is killed during the outage and restarted seconds later while the dead process's probe
// lease still runs: the new prober cannot probe until it lapses, and then needs three failures. The
// alert is not repeated, no recovery goes out before the gateway answers, and then one does.
func TestAlarmGatewayOutageAcrossACrashWithTheLeaseLeftBehind(t *testing.T) {
	for _, left := range []time.Duration{20 * time.Second, 90 * time.Second, 175 * time.Second} {
		t.Run(left.String(), func(t *testing.T) {
			v := newAlarmRig(t, time.Minute)
			v.loop(2*time.Minute, nil)
			v.status.Store(502)
			v.loop(7*time.Minute, nil)
			v.want("the outage", mailGatewayDown)
			v.restart(left)
			v.loop(20*time.Minute, nil)
			v.want("after the crash, the gateway still down", mailGatewayDown)
			v.status.Store(404)
			v.loop(6*time.Minute, nil)
			v.want("the gateway answers", mailGatewayDown, mailGatewayResolved)
		})
	}
}

// A real outage that begins right before or after a restart is mailed exactly once, and ends once.
func TestAlarmOutageAroundARestart(t *testing.T) {
	for _, at := range []time.Duration{0, time.Minute, 2 * time.Minute, 3 * time.Minute, 4 * time.Minute} {
		t.Run(at.String(), func(t *testing.T) {
			v := newAlarmRig(t, time.Minute)
			v.loop(2*time.Minute, nil)
			v.status.Store(502)
			v.loop(at, nil)
			v.restart(0)
			v.loop(12*time.Minute, nil)
			v.want("an outage around a restart", mailGatewayDown)
		})
	}
}

// A normal upgrade: the console starts before the worker, the first probe finds it down, a minute later it
// answers. No mail at all in fifteen minutes, with or without one more failed ping a few minutes later.
func TestAlarmUpgradeMailsNothing(t *testing.T) {
	v := newAlarmRig(t, time.Minute)
	v.worker(false)
	v.loop(15*time.Minute, func(el time.Duration) { v.worker(el >= time.Minute) })
	v.want("an upgrade")
	if eps := openConsoleEpisodes(t, v); len(eps) != 0 {
		t.Fatalf("open episodes after the upgrade: %v", eps)
	}

	w := newAlarmRig(t, time.Minute)
	w.worker(false)
	w.loop(15*time.Minute, func(el time.Duration) { w.worker(el >= time.Minute && el != 4*time.Minute) }) // one more failed ping at 4 min
	w.want("an upgrade and one failed ping")
}

func openConsoleEpisodes(t *testing.T, v *alarmRig) []string {
	t.Helper()
	all, err := v.st.ListOpenEpisodes(v.ctx, store.ScopeAll())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range all {
		if e.SubjectType == store.EpisodeConsole {
			out = append(out, e.AlarmType)
		}
	}
	return out
}

// M1: the agent listener's certificate is in its last week (C05, alerted); one self-probe then fails to
// connect and so records no expiry. The alarm stays: no "Resolved", no second alert. When the certificate
// is renewed, one recovery goes out.
func TestAlarmAgentCertificateSurvivesOneFailedSelfProbe(t *testing.T) {
	v := newAlarmRig(t, time.Minute)
	notAfter := v.clk.Now().Add(5 * 24 * time.Hour)
	down := errors.New("down")
	p := probe.New(probe.Settings{PublicURL: "https://127.0.0.1:9", Interval: 3 * time.Minute}, v.clk.Now, logx.New(v.logs, logx.LevelDebug))
	p.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, down }
	okStatus := func() probe.Status {
		return probe.Status{Runs: true, Known: true, Interval: 3 * time.Minute, Started: v.clk.Now().Add(-time.Hour),
			Last: probe.Result{At: v.clk.Now(), OK: true, NotAfter: notAfter}}
	}
	failed := false
	v.ep = func() probe.Status {
		if failed {
			return p.Status()
		}
		return okStatus()
	}
	v.loop(4*time.Minute, nil)
	v.want("the certificate in its last week", mailCertificate)
	failed = true
	p.Once(context.Background()) // one real failed run: nothing accepts the connection
	v.loop(3*time.Minute, nil)
	v.want("one failed self-probe", mailCertificate)
	failed = false
	v.loop(5*time.Minute, nil)
	v.want("the self-probe passes again", mailCertificate)
	notAfter = v.clk.Now().Add(90 * 24 * time.Hour) // renewed
	v.loop(3*time.Minute, nil)
	v.want("the certificate is renewed", mailCertificate, mailCertificateEnded)
}

// L2: the relay stops answering (C03, an alarm that is never mailed), the operator removes the smtp block
// and restarts. C03 then ends, and the heartbeat ping, withheld while it stood, is sent again: through the
// real ping job over the same store.
func TestAlarmPingIsSentAgainWhenTheSMTPBlockIsRemoved(t *testing.T) {
	v := newAlarmRig(t, time.Minute)
	v.hp.SMTP = probe.SMTPSettings{Host: "127.0.0.1", Port: 9, Security: "none"} // nothing listens
	srv, hits := hbServer(t, func(http.ResponseWriter, *http.Request) {})
	j := NewHeartbeatPing(v.st, secretURL(srv.URL), "", 0, v.t0.Add(-time.Hour))
	v.loop(8*time.Minute, nil)
	if got := openConsoleEpisodes(t, v); strings.Join(got, ",") != "C03" {
		t.Fatalf("open episodes %v, want C03", got)
	}
	if err := j.Run(v.ctx); classOfErr(err) != ClassMailFailing || hits.Load() != 0 {
		t.Fatalf("with C03 open: class %q, %d requests, want it withheld", classOfErr(err), hits.Load())
	}
	v.restart(0)
	v.hp.SMTP = probe.SMTPSettings{} // the smtp block is gone
	v.wire(false)
	v.loop(5*time.Minute, nil)
	if got := openConsoleEpisodes(t, v); len(got) != 0 {
		t.Fatalf("open episodes after the smtp block was removed: %v", got)
	}
	if err := j.Run(v.ctx); err != nil || hits.Load() != 1 {
		t.Fatalf("after the smtp block was removed: %v, %d requests, want the ping sent", err, hits.Load())
	}
	// Whereas a relay that is configured but answers nothing keeps C03 open across a restart.
	w := newAlarmRig(t, time.Minute)
	w.hp.SMTP = probe.SMTPSettings{Host: "127.0.0.1", Port: 9, Security: "none"}
	w.loop(8*time.Minute, nil)
	w.restart(0)
	w.loop(10*time.Minute, nil)
	if got := openConsoleEpisodes(t, w); strings.Join(got, ",") != "C03" {
		t.Fatalf("the relay is still down after a restart: open episodes %v, want C03", got)
	}
}
