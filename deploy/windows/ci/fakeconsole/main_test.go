package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/agent/updater"
	"github.com/c2tech-sys/cryobackup/internal/agent/uplink"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// The routes are checked with the agent's own code: its uplink client and its
// updater, which here runs against fakes only for Authenticode, msi.dll and
// Task Scheduler (selfupdate.ps1 runs the real ones on the CI runner).

const enrollToken = "enroll-token-for-tests"

type fixture struct {
	t    *testing.T
	srv  *httptest.Server
	keys []release.PublicKey
	msi  map[string][]byte
}

func newFixture(t *testing.T, versions ...string) *fixture {
	t.Helper()
	priv, pub, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, keys: []release.PublicKey{pub}, msi: map[string][]byte{}}
	dir := t.TempDir()
	for _, v := range versions {
		msi := bytes.Repeat([]byte("MSI "+v+" "), 5000)
		sum := sha256.Sum256(msi)
		stem := "cryobackup-agent-" + v
		man, err := release.Manifest{
			Format: release.ManifestFormat, Product: release.Product, Version: v, ReleasedAt: time.Now().UTC(),
			MinWindowsBuild: 10240, ResticVersion: "0.19.1", ResticSHA256: strings.Repeat("ab", 32),
			Artifacts: []release.Artifact{{Name: stem + ".msi", Kind: release.ArtifactKindMSI, Size: int64(len(msi)), SHA256: hex.EncodeToString(sum[:])}},
		}.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		sig, err := release.Sign(priv, man)
		if err != nil {
			t.Fatal(err)
		}
		f.msi[v] = msi
		for name, b := range map[string][]byte{stem + ".msi": msi, stem + ".manifest.json": man, stem + ".manifest.sig": []byte(sig + "\n")} {
			if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	h, err := newConsole(enrollToken, dir)
	if err != nil {
		t.Fatal(err)
	}
	f.srv = httptest.NewServer(h)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) client(version string) *uplink.Client {
	f.t.Helper()
	c, err := uplink.New(uplink.Options{BaseURL: f.srv.URL, Token: func() string { return deviceToken }, InsecureLab: true, AgentVersion: version})
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fixture) ci(path string) {
	f.t.Helper()
	resp, err := http.Post(f.srv.URL+"/ci/"+path, "", nil)
	if err != nil {
		f.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		f.t.Fatalf("POST /ci/%s: %d", path, resp.StatusCode)
	}
}

func (f *fixture) state() state {
	f.t.Helper()
	resp, err := http.Get(f.srv.URL + "/ci/state")
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	var st state
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		f.t.Fatal(err)
	}
	return st
}

func heartbeatOf(version string, u *api.UpdateStatus) api.HeartbeatRequest {
	return api.HeartbeatRequest{AgentVersion: version, DeviceTime: time.Now(), ServiceState: api.ServicePaused, Update: u}
}

// The enrollment is what the agent accepts, and with the update routes on its
// policy is paused; without -releases it is the smoke test's console.
func TestEnrollAndTheSmokeConsole(t *testing.T) {
	enroll := func(url, token string) (api.EnrollResponse, error) {
		c, err := uplink.New(uplink.Options{BaseURL: url, InsecureLab: true})
		if err != nil {
			t.Fatal(err)
		}
		return c.Enroll(context.Background(), token, api.EnrollRequest{})
	}
	f := newFixture(t, "0.9.1")
	got, err := enroll(f.srv.URL, enrollToken)
	if err != nil || got.DeviceID != DeviceID || !got.Policy.Paused {
		t.Fatalf("enroll with updates: %+v, %v", got.Redacted(), err)
	}
	if err := got.Policy.Policy.Validate(); err != nil {
		t.Fatalf("policy: %v", err)
	}
	if _, err := enroll(f.srv.URL, "another"); err == nil {
		t.Fatal("a wrong token enrolled")
	}

	h, err := newConsole(enrollToken, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	if got, err := enroll(srv.URL, enrollToken); err != nil || got.Policy.Paused {
		t.Fatalf("smoke enroll: paused=%v, %v", got.Policy.Paused, err)
	}
	for _, p := range []string{api.RouteHeartbeat, api.RouteRelease, "/ci/state"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("smoke console answers %s with %d, want 503", p, resp.StatusCode)
		}
	}
}

// Every device route needs the device token.
func TestDeviceRoutesNeedTheDeviceToken(t *testing.T) {
	f := newFixture(t, "0.9.1")
	for _, p := range []string{api.RoutePolicy, api.RouteCommands, api.RouteRelease, api.RouteReleaseArtifact("0.9.1", "cryobackup-agent-0.9.1.msi")} {
		resp, err := http.Get(f.srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s without a token: %d", p, resp.StatusCode)
		}
	}
}

// Heartbeats are recorded, a held version is turned away, and a report is
// kept once per change.
func TestHeartbeatHoldAndReports(t *testing.T) {
	f := newFixture(t, "0.9.1", "0.9.2")
	ctx := context.Background()
	n, n1 := f.client("0.9.1"), f.client("0.9.2")
	failed := &api.UpdateStatus{TargetVersion: "0.9.2", State: api.UpdateFailed, Reason: api.UpdateReasonHashMismatch, Since: time.Now().UTC(), Attempt: 1}
	for _, u := range []*api.UpdateStatus{nil, failed, failed} {
		if _, err := n.Heartbeat(ctx, heartbeatOf("0.9.1", u)); err != nil {
			t.Fatal(err)
		}
	}
	f.ci("hold?version=0.9.2")
	if _, err := n1.Heartbeat(ctx, heartbeatOf("0.9.2", nil)); err == nil {
		t.Fatal("a held version's heartbeat was accepted")
	}
	st := f.state()
	if st.Heartbeats["0.9.1"] != 3 || st.Heartbeats["0.9.2"] != 0 || st.Requests["0.9.2"] != 1 || st.Refused != 1 {
		t.Fatalf("counts: %+v", st)
	}
	if len(st.Reports) != 1 || st.Reports[0].Seq != 1 || st.Reports[0].Update.Reason != api.UpdateReasonHashMismatch {
		t.Fatalf("reports: %+v", st.Reports)
	}
	f.ci("hold?version=")
	if _, err := n1.Heartbeat(ctx, heartbeatOf("0.9.2", nil)); err != nil {
		t.Fatal(err)
	}
}

// A queued command ends the long poll at once, is delivered once and gets its
// result.
func TestCommandLongPoll(t *testing.T) {
	f := newFixture(t, "0.9.1")
	ctx := context.Background()
	c := f.client("0.9.1")
	var got api.CommandsResponse
	var perr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); got, perr = c.PollCommands(ctx, 20*time.Second) }()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	f.ci("command?type=update_agent&version=0.9.2")
	wg.Wait()
	if perr != nil || len(got.Commands) != 1 || time.Since(start) > 10*time.Second {
		t.Fatalf("poll: %+v, %v", got, perr)
	}
	cmd := got.Commands[0]
	if err := cmd.Validate(); err != nil || cmd.Type != api.CommandUpdateAgent {
		t.Fatalf("command: %+v, %v", cmd, err)
	}
	if err := c.CommandResult(ctx, cmd.ID, api.CommandResultRequest{Status: api.CommandSucceeded, Result: json.RawMessage(`{"check":"started"}`)}); err != nil {
		t.Fatal(err)
	}
	if st := f.state(); st.Pending != 0 || len(st.Commands) != 1 || st.Commands[0].Status != string(api.CommandSucceeded) {
		t.Fatalf("state: %+v", st)
	}
	if again, err := c.PollCommands(ctx, 0); err != nil || len(again.Commands) != 0 {
		t.Fatalf("delivered twice: %+v, %v", again, err)
	}
}

// GET /release carries the exact signed bytes; a tampered manifest fails the
// agent's verification; the artifact honours Range.
func TestReleaseAndArtifact(t *testing.T) {
	f := newFixture(t, "0.9.0", "0.9.1", "0.9.2")
	ctx := context.Background()
	c := f.client("0.9.1")
	if _, ok, err := c.GetRelease(ctx, "0.9.1"); ok || err != nil {
		t.Fatalf("nothing offered: ok=%v, %v", ok, err)
	}
	f.ci("offer?version=0.9.2")
	resp, ok, err := c.GetRelease(ctx, "0.9.1")
	if !ok || err != nil {
		t.Fatalf("offer: ok=%v, %v", ok, err)
	}
	m, err := release.Verify(f.keys, resp.Manifest, resp.Signature)
	if err != nil || m.Version != "0.9.2" {
		t.Fatalf("Verify: %v (%s)", err, m.Version)
	}
	if _, ok, err := c.GetRelease(ctx, "0.9.2"); ok || err != nil {
		t.Fatalf("offered to an agent that runs it: ok=%v, %v", ok, err)
	}
	f.ci("offer?version=0.9.2&tamper=manifest")
	resp, _, err = c.GetRelease(ctx, "0.9.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := release.Verify(f.keys, resp.Manifest, resp.Signature); api.ReleaseFailureReason(err) != api.UpdateReasonSignatureInvalid {
		t.Fatalf("tampered manifest: %v", err)
	}
	f.ci("offer?version=0.9.0")
	if _, ok, _ := c.GetRelease(ctx, "0.9.1"); ok {
		t.Fatal("an older release offered without force")
	}
	f.ci("offer?version=0.9.0&force=1")
	if resp, ok, _ := c.GetRelease(ctx, "0.9.1"); !ok || resp.Version != "0.9.0" {
		t.Fatal("force=1 does not offer an older release")
	}

	art, _ := m.MSI()
	var buf bytes.Buffer
	from := art.Size / 2
	n, err := c.DownloadReleaseArtifact(ctx, "0.9.2", art.Name, from, art.Size, func(start int64) (io.Writer, error) {
		if start != from {
			t.Fatalf("the body starts at %d, want %d", start, from)
		}
		return &buf, nil
	})
	if err != nil || n != art.Size-from || !bytes.Equal(buf.Bytes(), f.msi["0.9.2"][from:]) {
		t.Fatalf("range download: %d bytes, %v", n, err)
	}
	if d := f.state().Downloads; len(d) != 1 || d[0].Range == "" {
		t.Fatalf("downloads: %+v", d)
	}
}

func TestControlRoutesRefuseBadInput(t *testing.T) {
	f := newFixture(t, "0.9.1")
	for _, p := range []string{"offer?version=9.9.9", "offer?version=0.9.1&tamper=x", "command?type=update_agent", "command?type=nope"} {
		resp, err := http.Post(f.srv.URL+"/ci/"+p, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /ci/%s: %d, want 400", p, resp.StatusCode)
		}
	}
}

// ---- the agent's updater against this console ----------------------------------

type idleHost struct{}

func (idleHost) Idle() bool                                    { return true }
func (idleHost) BackupDueWithin(time.Time, time.Duration) bool { return false }
func (idleHost) InUpdateWindow(time.Time) bool                 { return true }
func (idleHost) Hold() bool                                    { return true }
func (idleHost) Release()                                      {}

type recordedTasks struct{ created []string }

func (r *recordedTasks) Create(_ context.Context, name string, _ updater.TaskDef) error {
	r.created = append(r.created, name)
	return nil
}
func (r *recordedTasks) Delete(context.Context, string) error { return nil }
func (r *recordedTasks) Persist(string) error                 { return nil }
func (r *recordedTasks) PersistInstall() error                { return nil }

// The refusals of selfupdate.ps1 in its order, then the hand-off: each offer
// ends in the state and reason the script waits for, in one agent that stays
// updatable.
func TestTheAgentsUpdaterReportsWhatTheScriptWaitsFor(t *testing.T) {
	f := newFixture(t, "0.9.0", "0.9.1", "0.9.2")
	ctx := context.Background()
	c := f.client("0.9.1")
	layout := config.Layout{Root: t.TempDir()}
	paths := updater.Paths{Layout: layout}
	if err := os.MkdirAll(paths.CurrentDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.CurrentDir(), "cryobackup-agent-0.9.1.msi"), f.msi["0.9.1"], 0o600); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "cryo-agent.exe")
	if err := os.WriteFile(exe, []byte("agent"), 0o600); err != nil {
		t.Fatal(err)
	}
	tasks := &recordedTasks{}
	u := updater.New(updater.Options{
		Paths: paths, StateDir: layout.Root, Mode: updater.Mode{On: true},
		Trust:   updater.Trust{Version: "0.9.1", Keys: f.keys, Publisher: "Test"},
		Console: c, Host: idleHost{}, Tasks: tasks,
		Auth:       updater.AuthenticodeFunc(func(string, string) error { return nil }),
		MSIVersion: func(string) (string, error) { return "0.9.1", nil },
		OSBuild:    func() int { return 20348 },
		Executable: func() (string, error) { return exe, nil },
	})

	for _, step := range []struct {
		offer, version string
		state          api.UpdateState
		reason         api.UpdateReason
		downloads      int
	}{
		{"version=0.9.2&tamper=manifest", "0.9.2", api.UpdateFailed, api.UpdateReasonSignatureInvalid, 0},
		{"version=0.9.2&tamper=artifact", "0.9.2", api.UpdateFailed, api.UpdateReasonHashMismatch, 1},
		{"version=0.9.0&force=1", "0.9.0", api.UpdateFailed, api.UpdateReasonDowngradeRefused, 1},
		{"version=0.9.2", "0.9.2", api.UpdateInstalling, "", 2},
	} {
		f.ci("offer?" + step.offer)
		mark := len(f.state().Reports)
		if err := u.RequestCheck(step.version); err != nil {
			t.Fatal(err)
		}
		u.Check(ctx, true) // what Run does on the update_agent command
		u.Advance(ctx)
		if _, err := c.Heartbeat(ctx, heartbeatOf("0.9.1", u.Status())); err != nil {
			t.Fatal(err)
		}
		st := f.state()
		if len(st.Reports) != mark+1 {
			t.Fatalf("%s: %d new reports, want 1", step.offer, len(st.Reports)-mark)
		}
		got := st.Reports[mark].Update
		if got.TargetVersion != step.version || got.State != step.state || got.Reason != step.reason {
			t.Fatalf("%s: reported %s %s %s", step.offer, got.TargetVersion, got.State, got.Reason)
		}
		if len(st.Downloads) != step.downloads {
			t.Fatalf("%s: %d downloads, want %d", step.offer, len(st.Downloads), step.downloads)
		}
		if step.state == api.UpdateFailed {
			if len(tasks.created) != 0 {
				t.Fatalf("%s: tasks registered: %v", step.offer, tasks.created)
			}
			if _, err := os.Stat(paths.Handoff()); err == nil {
				t.Fatalf("%s: a hand-off record exists", step.offer)
			}
			if left, _ := os.ReadDir(paths.StagingDir()); len(left) != 0 {
				t.Fatalf("%s: staging holds %d file(s)", step.offer, len(left))
			}
		}
	}
	if len(tasks.created) != 2 || tasks.created[0] != updater.TaskGuard || tasks.created[1] != updater.TaskInstall {
		t.Fatalf("tasks: %v", tasks.created)
	}
}
