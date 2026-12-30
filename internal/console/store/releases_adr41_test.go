package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// testManifest is a valid format-1 manifest for version (indented, final newline: the form
// cryo-release writes). The store does not verify signatures, so the signature is a stand-in.
func testManifest(t testing.TB, version string) []byte {
	t.Helper()
	m := release.Manifest{Format: release.ManifestFormat, Product: release.Product, Version: version,
		ReleasedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), MinWindowsBuild: 17763,
		ResticVersion: "0.18.1", ResticSHA256: strings.Repeat("c", 64), Notes: "test release <" + version + ">",
		Artifacts: []release.Artifact{{Name: "CryoBackup-" + version + ".msi", Kind: release.ArtifactKindMSI, Size: 4096, SHA256: strings.Repeat("d", 64)}}}
	b, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const testSig = "ed25519:0123456789abcdef:stand-in"

// registerRelease registers version and, for stable, moves it there the way a promotion does.
func registerRelease(t *testing.T, w *world, version, channel string) {
	t.Helper()
	out := must[RegisterOutcome](t)(w.s.RegisterRelease(w.ctx, ReleaseRegistration{Manifest: testManifest(t, version), Signature: testSig, ArtifactRef: "CryoBackup-" + version + ".msi"}))
	if out != ReleaseRegistered {
		t.Fatalf("register %s = %v", version, out)
	}
	if channel == ReleaseChannelStable {
		must[AgentRelease](t)(func() (AgentRelease, error) {
			r, _, err := w.s.PromoteRelease(w.ctx, ScopeAll(), version, wActor)
			return r, err
		}())
	}
}

// recordUpdate stores a heartbeat's update report and returns what else it did.
func recordUpdate(t *testing.T, w *world, deviceID string, r UpdateReport) UpdateRecorded {
	t.Helper()
	return must[UpdateRecorded](t)(w.s.AgentRecordUpdateStatus(w.ctx, deviceID, r))
}

func setRing(t *testing.T, w *world, deviceID, ring string) {
	t.Helper()
	must[Device](t)(w.s.UpdateDevice(w.ctx, ScopeAll(), deviceID, DeviceUpdate{UpdateRing: &ring}))
}

func targetOf(t *testing.T, w *world, deviceID string) string {
	t.Helper()
	r, ok, err := w.s.AgentReleaseTarget(w.ctx, deviceID)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return ""
	}
	return r.Version
}

func TestRegisterReleaseIsIdempotentAndNeverChangesARow(t *testing.T) {
	w := seed(t)
	raw := testManifest(t, "0.5.0")
	in := ReleaseRegistration{Manifest: raw, Signature: testSig, ArtifactRef: "CryoBackup-0.5.0.msi"}
	if out := must[RegisterOutcome](t)(w.s.RegisterRelease(w.ctx, in)); out != ReleaseRegistered {
		t.Fatalf("first = %v", out)
	}
	r := must[AgentRelease](t)(w.s.GetRelease(w.ctx, "0.5.0"))
	if r.Channel != ReleaseChannelPilot || string(r.Manifest) != string(raw) || r.Signature != testSig || r.ArtifactRef != "CryoBackup-0.5.0.msi" ||
		r.SHA256 != strings.Repeat("d", 64) || r.ResticVersion != "0.18.1" || r.MinOS != "17763" || !r.ReleasedAt.Equal(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)) ||
		r.Notes != "test release <0.5.0>" || r.Withdrawn() || r.PromotedAt != nil {
		t.Fatalf("row = %+v", r)
	}
	if !strings.HasSuffix(string(r.Manifest), "}\n") || !strings.Contains(string(r.Manifest), "\n  \"format\"") || !strings.Contains(string(r.Manifest), "<0.5.0>") {
		t.Fatalf("the stored manifest is not the exact bytes: %q", r.Manifest)
	}
	if a := auditRows(t, w.s, "release.register", r.ID); len(a) != 1 || a[0].ActorType != "system" {
		t.Fatalf("audit = %+v", a)
	}
	// Again: nothing written.
	before := auditTotal(t, w.s)
	if out := must[RegisterOutcome](t)(w.s.RegisterRelease(w.ctx, in)); out != ReleaseKnown {
		t.Fatalf("second = %v", out)
	}
	// Re-signed: the same version with other bytes is reported and ignored, on any channel.
	must[AgentRelease](t)(func() (AgentRelease, error) {
		r, _, err := w.s.PromoteRelease(w.ctx, ScopeAll(), "0.5.0", wActor)
		return r, err
	}())
	before = auditTotal(t, w.s)
	resigned := in
	resigned.Signature = testSig + "x"
	if out := must[RegisterOutcome](t)(w.s.RegisterRelease(w.ctx, resigned)); out != ReleaseDiffers {
		t.Fatalf("re-signed = %v", out)
	}
	other := in
	other.Manifest = append([]byte(nil), raw[:len(raw)-1]...)
	if out := must[RegisterOutcome](t)(w.s.RegisterRelease(w.ctx, other)); out != ReleaseDiffers {
		t.Fatalf("other bytes = %v", out)
	}
	after := must[AgentRelease](t)(w.s.GetRelease(w.ctx, "0.5.0"))
	if after.Signature != testSig || string(after.Manifest) != string(raw) || after.Channel != ReleaseChannelStable || auditTotal(t, w.s) != before {
		t.Fatalf("a registered row changed: %+v", after)
	}
	n := countWhere(w, `SELECT count(*) FROM agent_releases WHERE version = '0.5.0'`)
	if n != 1 {
		t.Fatalf("%d rows for one version", n)
	}
	// Invalid input never reaches the table.
	for name, bad := range map[string]ReleaseRegistration{
		"not a manifest":    {Manifest: []byte(`{}`), Signature: testSig, ArtifactRef: "x.msi"},
		"another artifact":  {Manifest: testManifest(t, "0.6.0"), Signature: testSig, ArtifactRef: "other.msi"},
		"without signature": {Manifest: testManifest(t, "0.6.0"), ArtifactRef: "CryoBackup-0.6.0.msi"},
	} {
		if _, err := w.s.RegisterRelease(w.ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

// The target rule: pin, else the newest offerable release the ring sees, by version.
func TestReleaseTargetRule(t *testing.T) {
	w := seed(t)
	dev := w.devA.ID
	if v := targetOf(t, w, dev); v != "" {
		t.Fatalf("nothing registered: target %q", v)
	}
	registerRelease(t, w, "0.5.9", ReleaseChannelStable)
	registerRelease(t, w, "0.5.10", ReleaseChannelStable) // newer than 0.5.9 by version, though "0.5.10" < "0.5.9" as text
	registerRelease(t, w, "0.6.0", ReleaseChannelPilot)
	// released_at is the same for all three, and created_at order is not the rule either.
	if v := targetOf(t, w, dev); v != "0.5.10" {
		t.Fatalf("stable ring: %q, want 0.5.10 (never the pilot 0.6.0)", v)
	}
	setRing(t, w, dev, "pilot")
	if v := targetOf(t, w, dev); v != "0.6.0" {
		t.Fatalf("pilot ring: %q, want 0.6.0", v)
	}
	must[AgentRelease](t)(func() (AgentRelease, error) {
		r, _, err := w.s.WithdrawRelease(w.ctx, ScopeAll(), "0.6.0", wActor)
		return r, err
	}())
	if v := targetOf(t, w, dev); v != "0.5.10" {
		t.Fatalf("pilot ring, its release withdrawn: %q, want the stable 0.5.10 (pilot sees stable)", v)
	}
	// A pin wins, on any channel.
	setRing(t, w, dev, "stable")
	registerRelease(t, w, "0.7.0", ReleaseChannelPilot)
	must[Device](t)(func() (Device, error) {
		d, _, err := w.s.SetDevicePinAudited(w.ctx, ScopeAll(), dev, "0.7.0", wActor)
		return d, err
	}())
	if v := targetOf(t, w, dev); v != "0.7.0" {
		t.Fatalf("pinned to the pilot 0.7.0 on the stable ring: %q", v)
	}
	must[Device](t)(func() (Device, error) {
		d, _, err := w.s.SetDevicePinAudited(w.ctx, ScopeAll(), dev, "0.5.9", wActor)
		return d, err
	}())
	if v := targetOf(t, w, dev); v != "0.5.9" {
		t.Fatalf("pinned to the older 0.5.9: %q", v)
	}
	// A pin always wins: a pin to a withdrawn release holds the device with nothing offered, and
	// says why; the expected version stays the pin.
	must[AgentRelease](t)(func() (AgentRelease, error) {
		r, _, err := w.s.WithdrawRelease(w.ctx, ScopeAll(), "0.5.9", wActor)
		return r, err
	}())
	if v := targetOf(t, w, dev); v != "" {
		t.Fatalf("pin withdrawn: %q, want none (never the ring's 0.5.10)", v)
	}
	if info := must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev)); info.Held != HeldPinWithdrawn || info.Target != "" {
		t.Fatalf("pin withdrawn: %+v", info)
	}
	if _, err := w.s.UpdateDeviceNowAudited(w.ctx, ScopeAll(), dev, "", wActor); !errors.Is(err, ErrNoReleaseTarget) {
		t.Fatalf("update now with a withdrawn pin: %v", err)
	}
	// An unregistered pin (set outside the audited path) holds too.
	unreg := "0.9.9"
	must[Device](t)(w.s.UpdateDevice(w.ctx, ScopeAll(), dev, DeviceUpdate{TargetVersion: &unreg}))
	if info := must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev)); info.Held != HeldPinUnregistered || info.Target != "" {
		t.Fatalf("pin unregistered: %+v", info)
	}
	// A blocked pin holds too.
	must[Device](t)(func() (Device, error) {
		d, _, err := w.s.SetDevicePinAudited(w.ctx, ScopeAll(), dev, "0.5.10", wActor)
		return d, err
	}())
	if v := targetOf(t, w, dev); v != "0.5.10" {
		t.Fatalf("pinned to 0.5.10: %q", v)
	}
	recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.10", State: "rolled_back", Reason: "not_confirmed", Attempt: 1, Since: t0})
	if info := must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev)); info.Held != HeldPinBlocked || info.Target != "" {
		t.Fatalf("pin blocked: %+v", info)
	}
	if v := targetOf(t, w, dev); v != "" {
		t.Fatalf("pin blocked: %q, want none", v)
	}
	// Without the pin, the ring decides and the block still applies.
	must[Device](t)(func() (Device, error) {
		d, _, err := w.s.SetDevicePinAudited(w.ctx, ScopeAll(), dev, "", wActor)
		return d, err
	}())
	if info := must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev)); info.Held != "" {
		t.Fatalf("unpinned: held %q", info.Held)
	}
	// A blocked version is skipped, for this device only.
	recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.10", State: "rolled_back", Reason: "not_confirmed", Attempt: 1, Since: t0})
	if v := targetOf(t, w, dev); v != "" {
		t.Fatalf("0.5.10 blocked, 0.5.9 withdrawn: %q, want none", v)
	}
	if v := targetOf(t, w, w.devB.ID); v != "0.5.10" {
		t.Fatalf("another device: %q, want 0.5.10 (a block is per device)", v)
	}
	// The pure rule directly: the same picture, no database.
	rels := []AgentRelease{{Version: "1.2.3", Channel: "stable"}, {Version: "1.10.0", Channel: "pilot"}, {Version: "1.9.9", Channel: "stable"}}
	for _, c := range []struct {
		ring, pin string
		blocked   map[string]bool
		want      string
	}{
		{"stable", "", nil, "1.9.9"},
		{"pilot", "", nil, "1.10.0"},
		{"pilot", "", map[string]bool{"1.10.0": true}, "1.9.9"},
		{"stable", "1.10.0", nil, "1.10.0"},
		{"stable", "1.2.3", map[string]bool{"1.2.3": true}, ""}, // a blocked pin holds: nothing
		{"pilot", "1.2.3", nil, "1.2.3"},                        // an older pin wins over the ring's newest
		{"stable", "9.9.9", nil, ""},                            // an unregistered pin holds: nothing, never the ring's 1.9.9
	} {
		got, _ := releaseTarget(rels, c.ring, c.pin, c.blocked)
		if got.Version != c.want {
			t.Errorf("ring %s pin %q blocked %v: %q, want %q", c.ring, c.pin, c.blocked, got.Version, c.want)
		}
	}
}

// A heartbeat without an update state: what the agent no longer claims goes, results and a blocked rollback stay.
func TestClearUpdateStatus(t *testing.T) {
	w := seed(t)
	dev := w.devA.ID
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	status := func() UpdateStatus {
		t.Helper()
		ok(t, w.s.AgentClearUpdateStatus(w.ctx, dev))
		return must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev)).Status
	}
	if s := status(); s.State != UpdateNotSeen {
		t.Fatalf("nothing stored: %+v", s)
	}
	for state, want := range map[string]string{"pending": UpdateNotSeen, "waiting": UpdateNotSeen, "downloading": UpdateNotSeen,
		"verifying": UpdateNotSeen, "failed": UpdateNotSeen, "installing": "installing", "updated": "updated"} {
		r := UpdateReport{TargetVersion: "0.5.0", State: state, Attempt: 1, Since: t0}
		if state == "waiting" {
			r.Reason = "busy"
		} else if state == "failed" {
			r.Reason = "unknown_key"
		}
		recordUpdate(t, w, dev, r)
		if s := status(); s.State != want {
			t.Errorf("%s: %q after a heartbeat without update, want %q", state, s.State, want)
		}
	}
	// 0.5.0 rolls back and is blocked; then 0.5.1 is refused, and withdrawn.
	at := t0.Add(time.Minute)
	recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "not_confirmed", Attempt: 3, Since: at})
	if s := status(); s.State != "rolled_back" || s.Attempt != 3 {
		t.Fatalf("a rollback did not stay: %+v", s)
	}
	refused := UpdateReport{TargetVersion: "0.5.1", State: "failed", Reason: "unknown_key", Attempt: 1, Since: at.Add(time.Minute)}
	recordUpdate(t, w, dev, refused)
	if s := status(); s.State != "rolled_back" || s.TargetVersion != "0.5.0" || s.Reason != "not_confirmed" {
		t.Fatalf("the blocked rollback is no longer named: %+v", s)
	}
	// The retry clears the block; the state it leaves is judged, so it does not block 0.5.0 again.
	must[RetryResult](t)(w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), dev, "0.5.0", "", wActor))
	status()
	if info := must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev)); len(info.Blocks) != 0 || info.Target != "0.5.0" {
		t.Fatalf("after the retry: %+v", info)
	}
	// Blocked, but the device is past it: nothing to name.
	recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "not_confirmed", Attempt: 4, Since: at.Add(2 * time.Minute)})
	ok(t, w.s.AgentUpsertPresence(w.ctx, dev, Presence{ReceivedAt: w.clk.Now(), ServiceState: "idle", AgentVersion: "0.6.0"}))
	recordUpdate(t, w, dev, refused)
	if s := status(); s.State != UpdateNotSeen {
		t.Fatalf("a rollback the device is past came back: %+v", s)
	}
}

// Update now never queues what GET /release does not offer: a target older than the running version.
func TestUpdateNowRefusesAnOlderTarget(t *testing.T) {
	w := seed(t)
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	ok(t, w.s.AgentUpsertPresence(w.ctx, w.devA.ID, Presence{ReceivedAt: w.clk.Now(), ServiceState: "idle", AgentVersion: "0.5.1"}))
	if _, err := w.s.UpdateDeviceNowAudited(w.ctx, ScopeAll(), w.devA.ID, "", wActor); !errors.Is(err, ErrNoReleaseTarget) {
		t.Fatalf("err = %v, want ErrNoReleaseTarget", err)
	}
}

func TestUpdateStatusStorageAndTheRollbackBlock(t *testing.T) {
	w := seed(t)
	dev := w.devA.ID
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	info := must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev))
	if info.Status.State != UpdateNotSeen || info.Target != "0.5.0" || len(info.Blocks) != 0 {
		t.Fatalf("before any report: %+v", info)
	}
	code := 1603
	recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "failed", Reason: "install_failed", Attempt: 2, InstallExitCode: &code, Since: t0.Add(-time.Minute)})
	info = must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev))
	if s := info.Status; s.State != "failed" || s.Reason != "install_failed" || s.Attempt != 2 || s.InstallExitCode == nil || *s.InstallExitCode != 1603 ||
		s.TargetVersion != "0.5.0" || !s.Since.Equal(t0.Add(-time.Minute)) || !s.ReportedAt.Equal(t0) || len(info.Blocks) != 0 {
		t.Fatalf("after failed: %+v", info)
	}
	// rolled_back blocks the version, audits once, and a repeat of the same report blocks nothing again.
	rb := UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "not_confirmed", Attempt: 3, Since: t0}
	recordUpdate(t, w, dev, rb)
	info = must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev))
	if len(info.Blocks) != 1 || info.Blocks[0].Version != "0.5.0" || info.Blocks[0].Reason != "not_confirmed" || info.Target != "" {
		t.Fatalf("after rolled_back: %+v", info)
	}
	if a := auditRows(t, w.s, "device.update.rolled_back", dev); len(a) != 1 || a[0].Severity != "warning" {
		t.Fatalf("rollback audit = %+v", a)
	}
	recordUpdate(t, w, dev, rb)
	// The operator retries: the block goes and update_agent is queued, in one action.
	res := must[RetryResult](t)(w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), dev, "0.5.0", "", wActor))
	if !res.Unblocked || !res.Queue.Created || res.Queue.Command.Type != CommandUpdateAgent || !sameJSON(res.Queue.Command.Params, []byte(`{"version":"0.5.0"}`)) {
		t.Fatalf("retry = %+v", res)
	}
	if a := auditRows(t, w.s, "device.update.retry", dev); len(a) != 1 {
		t.Fatalf("retry audit = %+v", a)
	}
	// The agent keeps sending its old rolled_back report until it tries again: not blocked again.
	w.clk.Advance(time.Minute)
	recordUpdate(t, w, dev, rb)
	if info = must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev)); len(info.Blocks) != 0 || info.Target != "0.5.0" {
		t.Fatalf("a repeated report blocked again after the retry: %+v", info)
	}
	// A new attempt that rolls back again is a new rollback.
	recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "installing", Attempt: 1, Since: t0.Add(2 * time.Minute)})
	recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "install_failed", Attempt: 1, Since: t0.Add(3 * time.Minute)})
	if info = must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev)); len(info.Blocks) != 1 || info.Blocks[0].Reason != "install_failed" {
		t.Fatalf("second rollback: %+v", info)
	}
	if a := auditRows(t, w.s, "device.update.rolled_back", dev); len(a) != 2 {
		t.Fatalf("rollback audits = %d", len(a))
	}
	// A retry while an equal command is in flight returns it; the second block is still cleared.
	res = must[RetryResult](t)(w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), dev, "0.5.0", "", wActor))
	if !res.Unblocked || !res.Queue.Coalesced {
		t.Fatalf("second retry = %+v", res)
	}
	// Refusals.
	if _, err := w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), dev, "9.9.9", "", wActor); !errors.Is(err, ErrInvalid) {
		t.Fatalf("retry of an unknown version: %v", err)
	}
	if _, err := w.s.AgentRecordUpdateStatus(w.ctx, dev, UpdateReport{TargetVersion: "dev", State: "pending", Attempt: 1, Since: t0}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a non-release target: %v", err)
	}
	if _, err := w.s.AgentRecordUpdateStatus(w.ctx, dev, UpdateReport{TargetVersion: "0.5.0", State: "pending", Reason: "busy", Attempt: 1, Since: t0}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a reason the schema refuses: %v", err)
	}
}

// Security review of UP-B: a rollback of a version that is not a registered release stores the
// state but writes no block and no audit row, so a device token cannot grow either table.
func TestRollbackOfAnUnregisteredVersionBlocksNothing(t *testing.T) {
	w := seed(t)
	dev := w.devA.ID
	before := auditTotal(t, w.s)
	for i := 1; i <= 5; i++ {
		v := "9.9." + strings.Repeat("1", i)
		out := recordUpdate(t, w, dev, UpdateReport{TargetVersion: v, State: "rolled_back", Reason: "not_confirmed", Attempt: 1, Since: t0.Add(time.Duration(i) * time.Minute)})
		if out.Blocked || !out.Unregistered {
			t.Fatalf("%s: %+v, want unregistered and not blocked", v, out)
		}
	}
	if n := countWhere(w, `SELECT count(*) FROM device_update_blocks`); n != 0 {
		t.Fatalf("%d blocks for made-up versions", n)
	}
	if got := auditTotal(t, w.s); got != before {
		t.Fatalf("audit rows %d -> %d", before, got)
	}
	info := must[DeviceUpdateInfo](t)(w.s.DeviceUpdateStatus(w.ctx, ScopeAll(), dev))
	if info.Status.State != "rolled_back" || info.Status.TargetVersion != "9.9.11111" {
		t.Fatalf("the state was not stored as reported: %+v", info.Status)
	}
	// (a) The same report, repeated after its version was registered, is judged again: blocked.
	last := UpdateReport{TargetVersion: "9.9.11111", State: "rolled_back", Reason: "not_confirmed", Attempt: 1, Since: t0.Add(5 * time.Minute)}
	registerRelease(t, w, "9.9.11111", ReleaseChannelPilot)
	if out := recordUpdate(t, w, dev, last); !out.Blocked || out.Unregistered {
		t.Fatalf("a repeat after registration: %+v, want blocked", out)
	}
	if n := countWhere(w, `SELECT count(*) FROM device_update_blocks WHERE device_id = ? AND version = '9.9.11111'`, dev); n != 1 {
		t.Fatalf("blocks after registration = %d", n)
	}
	// (b) After the operator's retry the stale repeat does not block again; (c) a new rollback does.
	must[RetryResult](t)(w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), dev, "9.9.11111", "", wActor))
	if out := recordUpdate(t, w, dev, last); out.Blocked {
		t.Fatalf("a stale repeat after the retry blocked again: %+v", out)
	}
	again := last
	again.Since = last.Since.Add(time.Minute)
	if out := recordUpdate(t, w, dev, again); !out.Blocked {
		t.Fatalf("a new rollback after the retry: %+v, want blocked", out)
	}
	// Retry of a report first seen unregistered, before any repeat: the repeat stays answered.
	other := w.devB.ID
	early := UpdateReport{TargetVersion: "9.8.0", State: "rolled_back", Reason: "install_failed", Attempt: 2, Since: t0}
	if out := recordUpdate(t, w, other, early); !out.Unregistered {
		t.Fatalf("unregistered: %+v", out)
	}
	registerRelease(t, w, "9.8.0", ReleaseChannelPilot)
	must[RetryResult](t)(w.s.RetryDeviceUpdateAudited(w.ctx, ScopeAll(), other, "9.8.0", "", wActor))
	if out := recordUpdate(t, w, other, early); out.Blocked {
		t.Fatalf("a stale repeat after a retry of an unjudged report blocked: %+v", out)
	}
	// A registered release is blocked as before.
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	if out := recordUpdate(t, w, dev, UpdateReport{TargetVersion: "0.5.0", State: "rolled_back", Reason: "install_failed", Attempt: 1, Since: t0.Add(time.Hour)}); !out.Blocked || out.Unregistered {
		t.Fatalf("registered: %+v", out)
	}
}

func TestUpdateNowQueuesTheTarget(t *testing.T) {
	w := seed(t)
	dev := w.devA.ID
	if _, err := w.s.UpdateDeviceNowAudited(w.ctx, ScopeAll(), dev, "", wActor); !errors.Is(err, ErrNoReleaseTarget) || !errors.Is(err, ErrConflict) {
		t.Fatalf("no release: %v", err)
	}
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	q := must[QueueResult](t)(w.s.UpdateDeviceNowAudited(w.ctx, ScopeAll(), dev, "k-1", wActor))
	if !q.Created || q.Command.Type != CommandUpdateAgent || !sameJSON(q.Command.Params, []byte(`{"version":"0.5.0"}`)) ||
		q.Command.ExpiresAt.Sub(q.Command.CreatedAt) != updateAgentTTL {
		t.Fatalf("update now = %+v", q)
	}
	if a := auditRows(t, w.s, "command.queue", dev); len(a) != 1 {
		t.Fatalf("queue audit = %d", len(a))
	}
	// The agent receives it like any command.
	cmds := must[[]Command](t)(w.s.AgentNextCommands(w.ctx, dev, 10))
	found := false
	for _, c := range cmds {
		found = found || c.ID == q.Command.ID
	}
	if !found {
		t.Fatal("the agent was not handed the update_agent command")
	}
	// The generic operator queue still refuses update_agent: it has its own audited path.
	if _, err := w.s.QueueCommandAudited(w.ctx, ScopeAll(), dev, CommandInput{Type: CommandUpdateAgent, IdempotencyKey: "x"}, wActor); !errors.Is(err, ErrInvalid) {
		t.Fatalf("QueueCommandAudited(update_agent) = %v", err)
	}
}

func TestPromoteWithdrawAndPinAreAudited(t *testing.T) {
	w := seed(t)
	registerRelease(t, w, "0.5.0", ReleaseChannelPilot)
	r, changed, err := w.s.PromoteRelease(w.ctx, ScopeAll(), "0.5.0", wActor)
	if err != nil || !changed || r.Channel != ReleaseChannelStable || r.PromotedAt == nil {
		t.Fatalf("promote = %+v %v %v", r, changed, err)
	}
	if _, changed, err = w.s.PromoteRelease(w.ctx, ScopeAll(), "0.5.0", wActor); err != nil || changed {
		t.Fatalf("promote again = %v %v", changed, err)
	}
	if a := auditRows(t, w.s, "release.promote", r.ID); len(a) != 1 || a[0].ActorLabel != wActor.Username {
		t.Fatalf("promote audit = %+v", a)
	}
	if _, _, err := w.s.PromoteRelease(w.ctx, ScopeOf(w.custA.ID), "0.5.0", wActor); !errors.Is(err, ErrScope) {
		t.Fatalf("a scoped operator promoted a release: %v", err)
	}
	if _, _, err := w.s.PromoteRelease(w.ctx, ScopeAll(), "9.9.9", wActor); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown version: %v", err)
	}
	r, changed, err = w.s.WithdrawRelease(w.ctx, ScopeAll(), "0.5.0", wActor)
	if err != nil || !changed || !r.Withdrawn() {
		t.Fatalf("withdraw = %+v %v %v", r, changed, err)
	}
	if _, changed, _ = w.s.WithdrawRelease(w.ctx, ScopeAll(), "0.5.0", wActor); changed {
		t.Fatal("withdraw again changed something")
	}
	if a := auditRows(t, w.s, "release.withdraw", r.ID); len(a) != 1 {
		t.Fatalf("withdraw audit = %+v", a)
	}
	registerRelease(t, w, "0.5.1", ReleaseChannelPilot)
	if _, _, err := w.s.WithdrawRelease(w.ctx, ScopeAll(), "0.5.1", wActor); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.s.PromoteRelease(w.ctx, ScopeAll(), "0.5.1", wActor); !errors.Is(err, ErrConflict) {
		t.Fatalf("promote a withdrawn release: %v", err)
	}
	// Pins.
	registerRelease(t, w, "0.6.0", ReleaseChannelPilot)
	d, changed, err := w.s.SetDevicePinAudited(w.ctx, ScopeAll(), w.devA.ID, "0.6.0", wActor)
	if err != nil || !changed || d.TargetVersion != "0.6.0" {
		t.Fatalf("pin = %+v %v %v", d, changed, err)
	}
	if _, changed, _ := w.s.SetDevicePinAudited(w.ctx, ScopeAll(), w.devA.ID, "0.6.0", wActor); changed {
		t.Fatal("the same pin changed something")
	}
	for name, v := range map[string]string{"unregistered": "9.9.9", "withdrawn": "0.5.0", "not a version": "latest"} {
		var ve *ValidationError
		if _, _, err := w.s.SetDevicePinAudited(w.ctx, ScopeAll(), w.devA.ID, v, wActor); !errors.As(err, &ve) || ve.Fields[0].Field != "target_version" {
			t.Errorf("pin %s: %v", name, err)
		}
	}
	d, changed, err = w.s.SetDevicePinAudited(w.ctx, ScopeAll(), w.devA.ID, "", wActor)
	if err != nil || !changed || d.TargetVersion != "" {
		t.Fatalf("clear = %+v %v %v", d, changed, err)
	}
	a := auditRows(t, w.s, "device.update.pin", w.devA.ID)
	if len(a) != 2 {
		t.Fatalf("pin audits = %d", len(a))
	}
	var det map[string]string
	if err := json.Unmarshal(a[0].Details, &det); err != nil || det["from"] != "0.6.0" || det["to"] != "" {
		t.Fatalf("newest pin audit = %s", a[0].Details)
	}
}

// The Releases page: per-state counts over the devices in scope, and a release's rollout.
func TestListReleasesAndRollout(t *testing.T) {
	w := seed(t)
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	registerRelease(t, w, "0.5.10", ReleaseChannelPilot)
	setRing(t, w, w.devB.ID, "pilot")
	recordUpdate(t, w, w.devA.ID, UpdateReport{TargetVersion: "0.5.0", State: "waiting", Reason: "window", Attempt: 1, Since: t0})
	recordUpdate(t, w, w.devB.ID, UpdateReport{TargetVersion: "0.5.10", State: "rolled_back", Reason: "not_confirmed", Attempt: 1, Since: t0})

	list := must[[]ReleaseSummary](t)(w.s.ListReleases(w.ctx, ScopeAll()))
	if len(list) != 2 || list[0].Version != "0.5.10" || list[1].Version != "0.5.0" {
		t.Fatalf("list order = %+v", list)
	}
	// 0.5.0: A waits for it; B (pilot, blocked on 0.5.10) now has 0.5.0 as its target, not seen.
	if s := list[1].States; s["waiting"] != 1 || s[UpdateNotSeen] != 1 || len(s) != 2 {
		t.Fatalf("0.5.0 states = %v", s)
	}
	if s := list[0].States; s["rolled_back"] != 1 || len(s) != 1 {
		t.Fatalf("0.5.10 states = %v", s)
	}
	// A scoped operator counts only its own customer's devices.
	scoped := must[[]ReleaseSummary](t)(w.s.ListReleases(w.ctx, ScopeOf(w.custA.ID)))
	if s := scoped[1].States; s["waiting"] != 1 || len(s) != 1 {
		t.Fatalf("0.5.0 states scoped to A = %v", s)
	}
	if s := scoped[0].States; len(s) != 0 {
		t.Fatalf("0.5.10 states scoped to A = %v", s)
	}
	roll := must[[]RolloutDevice](t)(w.s.ReleaseRollout(w.ctx, ScopeAll(), "0.5.10"))
	if len(roll) != 1 || roll[0].DeviceID != w.devB.ID || !roll[0].Blocked || roll[0].Target || roll[0].Status.State != "rolled_back" || roll[0].Status.Reason != "not_confirmed" {
		t.Fatalf("0.5.10 rollout = %+v", roll)
	}
	roll = must[[]RolloutDevice](t)(w.s.ReleaseRollout(w.ctx, ScopeAll(), "0.5.0"))
	if len(roll) != 2 || roll[0].Hostname != "A-DESK-1" || roll[0].Status.State != "waiting" || !roll[0].Target || roll[1].Status.State != UpdateNotSeen {
		t.Fatalf("0.5.0 rollout = %+v", roll)
	}
	if _, err := w.s.ReleaseRollout(w.ctx, ScopeAll(), "9.9.9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown release rollout: %v", err)
	}
	// A device that runs the version counts as running.
	ok(t, w.s.AgentUpsertPresence(w.ctx, w.devA.ID, Presence{ReceivedAt: w.clk.Now(), ServiceState: "idle", AgentVersion: "0.5.0"}))
	list = must[[]ReleaseSummary](t)(w.s.ListReleases(w.ctx, ScopeAll()))
	if list[1].Running != 1 {
		t.Fatalf("running = %d", list[1].Running)
	}
}

// After a withdrawal the operator asks who still runs the release: every device that does is
// counted and listed, although it is no longer its target and it reported no update about it.
func TestAWithdrawnReleaseStillShowsWhoRunsIt(t *testing.T) {
	w := seed(t)
	registerRelease(t, w, "0.5.0", ReleaseChannelStable)
	ok(t, w.s.AgentUpsertPresence(w.ctx, w.devA.ID, Presence{ReceivedAt: w.clk.Now(), ServiceState: "idle", AgentVersion: "0.5.0"}))
	if _, _, err := w.s.WithdrawRelease(w.ctx, ScopeAll(), "0.5.0", AuditActor{Username: "test", Method: "web"}); err != nil {
		t.Fatal(err)
	}
	list := must[[]ReleaseSummary](t)(w.s.ListReleases(w.ctx, ScopeAll()))
	if len(list) != 1 || list[0].Running != 1 || len(list[0].States) != 0 {
		t.Fatalf("list = %+v, want one device running it and no update states", list)
	}
	roll := must[[]RolloutDevice](t)(w.s.ReleaseRollout(w.ctx, ScopeAll(), "0.5.0"))
	if len(roll) != 1 || roll[0].DeviceID != w.devA.ID || !roll[0].Running || roll[0].Target || roll[0].Status.State != UpdateNotSeen {
		t.Fatalf("rollout = %+v", roll)
	}
	if l := must[[]ReleaseSummary](t)(w.s.ListReleases(w.ctx, ScopeOf(w.custB.ID))); l[0].Running != 0 {
		t.Fatalf("customer B's operator counts %d of customer A's devices", l[0].Running)
	}
}

// ---- the scope matrix (scope_test.go matrix(), globalMethods) ----

// matrixRelease registers a fresh stable release, so every device of the matrix has a target.
func matrixRelease(w *world) string {
	v := "1.0." + strings.TrimPrefix(uniq("r"), "r-")
	registerRelease(w.t, w, v, ReleaseChannelStable)
	return v
}

func addReleasesADR41Matrix(m map[string]matrixCase) {
	actor := AuditActor{Username: "matrix", Method: "api"}
	var shared string // a release every device is in the rollout of (ListReleases, ReleaseRollout)
	sharedPrep := func(w *world, t *target) {
		if shared == "" || countWhere(w, `SELECT count(*) FROM agent_releases WHERE version = ?`, shared) == 0 {
			shared = matrixRelease(w)
		}
	}
	m["DeviceUpdateStatus"] = matrixCase{kind: byID, call: func(w *world, sc Scope, t *target) ([]string, error) {
		_, err := w.s.DeviceUpdateStatus(w.ctx, sc, t.dev)
		return nil, err
	}}
	m["ListReleases"] = matrixCase{kind: aggregate, prep: sharedPrep, call: func(w *world, sc Scope, t *target) ([]string, error) {
		_, err := w.s.ListReleases(w.ctx, sc)
		return nil, err
	}}
	m["ReleaseRollout"] = matrixCase{kind: list, prep: sharedPrep, call: func(w *world, sc Scope, t *target) ([]string, error) {
		rows, err := w.s.ReleaseRollout(w.ctx, sc, shared)
		var out []string
		for _, r := range rows {
			out = append(out, r.CustomerID)
		}
		return out, err
	}}
	m["PromoteRelease"] = matrixCase{kind: globalWrite, prep: sharedPrep, call: func(w *world, sc Scope, t *target) ([]string, error) {
		_, _, err := w.s.PromoteRelease(w.ctx, sc, shared, actor)
		return nil, err
	}}
	m["WithdrawRelease"] = matrixCase{kind: globalWrite,
		prep: func(w *world, t *target) { t.freshRelease = matrixRelease(w) },
		call: func(w *world, sc Scope, t *target) ([]string, error) {
			_, _, err := w.s.WithdrawRelease(w.ctx, sc, t.freshRelease, actor)
			return nil, err
		}}
	m["SetDevicePinAudited"] = matrixCase{kind: byID,
		prep: func(w *world, t *target) { t.freshRelease = matrixRelease(w) },
		call: func(w *world, sc Scope, t *target) ([]string, error) {
			_, _, err := w.s.SetDevicePinAudited(w.ctx, sc, t.dev, t.freshRelease, actor)
			return nil, err
		}}
	m["RetryDeviceUpdateAudited"] = matrixCase{kind: byID,
		prep: func(w *world, t *target) { t.freshRelease = matrixRelease(w) },
		call: func(w *world, sc Scope, t *target) ([]string, error) {
			_, err := w.s.RetryDeviceUpdateAudited(w.ctx, sc, t.dev, t.freshRelease, "", actor)
			return nil, err
		}}
	m["UpdateDeviceNowAudited"] = matrixCase{kind: byID,
		prep: func(w *world, t *target) { t.freshRelease = matrixRelease(w) },
		call: func(w *world, sc Scope, t *target) ([]string, error) {
			_, err := w.s.UpdateDeviceNowAudited(w.ctx, sc, t.dev, "", actor)
			return nil, err
		}}
}

func addReleasesADR41Global(g map[string]string) map[string]string {
	g["RegisterRelease"] = "release-check job: releases are console-wide, not customer data (ADR 0041)"
	g["GetRelease"] = "a console-wide release by version: no customer data (the agent's artifact route and the Releases page)"
	return g
}
