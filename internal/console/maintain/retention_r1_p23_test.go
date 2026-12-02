package maintain

import (
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// P23-R1: a new device with no snapshot yet. restic 0.19.1 answers `forget --dry-run --json`
// for a host with no snapshot with NOTHING on stdout and exit 0 (proven live by
// TestLiveRetentionEmptyRepository). That is "nothing to remove", a successful forget, not
// a parse failure that turns every freshly installed device red within a minute.

// newDevice makes e.esc a device enrolled (and confirmed) at the frozen clock with no
// forget, prune or check behind it.
func (e *tenv) newDevice() {
	e.t.Helper()
	e.onlyDevice(e.esc)
	now := e.clk.Now().UnixMilli()
	e.exec(`DELETE FROM runs WHERE device_id = ? AND kind IN ('forget','prune','check','unlock')`, e.esc)
	e.exec(`UPDATE devices SET enrolled_at = ?, enroll_confirmed_at = ? WHERE id = ?`, now, now, e.esc)
}

// Every empty form restic (or a future restic) may print is a successful forget with zero
// groups: run row success, stats 0/0/0 dry_run_only, no real forget, the forget-success time
// set, next_forget from the cadence, no MAINT_FAILED.
// Mutant killed: the empty-output reading removed from DecodeForget (the "no output" and
// "white space" cases fail parse, MAINT_FAILED is raised).
func TestRetentionEmptyDryRunIsSuccess(t *testing.T) {
	forms := map[string]string{
		"no output":   "",
		"newline":     "inline:\n",
		"white space": "inline: \r\n\t\n",
		"null":        "inline:null\n",
		"empty array": "inline:[]\n",
	}
	for name, dry := range forms {
		t.Run(name, func(t *testing.T) {
			e := newTenv(t, retentionRules(dry), nil)
			e.newDevice()
			rep := e.retention()
			if rep.Started != 1 || rep.Forgets != 1 || rep.Failed != 0 || rep.Removed != 0 {
				t.Fatalf("report = %+v", rep)
			}
			if n := len(e.callsOf("forget")); n != 1 {
				t.Fatalf("forget calls = %d, want the dry run only", n)
			}
			rs := e.runsOf(e.esc, "forget")
			if len(rs) != 1 || rs[0].Outcome != "success" || rs[0].ErrorClass != "" {
				t.Fatalf("forget run = %+v", rs)
			}
			st := runStats(t, rs[0])
			for k, want := range map[string]any{"snapshots": 0.0, "groups": 0.0, "keep": 0.0, "remove": 0.0, "removed": 0.0,
				"guard": guardPassed, "dry_run_only": true} {
				if st[k] != want {
					t.Fatalf("stats %s = %v, want %v (%v)", k, st[k], want, st)
				}
			}
			ms := e.sched(e.esc)
			if ms.LastForgetAt == nil || ms.NextForgetAfter == nil || !ms.NextForgetAfter.After(t0.Add(6*24*time.Hour)) ||
				ms.NextForgetAfter.After(t0.Add(7*24*time.Hour)) || ms.ConsecutiveFailures != 0 {
				t.Fatalf("schedule = %+v", ms)
			}
			f, err := e.st.LoadDeviceFacts(e.ctx, store.ScopeAll(), e.esc)
			if err != nil {
				t.Fatal(err)
			}
			if f.Maintenance == nil || f.Maintenance.LastForgetSuccessAt == 0 {
				t.Fatalf("forget-success time not set: %+v", f.Maintenance)
			}
			if ds := e.classify(e.esc); hasFlag(ds, state.StateMaintFailed) {
				t.Fatalf("MAINT_FAILED raised (%s)", ds.Detail.MaintOp)
			}
			// prune and check on the empty repository ran and did not fail either.
			for _, kind := range []string{"prune", "check"} {
				if rs := e.runsOf(e.esc, kind); len(rs) != 1 || rs[0].Outcome != "success" {
					t.Fatalf("%s run = %+v", kind, rs)
				}
			}
			if strings.Contains(e.logs.String(), "forget not run") {
				t.Fatalf("log says forget was not run:\n%s", e.logs.String())
			}
		})
	}
}

// Anything else unreadable on exit 0 stays failed/parse exactly as before: the guard cannot
// judge, nothing is removed, MAINT_FAILED is raised, and the WARN is readable in the journal.
// Mutant killed: every unreadable dry run read as "no groups" (this run would be a success).
func TestRetentionUnreadableDryRunStillFails(t *testing.T) {
	for _, dry := range []string{`inline:{"x"`, "inline:x\n", `inline:[{"host":`} {
		t.Run(dry, func(t *testing.T) {
			e := newTenv(t, retentionRules(dry), nil)
			e.newDevice()
			rep := e.retention()
			if rep.Forgets != 0 || rep.Failed < 1 {
				t.Fatalf("report = %+v", rep)
			}
			if n := len(e.callsOf("forget")); n != 1 {
				t.Fatalf("forget calls = %d: a real forget ran after an unreadable dry run", n)
			}
			rs := e.runsOf(e.esc, "forget")
			if len(rs) != 1 || rs[0].Outcome != "failed" || rs[0].ErrorClass != "parse" {
				t.Fatalf("forget run = %+v", rs)
			}
			if g := runStats(t, rs[0])["guard"]; g != guardUnreadable {
				t.Fatalf("guard = %v", g)
			}
			ms := e.sched(e.esc)
			f, err := e.st.LoadDeviceFacts(e.ctx, store.ScopeAll(), e.esc)
			if err != nil {
				t.Fatal(err)
			}
			if f.Maintenance == nil || f.Maintenance.LastForgetSuccessAt != 0 || ms.ConsecutiveFailures == 0 {
				t.Fatalf("a failed forget counted as success: facts %+v schedule %+v", f.Maintenance, ms)
			}
			if ds := e.classify(e.esc); !hasFlag(ds, state.StateMaintFailed) {
				t.Fatalf("no MAINT_FAILED after an unreadable dry run: %v", ds.Flags)
			}
			logs := e.logs.String()
			if !strings.Contains(logs, `"msg":"forget not run: the dry run answer could not be read"`) {
				t.Fatalf("the parse WARN is missing or redacted:\n%s", logs)
			}
		})
	}
}

// State engine: a device enrolled now whose retention so far was only empty forgets does not
// raise forget_overdue at enrollment + 15 d (cadence 7): the first empty forget is a success,
// the scheduler forgets again when next_forget falls due, and the forget-success time moves.
// Mutant killed: the empty dry run failing (MAINT_FAILED at once, and with the 12 h retry still
// failing, no forget-success time, so forget_overdue at enrollment + 14 d).
func TestRetentionNewDeviceNoForgetOverdue(t *testing.T) {
	e := newTenv(t, retentionRules(""), nil)
	e.newDevice()
	enrolled := e.clk.Now()
	pol, _, _, err := e.st.EffectivePolicyFor(e.ctx, store.ScopeAll(), e.esc)
	if err != nil {
		t.Fatal(err)
	}
	if pol.Maintenance.ForgetEveryDays != 7 {
		t.Fatalf("forget_every_days = %d; the test assumes the default 7", pol.Maintenance.ForgetEveryDays)
	}
	e.clk.Advance(26 * time.Second) // production: the first pass ran 26 s after enrollment
	if rep := e.retention(); rep.Forgets != 1 || rep.Failed != 0 {
		t.Fatalf("first pass = %+v", rep)
	}
	for e.clk.Now().Before(enrolled.Add(15 * 24 * time.Hour)) {
		e.clk.Advance(6 * time.Hour)
		if _, err := e.w.RetentionStep(e.ctx); err != nil {
			t.Fatal(err)
		}
		if ds := e.classify(e.esc); hasFlag(ds, state.StateMaintFailed) {
			t.Fatalf("at enrollment + %v: MAINT_FAILED (%s)", e.clk.Now().Sub(enrolled), ds.Detail.MaintOp)
		}
	}
	ds := e.classify(e.esc)
	if ds.Detail.MaintOp == "forget_overdue" || hasFlag(ds, state.StateMaintFailed) {
		t.Fatalf("at enrollment + 15 d: %v op %q", ds.Flags, ds.Detail.MaintOp)
	}
	var ok int
	for _, r := range e.runsOf(e.esc, "forget") {
		if r.Outcome == "success" {
			ok++
		}
	}
	if ok < 2 {
		t.Fatalf("%d successful forgets in 15 days; the cadence 7 needs at least 2", ok)
	}
}
