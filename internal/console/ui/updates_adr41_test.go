package ui

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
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
	if n := strings.Count(body, ">Promote to stable…</summary>"); n != 1 {
		t.Errorf("%d Promote buttons, want 1 (1.5.0)", n)
	}
	if n := strings.Count(body, ">Withdraw…</summary>"); n != 2 {
		t.Errorf("%d Withdraw buttons, want 2 (1.5.0 and 1.4.2)", n)
	}
	// The pilot release's rollout counts its devices by state.
	row := regexp.MustCompile(`(?s)<tr id="rel-1\.5\.0".*?</tr>`).FindString(body)
	mustContain(t, "1.5.0 row", row, "FAILED", "ROLLED BACK", "DOWNLOADING", "WAITING", "PENDING", "VERIFYING", "INSTALLING")
	if strings.Contains(body, `id="rollout"`) {
		t.Error("a rollout is open without being asked for")
	}
	// The rollout, opened from the row, without JavaScript.
	body = e.page("/releases?rollout=1.5.0", 200)
	roll := regexp.MustCompile(`(?s)<section class="card flow relsec" id="rollout".*?</section>`).FindString(body)
	mustContain(t, "rollout", roll, "Rollout of", "FRONTDESK-01", "Summit Eye Care", "Pilot", "the downloaded MSI is not the file that was signed",
		"TECH-BENCH-07", "rolled back here: waits for Retry update", "DR-LAPTOP-03", "pinned to", "INSTALLING", "Close")
	if body = e.page("/releases?rollout=9.9.9", 200); !strings.Contains(body, "No such release") {
		t.Error("an unknown rollout says nothing")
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
	b = block("KIOSK-WAIT-01")
	mustContain(t, "held", b, "Held by its pin.", "Pinned to 1.3.9, which was withdrawn", `<option value="1.3.9" selected>1.3.9 (withdrawn)</option>`, "The pin holds this device")
	b = block("NEW-EXAM-6")
	mustContain(t, "not seen", b, "NOT SEEN", "has not reported an update state")

	// Retry: the block goes and the page says the retry is waiting, not to press the button again.
	res, _ := e.post("/ui/devices/"+e.dev["TECH-BENCH-07"]+"/update/retry", url.Values{"version": {"1.5.0"}}, false)
	if res.StatusCode != 303 || !strings.Contains(res.Header.Get("Location"), "cmd=upd_retry") {
		t.Fatalf("retry: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	body := e.page(res.Header.Get("Location"), 200)
	mustContain(t, "retried", body, "Retry requested.", "Retry requested for 1.5.0, waiting for the agent to report.")
	if strings.Contains(regexp.MustCompile(`(?s)<section class="stack" id="agent-updates".*?</section>`).FindString(body), ">Retry update</button>") {
		t.Error("the Retry update button is offered again after the retry")
	}
	if res, _ = e.post("/ui/devices/"+e.dev["TECH-BENCH-07"]+"/update/retry", url.Values{"version": {"1.5.0"}}, false); !strings.Contains(res.Header.Get("Location"), "cmd=err_upd_not_blocked") {
		t.Fatalf("a second retry: %s", res.Header.Get("Location"))
	}

	// Pin, Follow ring, Update now.
	dev := e.dev["DR-OFFICE-PC"]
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
	cmds, err := e.st.AgentNextCommands(context.Background(), dev, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cmds {
		if c.Type == store.CommandUpdateAgent {
			if _, err := e.st.AgentAckCommand(context.Background(), dev, c.ID, store.CommandAck{Status: "failed", Result: json.RawMessage(`{"reason":"self_update_off"}`)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	mustContain(t, "self-update off", e.page("/devices/"+dev+"/settings", 200), "No self-update.", "This agent was built without a release key; update it with your RMM.")
}

func TestDeviceAgentUpdatesByRoleAndUpdatesOff(t *testing.T) {
	t.Parallel()
	e, _ := updatesEnv(t, nil, nil)
	e.signInAs("upd-ro", "read_only", nil)
	b := e.page("/devices/"+e.dev["TECH-BENCH-07"]+"/settings", 200)
	mustContain(t, "read only", b, "Agent updates", "Pinning a version needs the admin role.", "Update now and Retry update need the operator role.")
	if strings.Contains(b, ">Update now</button>") || strings.Contains(b, ">Retry update</button>") || strings.Contains(b, ">Save pin</button>") {
		t.Error("a read-only account is offered an update control")
	}
	e.signInAs("upd-op", "operator", nil)
	b = e.page("/devices/"+e.dev["FRONTDESK-01"]+"/settings", 200)
	if !strings.Contains(b, ">Update now</button>") || strings.Contains(b, ">Save pin</button>") {
		t.Error("an operator gets Update now but not the pin")
	}
	if res, _ := e.post("/ui/devices/"+e.dev["FRONTDESK-01"]+"/update/pin", url.Values{"version": {""}}, false); res.StatusCode != 403 {
		t.Fatalf("operator pin: %d", res.StatusCode)
	}

	off := newEnv(t)
	off.login()
	b = off.page("/devices/"+off.dev["FRONTDESK-01"]+"/settings", 200)
	mustContain(t, "off", b, "Updates are off.", "releases_dir", "release_public_keys")
	if strings.Contains(b, ">Update now</button>") {
		t.Error("updates off offers Update now")
	}
	if res, _ := off.post("/ui/devices/"+off.dev["FRONTDESK-01"]+"/update/now", url.Values{}, false); !strings.Contains(res.Header.Get("Location"), "cmd=err_upd_off") {
		t.Fatalf("update now with updates off: %s", res.Header.Get("Location"))
	}
}
