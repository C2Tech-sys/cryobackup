package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/uplink"
)

type offlineRow struct {
	start, end      int64
	uptime, console sql.NullInt64
}

func offlineRows(t *testing.T, w *world, deviceID string) []offlineRow {
	t.Helper()
	var out []offlineRow
	ok(t, w.s.Read(w.ctx, func(tx *Tx) error {
		var err error
		out, err = collect(tx, `SELECT started_at, ended_at, agent_uptime_s, console_started_at FROM offline_periods WHERE device_id = ? ORDER BY started_at`,
			[]any{deviceID}, func(sc scanner) (r offlineRow, err error) {
				err = sc.Scan(&r.start, &r.end, &r.uptime, &r.console)
				return r, err
			})
		return err
	}))
	return out
}

// ADR 0039: the first heartbeat after ten minutes of silence keeps the silence; a shorter one, and a
// device's very first heartbeat, keep nothing.
func TestOfflinePeriodIsKeptByTheHeartbeatThatEndsIt(t *testing.T) {
	w := seed(t)
	w.heartbeat(w.devA.ID)
	w.clk.Advance(offlineAfter - time.Millisecond)
	w.heartbeat(w.devA.ID)
	if got := offlineRows(t, w, w.devA.ID); len(got) != 0 {
		t.Fatalf("a first heartbeat and a silence under the limit kept %+v", got)
	}

	start := w.clk.Now()
	w.clk.Advance(offlineAfter)
	w.heartbeat(w.devA.ID) // reports no uptime
	mid := w.clk.Now()
	w.clk.Advance(73 * time.Hour)
	up := int64(264401)
	ok(t, w.s.AgentUpsertPresence(w.ctx, w.devA.ID, Presence{ReceivedAt: w.clk.Now(), ServiceState: "idle", UptimeS: &up}))
	w.clk.Advance(time.Minute)
	w.heartbeat(w.devA.ID)

	got := offlineRows(t, w, w.devA.ID)
	if len(got) != 2 {
		t.Fatalf("%d periods, want 2: %+v", len(got), got)
	}
	if r := got[0]; r.start != msOf(start) || r.end != msOf(mid) || r.uptime.Valid || r.console.Valid {
		t.Errorf("first period = %+v, want %d to %d, no uptime, no console start", r, msOf(start), msOf(mid))
	}
	if r := got[1]; r.start != msOf(mid) || r.end != msOf(mid.Add(73*time.Hour)) || r.uptime.Int64 != up || r.console.Valid {
		t.Errorf("second period = %+v, want 73 h from %d with uptime %d", r, msOf(mid), up)
	}
	if other := offlineRows(t, w, w.devB.ID); len(other) != 0 {
		t.Errorf("another device got %+v", other)
	}

	// The reason the table exists: the ring is trimmed, the periods stay.
	must[int64](t)(w.s.TrimHeartbeats(w.ctx, w.clk.Now().Add(time.Hour), 0))
	if after := offlineRows(t, w, w.devA.ID); len(after) != 2 {
		t.Errorf("%d periods after the ring was trimmed, want 2", len(after))
	}
}

// A silence in which the console itself started is marked: it may be the console's own.
func TestOfflinePeriodSaysWhenTheConsoleStartedInsideIt(t *testing.T) {
	w := seed(t)
	w.heartbeat(w.devA.ID)
	w.clk.Advance(20 * time.Minute)
	restarted := w.clk.Now()
	s2, err := Open(context.Background(), Options{Path: w.s.path, Clock: w.clk.Now})
	ok(t, err)
	defer s2.Close()
	beat := func() {
		ok(t, s2.AgentUpsertPresence(w.ctx, w.devA.ID, Presence{ReceivedAt: w.clk.Now(), ServiceState: "idle"}))
	}
	w.clk.Advance(2 * time.Minute)
	beat()
	w.clk.Advance(time.Hour) // a later silence of the same console process
	beat()
	got := offlineRows(t, w, w.devA.ID)
	if len(got) != 2 || got[0].console.Int64 != msOf(restarted) || got[1].console.Valid {
		t.Fatalf("periods = %+v, want the console start %d on the first only", got, msOf(restarted))
	}
}

// A server clock that was set back must not refuse the heartbeat, nor invent a period.
func TestOfflinePeriodIgnoresAClockSetBack(t *testing.T) {
	w := seed(t)
	w.heartbeat(w.devA.ID)
	ok(t, w.s.AgentUpsertPresence(w.ctx, w.devA.ID, Presence{ReceivedAt: w.clk.Now().Add(-time.Hour), ServiceState: "idle"}))
	if got := offlineRows(t, w, w.devA.ID); len(got) != 0 {
		t.Fatalf("a clock set back kept %+v", got)
	}
}

// The limit stands on the agent's own timing: a running agent that can reach the console is heard sooner.
func TestOfflineAfterIsLongerThanAHealthyAgentIsEverSilent(t *testing.T) {
	if healthy := uplink.BackoffMax + 70*time.Second; offlineAfter <= healthy {
		t.Fatalf("offlineAfter = %v, a healthy agent can be silent for %v", offlineAfter, healthy)
	}
}
