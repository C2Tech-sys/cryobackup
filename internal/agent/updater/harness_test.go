package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/agent/uplink"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// The test fixture: a release key, a fake console (httptest) serving a
// manifest signed with it and the MSI bytes with Range, and fakes for every
// platform piece (Authenticode, msi.dll, schtasks, msiexec, the service).

const (
	testRunning   = "0.4.2"
	testTarget    = "0.5.0"
	testPublisher = "CryoBackup Test Publisher"
	testToken     = "device-token-for-tests"
	testMSIName   = "cryobackup-agent-0.5.0.msi"
)

var t0 = time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)

type keyPair struct {
	priv ed25519.PrivateKey
	pub  release.PublicKey
}

func newKey(t *testing.T) keyPair {
	t.Helper()
	priv, pub, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return keyPair{priv, pub}
}

// msiBytes is the fake MSI: its first bytes name the version it claims
// (fakeMSIVersion reads them), the rest is random.
func msiBytes(t *testing.T, version string, size int) []byte {
	t.Helper()
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	copy(b, "MSI:"+version+"\n")
	return b
}

func fakeMSIVersion(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 32)
	n, _ := io.ReadFull(f, head)
	s := string(head[:n])
	if !strings.HasPrefix(s, "MSI:") {
		return "", errors.New("not an msi")
	}
	v, _, _ := strings.Cut(strings.TrimPrefix(s, "MSI:"), "\n")
	return v, nil
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// manifestFor builds a valid manifest for msi at version.
func manifestFor(version string, msi []byte) release.Manifest {
	return release.Manifest{
		Format: release.ManifestFormat, Product: release.Product, Version: version,
		ReleasedAt: t0.Add(-time.Hour), MinWindowsBuild: 17763, ResticVersion: "0.18.1",
		ResticSHA256: strings.Repeat("ab", 32),
		Artifacts:    []release.Artifact{{Name: "cryobackup-agent-" + version + ".msi", Kind: release.ArtifactKindMSI, Size: int64(len(msi)), SHA256: sha(msi)}},
	}
}

// fakeConsole serves GET /release and the artifact route.
type fakeConsole struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	resp       *api.ReleaseResponse // nil = 204
	status     int                  // non-zero: answer /release with this status
	artifact   []byte
	curName    string            // the artifact name of the current offer: served from artifact
	byName     map[string][]byte // every release offered so far, by artifact name (the others are served from here)
	artStatus  int               // non-zero: answer the artifact route with this status
	cutAfter   int64             // >0: the next artifact answer closes the connection after this many body bytes
	ignoreRng  bool              // answer 200 with the whole file even to a Range request
	extra      []byte
	releaseQ   []string // the current= values seen
	ranges     []string // the Range headers seen on the artifact route
	artifactGs int
}

func newFakeConsole(t *testing.T) *fakeConsole {
	f := &fakeConsole{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeConsole) client(t *testing.T) *uplink.Client {
	t.Helper()
	c, err := uplink.New(uplink.Options{BaseURL: f.srv.URL, Token: func() string { return testToken }, InsecureLab: true, AgentVersion: testRunning})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// offer makes /release answer with m signed by k and the artifact bytes.
func (f *fakeConsole) offer(t *testing.T, k keyPair, m release.Manifest, msi []byte) {
	t.Helper()
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	f.offerRaw(t, k, m.Version, raw, msi)
}

// offerRaw signs any bytes the way release.Sign does (which refuses an
// invalid manifest), so the agent's own manifest checks can be reached.
func (f *fakeConsole) offerRaw(t *testing.T, k keyPair, version string, raw, msi []byte) {
	t.Helper()
	sig := release.SignaturePrefix + ":" + release.KeyID(k.pub.Key) + ":" +
		base64.StdEncoding.EncodeToString(ed25519.Sign(k.priv, append([]byte(release.SignatureDomain), raw...)))
	f.mu.Lock()
	f.resp = &api.ReleaseResponse{Version: version, Channel: api.Channel("pilot"), ResticVersion: "0.18.1", Manifest: raw, Signature: sig}
	f.artifact = msi
	if f.byName == nil {
		f.byName = map[string][]byte{}
	}
	f.curName = "cryobackup-agent-" + version + ".msi"
	f.byName[f.curName] = msi
	f.mu.Unlock()
}

func (f *fakeConsole) set(fn func(f *fakeConsole)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeConsole) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(api.HeaderServerTime, api.FormatServerTime(time.Now()))
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == api.RouteRelease:
		f.releaseQ = append(f.releaseQ, r.URL.Query().Get(api.QueryCurrentVersion))
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		if f.resp == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", api.ContentTypeJSON)
		_ = json.NewEncoder(w).Encode(f.resp)
	case strings.HasPrefix(r.URL.Path, api.PathPrefix+"/release/artifact/"):
		f.artifactGs++
		f.ranges = append(f.ranges, r.Header.Get("Range"))
		if f.artStatus != 0 {
			w.WriteHeader(f.artStatus)
			return
		}
		src := f.artifact
		if b, ok := f.byName[path.Base(r.URL.Path)]; ok && path.Base(r.URL.Path) != f.curName {
			src = b
		}
		body := append(append([]byte(nil), src...), f.extra...)
		start := int64(0)
		if rg := r.Header.Get("Range"); rg != "" && !f.ignoreRng {
			n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"), 10, 64)
			if err != nil || n >= int64(len(body)) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			start = n
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n, len(body)-1, len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)-int(n)))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
		}
		body = body[start:]
		if f.cutAfter > 0 && f.cutAfter < int64(len(body)) {
			_, _ = w.Write(body[:f.cutAfter])
			f.cutAfter = 0
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		_, _ = w.Write(body)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// fakeHost is the agent.
type fakeHost struct {
	mu       sync.Mutex
	busy     bool
	due      bool
	window   bool
	held     bool
	holds    int
	releases int
}

func (h *fakeHost) Idle() bool { h.mu.Lock(); defer h.mu.Unlock(); return !h.busy }
func (h *fakeHost) BackupDueWithin(time.Time, time.Duration) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.due
}
func (h *fakeHost) InUpdateWindow(time.Time) bool { h.mu.Lock(); defer h.mu.Unlock(); return h.window }
func (h *fakeHost) Hold() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.busy {
		return false
	}
	h.held = true
	h.holds++
	return true
}
func (h *fakeHost) Release() { h.mu.Lock(); defer h.mu.Unlock(); h.held = false; h.releases++ }
func (h *fakeHost) isHeld() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

// fakeAuth answers per file name; the default is valid.
type fakeAuth struct {
	mu      sync.Mutex
	answers map[string]error
	calls   []string
}

func (a *fakeAuth) Verify(path, publisher string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, filepath.Base(path))
	if publisher != testPublisher {
		return ErrPublisherMismatch
	}
	if err, ok := a.answers[filepath.Base(path)]; ok {
		return err
	}
	return nil
}

func (a *fakeAuth) set(name string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.answers == nil {
		a.answers = map[string]error{}
	}
	a.answers[name] = err
}

// fakeTasks records the tasks.
type fakeTasks struct {
	mu               sync.Mutex
	defs             map[string]TaskDef
	created          []string
	deleted          []string
	failOn           string
	deleteErr        error
	steps            []string // Create and Persist, in order
	persistErr       error
	onPersistInstall func() // reads the record at that moment
}

func (f *fakeTasks) PersistInstall() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, "persist install")
	if f.onPersistInstall != nil {
		f.onPersistInstall()
	}
	return f.persistErr
}

func (f *fakeTasks) Persist(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, "persist "+name)
	return f.persistErr
}

func (f *fakeTasks) Create(_ context.Context, name string, def TaskDef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == f.failOn {
		return errors.New("schtasks failed")
	}
	if f.defs == nil {
		f.defs = map[string]TaskDef{}
	}
	f.defs[name] = def
	f.created = append(f.created, name)
	f.steps = append(f.steps, "create "+name)
	return nil
}

func (f *fakeTasks) Delete(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, name)
	delete(f.defs, name)
	return f.deleteErr
}

func (f *fakeTasks) live() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, n := range []string{TaskInstall, TaskGuard} {
		if _, ok := f.defs[n]; ok {
			out = append(out, n)
		}
	}
	return out
}

// events records the Event Log lines.
type events struct {
	mu    sync.Mutex
	lines []string
}

func (e *events) add(level string, id uint32, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lines = append(e.lines, fmt.Sprintf("%s %d %s", level, id, msg))
}

func (e *events) ids() []int {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []int
	for _, l := range e.lines {
		f := strings.Fields(l)
		n, _ := strconv.Atoi(f[1])
		out = append(out, n)
	}
	return out
}

func (e *events) count(id int) int {
	n := 0
	for _, i := range e.ids() {
		if i == id {
			n++
		}
	}
	return n
}

// fakeClock is a settable clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fixture is one device: a state directory, the fakes and an updater.
type fixture struct {
	t       *testing.T
	key     keyPair
	paths   Paths
	console *fakeConsole
	host    *fakeHost
	auth    *fakeAuth
	tasks   *fakeTasks
	ev      *events
	clock   *fakeClock
	exe     string
	msi     []byte
	osBuild int
	boot    time.Time
	log     *bytes.Buffer
	u       *Updater
	opts    Options
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := filepath.Join(t.TempDir(), "CryoBackup")
	l := config.Layout{Root: root}
	for _, d := range append([]string{root}, l.Children()...) {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{
		t: t, key: newKey(t), paths: Paths{Layout: l}, console: newFakeConsole(t),
		host: &fakeHost{window: true}, auth: &fakeAuth{}, tasks: &fakeTasks{}, ev: &events{},
		clock: &fakeClock{now: t0}, osBuild: 26100, log: &bytes.Buffer{}, boot: t0.Add(-24 * time.Hour),
	}
	f.exe = filepath.Join(t.TempDir(), "cryo-agent.exe")
	if err := os.WriteFile(f.exe, []byte("the running agent executable"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.msi = msiBytes(t, testTarget, 300_000)
	f.console.offer(t, f.key, manifestFor(testTarget, f.msi), f.msi)
	f.putRollbackCopy(testRunning)
	f.opts = f.options(testRunning)
	f.u = New(f.opts)
	return f
}

// options is the updater's configuration for a device running version.
func (f *fixture) options(version string) Options {
	return Options{
		Paths: f.paths, StateDir: f.paths.Layout.Root,
		Trust:   Trust{Version: version, Keys: []release.PublicKey{f.key.pub}, Publisher: testPublisher},
		Mode:    Mode{On: true},
		Console: f.console.client(f.t), Host: f.host, Auth: f.auth, MSIVersion: fakeMSIVersion, Tasks: f.tasks,
		OSBuild: func() int { return f.osBuild }, Executable: func() (string, error) { return f.exe, nil },
		Clock: f.clock.Now, Log: slog.New(slog.NewTextHandler(f.log, nil)), Event: f.ev.add,
		Rand: func() float64 { return 0.5 }, LockWait: 100 * time.Millisecond,
		BootTime: func() time.Time { return f.boot },
	}
}

// restart is a new process on the same state directory, running version.
func (f *fixture) restart(version string) {
	f.opts = f.options(version)
	f.u = New(f.opts)
}

func (f *fixture) putRollbackCopy(version string) string {
	f.t.Helper()
	path := filepath.Join(f.paths.CurrentDir(), "cryobackup-agent-"+version+".msi")
	if err := os.WriteFile(path, msiBytes(f.t, version, 1000), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

// status is the heartbeat's Update field; it must always validate.
func (f *fixture) status() *api.UpdateStatus {
	f.t.Helper()
	s := f.u.Status()
	if s != nil {
		if err := s.Validate(); err != nil {
			f.t.Fatalf("status %+v does not validate: %v", *s, err)
		}
	}
	return s
}

func (f *fixture) wantState(state api.UpdateState, reason api.UpdateReason) *api.UpdateStatus {
	f.t.Helper()
	s := f.status()
	if s == nil {
		f.t.Fatalf("no status, want %s/%s\nlog:\n%s", state, reason, f.log)
	}
	if s.State != state || s.Reason != reason {
		f.t.Fatalf("status %s/%s (target %s, attempt %d), want %s/%s\nlog:\n%s", s.State, s.Reason, s.TargetVersion, s.Attempt, state, reason, f.log)
	}
	return s
}

// toInstalling runs a check and the steps up to the hand-off.
func (f *fixture) toInstalling() {
	f.t.Helper()
	ctx := context.Background()
	f.u.Check(ctx, false)
	f.wantState(api.UpdatePending, "")
	f.u.Advance(ctx)
	f.wantState(api.UpdateInstalling, "")
}

func (f *fixture) record() Handoff {
	f.t.Helper()
	h, ok, err := f.paths.readHandoff()
	if err != nil || !ok {
		f.t.Fatalf("handoff.json: ok=%v err=%v", ok, err)
	}
	return h
}

// setPhase is another actor's transition (the install task, the guard): a
// compare-and-swap on the current record's id from its current phase.
func (f *fixture) setPhase(phase Phase, mod func(*Handoff)) Handoff {
	f.t.Helper()
	cur := f.record()
	h, _, err := f.paths.transition(context.Background(), cur.ID, []Phase{cur.Phase}, f.clock.Now(), func(h *Handoff) error {
		h.Phase = phase
		if mod != nil {
			mod(h)
		}
		return nil
	})
	if err != nil {
		f.t.Fatalf("transition to %s: %v", phase, err)
	}
	return h
}

func (f *fixture) installFailed(code int) {
	f.t.Helper()
	f.setPhase(PhaseInstallFailed, func(h *Handoff) { h.InstallExitCode, h.Reason = &code, api.UpdateReasonInstallFailed })
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	e, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, x := range e {
		out = append(out, x.Name())
	}
	return out
}
