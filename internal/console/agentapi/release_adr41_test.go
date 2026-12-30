package agentapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// releaseEnv is a harness with updates on: a releases directory, a signing key that lives only
// in this test, and one enrolled device on the stable ring.
type releaseEnv struct {
	*harness
	priv ed25519.PrivateKey
	keys []release.PublicKey
	dev  string
	tok  string
}

func newReleaseEnv(t *testing.T) *releaseEnv {
	t.Helper()
	h := newHarness(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := release.NewPublicKey(pub)
	h.svc.ReleasesDir = t.TempDir()
	e := h.enrolled()
	return &releaseEnv{harness: h, priv: priv, keys: []release.PublicKey{k}, dev: e.DeviceID, tok: string(e.DeviceToken)}
}

// publish writes a signed release into the releases directory, registers it the way the
// release-check job does and moves it to channel. It returns the manifest bytes and the MSI.
func (e *releaseEnv) publish(version, channel string) ([]byte, []byte) {
	e.t.Helper()
	msi := bytes.Repeat([]byte("MSI-"+version+"|"), 3000)
	sum := sha256.Sum256(msi)
	name := "CryoBackup-" + version + ".msi"
	m := release.Manifest{Format: release.ManifestFormat, Product: release.Product, Version: version,
		ReleasedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), MinWindowsBuild: 17763, ResticVersion: "0.18.1",
		ResticSHA256: strings.Repeat("c", 64), Notes: "fixes <backup> & restore",
		Artifacts: []release.Artifact{{Name: name, Kind: release.ArtifactKindMSI, Size: int64(len(msi)), SHA256: hex.EncodeToString(sum[:])}}}
	raw, err := m.Marshal() // indented with a final newline, < > & unescaped: what cryo-release signs
	if err != nil {
		e.t.Fatal(err)
	}
	sig, err := release.Sign(e.priv, raw)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.svc.ReleasesDir, name), msi, 0o600); err != nil {
		e.t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := e.st.RegisterRelease(ctx, store.ReleaseRegistration{Manifest: raw, Signature: sig, ArtifactRef: name}); err != nil {
		e.t.Fatal(err)
	}
	if channel == store.ReleaseChannelStable {
		if _, _, err := e.st.PromoteRelease(ctx, store.ScopeAll(), version, store.AuditActor{Username: "test"}); err != nil {
			e.t.Fatal(err)
		}
	}
	return raw, msi
}

func (e *releaseEnv) ask(current string) resp {
	e.t.Helper()
	return e.get(api.RouteRelease+"?"+api.QueryCurrentVersion+"="+current, e.tok)
}

// get is a GET that first moves the clock past the per-device rate limit of the release routes
// (TestReleaseArtifactRateLimit tests the limit itself).
func (e *releaseEnv) get(path, token string, hdr ...string) resp {
	e.t.Helper()
	e.clk.Advance(15 * time.Second)
	return e.do("GET", path, token, nil, hdr...)
}

func TestReleaseOfferMatrix(t *testing.T) {
	e := newReleaseEnv(t)
	if r := e.ask("0.4.2"); r.code != http.StatusNoContent || len(r.body) != 0 {
		t.Fatalf("nothing registered: %d %s", r.code, r.body)
	}
	raw, _ := e.publish("0.5.0", store.ReleaseChannelStable)
	r := e.ask("0.4.2")
	if r.code != http.StatusOK {
		t.Fatalf("older agent: %d %s", r.code, r.body)
	}
	var got api.ReleaseResponse
	r.json(t, &got)
	if got.Version != "0.5.0" || got.Channel != api.ChannelStable || got.ResticVersion != "0.18.1" {
		t.Fatalf("response = %+v", got)
	}
	// Byte for byte after a real HTTP round trip, and it verifies with the release key.
	if !bytes.Equal(got.Manifest, raw) || !bytes.HasSuffix(got.Manifest, []byte("}\n")) || !bytes.Contains(got.Manifest, []byte("<backup> & restore")) {
		t.Fatalf("manifest bytes changed on the way:\n%q\nwant\n%q", got.Manifest, raw)
	}
	if _, err := release.Verify(e.keys, got.Manifest, got.Signature); err != nil {
		t.Fatalf("the served manifest does not verify: %v", err)
	}
	for _, cur := range []string{"0.5.0", "0.5.1", "1.0.0"} {
		if r := e.ask(cur); r.code != http.StatusNoContent {
			t.Errorf("current %s: %d, want 204 (not newer)", cur, r.code)
		}
	}
	for _, cur := range []string{"", "dev", "v0.4.2", "0.4.2-12-gabc", "0.0.0.217", "00.4.2"} {
		if r := e.ask(cur); r.code != http.StatusNoContent {
			t.Errorf("development build %q: %d, want 204", cur, r.code)
		}
	}
	// The stable device is never offered a pilot release; compare by version (0.5.10 > 0.5.9).
	e.publish("0.6.0", store.ReleaseChannelPilot)
	if r := e.ask("0.5.0"); r.code != http.StatusNoContent {
		t.Fatalf("stable device offered the pilot release: %d %s", r.code, r.body)
	}
	e.publish("0.5.9", store.ReleaseChannelStable)
	e.publish("0.5.10", store.ReleaseChannelStable)
	r = e.ask("0.5.0")
	r.json(t, &got)
	if r.code != http.StatusOK || got.Version != "0.5.10" {
		t.Fatalf("newest by version: %d %s", r.code, got.Version)
	}
	// Withdrawn: the next newest.
	if _, _, err := e.st.WithdrawRelease(context.Background(), store.ScopeAll(), "0.5.10", store.AuditActor{Username: "test"}); err != nil {
		t.Fatal(err)
	}
	r = e.ask("0.5.0")
	r.json(t, &got)
	if r.code != http.StatusOK || got.Version != "0.5.9" {
		t.Fatalf("after withdrawing 0.5.10: %d %s", r.code, got.Version)
	}
	// Pinned to the pilot 0.6.0.
	if _, _, err := e.st.SetDevicePinAudited(context.Background(), store.ScopeAll(), e.dev, "0.6.0", store.AuditActor{Username: "test"}); err != nil {
		t.Fatal(err)
	}
	r = e.ask("0.5.9")
	r.json(t, &got)
	if r.code != http.StatusOK || got.Version != "0.6.0" || got.Channel != api.ChannelPilot {
		t.Fatalf("pinned: %d %+v", r.code, got)
	}
	// A pin always wins: pinned to a withdrawn release, the device is offered nothing, not the
	// ring's 0.5.9; the same for an unregistered pin.
	if _, _, err := e.st.WithdrawRelease(context.Background(), store.ScopeAll(), "0.6.0", store.AuditActor{Username: "test"}); err != nil {
		t.Fatal(err)
	}
	if r := e.ask("0.5.0"); r.code != http.StatusNoContent {
		t.Fatalf("pinned to a withdrawn release: %d %s, want 204", r.code, r.body)
	}
	unreg := "0.9.0"
	if _, err := e.st.UpdateDevice(context.Background(), store.ScopeAll(), e.dev, store.DeviceUpdate{TargetVersion: &unreg}); err != nil {
		t.Fatal(err)
	}
	if r := e.ask("0.5.0"); r.code != http.StatusNoContent {
		t.Fatalf("pinned to an unregistered version: %d, want 204", r.code)
	}
	e.publish("0.7.0", store.ReleaseChannelPilot)
	if _, _, err := e.st.SetDevicePinAudited(context.Background(), store.ScopeAll(), e.dev, "0.7.0", store.AuditActor{Username: "test"}); err != nil {
		t.Fatal(err)
	}
	r = e.ask("0.5.9")
	r.json(t, &got)
	if r.code != http.StatusOK || got.Version != "0.7.0" {
		t.Fatalf("pinned to 0.7.0: %d %+v", r.code, got)
	}
	// Policy carries the target, informationally.
	var pol api.PolicyResponse
	pr := e.get(api.RoutePolicy, e.tok)
	pr.json(t, &pol)
	if pr.code != http.StatusOK || pol.ReleaseTarget != "0.7.0" {
		t.Fatalf("policy release_target = %q (%d)", pol.ReleaseTarget, pr.code)
	}
	// Updates off: nothing is offered, whatever is registered.
	e.svc.ReleasesDir = ""
	if r := e.ask("0.4.2"); r.code != http.StatusNoContent {
		t.Fatalf("updates off: %d", r.code)
	}
	pr = e.get(api.RoutePolicy, e.tok)
	pol = api.PolicyResponse{}
	pr.json(t, &pol)
	if pol.ReleaseTarget != "" {
		t.Fatalf("updates off: policy release_target = %q", pol.ReleaseTarget)
	}
	// Device token only.
	if r := e.get(api.RouteRelease+"?current=0.4.2", ""); r.code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", r.code)
	}
}

func TestHeartbeatStoresTheUpdateStateAndBlocksARollback(t *testing.T) {
	e := newReleaseEnv(t)
	e.publish("0.5.0", store.ReleaseChannelStable)
	ctx := context.Background()
	beat := func(u *api.UpdateStatus) {
		t.Helper()
		e.clk.Advance(time.Minute) // past the heartbeat limit
		hb := hbReq(e.harness)
		hb.Update = u
		if r := e.do("POST", api.RouteHeartbeat, e.tok, hb); r.code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", r.code, r.body)
		}
	}
	since := e.clk.Now().Add(-time.Minute)
	beat(&api.UpdateStatus{TargetVersion: "0.5.0", State: api.UpdateWaiting, Reason: api.UpdateReasonWindow, Since: since, Attempt: 1})
	info, err := e.st.DeviceUpdateStatus(ctx, store.ScopeAll(), e.dev)
	if err != nil || info.Status.State != "waiting" || info.Status.Reason != "window" || !info.Status.Since.Equal(since) {
		t.Fatalf("after waiting: %+v %v", info, err)
	}
	// Absent: the agent has nothing to report any more (its release was withdrawn). A final result stays, an
	// install's outcome is still to come, and anything else would be wrong for good on the page and in the digest.
	for _, tc := range []struct {
		state  api.UpdateState
		reason api.UpdateReason
		want   string
	}{
		{api.UpdateWaiting, api.UpdateReasonWindow, store.UpdateNotSeen},
		{api.UpdateFailed, api.UpdateReasonUnknownKey, store.UpdateNotSeen},
		{api.UpdatePending, "", store.UpdateNotSeen},
		{api.UpdateInstalling, "", "installing"},
		{api.UpdateUpdated, "", "updated"},
	} {
		beat(&api.UpdateStatus{TargetVersion: "0.5.0", State: tc.state, Reason: tc.reason, Since: since, Attempt: 1})
		beat(nil)
		if info, _ = e.st.DeviceUpdateStatus(ctx, store.ScopeAll(), e.dev); info.Status.State != tc.want {
			t.Fatalf("%s, then a heartbeat without update: %q, want %q", tc.state, info.Status.State, tc.want)
		}
	}
	// A missing rollback copy (failed about the version that runs) is stored while updates are on. With updates off
	// it says nothing, and drops what was stored; another failure is stored either way.
	running, dir := hbReq(e.harness).AgentVersion, e.svc.ReleasesDir
	lost := &api.UpdateStatus{TargetVersion: running, State: api.UpdateFailed, Reason: api.UpdateReasonInternal, Since: since, Attempt: 1}
	for _, tc := range []struct {
		dir    string
		report *api.UpdateStatus
		want   string
	}{
		{dir, lost, "failed"},
		{"", lost, store.UpdateNotSeen},
		{"", &api.UpdateStatus{TargetVersion: "0.5.0", State: api.UpdateFailed, Reason: api.UpdateReasonInternal, Since: since, Attempt: 1}, "failed"},
	} {
		e.svc.ReleasesDir = tc.dir
		beat(tc.report)
		if info, _ = e.st.DeviceUpdateStatus(ctx, store.ScopeAll(), e.dev); info.Status.State != tc.want {
			t.Fatalf("updates off %v, failed about %s: %q, want %q", tc.dir == "", tc.report.TargetVersion, info.Status.State, tc.want)
		}
	}
	e.svc.ReleasesDir = dir
	// An invalid update status is refused by the api type before anything is stored.
	e.clk.Advance(time.Minute)
	bad := hbReq(e.harness)
	bad.Update = &api.UpdateStatus{TargetVersion: "0.5.0", State: api.UpdateWaiting, Since: since, Attempt: 1}
	if r := e.do("POST", api.RouteHeartbeat, e.tok, bad); r.code != http.StatusBadRequest {
		t.Fatalf("waiting without a reason: %d", r.code)
	}
	if r := e.ask("0.4.2"); r.code != http.StatusOK {
		t.Fatalf("before the rollback: %d", r.code)
	}
	beat(&api.UpdateStatus{TargetVersion: "0.5.0", State: api.UpdateRolledBack, Reason: api.UpdateReasonNotConfirmed, Since: e.clk.Now(), Attempt: 1})
	if info, _ = e.st.DeviceUpdateStatus(ctx, store.ScopeAll(), e.dev); len(info.Blocks) != 1 || info.Blocks[0].Version != "0.5.0" {
		t.Fatalf("rolled_back did not block: %+v", info)
	}
	if r := e.ask("0.4.2"); r.code != http.StatusNoContent {
		t.Fatalf("a blocked release was offered again: %d", r.code)
	}
}

func TestReleaseArtifactRoute(t *testing.T) {
	e := newReleaseEnv(t)
	_, msi := e.publish("0.5.0", store.ReleaseChannelStable)
	path := api.RouteReleaseArtifact("0.5.0", "CryoBackup-0.5.0.msi")
	r := e.get(path, e.tok)
	if r.code != http.StatusOK || !bytes.Equal(r.body, msi) || r.hdr.Get("Content-Type") != "application/octet-stream" || r.hdr.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("full download: %d %d bytes %v", r.code, len(r.body), r.hdr)
	}
	etag := r.hdr.Get("ETag")
	sum := sha256.Sum256(msi)
	if etag != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Fatalf("ETag = %q", etag)
	}
	// Range resumes a broken transfer; If-Range with the same ETag keeps it a range.
	r = e.get(path, e.tok, "Range", "bytes=100-199")
	if r.code != http.StatusPartialContent || !bytes.Equal(r.body, msi[100:200]) {
		t.Fatalf("range: %d %q", r.code, r.body)
	}
	r = e.get(path, e.tok, "Range", "bytes=1000-", "If-Range", etag)
	if r.code != http.StatusPartialContent || !bytes.Equal(r.body, msi[1000:]) {
		t.Fatalf("if-range, same file: %d", r.code)
	}
	r = e.get(path, e.tok, "Range", "bytes=1000-", "If-Range", `"another"`)
	if r.code != http.StatusOK || !bytes.Equal(r.body, msi) {
		t.Fatalf("if-range, another file: %d, want the whole file", r.code)
	}
	notFound := func(name, p string) {
		t.Helper()
		r := e.get(p, e.tok)
		if r.code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", name, r.code)
			return
		}
		if pe := r.problem(t); pe.Code != api.CodeNotFound {
			t.Errorf("%s: problem %+v", name, pe)
		}
	}
	// A file that sits in the directory but is no registered release's artifact.
	if err := os.WriteFile(filepath.Join(e.svc.ReleasesDir, "other.msi"), msi, 0o600); err != nil {
		t.Fatal(err)
	}
	notFound("another file in the directory", api.RouteReleaseArtifact("0.5.0", "other.msi"))
	notFound("wrong case", api.RouteReleaseArtifact("0.5.0", "cryobackup-0.5.0.msi"))
	notFound("unknown version", api.RouteReleaseArtifact("0.5.1", "CryoBackup-0.5.0.msi"))
	notFound("not a version", api.RouteReleaseArtifact("latest", "CryoBackup-0.5.0.msi"))
	notFound("an encoded separator", api.RouteReleaseArtifact("0.5.0", "../CryoBackup-0.5.0.msi"))
	notFound("a backslash", api.RouteReleaseArtifact("0.5.0", `..\CryoBackup-0.5.0.msi`))
	// A raw dot-dot path never reaches the handler: the router cleans it, and nothing it can
	// name is an artifact.
	if r := e.get(api.PathPrefix+"/release/artifact/0.5.0/../../../release/artifact/0.5.0/x", e.tok); r.code == http.StatusOK {
		t.Errorf("a raw dot-dot path was served: %d", r.code)
	}
	// Size on disk differs from the manifest: refused, not served.
	full := filepath.Join(e.svc.ReleasesDir, "CryoBackup-0.5.0.msi")
	retryFS(t, "truncate the served file", func() error { return os.WriteFile(full, msi[:len(msi)-1], 0o600) })
	notFound("size mismatch on disk", path)
	retryFS(t, "restore the served file", func() error { return os.WriteFile(full, msi, 0o600) })
	if r := e.get(path, e.tok); r.code != http.StatusOK {
		t.Fatalf("restored: %d", r.code)
	}
	// A folder in its place is not a file.
	retryFS(t, "remove the served file", func() error { return removeIfPresent(full) })
	retryFS(t, "put a folder in the file's place", func() error { return os.Mkdir(full, 0o700) })
	notFound("a folder in the file's place", path)
	retryFS(t, "remove the folder", func() error { return removeIfPresent(full) })
	notFound("the file gone", path)
	retryFS(t, "write the file back", func() error { return os.WriteFile(full, msi, 0o600) })
	// Withdrawn: no longer served.
	if _, _, err := e.st.WithdrawRelease(context.Background(), store.ScopeAll(), "0.5.0", store.AuditActor{Username: "test"}); err != nil {
		t.Fatal(err)
	}
	notFound("withdrawn", path)
	// Updates off.
	e.publish("0.6.0", store.ReleaseChannelStable)
	dir := e.svc.ReleasesDir
	e.svc.ReleasesDir = ""
	notFound("updates off", api.RouteReleaseArtifact("0.6.0", "CryoBackup-0.6.0.msi"))
	e.svc.ReleasesDir = dir
	if r := e.get(api.RouteReleaseArtifact("0.6.0", "CryoBackup-0.6.0.msi"), ""); r.code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", r.code)
	}
}

// The artifact limit is per device, like the other agent routes.
func TestReleaseArtifactRateLimit(t *testing.T) {
	e := newReleaseEnv(t)
	e.publish("0.5.0", store.ReleaseChannelStable)
	path := api.RouteReleaseArtifact("0.5.0", "CryoBackup-0.5.0.msi")
	for i := 0; i < releaseArtifactPerMinute; i++ {
		if r := e.do("GET", path, e.tok, nil, "Range", "bytes=0-0"); r.code != http.StatusPartialContent {
			t.Fatalf("request %d: %d", i+1, r.code)
		}
	}
	if r := e.do("GET", path, e.tok, nil); r.code != http.StatusTooManyRequests || r.hdr.Get("Retry-After") == "" {
		t.Fatalf("over the limit: %d", r.code)
	}
}
