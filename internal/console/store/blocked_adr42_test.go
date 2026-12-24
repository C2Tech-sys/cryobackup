package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0042: the heartbeat's backups_blocked is kept in device_presence with the time the value was
// first received, which later heartbeats with the same value do not move; a heartbeat without it
// clears both. The facts loader carries both to the engine.
func TestPresenceKeepsAndClearsBackupsBlocked(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	s, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "c.db"), Clock: clk.Now})
	ok(t, err)
	t.Cleanup(func() { _ = s.Close() })
	ok(t, LoadFixtures(ctx, s, clk.Now()))
	l := must[Listing[Device]](t)(s.ListDevices(ctx, ScopeAll(), ListDevicesOptions{Search: "DR-OFFICE-PC"}))
	dev := l.Items[0].ID

	beat := func(value string) (Presence, state.DeviceFacts) {
		t.Helper()
		clk.Advance(time.Minute)
		ok(t, s.AgentUpsertPresence(ctx, dev, Presence{ServiceState: "idle", BackupsBlocked: value}))
		return must[Presence](t)(s.GetPresence(ctx, ScopeAll(), dev)), must[state.DeviceFacts](t)(s.LoadDeviceFacts(ctx, ScopeAll(), dev))
	}
	check := func(step, value string, since time.Time, p Presence, f state.DeviceFacts) {
		t.Helper()
		var ms state.Millis
		if !since.IsZero() {
			ms = state.Millis(since.UnixMilli())
		}
		if p.BackupsBlocked != value || !p.BackupsBlockedSince.Equal(since) || f.BackupsBlocked != value || f.BackupsBlockedSince != ms || !f.Complete {
			t.Fatalf("%s: presence %q %v, facts %q %d (complete %v); want %q %v", step, p.BackupsBlocked, p.BackupsBlockedSince, f.BackupsBlocked, f.BackupsBlockedSince, f.Complete, value, since)
		}
	}

	p, f := beat("")
	check("no block", "", time.Time{}, p, f)
	p, f = beat("journal")
	first := clk.Now()
	check("first", "journal", first, p, f)
	p, f = beat("journal")
	check("repeat", "journal", first, p, f)
	p, f = beat("restic")
	changed := clk.Now()
	check("another value", "restic", changed, p, f)
	p, f = beat("something_new")
	check("unknown value", "something_new", clk.Now(), p, f)
	p, f = beat("")
	check("cleared", "", time.Time{}, p, f)
	p, f = beat("restic")
	check("blocked again", "restic", clk.Now(), p, f)
}
