package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/api"
)

// The hand-off, exhaustively: every start phase x running version (from, to,
// other) x actor (agent, install task, guard) x injected fault, one step with
// the fault, then recovery without faults until nothing is left to do. The
// invariants:
//
//	I1 no two actors transition the same record at once: with the lock held
//	   by someone else, a step changes nothing;
//	I2 while the running version is the record's unconfirmed target, the
//	   record is kept, and in installing, installed, install_failed or
//	   rolling_back the guard task exists;
//	I3 every outcome is reported (the persisted status says it), the record
//	   is cleared only after that, and reporting again changes nothing;
//	I4 afterwards the agent is updatable: no record, the lock free, no hold,
//	   nothing in flight, a new hand-off starts (except a rolled-back version,
//	   which is not retried: the no-retry rule);
//	I5 after a confirmation update\current holds the running version's MSI
//	   (one file, its SHA-256 the release's), and at every step:
//	   update\current is never empty, and a confirmed hand-off's record is
//	   not cleared before update\current holds exactly that MSI (the staged
//	   MSI may be held open by Windows Installer, msi_held; a copy may fail,
//	   msi_locked; the staged MSI may be gone, staged_gone: then it is
//	   downloaded again);
//	I6 an unproven error (the lock busy, a read, parse or write failure)
//	   deletes nothing.

type startPhase struct {
	name  string
	setup func(f *fixture) // from installing, as the old agent left it
}

var invPhases = []startPhase{
	{"installing", func(f *fixture) {}},
	{"installed", func(f *fixture) { f.setPhase(PhaseInstalled, func(h *Handoff) { h.InstallExitCode = ptr(0) }) }},
	{"install_failed", func(f *fixture) { f.installFailed(1603) }},
	{"confirmed", func(f *fixture) { f.setPhase(PhaseConfirmed, nil) }},
	{"rolling_back", func(f *fixture) {
		f.setPhase(PhaseRollingBack, func(h *Handoff) { h.GuardAttempts, h.Reason = 1, api.UpdateReasonNotConfirmed })
	}},
	{"rolled_back", func(f *fixture) {
		f.setPhase(PhaseRolledBack, func(h *Handoff) {
			h.Reason, h.GuardAttempts, h.UninstallExitCode, h.ReinstallExitCode = api.UpdateReasonNotConfirmed, 1, ptr(0), ptr(0)
		})
		f.tasks.defs = nil // the guard deleted them
	}},
	{"rolled_back_reboot_pending", func(f *fixture) {
		f.setPhase(PhaseRolledBack, func(h *Handoff) {
			h.Reason, h.GuardAttempts, h.UninstallExitCode, h.ReinstallExitCode = api.UpdateReasonNotConfirmed, 1, ptr(0), ptr(3010)
		})
		f.tasks.defs = nil
	}},
	{"guard_failed", func(f *fixture) {
		f.setPhase(PhaseGuardFailed, func(h *Handoff) {
			h.Reason, h.GuardAttempts, h.GuardStep, h.GuardExitCode = api.UpdateReasonNotConfirmed, 3, "reinstall", 1603
		})
		f.tasks.defs = nil
	}},
}

var invRunning = []string{"from", "to", "other"}
var invActors = []string{"agent", "install", "guard"}
var invFaults = []string{"none", "lock_busy", "read_error", "parse_error", "write_error", "crash_after_write",
	"msi_0", "msi_3010", "msi_1641", "msi_1603", "msi_locked", "msi_held", "staged_gone"}

var errCrash = errors.New("injected crash")

// world is one case: the fixture, the version the agent runs as (the model
// of the device), and the hand-off id.
type world struct {
	t       *testing.T
	f       *fixture
	running string
	id      string
}

func (w *world) version() string {
	switch w.running {
	case "from":
		return testRunning
	case "to":
		return testTarget
	}
	return "0.3.0"
}

func (w *world) installOpts(code int) InstallOptions {
	r := &fakeRunner{answer: func(_ string, args []string) (int, error) {
		if args[0] == "/x" {
			return 0, nil
		}
		return code, nil
	}}
	return InstallOptions{Paths: w.f.paths, Runner: r, Tasks: w.f.tasks, Service: &fakeService{}, Clock: w.f.clock.Now,
		Sleep: sleepClock(w.f), LockWait: 100 * time.Millisecond, BusyWait: time.Millisecond}
}

// recordState is what a step may change.
type recordState struct {
	record  []byte
	tasks   []string
	staging []string
	current []string
}

func (w *world) snapshot() recordState {
	b, _ := os.ReadFile(w.f.paths.Handoff())
	return recordState{record: b, tasks: w.f.tasks.live(), staging: dirNames(w.t, w.f.paths.StagingDir()), current: dirNames(w.t, w.f.paths.CurrentDir())}
}

// currentIsTarget: update\current holds exactly one file, and it is the
// target release's MSI (content, not name).
func (w *world) currentIsTarget() bool {
	n := dirNames(w.t, w.f.paths.CurrentDir())
	if len(n) != 1 {
		return false
	}
	sum, _, err := fileSHA256(filepath.Join(w.f.paths.CurrentDir(), n[0]))
	return err == nil && sum == sha(w.f.msi)
}

// persisted is the status in state.json on disk.
func (w *world) persisted() State {
	var st State
	_, _ = readJSON(w.f.paths.State(), &st)
	return st
}

// agentStep is one go of the agent: a start, an accepted check-in, a poll.
func (w *world) agentStep(restart bool) {
	if restart {
		w.f.restart(w.version())
		w.f.u.Startup(context.Background())
	}
	w.f.u.CheckedIn(w.f.u.Status())
	w.f.u.PollInstall(context.Background())
	w.f.u.repairCopy(context.Background()) // Run's step for a missing rollback copy
}

// run calls fn and turns an injected crash into a return.
func run(fn func()) (crashed bool) {
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok && errors.Is(err, errCrash) {
				crashed = true
				return
			}
			panic(r)
		}
	}()
	fn()
	return false
}

// checkI2 is the guard-armed invariant, after every step, with I5's
// every-step part.
func (w *world) checkI2(when string) {
	w.t.Helper()
	cur := dirNames(w.t, w.f.paths.CurrentDir())
	if len(cur) == 0 {
		w.t.Fatalf("I5 %s: update\\current is empty", when)
	}
	if st := w.persisted(); st.Handoff == w.id+"/"+string(PhaseConfirmed) && st.Status != nil && st.Status.State == api.UpdateUpdated {
		if _, ok, err := w.f.paths.readHandoff(); err == nil && !ok && !w.currentIsTarget() {
			w.t.Fatalf("I5 %s: the confirmed record is gone with update\\current = %v", when, cur)
		}
	}
	if w.running != "to" {
		return
	}
	st := w.persisted()
	updated := st.Status != nil && st.Status.State == api.UpdateUpdated && st.Handoff == w.id+"/"+string(PhaseConfirmed)
	h, ok, err := w.f.paths.readHandoff()
	if err != nil {
		return // unreadable now (the fault): it is kept, that is all I2 asks
	}
	if !ok {
		if !updated {
			w.t.Fatalf("I2 %s: the record is gone while the target runs unconfirmed; status %+v", when, st.Status)
		}
		return
	}
	if h.ID == w.id && slices.Contains([]Phase{PhaseInstalling, PhaseInstalled, PhaseInstallFailed, PhaseRollingBack}, h.Phase) &&
		len(w.f.tasks.live()) != 2 {
		w.t.Fatalf("I2 %s: phase %s with the target running and the guard task %v", when, h.Phase, w.f.tasks.live())
	}
}

func TestHandoffInvariantsExhaustively(t *testing.T) {
	old := writeRetryDelay
	writeRetryDelay = time.Millisecond
	t.Cleanup(func() { writeRetryDelay = old; writeFile = config.WriteFileAtomic; readFile = os.ReadFile })
	var cases atomic.Int64
	for _, ph := range invPhases {
		for _, running := range invRunning {
			for _, actor := range invActors {
				for _, fault := range invFaults {
					name := fmt.Sprintf("%s/%s/%s/%s", ph.name, running, actor, fault)
					t.Run(name, func(t *testing.T) {
						cases.Add(1)
						invariantCase(t, ph, running, actor, fault)
					})
				}
			}
		}
	}
	t.Logf("%d cases run", cases.Load())
}

func invariantCase(t *testing.T, ph startPhase, running, actor, fault string) {
	t.Cleanup(func() { readFile, writeFile = os.ReadFile, config.WriteFileAtomic })
	f := newFixture(t)
	f.toInstalling()
	f.host.Release()
	ph.setup(f)
	rec := f.record()
	w := &world{t: t, f: f, running: running, id: rec.ID}
	// The machine started before the rollback asked for its restart.
	f.boot = t0.Add(-24 * time.Hour)
	if running != "from" {
		f.restart(w.version())
	}
	code := 0
	if n, ok := strings.CutPrefix(fault, "msi_"); ok {
		fmt.Sscan(n, &code)
	}

	// ---- the step, with its fault --------------------------------------
	before := w.snapshot()
	release := make(chan struct{})
	unhold := func() {}
	switch fault {
	case "lock_busy":
		held := make(chan struct{})
		go func() {
			_ = f.paths.withLock(context.Background(), func() error { close(held); <-release; return nil })
		}()
		<-held
	case "read_error":
		readFile = func(p string) ([]byte, error) {
			if filepath.Base(p) == fileHandoff {
				return nil, errors.New("injected read failure")
			}
			return os.ReadFile(p)
		}
	case "parse_error":
		var once atomic.Bool
		readFile = func(p string) ([]byte, error) {
			if filepath.Base(p) == fileHandoff && once.CompareAndSwap(false, true) {
				return []byte(`{"id":`), nil // a transient bad read: the record itself is fine
			}
			return os.ReadFile(p)
		}
	case "write_error":
		writeFile = func(p string, data []byte, perm os.FileMode) error {
			if n := filepath.Base(p); n == fileHandoff || n == fileState {
				return errors.New("injected write failure")
			}
			return config.WriteFileAtomic(p, data, perm)
		}
	case "msi_locked":
		// Windows Installer still holds the staged MSI: every copy out of
		// staging fails for the step.
		oldOpen := openCopySource
		openCopySource = func(p string) (*os.File, error) {
			if filepath.Dir(p) == f.paths.StagingDir() {
				return nil, errors.New("injected sharing violation")
			}
			return oldOpen(p)
		}
		t.Cleanup(func() { openCopySource = oldOpen })
	case "msi_held":
		unhold = holdStaged(t, f.paths.Staged(testMSIName))
	case "staged_gone":
		_ = os.Remove(f.paths.Staged(testMSIName))
	case "crash_after_write":
		var done atomic.Bool
		writeFile = func(p string, data []byte, perm os.FileMode) error {
			err := config.WriteFileAtomic(p, data, perm)
			if n := filepath.Base(p); err == nil && (n == fileHandoff || n == fileState) && done.CompareAndSwap(false, true) {
				panic(errCrash)
			}
			return err
		}
	}
	var crashed bool
	switch actor {
	case "agent":
		crashed = run(func() { w.agentStep(true) })
	case "install":
		crashed = run(func() { _ = RunInstall(context.Background(), w.installOpts(code), w.id) })
	case "guard":
		f.clock.now = rec.Deadline.Add(time.Minute)
		crashed = run(func() { _, _ = RunGuard(context.Background(), w.installOpts(code), w.id) })
	}
	close(release)
	unhold() // msiexec has exited
	readFile, writeFile = os.ReadFile, config.WriteFileAtomic
	if fault == "msi_locked" {
		openCopySource = func(p string) (*os.File, error) { return os.Open(p) } //nolint:gosec // test
	}
	after := w.snapshot()

	// I1 and I6: an unproven error changes and deletes nothing. (A record
	// for neither side of the running version is cleared without a write:
	// that is proven, not a fault.)
	switch fault {
	case "lock_busy", "read_error", "parse_error", "write_error":
		exempt := fault == "write_error" && actor == "agent" && running == "other"
		if !exempt {
			if !bytes.Equal(before.record, after.record) {
				t.Fatalf("I1/I6: %s changed the record:\n%s\n->\n%s", fault, before.record, after.record)
			}
			if !slices.Equal(before.tasks, after.tasks) || !slices.Equal(before.staging, after.staging) || !slices.Equal(before.current, after.current) {
				t.Fatalf("I6: %s deleted something: %+v -> %+v", fault, before, after)
			}
		}
	}
	// The model: what the step did to the device.
	if h, ok, _ := f.paths.readHandoff(); ok && h.ID == w.id && !crashed {
		switch {
		case actor == "install" && h.Phase == PhaseInstalled && w.running == "from":
			w.running = "to" // Windows Installer replaced the agent
		case actor == "guard" && h.Phase == PhaseRolledBack && !f.u.rebootPending(h):
			if w.running != "other" {
				w.running = "from"
			}
		}
	}
	w.checkI2("after the step")

	// ---- recovery, no faults -------------------------------------------
	if dl := rec.Deadline.Add(time.Minute); f.clock.Now().Before(dl) {
		f.clock.now = dl
	}
	restart := true
	for round := 0; ; round++ {
		if round > 8 {
			h, ok, _ := f.paths.readHandoff()
			t.Fatalf("I4: no rest after 8 rounds: record %v %+v, installing %v confirming %v retry %v", ok, h,
				f.u.installing != nil, f.u.confirming != nil, f.u.retryStartup)
		}
		if h, ok, _ := f.paths.readHandoff(); ok && f.u.rebootPending(h) {
			f.clock.Add(time.Minute)
			f.boot = f.clock.Now() // the restart the rollback asked for, after its record
			if w.running != "other" {
				w.running = "from"
			}
			restart = true
		}
		w.agentStep(restart)
		restart = false
		w.checkI2(fmt.Sprintf("recovery round %d (agent)", round))
		if h, ok, _ := f.paths.readHandoff(); ok && h.ID == w.id && len(f.tasks.live()) > 0 {
			out, _ := RunGuard(context.Background(), w.installOpts(0), w.id)
			if out == GuardRolledBack && w.running != "other" {
				w.running, restart = "from", true
			}
			w.checkI2(fmt.Sprintf("recovery round %d (guard)", round))
		}
		_, ok, _ := f.paths.readHandoff()
		f.u.mu.Lock()
		idle := f.u.installing == nil && f.u.confirming == nil && !f.u.retryStartup
		f.u.mu.Unlock()
		if !ok && idle {
			break
		}
	}

	// I3: the outcome is reported and persisted; again changes nothing.
	st := w.persisted()
	switch w.running {
	case "to":
		if st.Status == nil || st.Status.State != api.UpdateUpdated || st.Status.TargetVersion != testTarget {
			t.Fatalf("I3: target running, status %+v", st.Status)
		}
		// I5, by content
		if !w.currentIsTarget() {
			t.Fatalf("I5: update\\current = %v is not the target's MSI", dirNames(t, f.paths.CurrentDir()))
		}
	case "from":
		if st.Status == nil || st.Status.TargetVersion != testTarget ||
			(st.Status.State != api.UpdateFailed && st.Status.State != api.UpdateRolledBack) {
			t.Fatalf("I3: old version running, status %+v", st.Status)
		}
	default:
		if st.Status != nil && st.Status.State == api.UpdateInstalling {
			t.Fatalf("I3: another version running, status still %+v", st.Status)
		}
	}
	events := f.ev.ids()
	w.agentStep(true)
	if again := w.persisted(); !sameJSON(st, again) || !slices.Equal(events, f.ev.ids()) {
		t.Fatalf("I3: reporting again changed something: %+v -> %+v, events %v -> %v", st.Status, again.Status, events, f.ev.ids())
	}

	// I4: nothing left, the lock free, no hold, updatable.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := f.paths.withLock(ctx, func() error { return nil }); err != nil {
		t.Fatalf("I4: the lock is not free: %v", err)
	}
	if f.host.isHeld() {
		t.Fatal("I4: runs still held")
	}
	if w.running == "other" {
		return
	}
	next := testTarget
	if w.running == "to" {
		next = "0.6.0"
		msi := msiBytes(t, next, 2000)
		f.console.offer(t, f.key, manifestFor(next, msi), msi)
	}
	f.u.Check(context.Background(), true)
	f.u.Advance(context.Background())
	if _, refused := w.persisted().RolledBack[next]; refused {
		f.wantState(api.UpdateRolledBack, w.persisted().RolledBack[next])
		return
	}
	s := f.wantState(api.UpdateInstalling, "")
	if s.TargetVersion != next || f.record().ID == w.id {
		t.Fatalf("I4: the next hand-off %+v / record %+v", *s, f.record())
	}
}

func sameJSON(a, b State) bool {
	// Reported follows the heartbeat (a check-in marks the status sent); it
	// is not a report.
	a.Reported, b.Reported = false, false
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
