package maintain

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-C item 1 (lab step 12): a worker stopped in the middle of a zip download left its
// restic lock in the device repository for days. These tests cover the two halves of the
// fix with the fake restic: Drain stops a download in flight and removes the lock its
// killed restic left (never --remove-all), and a worker that starts after one that died
// mid-download unlocks the repository once, from the download rows the console records.

// startStalledDump starts a download whose restic sends part of a tar and then waits (as a
// restic blocked on a slow browser does) and returns when restic was started.
func startStalledDump(t *testing.T, e *tenv, ctx context.Context) <-chan error {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		_, err := e.w.Dump(ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
		errc <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		for _, c := range e.repoCalls() {
			if c.Args[0] == "dump" {
				return errc
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the dump never started")
	return nil
}

func drainWithin(t *testing.T, e *tenv, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	e.w.Drain(ctx)
}

// unlockCalls returns the unlock invocations of the fake restic, failing the test when one
// removes every lock.
func unlockCalls(t *testing.T, e *tenv) int {
	t.Helper()
	n := 0
	for _, c := range e.repoCalls() {
		if c.Args[0] != "unlock" {
			continue
		}
		n++
		if strings.Contains(strings.Join(c.Args, " "), "--remove-all") {
			t.Fatal("a shutdown unlock removed every lock, not only stale ones")
		}
	}
	return n
}

// finishedUnlockRuns counts the closed unlock runs of the escrowed device, all trigger schedule.
func finishedUnlockRuns(t *testing.T, e *tenv) int {
	t.Helper()
	n := 0
	for _, r := range e.consoleRuns(e.esc) {
		if r.Kind != "unlock" {
			continue
		}
		if r.FinishedAt == nil || r.Outcome != string(restic.OutcomeSuccess) || r.Trigger != triggerSchedule {
			t.Fatalf("unlock run = %+v, want finished, success, trigger schedule", r)
		}
		n++
	}
	return n
}

// TestPLCDrainStopsADumpInFlightAndUnlocksItsRepository: Drain while a download streams
// stops restic (the download ends in an error, well before the fake's 60 s) and runs one
// unlock for that device. Without the change Drain returned with the download still
// running and no unlock was ever run.
func TestPLCDrainStopsADumpInFlightAndUnlocksItsRepository(t *testing.T) {
	e := newTenv(t, stalledDumpRules(t, 0), nil)
	errc := startStalledDump(t, e, e.ctx)
	start := time.Now()
	drainWithin(t, e, 30*time.Second)
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("the download finished without error after Drain stopped it")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the download is still running after Drain returned")
	}
	if took := time.Since(start); took > 40*time.Second {
		t.Fatalf("Drain took %v", took)
	}
	if n := unlockCalls(t, e); n != 1 {
		t.Fatalf("%d unlock calls, want 1", n)
	}
	if n := finishedUnlockRuns(t, e); n != 1 {
		t.Fatalf("%d unlock runs, want 1", n)
	}
}

// TestPLCDumpCutBeforeDrainStillUnlocks: the admin-path server closes the connection of a
// download at the end of its shutdown grace, which cancels the download before Drain
// starts. The download's own end notes the shutdown (Loop sets stopping) and Drain then
// unlocks that device.
func TestPLCDumpCutBeforeDrainStillUnlocks(t *testing.T) {
	e := newTenv(t, stalledDumpRules(t, 0), nil)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	errc := startStalledDump(t, e, ctx)
	e.w.stopping.Store(true)
	cancel()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("the cut download returned no error")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the cut download did not end")
	}
	if n := unlockCalls(t, e); n != 0 {
		t.Fatalf("%d unlock calls before Drain, want 0", n)
	}
	drainWithin(t, e, 30*time.Second)
	if n := unlockCalls(t, e); n != 1 {
		t.Fatalf("%d unlock calls after Drain, want 1", n)
	}
	if n := finishedUnlockRuns(t, e); n != 1 {
		t.Fatalf("%d unlock runs, want 1", n)
	}
}

// TestPLCDrainLeavesALockAloneWhenNoDumpWasCut: no download in flight, a download that
// completed, and one that failed before the shutdown began: Drain runs no unlock for any
// of them (a clean worker stop must not start restic runs).
func TestPLCDrainLeavesALockAloneWhenNoDumpWasCut(t *testing.T) {
	t.Run("nothing ran", func(t *testing.T) {
		e := newTenv(t, treeRules(t), nil)
		drainWithin(t, e, 10*time.Second)
		if n := unlockCalls(t, e); n != 0 {
			t.Fatalf("%d unlock calls", n)
		}
	})
	t.Run("completed", func(t *testing.T) {
		e := newTenv(t, treeRules(t), nil)
		if _, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/report.docx"), io.Discard); err != nil {
			t.Fatal(err)
		}
		drainWithin(t, e, 10*time.Second)
		if n := unlockCalls(t, e); n != 0 {
			t.Fatalf("%d unlock calls", n)
		}
	})
	t.Run("failed before the shutdown", func(t *testing.T) {
		e := newTenv(t, []fakeRule{
			{Cmd: "ls", Stdout: "inline:" + lsTreeJSON(lsNode("docs", "dir"))},
			{Cmd: "dump", Exit: 1, Stderr: "inline:Fatal: cannot dump file\n"},
			{Cmd: "unlock"},
		}, nil)
		if _, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard); err == nil {
			t.Fatal("the failing download succeeded")
		}
		drainWithin(t, e, 10*time.Second)
		if n := unlockCalls(t, e); n != 0 {
			t.Fatalf("%d unlock calls", n)
		}
	})
}

// TestPLCDrainUnlockFailureIsLoggedNotFatal: the unlock that cannot run is one WARN with a
// class and no path; Drain still returns.
func TestPLCDrainUnlockFailureIsLoggedNotFatal(t *testing.T) {
	rules := stalledDumpRules(t, 0)
	rules[2] = fakeRule{Cmd: "unlock", Exit: 1, Stderr: "inline:Fatal: unable to open repository\n"}
	e := newTenv(t, rules, nil)
	errc := startStalledDump(t, e, e.ctx)
	drainWithin(t, e, 30*time.Second)
	<-errc
	logs := e.logs.String()
	if !strings.Contains(logs, "dump_shutdown_unlock") || !strings.Contains(logs, "download cut by shutdown") {
		t.Fatalf("the failed shutdown unlock left no WARN:\n%s", logs)
	}
	if strings.Contains(logs, multiTree) || strings.Contains(logs, "big.bin") {
		t.Fatal("the shutdown unlock's log names a path")
	}
}

// TestPLCDrainUnlockIsBounded: an unlock that hangs is cut at shutdownUnlockBound; Drain
// returns, and the run is closed as interrupted rather than left open.
func TestPLCDrainUnlockIsBounded(t *testing.T) {
	old := shutdownUnlockBound
	shutdownUnlockBound = 2 * time.Second
	t.Cleanup(func() { shutdownUnlockBound = old })
	e := newTenv(t, stalledDumpRules(t, 60000), nil)
	errc := startStalledDump(t, e, e.ctx)
	start := time.Now()
	drainWithin(t, e, 30*time.Second)
	<-errc
	if took := time.Since(start); took > 40*time.Second {
		t.Fatalf("Drain took %v with a hanging unlock and a 2 s bound", took)
	}
	for _, r := range e.consoleRuns(e.esc) {
		if r.Kind == "unlock" && (r.FinishedAt == nil || r.Outcome != string(restic.OutcomeInterrupted)) {
			t.Fatalf("hung unlock run = %+v, want closed as interrupted", r)
		}
	}
}

// plantDownloadRow writes a download_zip restore of device with the given failure class
// (empty: delivered), finished ago before the test clock.
func plantDownloadRow(t *testing.T, e *tenv, id, device, class string, ago time.Duration) {
	t.Helper()
	fin := e.clk.Now().Add(-ago).UnixMilli()
	err := e.st.Write(e.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO restore_requests (id, device_id, snapshot_id, mode, overwrite, selection_count, selection_wrapped,
				status, error_class, started_at, finished_at, expires_at, created_at, updated_at)
			VALUES (?, ?, ?, 'download_zip', 'if-changed', 1, X'0102', 'ready', ?, ?, ?, ?, ?, ?)`,
			id, device, strings.Repeat("ab", 32), class, fin-1000, fin, fin+24*3600*1000, fin-2000, fin)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// plantSchedulerPass records a scheduler pass that began ago before the test clock.
func plantSchedulerPass(t *testing.T, e *tenv, ago time.Duration) {
	t.Helper()
	start := e.clk.Now().Add(-ago)
	if err := e.st.RecordJobRun(e.ctx, SchedulerJob, store.JobRun{Status: "ok", StartedAt: start, FinishedAt: start.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
}

func startupUnlock(t *testing.T, e *tenv) {
	t.Helper()
	old := interruptedDumpDelay
	interruptedDumpDelay = 0
	t.Cleanup(func() { interruptedDumpDelay = old })
	e.w.unlockInterruptedDumps(e.ctx)
	drainWithin(t, e, 30*time.Second) // waits for the background unlock
}

// TestPLCStartUnlocksAfterADownloadThatFailedSinceThePreviousPass: the console's record of a
// download that failed after the previous scheduler pass began (the worker died) makes the
// new worker unlock that device's repository once. Rows from before that pass, delivered
// rows and rows of other devices' older failures start nothing.
func TestPLCStartUnlocksAfterADownloadThatFailedSincetheLastPass(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "unlock"}}, nil)
	plantSchedulerPass(t, e, 10*time.Minute)
	plantDownloadRow(t, e, "01JPLCROW00000000000000001", e.esc, "unavailable", 5*time.Minute)
	plantDownloadRow(t, e, "01JPLCROW00000000000000002", e.held, "unavailable", 3*time.Hour) // before the pass
	plantDownloadRow(t, e, "01JPLCROW00000000000000003", e.deviceID("FRONTDESK-01"), "", time.Minute)
	startupUnlock(t, e)
	if n := unlockCalls(t, e); n != 1 {
		t.Fatalf("%d unlock calls, want 1 (the device whose download failed after the pass)", n)
	}
	if n := finishedUnlockRuns(t, e); n != 1 {
		t.Fatalf("%d unlock runs, want 1", n)
	}
}

// TestPLCStartWithNoFailedDownloadUnlocksNothing, and with no previous pass the last 24
// hours count: a failure 2 h old starts one unlock, one 30 h old none.
func TestPLCStartWithNoFailedDownloadUnlocksNothing(t *testing.T) {
	t.Run("no rows", func(t *testing.T) {
		e := newTenv(t, []fakeRule{{Cmd: "unlock"}}, nil)
		plantSchedulerPass(t, e, time.Hour)
		startupUnlock(t, e)
		if n := unlockCalls(t, e); n != 0 {
			t.Fatalf("%d unlock calls", n)
		}
	})
	t.Run("no previous pass, recent failure", func(t *testing.T) {
		e := newTenv(t, []fakeRule{{Cmd: "unlock"}}, nil)
		e.st.Write(e.ctx, func(tx *store.Tx) error { _, err := tx.Exec(`DELETE FROM job_state`); return err })
		plantDownloadRow(t, e, "01JPLCROW00000000000000004", e.esc, "unavailable", 2*time.Hour)
		startupUnlock(t, e)
		if n := unlockCalls(t, e); n != 1 {
			t.Fatalf("%d unlock calls, want 1", n)
		}
	})
	t.Run("no previous pass, old failure", func(t *testing.T) {
		e := newTenv(t, []fakeRule{{Cmd: "unlock"}}, nil)
		e.st.Write(e.ctx, func(tx *store.Tx) error { _, err := tx.Exec(`DELETE FROM job_state`); return err })
		plantDownloadRow(t, e, "01JPLCROW00000000000000005", e.esc, "unavailable", 30*time.Hour)
		startupUnlock(t, e)
		if n := unlockCalls(t, e); n != 0 {
			t.Fatalf("%d unlock calls", n)
		}
	})
}

// TestPLCStartUnlockSkipsDrillAndIsBounded: a drill copy runs no unlock; the device list is
// capped at interruptedDumpDevices.
func TestPLCStartUnlockSkipsDrillAndIsBounded(t *testing.T) {
	t.Run("drill", func(t *testing.T) {
		e := newTenv(t, []fakeRule{{Cmd: "unlock"}}, nil)
		plantSchedulerPass(t, e, time.Hour)
		plantDownloadRow(t, e, "01JPLCROW00000000000000006", e.esc, "unavailable", time.Minute)
		e.w.enterDrill()
		old := interruptedDumpDelay
		interruptedDumpDelay = 0
		defer func() { interruptedDumpDelay = old }()
		e.w.unlockInterruptedDumps(e.ctx)
		drainWithin(t, e, 10*time.Second)
		if n := unlockCalls(t, e); n != 0 {
			t.Fatalf("%d unlock calls in a drill", n)
		}
	})
	t.Run("cap", func(t *testing.T) {
		e := newTenv(t, nil, nil)
		l, err := e.st.ListDevices(e.ctx, store.ScopeAll(), store.ListDevicesOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for i, d := range l.Items {
			plantDownloadRow(t, e, fmt.Sprintf("01JPLCCAP%017d", i), d.ID, "unavailable", time.Minute)
		}
		ids, err := e.w.interruptedDumps(e.ctx, e.clk.Now().Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		want := len(l.Items)
		if want > interruptedDumpDevices {
			want = interruptedDumpDevices
		}
		if len(ids) != want {
			t.Fatalf("%d devices listed, want %d (of %d with a failed download)", len(ids), want, len(l.Items))
		}
	})
}
