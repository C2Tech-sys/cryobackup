package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/config"
	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/logx"
)

// PL-M wiring: a built serve owns a host-stall detector, hands its banners to the evaluator that feeds
// every page, and Run starts it and stops it with the context. The detector's own rules are tested in
// internal/console/health; these tests prove only that Build and Run connect it.

// hostSeams replaces the detector's clocks with a script of one stall: the first reading is the origin, the
// second is 45 s later on both clocks (a 5 s wake that came 40 s late). Its Wait returns true once, then
// blocks until the context ends. started closes on the first Wait; stopped closes when Wait saw the
// context end, which is Run's stop condition.
func hostSeams(app *App) (started, stopped <-chan struct{}) {
	s, e := make(chan struct{}), make(chan struct{})
	base := time.Now().Add(-time.Minute) // within 24 h of the console's real clock
	var mu sync.Mutex
	reads, waits := 0, 0
	app.HostWatch.Now = func() (time.Duration, time.Time) {
		mu.Lock()
		defer mu.Unlock()
		reads++
		if reads == 1 {
			return 0, base
		}
		return 45 * time.Second, base.Add(45 * time.Second)
	}
	app.HostWatch.Wait = func(ctx context.Context, d time.Duration) bool {
		mu.Lock()
		waits++
		first := waits == 1
		mu.Unlock()
		if first {
			close(s)
			return true
		}
		<-ctx.Done()
		close(e)
		return false
	}
	return s, e
}

func hostStallServeApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	if code, out, errb := run(t, "", initArgs(dir, "--master-key-copy-confirmed")...); code != 0 {
		t.Fatalf("init: %d\n%s\n%s", code, out, errb)
	}
	cfg, err := config.Read(filepath.Join(dir, "config.json"), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.InsecureHTTPLab, cfg.AgentListen, cfg.AdminListen = true, "127.0.0.1:0", "127.0.0.1:0"
	cfg.AdminpathSocket = filepath.Join(dir, "a.sock")
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	app, err := Build(context.Background(), cfg, BuildOptions{Backend: &fixtures.Backend{}, Log: logx.New(&logs, logx.LevelDebug)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return app
}

// Build sets App.HostWatch in serve and leaves it nil in fixtures mode (the fixture clock is frozen).
func TestHostWatchIsBuiltInServeAndNotInFixtures(t *testing.T) {
	app := hostStallServeApp(t)
	if app.HostWatch == nil {
		t.Fatal("serve built no host-stall detector")
	}
	fcfg := config.Default()
	fcfg.Resolve()
	fcfg.Fixtures = true
	fcfg.AdminListen = "127.0.0.1:0"
	fapp, err := Build(context.Background(), fcfg, BuildOptions{FixturesPassword: "fixtures-pass-1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fapp.Close)
	if fapp.HostWatch != nil {
		t.Fatalf("fixtures mode built a host-stall detector: %+v", fapp.HostWatch)
	}
}

// The evaluator behind the pages reads the App's own detector: a stall the running watcher records shows on
// the dashboard as the host_stalled banner. This one test needs both wiring lines of Build (the detector
// and fleet.HostStall) and the one of Run (the goroutine).
func TestHostStallReachesTheDashboardBanner(t *testing.T) {
	app := hostStallServeApp(t)
	started, _ := hostSeams(app)
	base := r3Serve(t, app)
	b := r3SignIn(t, app, base)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("Run never started the host-stall detector")
	}
	var body string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		res, got := b.do("GET", "/", nil)
		if res.StatusCode != 200 {
			t.Fatalf("GET /: %d %.200s", res.StatusCode, got)
		}
		body = got
		if strings.Contains(body, "The host stalled 40 s at") {
			break
		}
		if time.Now().After(deadline) {
			i := strings.Index(body, `id="banners"`)
			t.Fatalf("no host-stalled banner on the dashboard; banners section: %.1200s", body[max(i, 0):])
		}
	}
	if !strings.Contains(body, "(1 stall in 24 h)") {
		t.Fatalf("banner lacks its count: %.1200s", body)
	}
}

// Run stops the detector with its context: Run returns, and the detector's wait saw the context end.
func TestRunStopsTheHostWatchWithItsContext(t *testing.T) {
	app := hostStallServeApp(t)
	started, stopped := hostSeams(app)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan struct{})
	go func() { defer close(ended); _ = app.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-ended })
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("Run never started the host-stall detector")
	}
	cancel()
	for _, c := range []struct {
		name string
		ch   <-chan struct{}
	}{{"the detector", stopped}, {"Run", ended}} {
		select {
		case <-c.ch:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s did not stop with the context", c.name)
		}
	}
}

// Build also hands the detector's doubt to the evaluator (ADR 0037 decision 3): a console that has just
// started cannot rule out a stall it has no history of, so an open host_stalled alarm is not resolved by a restart.
func TestHostStallDoubtIsWiredInServe(t *testing.T) {
	app := hostStallServeApp(t)
	f, err := app.Admin.Fleet.Alarms(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.View.InDoubt {
		if d.ID == health.BannerHostStalled {
			return
		}
	}
	t.Fatalf("a console that has just started does not doubt host_stalled: %v", f.View.InDoubt)
}
