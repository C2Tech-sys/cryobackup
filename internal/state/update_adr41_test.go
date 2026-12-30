package state

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// ADR 0041 decision 6: every update state and reason the agent can report has words, so no page
// or digest ever shows a bare code; the state list is the api's plus the console's "not seen".
func TestUpdateWordsCoverTheWireVocabulary(t *testing.T) {
	apiStates := []api.UpdateState{api.UpdatePending, api.UpdateWaiting, api.UpdateDownloading, api.UpdateVerifying,
		api.UpdateInstalling, api.UpdateUpdated, api.UpdateFailed, api.UpdateRolledBack}
	want := []string{UpdateStateNotSeen}
	for _, s := range apiStates {
		want = append(want, string(s))
	}
	if got := UpdateStates(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("UpdateStates %v, want %v", got, want)
	}
	for _, s := range want {
		if UpdateStateWord(s) == s {
			t.Errorf("state %s has no words", s)
		}
	}
	reasons := []api.UpdateReason{api.UpdateReasonBusy, api.UpdateReasonWindow, api.UpdateReasonBeforeBackup,
		api.UpdateReasonDownloadFailed, api.UpdateReasonSizeMismatch, api.UpdateReasonHashMismatch, api.UpdateReasonUnknownKey,
		api.UpdateReasonSignatureInvalid, api.UpdateReasonManifestInvalid, api.UpdateReasonAuthenticodeInvalid,
		api.UpdateReasonPublisherMismatch, api.UpdateReasonDowngradeRefused, api.UpdateReasonUnsupportedOS, api.UpdateReasonDiskFull,
		api.UpdateReasonInstallFailed, api.UpdateReasonNotConfirmed, api.UpdateReasonInternal}
	for _, r := range reasons {
		if w := UpdateReasonWords(string(r)); w == "" || strings.HasPrefix(w, "reason ") {
			t.Errorf("reason %s has no words: %q", r, w)
		}
	}
	// Each listed reason is one api.UpdateStatus accepts, so the list holds no stale code.
	for code := range updateReasonWords {
		if code == "self_update_off" { // a command result reason, not an update state reason
			continue
		}
		st := api.UpdateFailed
		switch code {
		case "busy", "window", "before_backup":
			st = api.UpdateWaiting
		}
		s := api.UpdateStatus{TargetVersion: "1.2.3", State: st, Reason: api.UpdateReason(code), Since: time.Now(), Attempt: 1}
		if err := s.Validate(); err != nil {
			t.Errorf("reason %s is not on the wire: %v", code, err)
		}
	}
	if got := UpdateReasonWords("self_update_off"); got != "this agent was built without a release key; update it with your RMM" {
		t.Errorf("self_update_off: %q", got)
	}
	if got := UpdateReasonWords("brand_new"); got != "reason brand_new" {
		t.Errorf("unknown reason: %q", got)
	}
	code := 1603
	if got := UpdateReasonWordsExit("install_failed", &code); !strings.HasSuffix(got, "(exit code 1603)") {
		t.Errorf("exit code: %q", got)
	}
	if UpdateStateWord("future_state") != "future_state" {
		t.Error("an unknown state must be shown as it came")
	}
}

// The digest lists every failed or rolled-back update as a warning line, never an alarm: it does
// not change AllClear, and it leaves out the devices the digest leaves out.
func TestDigestListsFailedAndRolledBackUpdates(t *testing.T) {
	dev := func(n int, host, st, reason string) DeviceState {
		return DeviceState{ID: devID(n), CustomerID: custID(1), Hostname: host, Primary: StateOK, CurrentBackup: true,
			Detail: Detail{UpdateState: st, UpdateReason: reason, UpdateTargetVersion: "1.5.0"}}
	}
	v := FleetView{ComputedAt: t0, Complete: true, Customers: []CustomerState{{ID: custID(1), Name: "Fixture Clinic", Status: CustomerOK}},
		Devices: []DeviceState{
			dev(1, "PC-B", UpdateStateFailed, "hash_mismatch"),
			dev(2, "PC-A", UpdateStateRolledBack, "not_confirmed"),
			dev(3, "PC-C", "downloading", ""),
			dev(4, "PC-D", "updated", ""),
			dev(5, "PC-E", "", ""),
		}}
	excluded := dev(6, "PC-F", UpdateStateFailed, "disk_full")
	excluded.DigestExcluded = true
	retired := dev(7, "PC-G", UpdateStateFailed, "disk_full")
	retired.Primary = StateRetired
	v.Devices = append(v.Devices, excluded, retired)
	allClearBefore := v.AllClear()
	d := DigestOf(v, t0)
	if len(d.Updates) != 2 || d.Updates[0].Hostname != "PC-A" || d.Updates[1].Hostname != "PC-B" {
		t.Fatalf("updates %+v", d.Updates)
	}
	if u := d.Updates[0]; u.State != UpdateStateRolledBack || u.Reason != "not_confirmed" || u.Version != "1.5.0" || u.CustomerName != "Fixture Clinic" {
		t.Errorf("rolled back line %+v", u)
	}
	// Failed about the version it runs: its rollback copy is missing (UpdateCopyLost).
	v.Devices[0].Detail.AgentVersion = "1.5.0"
	if by := DigestOf(v, t0); by.Updates[1].CopyLost { // a failed release that was installed by hand later
		t.Errorf("copy lost for %s: %+v", v.Devices[0].Detail.UpdateReason, by.Updates[1])
	}
	v.Devices[0].Detail.UpdateReason = "internal"
	if lost := DigestOf(v, t0); !lost.Updates[1].CopyLost || lost.Updates[0].CopyLost || d.Updates[1].CopyLost {
		t.Errorf("copy lost: %+v (before %+v)", lost.Updates, d.Updates)
	}
	if d.AllClear != allClearBefore || len(d.Lines) != 0 {
		t.Errorf("an update warning changed the exceptions: all clear %v (before %v), lines %+v", d.AllClear, allClearBefore, d.Lines)
	}
	// The engine copies the reported update state onto the device's detail.
	f := baseFacts()
	f.UpdateState, f.UpdateReason, f.UpdateTargetVersion = UpdateStateFailed, "hash_mismatch", "1.5.0"
	w := World{Customers: []CustomerFacts{{ID: f.CustomerID, Name: "Fixture Clinic"}}, Devices: []DeviceFacts{f}}
	got := Evaluate(w, t0)
	if len(got.Devices) != 1 || got.Devices[0].Detail.UpdateState != UpdateStateFailed || got.Devices[0].Detail.UpdateReason != "hash_mismatch" ||
		got.Devices[0].Detail.UpdateTargetVersion != "1.5.0" {
		b, _ := json.Marshal(got.Devices)
		t.Errorf("detail not copied: %s", b)
	}
}

// C16b says a failed release-check run with its class; a failed run outranks a rejected file.
func TestC16bFailedReleaseCheck(t *testing.T) {
	runProbeCases(t, []probeCase{
		{name: "C16b_newest_release_check_failed", mod: func(p *ProbeFacts, _ *World) { p.Release.FailedClass = "io" },
			want: []string{"C16b/alarm"}, contains: "the newest release-check failed (io)"},
		{name: "C16b_failed_run_outranks_a_rejected_file", mod: func(p *ProbeFacts, _ *World) { p.Release.FailedClass, p.Release.Rejected = "io", true },
			want: []string{"C16b/alarm"}, contains: "failed (io)"},
		{name: "C16b_stale_release_check", mod: func(p *ProbeFacts, _ *World) { p.Release.CheckedAt = ago(46 * time.Minute) },
			want: []string{"C16b/alarm"}, contains: "release-check has not run for 46 min"},
		{name: "C16_fresh_release_check_is_quiet", mod: func(p *ProbeFacts, _ *World) { p.Release.CheckedAt = ago(10 * time.Minute) }},
	})
}
