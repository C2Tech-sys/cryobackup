package store

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

// RetryByKey finds a retry by its own record, not by the command's key: its command for a repeat
// (with its version or none), nil for a new key, a conflict for another version's or another
// action's key. RetryDeviceUpdateAudited judges by the same rule and changes nothing then.
func TestRetryByKey(t *testing.T) {
	w := seed(t)
	dev := w.devA.ID
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	registerRelease(t, w, "0.6.0", ReleaseChannelPilot)
	byKey := func(version, key string) (*Command, error) {
		return w.s.RetryByKey(w.ctx, ScopeAll(), dev, version, key)
	}
	retry := func(version, key string) (RetryResult, error) {
		return w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), dev, version, key, wActor)
	}
	rollBack := func(attempt int) {
		t.Helper()
		w.clk.Advance(time.Minute)
		recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "not_confirmed", Attempt: attempt, Since: w.clk.Now()})
	}
	blocks := func() int { return countWhere(w, `SELECT count(*) FROM device_update_blocks WHERE device_id = ?`, dev) }

	now := must[QueueResult](t)(w.s.UpdateDeviceNowAudited(w.ctx, ScopeAll(), dev, "now-1", wActor))
	must[QueueResult](t)(w.s.QueueCommandAudited(w.ctx, ScopeAll(), dev, CommandInput{Type: "backup_now", IdempotencyKey: "backup-1"}, wActor))
	rollBack(1)
	for _, key := range []string{"k-1", ""} {
		if c, err := byKey("0.5.0", key); err != nil || c != nil {
			t.Fatalf("new key %q: %+v %v", key, c, err)
		}
	}
	for _, key := range []string{"now-1", "backup-1"} {
		if _, err := byKey("", key); !errors.Is(err, ErrConflict) {
			t.Errorf("another action's key %s: %v", key, err)
		}
		if _, err := retry("0.5.0", key); !errors.Is(err, ErrConflict) {
			t.Errorf("retry with another action's key %s: %v", key, err)
		}
	}
	if n := blocks(); n != 1 || len(auditRows(t, w.s, "device.update.retry", dev)) != 0 {
		t.Fatalf("refused retries changed something: %d blocks", n)
	}

	// The retry coalesces with the Update now: its record names that command and the key's hash only.
	res := must[RetryResult](t)(retry("0.5.0", "k-1"))
	if !res.Unblocked || !res.Queue.Coalesced || res.Queue.Command.ID != now.Command.ID {
		t.Fatalf("retry = %+v", res)
	}
	rows := auditRows(t, w.s, "device.update.retry", dev)
	sum := sha256.Sum256([]byte("k-1"))
	if want := fmt.Sprintf(`{"command_id":%q,"idempotency_sha256":"%x","unblocked":true,"version":"0.5.0"}`, now.Command.ID, sum); len(rows) != 1 || string(rows[0].Details) != want {
		t.Fatalf("retry rows %+v, want details %s", rows, want)
	}
	for _, l := range AuditDetails(rows[0].Details) {
		if l.Withheld != "" {
			t.Errorf("the audit page withholds %s: %s", l.Key, l.Withheld)
		}
	}
	for _, v := range []string{"0.5.0", ""} {
		if c, err := byKey(v, "k-1"); err != nil || c == nil || c.ID != now.Command.ID {
			t.Fatalf("replay with version %q: %+v %v", v, c, err)
		}
	}
	if _, err := byKey("0.6.0", "k-1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("another version: %v", err)
	}
	if _, err := retry("0.6.0", "k-1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("retry of another version: %v", err)
	}
	if c, err := w.s.RetryByKey(w.ctx, ScopeAll(), w.devB.ID, "0.5.0", "k-1"); err != nil || c != nil {
		t.Fatalf("another device: %+v %v", c, err)
	}
	if _, err := w.s.RetryByKey(w.ctx, ScopeOf(w.custB.ID), dev, "0.5.0", "k-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outside scope: %v", err)
	}

	// After a second rollback the old key replays and the block stays; another key retries it, and a
	// third that finds no block any more is still a retry with a record of its own.
	rollBack(2)
	if res = must[RetryResult](t)(retry("0.5.0", "k-1")); res.Unblocked || res.Queue.Created || res.Queue.Command.ID != now.Command.ID || blocks() != 1 {
		t.Fatalf("replay after a second rollback = %+v, %d blocks", res, blocks())
	}
	if res = must[RetryResult](t)(retry("0.5.0", "k-2")); !res.Unblocked || blocks() != 0 {
		t.Fatalf("second key = %+v, %d blocks", res, blocks())
	}
	if res = must[RetryResult](t)(retry("0.5.0", "k-3")); res.Unblocked || !res.Queue.Coalesced {
		t.Fatalf("third key = %+v", res)
	}
	must[RetryResult](t)(retry("0.5.0", "")) // no key: recorded without a hash
	rows = auditRows(t, w.s, "device.update.retry", dev)
	if len(rows) != 4 {
		t.Fatalf("%d retry rows, want 4", len(rows))
	}
	if n := countWhere(w, `SELECT count(*) FROM audit_events WHERE action = 'device.update.retry' AND json_type(details, '$.idempotency_sha256') IS NULL`); n != 1 {
		t.Fatalf("%d retry rows without a hash, want 1", n)
	}
	for _, key := range []string{"k-1", "k-2", "k-3"} {
		if c, err := byKey("0.5.0", key); err != nil || c == nil || c.ID != now.Command.ID {
			t.Fatalf("replay of %s: %+v %v", key, c, err)
		}
	}
	// A record whose command is gone leaves the key spent: it is never carried out again.
	if err := w.s.Write(w.ctx, func(tx *Tx) error {
		_, err := tx.Exec(`DELETE FROM commands WHERE id = ?`, now.Command.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := retry("0.5.0", "k-1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a key whose command is gone: %v", err)
	}
}

// RetryPending is positive evidence only: a retry of the version recorded after the rollback,
// whose command is not answered yet.
func TestRetryPendingNeedsACommandAfterTheRollback(t *testing.T) {
	w := seed(t)
	dev := w.devA.ID
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	pending := func(version string) bool {
		t.Helper()
		return must[bool](t)(w.s.RetryPending(w.ctx, ScopeAll(), dev, version))
	}
	// An Update now before the rollback is not a retry of it.
	must[QueueResult](t)(w.s.UpdateDeviceNowAudited(w.ctx, ScopeAll(), dev, "now-1", wActor))
	w.clk.Advance(time.Minute)
	recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "not_confirmed", Attempt: 1, Since: w.clk.Now()})
	if pending("0.5.0") {
		t.Fatal("blocked, no retry: pending")
	}
	// A pin change is not a retry either.
	must[Device](t)(func() (Device, error) {
		d, _, err := w.s.SetDevicePinAudited(w.ctx, ScopeAll(), dev, "0.5.0", wActor)
		return d, err
	}())
	if pending("0.5.0") {
		t.Fatal("after a pin change: pending")
	}
	w.clk.Advance(time.Minute)
	must[RetryResult](t)(w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), dev, "0.5.0", "retry-1", wActor))
	if !pending("0.5.0") {
		t.Fatal("after the retry: not pending")
	}
	if pending("0.4.0") {
		t.Fatal("another version: pending")
	}
	if _, err := w.s.RetryPending(w.ctx, ScopeOf(w.custB.ID), dev, "0.5.0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outside scope: %v", err)
	}
	// The agent answers the command: no longer waiting.
	for _, c := range must[[]Command](t)(w.s.AgentNextCommands(w.ctx, dev, 10)) {
		if c.Type == CommandUpdateAgent {
			must[Command](t)(w.s.AgentAckCommand(w.ctx, dev, c.ID, CommandAck{Status: "failed", Result: json.RawMessage(`{"reason":"install_failed"}`)}))
		}
	}
	if pending("0.5.0") {
		t.Fatal("after the command failed: pending")
	}
	// A rollback of a version the console never registered has no evidence of anything.
	recordUpdate(t, w, w.devB.ID, UpdateReport{TargetVersion: "9.9.9", State: "rolled_back", Reason: "not_confirmed", Attempt: 1, Since: w.clk.Now()})
	if must[bool](t)(w.s.RetryPending(w.ctx, ScopeAll(), w.devB.ID, "9.9.9")) {
		t.Fatal("unregistered rollback: pending")
	}
}

// A retry's command that expires unanswered is no longer waiting.
func TestRetryPendingEndsWhenTheCommandExpires(t *testing.T) {
	w := seed(t)
	dev := w.devA.ID
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "not_confirmed", Attempt: 1, Since: w.clk.Now()})
	w.clk.Advance(time.Minute)
	must[RetryResult](t)(w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), dev, "0.5.0", "retry-1", wActor))
	if !must[bool](t)(w.s.RetryPending(w.ctx, ScopeAll(), dev, "0.5.0")) {
		t.Fatal("after the retry: not pending")
	}
	w.clk.Advance(updateAgentTTL + time.Minute)
	if must[bool](t)(w.s.RetryPending(w.ctx, ScopeAll(), dev, "0.5.0")) {
		t.Fatal("after the command's lifetime: pending")
	}
}

// RetryPending never reads the agent's clock: a device whose clock is an hour off, with an Update
// now queued before its rollback, has no retry waiting until the operator retries, and has one
// then. It holds as well when the rollback's own audit row is gone (retention).
func TestRetryPendingIgnoresTheAgentsClock(t *testing.T) {
	for _, skew := range []time.Duration{-time.Hour, time.Hour} {
		for _, purged := range []bool{false, true} {
			t.Run(fmt.Sprintf("skew %s, purged %v", skew, purged), func(t *testing.T) {
				w := seed(t)
				dev := w.devA.ID
				registerRelease(t, w, "0.5.0", ReleaseChannelStable)
				pending := func() bool {
					t.Helper()
					return must[bool](t)(w.s.RetryPending(w.ctx, ScopeAll(), dev, "0.5.0"))
				}
				must[QueueResult](t)(w.s.UpdateDeviceNowAudited(w.ctx, ScopeAll(), dev, "now-1", wActor))
				w.clk.Advance(time.Minute)
				recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "not_confirmed", Attempt: 1, Since: w.clk.Now().Add(skew)})
				if purged {
					if err := w.s.Write(w.ctx, func(tx *Tx) error {
						_, err := tx.Exec(`DELETE FROM audit_events WHERE action = 'device.update.rolled_back'`)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				if pending() {
					t.Error("rolled back, not retried: pending")
				}
				w.clk.Advance(time.Minute)
				if res := must[RetryResult](t)(w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), dev, "0.5.0", "retry-1", wActor)); !res.Queue.Coalesced {
					t.Fatalf("retry = %+v, want coalesced with the Update now", res)
				}
				if !pending() {
					t.Error("after the retry: not pending")
				}
				// A second rollback answers the retry, although its command is still in flight.
				w.clk.Advance(time.Minute)
				recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "not_confirmed", Attempt: 2, Since: w.clk.Now().Add(skew)})
				if pending() {
					t.Error("after a second rollback: pending")
				}
			})
		}
	}
}

// addUIADR41Matrix puts the read-only update reads of ui_adr41.go in the scope matrix: a device
// outside the caller's scope is ErrNotFound, like every byID method.
func addUIADR41Matrix(m map[string]matrixCase) {
	m["RetryByKey"] = matrixCase{kind: byID, call: func(w *world, sc Scope, t *target) ([]string, error) {
		_, err := w.s.RetryByKey(w.ctx, sc, t.dev, "1.0.0", "matrix-key")
		return nil, err
	}}
	m["RetryPending"] = matrixCase{kind: byID, call: func(w *world, sc Scope, t *target) ([]string, error) {
		_, err := w.s.RetryPending(w.ctx, sc, t.dev, "1.0.0")
		return nil, err
	}}
}
