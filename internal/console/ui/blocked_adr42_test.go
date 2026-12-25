package ui

import (
	"context"
	"html"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0042: the device page and the fleet board say why a blocked device is FAILED, in the chip,
// its tooltip and the device page's cause banner; the digest says it through the same words.
func TestPagesSayWhyBackupsAreBlocked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	id := e.dev["LEGAL-PC-01"]
	if id == "" {
		t.Fatal("fixture LEGAL-PC-01")
	}
	beat := func(v string) {
		t.Helper()
		if err := e.st.AgentUpsertPresence(context.Background(), id, store.Presence{ReceivedAt: e.now, ServiceState: "idle", BackupsBlocked: v}); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []string{"journal", "state_dir", "restic", "repo_key", "something_new"} {
		beat(v)
		why, short := state.BackupsBlockedWords(v), state.BackupsBlockedShort(v)
		if why == "" || short == "" {
			t.Fatalf("%s: no words", v)
		}
		page := e.page("/devices/"+id, 200)
		mustContain(t, v+": device page", page, `class="banner crit dense" role="alert"`, "FAILED", html.EscapeString(why), html.EscapeString(short))
		mustContain(t, v+": fleet board", e.page("/?q=LEGAL-PC-01", 200), "LEGAL-PC-01", "FAILED", html.EscapeString(why), html.EscapeString(short))
		explain := e.page("/ui/devices/"+id+"/explain", 200)
		mustContain(t, v+": explain", explain, html.EscapeString(why))
		if strings.Contains(page, "consecutive failure") {
			t.Fatalf("%s: a device whose newest backup succeeded is said to have failed runs", v)
		}
	}
	beat("")
	if page := e.page("/devices/"+id, 200); strings.Contains(page, "No scheduled backup starts") {
		t.Fatal("cleared: the device page still says backups are held")
	}
}

// The chip and tooltip of a blocked device, whatever its primary state.
func TestChipsOfABlockedDevice(t *testing.T) {
	t.Parallel()
	ds := SampleDeviceState(state.StateBlank, fixtures.Now())
	ds.Reason, ds.Detail.BackupsBlocked, ds.Detail.ErrorClass = state.ReasonAgentBlocked, "repo_key", ""
	c := fmtCtx{Now: fixtures.Now()}
	ch := ChipsFor(ds, c, RunInfo{})[0]
	if ch.Qual != state.BackupsBlockedShort("repo_key") || ch.Qual == "" || !strings.Contains(ch.Reason, state.BackupsBlockedWords("repo_key")) {
		t.Errorf("never backed up and blocked: %q / %q", ch.Qual, ch.Reason)
	}
	ds = SampleDeviceState(state.StateStuck, fixtures.Now())
	ds.Detail.BackupsBlocked = "journal"
	if ch = ChipsFor(ds, c, RunInfo{})[0]; !strings.Contains(ch.Reason, state.BackupsBlockedWords("journal")) || state.BackupsBlockedWords("journal") == "" {
		t.Errorf("stuck and blocked: %q", ch.Reason)
	}
}

// The Overdue page says why a blocked device that never backed up has not.
func TestOverduePageSaysWhyABlockedDeviceNeverBackedUp(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	id := e.dev["SCAN-STATION-1"]
	if id == "" {
		t.Fatal("fixture SCAN-STATION-1")
	}
	why := html.EscapeString("No successful backup since enrollment. " + state.BackupsBlockedWords("repo_key"))
	if strings.Contains(e.page("/fleet/overdue", 200), why) {
		t.Fatal("not blocked yet")
	}
	if err := e.st.AgentUpsertPresence(context.Background(), id, store.Presence{ReceivedAt: e.now, ServiceState: "idle", BackupsBlocked: "repo_key"}); err != nil {
		t.Fatal(err)
	}
	mustContain(t, "overdue", e.page("/fleet/overdue", 200), "SCAN-STATION-1", why, html.EscapeString(state.BackupsBlockedShort("repo_key")))
}
