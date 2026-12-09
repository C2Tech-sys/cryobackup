package maintain

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-I item 1 (lab step 12, finding medium): a download cut by `systemctl stop cryo-maintain` was
// recorded with class network and the log said the storage was unreachable. systemd signals every
// process of the unit at once, so restic exits 130 on its own, usually before the worker's own
// context is cancelled; readError then fell through to restic's stderr class, and a dying restic
// leaves "connection reset" or "context canceled" there. The console records adminpath.Error.Class
// when there is one and the Code otherwise (restores.classify), and renders code "unavailable"
// ("the storage or the maintenance worker could not be reached"): a worker that is stopping is
// unavailable, whatever restic's stderr says.

// stoppedDumpRules is a download whose restic writes part of a tar, then exits with exit and
// stderr (a dying restic's last words).
func stoppedDumpRules(t *testing.T, exit int, stderr string) []fakeRule {
	t.Helper()
	p := strings.TrimPrefix(multiTree, "/") + "/docs/"
	part := fakeTar(t, []tarEntry{{name: p + "big.bin", typ: tar.TypeReg, body: strings.Repeat("s", 50000)}}, 20000)
	return []fakeRule{
		{Cmd: "ls", Stdout: "inline:" + lsTreeJSON(lsNode("docs", "dir"))},
		{Cmd: "dump", StdoutFile: part, Stderr: "inline:" + stderr, Exit: exit},
		{Cmd: "unlock"},
	}
}

// wantUnavailable requires an *adminpath.Error with code unavailable and no class: not a bare
// context error, which only the server's translate would turn into one.
func wantUnavailable(t *testing.T, err error) {
	t.Helper()
	var ae *adminpath.Error
	if !errors.As(err, &ae) {
		t.Fatalf("error = %v, want *adminpath.Error with code unavailable", err)
	}
	if ae.Code != adminpath.CodeUnavailable || ae.Class != "" {
		t.Fatalf("error = code %q class %q, want code unavailable with no class", ae.Code, ae.Class)
	}
}

// TestPLIDumpKilledWithTheUnitIsUnavailableNotNetwork: restic exits 130 by itself (systemd signalled
// the whole unit) with a network-looking stderr, before the worker was told to stop. The download
// fails as unavailable, never as storage_unreachable/network. Without the change: network.
func TestPLIDumpKilledWithTheUnitIsUnavailableNotNetwork(t *testing.T) {
	e := newTenv(t, stoppedDumpRules(t, 130, "unable to read: read tcp 10.0.0.1:1->10.0.0.2:443: connection reset by peer\n"), nil)
	_, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
	if err == nil {
		t.Fatal("the dump of a killed restic returned no error")
	}
	wantUnavailable(t, err)
}

// TestPLIDumpFailingWhileTheWorkerStopsIsUnavailable: restic exits 1 (not 130) with a network-looking
// stderr after Loop's context is done. It was ended by the shutdown, not by the storage.
// Without the change: network.
func TestPLIDumpFailingWhileTheWorkerStopsIsUnavailable(t *testing.T) {
	e := newTenv(t, stoppedDumpRules(t, 1, "Fatal: connection reset by peer\n"), nil)
	e.w.stopping.Store(true)
	_, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
	if err == nil {
		t.Fatal("the dump returned no error")
	}
	wantUnavailable(t, err)
}

// TestPLIRealNetworkFailureOfADumpStaysNetwork: the same restic exit 1 and stderr with the worker
// running is the storage's fault, and stays storage_unreachable with class network.
func TestPLIRealNetworkFailureOfADumpStaysNetwork(t *testing.T) {
	e := newTenv(t, stoppedDumpRules(t, 1, "Fatal: connection reset by peer\n"), nil)
	_, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
	wantCode(t, err, adminpath.CodeStorageUnreachable, restic.ClassNetwork)
}

// TestPLIDrainCutDumpIsUnavailable: Drain cancels a download in flight (the other half of the stop);
// the download ends as unavailable.
func TestPLIDrainCutDumpIsUnavailable(t *testing.T) {
	e := newTenv(t, stalledDumpRules(t, 0), nil)
	errc := startStalledDump(t, e, e.ctx)
	drainWithin(t, e, 30*time.Second)
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("the download finished without error after Drain stopped it")
		}
		wantUnavailable(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("the download is still running after Drain returned")
	}
}

// TestPLIInterruptedRunSaysNothingAboutTheStorage: an exit 130 with a network-looking stderr is a
// stop, not a verdict on the storage: no "could not reach the storage" line, and the last storage
// result Ping reports is left as it was. Without the change both said the storage was unreachable.
func TestPLIInterruptedRunSaysNothingAboutTheStorage(t *testing.T) {
	e := newTenv(t, stoppedDumpRules(t, 130, "Fatal: connection reset by peer\n"), nil)
	ok := true
	e.w.storageOK.Store(&ok) // an earlier call reached the repository
	_, _ = e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
	if strings.Contains(e.logs.String(), "could not reach the storage") {
		t.Fatalf("an interrupted run was logged as the storage being unreachable:\n%s", e.logs.String())
	}
	if p := e.w.storageOK.Load(); p == nil || !*p {
		t.Fatal("an interrupted run turned the last storage result to unreachable")
	}
}

// TestPLIFailedRunStillMarksTheStorageUnreachable: the same stderr with exit 1 is the storage's fault
// and is still logged and noted.
func TestPLIFailedRunStillMarksTheStorageUnreachable(t *testing.T) {
	e := newTenv(t, stoppedDumpRules(t, 1, "Fatal: connection reset by peer\n"), nil)
	ok := true
	e.w.storageOK.Store(&ok)
	_, _ = e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
	if !strings.Contains(e.logs.String(), "could not reach the storage") {
		t.Fatalf("a failed run was not logged as the storage being unreachable:\n%s", e.logs.String())
	}
	if p := e.w.storageOK.Load(); p == nil || *p {
		t.Fatal("a network failure did not mark the storage unreachable")
	}
}

// TestPLIDumpFailingWhileTheWorkerStopsSaysNothingAboutTheStorage: exit 1 with a network-looking stderr
// while the worker is stopping is unavailable (above) and also no verdict on the storage: no "could not
// reach the storage" line, and the last storage result stays as it was. doc.go promises the log says
// nothing about the storage for it. Without the change the line was logged and storageOK turned false.
func TestPLIDumpFailingWhileTheWorkerStopsSaysNothingAboutTheStorage(t *testing.T) {
	e := newTenv(t, stoppedDumpRules(t, 1, "Fatal: connection reset by peer\n"), nil)
	ok := true
	e.w.storageOK.Store(&ok)
	e.w.stopping.Store(true)
	_, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
	wantUnavailable(t, err)
	if strings.Contains(e.logs.String(), "could not reach the storage") {
		t.Fatalf("a dump ended by the shutdown was logged as the storage being unreachable:\n%s", e.logs.String())
	}
	if p := e.w.storageOK.Load(); p == nil || !*p {
		t.Fatal("a dump ended by the shutdown turned the last storage result to unreachable")
	}
}

// TestPLIShutdownDoesNotMaskFactsOfTheirOwn: while the worker is stopping, a missing repository, a
// wrong password, a lock and a timeout keep their own codes; only the codes whose class came from
// restic's stderr (storage_unreachable, restic_failed) are explained away by the stop.
func TestPLIShutdownDoesNotMaskFactsOfTheirOwn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		exit   int
		sleep  int
		code   string
		class  restic.ErrorClass
		tmo    time.Duration
		stderr string
	}{
		{name: "repo_missing", exit: 10, code: adminpath.CodeRepoMissing, class: restic.ClassRepoMissing, stderr: "Fatal: connection reset by peer\n"},
		{name: "wrong_password", exit: 12, code: adminpath.CodeWrongPassword, class: restic.ClassWrongPassword, stderr: "Fatal: connection reset by peer\n"},
		{name: "locked", exit: 11, code: adminpath.CodeLocked, class: restic.ClassLock, stderr: "Fatal: connection reset by peer\n"},
		{name: "timeout", exit: 1, sleep: 20000, code: adminpath.CodeTimeout, tmo: time.Second, stderr: "Fatal: connection reset by peer\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := stoppedDumpRules(t, tc.exit, tc.stderr)
			if tc.sleep > 0 {
				rules[1].SleepAfterMS = tc.sleep
			}
			e := newTenv(t, rules, func(c *Config) {
				if tc.tmo > 0 {
					c.Timeouts.Dump = tc.tmo
				}
			})
			e.w.stopping.Store(true)
			_, err := e.w.Dump(e.ctx, multiReq(e, "latest", multiTree+"/docs"), io.Discard)
			if tc.code == adminpath.CodeTimeout && errors.Is(err, context.DeadlineExceeded) {
				return // the download's own deadline: the server turns it into code timeout
			}
			wantCode(t, err, tc.code, tc.class)
		})
	}
}
