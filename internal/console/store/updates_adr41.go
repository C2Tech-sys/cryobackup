package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// This file is each device's update state and the operator's update actions (ADR 0041
// decisions 3, 5 and 6): the state the agent reports in its heartbeat (device_update_state),
// the block that keeps a release that rolled back from being offered again
// (device_update_blocks), and the reads and audited changes the Releases page and the device
// page call. Every command reaches the device through the command queue (queueCommandTx).

// UpdateNotSeen is the state of a device that reports no update state (none yet, or none any more):
// the console's own word, not one an agent sends (internal/api UpdateState).
const UpdateNotSeen = "not_seen"

// Update states the store reads (the full vocabulary is internal/api UpdateState, held equal to
// the schema's CHECK list by internal/api's enum test).
const (
	updateStateRolledBack = "rolled_back"
	updateStateUpdated    = "updated"
	updateStateInstalling = "installing"
)

// CommandUpdateAgent wakes the agent to ask for its release now and to ignore its update
// window (ADR 0041 decision 4). Queued only by RetryDeviceUpdateAudited and
// UpdateDeviceNowAudited, never by QueueCommandAudited.
const CommandUpdateAgent = "update_agent"

// updateAgentTTL is how long an update_agent command waits for an offline device. The agent
// asks for its release at every check-in anyway; the command only makes it ask at once and skip
// the window, which is still the operator's wish a day later and not a week later.
const updateAgentTTL = 24 * time.Hour

// UpdateReport is the update state an agent reported in a heartbeat (api.UpdateStatus,
// validated by the agent API before it gets here).
type UpdateReport struct {
	TargetVersion   string
	State           string
	Reason          string
	Attempt         int
	InstallExitCode *int
	Since           time.Time // by the agent's clock
}

// UpdateStatus is a device's stored update state. State is UpdateNotSeen, with every other
// field zero, when the device reports none.
type UpdateStatus struct {
	TargetVersion   string
	State           string
	Reason          string
	Attempt         int
	InstallExitCode *int
	Since           *time.Time // by the agent's clock
	ReportedAt      *time.Time // server time of the heartbeat that carried it

	// rollbackEvaluated is device_update_state.rollback_evaluated (AgentRecordUpdateStatus).
	rollbackEvaluated bool
}

// UpdateBlock is a release that rolled back on a device and is not offered to it again until
// the operator retries it.
type UpdateBlock struct {
	Version   string
	Reason    string // not_confirmed | install_failed
	BlockedAt time.Time
}

const updateStateCols = `target_version, state, reason, attempt, install_exit_code, since, reported_at, rollback_evaluated`

func scanUpdateStatus(sc scanner) (UpdateStatus, error) {
	var u UpdateStatus
	var reason sql.NullString
	var code sql.NullInt64
	var since, reported, evaluated int64
	if err := sc.Scan(&u.TargetVersion, &u.State, &reason, &u.Attempt, &code, &since, &reported, &evaluated); err != nil {
		return UpdateStatus{}, err
	}
	u.Reason, u.rollbackEvaluated = reason.String, evaluated != 0
	if code.Valid {
		c := int(code.Int64)
		u.InstallExitCode = &c
	}
	st, rt := timeOf(since), timeOf(reported)
	u.Since, u.ReportedAt = &st, &rt
	return u, nil
}

// deviceUpdateStatus reads a device's stored state; UpdateNotSeen when there is none.
func deviceUpdateStatus(tx *Tx, deviceID string) (UpdateStatus, error) {
	u, err := one(tx, `SELECT `+updateStateCols+` FROM device_update_state WHERE device_id = ?`, []any{deviceID}, scanUpdateStatus)
	if errors.Is(err, ErrNotFound) {
		return UpdateStatus{State: UpdateNotSeen}, nil
	}
	return u, err
}

func deviceUpdateBlocks(tx *Tx, deviceID string) ([]UpdateBlock, error) {
	return collect(tx, `SELECT version, reason, blocked_at FROM device_update_blocks WHERE device_id = ? ORDER BY blocked_at, version`,
		[]any{deviceID}, func(sc scanner) (UpdateBlock, error) {
			var b UpdateBlock
			var at int64
			err := sc.Scan(&b.Version, &b.Reason, &at)
			b.BlockedAt = timeOf(at)
			return b, err
		})
}

// AgentClearUpdateStatus drops what a heartbeat without an update state no longer claims. The agent
// leaves the field out once nothing is offered to it, for example after the release that failed was
// withdrawn: a failed or waiting state kept here would then stay on the page and in the digest for
// good. The final results updated and rolled_back stay as the device's history, and installing stays
// because its outcome is still to come. A release newer than the running one that is still blocked here
// after its rollback takes the place of the dropped state: the page and the digest go on naming it
// until the operator retries it or the device is past it.
func (s *Store) AgentClearUpdateStatus(ctx context.Context, deviceID string) error {
	return s.Write(ctx, func(tx *Tx) error {
		cur, err := deviceUpdateStatus(tx, deviceID)
		if err != nil {
			return err
		}
		switch cur.State {
		case UpdateNotSeen, updateStateUpdated, updateStateRolledBack, updateStateInstalling:
			return nil
		}
		dev, err := getDevice(tx, ScopeAll(), deviceID)
		if err != nil {
			return err
		}
		blocks, err := deviceUpdateBlocks(tx, deviceID) // oldest first
		if err != nil {
			return err
		}
		for i := len(blocks) - 1; i >= 0; i-- {
			if b := blocks[i]; OlderRelease(dev.AgentVersion, b.Version) {
				_, err := tx.Exec(`UPDATE device_update_state SET target_version = ?, state = ?, reason = ?, attempt = 1, install_exit_code = NULL,
						since = ?, rollback_evaluated = 1, updated_at = ? WHERE device_id = ?`,
					b.Version, updateStateRolledBack, b.Reason, b.BlockedAt.UnixMilli(), tx.nowMS(), deviceID)
				return err
			}
		}
		_, err = tx.Exec(`DELETE FROM device_update_state WHERE device_id = ?`, deviceID)
		return err
	})
}

// UpdateRecorded is what AgentRecordUpdateStatus did besides storing the state.
type UpdateRecorded struct {
	// Blocked: the report was a new rollback of a registered release, now blocked for the device.
	Blocked bool
	// Unregistered: the report was a rollback of a version that is not a registered release, so
	// nothing was blocked (the state is stored as reported). The caller logs it.
	Unregistered bool
}

// AgentRecordUpdateStatus stores the update state the authenticated device reported in a
// heartbeat, replacing the one before. A report of rolled_back blocks its target version for
// the device (ADR 0041 decision 5) and writes one "device.update.rolled_back" audit row, once per
// rollback. Only a registered release is blocked: a version the console never offered would let
// a device token write blocks and audit rows without bound, so it is stored as the state and
// reported back as Unregistered.
//
// The agent repeats the same report in every heartbeat until it starts another attempt. A repeat
// (same target, attempt and since as the stored rolled_back report) blocks nothing again once that
// report was judged against a registered release (rollback_evaluated): that is why an operator's
// retry, which clears the block and marks the report judged, is not undone by the next heartbeat,
// while a report first seen when its version was not registered is judged again once it is. A
// heartbeat without an update state calls AgentClearUpdateStatus instead.
func (s *Store) AgentRecordUpdateStatus(ctx context.Context, deviceID string, r UpdateReport) (UpdateRecorded, error) {
	if !release.IsRelease(r.TargetVersion) || r.Attempt < 1 || r.State == "" {
		return UpdateRecorded{}, invalidf("update status: target version, state and attempt are required")
	}
	var out UpdateRecorded
	err := s.Write(ctx, func(tx *Tx) error {
		dev, err := getDevice(tx, ScopeAll(), deviceID)
		if err != nil {
			return err
		}
		prev, err := deviceUpdateStatus(tx, deviceID)
		if err != nil {
			return err
		}
		now := tx.nowMS()
		since := r.Since.UnixMilli()
		repeat := r.State == updateStateRolledBack && prev.State == updateStateRolledBack && prev.TargetVersion == r.TargetVersion &&
			prev.Attempt == r.Attempt && prev.Since != nil && prev.Since.UnixMilli() == since
		judged := repeat && prev.rollbackEvaluated
		if r.State == updateStateRolledBack && !judged {
			switch _, err := getRelease(tx, r.TargetVersion); {
			case errors.Is(err, ErrNotFound):
				out.Unregistered = true
			case err != nil:
				return err
			default:
				judged = true
			}
		}
		if _, err := tx.Exec(`INSERT INTO device_update_state (device_id, target_version, state, reason, attempt, install_exit_code, since, reported_at,
				rollback_evaluated, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(device_id) DO UPDATE SET target_version = excluded.target_version, state = excluded.state, reason = excluded.reason,
				attempt = excluded.attempt, install_exit_code = excluded.install_exit_code, since = excluded.since,
				reported_at = excluded.reported_at, rollback_evaluated = excluded.rollback_evaluated, updated_at = excluded.updated_at`,
			deviceID, r.TargetVersion, r.State, nullStr(r.Reason), r.Attempt, nullInt(r.InstallExitCode), since, now,
			boolInt(judged), now, now); err != nil {
			return err
		}
		if r.State != updateStateRolledBack || out.Unregistered || (repeat && prev.rollbackEvaluated) {
			return nil
		}
		res, err := tx.Exec(`INSERT INTO device_update_blocks (device_id, version, reason, blocked_at, created_at, updated_at) VALUES (?,?,?,?,?,?)
			ON CONFLICT(device_id, version) DO NOTHING`, deviceID, r.TargetVersion, r.Reason, now, now, now)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		out.Blocked = true
		return audited(tx, AuditEvent{ActorType: "system", ActorID: deviceID, ActorLabel: dev.Hostname, Method: "agent",
			Action: "device.update.rolled_back", ObjectType: "device", ObjectID: deviceID, CustomerID: dev.CustomerID, Result: "ok", Severity: "warning",
			Details: jsonObject(map[string]any{"version": r.TargetVersion, "reason": r.Reason, "attempt": r.Attempt})})
	})
	if err != nil {
		return UpdateRecorded{}, err
	}
	return out, nil
}

// DeviceUpdateInfo is the update picture of one device, for the device page.
type DeviceUpdateInfo struct {
	DeviceID     string
	Ring         string // stable | pilot
	Pin          string // devices.target_version; "" = none
	AgentVersion string
	// Target is the release the device should run by the target rule; "" when there is none.
	Target string
	// Held says why a pinned device has no target (HeldPinUnregistered, HeldPinWithdrawn,
	// HeldPinBlocked); "" when it is not pinned or its pin is offered. A pin always wins: a held
	// device is offered nothing until the operator changes the pin or retries.
	Held string
	// Status is the stored update state (UpdateNotSeen when there is none).
	Status UpdateStatus
	// Blocks are the versions that rolled back on the device and wait for a retry.
	Blocks []UpdateBlock
}

// DeviceUpdateStatus returns a device's update picture (ErrNotFound outside scope).
func (s *Store) DeviceUpdateStatus(ctx context.Context, scope Scope, deviceID string) (DeviceUpdateInfo, error) {
	if err := scope.check(); err != nil {
		return DeviceUpdateInfo{}, err
	}
	var out DeviceUpdateInfo
	err := s.Read(ctx, func(tx *Tx) error {
		dev, err := getDevice(tx, scope, deviceID)
		if err != nil {
			return err
		}
		out = DeviceUpdateInfo{DeviceID: dev.ID, Ring: dev.UpdateRing, Pin: dev.TargetVersion, AgentVersion: dev.AgentVersion}
		if out.Status, err = deviceUpdateStatus(tx, dev.ID); err != nil {
			return err
		}
		if out.Blocks, err = deviceUpdateBlocks(tx, dev.ID); err != nil {
			return err
		}
		rels, err := offerableReleases(tx)
		if err != nil {
			return err
		}
		if dev.RetiredAt == nil {
			if t, ok := releaseTarget(rels, dev.UpdateRing, dev.TargetVersion, blockSet(out.Blocks)); ok {
				out.Target = t.Version
			}
		}
		out.Held, err = pinHold(tx, dev.TargetVersion, blockSet(out.Blocks))
		return err
	})
	return out, err
}

func blockSet(bs []UpdateBlock) map[string]bool {
	m := make(map[string]bool, len(bs))
	for _, b := range bs {
		m[b.Version] = true
	}
	return m
}

// ---- the Releases page ----

// RolloutDevice is one device of a release's rollout.
type RolloutDevice struct {
	DeviceID, CustomerID, Hostname, FriendlyName string
	Ring, Pin, AgentVersion                      string
	// Target: the release is the device's target now.
	Target bool
	// Running: the device reports this version as its agent version.
	Running bool
	// Blocked: the release rolled back on the device and is not offered to it until a retry.
	Blocked bool
	// Status is the device's update state for this release: the stored state when it is about
	// this release, rolled_back (with the block's reason) when the release is blocked and the
	// device has since reported about another one, else UpdateNotSeen.
	Status UpdateStatus
}

// CountsByState: the release's state counts include the device. One that only runs the release
// (withdrawn, or older than its target) and has no update state about it is in Running alone.
func (d RolloutDevice) CountsByState() bool {
	return d.Target || d.Status.State != UpdateNotSeen // a blocked one has a state
}

// ReleaseSummary is one release of the Releases page with the update states of its rollout.
type ReleaseSummary struct {
	AgentRelease
	// States counts the rollout's devices (see RolloutDevice.CountsByState) by Status.State.
	States map[string]int
	// Running counts the devices that run this version.
	Running int
}

// rolloutInput is what the rollout reads per device.
type rolloutInput struct {
	dev    Device
	status UpdateStatus
	blocks []UpdateBlock
}

// rolloutWorld reads every release and every non-retired device in scope with its update
// state and blocks, in one read transaction.
func rolloutWorld(tx *Tx, scope Scope) ([]AgentRelease, []rolloutInput, error) {
	all, err := collect(tx, `SELECT `+releaseCols+` FROM agent_releases ORDER BY created_at, id`, nil, scanRelease)
	if err != nil {
		return nil, nil, err
	}
	clause, args := scope.clause("customer_id")
	devs, err := collect(tx, `SELECT `+deviceCols+` FROM devices WHERE retired_at IS NULL AND `+clause+` ORDER BY hostname, id`, args, scanDevice)
	if err != nil {
		return nil, nil, err
	}
	in := make([]rolloutInput, 0, len(devs))
	for _, d := range devs {
		st, err := deviceUpdateStatus(tx, d.ID)
		if err != nil {
			return nil, nil, err
		}
		bs, err := deviceUpdateBlocks(tx, d.ID)
		if err != nil {
			return nil, nil, err
		}
		in = append(in, rolloutInput{dev: d, status: st, blocks: bs})
	}
	return all, in, nil
}

// rolloutOf is the rollout of one release: every device whose target it is, that reported an
// update state about it, that is blocked on it, or that runs it (also a withdrawn or older one,
// whichever way it was installed).
func rolloutOf(rel AgentRelease, offerable []AgentRelease, devs []rolloutInput) []RolloutDevice {
	var out []RolloutDevice
	for _, d := range devs {
		blocked := blockSet(d.blocks)
		t, ok := releaseTarget(offerable, d.dev.UpdateRing, d.dev.TargetVersion, blocked)
		row := RolloutDevice{DeviceID: d.dev.ID, CustomerID: d.dev.CustomerID, Hostname: d.dev.Hostname, FriendlyName: d.dev.FriendlyName,
			Ring: d.dev.UpdateRing, Pin: d.dev.TargetVersion, AgentVersion: d.dev.AgentVersion,
			Target: ok && t.Version == rel.Version, Running: d.dev.AgentVersion == rel.Version, Blocked: blocked[rel.Version]}
		switch {
		case d.status.State != UpdateNotSeen && d.status.TargetVersion == rel.Version:
			row.Status = d.status
		case row.Blocked:
			for _, b := range d.blocks {
				if b.Version == rel.Version {
					at := b.BlockedAt
					row.Status = UpdateStatus{TargetVersion: rel.Version, State: updateStateRolledBack, Reason: b.Reason, ReportedAt: &at}
				}
			}
		default:
			row.Status = UpdateStatus{State: UpdateNotSeen}
		}
		if row.Target || row.Blocked || row.Running || row.Status.State != UpdateNotSeen {
			out = append(out, row)
		}
	}
	return out
}

func withdrawnFilter(all []AgentRelease) []AgentRelease {
	var out []AgentRelease
	for _, r := range all {
		if r.WithdrawnAt == nil {
			out = append(out, r)
		}
	}
	return out
}

// ListReleases lists every registered release, newest version first, with the update states of
// its rollout counted over the devices inside scope (a scoped operator counts only the devices
// of the customers it sees). The releases themselves are console-wide.
func (s *Store) ListReleases(ctx context.Context, scope Scope) ([]ReleaseSummary, error) {
	if err := scope.check(); err != nil {
		return nil, err
	}
	var out []ReleaseSummary
	err := s.Read(ctx, func(tx *Tx) error {
		all, devs, err := rolloutWorld(tx, scope)
		if err != nil {
			return err
		}
		offerable := withdrawnFilter(all)
		for _, r := range all {
			sum := ReleaseSummary{AgentRelease: r, States: map[string]int{}}
			for _, d := range rolloutOf(r, offerable, devs) {
				if d.Running {
					sum.Running++
				}
				if d.CountsByState() {
					sum.States[d.Status.State]++
				}
			}
			out = append(out, sum)
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool { return newerVersion(out[i].Version, out[j].Version) })
	return out, err
}

// newerVersion orders release versions newest first by release.Compare.
func newerVersion(a, b string) bool {
	va, ea := release.ParseVersion(a)
	vb, eb := release.ParseVersion(b)
	if ea != nil || eb != nil {
		return a > b
	}
	return release.Compare(va, vb) > 0
}

// ReleaseRollout lists the devices inside scope that a release applies to, by hostname: every
// device whose target it is, that reported an update state about it, that is blocked on it, or
// that runs it,
// each with its state ("not_seen" when it never reported about this release). ErrNotFound when
// the version is not registered.
func (s *Store) ReleaseRollout(ctx context.Context, scope Scope, version string) ([]RolloutDevice, error) {
	if err := scope.check(); err != nil {
		return nil, err
	}
	var out []RolloutDevice
	err := s.Read(ctx, func(tx *Tx) error {
		rel, err := getRelease(tx, version)
		if err != nil {
			return err
		}
		all, devs, err := rolloutWorld(tx, scope)
		if err != nil {
			return err
		}
		out = rolloutOf(rel, withdrawnFilter(all), devs)
		return nil
	})
	return out, err
}

// PromoteRelease moves a pilot release to stable, so stable devices take it (ADR 0041
// decision 3), with one "release.promote" audit row. It needs an all-customer scope (ErrScope
// otherwise): a release reaches every customer. Promoting a stable release changes nothing
// (changed false, no audit row); a withdrawn one is ErrConflict; an unknown version ErrNotFound.
func (s *Store) PromoteRelease(ctx context.Context, scope Scope, version string, actor AuditActor) (AgentRelease, bool, error) {
	return s.changeRelease(ctx, scope, version, actor, "release.promote", func(tx *Tx, r AgentRelease, now int64) (bool, error) {
		switch {
		case r.WithdrawnAt != nil:
			return false, conflictf("a withdrawn release cannot be promoted")
		case r.Channel == ReleaseChannelStable:
			return false, nil
		}
		_, err := tx.Exec(`UPDATE agent_releases SET channel = ?, promoted_at = ?, updated_at = ? WHERE id = ?`, ReleaseChannelStable, now, now, r.ID)
		return err == nil, err
	})
}

// WithdrawRelease stops a release from being offered to any device (ADR 0041 decision 3);
// devices that run it keep it. One "release.withdraw" audit row; withdrawing a withdrawn
// release changes nothing. All-customer scope only (ErrScope).
func (s *Store) WithdrawRelease(ctx context.Context, scope Scope, version string, actor AuditActor) (AgentRelease, bool, error) {
	return s.changeRelease(ctx, scope, version, actor, "release.withdraw", func(tx *Tx, r AgentRelease, now int64) (bool, error) {
		if r.WithdrawnAt != nil {
			return false, nil
		}
		_, err := tx.Exec(`UPDATE agent_releases SET withdrawn_at = ?, updated_at = ? WHERE id = ?`, now, now, r.ID)
		return err == nil, err
	})
}

func (s *Store) changeRelease(ctx context.Context, scope Scope, version string, actor AuditActor, action string,
	change func(tx *Tx, r AgentRelease, now int64) (bool, error)) (AgentRelease, bool, error) {
	if err := scope.check(); err != nil {
		return AgentRelease{}, false, err
	}
	if !scope.All {
		return AgentRelease{}, false, ErrScope
	}
	var out AgentRelease
	var changed bool
	err := s.Write(ctx, func(tx *Tx) error {
		r, err := getRelease(tx, version)
		if err != nil {
			return err
		}
		if changed, err = change(tx, r, tx.nowMS()); err != nil {
			return err
		}
		if out, err = getRelease(tx, version); err != nil {
			return err
		}
		if !changed {
			return nil
		}
		ev, err := actor.event(action, "release", r.ID, "", map[string]any{"version": r.Version, "channel": out.Channel})
		if err != nil {
			return err
		}
		return audited(tx, ev)
	})
	if err != nil {
		return AgentRelease{}, false, err
	}
	return out, changed, nil
}

// SetDevicePinAudited pins a device to a release version, or clears the pin with "", with one
// "device.update.pin" audit row (from and to). A pin must name a registered release that is not
// withdrawn (a *ValidationError on target_version otherwise); a retired device takes no pin
// (ErrDeviceRetired). Setting the pin it already has changes nothing.
func (s *Store) SetDevicePinAudited(ctx context.Context, scope Scope, deviceID, version string, actor AuditActor) (Device, bool, error) {
	if err := scope.check(); err != nil {
		return Device{}, false, err
	}
	if version != "" && !release.IsRelease(version) {
		return Device{}, false, validation([]FieldError{fieldf("target_version", "Use a release version X.Y.Z.")})
	}
	var out Device
	var changed bool
	err := s.Write(ctx, func(tx *Tx) error {
		dev, err := getDevice(tx, scope, deviceID)
		if err != nil {
			return err
		}
		if dev.RetiredAt != nil {
			return ErrDeviceRetired
		}
		if version != "" {
			r, err := getRelease(tx, version)
			switch {
			case errors.Is(err, ErrNotFound):
				return validation([]FieldError{fieldf("target_version", "Pin a registered release.")})
			case err != nil:
				return err
			case r.WithdrawnAt != nil:
				return validation([]FieldError{fieldf("target_version", "This release was withdrawn; pin another one.")})
			}
		}
		out = dev
		if dev.TargetVersion == version {
			return nil
		}
		now := tx.nowMS()
		if _, err := tx.Exec(`UPDATE devices SET target_version = ?, updated_at = ? WHERE id = ?`, nullStr(version), now, dev.ID); err != nil {
			return err
		}
		changed = true
		ev, err := actor.event("device.update.pin", "device", dev.ID, dev.CustomerID, map[string]any{"from": dev.TargetVersion, "to": version})
		if err != nil {
			return err
		}
		if err := audited(tx, ev); err != nil {
			return err
		}
		out, err = getDevice(tx, scope, dev.ID)
		return err
	})
	if err != nil {
		return Device{}, false, err
	}
	return out, changed, nil
}

// RetryResult is the outcome of RetryDeviceUpdateAudited.
type RetryResult struct {
	// Unblocked is true when a block of the version was cleared.
	Unblocked bool
	// Queue is the update_agent command (queued, replayed or coalesced, see QueueResult). A replay
	// of an earlier retry's key is neither Created nor Coalesced, and Unblocked is false.
	Queue QueueResult
}

// RetryDeviceUpdateAudited is the operator's retry of a device's update to a version (ADR 0041
// decision 5), one action in one transaction: the block of that version is cleared and an
// update_agent command with the version is queued (and audited) through the command queue, so the
// agent asks at once. The version must be registered and not withdrawn (a *ValidationError
// otherwise). An empty idempotencyKey gets a fresh one; an equal command in flight is returned,
// not queued twice.
//
// Every retry carried out writes one "device.update.retry" audit row with the command it queued or
// coalesced with. That row is the retry's own record: a key used again is judged by it
// (retryByKey) before anything else and changes nothing, so a replay never clears a newer block.
func (s *Store) RetryDeviceUpdateAudited(ctx context.Context, scope Scope, deviceID, version, idempotencyKey string, actor AuditActor) (RetryResult, error) {
	if err := scope.check(); err != nil {
		return RetryResult{}, err
	}
	if !release.IsRelease(version) {
		return RetryResult{}, validation([]FieldError{fieldf("version", "Use a release version X.Y.Z.")})
	}
	if len(idempotencyKey) > 128 {
		return RetryResult{}, validation([]FieldError{fieldf("idempotency_key", "An idempotency key of 1 to 128 characters is required.")})
	}
	var out RetryResult
	err := s.Write(ctx, func(tx *Tx) error {
		dev, err := getDevice(tx, scope, deviceID)
		if err != nil {
			return err
		}
		prev, err := retryByKey(tx, dev.ID, version, idempotencyKey)
		if err != nil {
			return err
		}
		if prev != nil {
			out.Queue.Command = *prev
			return nil
		}
		if dev.RetiredAt != nil {
			return ErrDeviceRetired
		}
		r, err := getRelease(tx, version)
		switch {
		case errors.Is(err, ErrNotFound):
			return validation([]FieldError{fieldf("version", "Retry a registered release.")})
		case err != nil:
			return err
		case r.WithdrawnAt != nil:
			return validation([]FieldError{fieldf("version", "This release was withdrawn.")})
		}
		res, err := tx.Exec(`DELETE FROM device_update_blocks WHERE device_id = ? AND version = ?`, dev.ID, version)
		if err != nil {
			return err
		}
		// The stored rolled_back report of this version is answered by the retry: a repeat of it in
		// the next heartbeats must not block the version again (AgentRecordUpdateStatus); only a new
		// rollback does.
		if _, err := tx.Exec(`UPDATE device_update_state SET rollback_evaluated = 1, updated_at = ? WHERE device_id = ? AND state = 'rolled_back'
			AND target_version = ?`, tx.nowMS(), dev.ID, version); err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		out.Unblocked = n > 0
		if out.Queue, err = queueUpdateAgent(tx, dev, version, idempotencyKey, actor); err != nil {
			return err
		}
		details := map[string]any{"version": version, "command_id": out.Queue.Command.ID, "unblocked": out.Unblocked}
		if idempotencyKey != "" {
			details["idempotency_sha256"] = retryKeyHash(idempotencyKey)
		}
		ev, err := actor.event("device.update.retry", "device", dev.ID, dev.CustomerID, details)
		if err != nil {
			return err
		}
		return audited(tx, ev)
	})
	if err != nil {
		return RetryResult{}, err
	}
	return out, nil
}

// OlderRelease says whether release a is older than b; false when either is not a release version.
func OlderRelease(a, b string) bool {
	va, errA := release.ParseVersion(a)
	vb, errB := release.ParseVersion(b)
	return errA == nil && errB == nil && release.Compare(va, vb) < 0
}

// ErrNoReleaseTarget: the device has no release to move to (nothing registered for its ring,
// every candidate withdrawn or blocked, or a pin that is not offerable), so there is nothing to
// update now.
var ErrNoReleaseTarget = conflictf("the device has no release to update to")

// UpdateDeviceNowAudited is the operator's "Update now" (ADR 0041 decisions 3 and 4): it queues
// an update_agent command with the device's target version through the command queue, so the
// agent asks at once and ignores its update window (it still waits until it is idle).
// ErrNoReleaseTarget when the device has no target, or one older than the version it runs, which
// GET /release never offers. An empty idempotencyKey gets a fresh one.
func (s *Store) UpdateDeviceNowAudited(ctx context.Context, scope Scope, deviceID, idempotencyKey string, actor AuditActor) (QueueResult, error) {
	if err := scope.check(); err != nil {
		return QueueResult{}, err
	}
	if len(idempotencyKey) > 128 {
		return QueueResult{}, validation([]FieldError{fieldf("idempotency_key", "An idempotency key of 1 to 128 characters is required.")})
	}
	var out QueueResult
	err := s.Write(ctx, func(tx *Tx) error {
		dev, err := getDevice(tx, scope, deviceID)
		if err != nil {
			return err
		}
		if dev.RetiredAt != nil {
			return ErrDeviceRetired
		}
		rels, err := offerableReleases(tx)
		if err != nil {
			return err
		}
		blocked, err := blockedVersions(tx, dev.ID)
		if err != nil {
			return err
		}
		t, ok := releaseTarget(rels, dev.UpdateRing, dev.TargetVersion, blocked)
		if !ok || OlderRelease(t.Version, dev.AgentVersion) {
			return ErrNoReleaseTarget
		}
		out, err = queueUpdateAgent(tx, dev, t.Version, idempotencyKey, actor)
		return err
	})
	if err != nil {
		return QueueResult{}, err
	}
	return out, nil
}

// queueUpdateAgent queues update_agent {"version": version} through the command queue.
func queueUpdateAgent(tx *Tx, dev Device, version, key string, actor AuditActor) (QueueResult, error) {
	if key == "" {
		key = "update-agent-" + tx.id()
	}
	params, err := json.Marshal(map[string]string{"version": version})
	if err != nil {
		return QueueResult{}, err
	}
	return queueCommandTx(tx, dev, CommandInput{Type: CommandUpdateAgent, IdempotencyKey: key}, string(params), updateAgentTTL, actor)
}
