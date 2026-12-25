package notify

import (
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// The digest and the alarms a short gap holds open (ADR 0042): one warning line per device.
func TestDigestListsHeldAlarms(t *testing.T) {
	key := func(id string, s state.State) store.EpisodeKey {
		return store.EpisodeKey{SubjectType: store.EpisodeDevice, SubjectID: id, AlarmType: string(s)}
	}
	render := func(v state.FleetView, acks []store.Ack, held ...store.EpisodeKey) Content {
		t.Helper()
		c, err := RenderDigest(v, acks, Options{Held: held})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	line := func(c Content, host string) string {
		_, s, _ := strings.Cut(c.Text, "\nWarnings\n")
		s, _, _ = strings.Cut(s, "\nParked")
		if strings.Count(s, "] "+host) != 1 {
			t.Fatalf("%s is not listed once under Warnings:\n%s", host, c.Text)
		}
		return s
	}

	v := greenView(3)
	id := v.Devices[1].ID
	c := render(v, []store.Ack{{SubjectType: store.EpisodeDevice, SubjectID: id, AlarmType: "failed"}}, key(id, state.StateFailed))
	if !strings.HasSuffix(c.Subject, ": 0 critical, 1 warning") {
		t.Errorf("subject %q", c.Subject)
	}
	if s := line(c, "SUMMIT-PC-02"); !strings.Contains(s, "[FAILED] SUMMIT-PC-02 [ACKNOWLEDGED]\n        "+heldWords([]string{"FAILED"})) {
		t.Errorf("line:\n%s", s)
	}
	if strings.Contains(c.Text, "last backup") {
		t.Errorf("the held line reads like a missed run:\n%s", c.Text)
	}
	if !strings.Contains(c.HTML, "SUMMIT-PC-02") || !strings.Contains(c.HTML, "The FAILED alarm is still open") {
		t.Error("the HTML part does not list it")
	}

	// Two held alarms are one line; a device listed already keeps its line and gets the alarm beside it.
	c = render(v, nil, key(id, state.StateBlank), key(id, state.StateFailed))
	if s := line(c, "SUMMIT-PC-02"); !strings.Contains(s, "[BLANK]") || !strings.Contains(s, "also FAILED") || !strings.Contains(s, "The BLANK and FAILED alarms are still open") {
		t.Errorf("two alarms:\n%s", s)
	}
	v.Devices[1] = dev(id, custSummit, "SUMMIT-PC-02", state.StateStale, state.SeverityAlarm, time.Hour)
	c = render(v, nil, key(id, state.StateFailed))
	if s := line(c, "SUMMIT-PC-02"); !strings.Contains(s, "[STALE] SUMMIT-PC-02 since") || !strings.Contains(s, "also FAILED") || !strings.Contains(s, "The FAILED alarm is still open") {
		t.Errorf("listed already:\n%s", s)
	}

	// The severity of a line already there never goes down, and one that raises no alarm goes up.
	v.Devices[1] = dev(id, custSummit, "SUMMIT-PC-02", state.StateUnseen, state.SeverityCritical, time.Hour)
	if c = render(v, nil, key(id, state.StateFailed)); !strings.HasSuffix(c.Subject, ": 1 critical, 0 warnings") {
		t.Errorf("critical already: subject %q", c.Subject)
	}
	v.Devices[1] = dev(id, custSummit, "SUMMIT-PC-02", state.StateMissed, state.SeverityNone, time.Hour)
	if c = render(v, nil, key(id, state.StateFailed)); !strings.HasSuffix(c.Subject, ": 0 critical, 1 warning") {
		t.Errorf("a missed run: subject %q", c.Subject)
	}

	// The line names the customer, and a suspended one as such.
	v = greenView(1)
	v.Customers[0].Muted = true
	if s := line(render(v, nil, key(v.Devices[0].ID, state.StateFailed)), "SUMMIT-PC-01"); !strings.Contains(s, "Summit Eye Care (suspended") {
		t.Errorf("suspended customer:\n%s", s)
	}

	// A device the policy leaves out of the digest stays out.
	v = greenView(2)
	v.Devices[0].DigestExcluded = true
	if c = render(v, nil, key(v.Devices[0].ID, state.StateFailed)); strings.Contains(c.Text, "SUMMIT-PC-01") {
		t.Errorf("an excluded device is listed:\n%s", c.Text)
	}
}
