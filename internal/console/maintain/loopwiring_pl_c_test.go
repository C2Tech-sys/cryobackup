package maintain

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// PL-C-fix1: the stale-lock tests in stalelock_pl_c_test.go call unlockInterruptedDumps and
// set w.stopping by hand, so none of them noticed when Loop stopped doing either. These drive
// Loop itself, and pin that the start-up unlock honours Loop's context.

// shortSocket returns a socket path in a short temp directory (unix socket paths are limited).
func shortSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "a.sock")
}

// quietScheduler switches maintenance off for every device, so that Loop's own passes
// (usage refresh, retention, their unlock steps) run no restic against the repository and
// the unlock calls a test counts are the ones under test.
func quietScheduler(t *testing.T, e *tenv) {
	t.Helper()
	err := e.st.Write(e.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE maintenance_schedule SET enabled = 0`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// unlockRunsClosed counts the finished console unlock runs of the escrowed device without
// failing on one still open (unlike finishedUnlockRuns).
func unlockRunsClosed(e *tenv) int {
	n := 0
	for _, r := range e.consoleRuns(e.esc) {
		if r.Kind == "unlock" && r.FinishedAt != nil {
			n++
		}
	}
	return n
}

// runLoop starts Loop on its own context and returns the cancel and the channel of its result.
func runLoop(e *tenv) (context.CancelFunc, <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.w.Loop(ctx) }()
	return cancel, done
}

func waitLoop(t *testing.T, done <-chan error, within time.Duration) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Loop returned %v", err)
		}
	case <-time.After(within):
		t.Fatalf("Loop did not stop within %v", within)
	}
}

// TestPLCLoopStartUnlocksAfterADownloadThatFailedSinceThePreviousPass: Loop on start reads the
// previous scheduler pass and the console's failed download rows, and unlocks that device's
// repository once. Fails when Loop does not call unlockInterruptedDumps (no unlock ever runs).
func TestPLCLoopStartUnlocksAfterADownloadThatFailedSinceThePreviousPass(t *testing.T) {
	old := interruptedDumpDelay
	interruptedDumpDelay = 0
	t.Cleanup(func() { interruptedDumpDelay = old })
	sock := shortSocket(t)
	e := newTenv(t, []fakeRule{{Cmd: "unlock"}}, func(c *Config) { c.SocketPath = sock; c.TickEvery = time.Hour })
	quietScheduler(t, e)
	plantSchedulerPass(t, e, 10*time.Minute)
	plantDownloadRow(t, e, "01JPLCLOOP0000000000000001", e.esc, "unavailable", 5*time.Minute)
	plantDownloadRow(t, e, "01JPLCLOOP0000000000000002", e.held, "unavailable", 3*time.Hour) // before the pass

	cancel, done := runLoop(e)
	defer cancel()
	deadline := time.Now().Add(20 * time.Second)
	for unlockRunsClosed(e) == 0 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Loop started no unlock for the device whose download failed after the previous pass")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	waitLoop(t, done, 30*time.Second)
	if n := unlockCalls(t, e); n != 1 {
		t.Fatalf("%d unlock calls, want exactly 1", n)
	}
	if n := finishedUnlockRuns(t, e); n != 1 {
		t.Fatalf("%d unlock runs for the device, want 1", n)
	}
}

// TestPLCLoopStopCutsADownloadAndDrainUnlocksIt: Loop's context is done while a download
// streams over the admin-path socket, and the download then ends in an error (the browser
// goes away) while the server is still waiting out its shutdown grace, which is BEFORE Drain
// begins: within its shutdown grace (shutdownGrace, 10 s) the server does not finish its
// shutdown before the handler returns. Loop must have told the worker it is stopping, or that
// end is not noted as a cut and nothing unlocks the repository (Drain finds no flight). Fails
// when Loop does not set stopping, provided the download ends inside that grace (the test
// cancels it about 2 s in); on a machine slow enough to pass the grace, Drain's own stopDumps
// takes the flight and the test can pass without the flag, but it never fails with it.
func TestPLCLoopStopCutsADownloadAndDrainUnlocksIt(t *testing.T) {
	sock := shortSocket(t)
	e := newTenv(t, stalledDumpRules(t, 0), func(c *Config) { c.SocketPath = sock; c.TickEvery = time.Hour })
	quietScheduler(t, e)
	cancel, done := runLoop(e)
	defer cancel()

	cl := adminpath.NewClient(sock, adminpath.ClientOptions{})
	defer cl.Close()
	var pingErr error
	for i := 0; i < 100; i++ {
		if _, pingErr = cl.Ping(context.Background()); pingErr == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if pingErr != nil {
		t.Fatalf("ping: %v", pingErr)
	}
	dctx, dcancel := context.WithCancel(context.Background())
	defer dcancel()
	dumpErr := make(chan error, 1)
	go func() {
		_, err := cl.Dump(dctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
		dumpErr <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	for started := false; !started; {
		for _, c := range e.repoCalls() {
			if len(c.Args) > 0 && c.Args[0] == "dump" {
				started = true
			}
		}
		if !started {
			if time.Now().After(deadline) {
				t.Fatal("the download never started")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if n := unlockCalls(t, e); n != 0 {
		t.Fatalf("%d unlock calls before the stop, want 0", n)
	}

	cancel()
	// Let Loop's stop reach the worker (two seconds at most: without the flag set it never
	// does, and the test goes on to fail on the missing unlock), then the browser goes away.
	for i := 0; i < 100 && !e.w.stopping.Load(); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	dcancel()
	select {
	case err := <-dumpErr:
		if err == nil {
			t.Fatal("the cut download returned no error to the client")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the client's download did not end")
	}
	waitLoop(t, done, 45*time.Second)
	if n := unlockCalls(t, e); n != 1 {
		t.Fatalf("%d unlock calls after the stop, want 1 (the cut download's device)", n)
	}
	if n := finishedUnlockRuns(t, e); n != 1 {
		t.Fatalf("%d unlock runs, want 1", n)
	}
}

// TestPLCStartUnlockStopsWithLoopContext: the start-up unlock ends when Loop's context does,
// both in its delay and in the unlock it already started, so Drain (which waits for tracked
// background work) returns at once instead of holding its grace.
func TestPLCStartUnlockStopsWithLoopContext(t *testing.T) {
	t.Run("stop during the delay", func(t *testing.T) {
		old := interruptedDumpDelay
		interruptedDumpDelay = time.Hour
		t.Cleanup(func() { interruptedDumpDelay = old })
		e := newTenv(t, []fakeRule{{Cmd: "unlock"}}, nil)
		plantSchedulerPass(t, e, time.Hour)
		plantDownloadRow(t, e, "01JPLCSTOP0000000000000001", e.esc, "unavailable", time.Minute)
		ctx, cancel := context.WithCancel(e.ctx)
		e.w.unlockInterruptedDumps(ctx)
		cancel()
		start := time.Now()
		drainWithin(t, e, 30*time.Second)
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("Drain took %v: the start-up unlock kept waiting after Loop's context ended", took)
		}
		if n := unlockCalls(t, e); n != 0 {
			t.Fatalf("%d unlock calls after a stop during the delay, want 0", n)
		}
	})
	t.Run("stop during the unlock", func(t *testing.T) {
		old := interruptedDumpDelay
		interruptedDumpDelay = 0
		t.Cleanup(func() { interruptedDumpDelay = old })
		e := newTenv(t, []fakeRule{{Cmd: "unlock", SleepMS: 60000}}, nil)
		plantSchedulerPass(t, e, time.Hour)
		plantDownloadRow(t, e, "01JPLCSTOP0000000000000002", e.esc, "unavailable", time.Minute)
		ctx, cancel := context.WithCancel(e.ctx)
		e.w.unlockInterruptedDumps(ctx)
		deadline := time.Now().Add(20 * time.Second)
		for unlockCalls(t, e) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("the start-up unlock never started")
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		start := time.Now()
		drainWithin(t, e, 30*time.Second)
		if took := time.Since(start); took > 10*time.Second {
			t.Fatalf("Drain took %v: the start-up unlock kept running after Loop's context ended", took)
		}
	})
}
