package health

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/config"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// PL-M: the host-stall detector, driven by a scripted clock: no sleeping, so every test runs in microseconds.

var hostT0 = time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)

// step is one wake: how far the monotonic and the wall clock moved since the one before.
type step struct{ mono, wall time.Duration }

// even is n ordinary wakes (the interval on both clocks).
func even(n int) []step {
	s := make([]step, n)
	for i := range s {
		s[i] = step{5 * time.Second, 5 * time.Second}
	}
	return s
}

func steps(parts ...[]step) []step {
	var out []step
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// scripted runs a detector over the steps and returns it, its log and the wall time of its last wake.
func scripted(t *testing.T, script []step) (*HostWatch, *bytes.Buffer, time.Time) {
	t.Helper()
	var buf bytes.Buffer
	mono, wall := time.Duration(0), hostT0
	i := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &HostWatch{
		Log:       logx.New(&buf, logx.LevelInfo),
		Threshold: 30 * time.Second,
		Now:       func() (time.Duration, time.Time) { return mono, wall },
		Wait: func(ctx context.Context, d time.Duration) bool {
			if i >= len(script) {
				cancel()
				return false
			}
			mono += script[i].mono
			wall = wall.Add(script[i].wall)
			i++
			return ctx.Err() == nil
		},
	}
	w.Run(ctx)
	if i != len(script) {
		t.Fatalf("the detector consumed %d of %d wakes", i, len(script))
	}
	return w, &buf, wall
}

func TestHostNoStallIsOK(t *testing.T) {
	w, buf, now := scripted(t, even(200))
	if st, ev := w.Status(now); st != HostOK || len(ev) != 0 {
		t.Fatalf("status %s, %d events, want ok", st, len(ev))
	}
	if b := w.Banners(now, nil); len(b) != 0 {
		t.Fatalf("banners with no stall: %+v", b)
	}
	if buf.Len() != 0 {
		t.Fatalf("a quiet host logged: %s", buf.String())
	}
	// Jitter below the threshold (25 s late) is not a stall either.
	w, _, now = scripted(t, steps(even(3), []step{{30 * time.Second, 30 * time.Second}}, even(3)))
	if st, _ := w.Status(now); st != HostOK {
		t.Fatalf("a wake 25 s late (threshold 30 s) is %s, want ok", st)
	}
}

func TestHostOneMonotonicStallWarnsWithItsLength(t *testing.T) {
	// A 45 s gap for a 5 s wake: 40 s late.
	w, buf, now := scripted(t, steps(even(4), []step{{45 * time.Second, 45 * time.Second}}, even(2)))
	st, ev := w.Status(now)
	if st != HostWarn || len(ev) != 1 {
		t.Fatalf("status %s with %d stalls, want warn with 1", st, len(ev))
	}
	e := ev[0]
	if e.Length != 40*time.Second || e.Clock != HostClockBoth || e.Kind != HostEventStall {
		t.Fatalf("stall %+v, want 40 s seen by both clocks", e)
	}
	if want := hostT0.Add(20 * time.Second); !e.Start.Equal(want) { // the wake before the gap
		t.Fatalf("stall start %v, want the previous wake %v", e.Start, want)
	}
	loc := time.FixedZone("CST", -6*3600)
	b := w.Banners(now, loc)
	if len(b) != 1 || b[0].ID != BannerHostStalled || b[0].Severity != state.SeverityAlarm || b[0].Count != 1 {
		t.Fatalf("banner %+v, want one warning host_stalled", b)
	}
	// 08:00:20 UTC is 2:00 AM CST: worded in the display zone, with the length and the count.
	if want := "The host stalled 40 s at 2:00 AM CST (1 stall in 24 h)."; !strings.HasPrefix(b[0].Text, want) {
		t.Fatalf("banner text %q, want it to start %q", b[0].Text, want)
	}
	// Logged once, WARN, with the fixed message and the fields.
	if n := strings.Count(buf.String(), "\n"); n != 1 {
		t.Fatalf("%d log lines, want 1: %s", n, buf.String())
	}
	for _, want := range []string{`"level":"WARN"`, `"msg":"` + logHostStall + `"`, `"length_ms":40000`, `"clock":"both"`, `"start_utc":"20261209T080020Z"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log line lacks %s: %s", want, buf.String())
		}
	}
}

func TestHostMonotonicOnlyStallNamesTheMonotonicClock(t *testing.T) {
	// The process stopped (monotonic +65 s) but the wall clock did not move with it.
	w, _, now := scripted(t, []step{{65 * time.Second, 5 * time.Second}})
	_, ev := w.Status(now)
	if len(ev) != 1 || ev[0].Clock != HostClockMonotonic || ev[0].Length != 60*time.Second {
		t.Fatalf("stalls %+v, want one of 60 s seen by the monotonic clock", ev)
	}
}

func TestHostWallStepWithNormalMonotonicGapIsAClockStepNotAStall(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wall    time.Duration
		forward bool
		length  time.Duration
	}{
		{"forward an hour", 5*time.Second + time.Hour, true, time.Hour},
		{"back ten seconds", -5 * time.Second, false, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, buf, now := scripted(t, steps(even(2), []step{{5 * time.Second, tc.wall}}, even(2)))
			if st, ev := w.Status(now); st != HostOK || len(ev) != 0 {
				t.Fatalf("a clock step made the host line %s with stalls %+v", st, ev)
			}
			if b := w.Banners(now, nil); len(b) != 0 {
				t.Fatalf("a clock step raised a banner: %+v", b)
			}
			steps := w.Events(now.Add(-time.Minute), HostEventClockStep)
			if len(steps) != 1 || steps[0].Forward != tc.forward || steps[0].Length != tc.length {
				t.Fatalf("clock steps %+v, want one (forward %v, %v)", steps, tc.forward, tc.length)
			}
			if !strings.Contains(buf.String(), `"msg":"`+logHostClockStep+`"`) || strings.Contains(buf.String(), logHostStall) {
				t.Fatalf("log %s: want the clock-step line and no stall line", buf.String())
			}
		})
	}
}

func TestHostSmallWallJitterIsNeitherStallNorStep(t *testing.T) {
	w, buf, now := scripted(t, []step{{5 * time.Second, 5*time.Second + 20*time.Millisecond}, {5 * time.Second, 5*time.Second - 300*time.Millisecond}, {5 * time.Second, 5*time.Second + 29*time.Second}})
	if e := w.Events(now, ""); len(e) != 0 || buf.Len() != 0 {
		t.Fatalf("ordinary jitter recorded %+v, logged %s", e, buf.String())
	}
}

func TestHostThreeStallsEscalateToCritical(t *testing.T) {
	long := []step{{50 * time.Second, 50 * time.Second}}
	w, _, now := scripted(t, steps(even(1), long, even(1), long, even(1)))
	st, ev := w.Status(now)
	if st != HostWarn || len(ev) != 2 {
		t.Fatalf("after two stalls: %s %d, want warn 2", st, len(ev))
	}
	b := w.Banners(now, time.UTC)
	if b[0].Severity != state.SeverityAlarm || !strings.Contains(b[0].Text, "(2 stalls in 24 h)") {
		t.Fatalf("two stalls: %+v", b)
	}
	w, _, now = scripted(t, steps(even(1), long, even(1), long, even(1), long, even(1)))
	st, ev = w.Status(now)
	if st != HostFailed || len(ev) != HostStallEscalateAt {
		t.Fatalf("after three stalls: %s %d, want failed %d", st, len(ev), HostStallEscalateAt)
	}
	b = w.Banners(now, time.UTC)
	if len(b) != 1 || b[0].Severity != state.SeverityCritical || b[0].Count != 3 || !strings.Contains(b[0].Text, "(3 stalls in 24 h)") {
		t.Fatalf("three stalls: %+v", b)
	}
}

func TestHostStallsAgeOutAfter24Hours(t *testing.T) {
	w, _, now := scripted(t, steps(even(2), []step{{45 * time.Second, 45 * time.Second}}, even(1)))
	if st, _ := w.Status(now); st != HostWarn {
		t.Fatalf("fresh stall: %s", st)
	}
	stallAt := hostT0.Add(10 * time.Second) // the wake before the gap
	if st, _ := w.Status(stallAt.Add(HostStallWindow - time.Second)); st != HostWarn {
		t.Fatalf("23 h 59 m 59 s later: %s, want still warn", st)
	}
	if st, ev := w.Status(stallAt.Add(HostStallWindow + time.Second)); st != HostOK || len(ev) != 0 {
		t.Fatalf("24 h 1 s later: %s %+v, want ok", st, ev)
	}
	if b := w.Banners(stallAt.Add(HostStallWindow+time.Second), nil); len(b) != 0 {
		t.Fatalf("an aged-out stall still raises %+v", b)
	}
}

func TestHostRingIsBounded(t *testing.T) {
	long := []step{{50 * time.Second, 50 * time.Second}}
	var script []step
	for i := 0; i < 3*hostRingSize; i++ {
		script = append(script, long...)
	}
	w, _, now := scripted(t, script)
	w.mu.Lock()
	n := w.stalls.n
	w.mu.Unlock()
	if n != hostRingSize {
		t.Fatalf("ring holds %d, want %d", n, hostRingSize)
	}
	ev := w.Events(now, HostEventStall)
	if len(ev) != hostRingSize {
		t.Fatalf("%d stalls readable, want %d", len(ev), hostRingSize)
	}
	for i := 1; i < len(ev); i++ {
		if ev[i].Start.Before(ev[i-1].Start) {
			t.Fatalf("events not oldest first at %d", i)
		}
	}
}

func TestHostStoppedByContextWithNoGoroutineLeft(t *testing.T) {
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	w := &HostWatch{Interval: time.Millisecond, Threshold: time.Hour, Log: logx.New(&bytes.Buffer{}, logx.LevelInfo)} // the real clocks and the real timer
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutines %d before, %d after Run returned", before, after)
	}
	if e := w.Events(time.Now(), ""); len(e) != 0 {
		t.Fatalf("a quick real-time run recorded %+v", e)
	}
}

func TestHostRealWaitCancelledWhileWaiting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tw := &timerWait{}
	cancel()
	if tw.wait(ctx, time.Hour) {
		t.Fatal("a cancelled wait reported that the time passed")
	}
	if !tw.wait(context.Background(), time.Millisecond) || !tw.wait(context.Background(), time.Millisecond) {
		t.Fatal("the reused timer did not fire twice")
	}
}

func TestHostLogMessagesSurviveRedaction(t *testing.T) {
	for _, m := range []string{logHostStall, logHostClockStep} {
		if !logx.FreeTextKept(m) {
			t.Errorf("log message %q would be redacted to <path:...>", m)
		}
	}
}

func TestHostDefaultsAndFloor(t *testing.T) {
	w := NewHostWatch(0, nil) // unset: the default
	if w.threshold() != 30*time.Second || w.interval() != 5*time.Second {
		t.Fatalf("defaults %v / %v", w.threshold(), w.interval())
	}
	if NewHostWatch(config.HostStallMinThresholdS-1, nil).threshold() != 30*time.Second {
		t.Fatal("a threshold below the floor must take the default")
	}
	if NewHostWatch(45, nil).threshold() != 45*time.Second {
		t.Fatal("a configured threshold must be used")
	}
}

// The evaluator carries the banner into the view every page, the API and the digest are rendered from,
// worded in the display zone.
func TestEvaluatorRaisesTheHostBannerInTheDisplayZone(t *testing.T) {
	loc := chicago(t)
	e, c := newEval(t)
	w, _, _ := scripted(t, steps(even(2), []step{{45 * time.Second, 45 * time.Second}}, even(1)))
	c.t = hostT0.Add(time.Hour)
	e.HostStall = w.Banners
	e.DisplayLoc = func() *time.Location { return loc }
	f, err := e.Fleet(context.Background(), store.ScopeAll())
	if err != nil {
		t.Fatal(err)
	}
	b := banner(f, BannerHostStalled)
	if b == nil || b.Severity != state.SeverityAlarm || !strings.HasPrefix(b.Text, "The host stalled 40 s at 2:00 AM CST (1 stall in 24 h).") {
		t.Fatalf("the view carries %+v, want the warning in Central time", b)
	}
	e.HostStall = nil
	if f, _ = e.Fleet(context.Background(), store.ScopeAll()); banner(f, BannerHostStalled) != nil {
		t.Fatal("an evaluator without the detector raised the banner")
	}
}

// MEDIUM-1: clock steps live in a ring of their own; no number of them can evict a stall.
func TestHostClockStepsNeverEvictStalls(t *testing.T) {
	back := []step{{5 * time.Second, -5 * time.Second}} // wall 10 s back against a normal monotonic gap
	var script []step
	script = append(script, even(1)...)
	for i := 0; i < 3; i++ {
		script = append(script, step{50 * time.Second, 50 * time.Second}, even(1)[0])
	}
	for i := 0; i < 3*hostRingSize; i++ { // 384 backward steps, all within 24 h (10 s of wall time each way)
		script = append(script, back...)
	}
	w, _, now := scripted(t, script)
	st, ev := w.Status(now)
	if st != HostFailed || len(ev) != 3 {
		t.Fatalf("after 3 stalls and %d clock steps: status %s with %d stalls, want failed with 3", 3*hostRingSize, st, len(ev))
	}
	b := w.Banners(now, time.UTC)
	if len(b) != 1 || b[0].Severity != state.SeverityCritical || b[0].Count != 3 {
		t.Fatalf("banner %+v, want one critical host_stalled with count 3", b)
	}
	if n := len(w.Events(now.Add(-time.Hour), HostEventClockStep)); n != hostStepRingSize {
		t.Fatalf("%d clock steps held, want the ring's %d", n, hostStepRingSize)
	}
	if all := w.Events(now.Add(-time.Hour), ""); len(all) != 3+hostStepRingSize {
		t.Fatalf("%d events of every kind, want %d", len(all), 3+hostStepRingSize)
	}
}

// LOW-1: a monotonic-only stall (the wall clock froze with the guest) is one stall, not also a
// backward clock step; a wall clock that really went back inside a stall is still a step.
func TestHostStallDoesNotAlsoLogItsOwnSkewAsAClockStep(t *testing.T) {
	w, buf, now := scripted(t, []step{{65 * time.Second, 5 * time.Second}})
	if ev := w.Events(now, HostEventStall); len(ev) != 1 {
		t.Fatalf("stalls %+v, want one", ev)
	}
	if steps := w.Events(now, HostEventClockStep); len(steps) != 0 {
		t.Fatalf("a monotonic-only stall also recorded clock steps %+v", steps)
	}
	if strings.Contains(buf.String(), logHostClockStep) || strings.Count(buf.String(), "\n") != 1 {
		t.Fatalf("log %s: want the stall line only", buf.String())
	}
	// The wall clock went 20 s back while the process was stalled 65 s: the stall is recorded, and so is the step.
	w, _, now = scripted(t, []step{{65 * time.Second, -20 * time.Second}})
	steps := w.Events(now.Add(-time.Hour), HostEventClockStep)
	if len(w.Events(now.Add(-time.Hour), HostEventStall)) != 1 || len(steps) != 1 || steps[0].Forward || steps[0].Length != 20*time.Second {
		t.Fatalf("stall with a real backward step: stalls %+v steps %+v, want 1 stall and one 20 s backward step", w.Events(now.Add(-time.Hour), HostEventStall), steps)
	}
}
