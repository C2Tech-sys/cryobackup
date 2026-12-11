package ui

import (
	"regexp"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// PL-N: the System page lists the "host" row (the admin API's, handed the detector's line by serve) and
// its overall follows it.
func TestPLNSystemPageShowsTheHostRow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		status, text string
		sev          state.Severity
		stalls       int
		word         string
	}{
		{"warn", health.HostWarn, "the host stalled 40 s at 2:00 AM CST, 1 stall in 24 h", state.SeverityAlarm, 1, "WARNING"},
		{"failed", health.HostFailed, "the host stalled 40 s at 2:00 AM CST, 3 stalls in 24 h", state.SeverityCritical, 3, "FAILED"},
	} {
		e, _ := newM3Env(t)
		e.svc.HostLine = func(time.Time, *time.Location) (string, string) { return tc.status, tc.text }
		e.svc.Fleet.HostStall = func(now time.Time, _ *time.Location) []state.Banner {
			return []state.Banner{{ID: health.BannerHostStalled, Severity: tc.sev, Count: tc.stalls, At: now, Text: "banner words"}}
		}
		e.svc.initM3() // the pages' admin API is built from the Service's fields, once
		e.login()
		body := e.page("/system", 200)
		ids, words := sysRows(body)
		found := false
		for i, id := range ids {
			if id == "host" {
				found = true
				if words[i] != tc.word {
					t.Errorf("%s: the host row reads %q, want %q", tc.name, words[i], tc.word)
				}
			}
		}
		if !found {
			t.Fatalf("%s: the System page lists no host row (rows %v)", tc.name, ids)
		}
		mustContain(t, tc.name, body, `id="comp-host"`, ">Host<", "T"+tc.text[1:]) // the page capitalizes the first letter of a reason
		overall := regexp.MustCompile(`id="sys-h" class="sys-title">Overall</h2><span class="st [a-z]+(?: dashed)?"><i aria-hidden="true"></i>([A-Z ]+)<`).FindStringSubmatch(body)
		if overall == nil || (tc.word == "FAILED" && overall[1] != "FAILED") || (tc.word == "WARNING" && overall[1] != "WARNING" && overall[1] != "FAILED") {
			t.Errorf("%s: overall %v with the host row %s", tc.name, overall, tc.word)
		}
	}
}
