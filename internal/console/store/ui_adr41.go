package store

// Read-only queries for the admin API's and the pages' agent-update answers (ADR 0041, UP-C).
// Nothing here writes.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
)

// retryKeyHash is how a retry's idempotency key is recorded in its audit row: a key is free text
// from the client, which must not land in the audit log.
func retryKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// retryByKey is the one rule for a key a Retry update arrives with, on one device. It returns the
// command of the retry that first used the key when version is that retry's or "" (a replay), nil
// when the key is new or empty, and ErrConflict when the key belongs to a retry of another version
// or to another action. The retry is found by its audit row, not by the command's own key: a retry
// that coalesced with a command already in flight stored nothing under its key.
func retryByKey(tx *Tx, deviceID, version, key string) (*Command, error) {
	if key == "" {
		return nil, nil
	}
	used := conflictf("idempotency key already used for a different command")
	var retried, commandID string
	err := tx.QueryRow(`SELECT json_extract(details, '$.version'), json_extract(details, '$.command_id') FROM audit_events
		WHERE object_type = 'device' AND object_id = ? AND action = 'device.update.retry' AND json_extract(details, '$.idempotency_sha256') = ?`,
		deviceID, retryKeyHash(key)).Scan(&retried, &commandID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM commands WHERE device_id = ? AND idempotency_key = ?`, deviceID, key).Scan(&n); err != nil {
			return nil, err
		}
		if n > 0 {
			return nil, used
		}
		return nil, nil
	case err != nil:
		return nil, err
	case version != "" && version != retried:
		return nil, used
	}
	c, err := one(tx, `SELECT `+commandCols+` FROM commands WHERE device_id = ? AND id = ?`, []any{deviceID, commandID}, scanCommand)
	if errors.Is(err, ErrNotFound) { // the command is gone: the key is still spent, never a new retry
		return nil, used
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// RetryByKey answers a Retry update whose key may have been used before, so that a repeat gets the
// first answer before anything about the device is judged again: the first retry's command for a
// replay, nil when the key is new, ErrConflict when it belongs to a retry of another version or to
// another action (see retryByKey). An empty version matches any. ErrNotFound for a device outside
// scope.
func (s *Store) RetryByKey(ctx context.Context, scope Scope, deviceID, version, key string) (*Command, error) {
	if err := scope.check(); err != nil {
		return nil, err
	}
	var out *Command
	err := s.Read(ctx, func(tx *Tx) error {
		dev, err := getDevice(tx, scope, deviceID)
		if err != nil {
			return err
		}
		out, err = retryByKey(tx, dev.ID, version, key)
		return err
	})
	return out, err
}

// RetryPending reports whether a retry of version is waiting for the device's agent: the newest
// device.update.retry audit row of version, not older than the newest device.update.rolled_back one
// (a later rollback answered it), names a command that is still in flight (queued, delivered or
// acked) and has not expired. Both rows carry server time, so the agent's clock plays no part. It
// is positive evidence only: false without a retry row. ErrNotFound for a device outside scope.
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
		var retriedAt int64
		var commandID string
		err = tx.QueryRow(`SELECT occurred_at, json_extract(details, '$.command_id') FROM audit_events WHERE object_type = 'device' AND object_id = ?
			AND action = 'device.update.retry' AND json_extract(details, '$.version') = ? ORDER BY occurred_at DESC, id DESC LIMIT 1`,
			dev.ID, version).Scan(&retriedAt, &commandID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM commands WHERE device_id = ? AND id = ? AND status IN ('queued','delivered','acked') AND expires_at > ?)
			AND NOT EXISTS (SELECT 1 FROM audit_events WHERE object_type = 'device' AND object_id = ? AND action = 'device.update.rolled_back'
				AND json_extract(details, '$.version') = ? AND occurred_at > ?)`,
			dev.ID, commandID, tx.nowMS(), dev.ID, version, retriedAt).Scan(&pending)
	})
	return pending, err
}
