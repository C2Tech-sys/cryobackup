package state

import (
	"reflect"
	"testing"
	"time"
)

// ADR 0037 decision 3: the code that raises the banners also says which conditions the newest evidence
// cannot rule out (FleetView.InDoubt). Every case below is a literal input and a literal answer; the
// base is healthyProbes (every check passing, nothing in doubt) with one change.

func d(id string) Doubt { return Doubt{ID: id} }

var gatewayCert = Doubt{ID: "C05", Subject: SubjectGateway}

type doubtCase struct {
	name string
	mod  func(p *ProbeFacts, w *World)
	want []Doubt // exact, sorted by id then subject
}

func runDoubtCases(t *testing.T, cases []doubtCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := healthyFleet(2, 3)
			if c.mod != nil {
				c.mod(&w.Probes, &w)
			}
			got := Evaluate(w, t0).InDoubt
			if len(got) == 0 && len(c.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("in doubt %v, want %v", got, c.want)
			}
		})
	}
}

func TestHealthyConsoleHasNothingInDoubt(t *testing.T) {
	w := healthyFleet(2, 3)
	v := Evaluate(w, t0)
	if len(v.InDoubt) != 0 || len(v.Banners) != 0 {
		t.Fatalf("a healthy console: banners %v, doubts %v", v.Banners, v.InDoubt)
	}
	// An unwired console raises C00 and rules nothing out: no check exists to be in doubt.
	w.Probes = ProbeFacts{}
	if v := Evaluate(w, t0); len(v.InDoubt) != 0 {
		t.Fatalf("an unwired console: %v", v.InDoubt)
	}
}

func TestDoubtGatewayAndItsCertificate(t *testing.T) {
	both := []Doubt{d("C01"), gatewayCert}
	runDoubtCases(t, []doubtCase{
		{"passed, with an expiry", nil, nil},
		{"never run", func(p *ProbeFacts, _ *World) { p.Gateway = &ProbeRun{} }, both},
		{"stale: the newest run is ten minutes old", func(p *ProbeFacts, _ *World) {
			p.Gateway.LastRunAt, p.Gateway.LastOKAt = ago(10*time.Minute), ago(10*time.Minute)
		}, both},
		{"one failure, below the threshold", func(p *ProbeFacts, _ *World) { p.Gateway.ConsecutiveFailures = 1 }, both},
		{"two failures, below the threshold", func(p *ProbeFacts, _ *World) { p.Gateway.ConsecutiveFailures = 2 }, both},
		{"three failures: C01 is shown", func(p *ProbeFacts, _ *World) { p.Gateway.ConsecutiveFailures = 3 }, both},
		{"unconfigured", func(p *ProbeFacts, _ *World) { p.Gateway = &ProbeRun{Unconfigured: "gateway_url is not set"} }, both},
		{"not supplied", func(p *ProbeFacts, _ *World) { p.Gateway = nil }, both},
		{"passed, but the run recorded no expiry (C05b)", func(p *ProbeFacts, _ *World) { p.Gateway.CertNotAfter = 0 }, []Doubt{gatewayCert}},
		{"passed, certificate in its last week (C05 shown)", func(p *ProbeFacts, _ *World) { p.Gateway.CertNotAfter = ahead(5 * day) }, nil},
	})
}

func TestDoubtStorage(t *testing.T) {
	c02 := []Doubt{d("C02")}
	runDoubtCases(t, []doubtCase{
		{"passed", nil, nil},
		{"never run", func(p *ProbeFacts, _ *World) { p.Storage = &ProbeRun{} }, c02},
		{"stale", func(p *ProbeFacts, _ *World) { p.Storage.LastRunAt = ago(10 * time.Minute) }, c02},
		{"one failure, below the threshold of two", func(p *ProbeFacts, _ *World) { p.Storage.ConsecutiveFailures = 1 }, c02},
		{"two failures: C02 is shown", func(p *ProbeFacts, _ *World) { p.Storage.ConsecutiveFailures = 2 }, c02},
		{"unconfigured", func(p *ProbeFacts, _ *World) { p.Storage = &ProbeRun{Unconfigured: "x"} }, c02},
		{"not supplied", func(p *ProbeFacts, _ *World) { p.Storage = nil }, c02},
	})
}

func TestDoubtAlertMail(t *testing.T) {
	c03 := []Doubt{d("C03")}
	relay := func(f func(s *SMTPFacts)) func(p *ProbeFacts, _ *World) {
		return func(p *ProbeFacts, _ *World) { s := *p.SMTP; f(&s); p.SMTP = &s }
	}
	runDoubtCases(t, []doubtCase{
		{"relay configured, probe passed", nil, nil},
		{"probe never run", relay(func(s *SMTPFacts) { s.Probe = ProbeRun{} }), c03},
		{"probe stale although a message went out an hour ago (no banner at all)", relay(func(s *SMTPFacts) { s.Probe.LastRunAt = ago(10 * time.Minute) }), c03},
		{"probe failed once, below the threshold of three", relay(func(s *SMTPFacts) { s.Probe.ConsecutiveFailures = 1 }), c03},
		{"probe failed three times: C03 is shown", relay(func(s *SMTPFacts) { s.Probe.ConsecutiveFailures = 3 }), c03},
		{"the send facts could not be read", relay(func(s *SMTPFacts) { s.NotRead = "the delivery log could not be read" }), c03},
		{"not supplied", func(p *ProbeFacts, _ *World) { p.SMTP = nil }, c03},
		// No relay: the probe cannot run, nothing is delivered through anything, nothing is in doubt.
		{"no relay configured", relay(func(s *SMTPFacts) { s.Probe = ProbeRun{Unconfigured: "SMTP is not configured"} }), nil},
		{"no relay configured, send facts unread", relay(func(s *SMTPFacts) {
			s.Probe = ProbeRun{Unconfigured: "SMTP is not configured"}
			s.NotRead = "the delivery log could not be read"
		}), nil},
	})
}

func TestDoubtAlerting(t *testing.T) {
	c06 := []Doubt{d("C06")}
	runDoubtCases(t, []doubtCase{
		{"finished a few seconds ago", nil, nil},
		{"never finished, the console started two days ago: C06 is shown", func(p *ProbeFacts, _ *World) { p.Evaluator = &JobFacts{Period: time.Minute} }, nil},
		{"never finished, started a minute ago: not yet", func(p *ProbeFacts, _ *World) {
			p.Evaluator = &JobFacts{Period: time.Minute}
			p.StartedAt = ago(time.Minute)
		}, c06},
		{"finish time in the future", func(p *ProbeFacts, _ *World) {
			p.Evaluator = &JobFacts{LastFinishedAt: ahead(time.Hour), Period: time.Minute}
		}, c06},
		{"stalled for an hour: C06 is shown", func(p *ProbeFacts, _ *World) { p.Evaluator = &JobFacts{LastFinishedAt: ago(hour), Period: time.Minute} }, nil},
		{"not supplied", func(p *ProbeFacts, _ *World) { p.Evaluator = nil }, c06},
	})
}

func TestDoubtMaintenanceWorker(t *testing.T) {
	c07 := []Doubt{d("C07")}
	runDoubtCases(t, []doubtCase{
		{"answering, scheduler finished", nil, nil},
		{"ping failed: C07 is shown", func(p *ProbeFacts, _ *World) { p.Maintain.RPC.ConsecutiveFailures = 1 }, nil},
		{"ping never run", func(p *ProbeFacts, _ *World) { p.Maintain.RPC = ProbeRun{} }, c07},
		{"ping stale", func(p *ProbeFacts, _ *World) { p.Maintain.RPC.LastRunAt = ago(10 * time.Minute) }, c07},
		{"scheduler heartbeat not supplied", func(p *ProbeFacts, _ *World) { p.Maintain.Scheduler = nil }, c07},
		{"scheduler never finished, console started a minute ago", func(p *ProbeFacts, _ *World) {
			p.Maintain.Scheduler = &JobFacts{}
			p.StartedAt = ago(time.Minute)
		}, c07},
		{"scheduler finish time garbled", func(p *ProbeFacts, _ *World) { p.Maintain.Scheduler = &JobFacts{LastFinishedAt: ahead(day)} }, c07},
		{"scheduler stalled: C07 is shown", func(p *ProbeFacts, _ *World) { p.Maintain.Scheduler = &JobFacts{LastFinishedAt: ago(2 * hour)} }, nil},
		{"not supplied", func(p *ProbeFacts, _ *World) { p.Maintain = nil }, c07},
	})
}

func TestDoubtDatabase(t *testing.T) {
	c11 := []Doubt{d("C11")}
	runDoubtCases(t, []doubtCase{
		{"worker store read cleanly, no failures", nil, nil},
		{"one failed read, below the threshold of two", func(p *ProbeFacts, _ *World) {
			p.Database.WorkerStoreFailures, p.Database.WorkerStoreFailingSince = 1, ago(time.Minute)
		}, c11},
		{"two failed reads: C11 is shown", func(p *ProbeFacts, _ *World) {
			p.Database.WorkerStoreFailures, p.Database.WorkerStoreFailingSince = 2, ago(time.Minute)
		}, nil},
		{"no clean read of the worker store since the start", func(p *ProbeFacts, _ *World) { p.Database.WorkerStoreCheckedAt = 0 }, c11},
		{"garbled streak", func(p *ProbeFacts, _ *World) { p.Database.WorkerStoreFailures = -1 }, c11},
		{"not supplied: C11 is shown", func(p *ProbeFacts, _ *World) { p.Database = nil }, c11},
	})
}

func TestDoubtMasterKey(t *testing.T) {
	runDoubtCases(t, []doubtCase{
		{"loaded, escrows match", nil, nil},
		{"not loaded: C12 is shown", func(p *ProbeFacts, _ *World) { p.MasterKey = &MasterKeyFacts{} }, nil},
		{"the escrow comparison is not current (C12b)", func(p *ProbeFacts, _ *World) { p.MasterKey = nil }, []Doubt{d("C12")}},
	})
}

func TestDoubtDigest(t *testing.T) {
	c14 := []Doubt{d("C14")}
	runDoubtCases(t, []doubtCase{
		{"sent today", nil, nil},
		{"not delivered: C14 is shown", func(p *ProbeFacts, _ *World) { p.Digest.LastSentAt = ago(3 * day) }, nil},
		{"settings or log unread", func(p *ProbeFacts, _ *World) { p.Digest.NotRead = "the digest settings could not be read" }, c14},
		{"no recipient replaces C14 with C20", func(p *ProbeFacts, _ *World) { p.Digest.NoRecipient = true }, c14},
		{"no digest time", func(p *ProbeFacts, _ *World) { p.Digest.LocalTime = "" }, c14},
		{"newest send time garbled", func(p *ProbeFacts, _ *World) { p.Digest.LastSentAt = ahead(day) }, c14},
		{"not supplied", func(p *ProbeFacts, _ *World) { p.Digest = nil }, c14},
		// Not a doubt: the reason does not question the condition.
		{"e-mail not set up (C14b)", func(p *ProbeFacts, _ *World) { p.Digest.MailNotSetUp = true }, nil},
		{"digest turned off", func(p *ProbeFacts, _ *World) { p.Digest.Disabled = true }, nil},
		{"digest not in this build", func(p *ProbeFacts, _ *World) { p.Digest = &DigestFacts{NotInBuild: true} }, nil},
	})
}

func TestDoubtQuota(t *testing.T) {
	c15 := []Doubt{d("C15")}
	target := func(f func(t *TargetUsage)) func(p *ProbeFacts, _ *World) {
		return func(p *ProbeFacts, _ *World) {
			q := *p.Quota
			q.Targets = append([]TargetUsage(nil), q.Targets...)
			f(&q.Targets[0])
			p.Quota = &q
		}
	}
	runDoubtCases(t, []doubtCase{
		{"measured an hour ago, within quota", nil, nil},
		{"usage never measured", target(func(t *TargetUsage) { t.MeasuredAt = 0 }), c15},
		{"usage ninety hours old", target(func(t *TargetUsage) { t.MeasuredAt = ago(90 * hour) }), c15},
		{"usage figure garbled", target(func(t *TargetUsage) { t.UsedBytes = -1 }), c15},
		{"a quota target with no usage row", func(p *ProbeFacts, _ *World) { q := *p.Quota; q.WithQuota = 2; p.Quota = &q }, c15},
		{"at 95 %: C15 is shown", target(func(t *TargetUsage) { t.UsedBytes = t.SoftQuotaBytes / 100 * 95 }), nil},
		{"not in this build", func(p *ProbeFacts, _ *World) { p.Quota = &QuotaFacts{NotInBuild: true} }, nil},
		{"not supplied", func(p *ProbeFacts, _ *World) { p.Quota = nil }, c15},
	})
}

func TestDoubtGatewayLoginFile(t *testing.T) {
	c17 := []Doubt{d("C17")}
	read := func(f func(l *LoginFileFacts)) func(p *ProbeFacts, _ *World) {
		return func(p *ProbeFacts, _ *World) {
			l := LoginFileFacts{Retired: 2, MeasuredAt: ago(30 * time.Second), Interval: time.Minute}
			f(&l)
			p.LoginFile = &l
		}
	}
	runDoubtCases(t, []doubtCase{
		{"nothing retired", nil, nil},
		{"retired, read cleanly a moment ago, none in the file", read(func(*LoginFileFacts) {}), nil},
		{"retired, one still in the file: C17 is shown", read(func(l *LoginFileFacts) { l.InFile = 1 }), nil},
		{"retired, the file never read", read(func(l *LoginFileFacts) { l.MeasuredAt = 0 }), c17},
		{"retired, the newest read failed", read(func(l *LoginFileFacts) { l.ReadFailed = "io" }), c17},
		{"retired, the file not read for ten minutes", read(func(l *LoginFileFacts) { l.MeasuredAt = ago(10 * time.Minute) }), c17},
		{"retired devices unreadable", read(func(l *LoginFileFacts) { l.NotRead = "the retired devices could not be read" }), c17},
		{"a retired device has an unusable time", read(func(l *LoginFileFacts) { l.RetiredGarbled = 1 }), c17},
		{"not supplied", func(p *ProbeFacts, _ *World) { p.LoginFile = nil }, c17},
	})
}

func TestDoubtFleet(t *testing.T) {
	runDoubtCases(t, []doubtCase{
		{"a complete load of a fleet with devices", nil, nil},
		{"a device could not be loaded", func(_ *ProbeFacts, w *World) { w.Devices[0].Complete = false }, []Doubt{d("C01"), d("C08")}},
		{"load errors", func(_ *ProbeFacts, w *World) { w.LoadErrors = 2 }, []Doubt{d("C01"), d("C08")}},
		{"the load did not complete", func(_ *ProbeFacts, w *World) { w.LoadComplete = false }, []Doubt{d("C01"), d("C08")}},
		{"an enrolled fleet whose list is empty, first load of this process", func(_ *ProbeFacts, w *World) {
			w.Devices, w.PreviousDeviceCount = nil, -1
		}, []Doubt{d("C09")}}, // not C01: the console's own probe judges the gateway, and no device is left to defer
		{"an enrolled fleet whose list is empty after devices (C09 and C08 are shown)", func(_ *ProbeFacts, w *World) {
			w.Devices, w.PreviousDeviceCount = nil, 6
		}, []Doubt{d("C01"), d("C08"), d("C09")}},
		{"a fleet that never enrolled", func(_ *ProbeFacts, w *World) {
			w.Devices, w.Customers, w.FleetEverEnrolled, w.PreviousDeviceCount = nil, nil, false, -1
		}, nil},
	})
}

// Doubts are sorted and without duplicates, and never change what the banners say or AllClear.
func TestDoubtOrderAndNoEffect(t *testing.T) {
	w := healthyFleet(2, 3)
	w.Probes.Gateway = nil
	w.Probes.Storage = nil
	v := Evaluate(w, t0)
	want := []Doubt{d("C01"), d("C02"), gatewayCert}
	if !reflect.DeepEqual(v.InDoubt, want) {
		t.Fatalf("in doubt %v, want %v", v.InDoubt, want)
	}
	if got := MergeDoubts([]Doubt{d("C02"), d("C01")}, []Doubt{d("C01"), gatewayCert}); !reflect.DeepEqual(got, want) {
		t.Fatalf("merged %v", got)
	}
	clear := Evaluate(healthyFleet(2, 3), t0)
	if !clear.AllClear() {
		t.Fatalf("a healthy fleet is not all clear: %v", clear.Banners)
	}
	clear.InDoubt = want
	if !clear.AllClear() {
		t.Fatal("a doubt changed AllClear")
	}
}

// C01 has a second source: the fleet-wide DEFERRED(gateway) collapse of the devices (§4.3). With the
// gateway probe passing, the banner stands on the devices alone, and a load that cannot judge them leaves
// the gateway in doubt.
func TestDoubtC01ByMassDeferralWhenTheLoadIsPartial(t *testing.T) {
	w := healthyFleet(1, 8)
	for i := range w.Devices {
		deferGateway(&w.Devices[i])
	}
	v := Evaluate(w, t0)
	if b, ok := findBanner(v, "C01"); !ok || b.Severity != SeverityCritical {
		t.Fatalf("mass deferral raised %v, want C01", bannerIDs(v))
	}
	if len(v.InDoubt) != 0 {
		t.Fatalf("a complete load: doubts %v", v.InDoubt)
	}
	// The devices come back healthy, but one of them could not be loaded: the banner is gone, and not ruled out.
	w = healthyFleet(1, 8)
	w.Devices[3].Complete = false
	v = Evaluate(w, t0)
	if _, ok := findBanner(v, "C01"); ok {
		t.Fatal("C01 raised without deferrals")
	}
	if !reflect.DeepEqual(v.InDoubt, []Doubt{d("C01"), d("C08")}) {
		t.Fatalf("partial load: doubts %v", v.InDoubt)
	}
}
