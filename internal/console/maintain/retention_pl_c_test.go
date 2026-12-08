package maintain

import (
	"strings"
	"testing"
	"time"
)

// PL-C item 5a (P23-R1 LOW): a real forget that exits 0 but removes fewer snapshots than the dry run
// planned used to record removed 0 and say nothing. It stays a success (exit 0 is restic's word; the
// likeliest cause is a snapshot gone between the two runs; MAINT_FAILED and the failure schedule for a
// harmless race would be noise) but now says so: one WARN with the planned and removed counts, and the
// run's stats carry both numbers (remove, removed).

func shortForgetRules(real string) []fakeRule {
	rules := retentionRules(cleanDoc()) // the dry run plans to remove 2
	rules[1] = fakeRule{Cmd: "forget", Stdout: real}
	return rules
}

// shortWarns returns the forget_short WARN lines of the journal.
func shortWarns(e *tenv) []string {
	var out []string
	for _, l := range strings.Split(e.logs.String(), "\n") {
		if strings.Contains(l, `"class":"forget_short"`) {
			out = append(out, l)
		}
	}
	return out
}

func TestRetentionForgetShortOfThePlanWarns(t *testing.T) {
	s := series(0, 8, t0.Add(-time.Hour))
	for name, tc := range map[string]struct {
		real             string
		planned, removed string
	}{
		"empty answer": {"", `"planned":2`, `"removed":0`},
		"one of two":   {forgetDoc([2][]fsnap{s[:7], s[7:]}), `"planned":2`, `"removed":1`},
		"other group":  {forgetDoc([2][]fsnap{s[:6], nil}), `"planned":2`, `"removed":0`},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTenv(t, shortForgetRules(tc.real), nil)
			e.newDevice()
			rep := e.retention()
			if rep.Forgets != 1 || rep.Failed != 0 {
				t.Fatalf("report = %+v: a short forget must stay a success", rep)
			}
			rs := e.runsOf(e.esc, "forget")
			if len(rs) != 1 || rs[0].Outcome != "success" || rs[0].ErrorClass != "" {
				t.Fatalf("forget run = %+v", rs)
			}
			st := runStats(t, rs[0])
			if st["remove"] != 2.0 {
				t.Fatalf("stats remove = %v, want the planned 2 (%v)", st["remove"], st)
			}
			w := shortWarns(e)
			if len(w) != 1 || !strings.Contains(w[0], `"level":"WARN"`) || !strings.Contains(w[0], tc.planned) || !strings.Contains(w[0], tc.removed) ||
				!strings.Contains(w[0], `"msg":"forget exited 0 but removed fewer snapshots than the dry run planned"`) {
				t.Fatalf("the journal says %d lines: %v", len(w), w)
			}
		})
	}
}

// A forget that removed everything planned says nothing extra.
func TestRetentionForgetThatMatchesThePlanIsQuiet(t *testing.T) {
	e := newTenv(t, retentionRules(cleanDoc()), nil)
	e.newDevice()
	if rep := e.retention(); rep.Forgets != 1 || rep.Removed != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if w := shortWarns(e); len(w) != 0 {
		t.Fatalf("a matching forget warned: %v", w)
	}
}
