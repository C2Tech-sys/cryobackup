package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/releases"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// ADR 0041 in the pages: the Releases page (S20) in each of its states, the device page's Agent
// updates block, and their posts. The fixture update world (fixtures.SeedUpdates) gives a stable,
// a pilot and a withdrawn release, every update state, one blocked rollback and one held pin.

// updatesEnv is newEnv with agent updates on: the fixture update world and a releases source
// whose job row and directory the test chooses. It is set before the first request, so no handler
// can see it change.
func updatesEnv(t *testing.T, job func() *store.JobState, scan func() ([]releases.Result, error)) (*env, *atomic.Int32) {
	t.Helper()
	e := newEnv(t)
	return e, withUpdates(e, job, scan)
}

// withUpdates turns agent updates on in e (see updatesEnv), before its first request.
func withUpdates(e *env, job func() *store.JobState, scan func() ([]releases.Result, error)) *atomic.Int32 {
	e.t.Helper()
	if err := fixtures.SeedUpdates(context.Background(), e.st, e.now); err != nil {
		e.t.Fatal(err)
	}
	if job == nil {
		job = func() *store.JobState { return fixtures.ReleaseCheckJob(e.now) }
	}
	if scan == nil {
		scan = fixtures.ReleaseScan
	}
	var scans atomic.Int32
	e.svc.Fleet.Releases = &health.Releases{Scan: scan, Store: e.st, Clock: func() time.Time { return e.now }, Job: job, ScanNow: func() { scans.Add(1) }}
	return &scans
}

func TestReleasesPageShowsReleasesRolloutAndRejectedFiles(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	e.login() // the fixtures admin is the owner
	body := e.page("/releases", 200)
	mustContain(t, "releases", body, "<h2>Releases</h2>", `aria-current="page"><svg aria-hidden="true"><use href="#i-release"/></svg><span class="lbl">Releases</span>`,
		"Registered releases", ">1.5.0<", ">1.4.2<", ">1.3.9<", "PILOT", "STABLE", "WITHDRAWN", "Last checked", "Scan now",
		"Promote to stable", "Withdraw", "Devices that already run it keep it: nothing is downgraded.",
		"Rejected files", fixtures.ReleaseRejectedFile, "Signature does not verify", "the file was changed after signing")
	// Promote is offered for the pilot release only, Withdraw for every release not yet withdrawn.
	if n := strings.Count(body, ">Promote to stable…</a>"); n != 1 {
		t.Errorf("%d Promote buttons, want 1 (1.5.0)", n)
	}
	if n := strings.Count(body, ">Withdraw…</a>"); n != 2 {
		t.Errorf("%d Withdraw buttons, want 2 (1.5.0 and 1.4.2)", n)
	}
	mustContain(t, "confirmations", body, `href="#withdraw-1.5.0"`, `<tr class="relconfirm" id="withdraw-1.5.0"`, `action="/ui/releases/1.5.0/withdraw"`,
		`<tr class="relconfirm" id="promote-1.5.0"`, `action="/ui/releases/1.5.0/promote"`, `href="#rel-1.5.0">Cancel</a>`)
	// The pilot release's rollout counts its devices by state.
	row := regexp.MustCompile(`(?s)<tr id="rel-1\.5\.0".*?</tr>`).FindString(body)
	mustContain(t, "1.5.0 row", row, "FAILED", "ROLLED BACK", "DOWNLOADING", "WAITING", "PENDING", "VERIFYING", "INSTALLING")
	if strings.Contains(body, `id="rollout"`) {
		t.Error("a rollout is open without being asked for")
	}
	// A device that runs the withdrawn release is shown there, with no update state about it.
	if err := e.st.AgentUpsertPresence(context.Background(), e.dev["LEGAL-PC-01"], store.Presence{ReceivedAt: e.now, ServiceState: "idle", AgentVersion: "1.3.9"}); err != nil {
		t.Fatal(err)
	}
	row = regexp.MustCompile(`(?s)<tr id="rel-1\.3\.9".*?</tr>`).FindString(e.page("/releases", 200))
	mustContain(t, "1.3.9 row", row, "WITHDRAWN", "no update state", `data-label="Running">1<`)
	mustContain(t, "1.3.9 rollout", e.page("/releases?rollout=1.3.9", 200), "LEGAL-PC-01", "runs it")
	// The rollout, opened from the row, without JavaScript.
	body = e.page("/releases?rollout=1.5.0", 200)
	roll := regexp.MustCompile(`(?s)<section class="card flow relsec" id="rollout".*?</section>`).FindString(body)
	mustContain(t, "rollout", roll, "Rollout of", "FRONTDESK-01", "Summit Eye Care", "Pilot", "the downloaded MSI is not the file that was signed",
		"TECH-BENCH-07", "rolled back here: waits for Retry update", "DR-LAPTOP-03", "pinned to", "INSTALLING", "Close")
	if body = e.page("/releases?rollout=9.9.9", 200); !strings.Contains(body, "No such release") {
		t.Error("an unknown rollout says nothing")
	}
}

// At desktop width the releases table fits, its headers are one line each, and opening a
// confirmation shows a row under the release without moving anything in the release's own row.
func TestReleasesTableLayoutAndConfirmation(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	e.login()
	chromeOrSkip(t)
	got := e.layout(t, layoutOpts{Path: "/releases", CSS: e.appCSS(t), Probe: `
	var R = {};
	function n(b) { return b ? 1 : 0; }
	// Positions are read against the table: the jump to the confirmation scrolls the page.
	function cells(row) { var t = row.closest('table').getBoundingClientRect(); return [].map.call(row.cells, function (c) { var r = c.getBoundingClientRect(); return [r.left - t.left, r.top - t.top, r.width, r.height].join(','); }).join(';'); }
	var wrap = document.querySelector('.table-wrap');
	R.fits = n(wrap.scrollWidth <= wrap.clientWidth);
	var th = document.querySelectorAll('table.reltable thead th');
	R.headersOneLine = n([].every.call(th, function (h) { return h.getBoundingClientRect().height === th[0].getBoundingClientRect().height; }));
	var row = document.getElementById('rel-1.5.0'), conf = document.getElementById('withdraw-1.5.0');
	var before = cells(row);
	R.hiddenBefore = n(conf.getBoundingClientRect().height === 0);
	location.hash = 'withdraw-1.5.0';
	R.shown = n(conf.getBoundingClientRect().height > 0);
	R.rowUnmoved = n(cells(row) === before);
	R.belowTheRow = n(conf.getBoundingClientRect().top >= row.getBoundingClientRect().bottom - 1);
	R.fitsOpen = n(wrap.scrollWidth <= wrap.clientWidth);
	return R;`})
	for _, k := range []string{"fits", "headersOneLine", "hiddenBefore", "shown", "rowUnmoved", "belowTheRow", "fitsOpen"} {
		if got[k] != 1 {
			t.Errorf("%s = %v", k, got[k])
		}
	}
}

// A release's notes take at most two lines beside the desktop's other columns, and "withdrawn" with
// its date stays under its chip: no wider than a caption, against the chip's edge, on a phone too.
func TestReleasesNotesAndWithdrawnCaption(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	e.login()
	chromeOrSkip(t)
	for _, w := range []int{1360, 390} {
		got := e.layout(t, layoutOpts{Path: "/releases", CSS: e.appCSS(t), W: w, Probe: `
	var R = {};
	function n(b) { return b ? 1 : 0; }
	function lines(el) { return Math.round(el.getBoundingClientRect().height / parseFloat(getComputedStyle(el).lineHeight)); }
	var row = document.getElementById('rel-1.3.9');
	R.noteLines = lines(row.querySelector('td.dev-cell small'));
	var chip = row.querySelector('td.state-cell .st').getBoundingClientRect(), cap = row.querySelector('td.state-cell small');
	var c = cap.getBoundingClientRect();
	R.captionLines = lines(cap);
	R.captionAtChip = n(Math.min(Math.abs(c.left - chip.left), Math.abs(c.right - chip.right)) <= 1 && c.top >= chip.bottom - 1 && c.top - chip.bottom <= 6 && c.width - chip.width <= 48);
	var wrap = document.querySelector('.table-wrap');
	R.fits = n(wrap.scrollWidth <= wrap.clientWidth);
	return R;`})
		if got["noteLines"] > 2 || got["captionLines"] != 2 || got["captionAtChip"] != 1 || got["fits"] != 1 {
			t.Errorf("at %d px: %v", w, got)
		}
	}
}

func TestReleasesPageStates(t *testing.T) {
	t.Parallel()
	t.Run("updates_off", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.login()
		body := e.page("/releases", 200)
		mustContain(t, "off", body, "Agent updates are off", "releases_dir", "release_public_keys")
		for _, not := range []string{"Registered releases", "Scan now", "Rejected files"} {
			if strings.Contains(body, not) {
				t.Errorf("updates off shows %q", not)
			}
		}
	})
	t.Run("never_ran", func(t *testing.T) {
		t.Parallel()
		e, _ := updatesEnv(t, func() *store.JobState { return nil }, nil)
		e.login()
		mustContain(t, "never", e.page("/releases", 200), "Release manifests not checked.", "release-check has not run yet")
	})
	t.Run("stale", func(t *testing.T) {
		t.Parallel()
		var e *env
		e, _ = updatesEnv(t, func() *store.JobState {
			at := e.now.Add(-2 * time.Hour)
			return &store.JobState{Name: health.ReleaseCheckJob, LastStatus: "ok", LastFinishedAt: &at}
		}, nil)
		e.login()
		mustContain(t, "stale", e.page("/releases", 200), "Release manifests not checked.", "has not run for 120 min")
	})
	t.Run("failed", func(t *testing.T) {
		t.Parallel()
		var e *env
		e, _ = updatesEnv(t, func() *store.JobState {
			at := e.now.Add(-5 * time.Minute)
			return &store.JobState{Name: health.ReleaseCheckJob, LastStatus: "error", LastErrorClass: "io", LastFinishedAt: &at}
		}, nil)
		e.login()
		mustContain(t, "failed", e.page("/releases", 200), "The newest release-check failed (io)")
	})
	t.Run("unreadable_directory", func(t *testing.T) {
		t.Parallel()
		e, _ := updatesEnv(t, nil, func() ([]releases.Result, error) { return nil, context.DeadlineExceeded })
		e.login()
		mustContain(t, "unreadable", e.page("/releases", 200), "The releases directory could not be read")
	})
	t.Run("clean_directory", func(t *testing.T) {
		t.Parallel()
		e, _ := updatesEnv(t, nil, func() ([]releases.Result, error) { return nil, nil })
		e.login()
		mustContain(t, "clean", e.page("/releases", 200), "No file was rejected at the newest scan")
	})
	t.Run("no_releases", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		if err := e.st.Write(context.Background(), func(tx *store.Tx) error {
			_, err := tx.Exec(`DELETE FROM agent_releases`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		e.svc.Fleet.Releases = &health.Releases{Scan: func() ([]releases.Result, error) { return nil, nil }, Job: func() *store.JobState { return fixtures.ReleaseCheckJob(e.now) }}
		e.login()
		body := e.page("/releases", 200)
		mustContain(t, "empty", body, "No releases yet", "cryo-release")
		if strings.Contains(body, "Registered releases") {
			t.Error("an empty table is drawn")
		}
	})
}

// The Releases page and its posts are the owner's; an admin is not offered them.
func TestReleasesPageIsTheOwners(t *testing.T) {
	t.Parallel()
	e, scans := updatesEnv(t, nil, nil)
	e.signInAs("rel-ad", "admin", nil)
	if body := e.page("/", 200); strings.Contains(body, `href="/releases"`) {
		t.Error("an admin's navigation offers Releases")
	}
	e.page("/releases", 403)
	if res, _ := e.post("/ui/releases/scan", url.Values{}, false); res.StatusCode != 403 || scans.Load() != 0 {
		t.Fatalf("admin scan: %d, %d scans", res.StatusCode, scans.Load())
	}
}

func TestReleasesPagePosts(t *testing.T) {
	t.Parallel()
	e, scans := updatesEnv(t, nil, nil)
	e.login()
	ctx := context.Background()
	res, _ := e.post("/ui/releases/scan", url.Values{}, false)
	// The test console is a fixtures-mode one, whose Scan now reads its directory at once.
	if res.StatusCode != 303 || scans.Load() != 1 || !strings.HasPrefix(res.Header.Get("Location"), "/releases?msg=scanned") {
		t.Fatalf("scan: %d %s, %d scans", res.StatusCode, res.Header.Get("Location"), scans.Load())
	}
	mustContain(t, "scan notice", e.page(res.Header.Get("Location"), 200), "Scanned.")
	res, _ = e.post("/ui/releases/1.5.0/promote", url.Values{}, false)
	if res.StatusCode != 303 || !strings.Contains(res.Header.Get("Location"), "msg=promoted") {
		t.Fatalf("promote: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if r, _ := e.st.GetRelease(ctx, "1.5.0"); r.Channel != store.ReleaseChannelStable {
		t.Fatalf("not promoted: %+v", r.Channel)
	}
	mustContain(t, "promoted", e.page(res.Header.Get("Location"), 200), "Promoted to stable.")
	if e.audits("release.promote") != 1 {
		t.Error("promote wrote no audit row")
	}
	res, _ = e.post("/ui/releases/1.5.0/withdraw", url.Values{}, false)
	if res.StatusCode != 303 || !strings.Contains(res.Header.Get("Location"), "msg=withdrawn") {
		t.Fatalf("withdraw: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if r, _ := e.st.GetRelease(ctx, "1.5.0"); !r.Withdrawn() {
		t.Fatal("not withdrawn")
	}
	if res, _ = e.post("/ui/releases/1.3.9/promote", url.Values{}, false); !strings.Contains(res.Header.Get("Location"), "msg=err_withdrawn") {
		t.Fatalf("promote withdrawn: %s", res.Header.Get("Location"))
	}
	if res, _ = e.post("/ui/releases/9.9.9/withdraw", url.Values{}, false); !strings.Contains(res.Header.Get("Location"), "msg=err_no_release") {
		t.Fatalf("withdraw unknown: %s", res.Header.Get("Location"))
	}
	if res, _ = e.do("POST", "/ui/releases/1.4.2/withdraw", url.Values{"csrf_token": {"wrong"}}, "Origin", e.srv.URL); res.StatusCode != 403 {
		t.Fatalf("a post without its CSRF token: %d", res.StatusCode)
	}
}

func TestDeviceWithoutItsRollbackCopy(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	ctx, id := context.Background(), e.dev["LEGAL-PC-01"]
	if err := e.st.AgentUpsertPresence(ctx, id, store.Presence{ReceivedAt: e.now, ServiceState: "idle", AgentVersion: "1.4.2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.AgentRecordUpdateStatus(ctx, id, store.UpdateReport{TargetVersion: "1.4.2", State: "failed", Reason: "internal", Attempt: 1, Since: e.now}); err != nil {
		t.Fatal(err)
	}
	e.login()
	const want = "1.4.2 runs, but its rollback copy (the signed MSI) is missing on the device"
	mustContain(t, "device page", e.page("/devices/"+id+"/settings", 200), "FAILED", "Release "+want, "run the RMM installer once on it")
}

func TestDeviceAgentUpdatesBlock(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	e.login()
	block := func(host string) string {
		body := e.page("/devices/"+e.dev[host]+"/settings", 200)
		return regexp.MustCompile(`(?s)<section class="stack" id="agent-updates".*?</section>`).FindString(body)
	}
	b := block("FRONTDESK-01")
	mustContain(t, "failed", b, "Agent updates", "FAILED", "Release 1.5.0, attempt 2: the downloaded MSI is not the file that was signed", "Pilot (receives agent updates first)",
		"Pin version", `<option value="" selected>Follow ring</option>`, `<option value="1.5.0">1.5.0 (pilot)</option>`, "Update now", "last reported")
	if strings.Contains(b, "1.3.9") {
		t.Error("a withdrawn release is offered as a pin")
	}
	if strings.Contains(b, "Retry update") {
		t.Error("a failed update with no block offers Retry update")
	}
	b = block("TECH-BENCH-07")
	mustContain(t, "rolled back", b, "ROLLED BACK", "the new version never checked in", "1.5.0 rolled back on this device", "Retry update", `name="version" value="1.5.0"`)
	// It runs 1.4.2, its target while 1.5.0 is blocked: Update now has nothing to do and says so.
	mustContain(t, "at its target", b, `disabled aria-describedby="upd-now-help">Update now</button>`, "The device already runs its target, 1.4.2")
	if strings.Contains(b, nowButton) {
		t.Error("Update now is offered to a device that runs its target")
	}
	b = block("KIOSK-WAIT-01")
	mustContain(t, "held", b, "Held by its pin.", "Pinned to 1.3.9, which was withdrawn", `<option value="1.3.9" selected>1.3.9 (withdrawn)</option>`, "The pin holds this device")
	b = block("NEW-EXAM-6")
	mustContain(t, "not seen", b, "NOT SEEN", "reports no update state")

	// A pin change is not a retry: the block stands and the button stays.
	bench := e.dev["TECH-BENCH-07"]
	if res, _ := e.post("/ui/devices/"+bench+"/update/pin", url.Values{"version": {"1.4.2"}}, false); !strings.Contains(res.Header.Get("Location"), "cmd=upd_pinned") {
		t.Fatalf("pin: %s", res.Header.Get("Location"))
	}
	b = block("TECH-BENCH-07")
	if !strings.Contains(b, ">Retry update</button>") || strings.Contains(b, "Retry requested") {
		t.Errorf("after a pin change the block must stand and no retry be claimed:\n%s", b)
	}
	// Retry: the block goes and, with its command queued after the rollback, the page says the retry
	// is waiting rather than offer the button again.
	retry := func(key string) string {
		t.Helper()
		res, _ := e.post("/ui/devices/"+bench+"/update/retry", url.Values{"version": {"1.5.0"}, "key": {key}}, false)
		if res.StatusCode != 303 {
			t.Fatalf("retry %s: %d", key, res.StatusCode)
		}
		return res.Header.Get("Location")
	}
	loc := retry("ui-retry-1")
	if !strings.Contains(loc, "cmd=upd_retry") {
		t.Fatalf("retry: %s", loc)
	}
	body := e.page(loc, 200)
	mustContain(t, "retried", body, "Retry requested.", "Retry requested for 1.5.0, waiting for the agent to report.")
	if strings.Contains(regexp.MustCompile(`(?s)<section class="stack" id="agent-updates".*?</section>`).FindString(body), ">Retry update</button>") {
		t.Error("the Retry update button is offered again after the retry")
	}
	// A double submit (the same key) lands on the first one's answer; a new key has nothing to retry.
	if loc = retry("ui-retry-1"); !strings.Contains(loc, "cmd=upd_retry") {
		t.Fatalf("a double submit: %s", loc)
	}
	if loc = retry("ui-retry-2"); !strings.Contains(loc, "cmd=err_upd_not_blocked") {
		t.Fatalf("a new key after the retry: %s", loc)
	}
	if n := countAudits(t, e, "device.update.retry", bench); n != 1 {
		t.Errorf("%d device.update.retry rows, want 1", n)
	}
	// The agent answers the retry's command without a new report: no block and no retry waiting,
	// so the page claims neither.
	failUpdateCommands(t, e, bench)
	b = block("TECH-BENCH-07")
	mustContain(t, "retry answered", b, "1.5.0 rolled back on this device and is not blocked here, and no retry is waiting for the agent.")
	if strings.Contains(b, "Retry requested") || strings.Contains(b, ">Retry update</button>") {
		t.Errorf("a retry is claimed or offered after its command was answered:\n%s", b)
	}
	// A rollback of a version the console never registered is never blocked: nothing to retry, and
	// no retry is claimed.
	exam := e.dev["EXAM-ROOM-3"]
	if _, err := e.st.AgentRecordUpdateStatus(context.Background(), exam, store.UpdateReport{TargetVersion: "9.9.9", State: "rolled_back",
		Reason: "not_confirmed", Attempt: 1, Since: e.now}); err != nil {
		t.Fatal(err)
	}
	b = block("EXAM-ROOM-3")
	mustContain(t, "unregistered rollback", b, "9.9.9 rolled back on this device. It is not a release this console registered, so it is not blocked here and there is nothing to retry.")
	if strings.Contains(b, "Retry requested") || strings.Contains(b, ">Retry update</button>") {
		t.Errorf("an unregistered rollback claims or offers a retry:\n%s", b)
	}

	// Pin, Follow ring, Update now.
	dev := e.dev["DR-OFFICE-PC"]
	var res *http.Response
	if res, _ = e.post("/ui/devices/"+dev+"/update/pin", url.Values{"version": {"1.5.0"}}, false); !strings.Contains(res.Header.Get("Location"), "cmd=upd_pinned") {
		t.Fatalf("pin: %s", res.Header.Get("Location"))
	}
	if res, _ = e.post("/ui/devices/"+dev+"/update/pin", url.Values{"version": {"1.3.9"}}, false); !strings.Contains(res.Header.Get("Location"), "cmd=err_upd_pin") {
		t.Fatalf("pin withdrawn: %s", res.Header.Get("Location"))
	}
	if res, _ = e.post("/ui/devices/"+dev+"/update/now", url.Values{}, false); !strings.Contains(res.Header.Get("Location"), "cmd=upd_now") {
		t.Fatalf("update now: %s", res.Header.Get("Location"))
	}
	mustContain(t, "now notice", e.page(res.Header.Get("Location"), 200), "Update now queued.")
	if res, _ = e.post("/ui/devices/"+dev+"/update/pin", url.Values{"version": {""}}, false); !strings.Contains(res.Header.Get("Location"), "cmd=upd_follow") {
		t.Fatalf("follow ring: %s", res.Header.Get("Location"))
	}
	// The Commands tab words update_agent; an agent without a release key says what to do instead.
	failUpdateCommands(t, e, dev)
	mustContain(t, "self-update off", e.page("/devices/"+dev+"/settings", 200), "No self-update.", "This agent was built without a release key; update it with your RMM.")
}

// The updates lab drill, steps 4 and 5: the page says that a newer release is on offer before the agent has
// asked for it, and does not queue an Update now that can never do anything.
func TestDeviceUpdateBlockSaysWhatIsOnOffer(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	e.login()
	rel := e.svc.Fleet.Releases
	id := e.dev["DR-OFFICE-PC"] // runs 1.4.2, state updated
	const offered = "Release 1.5.0 is offered to this device, and its agent has not reported on it."
	block := func() string {
		return regexp.MustCompile(`(?s)<section class="stack" id="agent-updates".*?</section>`).FindString(e.page("/devices/"+id+"/settings", 200))
	}
	pin := func(v string) {
		t.Helper()
		if res, _ := e.post("/ui/devices/"+id+"/update/pin", url.Values{"version": {v}}, false); !strings.Contains(res.Header.Get("Location"), "cmd=upd_") {
			t.Fatalf("pin %s: %s", v, res.Header.Get("Location"))
		}
	}
	if b := block(); strings.Contains(b, "is offered to this device") {
		t.Errorf("an offer is claimed at the target:\n%s", b)
	}
	pin("1.5.0")
	mustContain(t, "newer", block(), "UPDATED", offered, nowButton)
	// Reported on already: no such sentence.
	res := regexp.MustCompile(`(?s)<section class="stack" id="agent-updates".*?</section>`).FindString(e.page("/devices/"+e.dev["FRONTDESK-01"]+"/settings", 200))
	if strings.Contains(res, "is offered to this device") {
		t.Errorf("the offer is repeated for a release the agent has reported on:\n%s", res)
	}
	// It runs a newer version than its pin.
	set := func(q string, args ...any) {
		t.Helper()
		if err := e.st.Write(context.Background(), func(tx *store.Tx) error { _, err := tx.Exec(q, args...); return err }); err != nil {
			t.Fatal(err)
		}
	}
	set(`UPDATE devices SET agent_version = '1.6.0' WHERE id = ?`, id)
	b := block()
	if strings.Contains(b, "at once with Update now") {
		t.Error("the disabled button is recommended")
	}
	mustContain(t, "older", b, `disabled aria-describedby="upd-now-help">Update now</button>`, "The device runs 1.6.0, newer than its target 1.5.0. Agents never go back to an older version")
	if strings.Contains(b, nowButton) || strings.Contains(b, "is offered to this device") {
		t.Errorf("an update to an older version is offered:\n%s", b)
	}
	// A page loaded before that still has the button: the post is refused, nothing is queued.
	if res, _ := e.post("/ui/devices/"+id+"/update/now", url.Values{"key": {"ui-older"}}, false); strings.Contains(res.Header.Get("Location"), "cmd=upd_now") {
		t.Errorf("an Update now to an older version was queued: %s", res.Header.Get("Location"))
	}
	// A development build is never answered with a release.
	set(`UPDATE devices SET agent_version = 'v1.4.2-3-gabc' WHERE id = ?`, id)
	b = block()
	mustContain(t, "development build", b, "which never updates itself")
	if strings.Contains(b, nowButton) || strings.Contains(b, "is offered to this device") {
		t.Errorf("an update of a development build is offered:\n%s", b)
	}
	// At its target without any report: nothing is on offer.
	set(`UPDATE devices SET agent_version = '1.5.0' WHERE id = ?`, id)
	set(`DELETE FROM device_update_state WHERE device_id = ?`, id)
	if b = block(); strings.Contains(b, "is offered to this device") {
		t.Errorf("an offer is claimed at the target without a report:\n%s", b)
	}
	// An agent built without self-update never asks.
	set(`UPDATE devices SET agent_version = '1.4.2' WHERE id = ?`, id)
	mustContain(t, "never reported", block(), "NOT SEEN", offered)
	if res, _ := e.post("/ui/devices/"+id+"/update/now", url.Values{"key": {"ui-off"}}, false); !strings.Contains(res.Header.Get("Location"), "cmd=upd_now") {
		t.Fatalf("update now: %s", res.Header.Get("Location"))
	}
	e.svc.Fleet.Releases = nil // updates off in this console
	if b = block(); strings.Contains(b, "is offered to this device") {
		t.Errorf("an offer is claimed while updates are off:\n%s", b)
	}
	e.svc.Fleet.Releases = rel
	failUpdateCommands(t, e, id)
	b = block()
	mustContain(t, "self-update off", b, "No self-update.")
	if strings.Contains(b, "is offered to this device") {
		t.Errorf("an agent without self-update is said to ask for its release:\n%s", b)
	}
}

// The device page's Retry when an Update now of the same version is still queued: the retry
// coalesces with it, and a double submit (the same key) lands on the first one's answer. A key that
// Update now already used is refused, and the block and its button stay.
func TestDeviceRetryWithAnUpdateNowInFlight(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	e.login()
	dev := e.dev["DR-OFFICE-PC"]
	post := func(action, key string) string {
		t.Helper()
		res, _ := e.post("/ui/devices/"+dev+"/update/"+action, url.Values{"version": {"1.5.0"}, "key": {key}}, false)
		if res.StatusCode != 303 {
			t.Fatalf("%s %s: %d", action, key, res.StatusCode)
		}
		return res.Header.Get("Location")
	}
	rollBack := func(attempt int) {
		t.Helper()
		out, err := e.st.AgentRecordUpdateStatus(context.Background(), dev, store.UpdateReport{TargetVersion: "1.5.0", State: "rolled_back",
			Reason: "not_confirmed", Attempt: attempt, Since: e.now})
		if err != nil || !out.Blocked {
			t.Fatalf("roll back: %+v %v", out, err)
		}
	}
	blocked := func() bool {
		t.Helper()
		return strings.Contains(e.page("/devices/"+dev+"/settings", 200), ">Retry update</button>")
	}
	post("pin", "")
	if loc := post("now", "now-1"); !strings.Contains(loc, "cmd=upd_now") {
		t.Fatalf("update now: %s", loc)
	}
	rollBack(1)

	loc := post("retry", "now-1")
	if !strings.Contains(loc, "cmd=err_upd_key") {
		t.Errorf("a retry with Update now's key: %s", loc)
	}
	mustContain(t, "refused key", e.page(loc, 200), "Not retried.")
	if !blocked() || countAudits(t, e, "device.update.retry", dev) != 0 {
		t.Error("a refused retry changed something")
	}

	for i := 0; i < 2; i++ { // the second is the double submit
		if loc = post("retry", "r-1"); !strings.Contains(loc, "cmd=upd_retry") {
			t.Fatalf("submit %d: %s", i+1, loc)
		}
	}
	mustContain(t, "retry waiting", e.page(loc, 200), "Retry requested for 1.5.0, waiting for the agent to report.")
	if n := countAudits(t, e, "device.update.retry", dev); n != 1 {
		t.Errorf("%d device.update.retry rows after a double submit, want 1", n)
	}
	// A second rollback: the old key never clears the new block, a new one does.
	rollBack(2)
	if loc = post("retry", "r-1"); !strings.Contains(loc, "cmd=upd_retry") || !blocked() {
		t.Errorf("the old key after a second rollback: %s, blocked %v", loc, blocked())
	}
	if loc = post("retry", "r-2"); !strings.Contains(loc, "cmd=upd_retry") || blocked() {
		t.Errorf("a new key after a second rollback: %s, blocked %v", loc, blocked())
	}
}

// A double click sends two posts at once: both land on "Retry requested", whichever order they
// commit in. Many rounds, because the window between the handler's two reads is short (with the
// reads the other way round about one round in fifteen went wrong).
func TestDeviceRetryDoubleSubmitAtOnce(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	e.login()
	dev := e.dev["DR-OFFICE-PC"]
	e.post("/ui/devices/"+dev+"/update/pin", url.Values{"version": {"1.5.0"}}, false)
	const rounds = 100
	for i := 1; i <= rounds; i++ {
		out, err := e.st.AgentRecordUpdateStatus(context.Background(), dev, store.UpdateReport{TargetVersion: "1.5.0", State: "rolled_back",
			Reason: "not_confirmed", Attempt: i, Since: e.now})
		if err != nil || !out.Blocked {
			t.Fatalf("roll back %d: %+v %v", i, out, err)
		}
		var wg sync.WaitGroup
		for j := 0; j < 2; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, _ := e.post("/ui/devices/"+dev+"/update/retry", url.Values{"version": {"1.5.0"}, "key": {fmt.Sprintf("double-%d", i)}}, false)
				if loc := res.Header.Get("Location"); !strings.Contains(loc, "cmd=upd_retry") {
					t.Errorf("round %d: %s", i, loc)
				}
			}()
		}
		wg.Wait()
	}
	if n := countAudits(t, e, "device.update.retry", dev); n != rounds {
		t.Errorf("%d device.update.retry rows after %d double submits", n, rounds)
	}
}

// nowButton is the enabled Update now button (a disabled one says why beside it).
const nowButton = `type="submit" aria-describedby="upd-now-help">Update now</button>`

// failUpdateCommands has the device's agent answer every update_agent command it is handed with
// self_update_off.
func failUpdateCommands(t *testing.T, e *env, deviceID string) {
	t.Helper()
	cmds, err := e.st.AgentNextCommands(context.Background(), deviceID, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cmds {
		if c.Type == store.CommandUpdateAgent {
			if _, err := e.st.AgentAckCommand(context.Background(), deviceID, c.ID, store.CommandAck{Status: "failed", Result: json.RawMessage(`{"reason":"self_update_off"}`)}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func countAudits(t *testing.T, e *env, action, objectID string) int {
	t.Helper()
	l, err := e.st.ListAudit(context.Background(), store.ScopeAll(), store.AuditFilter{Action: action, ObjectID: objectID}, store.Page{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return len(l.Items)
}

func TestDeviceAgentUpdatesByRoleAndUpdatesOff(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	if err := e.st.Write(context.Background(), func(tx *store.Tx) error { // a newer release on offer, not reported on yet
		_, err := tx.Exec(`UPDATE devices SET target_version = '1.5.0' WHERE id = ?`, e.dev["DR-OFFICE-PC"])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const offered, atOnce = "asks about once an hour", "or at once with Update now"
	e.signInAs("upd-ro", "read_only", nil)
	if b := e.page("/devices/"+e.dev["DR-OFFICE-PC"]+"/settings", 200); !strings.Contains(b, offered) || strings.Contains(b, atOnce) {
		t.Error("a read-only account is told to use a button it does not have, or not told of the offer")
	}
	b := e.page("/devices/"+e.dev["TECH-BENCH-07"]+"/settings", 200)
	mustContain(t, "read only", b, "Agent updates", "Pinning a version needs the admin role.", "Update now and Retry update need the operator role.")
	if strings.Contains(b, nowButton) || strings.Contains(b, ">Retry update</button>") || strings.Contains(b, ">Save pin</button>") {
		t.Error("a read-only account is offered an update control")
	}
	e.signInAs("upd-op", "operator", nil)
	if b := e.page("/devices/"+e.dev["DR-OFFICE-PC"]+"/settings", 200); !strings.Contains(b, atOnce) {
		t.Error("an operator is not told of Update now")
	}
	b = e.page("/devices/"+e.dev["FRONTDESK-01"]+"/settings", 200)
	if !strings.Contains(b, nowButton) || strings.Contains(b, ">Save pin</button>") {
		t.Error("an operator gets Update now but not the pin")
	}
	if res, _ := e.post("/ui/devices/"+e.dev["FRONTDESK-01"]+"/update/pin", url.Values{"version": {""}}, false); res.StatusCode != 403 {
		t.Fatalf("operator pin: %d", res.StatusCode)
	}

	off := newEnv(t)
	off.login()
	b = off.page("/devices/"+off.dev["FRONTDESK-01"]+"/settings", 200)
	mustContain(t, "off", b, "Updates are off.", "releases_dir", "release_public_keys")
	if strings.Contains(b, "Update now</button>") {
		t.Error("updates off offers Update now")
	}
	if res, _ := off.post("/ui/devices/"+off.dev["FRONTDESK-01"]+"/update/now", url.Values{}, false); !strings.Contains(res.Header.Get("Location"), "cmd=err_upd_off") {
		t.Fatalf("update now with updates off: %s", res.Header.Get("Location"))
	}
}
