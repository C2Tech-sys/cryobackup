package notify

import (
	"html"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0042: the FAILED a blocked device raises goes through the existing alarm mail path: one alert,
// no second one when a failed run and the block stand together, one recovery when both have ended.
func TestNotifyBlockedBackupsMailOnceAndRecover(t *testing.T) {
	w := newWorld(t)
	id := w.site("Summit Eye Care", 1)[0]
	w.recipient("ops@example.test", true, true)

	blocked, failed := "", false
	pass := func() PassResult {
		t.Helper()
		w.clk.Advance(time.Minute)
		now := w.clk.Now()
		at := func(d time.Duration) state.Millis { return state.Millis(now.Add(-d).UnixMilli()) }
		f := state.DeviceFacts{ID: id, CustomerID: w.devCust[id], Hostname: w.host[id], Complete: true, Thresholds: state.DefaultThresholds(),
			EnrolledAt: at(30 * 24 * time.Hour), EnrollConfirmedAt: at(30 * 24 * time.Hour), LastSeen: at(30 * time.Second), LastSuccess: at(2 * time.Hour),
			LastBackup: &state.RunFacts{Outcome: "success", FinishedAt: at(2 * time.Hour), CountsKnown: true},
			Escrow:     &state.EscrowFacts{Custody: "escrowed", CreatedAt: at(30 * 24 * time.Hour), VerifiedAt: at(24 * time.Hour)}}
		if failed {
			f.LastBackup = &state.RunFacts{Outcome: "failed", FinishedAt: at(time.Minute), ErrorClass: "internal", CountsKnown: true}
		}
		if blocked != "" {
			f.BackupsBlocked, f.BackupsBlockedSince = blocked, at(10*time.Minute)
		}
		v := state.FleetView{ComputedAt: now, Complete: true, Devices: []state.DeviceState{state.Classify(f, now)},
			Customers: []state.CustomerState{{ID: w.devCust[id], Name: "Summit Eye Care"}}}
		res, err := w.n.Pass(w.ctx, v)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if res := pass(); res.Messages != 0 {
		t.Fatalf("a healthy device mailed: %+v", res)
	}
	blocked = "journal"
	if res := pass(); res.Alerted != 1 || res.Sent != 1 {
		t.Fatalf("the block: %+v", res)
	}
	sent := w.fake.Sent()
	if len(sent) != 1 || !strings.Contains(sent[0].Text, "[FAILED] "+w.host[id]) {
		t.Fatalf("alert: %+v", sent)
	}
	for _, step := range []struct {
		blocked string
		failed  bool
	}{{"journal", true}, {"restic", true}, {"", true}, {"journal", true}, {"journal", false}} {
		blocked, failed = step.blocked, step.failed
		if res := pass(); res.Messages != 0 || len(res.Sync.Opened) != 0 || len(res.Sync.Closed) != 0 {
			t.Fatalf("%+v: a second mail or episode: %+v", step, res)
		}
	}
	blocked = ""
	if res := pass(); res.Recovered != 1 || res.Sent != 1 {
		t.Fatalf("cleared: %+v", res)
	}
	if sent = w.fake.Sent(); len(sent) != 2 || sent[1].Kind != "recovery" {
		t.Fatalf("messages: %d", len(sent))
	}
	w.noLeaks()
}

// The digest names the block under Critical with what is wrong and what to do, in both parts.
func TestDigestSaysWhyBackupsAreBlocked(t *testing.T) {
	const devID = "01DEVBLOCKED00000000000001"
	for _, value := range []string{"journal", "state_dir", "restic", "repo_key", "something_new"} {
		v := greenView(2)
		d := dev(devID, custSummit, "SUMMIT-LAB-04", state.StateFailed, state.SeverityCritical, 3*time.Hour)
		d.Detail.BackupsBlocked, d.Reason = value, state.ReasonAgentBlocked
		v.Devices = append(v.Devices, d)
		c, err := RenderDigest(v, nil, Options{Loc: cst})
		if err != nil {
			t.Fatal(err)
		}
		why := state.BackupsBlockedWords(value)
		if why == "" {
			t.Fatalf("%s: no words", value)
		}
		ic, iw := strings.Index(c.Text, "\nCritical\n"), strings.Index(c.Text, "\nWarnings\n")
		if ic < 0 || iw < ic || !strings.Contains(c.Text[ic:iw], "[FAILED] SUMMIT-LAB-04") || !strings.Contains(c.Text[ic:iw], "\n        "+why+"\n") {
			t.Fatalf("%s: the Critical section does not say why:\n%s", value, c.Text)
		}
		if strings.Count(c.HTML, html.EscapeString(why)) != 1 {
			t.Fatalf("%s: the HTML part does not say why once", value)
		}
	}
}
