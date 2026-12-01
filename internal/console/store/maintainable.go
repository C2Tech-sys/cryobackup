package store

import (
	"context"
	"database/sql"
	"errors"
)

// The device-maintenance eligibility predicate (architecture §7.3 step 0, ADR
// 0034): the ONE definition, shared by the scheduler's candidate query
// (maintain.candidates), the maintenance worker's session-open guard (every
// retention entry point, the scheduler and the admin-path RPC alike:
// Store.DeviceMaintainable) and the state engine's facts (factLoader sets
// MaintFacts only for a maintainable device, so a device the worker never
// maintains never shows a forget overdue).
//
// A device is maintainable when its maintenance_schedule row exists and is
// enabled, it is not retired and not purging (ADR 0016, ADR 0030: a retired
// device's archive stays restorable), its enrollment was confirmed, its
// customer escrows the keys and is not archived, and its active escrow row is
// not customer-held (DH22: no server-side maintenance without the password).
//
// The two constants are SQL fragments over the aliases m (maintenance_schedule),
// d (devices) and c (customers). They contain no values, so concatenating them
// into a query is safe.
const (
	MaintainableFrom = `maintenance_schedule m
			JOIN devices d   ON d.id = m.device_id
			JOIN customers c ON c.id = d.customer_id`
	MaintainableWhere = `m.enabled = 1 AND d.retired_at IS NULL AND d.purge_requested_at IS NULL AND d.enroll_confirmed_at IS NOT NULL
			  AND c.key_custody = 'escrowed' AND c.state <> 'archived'
			  AND NOT EXISTS (SELECT 1 FROM repo_key_escrow k WHERE k.device_id = d.id AND k.retired_at IS NULL AND k.custody = 'customer_held')`
)

// DeviceMaintainable reports whether device maintenance (forget, prune, check)
// applies to the device right now, read fresh from the store. ErrNotFound when
// the device does not exist or lies outside scope.
func (s *Store) DeviceMaintainable(ctx context.Context, scope Scope, deviceID string) (bool, error) {
	if err := scope.check(); err != nil {
		return false, err
	}
	var ok bool
	err := s.Read(ctx, func(tx *Tx) error {
		if _, err := scopedDevice(tx, scope, deviceID); err != nil {
			return err
		}
		var err error
		ok, err = deviceMaintainable(tx, deviceID)
		return err
	})
	return ok, err
}

func deviceMaintainable(tx *Tx, deviceID string) (bool, error) {
	var one int
	err := tx.QueryRow(`SELECT 1 FROM `+MaintainableFrom+` WHERE d.id = ? AND `+MaintainableWhere, deviceID).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}
