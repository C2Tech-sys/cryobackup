package health

import (
	"context"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/config"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// PL-M: the host-stall detector.
//
// A console on a VM or VPS can be frozen by its hypervisor for tens of seconds at a time (a measured
// production case: a kernel soft lockup of 78 s, 23 stalls in 6.6 days). From inside, nothing looks
// wrong: every timer simply fires late, agents see upload errors and the console says nothing. CLAUDE.md:
// every no-data path is an alarm condition. HostWatch wakes every config.HostStallIntervalS seconds,
// measures how late the wake came on the monotonic clock and on the wall clock, and records:
//
//   - a STALL when the monotonic clock says the wake was later than the threshold (the process was not
//     scheduled). If the wall clock saw the same, the clock is "both"; the length is the larger lateness.
//   - a CLOCK STEP when the wall clock moved against the monotonic one: any step backwards of more than
//     hostBackStepMin, or a step forwards of more than the threshold, with a normal monotonic gap. That
//     is not a pause (the process kept running), but it matters to every schedule the console keeps, so
//     it is logged and kept, never called a stall.
//
// A stall explains its own skew: when a gap is recorded as a stall, the wall clock lagging the monotonic
// one inside that gap (the wall clock froze with the guest, the monotonic clock did not) is part of the
// stall and is not also logged as a backward clock step. Only a wall clock that itself moved backwards
// by more than hostBackStepMin, or a forward skew above the threshold, is recorded as a step next to it.
//
// What it cannot see: a pause in which both guest clocks freeze (a live migration or a snapshot under
// kvmclock, say) and the wall clock is then slewed rather than stepped produces neither a stall nor a
// step, and is not detectable from inside the guest. A guest whose monotonic clock stops (a suspend)
// and whose wall clock is then stepped forward reads as a forward clock step, not as a pause.
//
// What the operator sees: one WARN log line per event (constant message, fields length_ms, clock, start_utc);
// the banner "host_stalled" on every page and in the daily digest while any stall is inside the last 24 h
// (a warning; critical from the third, HostStallEscalateAt); and the "host" row of the System health
// check (PL-N), which reads the same Status through Line and counts in overall. A warning is not mailed;
// the critical banner is, once, as a console alarm (ADR 0037).
//
// History is in memory: two bounded rings, one for stalls (hostRingSize) and one for clock steps
// (hostStepRingSize), so a flapping clock can never push a stall out of the 24 h window. A console
// restart forgets both, and the banner with it; the detector itself restarts with the console. Persisting it is out of scope.
// Because of that a stall alarm that is open cannot be taken as over for the first HostStallWindow of a watch (Doubts).
//
// Cost: one goroutine and one reused timer; nothing is allocated per wake except when an event is logged.
// Drill mode runs it (read-only, harmless: a drill copy that is being frozen is worth knowing); fixtures
// mode does not (the fixture clock is frozen, there is nothing real to watch).

// Constants of the detector.
const (
	// BannerHostStalled is the id of the stall banner. A named id, like BannerWorkerMode: it is not a
	// C-number, and it speaks for the "host" row of the System health page (adminapi healthRowBanners).
	BannerHostStalled = "host_stalled"
	// HostStallWindow is how long a stall keeps the banner up.
	HostStallWindow = 24 * time.Hour
	// HostStallEscalateAt is the number of stalls inside HostStallWindow from which the banner is critical.
	HostStallEscalateAt = 3
	// hostRingSize bounds the history. At the smallest threshold (10 s) a host stalling continuously would
	// fill it in well under a day, and the count then reads at most hostRingSize, which is far above
	// HostStallEscalateAt.
	hostRingSize = 128
	// hostStepRingSize bounds the clock-step history, a ring of its own: clock steps are not throttled
	// (a host with a misbehaving time source can step every wake) and must never evict a stall.
	hostStepRingSize = 32
	// hostBackStepMin: a wall clock that moved backwards against the monotonic one by more than this is a
	// clock step. Ordinary NTP slewing is milliseconds per wake.
	hostBackStepMin = time.Second
)

// Event kinds and clock names.
const (
	HostEventStall     = "stall"
	HostEventClockStep = "clock_step"
	// HostClockMonotonic and HostClockBoth say which clock saw a stall.
	HostClockMonotonic = "monotonic"
	HostClockBoth      = "both"
)

// HostEvent is one recorded stall or clock step.
type HostEvent struct {
	Kind string // HostEventStall or HostEventClockStep
	// Start is when it began, UTC: the previous wake.
	Start time.Time
	// Length is how late the wake came (a stall) or how far the wall clock moved against the monotonic
	// one (a clock step, always positive; Forward says the direction).
	Length time.Duration
	// Clock is HostClockMonotonic or HostClockBoth for a stall; "wall" for a clock step.
	Clock   string
	Forward bool // clock steps only
}

// Fixed log messages: each survives logx.FreeTextKept (a test proves it).
const (
	logHostStall     = "the host stalled: the console was not scheduled for longer than expected"
	logHostClockStep = "the system clock stepped: wall time moved against the monotonic clock"
)

// hostSample is one wake: the monotonic reading and the wall clock.
type hostSample struct {
	mono time.Duration
	wall time.Time
}

// HostWatch is the detector. Build one with NewHostWatch and run it with Run; the zero Interval and
// Threshold take the defaults. Now and Wait are injectable so a test runs in microseconds.
type HostWatch struct {
	// Interval is the time between wakes (default config.HostStallIntervalS seconds).
	Interval time.Duration
	// Threshold is how late a wake must be to count (default config.DefaultHostStallThresholdS seconds).
	Threshold time.Duration
	// Now returns the monotonic reading (time since an arbitrary origin, never stepped) and the wall
	// clock with its monotonic part stripped. Nil is the real clocks.
	Now func() (mono time.Duration, wall time.Time)
	// Wait blocks for d or until ctx ends, and reports whether d passed. Nil is a reused timer.
	Wait func(ctx context.Context, d time.Duration) bool
	// Log receives one line per event; nil is logx.Default().
	Log *logx.Logger

	mu     sync.Mutex
	stalls hostRing  // size hostRingSize
	steps  hostRing  // size hostStepRingSize
	began  time.Time // the wall clock at the first wake of Run; zero before Run
}

// hostRing is a bounded history, oldest overwritten first. The zero value is empty; the slice is
// allocated on the first add, so a HostWatch literal needs no setup.
type hostRing struct {
	buf  []HostEvent
	next int // slot of the next event
	n    int // events held, at most len(buf)
}

func (r *hostRing) add(e HostEvent, size int) {
	if r.buf == nil {
		r.buf = make([]HostEvent, size)
	}
	r.buf[r.next] = e
	r.next = (r.next + 1) % size
	if r.n < size {
		r.n++
	}
}

// each calls f for the held events, oldest first.
func (r *hostRing) each(f func(HostEvent)) {
	for i := r.n; i > 0; i-- {
		f(r.buf[((r.next-i)%len(r.buf)+len(r.buf))%len(r.buf)])
	}
}

// NewHostWatch returns a detector for a threshold of thresholdS seconds (config.HostStall.ThresholdS;
// a value below the floor, such as an unset zero, takes the default) with the real clocks.
func NewHostWatch(thresholdS int, log *logx.Logger) *HostWatch {
	w := &HostWatch{Log: log, Threshold: time.Duration(thresholdS) * time.Second}
	if thresholdS < config.HostStallMinThresholdS {
		w.Threshold = 0
	}
	return w
}

func (w *HostWatch) interval() time.Duration {
	if w.Interval > 0 {
		return w.Interval
	}
	return config.HostStallIntervalS * time.Second
}

func (w *HostWatch) threshold() time.Duration {
	if w.Threshold > 0 {
		return w.Threshold
	}
	return config.DefaultHostStallThresholdS * time.Second
}

func (w *HostWatch) log() *logx.Logger {
	if w.Log != nil {
		return w.Log
	}
	return logx.Default()
}

// realClock is the production Now: the monotonic reading is the time since the first call, taken from
// time.Since (which uses the monotonic clock), and the wall clock has its monotonic part stripped.
func realClock() func() (time.Duration, time.Time) {
	origin := time.Now()
	return func() (time.Duration, time.Time) {
		t := time.Now()
		return t.Sub(origin), t.Round(0)
	}
}

// timerWait is the production Wait: one timer, reset for each wake.
type timerWait struct{ t *time.Timer }

func (tw *timerWait) wait(ctx context.Context, d time.Duration) bool {
	if tw.t == nil {
		tw.t = time.NewTimer(d)
	} else {
		tw.t.Reset(d)
	}
	select {
	case <-ctx.Done():
		tw.t.Stop()
		return false
	case <-tw.t.C:
		return true
	}
}

// Run wakes every Interval and observes the gap since the last wake until ctx ends. It returns then.
func (w *HostWatch) Run(ctx context.Context) {
	now, wait := w.Now, w.Wait
	if now == nil {
		now = realClock()
	}
	if wait == nil {
		wait = (&timerWait{}).wait
	}
	iv := w.interval()
	prev := hostSample{}
	prev.mono, prev.wall = now()
	w.mu.Lock()
	w.began = prev.wall.UTC()
	w.mu.Unlock()
	for wait(ctx, iv) {
		var cur hostSample
		cur.mono, cur.wall = now()
		w.observe(prev, cur)
		prev = cur
	}
}

// observe judges one gap between two wakes (see the doc above).
func (w *HostWatch) observe(prev, cur hostSample) {
	iv, th := w.interval(), w.threshold()
	monoGap, wallGap := cur.mono-prev.mono, cur.wall.Sub(prev.wall)
	monoLate, wallLate := monoGap-iv, wallGap-iv
	if monoLate > th {
		late, clock := monoLate, HostClockMonotonic
		if wallLate > th {
			clock = HostClockBoth
			if wallLate > late {
				late = wallLate
			}
		}
		w.record(HostEvent{Kind: HostEventStall, Start: prev.wall.UTC(), Length: late, Clock: clock})
	}
	// The wall clock against the monotonic one. A stall that both clocks saw leaves skew near zero.
	stalled := monoLate > th
	switch skew := wallGap - monoGap; {
	case skew > th:
		w.record(HostEvent{Kind: HostEventClockStep, Start: prev.wall.UTC(), Length: skew, Clock: "wall", Forward: true})
	case skew < -hostBackStepMin && !stalled:
		w.record(HostEvent{Kind: HostEventClockStep, Start: prev.wall.UTC(), Length: -skew, Clock: "wall"})
	case skew < -hostBackStepMin && wallGap < -hostBackStepMin:
		// A stall explains a wall clock that lagged (wallGap between 0 and monoGap), not one that went back.
		w.record(HostEvent{Kind: HostEventClockStep, Start: prev.wall.UTC(), Length: -wallGap, Clock: "wall"})
	}
}

// record keeps e in the ring and says it once in the log.
func (w *HostWatch) record(e HostEvent) {
	w.mu.Lock()
	if e.Kind == HostEventStall {
		w.stalls.add(e, hostRingSize)
	} else {
		w.steps.add(e, hostStepRingSize)
	}
	w.mu.Unlock()
	start := e.Start.UTC().Format("20060102T150405Z")
	if e.Kind == HostEventStall {
		w.log().Warn(logHostStall, logx.Class("host_stall"), logx.Dur("length_ms", e.Length), logx.Str("clock", e.Clock), logx.Str("start_utc", start))
		return
	}
	dir := "backward"
	if e.Forward {
		dir = "forward"
	}
	w.log().Warn(logHostClockStep, logx.Class("clock_step"), logx.Dur("length_ms", e.Length), logx.Str("clock", e.Clock), logx.Str("direction", dir), logx.Str("start_utc", start))
}

// Events returns the events of kind (or every kind when empty) that began inside the 24 h before now,
// oldest first. It is a copy.
func (w *HostWatch) Events(now time.Time, kind string) []HostEvent {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []HostEvent
	cut := now.Add(-HostStallWindow)
	keep := func(e HostEvent) {
		if (kind == "" || e.Kind == kind) && e.Start.After(cut) {
			out = append(out, e)
		}
	}
	if kind == "" || kind == HostEventStall {
		w.stalls.each(keep)
	}
	if kind == "" || kind == HostEventClockStep {
		w.steps.each(keep)
	}
	if kind == "" { // both rings: merge by start, oldest first
		sort.SliceStable(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	}
	return out
}

// Host line statuses.
const (
	HostOK     = "ok"
	HostWarn   = "warn"
	HostFailed = "failed"
)

// Status is the host line's state at now: ok with no stall in the last 24 h, warn with one or two,
// failed (critical) from HostStallEscalateAt. It also returns the stalls it counted, oldest first.
func (w *HostWatch) Status(now time.Time) (string, []HostEvent) {
	st := w.Events(now, HostEventStall)
	switch {
	case len(st) == 0:
		return HostOK, nil
	case len(st) >= HostStallEscalateAt:
		return HostFailed, st
	}
	return HostWarn, st
}

// Banners is Evaluator.HostStall: nothing while the host line is ok, else the banner of the newest stall,
// worded in loc (the display zone; nil is UTC), a warning or, from HostStallEscalateAt stalls, critical.
func (w *HostWatch) Banners(now time.Time, loc *time.Location) []state.Banner {
	status, st := w.Status(now)
	if status == HostOK {
		return nil
	}
	if loc == nil {
		loc = time.UTC
	}
	last := st[len(st)-1]
	text := "The host stalled " + strconv.Itoa(hostSecs(last)) + " s at " + hostClock(last.Start, now, loc) + " (" + strconv.Itoa(len(st)) + " " + plural(len(st), "stall", "stalls") + " in 24 h)." +
		" The machine this console runs on stopped scheduling it (hypervisor or VPS), not CryoBackup: agents may have seen upload errors meanwhile."
	sev := state.SeverityAlarm
	if status == HostFailed {
		sev = state.SeverityCritical
		text += " Repeated stalls: ask the hypervisor or VPS provider."
	}
	return []state.Banner{{ID: BannerHostStalled, Severity: sev, Count: len(st), At: last.Start, Text: text}}
}

// Doubts is Evaluator.HostStallDoubts: the stall banner is in doubt until the watch has run for a whole
// HostStallWindow (and always before it runs), because a stall that happened before it began, or while
// the console was not running, is not in its history: a restart forgets every stall, and the banner with
// it. An open console alarm of host_stalled therefore ends only 24 h after the watch began, or when the
// view shows no stall after it has run that long (ADR 0037 decision 3).
func (w *HostWatch) Doubts(now time.Time) []state.Doubt {
	w.mu.Lock()
	began := w.began
	w.mu.Unlock()
	if began.IsZero() || now.Sub(began) < HostStallWindow {
		return []state.Doubt{{ID: BannerHostStalled}}
	}
	return nil
}

// Line is the host line for the System health page (the "host" row, PL-N): the same Status the banner
// reads, and with it a one-line text, empty while the line is ok, else "the host stalled N s at 3:04 PM CST,
// k stalls in 24 h" for the newest stall, worded in loc (the display zone; nil is UTC) exactly as the
// banner words its time. It adds no state: it is Status and a sentence.
func (w *HostWatch) Line(now time.Time, loc *time.Location) (status, text string) {
	status, st := w.Status(now)
	if status == HostOK {
		return status, ""
	}
	if loc == nil {
		loc = time.UTC
	}
	last := st[len(st)-1]
	return status, "the host stalled " + strconv.Itoa(hostSecs(last)) + " s at " + hostClock(last.Start, now, loc) + ", " +
		strconv.Itoa(len(st)) + " " + plural(len(st), "stall", "stalls") + " in 24 h"
}

// hostSecs is a stall's length in whole seconds, rounded to the nearest.
func hostSecs(e HostEvent) int { return int((e.Length + 500*time.Millisecond) / time.Second) }

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// hostClock words t the way the state engine words every banner time: "3:04 PM CST" on today's date in
// loc, else "Mon 2 Jan 3:04 PM CST".
func hostClock(t, now time.Time, loc *time.Location) string {
	lt, ln := t.In(loc), now.In(loc)
	if ly, lm, ld := lt.Date(); ly == ln.Year() && lm == ln.Month() && ld == ln.Day() {
		return lt.Format("3:04 PM MST")
	}
	return lt.Format("Mon 2 Jan 3:04 PM MST")
}
