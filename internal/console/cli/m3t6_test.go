package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminapi"
	"github.com/c2tech-sys/cryobackup/internal/console/auth"
	"github.com/c2tech-sys/cryobackup/internal/console/config"
	"github.com/c2tech-sys/cryobackup/internal/console/gateway"
	"github.com/c2tech-sys/cryobackup/internal/console/jobs"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// M3-T6 delta M1: in the real serve wiring (the real App, its running job runner, the
// real htpasswd file), a retire tells the truth about the gateway when the sync cannot
// write, the banner stands until a sync passes, and it clears by itself.

type retireWorld struct {
	t    *testing.T
	app  *App
	c    *r3Browser
	dir  string
	cust store.Customer
	tok  string
	n    int
}

func (w *retireWorld) enroll(host string) string {
	w.t.Helper()
	ctx := context.Background()
	w.n++
	hash, err := gateway.HashPassword("gateway-password-" + host)
	if err != nil {
		w.t.Fatal(err)
	}
	sum := func(s string) string { b := sha256.Sum256([]byte(s)); return hex.EncodeToString(b[:]) }
	res, err := w.app.Store.AgentEnroll(ctx, store.EnrollInput{TokenHash: sum(w.tok), Nonce: "nonce-" + host, Hostname: host, OSVersion: "Windows 11 Pro", Arch: "amd64", DeviceClass: "desktop",
		AgentVersion: "1.4.2", ResticVersion: "0.19.1", DeviceTokenHash: sum("device-" + host), GatewayPasswordHash: hash, GatewaySecretWrapped: []byte("wrapped-" + host),
		RepoKeyWrapped: []byte("wrapped-repo-" + host), WrapAlg: "aes-256-gcm+hkdf-sha256/v1", MasterKeyID: "test-key"})
	if err != nil {
		w.t.Fatal(err)
	}
	return res.Device.ID
}

// inFile says whether the login is in the file at dir. A reader can meet the job's rename on
// Windows, so it tries again before it calls that a failure.
func (w *retireWorld) inFile(dir, id string) bool {
	w.t.Helper()
	var err error
	for i := 0; i < 200; i++ {
		var raw []byte
		if raw, err = os.ReadFile(filepath.Join(dir, gateway.FileName)); err == nil {
			var logins []gateway.Login
			if _, _, logins, err = gateway.Parse(raw); err == nil {
				for _, l := range logins {
					if l.Username == id {
						return true
					}
				}
				return false
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.t.Fatal(err)
	return false
}

// renameDir moves a directory the running console may have a file of open in, on Windows.
func renameDir(t *testing.T, from, to string) {
	t.Helper()
	var err error
	for i := 0; i < 400; i++ {
		if err = os.Rename(from, to); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(err)
}

// waitFor polls a condition for up to 15 s of real time.
func (w *retireWorld) waitFor(what string, ok func() bool) {
	w.t.Helper()
	// Each poll ends the wait the moment its event has happened, so the limit only has to outlast a slow run: a sync
	// run's bcrypt compares take seconds each under -race, and a run that fails and retries its rename took over a
	// minute on a PC at 100 % CPU.
	end := time.Now().Add(5 * time.Minute)
	for !ok() {
		if time.Now().After(end) {
			w.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// api calls the admin API as the signed-in browser.
func (w *retireWorld) api(method, path string, body any) (int, []byte) {
	w.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = strings.NewReader(string(raw))
	}
	req, _ := http.NewRequest(method, w.c.base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", w.c.base)
	req.Header.Set(auth.CSRFHeader, w.c.csrf)
	for _, ck := range w.c.cs {
		req.AddCookie(ck)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

// banner returns the C17 banner of the fleet's answer ("" when it is not up).
func (w *retireWorld) banner(id string) string {
	w.t.Helper()
	code, b := w.api("GET", "/api/v1/fleet/banners", nil)
	if code != 200 {
		w.t.Fatalf("banners: %d %s", code, b)
	}
	var out struct {
		Banners []struct {
			ID, Severity, Text string
		} `json:"banners"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		w.t.Fatal(err)
	}
	for _, x := range out.Banners {
		if x.ID == id {
			return x.Severity + ": " + x.Text
		}
	}
	return ""
}

func (w *retireWorld) retire(id string) adminapi.DeviceRetireResponse {
	w.t.Helper()
	code, b := w.api("POST", "/api/v1/devices/"+id+"/retire", adminapi.DeviceRetireRequest{Reason: "compromised endpoint"})
	if code != 200 {
		w.t.Fatalf("retire: %d %s", code, b)
	}
	var out adminapi.DeviceRetireResponse
	if err := json.Unmarshal(b, &out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

// syncFailures records the moments the sync job's row first showed each failed run, as seen from the test, so that
// a test can time an answer from "the failed run is recorded" and not from the start of the retire (how long the
// failing run takes depends on the load).
type syncFailures struct {
	mu   sync.Mutex
	seen []syncFailure
}

type syncFailure struct {
	started time.Time // the run's start, as the job row records it
	seenAt  time.Time // the test's clock, when the row first showed it
}

// watchSyncFailures polls the job row every 10 ms until the test ends.
func (w *retireWorld) watchSyncFailures() *syncFailures {
	w.t.Helper()
	f := &syncFailures{}
	quit, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		var last time.Time
		for {
			js, err := w.app.Store.GetJobState(context.Background(), store.JobHtpasswdSync)
			if err == nil && js.LastStatus == "error" && js.LastStartedAt != nil && !js.LastStartedAt.Equal(last) {
				last = *js.LastStartedAt
				f.mu.Lock()
				f.seen = append(f.seen, syncFailure{started: last, seenAt: time.Now()})
				f.mu.Unlock()
			}
			select {
			case <-quit:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	w.t.Cleanup(func() { close(quit); <-stopped })
	return f
}

func (f *syncFailures) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, x := range f.seen {
		fmt.Fprintf(&b, " [run started %s, seen %s]", x.started.Format("15:04:05.000"), x.seenAt.Format("15:04:05.000"))
	}
	return b.String()
}

// pageReason is the reason class a device page gives for its gateway login ("io", "check_timed_out", ...), or ""
// when it gives none: the words a failure message may quote, never the page itself.
func pageReason(page string) string {
	const mark = "(reason: "
	i := strings.Index(page, mark)
	if i < 0 {
		return ""
	}
	rest := page[i+len(mark):]
	if j := strings.IndexByte(rest, ')'); j >= 0 && j <= 40 {
		return rest[:j]
	}
	return ""
}

// firstBefore is when the job row first showed a failed run that began at or after t (a retire's commit), the same
// test the product's wait makes (syncFailedSince), counting only what was seen by the moment the retire answered. It
// is false when the answer came before this watcher, polling every 10 ms, saw any failed run: the product read the
// failure and answered first, which is no late answer. A late answer always gives the watcher time to see it.
func (f *syncFailures) firstBefore(t, answered time.Time) (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.seen {
		if !x.started.Before(t) && !x.seenAt.After(answered) {
			return x.seenAt, true
		}
	}
	return time.Time{}, false
}

// watchRetire is the diagnostic for a retire that is still waiting after slowAfter: it logs every goroutine's
// stack and the sync job's row once, so a run that outlasts the wait shows what it was doing (P21-T5). The
// returned func stops it and must be called when the retire has answered. Stacks and class names only.
func (w *retireWorld) watchRetire(slowAfter time.Duration) (stop func()) {
	w.t.Helper()
	done, quit := make(chan struct{}), make(chan struct{})
	timer := time.AfterFunc(slowAfter, func() {
		select {
		case <-done:
			return
		default:
		}
		buf := make([]byte, 4<<20)
		buf = buf[:runtime.Stack(buf, true)]
		js, err := w.app.Store.GetJobState(context.Background(), store.JobHtpasswdSync)
		w.t.Logf("the retire is still waiting after %v. job row: err=%v status=%q class=%q runs=%d started=%v finished=%v lease=%q until=%v\n%s",
			slowAfter, err, js.LastStatus, js.LastErrorClass, js.RunCount, js.LastStartedAt, js.LastFinishedAt, js.LeaseHolder, js.LeaseUntil, buf)
		close(quit)
	})
	return func() {
		close(done)
		if !timer.Stop() {
			<-quit // the dump is under way: let it finish before the test can end
		}
	}
}

func (w *retireWorld) auditDetails(id string) []string {
	w.t.Helper()
	l, err := w.app.Store.ListAudit(context.Background(), store.ScopeAll(), store.AuditFilter{Action: "device.retire_sync"}, store.Page{Limit: 50})
	if err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, ev := range l.Items {
		if ev.ObjectID == id {
			out = append(out, string(ev.Details))
		}
	}
	return out
}

func TestRetireTellsTheTruthWhenTheSyncCannotWriteInRealServeWiring(t *testing.T) { // M3-T6 delta M1
	// The retire answers io once the sync run after it has failed. That run checks a bcrypt hash, which
	// under -race on a loaded machine takes seconds per compare, and it can queue behind a run already
	// in flight, so the product's 5 s wait can run out first (the answer is then the newest read that
	// finished, still_in_file or sync_busy, or check_timed_out when none had; P21-T5). The wait is set
	// long, through BuildOptions before anything is served, for both the API's retire and the UI's
	// (which goes through the UI's own in-process API: ui.Service.GatewaySyncWait); the answer still
	// comes as soon as the failed run is recorded.
	//
	// The failing run is slow by design: on Windows the sync retries the rename 200 times, 5 ms apart (gateway.rename),
	// which takes seconds on an idle PC and a minute or more at 100 % CPU, where a one-minute wait ran out with the run
	// still in flight (still_in_file instead of io). So the wait is three minutes: it is a bound, never a delay, because
	// the answer comes the moment the failed run is recorded. Two checks below keep it so. The syncWait+3s check catches
	// a wait that is not bounded. The answer-soon check (answerSoon) catches a retire that never notices the failure
	// and answers io only at the end of the wait: it times the answer from the moment the failed run was recorded, so
	// it does not depend on how long the failing run itself took.
	const syncWait = 3 * time.Minute
	// How long after a failed run is recorded the retire may still take to answer. Normally the read it was waiting on
	// finishes and the job's row is read at once: milliseconds idle. The worst case is one more failing run: the read
	// queues for the job's slot behind a run that started after the failure, and a run takes seconds idle and a
	// minute or more at 100 % CPU. A retire that did not notice the failure answers at the end of the wait,
	// about 3 minutes after the failure; half the wait (90 s) leaves such a run its room at any load seen so far and still
	// tells the two apart.
	const answerSoon = syncWait / 2
	app, _ := buildFromInitWith(t, "America/Chicago", "America/Chicago", BuildOptions{GatewaySyncWait: syncWait})
	if app.Admin.GatewaySyncWait != syncWait {
		t.Fatalf("the admin API's wait is %v", app.Admin.GatewaySyncWait)
	}
	ctx, cancel := context.WithCancel(context.Background())
	app.Runner.Start(ctx)
	t.Cleanup(func() { cancel(); app.Runner.Stop() })
	srv := httptest.NewServer(app.Server.AdminRouter)
	t.Cleanup(srv.Close)
	w := &retireWorld{t: t, app: app, c: r3SignIn(t, app, srv.URL), dir: app.Htpasswd.Dir, tok: "enroll-secret-m3t6"}
	cust, err := app.Store.CreateCustomer(ctx, store.ScopeAll(), store.Customer{Name: "Retire Test Customer"})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(w.tok))
	if _, err := app.Store.CreateEnrollmentToken(ctx, store.ScopeAll(), store.EnrollmentToken{CustomerID: cust.ID, TokenHash: hex.EncodeToString(sum[:]), ExpiresAt: app.clock().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	w.cust = cust
	dead, viaUI, later := w.enroll("DEAD-PC-01"), w.enroll("DEAD-PC-02"), w.enroll("DEAD-PC-03")
	if err := os.MkdirAll(w.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	app.Htpasswd.Sig.Notify()
	w.waitFor("the logins to reach the file", func() bool {
		_, err := os.Stat(filepath.Join(w.dir, gateway.FileName))
		if errors.Is(err, fs.ErrNotExist) {
			app.Htpasswd.Sig.Notify()
			return false
		}
		return err == nil && w.inFile(w.dir, dead) && w.inFile(w.dir, viaUI) && w.inFile(w.dir, later)
	})
	if b := w.banner("C17"); b != "" {
		t.Fatalf("before any retire: %s", b)
	}

	// The fault: the sync cannot replace the file, and the file can still be read.
	restore := blockLoginFileWrites(t, w.dir)

	// The answer is pending, within the bound, with the reason class.
	failures := w.watchSyncFailures()
	began := time.Now()
	stopWatch := w.watchRetire(syncWait - 15*time.Second)
	got := w.retire(dead)
	answered := time.Now()
	stopWatch()
	if took := answered.Sub(began); took > syncWait+3*time.Second {
		t.Errorf("the retire took %v: the wait must stay bounded", took)
	}
	if got.RetiredAt == nil {
		t.Fatalf("the retire answered without a retired_at: %+v", got)
	}
	if failedAt, ok := failures.firstBefore(*got.RetiredAt, answered); ok && answered.Sub(failedAt) > answerSoon {
		t.Fatalf("the retire answered %v after the failed run was recorded, over %v: it waited out the sync wait instead of ending when the sync failed; seen:%s",
			answered.Sub(failedAt), answerSoon, failures)
	}
	if !got.Retired || got.LoginsRevoked != 1 || got.GatewayLogin != adminapi.GatewayLoginPending || got.GatewayLoginReason != "io" {
		t.Fatalf("answer: %+v, want pending with reason io", got)
	}
	// The login really is still in the file, and the critical banner says so.
	if !w.inFile(w.dir, dead) {
		t.Fatal("the test proves nothing: the login left the file")
	}
	if b := w.banner("C17"); !strings.HasPrefix(b, "critical: ") || !strings.Contains(b, "the gateway may still accept it until the sync succeeds") {
		t.Fatalf("banner C17 = %q", b)
	}
	// The device page and the audit row say the same.
	// The page reads the file with a bound of its own (1 s, ui.retiredPageCheck), and under load that read can queue
	// behind a sync run in flight and run out of it: that load then says the file could not be read (reason:
	// check_timed_out), and the next load says io (the product says a page catches up on its next load). Only that page
	// is loaded again; each such load is logged. Any other page that lacks what it must say fails at once, above all
	// one that says the login is gone: that is the lie this test exists to catch. sync_busy is not let through: with
	// the writes blocked every run leaves the login in the file, so correct code never shows it here.
	wantPage := []string{"gateway login not removed", "the gateway may still accept this device&#39;s login until the sync succeeds", "reason: io"}
	var page string
	w.waitFor("the device page to say the login is not removed, and why (io)", func() bool {
		_, page = w.c.do("GET", "/devices/"+dead, nil)
		var missing []string
		for _, want := range wantPage {
			if !strings.Contains(page, want) {
				missing = append(missing, want)
			}
		}
		if len(missing) == 0 {
			return true
		}
		gone := strings.Contains(page, "finds no login for it")
		transient := strings.Contains(page, "(reason: check_timed_out)")
		if gone || !transient {
			t.Fatalf("the device page does not say %q (it says the login is gone: %v; page reason: %q)", missing, gone, pageReason(page))
		}
		t.Logf("the device page's read timed out (reason: %s); loading it again", pageReason(page))
		return false
	})
	if d := w.auditDetails(dead); len(d) != 1 || !strings.Contains(d[0], `"gateway_login":"pending"`) || !strings.Contains(d[0], `"reason":"io"`) {
		t.Errorf("audit: %v", d)
	}

	// The UI path gets the same truth, in its notice.
	began = time.Now()
	res, _ := w.c.do("POST", "/ui/devices/"+viaUI+"/retire", url.Values{"csrf_token": {w.c.csrf}, "reason": {"compromised endpoint"}, "confirm": {"DEAD-PC-02"}})
	answered = time.Now()
	if took := answered.Sub(began); took > syncWait+3*time.Second {
		t.Errorf("the UI's retire took %v: the wait must stay bounded", took)
	}
	if d, err := app.Store.GetDevice(ctx, store.ScopeAll(), viaUI); err != nil || d.RetiredAt == nil {
		t.Errorf("the UI's retire left the device as %+v (%v)", d, err)
	} else if failedAt, ok := failures.firstBefore(*d.RetiredAt, answered); ok && answered.Sub(failedAt) > answerSoon {
		t.Errorf("the UI's retire answered %v after the failed run was recorded, over %v: it waited out the sync wait instead of ending when the sync failed; seen:%s",
			answered.Sub(failedAt), answerSoon, failures)
	}
	loc := res.Header.Get("Location")
	if !strings.Contains(loc, "cmd=retired_pending") || !strings.Contains(loc, "why=io") {
		t.Fatalf("UI retire went to %q", loc)
	}
	_, notice := w.c.do("GET", loc, nil)
	for _, want := range []string{"its gateway login is not removed", "the gateway may still accept this device&#39;s login until the sync succeeds", "Reason: io.", "A banner stays up"} {
		if !strings.Contains(notice, want) {
			t.Errorf("the notice does not say %q", want)
		}
	}
	// A repeat reads the current state and writes nothing.
	if again := w.retire(dead); again.Changed || again.GatewayLogin != adminapi.GatewayLoginPending {
		t.Errorf("repeat: %+v", again)
	}

	restore()

	// The fix. The next sync removes the logins and the banner clears, with no second retire row.
	w.waitFor("the next sync to remove the logins", func() bool {
		app.Htpasswd.Sig.Notify()
		return !w.inFile(w.dir, dead) && !w.inFile(w.dir, viaUI)
	})
	if !w.inFile(w.dir, later) {
		t.Error("the active device's login left the file")
	}
	w.waitFor("the banner to clear", func() bool { return w.banner("C17") == "" })
	// The page reads the file with a bound of its own, and a slow machine can run out of it (check_timed_out): one
	// load may say so, the next must not. A sync in flight is not that case, and has its own test
	// (ui TestRetiredPageWithASyncInFlightSaysPending, jobs TestLoginFileCheckCarriesTheNewestCleanRead): it answers from
	// the newest clean read.
	w.waitFor("the device page to say the login is gone", func() bool {
		_, page = w.c.do("GET", "/devices/"+dead, nil)
		return strings.Contains(page, "finds no login for it") && !strings.Contains(page, "gateway login not removed") && !strings.Contains(page, "may still accept")
	})
	if again := w.retire(dead); again.GatewayLogin != adminapi.GatewayLoginRemoved || again.GatewayLoginReason != "" {
		t.Errorf("repeat after the fix: %+v", again)
	}
	if d := w.auditDetails(dead); len(d) != 1 {
		t.Errorf("%d retire_sync rows: a later sync writes none here", len(d))
	}

	// The normal path, through the UI's own private API: removed, in the answer, quickly.
	began = time.Now()
	res, _ = w.c.do("POST", "/ui/devices/"+later+"/retire", url.Values{"csrf_token": {w.c.csrf}, "reason": {"lab machine"}, "confirm": {"DEAD-PC-03"}})
	if loc := res.Header.Get("Location"); !strings.Contains(loc, "cmd=retired_ok") {
		t.Fatalf("a retire with a working sync went to %q", loc)
	}
	// The UI's wait is syncWait here (ui.Service.GatewaySyncWait), so "the whole wait" is that. retired_ok above already
	// says a read found the login gone; this says it did not take the bound. A working sync under -race on a loaded
	// machine can take longer than the product's 5 s, which is why the wait is lengthened.
	if took := time.Since(began); took >= syncWait {
		t.Errorf("a working sync took the whole wait (%v): the UI's API is not signalling it", took)
	}
	if w.inFile(w.dir, later) {
		t.Error("the answer said removed and the login is in the file")
	}
	if d := w.auditDetails(later); len(d) != 1 || !strings.Contains(d[0], `"gateway_login":"removed"`) {
		t.Errorf("audit: %v", d)
	}
	if b := w.banner("C17"); b != "" {
		t.Errorf("banner after a clean retire: %s", b)
	}
}

// blockLoginFileWrites makes the sync unable to replace the deployed file while the file stays
// readable, and returns the way back. Windows has no directory permission bits, and refuses to
// rename over a read-only file; elsewhere a read-only directory refuses the temp file.
func blockLoginFileWrites(t *testing.T, dir string) (restore func()) {
	t.Helper()
	path := filepath.Join(dir, gateway.FileName)
	if runtime.GOOS == "windows" {
		if err := os.Chmod(path, 0o444); err != nil {
			t.Fatal(err)
		}
		done := false
		restore = func() {
			if !done {
				done = true
				if err := os.Chmod(path, 0o640); err != nil {
					t.Fatal(err)
				}
			}
		}
		t.Cleanup(restore)
		return restore
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	if f, err := os.CreateTemp(dir, "probe"); err == nil { // root ignores the mode bits
		_ = f.Close()
		_ = os.Remove(f.Name())
		_ = os.Chmod(dir, 0o755)
		t.Skip("this user can write to a read-only directory: the fault cannot be made here")
	}
	done := false
	restore = func() {
		if !done {
			done = true
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(restore)
	return restore
}

// The file cannot be read at all, and nothing has been seen in it: pending with the class,
// C17b and not C17. Then it can, and everything clears.
func TestRetireWithAnUnreadableFileReadsNotCheckedInRealServeWiring(t *testing.T) {
	w, ids := r3World(t, 3)
	app, ctx := w.app, context.Background()
	renameDir(t, w.dir, w.dir+".aside")
	if err := os.WriteFile(w.dir, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := w.retire(ids[0])
	if got.GatewayLogin != adminapi.GatewayLoginPending || (got.GatewayLoginReason != jobs.LoginFileUnreadable && got.GatewayLoginReason != jobs.LoginFileMissing) {
		t.Fatalf("answer: %+v", got)
	}
	if b := w.banner("C17b"); !strings.Contains(b, "cannot be read") {
		t.Errorf("C17b = %q", b)
	}
	if b := w.banner("C17"); b != "" {
		t.Errorf("nothing was read, yet C17 = %q", b)
	}
	if d := w.auditDetails(ids[0]); len(d) != 1 || !strings.Contains(d[0], `"gateway_login":"pending"`) {
		t.Errorf("audit: %v", d)
	}
	if err := os.Remove(w.dir); err != nil {
		t.Fatal(err)
	}
	renameDir(t, w.dir+".aside", w.dir)
	app.Htpasswd.Sig.Notify()
	w.waitFor("the sync and a clean read", func() bool { app.Htpasswd.Sig.Notify(); return !w.inFile(w.dir, ids[0]) })
	w.waitFor("the banner to clear", func() bool { return w.banner("C17b") == "" && w.banner("C17") == "" })
	if c := app.Htpasswd.Check(ctx); c.ReadClass != "" || c.Has(ids[0]) {
		t.Errorf("check: %+v", c)
	}
}

// An old copy of the file put back, with the job reading ok: the prober's tick reads the file,
// and C17 comes up with no sync having run. The sync then repairs it, and it clears.
func TestAnOldCopyOfTheFilePutBackIsSeenByTheProbersTick(t *testing.T) {
	w, ids := r3World(t, 2)
	app := w.app
	path := filepath.Join(w.dir, gateway.FileName)
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := w.retire(ids[0]); got.GatewayLogin != adminapi.GatewayLoginRemoved {
		t.Fatalf("answer: %+v", got)
	}
	if b := w.banner("C17"); b != "" {
		t.Fatalf("before: %s", b)
	}
	// One tick of the real prober, by hand: the test does not wait out its 60 s. A sync still queued can repair
	// the file first, which is right, and a tick in flight is not doubled and may have read before the copy
	// went back. So: put it back, run a tick that begins after that, and judge only a file that still holds it.
	seen := false
	for i := 0; i < 20 && !seen; i++ {
		if err := os.WriteFile(path, old, 0o640); err != nil {
			time.Sleep(20 * time.Millisecond) // the job's rename, on Windows
			continue
		}
		app.Prober.Wait() // a tick already in flight ends first
		if err := app.Prober.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		app.Prober.Wait()
		// The tick's own row says it was the tick that read it, not a run of the job that happened to.
		row, rerr := app.Store.GetJobState(context.Background(), jobs.ProbeRowLoginFile)
		seen = rerr == nil && row.LastStatus == "error" && row.LastErrorClass == "retired_login_in_file" &&
			strings.HasPrefix(w.banner("C17"), "critical: ") && w.inFile(w.dir, ids[0])
	}
	if !seen {
		t.Fatal("the tick never saw the old copy")
	}
	app.Htpasswd.Sig.Notify()
	w.waitFor("the sync to repair the file", func() bool { return !w.inFile(w.dir, ids[0]) })
	w.waitFor("the banner to clear", func() bool { return w.banner("C17") == "" })
}

// m22's successor: fixtures mode has no gateway and no file. Its fictional file holds no retired
// login, so a retire answers removed, with no wait and no banner.
func TestFixturesModeRetireAnswersRemoved(t *testing.T) {
	cfg := config.Default()
	cfg.Resolve()
	cfg.Fixtures = true
	cfg.AdminListen = "127.0.0.1:0"
	app, err := Build(context.Background(), cfg, BuildOptions{FixturesPassword: "fixtures-pass-1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	srv := httptest.NewServer(app.Server.AdminRouter)
	t.Cleanup(srv.Close)
	w := &retireWorld{t: t, app: app, c: r3SignIn(t, app, srv.URL)}
	l, err := app.Store.ListDevices(context.Background(), store.ScopeAll(), store.ListDevicesOptions{Search: "FRONTDESK-01"})
	if err != nil || len(l.Items) != 1 {
		t.Fatalf("fixture device: %d, %v", len(l.Items), err)
	}
	began := time.Now()
	got := w.retire(l.Items[0].ID)
	if got.GatewayLogin != adminapi.GatewayLoginRemoved {
		t.Fatalf("answer: %+v", got)
	}
	if took := time.Since(began); took >= adminapi.DefaultGatewaySyncWait {
		t.Errorf("fixtures mode waited %v", took)
	}
	if b := w.banner("C17"); b != "" {
		t.Errorf("C17 = %q", b)
	}
	if b := w.banner("C17b"); b != "" {
		t.Errorf("C17b = %q", b)
	}
}
