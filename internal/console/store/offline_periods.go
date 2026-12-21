package store

import (
	"database/sql"
	"time"
)

// offlineAfter is the shortest silence of a device that is kept as an offline
// period (ADR 0039). An agent that runs and can reach the console heartbeats
// every 60 s (+-10 s), and after an outage it tries again within 5 min
// (uplink.BackoffMax), so it is heard at least every 6 min 10 s. Two agents are
// slower: one the console told to wait (Retry-After, up to 1 h) and one whose
// token was refused (about once an hour).
const offlineAfter = 10 * time.Minute

// recordOfflinePeriod keeps the silence that the heartbeat p, received at recv,
// ends, in the heartbeat's own transaction. last and lastOffset are the time and
// the clock offset of the heartbeat before it (last not valid: there was none).
// A device that is silent now has no row yet: its device_presence row says
// since when. A receive time before last (the server's clock was set back) is
// no silence.
//
// The row says that the console did not hear the device, not why, and it is
// written also when the server's clock moved and there was no silence at all:
// a false row can be recognised, a missing one cannot. Three facts tell the
// cases apart and are lost if they are not written down here: the agent's
// uptime, the start of this console process, and how far the device's clock and
// the server's moved against each other.
func recordOfflinePeriod(tx *Tx, deviceID string, last, lastOffset sql.NullInt64, recv int64, p Presence) error {
	if !last.Valid || recv-last.Int64 < offlineAfter.Milliseconds() {
		return nil
	}
	var consoleStarted, clockShift sql.NullInt64
	if at := tx.s.openedMS; at >= last.Int64 && at <= recv {
		consoleStarted = sql.NullInt64{Int64: at, Valid: true}
	}
	if lastOffset.Valid && p.ClockOffsetMS != nil {
		clockShift = sql.NullInt64{Int64: *p.ClockOffsetMS - lastOffset.Int64, Valid: true}
	}
	_, err := tx.Exec(`INSERT INTO offline_periods (id, device_id, started_at, ended_at, agent_uptime_s, clock_shift_ms, console_started_at, created_at)
		VALUES (?,?,?,?,?,?,?,?)`, tx.id(), deviceID, last.Int64, recv, nullInt64(p.UptimeS), clockShift, consoleStarted, tx.nowMS())
	return err
}
