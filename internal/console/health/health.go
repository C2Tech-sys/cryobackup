package health

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/probe"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// EvaluatorJob is the job_state row whose staleness raises C06.
const EvaluatorJob = "alarm-evaluator"

// EvaluatorOKJob is the job_state row the alarm-evaluator writes only after a
// successful evaluation (jobs.NameAlarmEvaluatorOK). The wired C06 reads it, so
// a loop that runs but fails every evaluation raises C06 instead of clearing it.
const EvaluatorOKJob = EvaluatorJob + ".ok"

// EvaluatorPeriod is the alarm evaluator's period; C06 fires after three.
const EvaluatorPeriod = time.Minute

// MaintainStatus is what the console last learned about the maintenance worker
// over the adminpath socket (banner C07). Known is false until the first probe.
type MaintainStatus struct {
	Known     bool
	Reachable bool
	LastOK    time.Time
}

// Evaluator builds the one fleet view every page, API response and stream event
// is rendered from: state.Evaluate over a fresh facts load, plus the
// console-level banners of architecture §4.6 that M0 can see. Nothing it
// produces is persisted.
type Evaluator struct {
	Store *store.Store
	Clock func() time.Time
	// MasterLoaded reports whether the master key is loaded (C12). Nil means no key.
	MasterLoaded func() bool
	// Maintain reports the maintenance worker probe (C07). Nil means "not probed",
	// which raises nothing: the prober is M3.
	Maintain func() MaintainStatus
	// Endpoint reports the self-probe of the public agent endpoint (C04, C05,
	// C04b; ADR 0013). Nil means "not wired" (unit tests), which raises nothing;
	// serve always wires it, and a probe that cannot run says so (C04b).
	Endpoint func() probe.Status
	// Extra supplies banners that cannot be derived here (the /design page and
	// tests show the full C01-C16 set from canned data).
	Extra func(now time.Time) []state.Banner
	// WorkerMode supplies the banner that says the console and its maintenance worker disagree about
	// drill mode (BannerWorkerMode, P22-R2b B7; serve wires it, fixtures mode and unit tests leave it
	// nil), and the doubt that a mismatch cannot be ruled out (the worker did not answer, or does not say).
	// It is not Extra: Extra is the fixtures hook, which a real console must never carry.
	WorkerMode func(now time.Time) ([]state.Banner, []state.Doubt)
	// HostStall supplies the banner of the host-stall detector (BannerHostStalled, PL-M; HostWatch.Banners). It is
	// given the display zone the banner time is worded in. serve wires it, outside fixtures mode; nil raises nothing.
	HostStall func(now time.Time, loc *time.Location) []state.Banner
	// HostStallDoubts supplies the detector's doubt (HostWatch.Doubts): a stall it was not running to see.
	// Wired with HostStall; nil leaves nothing in doubt.
	HostStallDoubts func(now time.Time) []state.Doubt
	// Probes is the probe source (the health-prober's Facts; FixtureProbes in
	// fixtures mode). Set, the World is wired (probes.go assembles every check)
	// and the engine derives C01-C03, C05 (gateway), C06, C07, C10-C12 and C14-C16;
	// MasterLoaded and Maintain then raise nothing here. Nil is not wired: C00,
	// plus the pre-M3 C06, C07 and C12 below.
	Probes func() state.ProbeFacts
	// Refresh is the page refresh interval behind C10; nil means state.DefaultRefreshInterval.
	Refresh func() time.Duration
	// DisplayLoc is the operator's display zone, read on every evaluation (cli wires Display.Loc, the
	// live preferences, so an owner's zone change applies with no restart). It is World.DisplayZone:
	// banner times of day (C14's "due by 7:30 AM") are judged and worded in it. Nil, or a nil result,
	// is UTC, which is what an Evaluator built without it (unit tests, tools) has always done.
	DisplayLoc func() *time.Location
	// SystemDrive is passed to the facts loader (default "C").
	SystemDrive string
	// Releases is the agent-update side (ADR 0041, releases_adr41.go): set, C16 and C16b are judged
	// from release-check's job_state row and the newest scan of the releases directory; nil (agent
	// updates off) keeps the release check's NotInBuild marker.
	Releases *Releases
	// PurgeBanner raises "Purge not finished" (ADR 0019, purge_adr19.go) from the store on every
	// evaluation. serve and fixtures mode set it; false (unit tests of other banners) raises nothing.
	PurgeBanner bool
}

// Fleet is one evaluated view of the fleet inside a Scope.
type Fleet struct {
	View state.FleetView
	// Computed is the evaluation time (the freshness stamp).
	Computed time.Time
	// InView and Enrolled are the freshness stamp's "n of m agents": devices
	// classified without an UNKNOWN state over non-retired devices.
	InView, Enrolled int
	// LastHeartbeat is the newest heartbeat among active devices (zero if none).
	LastHeartbeat time.Time
	// Jobs are the job_state rows (the last status of each job).
	Jobs []store.JobState
	// Reporting is how many devices of this scope C13 judged from (state.ReportingDevices).
	Reporting int
}

// Fleet loads the facts for scope and evaluates them for a page or an API
// response: the view facts (C10) are always set on this path, so no handler can
// forget them.
func (e *Evaluator) Fleet(ctx context.Context, scope store.Scope) (Fleet, error) {
	return e.memoized(ctx, scope, func() (Fleet, error) { return e.fleet(ctx, scope, true) }) // one evaluation per request under WithMemo (memo.go)
}

// Alarms evaluates the whole fleet for a caller without a page (the
// alarm-evaluator job, the digest): no view facts, so no C10.
func (e *Evaluator) Alarms(ctx context.Context) (Fleet, error) {
	return e.fleet(ctx, store.ScopeAll(), false)
}

func (e *Evaluator) fleet(ctx context.Context, scope store.Scope, page bool) (Fleet, error) {
	now := e.Clock().UTC()
	w, err := e.Store.LoadWorld(ctx, scope, store.LoadOptions{SystemDrive: e.SystemDrive})
	if err != nil {
		return Fleet{}, err
	}
	if e.DisplayLoc != nil {
		w.DisplayZone = e.DisplayLoc()
	}
	jobs, jerr := e.Store.ListJobStates(ctx)
	w.Probes = e.ProbeFacts(jobs, jerr, page)
	view := state.Evaluate(w, now)

	f := Fleet{View: view, Computed: now, Jobs: jobs, Reporting: len(state.ReportingDevices(w, now))}
	var active int
	for i := range view.Devices {
		d := &view.Devices[i]
		if d.Primary == state.StateRetired {
			continue
		}
		f.Enrolled++
		if d.Primary != state.StateUnknown {
			f.InView++
		}
		if d.Primary != state.StatePaused {
			active++
			if d.Detail.LastSeen.After(f.LastHeartbeat) {
				f.LastHeartbeat = d.Detail.LastSeen
			}
		}
	}

	var extra []state.Banner
	doubts := view.InDoubt
	// C04, C05, C04b (ADR 0013): from the self-probe of the agent endpoint only.
	// Devices being offline raise no console banner, however many and however
	// long: each is its own UNSEEN/STALE row.
	if e.Endpoint != nil {
		st := e.Endpoint()
		extra = append(extra, EndpointBanners(st, now)...)
		doubts = state.MergeDoubts(doubts, EndpointDoubts(st, now))
	}
	wired := w.Probes.Wired
	// Unwired only (pre-M3 callers and tests): C06 when an evaluator job exists and stopped.
	if jerr == nil && !wired {
		for _, j := range jobs {
			if j.Name == EvaluatorJob && j.LastFinishedAt != nil && now.Sub(*j.LastFinishedAt) > 3*EvaluatorPeriod {
				extra = append(extra, state.Banner{ID: "C06", Severity: state.SeverityCritical,
					Text: fmt.Sprintf("Alerting is stalled: this view and notifications may be stale. Last evaluation %s.", j.LastFinishedAt.UTC().Format("15:04"))})
			}
		}
		if jerr != nil {
			doubts = state.MergeDoubts(doubts, []state.Doubt{{ID: "C06"}}) // the job rows could not be read
		}
	}
	// Unwired only: C07, the maintenance worker did not answer its last probe.
	if e.Maintain != nil && !wired {
		if m := e.Maintain(); m.Known && !m.Reachable {
			extra = append(extra, state.Banner{ID: "C07", Severity: state.SeverityCritical,
				Text: "Maintenance worker is not running: retention, restore browsing and usage sampling are off."})
		} else if !m.Known {
			doubts = state.MergeDoubts(doubts, []state.Doubt{{ID: "C07"}}) // not probed yet
		}
	}
	// Unwired only: C12, no master key.
	if !wired && (e.MasterLoaded == nil || !e.MasterLoaded()) {
		extra = append(extra, state.Banner{ID: "C12", Severity: state.SeverityCritical,
			Text: "Master key unavailable: enrollment, escrow reveal and server-side retention are disabled."})
	}
	// ADR 0019: "Purge not finished", from the store on every evaluation (purge_adr19.go).
	if e.PurgeBanner {
		pf := e.purgeFacts(ctx, scope, jobs, jerr)
		extra = append(extra, PurgeBanners(pf, now)...)
		doubts = state.MergeDoubts(doubts, PurgeDoubts(pf))
	}
	if e.Extra != nil {
		extra = append(extra, e.Extra(now)...)
	}
	if e.WorkerMode != nil {
		bs, ds := e.WorkerMode(now)
		extra = append(extra, bs...)
		doubts = state.MergeDoubts(doubts, ds)
	}
	if e.HostStallDoubts != nil {
		doubts = state.MergeDoubts(doubts, e.HostStallDoubts(now))
	}
	if e.HostStall != nil {
		loc := time.UTC
		if e.DisplayLoc != nil {
			if l := e.DisplayLoc(); l != nil {
				loc = l
			}
		}
		extra = append(extra, e.HostStall(now, loc)...)
	}
	f.View.Banners = SortBanners(dedupe(append(append([]state.Banner(nil), view.Banners...), extra...)))
	f.View.InDoubt = doubts
	return f, nil
}

// dedupe keeps the first banner of each (id, subject): the gateway and the
// agent-listener C05 are different banners and both show.
func dedupe(b []state.Banner) []state.Banner {
	type key struct{ id, subject string }
	seen := map[key]bool{}
	out := b[:0:0]
	for _, x := range b {
		if k := (key{x.ID, x.Subject}); !seen[k] {
			seen[k] = true
			out = append(out, x)
		}
	}
	return out
}

// priorityIDs are the banners that sort first within a severity (components.md
// §9.2: silence and loss of control).
var priorityIDs = []string{"C01", "C04", "C08", "C09", "C12", "C14"}

func priority(id string) int {
	for i, p := range priorityIDs {
		if p == id {
			return i
		}
	}
	return len(priorityIDs)
}

// SortBanners orders banners: critical before warn, the priority ids first
// within a severity, then by id.
func SortBanners(b []state.Banner) []state.Banner {
	sort.SliceStable(b, func(i, j int) bool {
		if b[i].Severity != b[j].Severity {
			return b[i].Severity > b[j].Severity
		}
		if pi, pj := priority(b[i].ID), priority(b[j].ID); pi != pj {
			return pi < pj
		}
		return b[i].ID < b[j].ID
	})
	return b
}

// JobStatus returns the named job's row, or ok=false when it has never run.
func (f Fleet) JobStatus(name string) (store.JobState, bool) {
	for _, j := range f.Jobs {
		if j.Name == name {
			return j, true
		}
	}
	return store.JobState{}, false
}

// EntityBanner is a banner about one customer rather than the console
// (components.md §9.2 "entity banners"): an expected customer with no devices,
// or a customer whose devices went silent together.
type EntityBanner struct {
	Kind     string // "missing" | "silence"
	Customer state.CustomerState
	Silent   int // silence: devices UNSEEN
	Total    int // silence: active devices
}

// SilenceMinDevices and SilenceShare are the architecture §4.3 customer-wide
// collapse thresholds: at least 5 devices and at least half of the active ones.
// The rule itself lives in internal/state (CustomerCollapse).
const (
	SilenceMinDevices = state.CollapseMinDevices
	SilenceShare      = state.CollapseShare
)

// Silence reports whether a customer's devices are in customer-wide silence and
// how many of how many. It calls state.CustomerCollapse, which owns the §4.3 rule.
func Silence(c state.CustomerState) (silent, total int, is bool) {
	col, is := state.CustomerCollapse(c)
	return col.Affected, col.Total, is
}

// EntityBanners lists the entity banners of a view, MISSING customers first.
func EntityBanners(v state.FleetView) []EntityBanner {
	var out []EntityBanner
	for _, c := range v.Customers {
		if c.Status == state.CustomerMissing {
			out = append(out, EntityBanner{Kind: "missing", Customer: c})
		}
	}
	for _, c := range v.Customers {
		if s, n, is := Silence(c); is {
			out = append(out, EntityBanner{Kind: "silence", Customer: c, Silent: s, Total: n})
		}
	}
	return out
}
