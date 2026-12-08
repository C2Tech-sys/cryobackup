package ui

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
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

// (b) guard_refused tells the truth: nothing changed, what the check refuses, the alternative, and it
// does not claim the device's log names the folder (it names the drive and the check only).
func TestPLD_B_GuardRefusedDoesNotSendTheOperatorToAFolder(t *testing.T) {
	t.Parallel()
	for _, s := range []string{deviceNext("failed", "guard_refused")} {
		mustContain(t, "next step", s, "Nothing was written", "link, junction or mount point", "Administrators or SYSTEM", "not the folder", "Download the files as a zip")
		mustNotContain(t, "next step", s, "remove it", "remove the folder", "says which folder")
	}
	e := newEnv(t)
	e.login()
	e.seedP22(t)
	for _, r := range fixtures.P22Restores() {
		if r.Key != "device-failed-guard" {
			continue
		}
		_, body := e.do("GET", "/restores/"+r.ID, nil)
		mustContain(t, "status page", body, "safety check refused the restore before it wrote anything", "nothing was changed", "link, junction or mount point")
		mustNotContain(t, "status page", body, "remove the folder", "which folder", "remove it and run")
	}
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
