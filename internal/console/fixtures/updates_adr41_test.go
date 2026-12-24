package fixtures

import (
	"context"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// The update world changes no device's primary state (the fleet board reads as before), shows a
// device in every update state, and holds one stable, one pilot and one withdrawn release, one
// blocked rollback and one held pin.
func TestSeedUpdatesKeepsTheBoardAndCoversEveryState(t *testing.T) {
	ctx := context.Background()
	now := Now()
	st, err := store.OpenMemory(ctx, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := store.LoadFixtures(ctx, st, now); err != nil {
		t.Fatal(err)
	}
	if err := SeedUpdates(ctx, st, now); err != nil {
		t.Fatal(err)
	}
	w, err := st.LoadWorld(ctx, store.ScopeAll(), store.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	v := state.Evaluate(w, now)
	primary := map[string]state.State{}
	byHost := map[string]string{}
	for _, d := range v.Devices {
		primary[d.Hostname] = d.Primary
		byHost[d.Hostname] = d.ID
	}
	for _, x := range store.FixtureExpectations() {
		if primary[x.Host] != x.Primary {
			t.Errorf("%s: primary %s, want %s (the update world must not change the board)", x.Host, primary[x.Host], x.Primary)
		}
	}
	seen := map[string]bool{}
	for _, d := range v.Devices {
		if d.Primary == state.StateRetired {
			continue
		}
		info, err := st.DeviceUpdateStatus(ctx, store.ScopeAll(), d.ID)
		if err != nil {
			t.Fatal(err)
		}
		seen[info.Status.State] = true
		switch d.Hostname {
		case "TECH-BENCH-07":
			if len(info.Blocks) != 1 || info.Blocks[0].Version != ReleasePilot || info.Target != ReleaseStable {
				t.Errorf("rolled back device %+v", info)
			}
		case "KIOSK-WAIT-01":
			if info.Held != store.HeldPinWithdrawn || info.Target != "" {
				t.Errorf("held device %+v", info)
			}
		case "FRONTDESK-01":
			if info.Ring != "pilot" || info.Target != ReleasePilot {
				t.Errorf("pilot device %+v", info)
			}
		}
	}
	for _, s := range state.UpdateStates() {
		if !seen[s] {
			t.Errorf("no fixture device in update state %s", s)
		}
	}
	rels, err := st.ListReleases(ctx, store.ScopeAll())
	if err != nil {
		t.Fatal(err)
	}
	var stable, pilot, withdrawn int
	for _, r := range rels {
		switch {
		case r.Withdrawn():
			withdrawn++
		case r.Channel == store.ReleaseChannelStable:
			stable++
		default:
			pilot++
		}
	}
	if stable != 1 || pilot != 1 || withdrawn != 1 {
		t.Errorf("releases: %d stable, %d pilot, %d withdrawn", stable, pilot, withdrawn)
	}
	scan, err := ReleaseScan()
	if err != nil || len(scan) != 1 || scan[0].Accepted() || scan[0].File != ReleaseRejectedFile {
		t.Errorf("fixture directory %+v %v", scan, err)
	}
}
