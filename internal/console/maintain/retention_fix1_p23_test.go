package maintain

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// P23-RET fix batch 1 (blind review M1, M2, L2): one step 0 predicate on every retention entry
// point, re-read before each destructive operation, and a free slot left for everything else.

// ineligibleSetups are the ways a device stops being maintainable (store.MaintainableWhere).
// customer-held has its own error (custody_customer_held) and is covered separately.
func ineligibleSetups(t0 time.Time) map[string]func(e *tenv, id string) {
	return map[string]func(e *tenv, id string){
		"retired": func(e *tenv, id string) {
			e.exec(`UPDATE devices SET retired_at = ?, retired_reason = 'test' WHERE id = ?`, t0.Add(-time.Hour).UnixMilli(), id)
		},
		"purging": func(e *tenv, id string) {
			e.exec(`UPDATE devices SET retired_at = ?, retired_reason = 'test', purge_requested_at = ? WHERE id = ?`,
				t0.Add(-2*time.Hour).UnixMilli(), t0.Add(-time.Hour).UnixMilli(), id)
		},
		"schedule disabled": func(e *tenv, id string) {
			e.exec(`UPDATE maintenance_schedule SET enabled = 0 WHERE device_id = ?`, id)
		},
		"archived customer": func(e *tenv, id string) {
			e.exec(`UPDATE customers SET state = 'archived', archived_at = ?, expected = 0 WHERE id = (SELECT customer_id FROM devices WHERE id = ?)`, t0.UnixMilli(), id)
		},
		"enrollment not confirmed": func(e *tenv, id string) {
			e.exec(`UPDATE devices SET enroll_confirmed_at = NULL WHERE id = ?`, id)
		},
	}
}

// rpcCalls runs every adminpath retention method on id and returns their errors by name.
func (e *tenv) rpcCalls(id string) map[string]error {
	e.t.Helper()
	out := map[string]error{}
	_, out["forget"] = e.w.Forget(e.ctx, adminpath.ForgetRequest{DeviceRequest: dev(id), KeepWithin: "30d", Rules: adminpath.KeepRules{KeepLast: 3}})
	_, out["forget dry-run"] = e.w.Forget(e.ctx, adminpath.ForgetRequest{DeviceRequest: dev(id), KeepWithin: "30d", DryRun: true})
	_, out["prune"] = e.w.Prune(e.ctx, adminpath.PruneRequest{DeviceRequest: dev(id), MaxUnused: "5%"})
	_, out["prune dry-run"] = e.w.Prune(e.ctx, adminpath.PruneRequest{DeviceRequest: dev(id), MaxUnused: "5%", DryRun: true})
	_, out["check"] = e.w.Check(e.ctx, adminpath.CheckRequest{DeviceRequest: dev(id)})
	return out
}

// M1. The admin-path Forget, Prune and Check apply step 0 like the scheduler: a retired,
// purging, schedule-disabled, archived-customer or unconfirmed device is refused with
// not_applicable, no restic call, no runs row. Mutants killed: "check removed" from openSession
// (the real forget with the caller's keep rules and a real prune ran on a retired device), a
// predicate missing one condition, and the RPC bypassing the session.
func TestRetentionRPCRefusesIneligible(t *testing.T) {
	for name, setup := range ineligibleSetups(t0) {
		t.Run(name, func(t *testing.T) {
			e := newTenv(t, retentionRules(cleanDoc()), nil)
			setup(e, e.esc)
			for call, err := range e.rpcCalls(e.esc) {
				if err == nil {
					t.Errorf("%s ran on a device with step 0 failing (%s)", call, name)
					continue
				}
				wantCode(t, err, adminpath.CodeNotApplicable, "")
			}
			if n := len(e.repoCalls()); n != 0 {
				t.Fatalf("%d restic calls on a device that is not maintainable: %v", n, e.repoCalls())
			}
			for _, kind := range []string{"forget", "prune", "check", "unlock"} {
				if rs := e.runsOf(e.esc, kind); len(rs) != 0 {
					t.Fatalf("%s runs rows on a refused device: %+v", kind, rs)
				}
			}
			// Nothing was left leased by the refusals.
			if ms := e.sched(e.esc); ms.LeaseHolder != "" {
				t.Fatalf("lease left behind by a refusal: %q", ms.LeaseHolder)
			}
		})
	}
	t.Run("customer-held keeps its own error", func(t *testing.T) {
		e := newTenv(t, retentionRules(cleanDoc()), nil)
		for call, err := range e.rpcCalls(e.held) {
			if err == nil {
				t.Errorf("%s ran on a customer-held device", call)
				continue
			}
			wantCode(t, err, adminpath.CodeCustodyCustomerHeld, "")
		}
		if n := len(e.repoCalls()); n != 0 {
			t.Fatalf("%d restic calls on a customer-held device", n)
		}
	})
	t.Run("an unknown device is not found", func(t *testing.T) {
		e := newTenv(t, retentionRules(cleanDoc()), nil)
		for call, err := range e.rpcCalls("01NOSUCHDEVICE00000000000") {
			wantCode(t, err, adminpath.CodeNotFound, "")
			_ = call
		}
	})
	t.Run("an eligible device still runs", func(t *testing.T) {
		e := newTenv(t, retentionRules(cleanDoc()), nil)
		for call, err := range e.rpcCalls(e.esc) {
			if err != nil {
				t.Errorf("%s on an eligible device: %v", call, err)
			}
		}
		if len(e.callsOf("forget")) == 0 || len(e.callsOf("prune")) == 0 || len(e.callsOf("check")) == 0 {
			t.Fatalf("an eligible device did not get its calls: %v", e.repoCalls())
		}
	})
}

// One predicate, three readers: the store's DeviceMaintainable (the session guard), the
// scheduler's candidates and the state engine's facts agree for every way out of step 0.
// Mutant killed: any one of them drifting from store.MaintainableWhere.
func TestMaintainablePredicateAgrees(t *testing.T) {
	check := func(t *testing.T, e *tenv, id string, want bool) {
		t.Helper()
		got, err := e.st.DeviceMaintainable(e.ctx, store.ScopeAll(), id)
		if err != nil || got != want {
			t.Fatalf("DeviceMaintainable = %v, %v; want %v", got, err, want)
		}
		cands, err := e.w.candidates(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		in := false
		for _, c := range cands {
			in = in || c.deviceID == id
		}
		if in != want {
			t.Fatalf("candidates contains the device = %v, want %v", in, want)
		}
		ds := e.classify(id)
		if ds.Primary == state.StateUnknown {
			t.Fatalf("facts did not load (%s)", ds.Detail.LoadErrorClass)
		}
		if overdue := ds.Detail.MaintOp == "forget_overdue"; overdue != want {
			t.Fatalf("facts forget_overdue = %v, want %v (%v)", overdue, want, ds.Flags)
		}
	}
	base := func() *tenv {
		e := newTenv(t, retentionRules(cleanDoc()), nil)
		e.onlyDevice(e.esc)
		e.exec(`DELETE FROM runs WHERE device_id = ? AND kind IN ('forget','prune','check')`, e.esc)
		e.exec(`UPDATE devices SET enrolled_at = ? WHERE id = ?`, t0.Add(-30*24*time.Hour).UnixMilli(), e.esc)
		return e
	}
	t.Run("baseline", func(t *testing.T) {
		e := base()
		check(t, e, e.esc, true)
	})
	for name, setup := range ineligibleSetups(t0) {
		t.Run(name, func(t *testing.T) {
			e := base()
			setup(e, e.esc)
			check(t, e, e.esc, false)
		})
	}
}

// RPC calls take the per-device lease: refused (busy, no restic call) while another holder has
// it, and holding it (under a holder of their own) while they run, so neither the scheduler's
// retention nor a second call can enter. Mutant killed: no lease on the RPC.
func TestRetentionRPCTakesTheDeviceLease(t *testing.T) {
	t.Run("held elsewhere", func(t *testing.T) {
		e := newTenv(t, retentionRules(cleanDoc()), nil)
		e.exec(`UPDATE maintenance_schedule SET lease_holder = 'someone-else', lease_until = ? WHERE device_id = ?`, t0.Add(time.Hour).UnixMilli(), e.esc)
		for call, err := range e.rpcCalls(e.esc) {
			if err == nil {
				t.Errorf("%s ran under another holder's lease", call)
				continue
			}
			wantCode(t, err, adminpath.CodeBusy, "")
		}
		if n := len(e.repoCalls()); n != 0 {
			t.Fatalf("%d restic calls under another holder's lease", n)
		}
		if ms := e.sched(e.esc); ms.LeaseHolder != "someone-else" {
			t.Fatalf("a refused call touched the lease: %q", ms.LeaseHolder)
		}
	})
	t.Run("held while it runs, released after", func(t *testing.T) {
		e := newTenv(t, retentionRules(cleanDoc(), fakeRule{Cmd: "prune", SleepMS: 1200, Stdout: "prune.stdout.txt"}), nil)
		e.onlyDevice(e.esc)
		done := make(chan error, 1)
		go func() {
			_, err := e.w.Prune(e.ctx, adminpath.PruneRequest{DeviceRequest: dev(e.esc), MaxUnused: "5%"})
			done <- err
		}()
		waitUntil(t, 5*time.Second, func() bool { return len(e.callsOf("prune")) > 0 })
		if h := e.sched(e.esc).LeaseHolder; !strings.Contains(h, "-rpc-") {
			t.Fatalf("lease holder during the call = %q", h)
		}
		_, err := e.w.Check(e.ctx, adminpath.CheckRequest{DeviceRequest: dev(e.esc)})
		wantCode(t, err, adminpath.CodeBusy, "")
		if rep := e.retention(); rep.Started != 0 {
			t.Fatalf("the scheduler's retention entered a device an RPC works on: %+v", rep)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if h := e.sched(e.esc).LeaseHolder; h != "" {
			t.Fatalf("lease not released: %q", h)
		}
		if n := len(e.callsOf("check")); n != 0 {
			t.Fatalf("the refused check ran restic %d times", n)
		}
	})
}

// waitFor polls cond every 10 ms until it holds or d passes.
func waitUntil(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for !cond() {
		if time.Now().After(end) {
			t.Fatal("timed out waiting for the condition")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// slowRules scripts a clean retention with chosen operations sleeping.
func slowRules(forgetDryMS, forgetRealMS, pruneMS int) []fakeRule {
	return []fakeRule{
		{Cmd: "forget", Contains: "--dry-run", Stdout: cleanDoc(), SleepMS: forgetDryMS},
		{Cmd: "forget", Stdout: cleanDoc(), SleepMS: forgetRealMS},
		{Cmd: "prune", Stdout: "prune.stdout.txt", SleepMS: pruneMS},
		{Cmd: "check", Stdout: "check.stdout.jsonl"},
		{Cmd: "unlock"},
		{Cmd: "stats", Stdout: "stats_raw_data.json"},
	}
}

func (e *tenv) callsFor(id, cmd string) []fakeCall {
	var out []fakeCall
	for _, c := range e.callsOf(cmd) {
		if strings.Contains(c.Repo, id) {
			out = append(out, c)
		}
	}
	return out
}

func (e *tenv) retire(id string) {
	e.exec(`UPDATE devices SET retired_at = ?, retired_reason = 'test' WHERE id = ?`, t0.Add(-time.Minute).UnixMilli(), id)
}

// runRetentionAsync starts a retention step and returns its report channel.
func (e *tenv) runRetentionAsync() <-chan RetentionReport {
	done := make(chan RetentionReport, 1)
	go func() {
		rep, _ := e.w.RetentionStep(e.ctx)
		done <- rep
	}()
	return done
}

// failedRuns counts the failed console runs of a device.
func (e *tenv) failedRuns(id string) int {
	n := 0
	for _, r := range e.consoleRuns(id) {
		if r.Outcome == "failed" {
			n++
		}
	}
	return n
}

// M2. A device retired while the step runs (up to the step budget after the candidates were
// read) gets nothing more. Mutants killed: eligibility read once at the start of the step
// (the probe TestProbeRetiredMidStep saw forget 1, prune 1 on the second device), no re-read
// after the lease / before the real forget / before the prune / before the check.
func TestRetentionRetiredMidStep(t *testing.T) {
	t.Run("second device retired while the first device's prune runs", func(t *testing.T) {
		e := newTenv(t, slowRules(0, 0, 1500), nil)
		e.onlyDevice("none")
		ids := e.cloneDevices(e.esc, 2)
		done := e.runRetentionAsync()
		waitUntil(t, 5*time.Second, func() bool { return len(e.callsFor(ids[0], "prune")) > 0 })
		e.retire(ids[1])
		rep := <-done
		if got := len(e.callsFor(ids[1], "forget")) + len(e.callsFor(ids[1], "prune")) + len(e.callsFor(ids[1], "check")); got != 0 {
			t.Fatalf("a device retired mid-step got %d restic calls", got)
		}
		for _, kind := range []string{"forget", "prune", "check", "unlock"} {
			if rs := e.runsOf(ids[1], kind); len(rs) != 0 {
				t.Fatalf("%s runs rows for the retired device: %+v", kind, rs)
			}
		}
		if rep.Ineligible != 1 || rep.Failed != 0 || len(e.runsOf(ids[0], "prune")) != 1 {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("retired during its own forget dry run: nothing is removed", func(t *testing.T) {
		e := newTenv(t, slowRules(1200, 0, 0), nil)
		e.onlyDevice(e.esc)
		done := e.runRetentionAsync()
		waitUntil(t, 5*time.Second, func() bool { return len(e.callsOf("forget")) > 0 })
		e.retire(e.esc)
		rep := <-done
		for _, c := range e.callsOf("forget") {
			if !argsHave(c, "--dry-run") {
				t.Fatalf("a real forget ran on a device retired during the dry run: %v", c.Args)
			}
		}
		if n := len(e.callsOf("prune")) + len(e.callsOf("check")); n != 0 {
			t.Fatalf("prune or check ran after the retire: %v", e.repoCalls())
		}
		if rep.Ineligible != 1 || rep.Failed != 0 || e.failedRuns(e.esc) != 0 {
			t.Fatalf("report = %+v, failed runs %d", rep, e.failedRuns(e.esc))
		}
	})
	t.Run("retired during its real forget: no prune, no check", func(t *testing.T) {
		e := newTenv(t, slowRules(0, 1200, 0), nil)
		e.onlyDevice(e.esc)
		done := e.runRetentionAsync()
		waitUntil(t, 5*time.Second, func() bool {
			for _, c := range e.callsOf("forget") {
				if !argsHave(c, "--dry-run") {
					return true
				}
			}
			return false
		})
		e.retire(e.esc)
		rep := <-done
		if n := len(e.callsOf("prune")) + len(e.callsOf("check")); n != 0 {
			t.Fatalf("prune or check ran on a device retired during its forget: %v", e.repoCalls())
		}
		if rep.Ineligible != 1 || rep.Failed != 0 {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("retired during its prune: no check", func(t *testing.T) {
		e := newTenv(t, slowRules(0, 0, 1200), nil)
		e.onlyDevice(e.esc)
		done := e.runRetentionAsync()
		waitUntil(t, 5*time.Second, func() bool { return len(e.callsOf("prune")) > 0 })
		e.retire(e.esc)
		rep := <-done
		if n := len(e.callsOf("check")); n != 0 {
			t.Fatalf("check ran on a device retired during its prune")
		}
		if rep.Ineligible != 1 || rep.Failed != 0 {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("every other way out of step 0 mid-step", func(t *testing.T) {
		for name, setup := range ineligibleSetups(t0) {
			t.Run(name, func(t *testing.T) {
				e := newTenv(t, slowRules(0, 0, 1200), nil)
				e.onlyDevice("none")
				ids := e.cloneDevices(e.esc, 2)
				done := e.runRetentionAsync()
				waitUntil(t, 5*time.Second, func() bool { return len(e.callsFor(ids[0], "prune")) > 0 })
				setup(e, ids[1])
				<-done
				if got := len(e.callsFor(ids[1], "forget")) + len(e.callsFor(ids[1], "prune")) + len(e.callsFor(ids[1], "check")); got != 0 {
					t.Fatalf("%s mid-step: %d restic calls", name, got)
				}
			})
		}
	})
}

// fillSlots takes n restic slots (what downloads and the self-backup hold) and returns the
// function that gives them back.
func fillSlots(w *Worker, n int) (release func()) {
	for i := 0; i < n; i++ {
		w.sem <- struct{}{}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for i := 0; i < n; i++ {
				<-w.sem
			}
		})
	}
}

// L2. Retention never takes the last restic slot: with every other slot held it defers the
// device (no failure, no run row, due again in 15 to 60 minutes), and an operation that would
// leave no slot free is deferred even when an earlier one of the same sequence ran. Mutants
// killed: no room check (a multi-hour prune holds all four slots), the check only at the start
// of the sequence, a deferral recorded as a failure.
func TestRetentionLeavesASlotFree(t *testing.T) {
	t.Run("downloads and the self-backup hold every other slot", func(t *testing.T) {
		e := newTenv(t, retentionRules(cleanDoc()), func(c *Config) { c.MaxConcurrent, c.MaxStreams = 4, 2 })
		e.onlyDevice(e.esc)
		release := fillSlots(e.w, 3) // 2 downloads + the self-backup
		defer release()
		rep := e.retention()
		if n := len(e.repoCalls()); n != 0 {
			t.Fatalf("restic ran %d times with no slot to spare: %v", n, e.repoCalls())
		}
		if rep.NoRoom != 1 || rep.Failed != 0 || rep.Busy != 0 {
			t.Fatalf("report = %+v", rep)
		}
		if rs := e.consoleRuns(e.esc); len(rs) != 0 {
			t.Fatalf("a deferral wrote runs rows: %+v", rs)
		}
		ms := e.sched(e.esc)
		for op, next := range map[string]*time.Time{"forget": ms.NextForgetAfter, "prune": ms.NextPruneAfter, "check": ms.NextCheckAfter} {
			if next == nil || next.Before(t0.Add(preflightMin)) || next.After(t0.Add(preflightMin+preflightSpan)) {
				t.Fatalf("next %s after a deferral = %v, want 15 to 60 minutes out", op, next)
			}
		}
		if ds := e.classify(e.esc); hasFlag(ds, state.StateMaintFailed) {
			t.Fatal("a deferral raised MAINT_FAILED")
		}
		// One slot back: the retention runs, and takes only its own.
		release()
		e.exec(`UPDATE maintenance_schedule SET next_forget_after = NULL, next_prune_after = NULL, next_check_after = NULL WHERE device_id = ?`, e.esc)
		release2 := fillSlots(e.w, 2) // 2 downloads
		defer release2()
		rep = e.retention()
		if rep.NoRoom != 0 || rep.Forgets != 1 || rep.Prunes != 1 || rep.Checks != 1 {
			t.Fatalf("with a slot to spare: %+v", rep)
		}
	})
	t.Run("a slot taken during the sequence defers the next operation", func(t *testing.T) {
		e := newTenv(t, slowRules(600, 0, 0), func(c *Config) { c.MaxConcurrent, c.MaxStreams = 3, 1 })
		e.onlyDevice(e.esc)
		done := e.runRetentionAsync()
		waitUntil(t, 5*time.Second, func() bool { return len(e.callsOf("forget")) > 0 })
		release := fillSlots(e.w, 2) // retention holds one of three: now none is free
		defer release()
		rep := <-done
		if len(e.callsOf("prune")) != 0 || len(e.callsOf("check")) != 0 {
			t.Fatalf("prune or check started with no slot left: %v", e.repoCalls())
		}
		if rep.Forgets != 1 || rep.NoRoom != 1 || rep.Failed != 0 {
			t.Fatalf("report = %+v", rep)
		}
		ms := e.sched(e.esc)
		if ms.NextPruneAfter == nil || !ms.NextPruneAfter.After(t0) || ms.NextCheckAfter == nil || !ms.NextCheckAfter.After(t0) {
			t.Fatalf("the deferred operations were not pushed out: %+v", ms)
		}
		if ds := e.classify(e.esc); hasFlag(ds, state.StateMaintFailed) {
			t.Fatal("a deferral raised MAINT_FAILED")
		}
	})
}
