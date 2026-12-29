package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/commands"
	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/agent/scheduler"
	"github.com/c2tech-sys/cryobackup/internal/agent/updater"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/policy"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// The self-update inside the agent (ADR 0041): update_agent's answer, the
// heartbeat's Update field, the hold, the waiting rules' view of the schedule.

func commandReason(t *testing.T, res api.CommandResultRequest) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(res.Result, &m)
	s, _ := m["reason"].(string)
	return s
}

// An agent whose self-update is off (this test binary carries no release key)
// answers update_agent as failed with self_update_off, never silently.
func TestUpdateAgentIsRefusedWhenSelfUpdateIsOff(t *testing.T) {
	fc := newFakeConsole(t)
	fakerestic.Use(t, "backup_ok")
	o := fakeOptions(t, enroll(t, fc))
	start(t, o)
	c := command(1, api.CommandUpdateAgent, `{"version":"0.5.0"}`)
	fc.enqueue(c)
	waitFor(t, "the update_agent result", 20*time.Second, func() bool { return len(fc.commandResults(c.ID)) > 0 })
	res := fc.commandResults(c.ID)[0]
	if res.Status != api.CommandFailed || commandReason(t, res) != commands.ReasonSelfUpdateOff {
		t.Fatalf("update_agent result %+v (%s), want failed/self_update_off", res, res.Result)
	}
	for _, hb := range fc.heartbeatList() {
		if hb.Update != nil {
			t.Fatalf("an agent with self-update off reported %+v", *hb.Update)
		}
	}
}

// A status persisted in update\state.json is reported after a restart.
func TestHeartbeatCarriesThePersistedUpdateStatus(t *testing.T) {
	fc := newFakeConsole(t)
	fakerestic.Use(t, "backup_ok")
	dir := enroll(t, fc)
	l := config.Layout{Root: dir}
	_ = os.MkdirAll(l.UpdateDir(), 0o700)
	since := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	st := updater.State{Status: &api.UpdateStatus{TargetVersion: "0.5.0", State: api.UpdateRolledBack,
		Reason: api.UpdateReasonNotConfirmed, Since: since, Attempt: 2}}
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(l.UpdateDir(), "state.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	start(t, fakeOptions(t, dir))
	waitFor(t, "a heartbeat", 20*time.Second, func() bool { return len(fc.heartbeatList()) > 0 })
	u := fc.heartbeatList()[0].Update
	if u == nil || u.TargetVersion != "0.5.0" || u.State != api.UpdateRolledBack || u.Reason != api.UpdateReasonNotConfirmed ||
		u.Attempt != 2 || !u.Since.Equal(since) {
		t.Fatalf("heartbeat update %+v", u)
	}
}

// One-shot check-in reports the status and changes nothing.
func TestCheckInReportsTheStatusAndTouchesNothing(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	l := config.Layout{Root: dir}
	_ = os.MkdirAll(l.UpdateDir(), 0o700)
	st := updater.State{Status: &api.UpdateStatus{TargetVersion: "0.5.0", State: api.UpdateInstalling, Since: time.Now().UTC(), Attempt: 1}}
	b, _ := json.Marshal(st)
	_ = os.WriteFile(filepath.Join(l.UpdateDir(), "state.json"), b, 0o600)
	rec := updater.Handoff{ID: "00000000000000aa", Phase: updater.PhaseInstalled, From: "0.4.2", To: "dev", Attempt: 1}
	pb, _ := json.Marshal(rec)
	_ = os.WriteFile(filepath.Join(l.UpdateDir(), "handoff.json"), pb, 0o600)
	o := fakeOptions(t, dir)
	if err := CheckIn(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	hbs := fc.heartbeatList()
	if len(hbs) != 1 || hbs[0].Update == nil || hbs[0].Update.State != api.UpdateInstalling {
		t.Fatalf("heartbeats %+v", hbs)
	}
	after, _ := os.ReadFile(filepath.Join(l.UpdateDir(), "state.json"))
	if string(after) != string(b) {
		t.Fatal("check-in changed state.json")
	}
	if after, _ := os.ReadFile(filepath.Join(l.UpdateDir(), "handoff.json")); string(after) != string(pb) {
		t.Fatal("check-in changed the hand-off record")
	}
}

func TestUpdateHoldStopsNewRuns(t *testing.T) {
	fc := newFakeConsole(t)
	fakerestic.Use(t, "backup_ok")
	r := start(t, fakeOptions(t, enroll(t, fc)))
	waitFor(t, "the first backup", 30*time.Second, func() bool { return len(fc.closedRuns()) == 1 })
	a := r.a
	h := updateHost{a}
	waitFor(t, "idle", 10*time.Second, h.Idle)
	if !h.Hold() {
		t.Fatal("no hold on an idle agent")
	}
	if _, ok := a.plannerInput(context.Background(), time.Now()); ok {
		t.Fatal("the scheduler may plan during the update hold")
	}
	if ok, why := a.cmdRestore(context.Background(), newULID()); ok || why != commands.ReasonStopping {
		t.Fatalf("a restore during the hold: %v %s", ok, why)
	}
	a.mu.Lock()
	a.forceNow, a.forceAt = true, time.Now()
	a.mu.Unlock()
	a.sched.Notify(scheduler.TriggerCommand)
	time.Sleep(500 * time.Millisecond)
	if n := len(fc.closedRuns()); n != 1 || !h.Idle() {
		t.Fatalf("a backup started during the hold (%d runs)", n)
	}
	h.Release()
	waitFor(t, "the forced backup after the release", 30*time.Second, func() bool { return len(fc.closedRuns()) == 2 })
	// A running backup refuses the hold.
	a.mu.Lock()
	a.running = &activeRun{id: "x"}
	a.mu.Unlock()
	if h.Hold() || h.Idle() {
		t.Fatal("the hold was taken with a run active")
	}
	a.mu.Lock()
	a.running = nil
	a.mu.Unlock()
}

func TestBackupDueWithin(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.Local)
	pol := policy.Default(policy.ClassDesktop)
	pol.Schedule.JitterMinutes = 0
	pol.Schedule.StartupDelayS = 0
	pol.Schedule.Window = ""
	pol.Schedule.FixedTimes = nil
	pol.Schedule.Mode = policy.ModeInterval
	pol.Schedule.IntervalMinutes = 24 * 60
	base := scheduler.Input{Now: now, DeviceID: testDeviceID, Policy: pol, BootAt: now.Add(-48 * time.Hour)}
	// The next slot is the last success + the interval + the device's stable
	// offset (policy.Due); the cases name when the next backup is due.
	interval := 24 * time.Hour
	offset := policy.StableOffset(testDeviceID, time.Hour)
	never := time.Duration(-1)
	cases := []struct {
		name  string
		dueIn time.Duration
		mod   func(*scheduler.Input)
		want  bool
	}{
		{"never backed up: due now", never, nil, true},
		{"due in 15 minutes", 15 * time.Minute, nil, true},
		{"due in 29 minutes", 29 * time.Minute, nil, true},
		{"due in 45 minutes", 45 * time.Minute, nil, false},
		{"just backed up", 23 * time.Hour, nil, false},
		{"running now, the next one far off", 23 * time.Hour, func(in *scheduler.Input) { in.Running = true }, false},
		{"paused", 15 * time.Minute, func(in *scheduler.Input) { in.Paused = true }, false},
	}
	for _, c := range cases {
		in := base
		if c.dueIn != never {
			in.LastSuccess = now.Add(c.dueIn - interval - offset)
			in.LastAttemptStart = in.LastSuccess.Add(-time.Minute)
		}
		if c.mod != nil {
			c.mod(&in)
		}
		if got := backupDueWithin(in, now, updater.BeforeBackup); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A start anywhere in the next 30 minutes counts, not only at now and at
// now + 30 minutes: a backup due in 11 minutes in a window that closes again
// before the 30 minutes are up, and the edges of an overnight window.
func TestBackupDueWithinSeesEveryStartInTheNext30Minutes(t *testing.T) {
	day := func(h, m int) time.Time { return time.Date(2026, 12, 22, h, m, 0, 0, time.Local) }
	pol := policy.Default(policy.ClassDesktop)
	pol.Schedule.JitterMinutes = 0
	pol.Schedule.StartupDelayS = 0
	pol.Schedule.FixedTimes = nil
	pol.Schedule.Mode = policy.ModeInterval
	pol.Schedule.IntervalMinutes = 24 * 60
	interval := 24 * time.Hour
	offset := policy.StableOffset(testDeviceID, time.Hour)
	cases := []struct {
		name   string
		now    time.Time
		window string
		dueIn  time.Duration // when the interval makes the next backup due, from now
		want   bool
	}{
		{"due in 11 minutes, the window closes at +20", day(12, 0), "*/12-12:20", 11 * time.Minute, true},
		{"due in 11 minutes, no window", day(12, 0), "", 11 * time.Minute, true},
		{"due in 31 minutes", day(12, 0), "", 31 * time.Minute, false},
		{"overdue, the overnight window opens in 10 minutes", day(21, 50), "*/22-6", -2 * time.Hour, true},
		{"overdue, the overnight window is open", day(5, 45), "*/22-6", -2 * time.Hour, true},
		{"overdue, the overnight window closed 10 minutes ago", day(6, 10), "*/22-6", -2 * time.Hour, false},
		{"overdue, the overnight window opens in 40 minutes", day(21, 20), "*/22-6", -2 * time.Hour, false},
	}
	for _, c := range cases {
		p := pol
		p.Schedule.Window = c.window
		in := scheduler.Input{Now: c.now, DeviceID: testDeviceID, Policy: p, BootAt: c.now.Add(-48 * time.Hour)}
		in.LastSuccess = c.now.Add(c.dueIn - interval - offset)
		in.LastAttemptStart = in.LastSuccess.Add(-time.Minute)
		if got := backupDueWithin(in, c.now, updater.BeforeBackup); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestUpdateWindowIsDeviceLocal(t *testing.T) {
	fc := newFakeConsole(t)
	r := start(t, fakeOptions(t, enroll(t, fc)))
	h := updateHost{r.a}
	waitFor(t, "the policy", 20*time.Second, func() bool {
		r.a.mu.Lock()
		defer r.a.mu.Unlock()
		return r.a.pol != nil
	})
	if !h.InUpdateWindow(time.Now()) {
		t.Fatal("the default (no window) is not any time")
	}
	r.a.mu.Lock()
	p := *r.a.pol
	p.Policy.Schedule.UpdateWindow = &policy.UpdateWindow{Start: "02:00", End: "04:00"}
	r.a.pol = &p
	r.a.mu.Unlock()
	in := time.Date(2026, 12, 22, 3, 0, 0, 0, time.Local)
	out := time.Date(2026, 12, 22, 5, 0, 0, 0, time.Local)
	if !h.InUpdateWindow(in) || h.InUpdateWindow(out) {
		t.Fatal("the window is not evaluated on local time")
	}
}

// releaseFixture serves a signed release through the agent's fake console.
type releaseFixture struct {
	mu       sync.Mutex
	key      release.PublicKey
	resp     api.ReleaseResponse
	msi      []byte
	releaseQ int
}

func newReleaseFixture(t *testing.T, fc *fakeConsole) *releaseFixture {
	t.Helper()
	priv, pub, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	msi := []byte("MSI:0.5.0\n" + strings.Repeat("x", 50_000))
	sum := sha256.Sum256(msi)
	m := release.Manifest{
		Format: release.ManifestFormat, Product: release.Product, Version: "0.5.0", ReleasedAt: time.Now().UTC().Add(-time.Hour).Truncate(time.Second),
		MinWindowsBuild: 17763, ResticVersion: "0.18.1", ResticSHA256: strings.Repeat("cd", 32),
		Artifacts: []release.Artifact{{Name: "cryobackup-agent-0.5.0.msi", Kind: release.ArtifactKindMSI, Size: int64(len(msi)), SHA256: hex.EncodeToString(sum[:])}},
	}
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := release.Sign(priv, raw)
	if err != nil {
		t.Fatal(err)
	}
	rf := &releaseFixture{key: pub, msi: msi, resp: api.ReleaseResponse{Version: "0.5.0", Channel: api.Channel("pilot"), Manifest: raw, Signature: sig}}
	fc.mu.Lock()
	fc.release = func(w http.ResponseWriter, r *http.Request) {
		rf.mu.Lock()
		defer rf.mu.Unlock()
		if r.URL.Path == api.RouteRelease {
			rf.releaseQ++
			w.Header().Set("Content-Type", api.ContentTypeJSON)
			_ = json.NewEncoder(w).Encode(rf.resp)
			return
		}
		_, _ = w.Write(rf.msi)
	}
	fc.mu.Unlock()
	return rf
}

type recordingTasks struct {
	mu      sync.Mutex
	created map[string]updater.TaskDef
	deleted []string
}

func (r *recordingTasks) Create(_ context.Context, name string, d updater.TaskDef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.created == nil {
		r.created = map[string]updater.TaskDef{}
	}
	r.created[name] = d
	return nil
}

func (r *recordingTasks) Persist(string) error  { return nil }
func (r *recordingTasks) PersistInstall() error { return nil }

func (r *recordingTasks) Delete(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.created, name)
	r.deleted = append(r.deleted, name)
	return nil
}

func (r *recordingTasks) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.created)
}

// updatableOptions are the options of an enrolled agent 0.4.2 that the fake
// console offers release 0.5.0, with everything the hand-off needs in place.
func updatableOptions(t *testing.T, fc *fakeConsole) (Options, *recordingTasks) {
	t.Helper()
	rf := newReleaseFixture(t, fc)
	dir := enroll(t, fc)
	l := config.Layout{Root: dir}
	for _, d := range []string{l.UpdateDir(), l.UpdateCurrentDir()} {
		_ = os.MkdirAll(d, 0o700)
	}
	if err := os.WriteFile(filepath.Join(l.UpdateCurrentDir(), "cryobackup-agent-0.4.2.msi"), []byte("MSI:0.4.2\nold"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "agent.exe")
	_ = os.WriteFile(exe, []byte("agent"), 0o600)
	tasks := &recordingTasks{}
	o := fakeOptions(t, dir)
	o.updateDeps = &updateDeps{
		trust: func() (updater.Trust, updater.Mode) {
			return updater.Trust{Version: "0.4.2", Keys: []release.PublicKey{rf.key}, Publisher: "Pub"}, updater.Mode{On: true}
		},
		auth: updater.AuthenticodeFunc(func(path, pub string) error {
			if pub != "Pub" {
				return updater.ErrPublisherMismatch
			}
			return nil
		}),
		msiVersion: func(path string) (string, error) {
			b, err := os.ReadFile(path)
			if err != nil || !strings.HasPrefix(string(b), "MSI:") {
				return "", errors.New("not an msi")
			}
			v, _, _ := strings.Cut(strings.TrimPrefix(string(b), "MSI:"), "\n")
			return v, nil
		},
		tasks: tasks, osBuild: func() int { return 26100 }, executable: func() (string, error) { return exe, nil },
		advance: 50 * time.Millisecond, poll: 50 * time.Millisecond, unprotectedOK: true,
	}
	return o, tasks
}

// The whole self-update through the agent: found after the first check-in,
// downloaded, verified, the rollback copy, the hand-off with the hold, the
// heartbeat reporting each step; then msiexec fails while the old service
// runs, and the agent reports install_failed and runs backups again.
func TestSelfUpdateThroughTheAgent(t *testing.T) {
	fc := newFakeConsole(t)
	fakerestic.Use(t, "backup_ok")
	o, tasks := updatableOptions(t, fc)
	l := config.Layout{Root: o.StateDir}
	r := start(t, o)
	waitFor(t, "the hand-off", 30*time.Second, func() bool { return tasks.count() == 2 })
	waitFor(t, "a heartbeat saying installing", 20*time.Second, func() bool {
		for _, hb := range fc.heartbeatList() {
			if hb.Update != nil && hb.Update.State == api.UpdateInstalling && hb.Update.TargetVersion == "0.5.0" {
				return true
			}
		}
		return false
	})
	r.a.mu.Lock()
	held := r.a.updateHold
	r.a.mu.Unlock()
	if !held {
		t.Fatal("no update hold after the hand-off")
	}
	if _, err := os.Stat(filepath.Join(l.UpdateGuardDir(), updater.GuardExeName)); err != nil {
		t.Fatalf("guard copy: %v", err)
	}
	// msiexec fails; Windows Installer's rollback left this service running.
	// (The install task's own transition, done here by hand.)
	var rec updater.Handoff
	b, _ := os.ReadFile(filepath.Join(l.UpdateDir(), "handoff.json"))
	if err := json.Unmarshal(b, &rec); err != nil || rec.Phase != updater.PhaseInstalling {
		t.Fatalf("handoff.json %s: %v", b, err)
	}
	code := 1603
	rec.Phase, rec.Reason, rec.InstallExitCode = updater.PhaseInstallFailed, api.UpdateReasonInstallFailed, &code
	b, _ = json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(l.UpdateDir(), "handoff.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a heartbeat saying install_failed", 20*time.Second, func() bool {
		for _, hb := range fc.heartbeatList() {
			if u := hb.Update; u != nil && u.State == api.UpdateFailed && u.Reason == api.UpdateReasonInstallFailed &&
				u.InstallExitCode != nil && *u.InstallExitCode == 1603 {
				return true
			}
		}
		return false
	})
	// Persist first, then act: the status is saved (and may be reported)
	// before the record is cleared and the tasks deleted.
	waitFor(t, "the tasks to go and the hold to lift after the failed install", 20*time.Second, func() bool {
		r.a.mu.Lock()
		defer r.a.mu.Unlock()
		return tasks.count() == 0 && !r.a.updateHold
	})
	if _, err := os.Stat(filepath.Join(l.UpdateDir(), "handoff.json")); err == nil {
		t.Fatal("the hand-off record is left after the failed install")
	}
	var states []string
	for _, hb := range fc.heartbeatList() {
		if hb.Update != nil {
			if err := hb.Update.Validate(); err != nil {
				t.Fatalf("an invalid update status went out: %v", err)
			}
			states = append(states, string(hb.Update.State))
		}
	}
	t.Logf("reported states: %v", states)
}

// A misbuilt build (a malformed release key) says self-update is off as a
// warning in agent.log and as Event 1037, once, at start.
func TestMisbuiltSelfUpdateIsWarnedInTheLogAndTheEventLog(t *testing.T) {
	fc := newFakeConsole(t)
	fakerestic.Use(t, "backup_ok")
	dir := enroll(t, fc)
	o := fakeOptions(t, dir)
	sink := &plbEventSink{}
	o.eventHook = sink.hook
	o.updateDeps = &updateDeps{trust: func() (updater.Trust, updater.Mode) {
		return updater.Evaluate("0.5.0", "not a key", "Pub")
	}}
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.Close()
	got := sink.with(updater.EventOff)
	if len(got) != 1 || !strings.HasPrefix(got[0], "warning 1037 self-update is off: this build is misbuilt") {
		t.Fatalf("Event Log 1037 lines %q, want one warning", got)
	}
	log := readFile(t, config.Layout{Root: dir}.AgentLog())
	if !strings.Contains(log, `"level":"WARN","msg":"self-update is off: this build is misbuilt`) || !strings.Contains(log, "self-update is off: this build is misbuilt") {
		t.Fatalf("agent.log carries no misbuilt warning:\n%s", log)
	}
}

// update_agent's version text is the console's: only a release X.Y.Z is
// logged as it is, anything else as "unknown".
func TestUpdateAgentLogsOnlyAReleaseVersion(t *testing.T) {
	fc := newFakeConsole(t)
	fakerestic.Use(t, "backup_ok")
	rf := newReleaseFixture(t, fc)
	dir := enroll(t, fc)
	o := fakeOptions(t, dir)
	o.updateDeps = &updateDeps{trust: func() (updater.Trust, updater.Mode) {
		return updater.Trust{Version: "0.4.2", Keys: []release.PublicKey{rf.key}, Publisher: "Pub"}, updater.Mode{On: true}
	}}
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, v := range []string{"0.5.0", "C:\\Users\\someone\\forged"} {
		if ok, why := a.cmdUpdateAgent(context.Background(), v); !ok {
			t.Fatalf("update_agent %q refused: %s", v, why)
		}
	}
	a.Close()
	log := readFile(t, config.Layout{Root: dir}.AgentLog())
	if !strings.Contains(log, `"version":"0.5.0"`) || !strings.Contains(log, `"version":"unknown"`) || strings.Contains(log, "forged") {
		t.Fatalf("agent.log:\n%s", log)
	}
}
