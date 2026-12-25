package state

import (
	"slices"
	"strings"
	"testing"
)

// ADR 0042: a device whose agent says every scheduled backup is held is FAILED, whatever its runs
// say, until a heartbeat without the reason.

// blockedValues are the reasons an agent can send today, and one this console does not know.
var blockedValues = []string{"journal", "state_dir", "restic", "repo_key", "something_new"}

func blockedFacts(value string) DeviceFacts {
	f := baseFacts()
	f.BackupsBlocked, f.BackupsBlockedSince = value, ago(3*hour)
	return f
}

func TestBlockedBackupsAreFailedEvenAfterASuccess(t *testing.T) {
	for _, v := range blockedValues {
		t.Run(v, func(t *testing.T) {
			got := Classify(blockedFacts(v), t0)
			expectation{primary: StateFailed, flags: []State{StateFailed}, alarm: "critical", reason: ReasonAgentBlocked}.verify(t, got)
			if got.Detail.BackupsBlocked != v || !got.Since.Equal(t0.Add(-3*hour)) {
				t.Errorf("value %q since %v, want %q since the block was first seen", got.Detail.BackupsBlocked, got.Since, v)
			}
		})
	}
	// Nothing blocked: the same device is OK and the reason is empty.
	got := Classify(blockedFacts(""), t0)
	if got.Primary != StateOK || got.Reason != "" || got.Detail.BackupsBlocked != "" {
		t.Fatalf("an unblocked device: %s %q %q", got.Primary, got.Reason, got.Detail.BackupsBlocked)
	}
}

func TestBlockedAndAFailedRunAreOneFailedSinceTheEarlier(t *testing.T) {
	f := blockedFacts("journal")
	f.LastSuccess, f.LastBackup, f.ConsecutiveFailures = ago(10*hour), failedRun(5*hour, "internal"), 1
	got := Classify(f, t0)
	if !slices.Equal(got.Flags, []State{StateFailed}) || got.Reason != ReasonAgentBlocked || !got.Since.Equal(t0.Add(-5*hour)) {
		t.Fatalf("failed run first: flags %v reason %q since %v", got.Flags, got.Reason, got.Since)
	}
	f.LastBackup = failedRun(1*hour, "internal") // a "Back up now" that failed while blocked
	got = Classify(f, t0)
	if !slices.Equal(got.Flags, []State{StateFailed}) || !got.Since.Equal(t0.Add(-3*hour)) {
		t.Fatalf("block first: flags %v since %v", got.Flags, got.Since)
	}
}

func TestBlockedEndsPendingFirstLikeAHardFailure(t *testing.T) {
	f := blockedFacts("repo_key")
	newlyEnrolled(&f, 5*hour)
	f.LastSeen = ago(30 * 1e9)
	got := Classify(f, t0)
	expectation{primary: StateBlank, flags: []State{StateBlank, StateFailed}, alarm: "critical", reason: ReasonAgentBlocked}.verify(t, got)
	if !got.Since.Equal(t0.Add(-3 * hour)) {
		t.Errorf("since %v, want the time the block was first seen (the grace is still running)", got.Since)
	}
	if got.Detail.BackupsBlocked != "repo_key" {
		t.Errorf("detail value %q", got.Detail.BackupsBlocked)
	}
	f.BackupsBlocked, f.BackupsBlockedSince = "", 0
	if got = Classify(f, t0); got.Primary != StatePendingFirst {
		t.Errorf("cleared inside the grace: %s, want PENDING_FIRST", got.Primary)
	}
	graceExpired(&f)
	f.BackupsBlocked, f.BackupsBlockedSince = "restic", ago(3*hour)
	got = Classify(f, t0)
	expectation{primary: StateBlank, flags: []State{StateBlank, StateFailed}, alarm: "critical", reason: ReasonAgentBlocked}.verify(t, got)
}

func TestBlockedIsSuppressedByPauseAndRetire(t *testing.T) {
	f := blockedFacts("journal")
	f.PausedAt = ago(hour)
	got := Classify(f, t0)
	expectation{primary: StatePaused, flags: []State{StatePaused}, alarm: "none"}.verify(t, got)
	if got.Reason != "" || got.Detail.BackupsBlocked != "" {
		t.Errorf("paused: reason %q value %q", got.Reason, got.Detail.BackupsBlocked)
	}
	f.PausedUntil = ago(10 * 60 * 1e9) // the pause is over: the block alarms at once
	if got = Classify(f, t0); got.Primary != StateFailed || got.Alarm != SeverityCritical {
		t.Errorf("after the pause: %s %s", got.Primary, got.Alarm)
	}
	f = blockedFacts("journal")
	f.RetiredAt = ago(hour)
	got = Classify(f, t0)
	expectation{primary: StateRetired, flags: []State{StateRetired}, alarm: "none"}.verify(t, got)
	if got.Detail.BackupsBlocked != "" {
		t.Errorf("retired: value %q", got.Detail.BackupsBlocked)
	}
}

// A silent device keeps its last known value; FAILED (row 8) is before UNSEEN (row 10).
func TestBlockedAndSilentKeepsTheReason(t *testing.T) {
	f := blockedFacts("state_dir")
	f.LastSeen, f.LastSuccess, f.LastBackup = ago(8*day), ago(8*day), successRun(8*day)
	f.BackupsBlockedSince = ago(9 * day)
	got := Classify(f, t0)
	expectation{primary: StateFailed, flags: []State{StateFailed, StateUnseen, StateStale}, alarm: "critical", reason: ReasonAgentBlocked}.verify(t, got)
	if got.Detail.BackupsBlocked != "state_dir" || !got.Since.Equal(t0.Add(-9*day)) {
		t.Errorf("value %q since %v", got.Detail.BackupsBlocked, got.Since)
	}
}

func TestBlockedDoesNotOverrideIncompleteFactsAndAGarbledSinceStaysFailed(t *testing.T) {
	f := blockedFacts("journal")
	f.Complete = false
	if got := Classify(f, t0); got.Primary != StateUnknown {
		t.Errorf("incomplete facts: %s", got.Primary)
	}
	f = blockedFacts("journal")
	f.BackupsBlockedSince = 5 // seconds-epoch nonsense
	got := Classify(f, t0)
	if got.Primary != StateFailed || !got.Since.IsZero() || !slices.Contains(got.Detail.GarbledFields, "backups_blocked_since") {
		t.Errorf("garbled since: %s %v %v", got.Primary, got.Since, got.Detail.GarbledFields)
	}
}

func TestBlockedIsInTheDigestWithItsValue(t *testing.T) {
	d := Classify(blockedFacts("restic"), t0)
	v := FleetView{Devices: []DeviceState{d}, Customers: []CustomerState{{ID: custID(1), Name: "Example"}}, ComputedAt: t0, Complete: true}
	got := DigestOf(v, t0)
	if len(got.Lines) != 1 || got.Lines[0].Kind != DigestFailed || got.Lines[0].BackupsBlocked != "restic" {
		t.Fatalf("lines %+v", got.Lines)
	}
}

// One line per value, saying what is wrong and what to do; an unknown value has generic text.
func TestBackupsBlockedWords(t *testing.T) {
	seen := map[string]bool{}
	for _, v := range blockedValues {
		w, short := BackupsBlockedWords(v), BackupsBlockedShort(v)
		if w == "" || short == "" || seen[w] || seen[short] || strings.ContainsAny(w+short, "\r\n\\") {
			t.Errorf("%s: words %q short %q must be distinct single lines without a path", v, w, short)
		}
		seen[w], seen[short] = true, true
		if !strings.Contains(w, "No scheduled backup starts") {
			t.Errorf("%s: %q does not say backups are held", v, w)
		}
		if !strings.Contains(w, "On the device") {
			t.Errorf("%s: %q does not say what to do on the device", v, w)
		}
	}
	if BackupsBlockedWords("another_new_one") != BackupsBlockedWords("something_new") || BackupsBlockedShort("another_new_one") != BackupsBlockedShort("something_new") {
		t.Error("every unknown value must read alike")
	}
	if BackupsBlockedWords("") != "" || BackupsBlockedShort("") != "" {
		t.Error("an empty value has no words")
	}
}
