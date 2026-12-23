package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// UpdateAgentCommandByKey finds the update_agent command of a key on the device, inside scope.
func TestUpdateAgentCommandByKey(t *testing.T) {
	w := seed(t)
	dev := w.devA.ID
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	if c, err := w.s.UpdateAgentCommandByKey(w.ctx, ScopeAll(), dev, "k-1"); err != nil || c != nil {
		t.Fatalf("before: %+v %v", c, err)
	}
	q := must[QueueResult](t)(w.s.UpdateDeviceNowAudited(w.ctx, ScopeAll(), dev, "k-1", wActor))
	c, err := w.s.UpdateAgentCommandByKey(w.ctx, ScopeAll(), dev, "k-1")
	if err != nil || c == nil || c.ID != q.Command.ID {
		t.Fatalf("by key: %+v %v", c, err)
	}
	// Another device's key, another type under the key, a device outside scope.
	if c, err := w.s.UpdateAgentCommandByKey(w.ctx, ScopeAll(), w.devB.ID, "k-1"); err != nil || c != nil {
		t.Fatalf("other device: %+v %v", c, err)
	}
	must[QueueResult](t)(w.s.QueueCommandAudited(w.ctx, ScopeAll(), dev, CommandInput{Type: "backup_now", IdempotencyKey: "k-2"}, wActor))
	if c, err := w.s.UpdateAgentCommandByKey(w.ctx, ScopeAll(), dev, "k-2"); err != nil || c != nil {
		t.Fatalf("a backup_now key: %+v %v", c, err)
	}
	if _, err := w.s.UpdateAgentCommandByKey(w.ctx, ScopeOf(w.custB.ID), dev, "k-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outside scope: %v", err)
	}
}

// RetryPending is positive evidence only: an update_agent command for the version, queued after
// the rollback and not answered yet.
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

// addUIADR41Matrix puts the read-only update reads of ui_adr41.go in the scope matrix: a device
// outside the caller's scope is ErrNotFound, like every byID method.
func addUIADR41Matrix(m map[string]matrixCase) {
	m["UpdateAgentCommandByKey"] = matrixCase{kind: byID, call: func(w *world, sc Scope, t *target) ([]string, error) {
		_, err := w.s.UpdateAgentCommandByKey(w.ctx, sc, t.dev, "matrix-key")
		return nil, err
	}}
	m["RetryPending"] = matrixCase{kind: byID, call: func(w *world, sc Scope, t *target) ([]string, error) {
		_, err := w.s.RetryPending(w.ctx, sc, t.dev, "1.0.0")
		return nil, err
	}}
}
