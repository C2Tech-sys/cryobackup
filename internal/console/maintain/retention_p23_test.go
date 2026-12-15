package maintain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/policy"
	"github.com/c2tech-sys/cryobackup/internal/restic"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// P23-RET (ADR 0034): device retention. Every test here names the mutant it kills.

// fsnap is one snapshot of a scripted forget document.
type fsnap struct {
	id string
	at time.Time
}

// snapID makes a 64-hex snapshot id from n.
func snapID(n int) string { return fmt.Sprintf("%064x", n+1) }

// forgetDoc renders restic's `forget --json` document: one group per (keep, remove) pair.
func forgetDoc(groups ...[2][]fsnap) string {
	type js struct {
		ID   string    `json:"id"`
		Time time.Time `json:"time"`
	}
	type grp struct {
		Host   string   `json:"host"`
		Paths  []string `json:"paths"`
		Keep   []js     `json:"keep"`
		Remove []js     `json:"remove"`
	}
	var out []grp
	for i, g := range groups {
		x := grp{Host: "h", Paths: []string{"/root" + strconv.Itoa(i)}, Keep: []js{}, Remove: []js{}}
		for _, s := range g[0] {
			x.Keep = append(x.Keep, js{s.id, s.at})
		}
		for _, s := range g[1] {
			x.Remove = append(x.Remove, js{s.id, s.at})
		}
		out = append(out, x)
	}
	b, _ := json.Marshal(out)
	return "inline:" + string(b)
}

// series makes n snapshots one hour apart, the newest at newest, ids from base.
func series(base, n int, newest time.Time) []fsnap {
	out := make([]fsnap, n)
	for i := 0; i < n; i++ {
		out[i] = fsnap{snapID(base + i), newest.Add(-time.Duration(i) * time.Hour)}
	}
	return out
}

// retentionRules scripts a clean device retention: the dry run answers dry, the real forget the
// same document, prune the fixture text, check a clean summary, unlock nothing.
func retentionRules(dry string, extra ...fakeRule) []fakeRule {
	rules := append([]fakeRule{}, extra...)
	return append(rules,
		fakeRule{Cmd: "forget", Contains: "--dry-run", Stdout: dry},
		fakeRule{Cmd: "forget", Stdout: dry},
		fakeRule{Cmd: "prune", Stdout: "prune.stdout.txt"},
		fakeRule{Cmd: "check", Stdout: "check.stdout.jsonl"},
		fakeRule{Cmd: "unlock"},
		fakeRule{Cmd: "stats", Stdout: "stats_raw_data.json"},
	)
}

// cleanDoc keeps 6 and removes 2 (25 %), the newest an hour before the frozen clock.
func cleanDoc() string {
	s := series(0, 8, t0.Add(-time.Hour))
	return forgetDoc([2][]fsnap{s[:6], s[6:]})
}

func (e *tenv) retention() RetentionReport {
	e.t.Helper()
	rep, err := e.w.RetentionStep(e.ctx)
	if err != nil {
		e.t.Fatalf("RetentionStep: %v", err)
	}
	return rep
}

func (e *tenv) callsOf(cmd string) []fakeCall {
	var out []fakeCall
	for _, c := range e.repoCalls() {
		if c.Args[0] == cmd {
			out = append(out, c)
		}
	}
	return out
}

func (e *tenv) runsOf(deviceID, kind string) []store.Run {
	var out []store.Run
	for _, r := range e.consoleRuns(deviceID) {
		if r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

func (e *tenv) sched(deviceID string) store.MaintenanceSchedule {
	e.t.Helper()
	ms, err := e.st.GetMaintenanceSchedule(e.ctx, store.ScopeAll(), deviceID)
	if err != nil {
		e.t.Fatal(err)
	}
	return ms
}

func (e *tenv) classify(deviceID string) state.DeviceState {
	e.t.Helper()
	f, err := e.st.LoadDeviceFacts(e.ctx, store.ScopeAll(), deviceID)
	if err != nil {
		e.t.Fatal(err)
	}
	return state.Classify(f, e.clk.Now())
}

func hasFlag(ds state.DeviceState, s state.State) bool {
	for _, f := range ds.Flags {
		if f == s {
			return true
		}
	}
	return false
}

func (e *tenv) exec(q string, args ...any) {
	e.t.Helper()
	if err := e.st.Write(e.ctx, func(tx *store.Tx) error { _, err := tx.Exec(q, args...); return err }); err != nil {
		e.t.Fatal(err)
	}
}

func runStats(t *testing.T, r store.Run) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal(r.Stats, &m); err != nil {
		t.Fatalf("stats %s: %v", r.Stats, err)
	}
	return m
}

// --- the guard, pure ---------------------------------------------------------------------

// Mutants killed: the guard removed (always passes), the share test at >= instead of >, any one
// of the four refusals dropped, the future test without the skew allowance.
func TestRetentionGuardRules(t *testing.T) {
	now := t0
	old := now.Add(-time.Hour)
	cases := []struct {
		name   string
		groups [][2][]fsnap
		want   string
	}{
		{"empty passes", nil, ""},
		{"nothing removed passes", [][2][]fsnap{{series(0, 3, old), nil}}, ""},
		{"25 percent passes", [][2][]fsnap{{series(0, 6, old), series(10, 2, old.Add(-24*time.Hour))}}, ""},
		{"exactly 50 percent passes", [][2][]fsnap{{series(0, 4, old), series(10, 4, old.Add(-24*time.Hour))}}, ""},
		{"51 percent refused", [][2][]fsnap{{series(0, 49, old), series(100, 51, old.Add(-100*time.Hour))}}, guardRemoveShare},
		{"3 of 5 refused", [][2][]fsnap{{series(0, 2, old), series(10, 3, old.Add(-24*time.Hour))}}, guardRemoveShare},
		{"removes every snapshot", [][2][]fsnap{{nil, series(0, 3, old)}}, guardRemovesAll},
		{"removes the newest", [][2][]fsnap{{series(0, 5, old.Add(-time.Hour)), []fsnap{{snapID(50), old}}}}, guardRemovesNewest},
		{"removes the newest of a second group", [][2][]fsnap{
			{series(0, 6, old), nil},
			{series(20, 3, old.Add(-48*time.Hour)), []fsnap{{snapID(60), old.Add(-47 * time.Hour)}}},
		}, guardRemovesNewest},
		{"removes a twin of the newest", [][2][]fsnap{{series(0, 5, old), []fsnap{{snapID(70), old}}}}, guardRemovesNewest},
		{"future newest refused", [][2][]fsnap{{series(0, 5, now.Add(state.FutureSkewAllowed+time.Second)), series(10, 1, old.Add(-48*time.Hour))}}, guardFutureSnapshot},
		{"future even when nothing is removed", [][2][]fsnap{{series(0, 5, now.Add(time.Hour)), nil}}, guardFutureSnapshot},
		{"inside the skew allowance passes", [][2][]fsnap{{series(0, 5, now.Add(state.FutureSkewAllowed)), series(10, 1, old.Add(-48*time.Hour))}}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var gs []restic.ForgetGroup
			if len(c.groups) > 0 {
				raw := strings.TrimPrefix(forgetDoc(c.groups...), "inline:")
				var err error
				if gs, err = restic.DecodeForget(strings.NewReader(raw)); err != nil {
					t.Fatal(err)
				}
			}
			if got := forgetGuard(gs, now).Refused; got != c.want {
				t.Fatalf("guard = %q, want %q", got, c.want)
			}
		})
	}
	if guardMaxRemovePercent != 50 {
		t.Fatalf("guardMaxRemovePercent = %d; ADR 0034 records 50", guardMaxRemovePercent)
	}
}

// --- argv and order ----------------------------------------------------------------------

// Mutants killed: --keep-within dropped, --host or --group-by dropped, a keep flag not mapped,
// --prune added, the real forget run before the dry run, check with --read-data, prune with --json.
func TestRetentionArgvAndOrder(t *testing.T) {
	e := newTenv(t, retentionRules(cleanDoc()), nil)
	e.onlyDevice(e.esc)
	pol, _, _, err := e.st.EffectivePolicyFor(e.ctx, store.ScopeAll(), e.esc)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := policy.Resolve(pol.Retention)
	if err != nil {
		t.Fatal(err)
	}
	rep := e.retention()
	if rep.Started != 1 || rep.Forgets != 1 || rep.Prunes != 1 || rep.Checks != 1 || rep.Failed != 0 || rep.Removed != 2 {
		t.Fatalf("report = %+v", rep)
	}
	var order []string
	for _, c := range e.repoCalls() {
		if c.Args[0] == "stats" {
			continue
		}
		name := c.Args[0]
		if argsHave(c, "--dry-run") {
			name += "-dry"
		}
		order = append(order, name)
	}
	if got := strings.Join(order, ","); got != "forget-dry,forget,prune,check" {
		t.Fatalf("order = %s, want forget-dry,forget,prune,check", got)
	}
	forgets := e.callsOf("forget")
	want := []string{"--json", "--host " + e.esc, "--group-by host,paths", "--keep-within " + rules.KeepWithin}
	for flag, n := range map[string]int{"--keep-last": rules.KeepLast, "--keep-hourly": rules.KeepHourly, "--keep-daily": rules.KeepDaily,
		"--keep-weekly": rules.KeepWeekly, "--keep-monthly": rules.KeepMonthly, "--keep-yearly": rules.KeepYearly} {
		if n > 0 {
			want = append(want, flag+" "+strconv.Itoa(n))
		}
	}
	for _, tag := range rules.KeepTags {
		want = append(want, "--keep-tag "+tag)
	}
	for i, c := range forgets {
		if !argsHave(c, want...) {
			t.Fatalf("forget %d args %v lack %v", i, c.Args, want)
		}
		if argsHave(c, "--prune") {
			t.Fatalf("forget %d carries --prune: %v", i, c.Args)
		}
		if c.Repo == "" || !strings.HasSuffix(c.Repo, "/"+e.esc) || c.Password != testPassword {
			t.Fatalf("forget %d did not address the device repository with its key", i)
		}
	}
	if !argsHave(forgets[0], "--dry-run") || argsHave(forgets[1], "--dry-run") {
		t.Fatalf("dry run then real expected: %v / %v", forgets[0].Args, forgets[1].Args)
	}
	prune := e.callsOf("prune")[0]
	if pol.Maintenance.MaxUnused != "" && !argsHave(prune, "--max-unused "+pol.Maintenance.MaxUnused) {
		t.Fatalf("prune args %v lack --max-unused %s", prune.Args, pol.Maintenance.MaxUnused)
	}
	if argsHave(prune, "--json") || argsHave(prune, "--dry-run") {
		t.Fatalf("prune args %v", prune.Args)
	}
	check := e.callsOf("check")[0]
	if !argsHave(check, "--json") || strings.Contains(strings.Join(check.Args, " "), "read-data") {
		t.Fatalf("check args %v: --json, structure only", check.Args)
	}
	for _, c := range e.repoCalls() {
		if argsHave(c, "--remove-all") {
			t.Fatalf("unlock --remove-all ran: %v", c.Args)
		}
	}

	// one runs row per operation, path-free counts only
	for kind, want := range map[string]string{"forget": "success", "prune": "success", "check": "success"} {
		rs := e.runsOf(e.esc, kind)
		if len(rs) != 1 || rs[0].Outcome != want || rs[0].Trigger != "schedule" || rs[0].Origin != "console" {
			t.Fatalf("%s runs = %+v", kind, rs)
		}
	}
	fs := runStats(t, e.runsOf(e.esc, "forget")[0])
	if fs["snapshots"] != float64(8) || fs["remove"] != float64(2) || fs["removed"] != float64(2) || fs["guard"] != "passed" {
		t.Fatalf("forget stats = %v", fs)
	}
	ps := runStats(t, e.runsOf(e.esc, "prune")[0])
	if ps["delete_blobs"] != float64(9) || ps["remaining_blobs"] != float64(27) {
		t.Fatalf("prune stats = %v", ps)
	}
	for _, r := range e.consoleRuns(e.esc) {
		if strings.Contains(string(r.Stats), "/") || strings.Contains(string(r.Stats), `\`) {
			t.Fatalf("a run row carries a path-like value: %s", r.Stats)
		}
	}
	if strings.Contains(e.logs.String(), "/root0") {
		t.Fatal("a snapshot path reached the log")
	}
	// Nothing is due again in this step's lifetime.
	if rep := e.retention(); rep.Due != 0 || rep.Started != 0 {
		t.Fatalf("second step = %+v", rep)
	}
}

// --- guard in the scheduler --------------------------------------------------------------

// Mutants killed: the scheduler ignores the guard verdict, a refusal not recorded as
// guard_refused, prune run after a refusal, the refusal not reaching the state engine.
func TestRetentionGuardRefusalRecordsAndRunsNothingReal(t *testing.T) {
	newest := t0.Add(-time.Hour)
	cases := map[string]string{
		guardRemoveShare:    forgetDoc([2][]fsnap{series(0, 4, newest), series(10, 5, newest.Add(-48*time.Hour))}),
		guardRemovesNewest:  forgetDoc([2][]fsnap{series(0, 5, newest.Add(-time.Hour)), []fsnap{{snapID(50), newest}}}),
		guardRemovesAll:     forgetDoc([2][]fsnap{nil, series(0, 4, newest)}),
		guardFutureSnapshot: forgetDoc([2][]fsnap{series(0, 5, t0.Add(2*time.Hour)), series(10, 1, newest.Add(-48*time.Hour))}),
	}
	for reason, doc := range cases {
		t.Run(reason, func(t *testing.T) {
			e := newTenv(t, retentionRules(doc), nil)
			e.onlyDevice(e.esc)
			rep := e.retention()
			if rep.GuardRefused != 1 || rep.Forgets != 0 || rep.Prunes != 0 || rep.Removed != 0 {
				t.Fatalf("report = %+v", rep)
			}
			for _, c := range e.callsOf("forget") {
				if !argsHave(c, "--dry-run") {
					t.Fatalf("a real forget ran after the guard refused: %v", c.Args)
				}
			}
			if n := len(e.callsOf("prune")); n != 0 {
				t.Fatalf("prune ran %d times after a refusal", n)
			}
			if n := len(e.callsOf("check")); n != 1 {
				t.Fatalf("check (read-only) ran %d times after a refusal, want 1", n)
			}
			rs := e.runsOf(e.esc, "forget")
			if len(rs) != 1 || rs[0].Outcome != "failed" || rs[0].ErrorClass != "guard_refused" {
				t.Fatalf("forget run = %+v", rs)
			}
			if g := runStats(t, rs[0])["guard"]; g != reason {
				t.Fatalf("stats guard = %v, want %s", g, reason)
			}
			ds := e.classify(e.esc)
			if !hasFlag(ds, state.StateMaintFailed) || ds.Detail.MaintOp != "forget" {
				t.Fatalf("state = %+v / %s, want MAINT_FAILED by forget", ds.Flags, ds.Detail.MaintOp)
			}
			if !strings.Contains(e.logs.String(), "forget refused by the safety guard") || !strings.Contains(e.logs.String(), reason) {
				t.Fatalf("no guard line in the log:\n%s", e.logs.String())
			}
			ms := e.sched(e.esc)
			if ms.NextForgetAfter == nil || ms.NextForgetAfter.Before(t0.Add(retentionFailureRetry-retentionFailureJitter)) ||
				ms.NextPruneAfter == nil || ms.NextPruneAfter.Before(t0.Add(retentionFailureRetry-retentionFailureJitter)) {
				t.Fatalf("schedule after refusal = %+v", ms)
			}
		})
	}
}

// Mutant killed: the share test as >= (exactly half refused).
func TestRetentionExactlyHalfIsAllowed(t *testing.T) {
	newest := t0.Add(-time.Hour)
	e := newTenv(t, retentionRules(forgetDoc([2][]fsnap{series(0, 4, newest), series(10, 4, newest.Add(-48*time.Hour))})), nil)
	e.onlyDevice(e.esc)
	rep := e.retention()
	if rep.GuardRefused != 0 || rep.Forgets != 1 || rep.Removed != 4 {
		t.Fatalf("report = %+v", rep)
	}
	if n := len(e.callsOf("forget")); n != 2 {
		t.Fatalf("forget calls = %d, want dry run and real", n)
	}
}

// A dry run that removes nothing is a successful forget and runs no real forget.
// Mutant killed: the forget-success time not written for an empty removal.
func TestRetentionNothingToRemoveIsSuccess(t *testing.T) {
	e := newTenv(t, retentionRules(forgetDoc([2][]fsnap{series(0, 4, t0.Add(-time.Hour)), nil})), nil)
	e.onlyDevice(e.esc)
	rep := e.retention()
	if rep.Forgets != 1 || rep.Removed != 0 || len(e.callsOf("forget")) != 1 {
		t.Fatalf("report = %+v, forget calls %d", rep, len(e.callsOf("forget")))
	}
	rs := e.runsOf(e.esc, "forget")
	if len(rs) != 1 || rs[0].Outcome != "success" || runStats(t, rs[0])["dry_run_only"] != true {
		t.Fatalf("forget run = %+v", rs)
	}
}

// --- exit 11 and exit 3 ------------------------------------------------------------------

// Mutants killed: exit 11 treated as a failure, deferred_count not incremented, the deferral
// retried at once, the sequence going on into a locked repository.
func TestRetentionExit11IsDeferral(t *testing.T) {
	for _, op := range []string{"forget", "prune", "check"} {
		t.Run(op, func(t *testing.T) {
			lock := fakeRule{Cmd: op, Exit: 11, Stderr: "exit11_lock.stderr.jsonl"}
			if op == "forget" {
				lock.Contains = "--dry-run"
			}
			e := newTenv(t, retentionRules(cleanDoc(), lock), nil)
			e.onlyDevice(e.esc)
			rep := e.retention()
			if rep.Deferred != 1 || rep.Failed != 0 {
				t.Fatalf("report = %+v", rep)
			}
			rs := e.runsOf(e.esc, op)
			if len(rs) != 1 || rs[0].Outcome != "deferred" || rs[0].DeferredReason != "lock" {
				t.Fatalf("%s run = %+v", op, rs)
			}
			ms := e.sched(e.esc)
			if ms.DeferredCount != 1 || ms.LastDeferredAt == nil || ms.ConsecutiveFailures != 0 {
				t.Fatalf("schedule = %+v", ms)
			}
			next := map[string]*time.Time{"forget": ms.NextForgetAfter, "prune": ms.NextPruneAfter, "check": ms.NextCheckAfter}[op]
			if next == nil || next.Before(t0.Add(preflightMin)) || next.After(t0.Add(preflightMin+preflightSpan)) {
				t.Fatalf("next %s = %v, want 15 to 60 minutes out", op, next)
			}
			if op == "forget" && (len(e.callsOf("prune")) != 0 || len(e.callsOf("check")) != 0) {
				t.Fatal("prune or check ran into a locked repository")
			}
			if ds := e.classify(e.esc); hasFlag(ds, state.StateMaintFailed) {
				t.Fatalf("a lock deferral raised MAINT_FAILED (%s)", ds.Detail.MaintOp)
			}
			// Three consecutive deferrals run one stale-lock unlock (never --remove-all).
			e.exec(`UPDATE maintenance_schedule SET deferred_count = 2, next_forget_after = NULL, next_prune_after = NULL, next_check_after = NULL WHERE device_id = ?`, e.esc)
			e.retention()
			un := e.callsOf("unlock")
			if len(un) != 1 || argsHave(un[0], "--remove-all") || e.sched(e.esc).DeferredCount != 0 {
				t.Fatalf("unlock calls = %v, deferred = %d", un, e.sched(e.esc).DeferredCount)
			}
		})
	}
}

// Mutant killed: exit 3 on the real forget mapped to success or failure.
func TestRetentionForgetExit3IsPartial(t *testing.T) {
	e := newTenv(t, retentionRules(cleanDoc(), fakeRule{Cmd: "forget", Contains: "--dry-run", Stdout: cleanDoc()},
		fakeRule{Cmd: "forget", Exit: 3, Stdout: cleanDoc()}), nil)
	e.onlyDevice(e.esc)
	rep := e.retention()
	rs := e.runsOf(e.esc, "forget")
	if len(rs) != 1 || rs[0].Outcome != "partial" || rs[0].ResticExitCode == nil || *rs[0].ResticExitCode != 3 {
		t.Fatalf("forget run = %+v", rs)
	}
	if rep.Prunes != 1 || rep.Checks != 1 {
		t.Fatalf("prune and check are safe after a partial forget: %+v", rep)
	}
	if ds := e.classify(e.esc); !hasFlag(ds, state.StateMaintFailed) {
		t.Fatal("a partial forget did not raise MAINT_FAILED")
	}
}

// A damaged repository: check fails with the counts, nothing is repaired.
// Mutant killed: num_errors ignored; repair or prune run on a suggestion.
func TestRetentionCheckDamagedFails(t *testing.T) {
	e := newTenv(t, retentionRules(cleanDoc(), fakeRule{Cmd: "check", Exit: 1, Stdout: "check_damaged.stdout.jsonl", Stderr: "check_damaged.stderr.jsonl"}), nil)
	e.onlyDevice(e.esc)
	e.retention()
	rs := e.runsOf(e.esc, "check")
	if len(rs) != 1 || rs[0].Outcome != "failed" || rs[0].ErrorCounts["storage"] != 2 {
		t.Fatalf("check run = %+v", rs)
	}
	st := runStats(t, rs[0])
	if st["num_errors"] != float64(1) || st["broken_packs"] != float64(1) {
		t.Fatalf("check stats = %v", st)
	}
	for _, c := range e.repoCalls() {
		if c.Args[0] == "repair" || c.Args[0] == "rebuild-index" {
			t.Fatalf("a repair ran: %v", c.Args)
		}
	}
	if ds := e.classify(e.esc); !hasFlag(ds, state.StateMaintFailed) || ds.Detail.MaintOp != "check" {
		t.Fatalf("state = %+v %s", ds.Flags, ds.Detail.MaintOp)
	}
}

// A timed-out prune is failed (never quiet) and the lock it may have left is cleared.
// Mutant killed: no unlock after a stopped run; a timeout recorded as neutral.
func TestRetentionUnlockAfterTimeout(t *testing.T) {
	e := newTenv(t, retentionRules(cleanDoc(), fakeRule{Cmd: "prune", SleepMS: 3000, Stdout: "prune.stdout.txt"}), func(c *Config) {
		c.Timeouts.Prune = 300 * time.Millisecond
	})
	e.onlyDevice(e.esc)
	e.retention()
	rs := e.runsOf(e.esc, "prune")
	if len(rs) != 1 || rs[0].Outcome != "failed" || runStats(t, rs[0])["timed_out"] != true {
		t.Fatalf("prune run = %+v", rs)
	}
	un := e.callsOf("unlock")
	if len(un) != 1 || argsHave(un[0], "--remove-all") {
		t.Fatalf("unlock calls = %v", un)
	}
	if len(e.runsOf(e.esc, "unlock")) != 1 {
		t.Fatal("the unlock was not recorded")
	}
	if len(e.callsOf("check")) != 0 {
		t.Fatal("check ran after a failed prune")
	}
	if ms := e.sched(e.esc); ms.ConsecutiveFailures != 1 || ms.NextCheckAfter == nil || ms.NextCheckAfter.Before(t0.Add(retentionFailureRetry-retentionFailureJitter)) {
		t.Fatalf("schedule after a failed prune = %+v", ms)
	}
	if ds := e.classify(e.esc); !hasFlag(ds, state.StateMaintFailed) || ds.Detail.MaintOp != "prune" {
		t.Fatalf("a timed-out prune is quiet: %v %q", ds.Flags, ds.Detail.MaintOp)
	}
}

// --- C2LAB -------------------------------------------------------------------------------

// The production case: an escrowed device enrolled 20 days ago, never forgotten, shows
// RETENTION FAILED / forget overdue; one step records a forget success and clears it, and
// next_* are set with jitter. Mutant killed: the forget-success run not written (or written
// with another kind), next_* not set, next_* set without jitter.
func TestRetentionC2LABForgetOverdueClears(t *testing.T) {
	e := newTenv(t, retentionRules(cleanDoc()), nil)
	e.onlyDevice(e.esc)
	enrolled := t0.Add(-20 * 24 * time.Hour)
	e.exec(`DELETE FROM runs WHERE device_id = ? AND kind IN ('forget','prune','check')`, e.esc)
	e.exec(`UPDATE devices SET enrolled_at = ?, enroll_confirmed_at = ? WHERE id = ?`, enrolled.UnixMilli(), enrolled.UnixMilli(), e.esc)
	before := e.classify(e.esc)
	if !hasFlag(before, state.StateMaintFailed) || before.Detail.MaintOp != "forget_overdue" {
		t.Fatalf("before: flags %v op %q, want MAINT_FAILED forget_overdue", before.Flags, before.Detail.MaintOp)
	}
	rep := e.retention()
	if rep.Forgets != 1 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	after := e.classify(e.esc)
	if hasFlag(after, state.StateMaintFailed) {
		t.Fatalf("after: still MAINT_FAILED (%s)", after.Detail.MaintOp)
	}
	pol, _, _, err := e.st.EffectivePolicyFor(e.ctx, store.ScopeAll(), e.esc)
	if err != nil {
		t.Fatal(err)
	}
	ms := e.sched(e.esc)
	check := func(name string, got *time.Time, days int) time.Duration {
		every := time.Duration(days) * 24 * time.Hour
		span := every / 10
		if span > retentionJitterMax {
			span = retentionJitterMax
		}
		if got == nil || got.After(t0.Add(every)) || !got.After(t0.Add(every-span)) {
			t.Fatalf("next %s = %v, want in (now+%v-%v, now+%v]", name, got, every, span, every)
		}
		return t0.Add(every).Sub(*got)
	}
	jf := check("forget", ms.NextForgetAfter, pol.Maintenance.ForgetEveryDays)
	jp := check("prune", ms.NextPruneAfter, pol.Maintenance.PruneEveryDays)
	jc := check("check", ms.NextCheckAfter, pol.Maintenance.CheckEveryDays)
	if jf == 0 && jp == 0 && jc == 0 {
		t.Fatal("next_* carry no jitter")
	}
	if ms.LastForgetAt == nil || ms.LastPruneAt == nil || ms.LastCheckAt == nil || ms.ConsecutiveFailures != 0 {
		t.Fatalf("schedule = %+v", ms)
	}
	// Another device gets other jitter.
	if jitter(e.esc+"/forget", t0, 12*time.Hour) == jitter("01OTHERDEVICE0000000000000/forget", t0, 12*time.Hour) {
		t.Fatal("jitter does not depend on the device")
	}
}

// --- applicability -----------------------------------------------------------------------

// Mutants killed: step 0 dropping any of its conditions; the state engine raising a forget
// overdue for a device the worker never maintains; an escrowed active overdue device going quiet.
func TestRetentionApplicability(t *testing.T) {
	setups := map[string]func(e *tenv, id string){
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
		"customer-held customer": func(e *tenv, id string) {
			e.exec(`UPDATE customers SET key_custody = 'customer_held' WHERE id = (SELECT customer_id FROM devices WHERE id = ?)`, id)
		},
		"customer-held escrow row": func(e *tenv, id string) {
			e.exec(`UPDATE repo_key_escrow SET custody = 'customer_held', wrapped_key = NULL, wrap_alg = NULL, master_key_id = NULL, verified_at = NULL WHERE device_id = ? AND retired_at IS NULL`, id)
		},
		"archived customer": func(e *tenv, id string) {
			e.exec(`UPDATE customers SET state = 'archived', archived_at = ?, expected = 0 WHERE id = (SELECT customer_id FROM devices WHERE id = ?)`, t0.UnixMilli(), id)
		},
		"enrollment not confirmed": func(e *tenv, id string) {
			e.exec(`UPDATE devices SET enroll_confirmed_at = NULL WHERE id = ?`, id)
		},
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			e := newTenv(t, retentionRules(cleanDoc()), nil)
			e.onlyDevice(e.esc)
			e.exec(`DELETE FROM runs WHERE device_id = ? AND kind IN ('forget','prune','check')`, e.esc)
			e.exec(`UPDATE devices SET enrolled_at = ? WHERE id = ?`, t0.Add(-30*24*time.Hour).UnixMilli(), e.esc)
			setup(e, e.esc)
			rep := e.retention()
			if rep.Due != 0 || rep.Started != 0 || len(e.repoCalls()) != 0 {
				t.Fatalf("report = %+v, restic calls %d", rep, len(e.repoCalls()))
			}
			ds := e.classify(e.esc)
			if ds.Primary == state.StateUnknown {
				t.Fatalf("facts did not load (%s): the check below would pass vacuously", ds.Detail.LoadErrorClass)
			}
			if ds.Detail.MaintOp == "forget_overdue" {
				t.Fatalf("a device the worker never maintains shows forget overdue: %v", ds.Flags)
			}
		})
	}
	t.Run("escrowed active overdue stays loud", func(t *testing.T) {
		e := newTenv(t, retentionRules(cleanDoc()), nil)
		e.onlyDevice(e.esc)
		e.exec(`DELETE FROM runs WHERE device_id = ? AND kind IN ('forget','prune','check')`, e.esc)
		e.exec(`UPDATE devices SET enrolled_at = ? WHERE id = ?`, t0.Add(-30*24*time.Hour).UnixMilli(), e.esc)
		if ds := e.classify(e.esc); ds.Detail.MaintOp != "forget_overdue" {
			t.Fatalf("an escrowed overdue device is quiet: %v %q", ds.Flags, ds.Detail.MaintOp)
		}
	})
	t.Run("customer-held fixture device", func(t *testing.T) {
		e := newTenv(t, retentionRules(cleanDoc()), nil)
		e.onlyDevice(e.held)
		if rep := e.retention(); rep.Due != 0 || len(e.repoCalls()) != 0 {
			t.Fatalf("customer-held device: %+v", rep)
		}
		if ds := e.classify(e.held); hasFlag(ds, state.StateMaintFailed) {
			t.Fatalf("customer-held device shows MAINT_FAILED (%s)", ds.Detail.MaintOp)
		}
	})
}

// --- bound and slots ---------------------------------------------------------------------

// cloneDevices copies src n times (new id, hostname, repo path, its maintenance row with every
// operation due) and returns the ids.
func (e *tenv) cloneDevices(src string, n int) []string {
	e.t.Helper()
	var cols []string
	if err := e.st.Read(e.ctx, func(tx *store.Tx) error {
		rows, err := tx.Query(`SELECT name FROM pragma_table_info('devices')`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				return err
			}
			cols = append(cols, c)
		}
		return rows.Err()
	}); err != nil {
		e.t.Fatal(err)
	}
	var ids []string
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("01P23RETCLONE%013d", i)
		sel := make([]string, len(cols))
		var args []any
		for j, c := range cols {
			switch c {
			case "id":
				sel[j] = "?"
				args = append(args, id)
			case "hostname":
				sel[j] = "?"
				args = append(args, fmt.Sprintf("CLONE-%02d", i))
			case "repo_path":
				sel[j] = "?"
				args = append(args, "pre/"+id+"/")
			case "enroll_nonce", "replaced_by_device_id":
				sel[j] = "NULL"
			default:
				sel[j] = c
			}
		}
		args = append(args, src)
		e.exec(`INSERT INTO devices (`+strings.Join(cols, ",")+`) SELECT `+strings.Join(sel, ",")+` FROM devices WHERE id = ?`, args...)
		e.exec(`INSERT INTO maintenance_schedule (device_id, enabled, created_at, updated_at) VALUES (?, 1, ?, ?)`, id, t0.UnixMilli(), t0.UnixMilli())
		ids = append(ids, id)
	}
	return ids
}

// Mutant killed: no per-step bound (the whole overdue fleet pruned in one step).
func TestRetentionStepBound(t *testing.T) {
	e := newTenv(t, retentionRules(cleanDoc()), nil)
	e.onlyDevice("none")
	ids := e.cloneDevices(e.esc, 30)
	rep := e.retention()
	if rep.Due != 30 || rep.Started != retentionDevicesPerStep || rep.Bounded != 30-retentionDevicesPerStep {
		t.Fatalf("report = %+v, want %d started of 30", rep, retentionDevicesPerStep)
	}
	if n := len(e.callsOf("prune")); n != retentionDevicesPerStep {
		t.Fatalf("prunes = %d, want %d", n, retentionDevicesPerStep)
	}
	// The next steps take the next devices, in id (enrollment) order.
	rep = e.retention()
	if rep.Due != 30-retentionDevicesPerStep || rep.Started != retentionDevicesPerStep {
		t.Fatalf("second step = %+v", rep)
	}
	if len(e.runsOf(ids[3], "prune")) != 1 || len(e.runsOf(ids[29], "prune")) != 0 {
		t.Fatal("the second step did not take the next devices in order")
	}
}

// Retention holds at most one restic slot for a device's whole sequence, and the self-backup
// due at the same time still runs. Mutant killed: a slot per operation in parallel, or the
// retention step run inside the pass (the self-backup would not start until it ends).
func TestRetentionBesideSelfBackup(t *testing.T) {
	s := newSelfEnv(t, func(staging string) []fakeRule {
		dev := []fakeRule{
			{Cmd: "forget", Contains: "--dry-run", Stdout: cleanDoc()},
			{Cmd: "prune", Stdout: "prune.stdout.txt", SleepMS: 1500},
		}
		return append(dev, selfRules(staging)...)
	}, nil)
	s.onlyDevice(s.esc)
	var maxSlots int
	var mu sync.Mutex
	done := make(chan RetentionReport, 1)
	go func() {
		rep, _ := s.w.RetentionStep(s.ctx)
		done <- rep
	}()
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			mu.Lock()
			if n := len(s.w.sem); n > maxSlots {
				maxSlots = n
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()
	time.Sleep(300 * time.Millisecond) // the device's prune is running now
	mu.Lock()
	onlyRetention := maxSlots
	mu.Unlock()
	sb := s.step()
	rep := <-done
	close(stop)
	if onlyRetention > 1 {
		t.Fatalf("retention held %d slots at once", onlyRetention)
	}
	if !sb.BackupRan || !sb.BackupOK {
		t.Fatalf("self-backup beside retention = %+v", sb)
	}
	if rep.Started != 1 || rep.Prunes != 1 {
		t.Fatalf("retention = %+v", rep)
	}
}

// The device lease is renewed while a long operation runs; if another holder takes it, the
// operation is stopped. Mutant killed: no renewal goroutine (the lease expires under a prune).
func TestRetentionLeaseLostStopsTheOperation(t *testing.T) {
	const pruneTakes = time.Minute
	e := newTenv(t, retentionRules(cleanDoc(), fakeRule{Cmd: "prune", SleepMS: int(pruneTakes / time.Millisecond), Stdout: "prune.stdout.txt"}), nil)
	e.w.renewEvery = 50 * time.Millisecond
	e.onlyDevice(e.esc)
	// The lease is taken away once the fake restic has recorded its prune call, not after a fixed
	// time: under the race detector the steps before the prune take seconds.
	stepDone := make(chan struct{})
	taken := make(chan time.Time, 1)
	go func() {
		for {
			if b, _ := os.ReadFile(filepath.Join(e.state, "fake.calls")); bytes.Contains(b, []byte(`"prune"`)) {
				break
			}
			select {
			case <-stepDone:
				return // the step ended without a prune: the assertions below say so
			case <-time.After(20 * time.Millisecond):
			}
		}
		_ = e.st.Write(e.ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(`UPDATE maintenance_schedule SET lease_holder = 'someone-else' WHERE device_id = ?`, e.esc)
			return err
		})
		taken <- time.Now()
	}()
	e.retention()
	ended := time.Now()
	close(stepDone)
	select {
	case at := <-taken:
		if el := ended.Sub(at); el > pruneTakes/2 {
			t.Fatalf("the prune ran on for %v after the lease was lost", el)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the step ended before a prune was seen running, so no lease was taken away")
	}
	rs := e.runsOf(e.esc, "prune")
	if len(rs) != 1 || rs[0].Outcome != "interrupted" {
		t.Fatalf("prune run = %+v", rs)
	}
	if ms := e.sched(e.esc); ms.LeaseHolder != "someone-else" {
		t.Fatalf("the step released a lease it no longer held: %+v", ms)
	}
	if !strings.Contains(e.logs.String(), "device lease lost during retention") {
		t.Fatal("no lease-lost line")
	}
}

// Mutant killed: the retention lease taken under the pass's holder (the usage refresh of the
// same process would run beside the prune and release the lease under it).
func TestRetentionLeaseIsNotThePasses(t *testing.T) {
	e := newTenv(t, retentionRules(cleanDoc()), nil)
	e.onlyDevice(e.esc)
	ok, err := e.w.leaseDeviceAs(e.ctx, e.esc, e.w.retentionHolder(), t0)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if got, _ := e.w.leaseDevice(e.ctx, e.esc, t0); got {
		t.Fatal("the pass took a device whose retention runs")
	}
}

// --- drill -------------------------------------------------------------------------------

// A drill console must never forget, prune or check production. Mutant killed: the in-process
// methods or the step running in drill mode.
func TestRetentionDrillRefusesAllFour(t *testing.T) {
	e := newTenv(t, retentionRules(cleanDoc()), nil)
	e.onlyDevice(e.esc)
	e.w.enterDrill()
	rd := dev(e.esc)
	_, err := e.w.Forget(e.ctx, adminpath.ForgetRequest{DeviceRequest: rd, KeepWithin: "30d", Rules: adminpath.KeepRules{KeepLast: 3}})
	wantCode(t, err, adminpath.CodeUnavailable, "")
	_, err = e.w.Prune(e.ctx, adminpath.PruneRequest{DeviceRequest: rd})
	wantCode(t, err, adminpath.CodeUnavailable, "")
	_, err = e.w.Check(e.ctx, adminpath.CheckRequest{DeviceRequest: rd})
	wantCode(t, err, adminpath.CodeUnavailable, "")
	d := drillBackend{e.w}
	_, err = d.Unlock(e.ctx, adminpath.UnlockRequest{DeviceRequest: rd})
	wantCode(t, err, adminpath.CodeUnavailable, "")
	_, err = d.Forget(e.ctx, adminpath.ForgetRequest{DeviceRequest: rd, KeepWithin: "30d"})
	wantCode(t, err, adminpath.CodeUnavailable, "")
	_, err = d.Prune(e.ctx, adminpath.PruneRequest{DeviceRequest: rd})
	wantCode(t, err, adminpath.CodeUnavailable, "")
	_, err = d.Check(e.ctx, adminpath.CheckRequest{DeviceRequest: rd})
	wantCode(t, err, adminpath.CodeUnavailable, "")
	if rep := e.retention(); !rep.Skipped {
		t.Fatalf("retention step in drill mode = %+v", rep)
	}
	if n := len(e.repoCalls()); n != 0 {
		t.Fatalf("drill mode ran restic %d times", n)
	}
}

// --- the RPC -----------------------------------------------------------------------------

// The admin-path Forget is the same guarded sequence. Mutant killed: the RPC running the real
// forget without the dry run and the guard.
func TestRetentionRPCForgetIsGuarded(t *testing.T) {
	refuse := forgetDoc([2][]fsnap{nil, series(0, 4, t0.Add(-time.Hour))})
	e := newTenv(t, retentionRules(refuse), nil)
	res, err := e.w.Forget(e.ctx, adminpath.ForgetRequest{DeviceRequest: dev(e.esc), KeepWithin: "30d", Rules: adminpath.KeepRules{KeepLast: 3}})
	if err != nil || res.Outcome != restic.OutcomeFailed || res.ErrorClass != restic.ClassGuardRefused {
		t.Fatalf("Forget = %+v, %v", res.ResultMeta, err)
	}
	for _, c := range e.callsOf("forget") {
		if !argsHave(c, "--dry-run") {
			t.Fatalf("real forget ran: %v", c.Args)
		}
	}
	rs := e.runsOf(e.esc, "forget")
	if len(rs) != 1 || rs[0].Trigger != "manual" || rs[0].ErrorClass != "guard_refused" {
		t.Fatalf("runs = %+v", rs)
	}
	// Exit 11 is a result with Outcome deferred, not an error (adminpath doc).
	e.scenario(retentionRules(cleanDoc(), fakeRule{Cmd: "forget", Exit: 11, Stderr: "exit11_lock.stderr.jsonl"}))
	res, err = e.w.Forget(e.ctx, adminpath.ForgetRequest{DeviceRequest: dev(e.esc), KeepWithin: "30d"})
	if err != nil || res.Outcome != restic.OutcomeDeferred || res.ExitCode != 11 {
		t.Fatalf("locked Forget = %+v, %v", res.ResultMeta, err)
	}
	pr, err := e.w.Prune(e.ctx, adminpath.PruneRequest{DeviceRequest: dev(e.esc), MaxUnused: "5%"})
	if err != nil || pr.Outcome != restic.OutcomeSuccess || pr.Stats.DeleteBlobs != 9 {
		t.Fatalf("Prune = %+v, %v", pr, err)
	}
	ck, err := e.w.Check(e.ctx, adminpath.CheckRequest{DeviceRequest: dev(e.esc)})
	if err != nil || ck.Outcome != restic.OutcomeSuccess {
		t.Fatalf("Check = %+v, %v", ck, err)
	}
	_, err = e.w.Forget(e.ctx, adminpath.ForgetRequest{DeviceRequest: dev(e.held), KeepWithin: "30d"})
	wantCode(t, err, adminpath.CodeCustodyCustomerHeld, "")
}
