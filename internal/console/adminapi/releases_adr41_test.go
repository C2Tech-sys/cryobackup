package adminapi

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/jobs"
	"github.com/c2tech-sys/cryobackup/internal/console/releases"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0041: the admin API of agent updates. LoadFixtures registers one pilot release, 1.5.0, and
// pins DR-LAPTOP-03 to it; every other device is on the stable ring, which has no release.

// rejectedScan is a releases directory with one rejected file.
func rejectedScan() ([]releases.Result, error) {
	return []releases.Result{{File: "CryoBackup-9.9.9.manifest.json", Reason: releases.ReasonUnknownKey,
		Detail: "It is signed with a key that release_public_keys does not list; add that public key or sign with a listed one."}}, nil
}

// updatesOn turns agent updates on for a test console: a releases directory with one rejected
// file, and a Scan now that only counts.
var updatesOn = []func(*Service){func(s *Service) {
	s.Fleet.Releases = &health.Releases{Scan: rejectedScan, Store: s.Store, Clock: s.Clock, ScanNow: func() {}}
}}

func (e *env) pin(deviceID, version string) {
	e.t.Helper()
	if _, _, err := e.st.SetDevicePinAudited(context.Background(), store.ScopeAll(), deviceID, version, store.AuditActor{Username: "test", Method: "api"}); err != nil {
		e.t.Fatal(err)
	}
}

// rollBack has the device report a rollback of version, which blocks it (store.AgentRecordUpdateStatus).
func (e *env) rollBack(deviceID, version string) {
	e.t.Helper()
	out, err := e.st.AgentRecordUpdateStatus(context.Background(), deviceID, store.UpdateReport{TargetVersion: version, State: "rolled_back",
		Reason: "not_confirmed", Attempt: 1, Since: e.clk.Now().Add(-time.Hour)})
	if err != nil || !out.Blocked {
		e.t.Fatalf("roll back: %+v %v", out, err)
	}
}

func (e *env) report(deviceID, version, st, reason string) {
	e.t.Helper()
	if _, err := e.st.AgentRecordUpdateStatus(context.Background(), deviceID, store.UpdateReport{TargetVersion: version, State: st,
		Reason: reason, Attempt: 1, Since: e.clk.Now().Add(-10 * time.Minute)}); err != nil {
		e.t.Fatal(err)
	}
}

// Every route answers each role as architecture §5.2 says: releases need admin to read and owner
// to change; a device's update state is read-only and up, its pin admin, Update now and Retry
// operator.
func TestReleaseRoutesByRole(t *testing.T) {
	e := newEnv(t, updatesOn...)
	owner := e.login("admin", pw)
	admin, op, ro := e.as("rel-admin", "admin", nil), e.as("rel-op", "operator", nil), e.as("rel-ro", "read_only", nil)
	dev := e.dev.ID
	routes := []struct {
		method, path string
		body         any
		min          int // 0 read_only, 1 operator, 2 admin, 3 owner
		ok           int
	}{
		{"GET", "/api/v1/releases", nil, 2, 200},
		{"GET", "/api/v1/releases/rejected", nil, 2, 200},
		{"GET", "/api/v1/releases/1.5.0/rollout", nil, 2, 200},
		{"POST", "/api/v1/releases/scan", nil, 3, 202},
		{"PATCH", "/api/v1/releases/1.5.0", map[string]any{"channel": "stable"}, 3, 200},
		{"GET", "/api/v1/devices/" + dev + "/update", nil, 0, 200},
		{"PUT", "/api/v1/devices/" + dev + "/update/pin", PinRequest{Version: "1.5.0"}, 2, 200},
		{"POST", "/api/v1/devices/" + dev + "/update/now", nil, 1, 0}, // 201 once pinned, 200 replayed: any 2xx
	}
	for _, rt := range routes {
		for lvl, s := range []*session{ro, op, admin, owner} {
			res, b := e.req(rt.method, rt.path, s, rt.body, "Idempotency-Key", fmt.Sprintf("role-%d", lvl))
			switch {
			case lvl < rt.min && res.StatusCode != http.StatusForbidden:
				t.Errorf("%s %s as level %d: %d %s, want 403", rt.method, rt.path, lvl, res.StatusCode, b)
			case lvl >= rt.min && rt.ok != 0 && res.StatusCode != rt.ok:
				t.Errorf("%s %s as level %d: %d %s, want %d", rt.method, rt.path, lvl, res.StatusCode, b, rt.ok)
			case lvl >= rt.min && rt.ok == 0 && (res.StatusCode < 200 || res.StatusCode > 299):
				t.Errorf("%s %s as level %d: %d %s, want 2xx", rt.method, rt.path, lvl, res.StatusCode, b)
			}
		}
	}
}

// A customer-scoped account never sees or changes a release, and sees a device's update state
// only inside its scope (404 outside, like every scoped device route).
func TestReleaseRoutesCustomerScope(t *testing.T) {
	e := newEnv(t, updatesOn...)
	other := e.customerNamed("Harbor Family Practice")
	scopedOp := e.as("scoped-op", "operator", []string{other.ID})
	for _, p := range []string{"/api/v1/releases", "/api/v1/releases/rejected", "/api/v1/releases/1.5.0/rollout"} {
		e.wantStatus("GET", p, scopedOp, nil, http.StatusForbidden)
	}
	e.wantStatus("GET", "/api/v1/devices/"+e.dev.ID+"/update", scopedOp, nil, http.StatusNotFound)
	e.wantStatus("POST", "/api/v1/devices/"+e.dev.ID+"/update/now", scopedOp, nil, http.StatusNotFound)
	inScope := e.deviceOf(other.ID)
	e.wantStatus("GET", "/api/v1/devices/"+inScope+"/update", scopedOp, nil, http.StatusOK)
	// The store refuses a release change without an all-customer scope, whatever the role.
	if _, _, err := e.st.PromoteRelease(context.Background(), store.Scope{CustomerIDs: []string{other.ID}}, "1.5.0", store.AuditActor{Username: "x", Method: "api"}); err != store.ErrScope {
		t.Fatalf("scoped promote: %v", err)
	}
}

// With agent updates off the reads say so (updates_enabled false and the two keys that turn them
// on, never a quiet empty list) and every change is a 409 updates_off.
func TestReleaseRoutesUpdatesOff(t *testing.T) {
	e := newEnv(t)
	owner := e.login("admin", pw)
	l := decode[ReleasesResponse](t, e.wantStatus("GET", "/api/v1/releases", owner, nil, 200))
	if l.UpdatesEnabled || l.Enable != "releases_dir and release_public_keys" || l.ReleaseCheck != nil || len(l.Releases) != 1 {
		t.Fatalf("releases with updates off: %+v", l)
	}
	rj := decode[RejectedResponse](t, e.wantStatus("GET", "/api/v1/releases/rejected", owner, nil, 200))
	if rj.UpdatesEnabled || rj.Enable == "" || rj.Rejected == nil || len(rj.Rejected) != 0 {
		t.Fatalf("rejected with updates off: %+v", rj)
	}
	if d := decode[DeviceUpdateResponse](t, e.wantStatus("GET", "/api/v1/devices/"+e.dev.ID+"/update", owner, nil, 200)); d.UpdatesEnabled || d.State != "not_seen" {
		t.Fatalf("device update with updates off: %+v", d)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/v1/releases/scan", nil},
		{"PATCH", "/api/v1/releases/1.5.0", map[string]any{"channel": "stable"}},
		{"PUT", "/api/v1/devices/" + e.dev.ID + "/update/pin", PinRequest{Version: "1.5.0"}},
		{"POST", "/api/v1/devices/" + e.dev.ID + "/update/now", nil},
		{"POST", "/api/v1/devices/" + e.dev.ID + "/update/retry", nil},
	} {
		b := e.wantStatus(c.method, c.path, owner, c.body, http.StatusConflict)
		if _, reason, detail := m4Reason(t, b); reason != "updates_off" || !strings.Contains(detail, "releases_dir and release_public_keys") || strings.Contains(detail, `\`) {
			t.Errorf("%s %s: %s", c.method, c.path, b)
		}
	}
}

// The releases list counts each release's rollout by update state (every state present, zeros
// included) and the rollout lists its devices with state, reason in words and "not seen".
func TestReleaseListAndRollout(t *testing.T) {
	e := newEnv(t, updatesOn...)
	owner := e.login("admin", pw)
	laptop := e.deviceNamed("DR-LAPTOP-03") // pinned to 1.5.0 by LoadFixtures
	e.report(laptop.ID, "1.5.0", "failed", "hash_mismatch")
	l := decode[ReleasesResponse](t, e.wantStatus("GET", "/api/v1/releases", owner, nil, 200))
	if !l.UpdatesEnabled || l.ReleaseCheck == nil || !l.ReleaseCheck.NeverRan || !l.ReleaseCheck.Stale || l.RejectedFiles != 1 || len(l.Releases) != 1 {
		t.Fatalf("releases %+v", l)
	}
	r := l.Releases[0]
	if r.Version != "1.5.0" || r.Channel != "pilot" || r.Withdrawn || r.States["failed"] != 1 || r.States["not_seen"] != 0 || len(r.States) != 9 || r.Artifact == "" {
		t.Fatalf("release %+v", r)
	}
	ro := decode[RolloutResponse](t, e.wantStatus("GET", "/api/v1/releases/1.5.0/rollout", owner, nil, 200))
	if len(ro.Devices) != 1 {
		t.Fatalf("rollout %+v", ro)
	}
	d := ro.Devices[0]
	if d.Hostname != "DR-LAPTOP-03" || d.State != "failed" || d.StateText != "Failed" || !strings.Contains(d.ReasonText, "SHA-256") ||
		d.NotSeen || !d.Target || d.Pin != "1.5.0" || d.LastReportedAt == nil || d.Since == nil {
		t.Fatalf("rollout device %+v", d)
	}
	e.wantStatus("GET", "/api/v1/releases/9.9.9/rollout", owner, nil, http.StatusNotFound)
	// A device whose target the release is and that never reported is "not seen".
	e.pin(e.dev.ID, "1.5.0")
	ro = decode[RolloutResponse](t, e.wantStatus("GET", "/api/v1/releases/1.5.0/rollout", owner, nil, 200))
	var seen bool
	for _, d := range ro.Devices {
		if d.DeviceID == e.dev.ID {
			seen = true
			if !d.NotSeen || d.State != "not_seen" || d.StateText != "Not seen" || d.LastReportedAt != nil {
				t.Errorf("never reported: %+v", d)
			}
		}
	}
	if !seen || ro.Release.States["not_seen"] != 1 {
		t.Fatalf("pinned device not in the rollout: %+v", ro)
	}
	// Withdrawn, and one device runs it without a word about it: it is listed and counted as
	// running, not by state, and both routes count alike.
	e.pin(e.dev.ID, "")
	if err := e.st.AgentUpsertPresence(context.Background(), e.dev.ID, store.Presence{ReceivedAt: e.clk.Now(), ServiceState: "idle", AgentVersion: "1.5.0"}); err != nil {
		t.Fatal(err)
	}
	e.wantStatus("PATCH", "/api/v1/releases/1.5.0", owner, map[string]any{"withdrawn": true}, 200)
	ro = decode[RolloutResponse](t, e.wantStatus("GET", "/api/v1/releases/1.5.0/rollout", owner, nil, 200))
	r = decode[ReleasesResponse](t, e.wantStatus("GET", "/api/v1/releases", owner, nil, 200)).Releases[0]
	if len(ro.Devices) != 2 || ro.Release.Running != 1 || r.Running != 1 || ro.Release.States["not_seen"] != 0 || !maps.Equal(ro.Release.States, r.States) {
		t.Fatalf("a device that only runs it: rollout %+v, list %+v", ro, r)
	}
}

// Promote and withdraw: one audit row each, nothing on a repeat, a withdrawn release cannot be
// promoted (409) and an unknown version is 404; the body must say one change.
func TestReleasePromoteAndWithdraw(t *testing.T) {
	e := newEnv(t, updatesOn...)
	owner := e.login("admin", pw)
	p := decode[ReleasePatchResponse](t, e.wantStatus("PATCH", "/api/v1/releases/1.5.0", owner, map[string]any{"channel": "stable"}, 200))
	if !p.Changed || p.Channel != "stable" || p.PromotedAt == nil {
		t.Fatalf("promote %+v", p)
	}
	if p = decode[ReleasePatchResponse](t, e.wantStatus("PATCH", "/api/v1/releases/1.5.0", owner, map[string]any{"channel": "stable"}, 200)); p.Changed {
		t.Fatalf("a second promote changed something: %+v", p)
	}
	w := decode[ReleasePatchResponse](t, e.wantStatus("PATCH", "/api/v1/releases/1.5.0", owner, map[string]any{"withdrawn": true}, 200))
	if !w.Changed || !w.Withdrawn || w.WithdrawnAt == nil {
		t.Fatalf("withdraw %+v", w)
	}
	if n := len(e.auditOf("release.promote", "")) + len(e.auditOf("release.withdraw", "")); n != 2 {
		t.Errorf("%d promote/withdraw audit rows, want 2", n)
	}
	e.wantStatus("PATCH", "/api/v1/releases/9.9.9", owner, map[string]any{"withdrawn": true}, http.StatusNotFound)
	for _, bad := range []any{map[string]any{}, map[string]any{"channel": "pilot"}, map[string]any{"withdrawn": false},
		map[string]any{"channel": "stable", "withdrawn": true}, map[string]any{"version": "1.5.0"}} {
		e.wantStatus("PATCH", "/api/v1/releases/1.5.0", owner, bad, http.StatusBadRequest)
	}
	// A pilot release withdrawn first cannot be promoted.
	e2 := newEnv(t, updatesOn...)
	o2 := e2.login("admin", pw)
	e2.wantStatus("PATCH", "/api/v1/releases/1.5.0", o2, map[string]any{"withdrawn": true}, 200)
	b := e2.wantStatus("PATCH", "/api/v1/releases/1.5.0", o2, map[string]any{"channel": "stable"}, http.StatusConflict)
	if _, reason, _ := m4Reason(t, b); reason != "withdrawn" {
		t.Fatalf("promote withdrawn: %s", b)
	}
	// ... and is pinned by nobody.
	b = e2.wantStatus("PUT", "/api/v1/devices/"+e2.dev.ID+"/update/pin", o2, PinRequest{Version: "1.5.0"}, http.StatusBadRequest)
	if !strings.Contains(string(b), "withdrawn") {
		t.Fatalf("pin withdrawn: %s", b)
	}
}

// Scan now signals release-check and answers at once; the rejected files come by name only.
func TestReleaseScanAndRejected(t *testing.T) {
	var scans atomic.Int32
	e := newEnv(t, func(s *Service) {
		s.Fleet.Releases = &health.Releases{Scan: rejectedScan, Store: s.Store, Clock: s.Clock, ScanNow: func() { scans.Add(1) }}
	})
	owner := e.login("admin", pw)
	sr := decode[ScanResponse](t, e.wantStatus("POST", "/api/v1/releases/scan", owner, nil, http.StatusAccepted))
	if !sr.Started || scans.Load() != 1 {
		t.Fatalf("scan %+v, %d signals", sr, scans.Load())
	}
	rj := decode[RejectedResponse](t, e.wantStatus("GET", "/api/v1/releases/rejected", owner, nil, 200))
	if !rj.UpdatesEnabled || rj.Files != 1 || len(rj.Rejected) != 1 || rj.ScannedAt == nil || rj.Unreadable {
		t.Fatalf("rejected %+v", rj)
	}
	f := rj.Rejected[0]
	if f.File != "CryoBackup-9.9.9.manifest.json" || f.Reason != "unknown_key" || f.FileID != jobs.ReleaseFileID(f.File) || f.Detail == "" {
		t.Fatalf("rejected file %+v", f)
	}
	// A console that runs no release-check cannot scan now, and says so.
	e3 := newEnv(t, func(s *Service) { s.Fleet.Releases = &health.Releases{Scan: rejectedScan} })
	b := e3.wantStatus("POST", "/api/v1/releases/scan", e3.login("admin", pw), nil, http.StatusConflict)
	if _, reason, _ := m4Reason(t, b); reason != "scan_unavailable" {
		t.Fatalf("scan without a job: %s", b)
	}
}

// The device routes: the pin takes only a registered, offered release ("" follows the ring), the
// held pin is said in words, Update now without a target is a 409 that says why, Retry needs a
// blocked version, and a repeated idempotency key replays the command.
func TestDeviceUpdateRoutes(t *testing.T) {
	e := newEnv(t, updatesOn...)
	owner := e.login("admin", pw)
	dev := e.dev.ID
	base := "/api/v1/devices/" + dev + "/update"

	// No target on the stable ring: Update now is a 409 that says why.
	b := e.wantStatus("POST", base+"/now", owner, nil, http.StatusConflict)
	if _, reason, detail := m4Reason(t, b); reason != "no_release_target" || !strings.Contains(detail, "stable ring") {
		t.Fatalf("update now without a target: %s", b)
	}
	// Pin: unregistered and malformed versions are 400s; a registered one pins.
	e.wantStatus("PUT", base+"/pin", owner, PinRequest{Version: "9.9.9"}, http.StatusBadRequest)
	e.wantStatus("PUT", base+"/pin", owner, PinRequest{Version: "latest"}, http.StatusBadRequest)
	pr := decode[PinResponse](t, e.wantStatus("PUT", base+"/pin", owner, PinRequest{Version: "1.5.0"}, 200))
	if !pr.Changed || pr.Pin != "1.5.0" {
		t.Fatalf("pin %+v", pr)
	}
	u := decode[DeviceUpdateResponse](t, e.wantStatus("GET", base, owner, nil, 200))
	if u.Pin != "1.5.0" || u.Target != "1.5.0" || u.Held != "" || u.State != "not_seen" || u.StateText != "Not seen" || len(u.Blocked) != 0 {
		t.Fatalf("pinned device %+v", u)
	}
	// Running something newer than its target, it is offered nothing, and Update now says that.
	running := func(v string) {
		t.Helper()
		if err := e.st.AgentUpsertPresence(context.Background(), dev, store.Presence{ReceivedAt: e.clk.Now(), ServiceState: "idle", AgentVersion: v}); err != nil {
			t.Fatal(err)
		}
	}
	was := u.AgentVersion
	running("1.6.0")
	b = e.wantStatus("POST", base+"/now", owner, nil, http.StatusConflict)
	if _, reason, detail := m4Reason(t, b); reason != "no_release_target" || !strings.Contains(detail, "runs 1.6.0, newer than its target 1.5.0") {
		t.Fatalf("update now to an older target: %s", b)
	}
	running(was)
	// Update now queues update_agent; the same key replays it, a new one coalesces with it.
	wakes, mu := e.wakes()
	res, body := e.req("POST", base+"/now", owner, nil, "Idempotency-Key", "now-1")
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("update now: %d %s", res.StatusCode, body)
	}
	first := decode[CommandResponse](t, body)
	res, body = e.req("POST", base+"/now", owner, nil, "Idempotency-Key", "now-1")
	if res.StatusCode != http.StatusOK || decode[CommandResponse](t, body).ID != first.ID {
		t.Fatalf("replay: %d %s", res.StatusCode, body)
	}
	if first.Type != store.CommandUpdateAgent || !strings.Contains(string(first.Params), `"1.5.0"`) {
		t.Fatalf("command %+v", first)
	}
	mu.Lock()
	if len(*wakes) != 1 || (*wakes)[0] != dev {
		t.Errorf("wakes %v: a new command wakes the device once", *wakes)
	}
	mu.Unlock()
	if c := decode[CommandResponse](t, e.wantStatus("POST", base+"/now", owner, UpdateNowRequest{IdempotencyKey: "body-key"}, http.StatusOK)); !c.Coalesced || c.ID != first.ID {
		t.Fatalf("a new key while one is in flight: %+v", c)
	}
	if res, b := e.req("POST", base+"/now", owner, UpdateNowRequest{IdempotencyKey: "a"}, "Idempotency-Key", "b"); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("two keys: %d %s", res.StatusCode, b)
	}

	// Retry without a block is a 409 that points at Update now.
	b = e.wantStatus("POST", base+"/retry", owner, nil, http.StatusConflict)
	if _, reason, detail := m4Reason(t, b); reason != "not_blocked" || !strings.Contains(detail, "Update now") {
		t.Fatalf("retry without a block: %s", b)
	}
	// A rollback blocks 1.5.0: the pin is held, Update now says why, Retry clears it.
	e.rollBack(dev, "1.5.0")
	u = decode[DeviceUpdateResponse](t, e.wantStatus("GET", base, owner, nil, 200))
	if u.Held != store.HeldPinBlocked || !strings.Contains(u.HeldText, "Retry update") || u.Target != "" || u.State != "rolled_back" ||
		u.StateText != "Rolled back" || len(u.Blocked) != 1 || !strings.Contains(u.Blocked[0].ReasonText, "never checked in") {
		t.Fatalf("blocked device %+v", u)
	}
	b = e.wantStatus("POST", base+"/now", owner, nil, http.StatusConflict)
	if _, _, detail := m4Reason(t, b); !strings.Contains(detail, "rolled back on this device") {
		t.Fatalf("update now held: %s", b)
	}
	b = e.wantStatus("POST", base+"/retry", owner, RetryRequest{Version: "1.4.9"}, http.StatusConflict)
	if _, reason, detail := m4Reason(t, b); reason != "not_blocked" || !strings.Contains(detail, "1.4.9") {
		t.Fatalf("retry of another version: %s", b)
	}
	e.wantStatus("POST", base+"/retry", owner, RetryRequest{Version: "<script>"}, http.StatusBadRequest) // never echoed
	if res, b := e.req("POST", base+"/retry", owner, "   "); res.StatusCode != http.StatusOK || !strings.Contains(string(b), `"unblocked":true`) {
		t.Fatalf("retry with a blank body: %d %s", res.StatusCode, b) // a blank body is no body: the one block is retried
	}
	// A second attempt rolls back again: a new report, so 1.5.0 is blocked once more.
	if out, err := e.st.AgentRecordUpdateStatus(context.Background(), dev, store.UpdateReport{TargetVersion: "1.5.0", State: "rolled_back",
		Reason: "install_failed", Attempt: 2, Since: e.clk.Now().Add(-time.Minute)}); err != nil || !out.Blocked {
		t.Fatalf("second rollback: %+v %v", out, err)
	}
	rr := decode[RetryResponse](t, e.wantStatus("POST", base+"/retry", owner, nil, http.StatusOK)) // coalesces with the update_agent in flight
	if !rr.Unblocked || rr.Version != "1.5.0" || rr.Type != store.CommandUpdateAgent {
		t.Fatalf("retry %+v", rr)
	}
	if u = decode[DeviceUpdateResponse](t, e.wantStatus("GET", base, owner, nil, 200)); u.Held != "" || u.Target != "1.5.0" || len(u.Blocked) != 0 {
		t.Fatalf("after retry %+v", u)
	}
	// Follow ring clears the pin.
	if pr = decode[PinResponse](t, e.wantStatus("PUT", base+"/pin", owner, PinRequest{Version: ""}, 200)); !pr.Changed || pr.Pin != "" {
		t.Fatalf("clear pin %+v", pr)
	}
	e.wantStatus("GET", "/api/v1/devices/NOPE/update", owner, nil, http.StatusNotFound)
}

// The update state's words come through the API, with msiexec's exit code after install_failed.
func TestDeviceUpdateReasonWords(t *testing.T) {
	e := newEnv(t, updatesOn...)
	owner := e.login("admin", pw)
	code := 1603
	if _, err := e.st.AgentRecordUpdateStatus(context.Background(), e.dev.ID, store.UpdateReport{TargetVersion: "1.5.0", State: "failed",
		Reason: "install_failed", InstallExitCode: &code, Attempt: 2, Since: e.clk.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	u := decode[DeviceUpdateResponse](t, e.wantStatus("GET", "/api/v1/devices/"+e.dev.ID+"/update", owner, nil, 200))
	if u.State != "failed" || u.Attempt != 2 || u.InstallExitCode == nil || !strings.HasSuffix(u.ReasonText, "(exit code 1603)") || u.TargetVersion != "1.5.0" {
		t.Fatalf("failed update %+v", u)
	}
	// Failed about the version it runs: its rollback copy is missing.
	if _, err := e.st.AgentRecordUpdateStatus(context.Background(), e.dev.ID, store.UpdateReport{TargetVersion: u.AgentVersion, State: "failed",
		Reason: "internal", Attempt: 1, Since: e.clk.Now()}); err != nil {
		t.Fatal(err)
	}
	u = decode[DeviceUpdateResponse](t, e.wantStatus("GET", "/api/v1/devices/"+e.dev.ID+"/update", owner, nil, 200))
	if u.State != "failed" || u.ReasonText != state.UpdateCopyLostWords {
		t.Fatalf("lost rollback copy %+v", u)
	}
}
