package store

// Read-only queries for the admin API's and the pages' agent-update answers (ADR 0041, UP-C).
// Nothing here writes.

import (
	"context"
	"database/sql"
	"errors"
)

// UpdateAgentCommandByKey returns the update_agent command queued on the device under key, nil
// when there is none: the first answer of a Retry update whose response was lost, so a repeat
// with the same key is answered with it before anything about the device is judged again.
// ErrNotFound for a device outside scope.
func (s *Store) UpdateAgentCommandByKey(ctx context.Context, scope Scope, deviceID, key string) (*Command, error) {
	if err := scope.check(); err != nil {
		return nil, err
	}
	var out *Command
	err := s.Read(ctx, func(tx *Tx) error {
		dev, err := getDevice(tx, scope, deviceID)
		if err != nil {
			return err
		}
		c, err := one(tx, `SELECT `+commandCols+` FROM commands WHERE device_id = ? AND idempotency_key = ? AND type = ?`,
			[]any{dev.ID, key, CommandUpdateAgent}, scanCommand)
		switch {
		case errors.Is(err, ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		out = &c
		return nil
	})
	return out, err
}

// RetryPending reports whether a retry of version is waiting for the device's agent: an
// update_agent command naming version, queued after the device's newest rollback of that version
// (or in flight when a device.update.retry of it was recorded after the rollback) and not yet
// answered (queued, delivered or acked; one that succeeded, failed, expired or was
// cancelled is no longer waiting). The rollback's time is its device.update.rolled_back audit row
// (server time); without one (a block seeded without it, or an audit row purged by retention) it
// is the stored rolled_back report's own since (the agent's clock). It is positive evidence only:
// false when the device has no rollback of version on record or no such command. ErrNotFound for a
// device outside scope.
func (s *Store) RetryPending(ctx context.Context, scope Scope, deviceID, version string) (bool, error) {
	if err := scope.check(); err != nil {
		return false, err
	}
	pending := false
	err := s.Read(ctx, func(tx *Tx) error {
		dev, err := getDevice(tx, scope, deviceID)
		if err != nil {
			return err
		}
		var rolledBack sql.NullInt64
		if err := tx.QueryRow(`SELECT MAX(occurred_at) FROM audit_events WHERE action = 'device.update.rolled_back'
			AND object_type = 'device' AND object_id = ? AND json_extract(details, '$.version') = ?`, dev.ID, version).Scan(&rolledBack); err != nil {
			return err
		}
		if !rolledBack.Valid {
			if err := tx.QueryRow(`SELECT MAX(since) FROM device_update_state WHERE device_id = ? AND state = 'rolled_back' AND target_version = ?`,
				dev.ID, version).Scan(&rolledBack); err != nil {
				return err
			}
		}
		if !rolledBack.Valid {
			return nil
		}
		// A retry while an update_agent of the same version is still in flight coalesces with it, so
		// that command may predate the rollback: the retry's own audit row after the rollback then
		// names it as the retry's.
		var retried int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE action = 'device.update.retry' AND object_type = 'device'
			AND object_id = ? AND json_extract(details, '$.version') = ? AND occurred_at >= ?`, dev.ID, version, rolledBack.Int64).Scan(&retried); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM commands WHERE device_id = ? AND type = ? AND json_extract(params, '$.version') = ?
			AND (created_at >= ? OR ?) AND status IN ('queued','delivered','acked') AND expires_at > ?`,
			dev.ID, CommandUpdateAgent, version, rolledBack.Int64, retried > 0, tx.nowMS()).Scan(&n); err != nil {
			return err
		}
		pending = n > 0
		return nil
	})
	return pending, err
}
