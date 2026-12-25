package state

import (
	"slices"
	"testing"
)

// ADR 0042: the time the block was cleared changes no state; it only reaches the notifier.
func TestBlockedClearedAtIsCarriedAndChangesNothing(t *testing.T) {
	f := baseFacts()
	f.BackupsBlockedClearedAt = ago(5 * 60 * 1e9)
	got := Classify(f, t0)
	if got.Primary != StateOK || got.Reason != "" || !got.Detail.BackupsClearedAt.Equal(t0.Add(-5*60*1e9)) {
		t.Fatalf("%s %q cleared at %v", got.Primary, got.Reason, got.Detail.BackupsClearedAt)
	}
	if got = Classify(baseFacts(), t0); !got.Detail.BackupsClearedAt.IsZero() {
		t.Errorf("never blocked: cleared at %v", got.Detail.BackupsClearedAt)
	}
}

// BLANK with blocked backups is since the earliest of the block, a failed attempt and a passed
// first-backup deadline.
func TestBlockedBlankIsSinceTheEarliest(t *testing.T) {
	t.Run("a failed attempt before the block", func(t *testing.T) {
		f := blockedFacts("journal") // blocked 3 h ago
		newlyEnrolled(&f, 10*hour)   // the deadline is still ahead
		f.LastBackup = failedRun(5*hour, "internal")
		got := Classify(f, t0)
		if got.Primary != StateBlank || !got.Since.Equal(t0.Add(-5*hour)) {
			t.Fatalf("%s since %v, want the failed attempt", got.Primary, got.Since)
		}
	})
	t.Run("a deadline passed before the block", func(t *testing.T) {
		f := blockedFacts("journal")
		graceExpired(&f) // passed 7 days ago
		got := Classify(f, t0)
		if !slices.Equal(got.Flags, []State{StateBlank, StateFailed}) || !got.Since.Equal(t0.Add(-7*day)) {
			t.Fatalf("flags %v since %v, want the deadline", got.Flags, got.Since)
		}
	})
}
