package notify

import (
	"slices"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0042: which devices' FAILED episode the gap rule holds, and that it holds nothing else and
// opens nothing.
func TestBlockedGapHoldsOnlyAnOpenFailedEpisode(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	device := func(id string, primary state.State, clearedAgo time.Duration, flags ...state.State) state.DeviceState {
		d := state.DeviceState{ID: id, Primary: primary, Flags: []state.State{primary}, AlarmFlags: flags}
		d.Detail.BackupsClearedAt = now.Add(-clearedAgo)
		return d
	}
	v := state.FleetView{Devices: []state.DeviceState{
		device("just", state.StateOK, 0),
		device("almost", state.StateOK, blockedClearHold-time.Millisecond),
		device("due", state.StateOK, blockedClearHold),
		device("future", state.StateOK, -time.Millisecond),
		device("paused", state.StatePaused, time.Minute),
		device("retired", state.StateRetired, time.Minute),
		device("unseen", state.StateUnseen, time.Minute, state.StateUnseen),
		device("still", state.StateFailed, time.Minute, state.StateFailed),
		{ID: "never", Primary: state.StateOK},
	}}
	held := heldFailed(v, now)
	want := []string{"just", "almost", "unseen"}
	for _, d := range v.Devices {
		if held[d.ID] != slices.Contains(want, d.ID) {
			t.Errorf("%s: held %v", d.ID, held[d.ID])
		}
	}
	var open []store.Episode
	for _, alarm := range []state.State{state.StateFailed, state.StateStale, state.StateBlank} {
		open = append(open, store.Episode{SubjectType: store.EpisodeDevice, SubjectID: "just", AlarmType: string(alarm)})
	}
	keys, err := episodeKeys(v, open, held)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, k := range keys {
		got = append(got, k.SubjectID+" "+k.AlarmType)
	}
	// "almost" is held but has no open episode: the rule opens none.
	if w := []string{"just FAILED", "unseen UNSEEN", "still FAILED"}; !slices.Equal(got, w) {
		t.Errorf("keys %q, want %q", got, w)
	}
}
