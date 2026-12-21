package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/uplink"
)

type offlineRow struct {
	start, end             int64
	uptime, shift, console sql.NullInt64
}

func offlineRows(t *testing.T, w *world, deviceID string) []offlineRow {
	t.Helper()
	var out []offlineRow
	ok(t, w.s.Read(w.ctx, func(tx *Tx) error {
		var err error
		out, err = collect(tx, `SELECT started_at, ended_at, agent_uptime_s, clock_shift_ms, console_started_at FROM offline_periods WHERE device_id = ? ORDER BY started_at`,
			[]any{deviceID}, func(sc scanner) (r offlineRow, err error) {
				err = sc.Scan(&r.start, &r.end, &r.uptime, &r.shift, &r.console)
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
	w.clk.Advance(10*time.Minute - time.Millisecond)
	w.heartbeat(w.devA.ID)
	if got := offlineRows(t, w, w.devA.ID); len(got) != 0 {
		t.Fatalf("a first heartbeat and a silence under the limit kept %+v", got)
	}

	start := w.clk.Now()
	w.clk.Advance(10 * time.Minute)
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
	if r := got[0]; r.start != msOf(start) || r.end != msOf(mid) || r.uptime.Valid || r.shift.Valid || r.console.Valid {
		t.Errorf("first period = %+v, want %d to %d, no uptime, no clock shift, no console start", r, msOf(start), msOf(mid))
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

// The server's clock moves, the device is heard every minute. The row that this leaves carries the clock shift,
// and by the device's own clock the silence was one minute. A real silence keeps its length by both clocks, also
// right after the clock was wrong, and it is never left out.
func TestOfflinePeriodTellsAMovedServerClockFromASilence(t *testing.T) {
	const m = int64(time.Minute / time.Millisecond)
	for _, tc := range []struct {
		name  string
		wrong time.Duration // how far the server's clock is off
		for_  int           // for how many heartbeats
	}{
		{"back for 2 min", -time.Hour, 2}, {"back for 30 min", -time.Hour, 30}, {"back for 2 h", -time.Hour, 120},
		{"ahead for 5 min", time.Hour, 5}, {"ahead for 2 h", time.Hour, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := seed(t)
			base := w.clk.Now().Add(24 * time.Hour) // not the store's own time: the row must carry the heartbeats'
			minute := 0
			beat := func(server time.Duration) {
				t.Helper()
				off := -server.Milliseconds() + 40 // device minus server, and a device clock 40 ms fast
				at := base.Add(time.Duration(minute)*time.Minute + server)
				ok(t, w.s.AgentUpsertPresence(w.ctx, w.devA.ID, Presence{ReceivedAt: at, ServiceState: "idle", ClockOffsetMS: &off}))
				minute++
			}
			beat(0)
			for range tc.for_ {
				beat(tc.wrong)
			}
			beat(0)
			moved := offlineRows(t, w, w.devA.ID)
			if len(moved) != 1 {
				t.Fatalf("a clock moved by %v and put right left %d rows, want the one of the step ahead: %+v", tc.wrong, len(moved), moved)
			}
			if r := moved[0]; !r.shift.Valid || r.end-r.start+r.shift.Int64 != m {
				t.Fatalf("row %+v: %d min by the server, %d min by the device, want 1 by the device", r, (r.end-r.start)/m, (r.end-r.start+r.shift.Int64)/m)
			}

			// A real silence of 45 minutes soon after.
			beat(0)
			from := base.Add(time.Duration(minute-1) * time.Minute)
			minute += 44
			beat(0)
			var real []offlineRow
			for _, r := range offlineRows(t, w, w.devA.ID) {
				if r.shift.Int64 == 0 {
					real = append(real, r)
				}
			}
			if len(real) != 1 || real[0].start != msOf(from) || real[0].end-real[0].start != 45*m || !real[0].shift.Valid {
				t.Fatalf("after the correction: %+v, want one silence of 45 min from %d", real, msOf(from))
			}
		})
	}
}

// With a clock offset on only one of the two heartbeats the shift is not known, and not made up.
func TestOfflinePeriodHasNoClockShiftWithoutBothOffsets(t *testing.T) {
	w := seed(t)
	beat := func(off *int64) {
		t.Helper()
		ok(t, w.s.AgentUpsertPresence(w.ctx, w.devA.ID, Presence{ReceivedAt: w.clk.Now(), ServiceState: "idle", ClockOffsetMS: off}))
		w.clk.Advance(time.Hour)
	}
	off := int64(5000)
	beat(nil)
	beat(&off)
	beat(nil)
	got := offlineRows(t, w, w.devA.ID)
	if len(got) != 2 || got[0].shift.Valid || got[1].shift.Valid {
		t.Fatalf("periods = %+v, want two without a clock shift", got)
	}
}

// The console started after the time the heartbeat carries (the clock was set back in between): the period is
// kept in the heartbeat's time and carries no console start, which would lie outside it.
func TestOfflinePeriodLeavesOutAConsoleStartAfterItsEnd(t *testing.T) {
	w := seed(t)
	w.heartbeat(w.devA.ID)
	start := w.clk.Now()
	w.clk.Advance(20 * time.Minute)
	s2, err := Open(context.Background(), Options{Path: w.s.path, Clock: w.clk.Now})
	ok(t, err)
	defer s2.Close()
	ok(t, s2.AgentUpsertPresence(w.ctx, w.devA.ID, Presence{ReceivedAt: start.Add(15 * time.Minute), ServiceState: "idle"}))
	got := offlineRows(t, w, w.devA.ID)
	if len(got) != 1 || got[0].end != msOf(start.Add(15*time.Minute)) || got[0].console.Valid {
		t.Fatalf("periods = %+v, want one of 15 minutes without a console start", got)
	}
}

// The limit stands on the agent's own timing: a running agent that can reach the console is heard sooner.
func TestOfflineAfterIsLongerThanAHealthyAgentIsEverSilent(t *testing.T) {
	if healthy := uplink.BackoffMax + 70*time.Second; offlineAfter <= healthy {
		t.Fatalf("offlineAfter = %v, a healthy agent can be silent for %v", offlineAfter, healthy)
	}
}
