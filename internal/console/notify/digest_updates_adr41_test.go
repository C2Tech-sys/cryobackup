package notify

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0041 decision 6: a failed or rolled-back agent update is one warning line of the daily
// digest, in the text and the HTML part, with the version and the reason in words; a rollback adds
// that it waits for Retry update. It is said in the headline and the subject and keeps an otherwise
// green day from reading green, but it is not an alarm.
func TestDigestListsAgentUpdateWarnings(t *testing.T) {
	v := greenView(3)
	v.Devices[0].Detail.UpdateState, v.Devices[0].Detail.UpdateReason, v.Devices[0].Detail.UpdateTargetVersion = "failed", "hash_mismatch", "1.5.0"
	v.Devices[1].Detail.UpdateState, v.Devices[1].Detail.UpdateReason, v.Devices[1].Detail.UpdateTargetVersion = "rolled_back", "not_confirmed", "1.5.0"
	v.Devices[2].Detail.UpdateState, v.Devices[2].Detail.UpdateTargetVersion = "downloading", "1.5.0"
	c, err := RenderDigest(v, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	failed := "[UPDATE FAILED] SUMMIT-PC-01: the update to 1.5.0 failed: the downloaded MSI is not the file that was signed (its SHA-256 differs)."
	rolled := "[ROLLED BACK] SUMMIT-PC-02: the update to 1.5.0 was rolled back: the new version never checked in, so it was removed and the previous version reinstalled. It is not offered to this device again until Retry update is pressed on the device page (shown there if already pressed)."
	for _, want := range []string{"\nAgent updates\n  Summit Eye Care\n", failed, rolled, "Agent updates: 2 need attention.",
		"3 of 3 devices backed up. 2 agent updates need attention."} {
		if !strings.Contains(c.Text, want) {
			t.Errorf("text part lacks %q:\n%s", want, c.Text)
		}
	}
	// Failed about the version the device runs is a missing rollback copy, not a failed install.
	v.Devices[0].Detail.AgentVersion, v.Devices[0].Detail.UpdateReason = "1.5.0", "internal"
	lost, err := RenderDigest(v, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "[CANNOT UPDATE] SUMMIT-PC-01: 1.5.0 runs, but its rollback copy (the signed MSI) is missing on the device, so it cannot take another update; run the RMM installer once on it."; !strings.Contains(lost.Text, want) || strings.Contains(lost.Text, "UPDATE FAILED") {
		t.Errorf("text part lacks %q:\n%s", want, lost.Text)
	}
	// The digest has no evidence of a retry, so the rolled-back line is the same true sentence for a
	// device pinned to the blocked release (its expected version is the pin), one that follows its
	// ring (expected is another release), and one whose block a retry cleared (expected is the
	// rolled-back release again): it never claims a retry, and never says none was pressed.
	for _, expected := range []string{"1.5.0", "1.4.2", ""} {
		v.Devices[1].Detail.ExpectedVersion = expected
		r, err := RenderDigest(v, nil, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(r.Text, rolled) || strings.Contains(r.Text, "Retry requested") || strings.Contains(r.Text, "Not retried") {
			t.Errorf("expected version %q: the rolled-back line is not the true one:\n%s", expected, r.Text)
		}
	}
	if strings.Contains(c.Text, "SUMMIT-PC-03:") {
		t.Errorf("an update in progress is listed:\n%s", c.Text)
	}
	// Like a MISSED device (ADR 0040), a warning without an alarm keeps "all clear" out of the subject.
	if !strings.HasSuffix(c.Subject, ": 3 of 3 devices backed up, 2 agent update warnings") || strings.Contains(strings.ToLower(c.Subject), "all clear") {
		t.Errorf("subject %q", c.Subject)
	}
	for _, want := range []string{"Agent updates", "UPDATE FAILED", "ROLLED BACK", "the update to 1.5.0 failed: the downloaded MSI",
		"It is not offered to this device again until Retry update is pressed on the device page (shown there if already pressed).", "SUMMIT-PC-02"} {
		if !strings.Contains(c.HTML, want) {
			t.Errorf("HTML part lacks %q", want)
		}
	}
	// A day with no failed or rolled-back update has no such section (the goldens hold the rest).
	g, err := RenderDigest(greenView(3), nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Warning, not green: the headline strip leaves the success colour, which the green day's has.
	success := string(tok("success"))
	if strings.Count(c.HTML, success) >= strings.Count(g.HTML, success) {
		t.Error("the HTML headline stays green with update warnings listed")
	}
	if strings.Contains(g.Text, "Agent updates") || strings.Contains(g.HTML, "Agent updates") || strings.Contains(g.Subject, "agent update") {
		t.Error("a day without update warnings names agent updates")
	}
}

// The fixture update world through the real evaluator: its failed and rolled-back devices reach
// the digest, and with the free text seeded the digest still carries no path or patient text.
func TestDigestOfTheUpdateWorldCarriesNoPath(t *testing.T) {
	ctx := context.Background()
	now := fixtures.Now()
	st, err := store.OpenMemory(ctx, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := store.LoadFixtures(ctx, st, now); err != nil {
		t.Fatal(err)
	}
	if err := fixtures.SeedUpdates(ctx, st, now); err != nil {
		t.Fatal(err)
	}
	seedFreeText(t, st)
	ev := &health.Evaluator{Store: st, Clock: func() time.Time { return now }, MasterLoaded: func() bool { return true }}
	f, err := ev.Alarms(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d := state.DigestOf(f.View, now)
	var hosts []string
	for _, u := range d.Updates {
		hosts = append(hosts, u.Hostname+"/"+u.State)
	}
	if strings.Join(hosts, ",") != "FRONTDESK-01/failed,TECH-BENCH-07/rolled_back" {
		t.Fatalf("update warnings %v", hosts)
	}
	c, err := RenderDigest(f.View, nil, Options{ConsoleURL: "https://console.example.test/"})
	if err != nil {
		t.Fatal(err)
	}
	all := c.Subject + "\n" + c.Text + "\n" + c.HTML
	if !strings.Contains(c.Text, "[ROLLED BACK] TECH-BENCH-07") || !strings.Contains(c.Text, "[UPDATE FAILED] FRONTDESK-01") {
		t.Fatalf("digest text:\n%s", c.Text)
	}
	for _, s := range leakSeeds {
		if strings.Contains(all, s.marker) {
			t.Errorf("the digest carries the seeded text %q", s.marker)
		}
	}
	for _, frag := range []string{`C:\`, `\\fileserver`, `/home/`, `.pdf`, `.dcm`, `.xlsx`, `Patients`, `DOB`, `MRN`} {
		if strings.Contains(all, frag) {
			t.Errorf("the digest carries %q", frag)
		}
	}
}
