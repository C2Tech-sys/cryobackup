package maintain

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-L item 4 (PL-I verifier LOW-2): an ls and the idle watchdog's unlock that fail while the worker
// is stopping say nothing about the storage, like a dump (PL-I); the same failures while the worker
// runs are still logged and noted. Item 5 (PL-I verifier LOW-1): a timeout keeps its code while the
// worker stops, tested where the timeout can really reach the shutdown mask.

const plReset = "Fatal: connection reset by peer\n"

func plSaidStorage(e *tenv) bool {
	return strings.Contains(e.logs.String(), "could not reach the storage")
}

func plStorageOK(e *tenv) bool {
	p := e.w.storageOK.Load()
	return p != nil && *p
}

func plMarkStorageOK(e *tenv) {
	ok := true
	e.w.storageOK.Store(&ok)
}

// TestPLLBrowseLsEndedByTheStopSaysNothingAboutTheStorage: the browse ls exits 1 with a dying
// restic's stderr while the worker is stopping: code unavailable, no "could not reach the storage"
// line, the last storage result unchanged, nothing cached. Without the change: storage_unreachable,
// the line, and the storage marked down.
func TestPLLBrowseLsEndedByTheStopSaysNothingAboutTheStorage(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Exit: 1, Stderr: "inline:" + plReset}}, nil)
	plMarkStorageOK(e)
	e.w.stopping.Store(true)
	_, err := e.w.Ls(e.ctx, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	wantUnavailable(t, err)
	if plSaidStorage(e) {
		t.Fatalf("an ls ended by the stop was logged as the storage being unreachable:\n%s", e.logs.String())
	}
	if !plStorageOK(e) {
		t.Fatal("an ls ended by the stop turned the last storage result to unreachable")
	}
	if n := e.w.lsCache.len(); n != 0 {
		t.Fatalf("%d listings stored", n)
	}
}

// TestPLLBrowseLsNetworkFailureStillMarksTheStorage: the same failure while the worker runs is the
// storage's: storage_unreachable/network, logged, the storage marked down.
func TestPLLBrowseLsNetworkFailureStillMarksTheStorage(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Exit: 1, Stderr: "inline:" + plReset}}, nil)
	plMarkStorageOK(e)
	_, err := e.w.Ls(e.ctx, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	wantCode(t, err, adminpath.CodeStorageUnreachable, restic.ClassNetwork)
	if !plSaidStorage(e) || plStorageOK(e) {
		t.Fatalf("a network failure of an ls was not logged and noted:\n%s", e.logs.String())
	}
}

// TestPLLDownloadLookupEndedByTheStopSaysNothingAboutTheStorage: the download's ls of its selection
// fails while the worker is stopping: the download is unavailable and nothing is said about the
// storage. Without the change: storage_unreachable/network, the line, the storage marked down.
func TestPLLDownloadLookupEndedByTheStopSaysNothingAboutTheStorage(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Exit: 1, Stderr: "inline:" + plReset}, {Cmd: "dump"}}, nil)
	plMarkStorageOK(e)
	e.w.stopping.Store(true)
	_, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
	wantUnavailable(t, err)
	if plSaidStorage(e) || !plStorageOK(e) {
		t.Fatalf("a lookup ended by the stop said the storage was unreachable:\n%s", e.logs.String())
	}
}

// TestPLLDownloadLookupNetworkFailureStillMarksTheStorage: the same lookup failure while the worker
// runs stays storage_unreachable/network and is logged and noted.
func TestPLLDownloadLookupNetworkFailureStillMarksTheStorage(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Exit: 1, Stderr: "inline:" + plReset}, {Cmd: "dump"}}, nil)
	plMarkStorageOK(e)
	_, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
	wantCode(t, err, adminpath.CodeStorageUnreachable, restic.ClassNetwork)
	if !plSaidStorage(e) || plStorageOK(e) {
		t.Fatalf("a network failure of the lookup was not logged and noted:\n%s", e.logs.String())
	}
}

// plWaitBackground waits for the worker's background work (the watchdog unlock and the log line
// it writes after closing its run) without Drain, which would also unlock the cut download.
func plWaitBackground(e *tenv) {
	backgroundMu.Lock()
	b := e.w.background()
	backgroundMu.Unlock()
	b.wg.Wait()
}

// plWatchdogUnlockFails is a stalled download whose watchdog unlock exits 1 with a dying restic's
// stderr.
func plWatchdogUnlockFails(t *testing.T) []fakeRule {
	rules := stalledDumpRules(t, 0)
	rules[2] = fakeRule{Cmd: "unlock", Exit: 1, Stderr: "inline:" + plReset}
	return rules
}

// TestPLLWatchdogUnlockEndedByTheStopSaysNothingAboutTheStorage: the idle watchdog's background
// unlock fails while the worker is stopping (Drain cancels it when its wait runs out): no line, the
// storage result unchanged. Without the change: the line, and the storage marked down.
func TestPLLWatchdogUnlockEndedByTheStopSaysNothingAboutTheStorage(t *testing.T) {
	shortIdle(t, 2*time.Second)
	e := newTenv(t, plWatchdogUnlockFails(t), nil)
	plMarkStorageOK(e)
	e.w.stopping.Store(true)
	if _, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard); err == nil {
		t.Fatal("the stalled download returned no error")
	}
	waitUnlockRun(t, e)
	plWaitBackground(e) // the goroutine logs after it closes the run row
	if plSaidStorage(e) || !plStorageOK(e) {
		t.Fatalf("the watchdog unlock ended by the stop said the storage was unreachable:\n%s", e.logs.String())
	}
}

// TestPLLWatchdogUnlockNetworkFailureStillMarksTheStorage: the same unlock failure while the worker
// runs is logged and noted.
func TestPLLWatchdogUnlockNetworkFailureStillMarksTheStorage(t *testing.T) {
	shortIdle(t, 2*time.Second)
	e := newTenv(t, plWatchdogUnlockFails(t), nil)
	plMarkStorageOK(e)
	if _, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard); err == nil {
		t.Fatal("the stalled download returned no error")
	}
	waitUnlockRun(t, e)
	plWaitBackground(e) // the goroutine logs after it closes the run row
	if !plSaidStorage(e) || plStorageOK(e) {
		t.Fatalf("a network failure of the watchdog unlock was not logged and noted:\n%s", e.logs.String())
	}
}

// TestPLLShutdownKeepsTheTimeoutCode (PL-L item 5, PL-I verifier LOW-1). PL-I's timeout row went
// through Dump, whose own deadline (Timeouts.Dump) always ends the run before the runner's timeout:
// the download returned the bare context error before the shutdown mask, so the row passed whatever
// the mask did. Here the runner's timeout fires (the run's context has no deadline), readError says
// timeout, and the mask must leave it: a mask that turned every failure while stopping into
// unavailable fails this test (and passed PL-I's row).
func TestPLLShutdownKeepsTheTimeoutCode(t *testing.T) {
	rules := stoppedDumpRules(t, 1, plReset)
	rules[1].SleepAfterMS = 20000
	e := newTenv(t, rules, func(c *Config) { c.Timeouts.Dump = time.Second })
	e.w.stopping.Store(true)
	tg, err := e.w.prepare(e.ctx, e.esc)
	if err != nil {
		t.Fatal(err)
	}
	defer tg.drop()
	cmd, err := restic.DumpFileStdout(dumpSnapID, multiTree+"/docs/big.bin", e.w.common())
	if err != nil {
		t.Fatal(err)
	}
	out := &cancelWriter{w: io.Discard, cancel: func() {}}
	_, err = e.w.dumpRun(e.ctx, tg, cmd, out, func(r io.Reader) error { _, cerr := io.Copy(io.Discard, r); return cerr })
	wantCode(t, err, adminpath.CodeTimeout, "")
}
