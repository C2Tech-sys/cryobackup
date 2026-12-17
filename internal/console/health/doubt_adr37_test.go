package health

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/probe"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0037 decision 3: what this package raises (the agent endpoint, the host-stall watch, the purge, and
// through the evaluator the worker's drill mode) says which conditions it cannot rule out.

var (
	doubtC04      = state.Doubt{ID: "C04"}
	doubtListener = state.Doubt{ID: "C05", Subject: state.SubjectAgentListener}
)

func TestEndpointDoubts(t *testing.T) {
	both := []state.Doubt{doubtC04, doubtListener}
	plain := healthy(t0, 0)
	plain.Limit, plain.Last.NotAfter = probe.LimitPlainHTTP, time.Time{}
	noExpiry := healthy(t0, 0)
	noExpiry.Last.NotAfter = time.Time{}
	oneFailure := failing(t0, probe.StageConnect, "refused", 1, 0)
	staleRun := healthy(t0.Add(-20*time.Minute), 90*24*time.Hour)
	// The certificate ran out after the last passing run: EndpointBanners raises C04 and returns before C05.
	ranOut := healthy(t0, 0)
	ranOut.Last.NotAfter = t0.Add(-time.Second)
	for _, tc := range []struct {
		name string
		st   probe.Status
		want []state.Doubt
	}{
		{"known, passed, certificate 90 days out", healthy(t0, 90*24*time.Hour), nil},
		{"known, passed, certificate in its last week", healthy(t0, 5*24*time.Hour), nil},
		{"never run (not configured)", probe.Status{Limit: probe.LimitNoPublicURL}, both},
		{"cannot run: CA file unusable", probe.Status{Limit: probe.LimitCAFile}, both},
		{"a passed result that is not marked known is not evidence", func() probe.Status {
			s := healthy(t0, 90*24*time.Hour)
			s.Known, s.Started = false, t0.Add(-time.Minute)
			return s
		}(), both},
		{"started, no run completed yet", probe.Status{Runs: true, Interval: probe.DefaultInterval, Started: t0.Add(-5 * time.Second)}, both},
		{"one failed run: DNS or connect, no expiry (below C04's two runs and five minutes)", oneFailure, both},
		{"three failed runs, C04 is shown", failing(t0, probe.StageConnect, "refused", 3, 9*time.Minute), both},
		{"the newest run is twenty minutes old", staleRun, both},
		{"passed, then the certificate ran out", ranOut, both},
		{"passed, certificate expires this second", func() probe.Status { s := healthy(t0, 0); return s }(), both},
		{"passed, but recorded no expiry", noExpiry, []state.Doubt{doubtListener}},
		{"passed over plain HTTP: there is no certificate to expire", plain, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := EndpointDoubts(tc.st, t0)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("doubts %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPurgeDoubts(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    PurgeFacts
		want []state.Doubt
	}{
		{"nothing purging, everything read", PurgeFacts{}, nil},
		{"a purging device, its job read", PurgeFacts{Devices: []PurgeDevice{{ID: "D1", RequestedAt: t0}}}, nil},
		{"the purging devices could not be read", PurgeFacts{NotRead: true}, []state.Doubt{{ID: BannerPurgeNotFinished}}},
		{"the job rows could not be read", PurgeFacts{JobNotRead: true}, []state.Doubt{{ID: BannerPurgeNotFinished}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := PurgeDoubts(tc.f); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("doubts %v, want %v", got, tc.want)
			}
		})
	}
}

// The watch cannot see what happened before it began: host_stalled is in doubt until it has run a whole
// 24 h window, and always before it runs.
func TestHostWatchDoubtsForTheFirstWindow(t *testing.T) {
	want := []state.Doubt{{ID: BannerHostStalled}}
	if got := (&HostWatch{}).Doubts(hostT0.Add(48 * time.Hour)); !reflect.DeepEqual(got, want) {
		t.Fatalf("a watch that has not run: %v", got)
	}
	w, _, _ := scripted(t, even(3)) // began at hostT0
	for _, tc := range []struct {
		at    time.Duration
		doubt bool
	}{
		{0, true}, {time.Hour, true}, {HostStallWindow - time.Second, true}, {HostStallWindow, false}, {HostStallWindow + time.Hour, false},
	} {
		got := w.Doubts(hostT0.Add(tc.at))
		if tc.doubt && !reflect.DeepEqual(got, want) || !tc.doubt && len(got) != 0 {
			t.Fatalf("%v after the watch began: doubts %v, want doubt %v", tc.at, got, tc.doubt)
		}
	}
}

// The evaluator puts the doubts of every source into the view it hands out, sorted and without
// duplicates, and a view without any source has none.
func TestEvaluatorCollectsTheDoubts(t *testing.T) {
	ctx := context.Background()
	e, c := newEval(t)
	f, err := e.Fleet(ctx, store.ScopeAll())
	if err != nil || len(f.View.InDoubt) != 0 {
		t.Fatalf("no source wired: %v, %v", f.View.InDoubt, err)
	}
	st := healthy(fixtures.Now(), 90*24*time.Hour)
	e.Endpoint = func() probe.Status { return st }
	workerDoubt := false
	e.WorkerMode = func(time.Time) ([]state.Banner, []state.Doubt) {
		if workerDoubt {
			return nil, []state.Doubt{{ID: BannerWorkerMode}}
		}
		return nil, nil
	}
	hostDoubt := true
	e.HostStallDoubts = func(time.Time) []state.Doubt {
		if hostDoubt {
			return []state.Doubt{{ID: BannerHostStalled}}
		}
		return nil
	}
	f, err = e.Fleet(ctx, store.ScopeAll())
	if err != nil || !reflect.DeepEqual(f.View.InDoubt, []state.Doubt{{ID: BannerHostStalled}}) {
		t.Fatalf("host only: %v, %v", f.View.InDoubt, err)
	}
	hostDoubt, workerDoubt = false, true
	st = failing(c.t, probe.StageConnect, "refused", 1, 0)
	f, _ = e.Fleet(ctx, store.ScopeAll())
	want := []state.Doubt{doubtC04, doubtListener, {ID: BannerWorkerMode}}
	if !reflect.DeepEqual(f.View.InDoubt, want) {
		t.Fatalf("endpoint and worker mode: %v, want %v", f.View.InDoubt, want)
	}
	// None of it is shown: the banners are only what they were, and AllClear does not look at it.
	if ids(f.View.Banners) != "C00" {
		t.Fatalf("banners %s: a doubt must show nothing", ids(f.View.Banners))
	}
	// The doubts of the state engine (probe facts) and of the sources are one list.
	e.Probes = func() state.ProbeFacts { p := FixtureProbes(c.now)(); p.Gateway = nil; return p }
	e.Endpoint, e.WorkerMode, e.HostStallDoubts = nil, nil, nil
	f, _ = e.Fleet(ctx, store.ScopeAll())
	if want := []state.Doubt{{ID: "C01"}, {ID: "C05", Subject: state.SubjectGateway}}; !reflect.DeepEqual(f.View.InDoubt, want) {
		t.Fatalf("probe facts: %v, want %v", f.View.InDoubt, want)
	}
}

// The fixture console (every check passing) has nothing in doubt, so a fixtures-mode console is not held by one.
func TestFixtureProbesLeaveNothingInDoubt(t *testing.T) {
	e, c := newEval(t)
	e.Probes = FixtureProbes(c.now)
	f, err := e.Fleet(context.Background(), store.ScopeAll())
	if err != nil || len(f.View.InDoubt) != 0 {
		t.Fatalf("fixture probes: %v, %v", f.View.InDoubt, err)
	}
}

// Banners and doubts share one verdict: whenever EndpointBanners raises C04, C04 and the agent listener's
// C05 are both in doubt (C05 is not judged then), and a passed run raises neither.
func TestEndpointDoubtsFollowTheBanners(t *testing.T) {
	both := []state.Doubt{doubtC04, doubtListener}
	for _, st := range []probe.Status{
		healthy(t0, 0),
		func() probe.Status { s := healthy(t0, time.Hour); s.Last.NotAfter = t0.Add(-time.Nanosecond); return s }(),
		failing(t0, probe.StageConnect, "refused", 2, EndpointGrace),
		failing(t0, probe.StageCertExpired, "expired", 1, 0),
		failing(t0, probe.StageConnect, "refused", 1, 0),
	} {
		raised := false
		for _, b := range EndpointBanners(st, t0) {
			if b.ID == BannerEndpointFailing {
				raised = true
			}
		}
		if got := EndpointDoubts(st, t0); raised && !reflect.DeepEqual(got, both) {
			t.Fatalf("C04 raised for %+v but doubts are %v", st.Last, got)
		}
	}
}

// The evaluator carries the purge doubt to the view: with the job rows unreadable the device-purge job's
// failure is not judged, so an open purge alarm may not end.
func TestPurgeDoubtReachesTheView(t *testing.T) {
	ctx := context.Background()
	ev, st := adr19Evaluator(t, true)
	want := state.Doubt{ID: BannerPurgeNotFinished}
	has := func() bool {
		f, err := ev.Alarms(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.View.InDoubt {
			if d == want {
				return true
			}
		}
		return false
	}
	if has() {
		t.Fatal("in doubt although the job rows can be read")
	}
	if err := st.Write(ctx, func(tx *store.Tx) error { _, err := tx.Exec(`DROP TABLE job_state`); return err }); err != nil {
		t.Fatal(err)
	}
	if !has() {
		t.Fatal("the job rows cannot be read and the purge is not in doubt")
	}
}
