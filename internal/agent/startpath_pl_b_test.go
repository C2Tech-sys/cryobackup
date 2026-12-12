package agent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/agent/journal"
	"github.com/c2tech-sys/cryobackup/internal/agent/supervisor"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-B: what the start does for a run the previous process left open (a power
// cut): Event Log 1021 for a restore, and a restic unlock in the background.

const (
	plbRestoreID = "01JB0000000000000000000PB1"
	plbBackupID  = "01JB0000000000000000000PB2"
	plbSnap      = "c4709fdaf86559b31287cd581af7076550d83b73b567458d851dcbdbb8d975cd"
	// plbRestoreExit makes the test binary, run as restic, answer "restore"
	// with a network-looking error and this exit code (see init below).
	plbRestoreExit = "CRYO_PLB_RESTORE_EXIT"
	plbRestoreHold = "CRYO_PLB_RESTORE_HOLD"
)

// init turns the test binary into a restic whose "restore" fails with the
// stderr of an unreachable gateway and the exit code in plbRestoreExit. Every
// other restic command falls through to the fakerestic scenario of the test
// (TestMain).
func init() {
	code := os.Getenv(plbRestoreExit)
	if code == "" || len(os.Args) < 2 || os.Args[1] != "restore" {
		return
	}
	fmt.Fprintln(os.Stderr, `{"message_type":"exit_error","code":1,"message":"Fatal: unable to open repository at rest:https://gateway.example/dev/: dial tcp 10.0.0.9:443: connect: connection refused"}`)
	if os.Getenv(plbRestoreHold) != "" {
		time.Sleep(time.Minute)
	}
	var n int
	_, _ = fmt.Sscanf(code, "%d", &n)
	os.Exit(n)
}

// plbEventSink collects the Event Log lines of an agent.
type plbEventSink struct {
	mu sync.Mutex
	ev []string
}

func (e *plbEventSink) hook(level string, id uint32, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ev = append(e.ev, fmt.Sprintf("%s %d %s", level, id, msg))
}

func (e *plbEventSink) with(id uint32) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, l := range e.ev {
		if strings.Contains(l, fmt.Sprintf(" %d ", id)) {
			out = append(out, l)
		}
	}
	return out
}

// plbJournal opens the state directory's journal and seeds it with open runs
// of the given kinds (id -> kind) as a process that died would have left them.
func plbSeed(t *testing.T, dir string, open map[string]restic.Kind, mutate func(*journal.Journal)) {
	t.Helper()
	ctx := context.Background()
	jr, err := journal.Open(ctx, journal.Options{Path: config.Layout{Root: dir}.JournalFile()})
	if err != nil {
		t.Fatal(err)
	}
	for id, kind := range open {
		trig := api.TriggerSchedule
		if kind == restic.KindRestore {
			trig = api.TriggerManual
		}
		if err := jr.StartRun(ctx, api.RunRecord{ID: id, Kind: kind, Trigger: trig,
			StartedAt: time.Now().UTC().Add(-time.Minute), Attempt: 1, AgentVersion: "0.4.0"}); err != nil {
			t.Fatal(err)
		}
	}
	if mutate != nil {
		mutate(jr)
	}
	_ = jr.Close()
}

// plbOptions is fakeOptions with the unlock seam: calls counts attempts, the
// first fails of them fail (exit 1, network) before one succeeds.
func plbOptions(t *testing.T, calls *atomic.Int32, fails int32) (Options, *plbEventSink) {
	t.Helper()
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "backup_ok")
	o := fakeOptions(t, dir)
	sink := &plbEventSink{}
	o.eventHook = sink.hook
	o.startUnlockDelays = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}
	o.startUnlockRun = func(ctx context.Context, _ []string) (unlockResult, error) {
		if n := calls.Add(1); n <= fails {
			return unlockResult{exit: 1, class: restic.ClassNetwork, removed: -1}, nil
		}
		return unlockResult{removed: -1}, nil
	}
	return o, sink
}

// A journal with an open restore run: the start closes it as interrupted, writes
// exactly one Event Log 1021 in the graceful path's words, and unlocks once.
func TestStartPathRestoreEventAndUnlock(t *testing.T) {
	var calls atomic.Int32
	o, sink := plbOptions(t, &calls, 0)
	plbSeed(t, o.StateDir, map[string]restic.Kind{plbRestoreID: restic.KindRestore}, nil)

	run := start(t, o)
	waitFor(t, "the unlock", 20*time.Second, func() bool { return calls.Load() >= 1 })
	time.Sleep(400 * time.Millisecond) // a second unlock or event would show now
	run.stop()

	if got := calls.Load(); got != 1 {
		t.Errorf("unlock attempts = %d, want exactly 1 (no second unlock after a success)", got)
	}
	ev := sink.with(1021)
	if len(ev) != 1 || ev[0] != "error 1021 restore interrupted: interrupted" {
		t.Errorf("Event Log 1021 lines = %q, want exactly one: restore interrupted: interrupted", ev)
	}
	for _, l := range ev {
		if strings.ContainsAny(l, `\/`) {
			t.Errorf("event carries a path: %q", l)
		}
	}
}

// A backup killed with the process left a (non-exclusive) restic lock too: it
// is unlocked, and it gets no restore event.
func TestStartPathBackupUnlocksWithoutRestoreEvent(t *testing.T) {
	var calls atomic.Int32
	o, sink := plbOptions(t, &calls, 0)
	plbSeed(t, o.StateDir, map[string]restic.Kind{plbBackupID: restic.KindBackup}, nil)

	run := start(t, o)
	waitFor(t, "the unlock", 20*time.Second, func() bool { return calls.Load() >= 1 })
	time.Sleep(300 * time.Millisecond)
	run.stop()
	if got := calls.Load(); got != 1 {
		t.Errorf("unlock attempts = %d, want 1", got)
	}
	if ev := sink.with(1021); len(ev) != 0 {
		t.Errorf("a backup closed at start wrote 1021: %q", ev)
	}
}

// The gateway is unreachable at first: the unlock retries and later succeeds,
// then stops.
func TestStartPathUnlockRetriesUntilTheGatewayAnswers(t *testing.T) {
	var calls atomic.Int32
	o, _ := plbOptions(t, &calls, 2) // two failures, the third succeeds
	plbSeed(t, o.StateDir, map[string]restic.Kind{plbRestoreID: restic.KindRestore}, nil)

	run := start(t, o)
	waitFor(t, "three attempts", 20*time.Second, func() bool { return calls.Load() >= 3 })
	time.Sleep(400 * time.Millisecond)
	run.stop()
	if got := calls.Load(); got != 3 {
		t.Errorf("unlock attempts = %d, want 3 (two failures, one success, then no more)", got)
	}
}

// A run closed gracefully by the previous process (it is not open) leaves
// nothing for the start to unlock or report.
func TestStartPathGracefullyClosedRunNeedsNothing(t *testing.T) {
	var calls atomic.Int32
	o, sink := plbOptions(t, &calls, 0)
	plbSeed(t, o.StateDir, map[string]restic.Kind{plbRestoreID: restic.KindRestore}, func(jr *journal.Journal) {
		fin := time.Now().UTC().Add(-30 * time.Second)
		rec := api.RunRecord{ID: plbRestoreID, Kind: restic.KindRestore, Trigger: api.TriggerManual,
			StartedAt: time.Now().UTC().Add(-time.Minute), Attempt: 1, AgentVersion: "0.4.0",
			FinishedAt: &fin, Outcome: restic.OutcomeInterrupted, Stats: api.RunStats{RestoreResult: api.RestoreResultInterrupted}}
		if err := jr.FinishRun(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	})

	run := start(t, o)
	time.Sleep(800 * time.Millisecond)
	run.stop()
	if got := calls.Load(); got != 0 {
		t.Errorf("unlock attempts = %d for a run closed earlier, want 0", got)
	}
	if ev := sink.with(1021); len(ev) != 0 {
		t.Errorf("1021 written for a run closed earlier: %q", ev)
	}
}

// With no run left open there is nothing to unlock (the common start).
func TestStartPathNothingOpenNothingUnlocked(t *testing.T) {
	var calls atomic.Int32
	o, _ := plbOptions(t, &calls, 0)
	run := start(t, o)
	time.Sleep(600 * time.Millisecond)
	run.stop()
	if got := calls.Load(); got != 0 {
		t.Errorf("unlock attempts = %d with no stale run, want 0", got)
	}
}

// The real unlock is "restic unlock" without --remove-all (it removes stale
// locks only) and it never delays the start: Run is up and the boot run
// proceeds whatever it does.
func TestStartPathRealUnlockIsNotRemoveAll(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "backup_ok")
	out := filepath.Join(t.TempDir(), "fake.out")
	t.Setenv(fakerestic.Out, out)
	o := fakeOptions(t, dir)
	plbSeed(t, dir, map[string]restic.Kind{plbRestoreID: restic.KindRestore}, nil)

	run := start(t, o)
	waitFor(t, "restic unlock", 30*time.Second, func() bool {
		b, _ := os.ReadFile(out)
		return strings.Contains(string(b), "ARGS unlock")
	})
	run.stop()
	b, _ := os.ReadFile(out)
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSuffix(l, "\r")
		if strings.HasPrefix(l, "ARGS unlock") {
			n++
			if l != "ARGS unlock" && !strings.HasPrefix(l, "ARGS unlock ") || strings.Contains(l, "remove-all") {
				t.Errorf("unlock command line = %q (must never carry --remove-all)", l)
			}
		}
	}
	if n != 1 {
		t.Errorf("restic unlock ran %d times, want 1", n)
	}
}

// capture is a slog handler that keeps every message and renders attributes.
type plbCapture struct {
	mu   sync.Mutex
	msgs []string
	text []string
}

func (c *plbCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *plbCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	line := r.Message
	r.Attrs(func(a slog.Attr) bool { line += " " + a.Key + "=" + a.Value.String(); return true })
	c.msgs = append(c.msgs, r.Message)
	c.text = append(c.text, line)
	return nil
}
func (c *plbCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *plbCapture) WithGroup(string) slog.Handler      { return c }

// The retry loop ends promptly when the agent's stop context ends, even in the
// middle of a long wait; and it gives up, loudly and path-free, after the last
// attempt.
func TestStartUnlockStopsWithTheAgentAndGivesUp(t *testing.T) {
	cap := &plbCapture{}
	fail := func(context.Context, []string) (unlockResult, error) {
		return unlockResult{exit: 1, class: restic.ClassNetwork, removed: -1}, nil
	}

	// Stop during the wait before a retry.
	a := &Agent{o: Options{startUnlockRun: fail, startUnlockDelays: []time.Duration{time.Hour, time.Hour}}, log: slog.New(cap)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.startUnlock(ctx, []string{plbRestoreID}); close(done) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the unlock retry loop did not exit after the stop context was cancelled")
	}

	// A context cancelled before the first attempt: no attempt at all.
	var calls atomic.Int32
	a2 := &Agent{o: Options{startUnlockRun: func(context.Context, []string) (unlockResult, error) { calls.Add(1); return unlockResult{}, nil },
		startUnlockDelays: []time.Duration{time.Hour}}, log: slog.New(cap)}
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	a2.startUnlock(cctx, []string{plbRestoreID})
	if calls.Load() != 0 {
		t.Errorf("an unlock ran after the stop context ended")
	}

	// Every attempt fails: it tries len(delays)+1 times and says so.
	var n atomic.Int32
	a3 := &Agent{o: Options{startUnlockRun: func(context.Context, []string) (unlockResult, error) {
		n.Add(1)
		return unlockResult{exit: 1, class: restic.ClassNetwork, removed: -1}, nil
	}, startUnlockDelays: []time.Duration{time.Millisecond, time.Millisecond}}, log: slog.New(cap)}
	a3.startUnlock(context.Background(), []string{plbRestoreID})
	if n.Load() != 3 {
		t.Errorf("attempts = %d, want 3", n.Load())
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	var gaveUp bool
	for _, l := range cap.text {
		if strings.Contains(l, "gave up") {
			gaveUp = true
			if !strings.Contains(l, "class=network") {
				t.Errorf("the give-up line carries no class: %q", l)
			}
		}
		if strings.ContainsAny(l, `\/`) {
			t.Errorf("a log line carries a path: %q", l)
		}
	}
	if !gaveUp {
		t.Errorf("no give-up line; log:\n%s", strings.Join(cap.text, "\n"))
	}
	for _, m := range cap.msgs {
		if !logx.FreeTextKept(m) {
			t.Errorf("log message %q would be redacted by logx", m)
		}
	}
}

// ---- item 2: a stopped restore is never "repo_unreachable" -------------------

// plbSupervise boots an agent on the fake restic and runs one superviseRestore
// whose restic is the test binary answering "restore" with exit code exit and a
// network-looking stderr (plbRestoreExit).
func plbSupervise(t *testing.T, exit string, hold bool, prep func(a *Agent, cancel context.CancelCauseFunc)) (stopped bool, fatal api.RestoreResultClass, res supervisor.Result) {
	t.Helper()
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "backup_ok")
	t.Setenv(plbRestoreExit, exit)
	if hold {
		t.Setenv(plbRestoreHold, "1")
	}
	o := fakeOptions(t, dir)
	o.Logger = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	cmd, err := restic.Restore(restic.RestoreOptions{SnapshotID: plbSnap, Target: filepath.Join(t.TempDir(), "t")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	if prep != nil {
		prep(a, cancel)
	}
	res, stopped, fatal = a.superviseRestore(ctx, plbRestoreID, cmd)
	return stopped, fatal, res
}

// Exit 130 with a stderr that looks like a network failure is a stop, not an
// unreachable repository. (Before PL-B: repo_unreachable.)
func TestSuperviseRestoreExit130IsInterruptedNotNetwork(t *testing.T) {
	stopped, fatal, res := plbSupervise(t, "130", false, nil)
	if res.ExitCode != 130 {
		t.Fatalf("exit = %d, want 130 (the fake did not run)", res.ExitCode)
	}
	if fatal != api.RestoreResultInterrupted {
		t.Errorf("class = %q, want %q", fatal, api.RestoreResultInterrupted)
	}
	if !stopped {
		t.Errorf("stopped = false: the caller would skip restic unlock for a killed restic")
	}
}

// The agent is stopping when restic ends, whatever the exit code and stderr:
// interrupted.
func TestSuperviseRestoreWhileAgentStoppingIsInterrupted(t *testing.T) {
	stopped, fatal, res := plbSupervise(t, "1", false, func(a *Agent, _ context.CancelCauseFunc) {
		a.mu.Lock()
		a.stopping = true
		a.mu.Unlock()
	})
	if res.ExitCode != 1 {
		t.Fatalf("exit = %d, want 1", res.ExitCode)
	}
	if fatal != api.RestoreResultInterrupted || !stopped {
		t.Errorf("class = %q stopped = %v, want interrupted/true", fatal, stopped)
	}
}

// The stop reaches the restore as a cancelled context (the service stop):
// interrupted, whatever restic's stderr said while it was dying.
func TestSuperviseRestoreStopByContextIsInterrupted(t *testing.T) {
	stopped, fatal, _ := plbSupervise(t, "1", true, func(_ *Agent, cancel context.CancelCauseFunc) {
		go func() {
			time.Sleep(700 * time.Millisecond)
			cancel(supervisor.ErrServiceStop)
		}()
	})
	if fatal != api.RestoreResultInterrupted || !stopped {
		t.Errorf("class = %q stopped = %v, want interrupted/true", fatal, stopped)
	}
}

// A real network failure (exit 1, the gateway refuses the connection) is still
// repo_unreachable, and restic was not stopped by the agent.
func TestSuperviseRestoreGenuineNetworkFailureStillUnreachable(t *testing.T) {
	stopped, fatal, res := plbSupervise(t, "1", false, nil)
	if res.ExitCode != 1 {
		t.Fatalf("exit = %d, want 1", res.ExitCode)
	}
	if fatal != api.RestoreResultRepoUnreachable {
		t.Errorf("class = %q, want %q", fatal, api.RestoreResultRepoUnreachable)
	}
	if stopped {
		t.Errorf("stopped = true for a restic that failed on its own")
	}
}

// The backup path classifies by the exit code first (restic.Map: 130 is
// interrupted or cancelled, stderr only decides exits 1 and 2), so the same
// pattern cannot occur there; this pins it.
func TestBackupRecordExit130WithNetworkStderrIsNotNetwork(t *testing.T) {
	for _, cancel := range []restic.CancelCause{restic.CancelNone, restic.CancelService, restic.CancelAgent} {
		r := restic.Map(restic.KindBackup, 130, restic.Evidence{Cancel: cancel, Stderr: restic.ClassNetwork})
		if r.ErrorClass == restic.ClassNetwork || r.Outcome == restic.OutcomeDeferred || r.Outcome == restic.OutcomeFailed {
			t.Errorf("cancel %v: exit 130 mapped to %+v", cancel, r)
		}
		var rec api.RunRecord
		fillRecord(&rec, supervisor.Result{ExitCode: 130, Restic: r})
		if rec.ErrorClass != "" {
			t.Errorf("cancel %v: record class = %q, want none", cancel, rec.ErrorClass)
		}
	}
}
