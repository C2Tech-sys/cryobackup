package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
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

// PL-F: agent clean-ups from the PL-B and PL-C reviews.

const plfRunID = "01JB0000000000000000000PF1"

// plfKV reads one journal key of a stopped agent's state directory.
func plfKV(t *testing.T, dir, key string) string {
	t.Helper()
	jr, err := journal.Open(context.Background(), journal.Options{Path: config.Layout{Root: dir}.JournalFile()})
	if err != nil {
		t.Fatal(err)
	}
	defer jr.Close()
	v, _, err := jr.KVGet(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// ---- item 1: the heartbeat's progress survives side runs ---------------------

// A backup is running when the start-up unlock, and separately the snapshot
// upload, run and finish on the same supervisor: the heartbeat still carries
// the backup's progress.
func TestHeartbeatProgressSurvivesUnlockAndSnapshotUpload(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "hang_graceful")
	o := fakeOptions(t, dir)
	o.Logger = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	o.cancelGrace = 3 * time.Second
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	cmd, err := restic.Backup(restic.BackupOptions{Host: testDeviceID, Roots: []string{`C:\fixture\tree`}})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := a.baseSpec(cmd)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	a.mu.Lock()
	a.running = &activeRun{id: plfRunID, kind: restic.KindBackup}
	a.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.runRestic(ctx, plfRunID, spec)
	}()
	progress := func() *api.Progress { return a.buildHeartbeat(context.Background()).Progress }
	waitFor(t, "the backup's progress", 20*time.Second, func() bool { return progress() != nil })

	if r, err := a.runStartUnlock(context.Background(), nil); err != nil || r.exit != 0 {
		t.Fatalf("unlock: %+v %v", r, err)
	}
	if p := progress(); p == nil || p.RunID != plfRunID || p.FilesDone != 1 {
		t.Errorf("after the unlock ended, heartbeat progress = %+v: the running backup is hidden", p)
	}
	a.uploadSnapshots(context.Background(), plfRunID, spec)
	if p := progress(); p == nil || p.RunID != plfRunID {
		t.Errorf("after the snapshot upload ended, heartbeat progress = %+v: the running backup is hidden", p)
	}
	cancel(supervisor.ErrServiceStop)
	<-done
}

// ---- item 2: endedByStop reads restic.Map's result only ----------------------

func TestEndedByStopUsesTheMappedResult(t *testing.T) {
	a := &Agent{}
	cases := []struct {
		name string
		res  supervisor.Result
		want bool
	}{
		{"exit 130 mapped interrupted", supervisor.Result{ExitCode: 130, Restic: restic.Map(restic.KindRestore, 130, restic.Evidence{})}, true},
		{"exit 130 mapped cancelled", supervisor.Result{ExitCode: 130, Restic: restic.Map(restic.KindRestore, 130, restic.Evidence{Cancel: restic.CancelAgent})}, true},
		// The mapped result decides, not the number: an interrupted run whose
		// exit is not 130, and a 130 the map did not read as a stop.
		{"non-130 exit mapped interrupted", supervisor.Result{ExitCode: 1, Restic: restic.Result{Outcome: restic.OutcomeInterrupted}}, true},
		{"130 mapped as a failure", supervisor.Result{ExitCode: 130, Restic: restic.Result{Outcome: restic.OutcomeFailed, ErrorClass: restic.ClassMemory}}, false},
		{"exit 1 network, agent running", supervisor.Result{ExitCode: 1, Restic: restic.Map(restic.KindRestore, 1, restic.Evidence{Stderr: restic.ClassNetwork})}, false},
	}
	for _, c := range cases {
		if got := a.endedByStop(c.res); got != c.want {
			t.Errorf("%s: endedByStop = %v, want %v", c.name, got, c.want)
		}
	}
	a.stopping = true
	if !a.endedByStop(supervisor.Result{ExitCode: 1, Restic: restic.Map(restic.KindRestore, 1, restic.Evidence{Stderr: restic.ClassNetwork})}) {
		t.Error("a non-zero exit while the agent is stopping is a stop")
	}
}

// ---- item 3: the unlock success line claims only what restic said ------------

func TestUnlockRemovedReadsResticsReport(t *testing.T) {
	for in, want := range map[string]int{
		"successfully removed 2 locks\n":   2,
		"successfully removed 1 locks\r\n": 1,
		"":                                 -1,
		"some other line\n":                -1,
	} {
		if got := unlockRemoved([]byte(in)); got != want {
			t.Errorf("unlockRemoved(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestStartUnlockSuccessIsWordedFromResticsReport(t *testing.T) {
	for _, tc := range []struct {
		removed  string
		wantMsg  string
		wantAttr string
	}{
		{"2", "restic unlock at start removed stale repository locks", "removed=2"},
		{"", "restic unlock at start ran and succeeded", ""},
	} {
		t.Run("removed="+tc.removed, func(t *testing.T) {
			fc := newFakeConsole(t)
			dir := enroll(t, fc)
			fakerestic.Use(t, "backup_ok")
			if tc.removed != "" {
				t.Setenv(fakerestic.UnlockRemoved, tc.removed)
			}
			cap := &plbCapture{}
			o := fakeOptions(t, dir)
			o.Logger = slog.New(cap)
			plbSeed(t, dir, map[string]restic.Kind{plbBackupID: restic.KindBackup}, nil)
			run := start(t, o)
			find := func() string {
				cap.mu.Lock()
				defer cap.mu.Unlock()
				for i, m := range cap.msgs {
					if strings.HasPrefix(m, "restic unlock at start") && !strings.Contains(m, "stopped") {
						return cap.text[i]
					}
				}
				return ""
			}
			waitFor(t, "the unlock line", 30*time.Second, func() bool { return find() != "" })
			run.stop()
			line := find()
			if !strings.HasPrefix(line, tc.wantMsg+" ") {
				t.Errorf("unlock line = %q, want message %q", line, tc.wantMsg)
			}
			if tc.wantAttr != "" && !strings.Contains(line, tc.wantAttr) {
				t.Errorf("unlock line = %q, want %s", line, tc.wantAttr)
			}
			if tc.wantAttr == "" && strings.Contains(line, "removed=") {
				t.Errorf("unlock line = %q claims a removal restic did not report", line)
			}
		})
	}
	for _, m := range []string{
		"restic unlock at start removed stale repository locks", "restic unlock at start ran and succeeded",
		"restic unlock after the stopped restore removed stale repository locks", "restic unlock after the stopped restore ran and succeeded",
		"restic was ended by force and may have left its repository lock; the next agent start runs restic unlock",
		"the unlock intent could not be saved in the journal; a stale lock may remain until restic treats it as stale",
		"the unlock intent could not be cleared in the journal; the next start unlocks again",
		"the unlock intent could not be read from the journal; no restic unlock at this start",
		"the record of restore events already written could not be read; writing the event",
		"the journal cannot record the Event Log entry of the restore either; the next agent start writes it",
		"restic unlock after the stopped restore ran but a lock of a stopped run remains; the next agent start tries again",
		"restic unlock at start ran but a lock of a stopped run remains; will try again",
	} {
		if !logx.FreeTextKept(m) {
			t.Errorf("log message %q would be redacted by logx", m)
		}
	}
}

// ---- item 4: the unlock intent is persisted -----------------------------------

// The start closes an open backup run and then the process ends before Run
// (a service stop, or New failing after the close): the next start still runs
// the unlock, and a success clears the intent.
func TestUnlockIntentSurvivesARestart(t *testing.T) {
	var calls atomic.Int32
	o, _ := plbOptions(t, &calls, 0)
	plbSeed(t, o.StateDir, map[string]restic.Kind{plbBackupID: restic.KindBackup}, nil)

	a, err := New(context.Background(), o) // closes the run; Run never happens
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	if v := plfKV(t, o.StateDir, journal.KVUnlockIntent); v != plbBackupID {
		t.Fatalf("unlock intent after the closing start = %q, want %q", v, plbBackupID)
	}

	run := start(t, o) // nothing is open any more
	waitFor(t, "the unlock on the next start", 20*time.Second, func() bool { return calls.Load() >= 1 })
	time.Sleep(300 * time.Millisecond)
	run.stop()
	if got := calls.Load(); got != 1 {
		t.Errorf("unlock attempts = %d, want 1", got)
	}
	if v := plfKV(t, o.StateDir, journal.KVUnlockIntent); v != "" {
		t.Errorf("unlock intent after a successful unlock = %q, want none", v)
	}
}

// Every attempt fails: the intent stays, and the next start tries again.
func TestFailedUnlockKeepsTheIntent(t *testing.T) {
	var calls atomic.Int32
	o, _ := plbOptions(t, &calls, 1000)
	plbSeed(t, o.StateDir, map[string]restic.Kind{plbRestoreID: restic.KindRestore}, nil)
	run := start(t, o)
	waitFor(t, "every attempt", 20*time.Second, func() bool { return calls.Load() >= 5 })
	time.Sleep(200 * time.Millisecond)
	run.stop()
	// The agent also ran its scheduled backup; on a loaded PC the stop may have to kill that
	// restic, which rightly adds an entry of its own. This test is about the restore's.
	has := func(v string) bool { return slices.Contains(strings.Split(v, ","), plbRestoreID) }
	if v := plfKV(t, o.StateDir, journal.KVUnlockIntent); !has(v) {
		t.Fatalf("unlock intent after a failed unlock = %q, want %q in it", v, plbRestoreID)
	}
	calls.Store(0)
	o.startUnlockRun = func(context.Context, []string) (unlockResult, error) {
		calls.Add(1)
		return unlockResult{removed: 1}, nil
	}
	run = start(t, o)
	waitFor(t, "the retry on the next start", 20*time.Second, func() bool { return calls.Load() >= 1 })
	time.Sleep(200 * time.Millisecond)
	run.stop()
	if v := plfKV(t, o.StateDir, journal.KVUnlockIntent); has(v) {
		t.Errorf("unlock intent after the next start's success = %q, want %q gone", v, plbRestoreID)
	}
}

// ---- item 5: exactly one Event Log 1021 when the graceful close fails ---------

// A restore fails and its run cannot be closed in the journal: the graceful
// path writes the 1021, the run stays open, the next start closes it and writes
// no second 1021.
func TestRestoreEventOnceWhenTheCloseFails(t *testing.T) {
	var calls atomic.Int32
	o, sink := plbOptions(t, &calls, 0)
	o.restoreFinishRun = func(context.Context, api.RunRecord) error { return errors.New("journal: disk I/O error") }
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	rec := api.RunRecord{ID: plbRestoreID, Kind: restic.KindRestore, Trigger: api.TriggerManual,
		StartedAt: time.Now().UTC().Add(-time.Minute), Attempt: 1, AgentVersion: "0.4.0"}
	if err := a.jr.StartRun(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	a.runRestore(context.Background(), rec) // the fake console does not know the restore: it fails
	a.Close()
	if n := len(sink.with(1021)); n != 1 {
		t.Fatalf("graceful path wrote %d Event Log 1021 lines, want 1: %q", n, sink.with(1021))
	}

	o.restoreFinishRun = nil
	run := start(t, o) // closes the still-open run
	waitFor(t, "the start's unlock", 20*time.Second, func() bool { return calls.Load() >= 1 })
	run.stop()
	if ev := sink.with(1021); len(ev) != 1 {
		t.Errorf("Event Log 1021 lines for one restore = %d, want exactly 1: %q", len(ev), ev)
	}
	if v := plfKV(t, o.StateDir, journal.KVRestoreEventSent); v != "" {
		t.Errorf("restore event record after the start = %q, want none", v)
	}
}

// When the journal cannot record that the 1021 was written, the graceful path
// leaves it to the start, which writes it: still exactly one.
func TestRestoreEventLeftToTheStartWhenTheJournalCannotRecordIt(t *testing.T) {
	var calls atomic.Int32
	o, sink := plbOptions(t, &calls, 0)
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	rec := api.RunRecord{ID: plbRestoreID, Kind: restic.KindRestore, Trigger: api.TriggerManual,
		StartedAt: time.Now().UTC().Add(-time.Minute), Attempt: 1, AgentVersion: "0.4.0"}
	if err := a.jr.StartRun(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	// The close fails and, by the time the event is due, the journal refuses
	// every write: KVSet fails too.
	a.o.restoreFinishRun = func(ctx context.Context, _ api.RunRecord) error {
		if _, _, err := a.jr.KVGet(ctx, "x"); err != nil {
			return err
		}
		_ = a.jr.Close()
		return errors.New("journal: disk I/O error")
	}
	a.runRestore(context.Background(), rec)
	a.Close()
	if n := len(sink.with(1021)); n != 0 {
		t.Fatalf("graceful path wrote %d Event Log 1021 lines although the journal could not record it: %q", n, sink.with(1021))
	}
	run := start(t, o)
	waitFor(t, "the start's unlock", 20*time.Second, func() bool { return calls.Load() >= 1 })
	run.stop()
	if ev := sink.with(1021); len(ev) != 1 || ev[0] != "error 1021 restore interrupted: interrupted" {
		t.Errorf("Event Log 1021 lines = %q, want exactly the start's one", ev)
	}
}

// ---- item 6: a killed restic lands in the unlock intent -----------------------

func plfRunKilled(t *testing.T, scenario string) (dir string, res supervisor.Result) {
	t.Helper()
	fc := newFakeConsole(t)
	dir = enroll(t, fc)
	fakerestic.Use(t, scenario)
	o := fakeOptions(t, dir)
	o.Logger = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	o.ServiceMode = false
	o.cancelGrace = 400 * time.Millisecond
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	cmd, err := restic.Backup(restic.BackupOptions{Host: testDeviceID, Roots: []string{`C:\fixture\tree`}})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := a.baseSpec(cmd)
	if err != nil {
		t.Fatal(err)
	}
	spec.NoWindow = true // service mode's stop path
	spec.ProgressInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	var once atomic.Bool
	spec.OnProgress = func(supervisor.Progress) {
		if once.CompareAndSwap(false, true) {
			cancel(supervisor.ErrServiceStop)
		}
	}
	res, err = a.runRestic(ctx, plfRunID, spec)
	if err != nil {
		t.Fatal(err)
	}
	return dir, res
}

// restic ignores CTRL_BREAK: it is killed after the grace and its run joins
// the persisted unlock intent.
func TestKilledResticJoinsTheUnlockIntent(t *testing.T) {
	dir, res := plfRunKilled(t, "hang_ignore")
	if !res.Killed {
		t.Fatalf("result %+v: the fake ignored the interrupt and must have been killed", res.CancelMode)
	}
	want := plfRunID + ":" + strconv.Itoa(res.PID) // the pid restic wrote into its lock
	if v := plfKV(t, dir, journal.KVUnlockIntent); res.PID == 0 || v != want {
		t.Errorf("unlock intent = %q, want %q", v, want)
	}
}

// restic honours CTRL_BREAK: it exits by itself, nothing is killed and the
// intent stays empty.
func TestGracefulStopLeavesNoUnlockIntent(t *testing.T) {
	dir, res := plfRunKilled(t, "hang_graceful")
	if res.Killed || res.CancelMode != supervisor.CancelGraceful {
		t.Fatalf("killed %v mode %q: a fake that honours CTRL_BREAK must exit gracefully", res.Killed, res.CancelMode)
	}
	if v := plfKV(t, dir, journal.KVUnlockIntent); v != "" {
		t.Errorf("unlock intent = %q after a graceful stop, want none", v)
	}
}

// ---- fix round 1, F2: an unlock that succeeds but leaves a run's lock ----------

const plfLockID = "3ef74e74c7f82a0dac74ef86cb30c6bf1a15422c62628d8062d8711b12beef2e"

func plfSetKV(t *testing.T, dir, key, value string) {
	t.Helper()
	jr, err := journal.Open(context.Background(), journal.Options{Path: config.Layout{Root: dir}.JournalFile()})
	if err != nil {
		t.Fatal(err)
	}
	defer jr.Close()
	if err := jr.KVSet(context.Background(), key, value); err != nil {
		t.Fatal(err)
	}
}

func plfHost(t *testing.T) string {
	t.Helper()
	h, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// verifyUnlock attributes the locks left after an unlock to intent entries.
func TestVerifyUnlockAttributesLeftLocks(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "backup_ok")
	o := fakeOptions(t, dir)
	o.Logger = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	host := plfHost(t)
	killed, closed := plfRunID+":4242", plbBackupID
	for _, c := range []struct {
		name  string
		locks string
		want  []string
	}{
		{"no lock left", "", nil},
		{"this host, the killed run's pid", plfLockID + "=" + host + "=4242", []string{killed, closed}},
		{"this host, another pid", plfLockID + "=" + host + "=777", []string{closed}},
		{"another host, same pid", plfLockID + "=other-host=4242", nil},
		{"locks that cannot be read", "not-a-lock-id=" + host + "=4242", []string{killed, closed}},
	} {
		t.Setenv(fakerestic.Locks, c.locks)
		got := a.verifyUnlock(context.Background(), []string{killed, closed})
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: kept = %v, want %v", c.name, got, c.want)
		}
	}
}

// restic unlock exits 0 but the killed run's lock is still in the repository
// (restic did not see it as stale): the intent is kept, every attempt is
// made, and the next start tries again.
func TestUnlockSucceededButLockRemainsKeepsTheIntent(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "backup_ok")
	t.Setenv(fakerestic.Locks, plfLockID+"="+plfHost(t)+"=4242")
	cap := &plbCapture{}
	o := fakeOptions(t, dir)
	o.Logger = slog.New(cap)
	o.startUnlockDelays = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	entry := plfRunID + ":4242"
	plfSetKV(t, dir, journal.KVUnlockIntent, entry)

	run := start(t, o)
	gaveUp := func() bool {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		for _, m := range cap.msgs {
			if strings.HasPrefix(m, "restic unlock at start gave up") {
				return true
			}
		}
		return false
	}
	waitFor(t, "the unlock to give up", 30*time.Second, gaveUp)
	run.stop()
	if v := plfKV(t, dir, journal.KVUnlockIntent); v != entry {
		t.Fatalf("unlock intent = %q after an unlock that left the run's lock, want %q kept", v, entry)
	}
	cap.mu.Lock()
	for _, m := range cap.msgs {
		if strings.HasPrefix(m, "restic unlock at start removed") || strings.HasPrefix(m, "restic unlock at start ran and succeeded") {
			t.Errorf("success logged although the lock remains: %q", m)
		}
	}
	cap.mu.Unlock()

	// The lock is gone by the next start: the intent clears.
	t.Setenv(fakerestic.Locks, "")
	run = start(t, o)
	waitFor(t, "the intent to clear", 30*time.Second, func() bool {
		v, _, _ := run.a.jr.KVGet(context.Background(), journal.KVUnlockIntent)
		return v == ""
	})
	run.stop()
}
