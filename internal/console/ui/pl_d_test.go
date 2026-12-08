package ui

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/restores"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// PL-D: what the operator saw on the production console during the P22 lab (docs/lab/p22-acceptance.md).

func mustNotContain(t *testing.T, name, body string, banned ...string) {
	t.Helper()
	for _, b := range banned {
		if strings.Contains(body, b) {
			t.Errorf("%s: contains %q", name, b)
		}
	}
}

// (a) The select step says nothing about a zip before a destination is chosen: a link is "not restored"
// in every destination (the agent deletes a link of the snapshot from its working folder and counts it
// skipped; the zip leaves it out).
func TestPLD_A_TheSelectStepDoesNotTalkAboutZips(t *testing.T) {
	t.Parallel()
	if got := nodeWhat("symlink"); got != "a link: links are not restored" || strings.Contains(got, "zip") {
		t.Errorf("a link in the listing: %q", got)
	}
	e := newEnv(t)
	e.login()
	e.seedP22(t)
	e.be.Files = fixtures.P22Files()
	id := e.dev["FRONTDESK-H1"]
	_, body := e.post("/ui/devices/"+id+"/restore", vv("snapshot", fixtures.FixtureSnapshotID, "dir", fixtures.P22FormsFolder), false)
	mustContain(t, "select step", body, "links are not restored", `name="step" value="select"`)
	mustNotContain(t, "select step", body, "left out of a zip")
}

// (b) guard_refused tells the truth in every case the agent emits it (a working folder refused by the
// root rule, one that cannot be made, the device's restic failing its integrity check, a later drive's
// folder refused after an earlier drive was placed): no "nothing was written", no folder blamed alone,
// and advice that does not send a new-folder restore to the folder that was just refused (the new-folder
// root C:\CryoBackup-Restore is itself checked by the same root rule, internal/agent/restore.go).
func TestPLD_B_GuardRefusedDoesNotSendTheOperatorToAFolder(t *testing.T) {
	t.Parallel()
	if got := restores.DescribeOutcome(store.RestoreRequest{Mode: store.RestoreModeDevicePath, Status: "failed", ErrorClass: "guard_refused"}).Text; got != "FAILED: the device's safety check stopped the restore." {
		t.Errorf("headline: %q", got)
	}
	// A restore to a new folder: no suggestion of a new folder, the zip instead, the fixed folder named.
	nf := deviceNext("failed", "guard_refused", store.RestoreModeDevicePath)
	mustContain(t, "new-folder next step", nf, "No file that was already on the device was changed", "CryoBackup-Restore folder", "link, junction or mount point",
		"Administrators or SYSTEM", "failed its integrity check", "download the files as a zip instead", "never the folder")
	mustNotContain(t, "new-folder next step", nf, "restore to a new folder", "Nothing was written", "remove it", "remove the folder", "says which folder", "earlier drive")
	// A restore to the original location: the zip or a new folder; an earlier drive may be in place.
	orig := deviceNext("failed", "guard_refused", store.RestoreModeDeviceOriginal)
	mustContain(t, "original-location next step", orig, "link, junction or mount point", "Administrators or SYSTEM", "failed its integrity check",
		"files on an earlier drive may already be in place", "Download the files as a zip instead, or restore to a new folder", "never the folder")
	mustNotContain(t, "original-location next step", orig, "Nothing was written", "nothing was changed", "remove it", "remove the folder", "says which folder", "No file that was already")
	e := newEnv(t)
	e.login()
	e.seedP22(t)
	var guard fixtures.P22Restore
	for _, r := range fixtures.P22Restores() {
		if r.Key == "device-failed-guard" {
			guard = r
		}
	}
	if guard.Mode != store.RestoreModeDevicePath {
		t.Fatalf("the failed-guard fixture is %q, want a new-folder restore", guard.Mode)
	}
	_, body := e.do("GET", "/restores/"+guard.ID, nil)
	mustContain(t, "new-folder status page", body, "the device&#39;s safety check stopped the restore", "No file that was already on the device was changed", "download the files as a zip instead")
	mustNotContain(t, "new-folder status page", body, "restore to a new folder", "before it wrote anything", "Nothing was written", "so nothing was changed", "remove the folder", "which folder", "remove it and run")
	// The same refusal of an original-location restore says the other thing.
	if err := e.st.Write(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE restore_requests SET mode = ? WHERE id = ?`, store.RestoreModeDeviceOriginal, guard.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, body = e.do("GET", "/restores/"+guard.ID, nil)
	mustContain(t, "original-location status page", body, "the device&#39;s safety check stopped the restore", "files on an earlier drive may already be in place", "or restore to a new folder")
	mustNotContain(t, "original-location status page", body, "before it wrote anything", "Nothing was written", "so nothing was changed", "No file that was already")
}

// (c) The destination step and the review say where a "new folder" restore puts its files.
func TestPLD_C_TheNewFolderDestinationShowsItsPath(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	e.seedP22(t)
	id := e.dev["DR-OFFICE-PC"]
	docs := "/C/Users/Public/Documents"
	_, body := e.do("GET", "/devices/"+id+"/restore", nil)
	_, body = e.click(t, id, body, vv("dir", docs))
	_, body = e.click(t, id, body, vv("path", docs+"/Quarterly-Report.txt", "action", "submit"))
	path := `&lt;system drive&gt;\CryoBackup-Restore\&lt;restore id&gt;\&lt;drive&gt;\...`
	mustContain(t, "destination", body, "A new folder on DR-OFFICE-PC", path, "The restore id is shown when it starts")
	_, body = e.click(t, id, body, vv("mode", "side", "action", "submit"))
	mustContain(t, "review", body, path, "Restore 1 item into a new folder on DR-OFFICE-PC")
	mustNotContain(t, "review", body, "a new CryoBackup-Restore folder")
	// The status page of a finished new-folder restore names the real restore id in the path.
	for _, r := range fixtures.P22Restores() {
		if r.Mode != store.RestoreModeDevicePath || r.Status != "delivered" || r.ErrorClass != "" {
			continue
		}
		_, page := e.do("GET", "/restores/"+r.ID, nil)
		mustContain(t, "status of "+r.Key, page, `&lt;system drive&gt;\CryoBackup-Restore\`+r.ID+`\&lt;drive&gt;\...`)
	}
}

// (d) The retire notice no longer says restoring is unavailable: a download is offered (ADR 0030).
func TestPLD_D_TheRetireNoticeMatchesADR0030(t *testing.T) {
	t.Parallel()
	if strings.Contains(retiredAdvice, "not available in the console yet") || !strings.Contains(retiredAdvice, "downloaded from it as a zip") {
		t.Errorf("retiredAdvice: %q", retiredAdvice)
	}
	e := newEnv(t)
	e.login()
	for _, path := range []string{"/devices/" + e.dev["FRONTDESK-01"], "/devices/" + e.dev["OLD-RECEPTION-PC"]} {
		mustNotContain(t, path, e.page(path, 200), "not available in the console yet")
	}
}

// (e) A retired device's page offers no command; the handlers refuse every one by themselves; the
// download (Restore files) stays.
func TestPLD_E_ARetiredDevicePageOffersNoCommandsAndTheHandlersRefuseThem(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	id := e.dev["OLD-RECEPTION-PC"]
	body := e.page("/devices/"+id, 200)
	for _, gone := range []string{"/backup-now", "/refresh-policy", "/check-in", "/cancel-run", `id="act-park"`, `id="act-retire"`, `id="act-backup-now"`, "Back up now", "Refresh policy", "Park…", "Retire…", "Check in now"} {
		mustNotContain(t, "retired device page", body, gone)
	}
	mustContain(t, "retired device page", body, `/devices/`+id+`/restore"`, "RETIRED")
	frag := e.page("/ui/devices/"+id+"/actions", 200)
	mustNotContain(t, "actions fragment", frag, "/backup-now", "Retire…", "Park…")
	// An active device still has them.
	active := e.page("/devices/"+e.dev["FRONTDESK-01"], 200)
	mustContain(t, "active device", active, "Back up now", "Refresh policy", "Park…", "Retire…")
	// The handlers refuse a retired device on their own, queue nothing and say why.
	before := len(e.commandsOf(id))
	for _, path := range []string{"backup-now", "refresh-policy", "check-in", "cancel-run"} {
		loc := e.postTo("/ui/devices/"+id+"/"+path, url.Values{"key": {"pld-" + path}}, 303)
		if !strings.Contains(loc, "cmd=err_retired") && !strings.Contains(loc, "cmd=err_no_run") {
			t.Errorf("POST %s on a retired device: %q", path, loc)
		}
	}
	if loc := e.postTo("/ui/devices/"+id+"/pause", url.Values{"when": {"4"}, "reason": {"x"}}, 303); !strings.Contains(loc, "cmd=err_retired") {
		t.Errorf("pause: %q", loc)
	}
	// Resume and retire change the device itself rather than queueing a command: neither may change
	// a retired device (its retired_at, reason and replacement stay, it is not parked or resumed).
	was, err := e.st.GetDevice(context.Background(), store.ScopeAll(), id)
	if err != nil {
		t.Fatal(err)
	}
	// A retire clears any pause (store/retire.go), so resume finds nothing parked and is a no-op
	// that answers "resumed": the check is that it changes and queues nothing.
	e.postTo("/ui/devices/"+id+"/resume", nil, 303)
	e.postTo("/ui/devices/"+id+"/retire", url.Values{"confirm": {was.Hostname}, "reason": {"a second retire must not rewrite the first"}, "replaced_by": {e.dev["FRONTDESK-02"]}}, 303)
	now, err := e.st.GetDevice(context.Background(), store.ScopeAll(), id)
	if err != nil {
		t.Fatal(err)
	}
	if now.RetiredAt == nil || !now.RetiredAt.Equal(*was.RetiredAt) || now.RetiredReason != was.RetiredReason || now.ReplacedByDeviceID != was.ReplacedByDeviceID ||
		(now.PausedAt == nil) != (was.PausedAt == nil) {
		t.Errorf("a retired device was changed by resume or retire: before %+v after %+v", was, now)
	}
	if after := len(e.commandsOf(id)); after != before {
		t.Errorf("a retired device was queued %d command(s)", after-before)
	}
}

// (f) Two devices of one customer with one host name are told apart wherever the name is shown; a name
// that is not shared has no hint.
func TestPLD_F_DevicesOfTheSameNameAreToldApart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	retired, active := e.dev["OLD-RECEPTION-PC"], e.dev["FRONTDESK-02"]
	// The same machine enrolled again: a second device with the first one's name, in another case.
	if err := e.st.Write(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE devices SET hostname = 'old-reception-pc' WHERE id = ?`, active)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	hint := func(id string) string {
		h := id
		if len(h) > 6 {
			h = h[len(h)-6:]
		}
		return "…" + h
	}
	hintOn := func(name, body, id string) {
		t.Helper()
		if !strings.Contains(body, `<span class="devhint">`) || !strings.Contains(body, hint(id)) {
			t.Errorf("%s: no hint %q for %s", name, hint(id), id)
		}
	}
	hintOn("board", e.page("/", 200), active)
	hintOn("board", e.page("/", 200), retired) // the retired list under the customer
	list := e.page("/devices", 200)
	hintOn("devices", list, active)
	hintOn("devices, retired list", list, retired)
	hintOn("device page", e.page("/devices/"+active, 200), active)
	hintOn("retired device page", e.page("/devices/"+retired, 200), retired)
	hintOn("restore wizard", e.page("/devices/"+retired+"/restore", 200), retired)
	hintOn("unseen", e.page("/fleet/unseen", 200), retired)
	if !strings.Contains(e.page("/devices/"+active, 200), "enrolled ") {
		t.Error("the hint has no enrolled date")
	}
	// A name that is not shared has no hint.
	solo := e.dev["FRONTDESK-01"]
	mustNotContain(t, "device page of a unique name", e.page("/devices/"+solo, 200), `class="devhint"`)
	mustNotContain(t, "wizard of a unique name", e.page("/devices/"+solo+"/restore", 200), `class="devhint"`)
}

// (g) A zip download is in the device's history, from its restore request; an unreadable list is said.
func TestPLD_G_ZipDownloadsAreInTheDeviceHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	e.seedP22(t)
	var want []fixtures.P22Restore
	for _, r := range fixtures.P22Restores() {
		if r.Mode == store.RestoreModeDownloadZip && r.Host == "FRONTDESK-H1" {
			want = append(want, r)
		}
	}
	if len(want) == 0 {
		t.Fatal("the fixtures hold no zip download")
	}
	body := e.page("/devices/"+e.dev["FRONTDESK-H1"]+"/history", 200)
	mustContain(t, "history", body, "Zip downloads", "DOWNLOADED", "READY", "EXPIRED", "3 items", "Downloaded.")
	for _, r := range want {
		mustContain(t, "history row "+r.Key, body, `id="dl-`+r.ID+`"`, `href="/restores/`+r.ID+`"`)
	}
	// A device restore is not a download: no row for it.
	mustNotContain(t, "history", body, "RESTORED")
	// A device with no download has no section.
	mustNotContain(t, "history of a device with no download", e.page("/devices/"+e.dev["FRONTDESK-01"]+"/history", 200), "Zip downloads")
	// The read fails: the tab says so instead of listing nothing.
	if err := e.st.Write(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(`ALTER TABLE restore_requests RENAME TO restore_requests_gone`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	mustContain(t, "unreadable", e.page("/devices/"+e.dev["FRONTDESK-H1"]+"/history", 200), "Downloads unavailable", "not an empty list")
}

// (f, per customer) Two devices with one host name in DIFFERENT customers are two machines, not one
// enrolled twice: neither gets a hint, and no page shows the other customer's device id fragment or
// enrolled date. It pins the customer in the key of sameNameHintsOf (samename_pld.go).
func TestPLD_F_SameNameInDifferentCustomersGetsNoHint(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	rows, err := e.st.ListDeviceRows(context.Background(), store.ScopeAll(), store.DeviceFilter{IncludeRetired: true})
	if err != nil {
		t.Fatal(err)
	}
	var a, b store.DeviceRow
	for _, r := range rows {
		if r.ID == e.dev["FRONTDESK-01"] {
			a = r
		}
	}
	for _, r := range rows { // a retired device of another customer if the fleet has one: the retired list is a surface too
		if r.CustomerID != a.CustomerID && (b.ID == "" || (b.RetiredAt == nil && r.RetiredAt != nil)) {
			b = r
		}
	}
	if a.ID == "" || b.ID == "" {
		t.Fatalf("the test needs devices of two customers: %q / %q", a.CustomerID, b.CustomerID)
	}
	// One name (in two cases) and two enrolled dates no other row of the fleet has.
	const name = "TWIN-PC"
	dateA, dateB := time.Date(2020, 2, 2, 12, 0, 0, 0, time.UTC), time.Date(2021, 3, 3, 12, 0, 0, 0, time.UTC)
	if err := e.st.Write(context.Background(), func(tx *store.Tx) error {
		if _, err := tx.Exec(`UPDATE devices SET hostname = ?, enrolled_at = ? WHERE id = ?`, name, dateA.UnixMilli(), a.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE devices SET hostname = ?, enrolled_at = ? WHERE id = ?`, strings.ToLower(name), dateB.UnixMilli(), b.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	tail := func(id string) string { return "…" + id[len(id)-6:] }
	pages := map[string]string{
		"board":              e.page("/", 200),
		"devices":            e.page("/devices", 200),
		"device A":           e.page("/devices/"+a.ID, 200),
		"device B (retired)": e.page("/devices/"+b.ID, 200),
		"wizard A":           e.page("/devices/"+a.ID+"/restore", 200),
		"wizard B":           e.page("/devices/"+b.ID+"/restore", 200),
		"unseen":             e.page("/fleet/unseen", 200),
	}
	for name, body := range pages {
		mustNotContain(t, name, body, `class="devhint"`, tail(a.ID), tail(b.ID), "enrolled 2 Feb", "enrolled 3 Mar")
	}
	// The same name inside ONE customer is still told apart (the hint is not simply gone).
	if err := e.st.Write(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE devices SET customer_id = ? WHERE id = ?`, a.CustomerID, b.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	mustContain(t, "devices of one customer", e.page("/devices", 200), `class="devhint"`, tail(a.ID), tail(b.ID))
}

// retiredRowProbe opens the retired fold and reports whether, in the first row, the name cell is on a line
// of its own (every other cell of the row starts below it) and how wide the row's content is against the page.
const retiredRowProbe = `
var d = document.querySelector('details.retired-fold'); d.open = true;
var li = d.querySelector('ul.retired-list li[id]'); var host = li.querySelector('.rl-host');
var h = host.getBoundingClientRect(); var others = Array.prototype.filter.call(li.children, function (c) { return c !== host && c.getClientRects().length > 0; });
var below = others.length > 0 && others.every(function (c) { return c.getBoundingClientRect().top >= h.bottom - 1; });
return {iw: innerWidth, sw: document.documentElement.scrollWidth, others: others.length, ownLine: below ? 1 : 0, hostW: h.width, liW: li.getBoundingClientRect().width,
  hint: host.querySelector('.devhint') ? 1 : 0};`

// (f, layout) The retired list keeps its phone layout: the name, with its same-name hint, on a line of its
// own above the other cells (the wrapper span is the flex item, not the link).
func TestPLD_F_TheRetiredListKeepsItsPhoneLayout(t *testing.T) {
	t.Parallel()
	chromeOrSkip(t)
	e := newEnv(t)
	e.login()
	css := e.appCSS(t)
	fixed := `.retired-list .rl-host { flex: 1 0 100%; }`
	if !strings.Contains(css, fixed) {
		t.Fatal("the phone rule for the retired list's name cell is not where the test expects it")
	}
	run := func(css string) map[string]float64 {
		return e.layout(t, layoutOpts{Path: "/devices", CSS: css, Probe: retiredRowProbe, W: 390, H: 844})
	}
	// A name that is not shared: the row is short enough that, without the rule, the other cells sit beside it.
	if got := run(css); got["ownLine"] != 1 || got["sw"] > got["iw"] || got["hint"] != 0 {
		t.Errorf("at 390 px the retired row's name is not on its own line: %v", got)
	}
	// Control: the rule as it was before the name got its wrapper (it targets the link, no longer a flex item).
	old := strings.Replace(css, fixed, `.retired-list .hostname { flex: 1 0 100%; }`, 1)
	if bad := run(old); bad["ownLine"] == 1 {
		t.Errorf("the layout test cannot tell the broken phone rule from the fixed one: %v", bad)
	}
	// A shared name carries its hint inside the same cell, still on a line of its own.
	if err := e.st.Write(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE devices SET hostname = 'old-reception-pc' WHERE id = ?`, e.dev["FRONTDESK-02"])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := run(css); got["hint"] != 1 || got["ownLine"] != 1 || got["sw"] > got["iw"] {
		t.Errorf("at 390 px the retired row's name and hint are not on their own line: %v", got)
	}
}
