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

// recordOfflinePeriod keeps the silence that the heartbeat received at recv
// ends, in the heartbeat's own transaction. last is when the device was heard
// before (not valid: never). A device that is silent now has no row yet: its
// device_presence row says since when.
//
// While the server's clock is set back, heartbeats carry times that are too
// early, and the first one after the correction seems to end a silence. The
// ring still holds the later ones from before, so a silence is measured from
// the newest heartbeat up to recv, not only from the last one written.
//
// The row says that the console did not hear the device, not why. The agent's
// uptime and the start of this console process are the two facts that tell the
// cases apart, and both are lost if they are not written down here.
func recordOfflinePeriod(tx *Tx, deviceID string, last sql.NullInt64, recv int64, uptimeS *int64) error {
	if !last.Valid || recv-last.Int64 < offlineAfter.Milliseconds() {
		return nil
	}
	var newest sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(received_at) FROM heartbeats WHERE device_id = ? AND received_at <= ?`, deviceID, recv).Scan(&newest); err != nil {
		return err
	}
	if newest.Valid && newest.Int64 > last.Int64 {
		last = newest
	}
	if recv-last.Int64 < offlineAfter.Milliseconds() {
		return nil
	}
	var consoleStarted sql.NullInt64
	if at := tx.s.openedMS; at >= last.Int64 && at <= recv {
		consoleStarted = sql.NullInt64{Int64: at, Valid: true}
	}
	_, err := tx.Exec(`INSERT INTO offline_periods (id, device_id, started_at, ended_at, agent_uptime_s, console_started_at, created_at)
		VALUES (?,?,?,?,?,?,?)`, tx.id(), deviceID, last.Int64, recv, nullInt64(uptimeS), consoleStarted, tx.nowMS())
	return err
}
