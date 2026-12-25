package notify

import (
	"slices"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0042: which open episodes the gap rule holds, and that it opens nothing.
func TestBlockedGapHoldsOnlyWhatTheBlockRaised(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	device := func(id string, primary state.State, clearedAgo time.Duration, flags ...state.State) state.DeviceState {
		d := state.DeviceState{ID: id, Primary: primary, Flags: append([]state.State{primary}, flags...), AlarmFlags: flags}
		d.Detail.BackupsClearedAt = now.Add(-clearedAgo)
		return d
	}
	never := device("never", state.StateOK, 0)
	never.Detail.BackupsClearedAt = time.Time{}
	const failed, blank, outdated, stale, unseen = state.StateFailed, state.StateBlank, state.StateOutdated, state.StateStale, state.StateUnseen
	const escrow = state.StateEscrowUnverified
	for _, c := range []struct {
		name string
		d    state.DeviceState
		open []state.State
		want []state.State // held
	}{
		{"just cleared", device("d", state.StateOK, 0), []state.State{failed, stale, escrow, outdated}, []state.State{failed}},
		{"almost due", device("d", state.StateOK, blockedClearHold-time.Millisecond), []state.State{failed}, []state.State{failed}},
		{"due", device("d", state.StateOK, blockedClearHold), []state.State{failed}, nil},
		{"the clock was set back a little", device("d", state.StateOK, -clearSkew), []state.State{failed}, []state.State{failed}},
		{"clear time in the future", device("d", state.StatePendingFirst, -clearSkew-time.Millisecond), []state.State{failed, blank}, nil},
		{"paused", device("d", state.StatePaused, time.Minute), []state.State{failed, blank}, nil},
		{"retired", device("d", state.StateRetired, time.Minute), []state.State{failed, blank}, nil},
		{"never blocked", never, []state.State{failed}, nil},
		{"no open episode", device("d", state.StatePendingFirst, 0), nil, nil},
		{"inside the grace again", device("d", state.StatePendingFirst, time.Minute), []state.State{blank, failed, outdated, unseen, stale},
			[]state.State{blank, failed, outdated}},
		{"the grace is over", device("d", blank, time.Minute, blank), []state.State{blank, failed, outdated}, []state.State{failed}},
		{"still FAILED", device("d", failed, time.Minute, failed), []state.State{failed}, nil},
		{"the first backup came in", device("d", state.StateOK, time.Minute), []state.State{blank, failed, outdated}, nil},
	} {
		var open []store.Episode
		for _, a := range c.open {
			open = append(open, store.Episode{SubjectType: store.EpisodeDevice, SubjectID: "d", AlarmType: string(a)})
		}
		v := state.FleetView{Devices: []state.DeviceState{c.d}}
		held := heldByGap(v, open, now)
		var got []state.State
		for _, k := range held {
			got = append(got, state.State(k.AlarmType))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: held %v, want %v", c.name, got, c.want)
			continue
		}
		// The sync keeps the held episodes beside the alarms the view flags, and nothing else.
		keys, err := episodeKeys(v, open, held)
		if err != nil {
			t.Fatal(err)
		}
		var kept []state.State
		for _, k := range keys {
			kept = append(kept, state.State(k.AlarmType))
		}
		var flagged []state.State
		if c.d.Primary != state.StateRetired {
			for _, f := range c.d.AlarmFlags {
				if class, _ := classOf(f); class != classNoEpisode {
					flagged = append(flagged, f)
				}
			}
		}
		if w := append(flagged, c.want...); !slices.Equal(kept, w) {
			t.Errorf("%s: keys %v, want %v", c.name, kept, w)
		}
	}
}
