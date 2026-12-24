package fixtures_test

import (
	"context"
	"encoding/base32"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/auth"
	"github.com/c2tech-sys/cryobackup/internal/console/cli"
	"github.com/c2tech-sys/cryobackup/internal/console/config"
	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// M3-T4 delta, item 2: the real fixtures-mode App (cli.Build, the same one `cryo-console
// serve --fixtures` runs), driven over HTTP, shows every state the monitoring pages
// can show: every run outcome, a customer-wide silence, every console banner on
// request, a job table whose Run now can be pressed, and the MISSING customer.

type client struct {
	t    *testing.T
	base string
	cs   []*http.Cookie
	csrf string
}

func (c *client) do(method, path string, form url.Values) (*http.Response, string) {
	c.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, c.base+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", c.base)
	}
	for _, ck := range c.cs {
		req.AddCookie(ck)
	}
	res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	for _, ck := range res.Cookies() {
		kept := c.cs[:0]
		for _, o := range c.cs {
			if o.Name != ck.Name {
				kept = append(kept, o)
			}
		}
		c.cs = append(kept, ck)
		if ck.Name == auth.CSRFCookie {
			c.csrf = ck.Value
		}
	}
	return res, string(b)
}

func (c *client) page(path string) string {
	c.t.Helper()
	res, body := c.do("GET", path, nil)
	if res.StatusCode != 200 {
		c.t.Fatalf("GET %s: %d %.200s", path, res.StatusCode, body)
	}
	return body
}

// login signs in as the fixtures admin: password, then the forced TOTP enrollment.
func (c *client) login(pw string) {
	c.t.Helper()
	res, body := c.do("POST", "/login", url.Values{"username": {"admin"}, "password": {pw}})
	if res.StatusCode != http.StatusSeeOther {
		c.t.Fatalf("login: %d %.200s", res.StatusCode, body)
	}
	_, body = c.do("GET", "/login/mfa", nil)
	m := regexp.MustCompile(`<pre class="code secret"[^>]*>([A-Z2-7 ]+)</pre>`).FindStringSubmatch(body)
	if m == nil {
		c.t.Fatalf("no enrollment key on the MFA page: %.200s", body)
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(m[1], " ", ""))
	if err != nil {
		c.t.Fatal(err)
	}
	res, body = c.do("POST", "/login/mfa/enroll", url.Values{"code": {auth.TOTPCode(secret, time.Now())}, "csrf_token": {c.csrf}})
	if res.StatusCode != 200 || !strings.Contains(body, "Save your recovery codes") {
		c.t.Fatalf("enroll: %d %.200s", res.StatusCode, body)
	}
}

func TestTheRealFixturesAppShowsEveryM3State(t *testing.T) {
	t.Cleanup(func() { fixtures.SetAllBanners(false); fixtures.SetHealthyView(false) })
	ctx := context.Background()
	cfg := config.Default()
	cfg.Resolve()
	cfg.Fixtures = true
	cfg.AdminListen = "127.0.0.1:0"
	app, err := cli.Build(ctx, cfg, cli.BuildOptions{FixturesPassword: "fixtures-pass-1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	srv := httptest.NewServer(app.Server.AdminRouter)
	t.Cleanup(srv.Close)
	c := &client{t: t, base: srv.URL}
	c.login("fixtures-pass-1")

	// every run outcome
	runs := c.page("/runs?size=200")
	for _, label := range []string{"SUCCESS", "PARTIAL", "FAILED", "CANCELLED", "SKIPPED", "DEFERRED", "INTERRUPTED", "ABANDONED", "RUNNING"} {
		if !strings.Contains(runs, `<i aria-hidden="true"></i>`+label+`</span>`) {
			t.Errorf("fixtures mode has no %s run", label)
		}
	}
	// a customer whose devices went silent together: one row, and its link lists exactly the devices it counts
	un := c.page("/fleet/unseen")
	count := regexp.MustCompile(`Show the (\d+) devices`).FindStringSubmatch(un)
	if !strings.Contains(un, "CUSTOMER-WIDE SILENCE") || !strings.Contains(un, "Harbor Family Practice") || count == nil || count[1] != "5" {
		t.Fatalf("no silent customer of five devices on the not-seen page (SeedM3 says why five of its six): %v", count)
	}
	href := regexp.MustCompile(`href="(/fleet/unseen\?show=[^"#]+)#silence-`).FindStringSubmatch(un)
	if href == nil {
		t.Fatal("no link that expands the silence row")
	}
	if n := strings.Count(c.page(strings.ReplaceAll(href[1], "&amp;", "&")), `class="dev silence-dev"`); strconv.Itoa(n) != count[1] {
		t.Errorf("the silence row says %s devices and lists %d", count[1], n)
	}
	// the MISSING customer, and the grid says so
	act := c.page("/activity")
	if !strings.Contains(act, "MISSING: no devices") || !strings.Contains(act, "Blue Ridge Accounting") {
		t.Error("the MISSING customer is not an alarm on the activity grid")
	}
	// the job table: fictional jobs, one that failed, one that never ran, Run now works with one audit row
	sys := c.page("/system")
	for _, name := range fixtures.JobNames {
		if !strings.Contains(sys, `id="job-`+name+`"`) {
			t.Errorf("job %s is not in the table", name)
		}
	}
	if !strings.Contains(sys, "NEVER RUN") || !strings.Contains(sys, ">ERROR<") || strings.Contains(sys, "the job runner is not running") {
		t.Error("the job table does not show a failed job, a job that never ran, and a running runner")
	}
	jobsRow := sys[strings.Index(sys, `id="comp-jobs"`):]
	jobsRow = jobsRow[:strings.Index(jobsRow, "</tr>")]
	for _, job := range []string{"restore-purge", fixtures.JobOverdue, "session-expire"} { // ERROR, OVERDUE, NEVER RUN
		if !strings.Contains(jobsRow, job) {
			t.Errorf("the table flags %s and the jobs row does not name it: %s", job, jobsRow)
		}
	}
	for label, job := range map[string]string{"NO LONGER SCHEDULED": fixtures.JobLeftover, "SKIPPED": fixtures.JobSkipped, "RUNNING": fixtures.JobRunning, "OVERDUE": fixtures.JobOverdue} {
		i := strings.Index(sys, `id="job-`+job+`"`)
		if i < 0 {
			t.Errorf("job %s (%s) is not in the table", job, label)
			continue
		}
		if row := sys[i : i+strings.Index(sys[i:], "</tr>")]; !strings.Contains(row, label) {
			t.Errorf("job %s does not read %s: %s", job, label, row)
		}
	}
	// The API and the page agree about the jobs the page offers to run.
	apiRes, apiBody := c.do("GET", "/api/v1/system/jobs", nil)
	var jl struct {
		Jobs []struct {
			Name       string `json:"name"`
			Registered bool   `json:"registered"`
		} `json:"jobs"`
	}
	if apiRes.StatusCode != 200 || json.Unmarshal([]byte(apiBody), &jl) != nil {
		t.Fatalf("GET /api/v1/system/jobs: %d %.200s", apiRes.StatusCode, apiBody)
	}
	registered := map[string]bool{}
	for _, j := range jl.Jobs {
		registered[j.Name] = j.Registered
	}
	for _, name := range fixtures.JobNames {
		if !registered[name] {
			t.Errorf("the API says job %s is not registered while the page offers Run now", name)
		}
	}
	form := regexp.MustCompile(`action="(/ui/system/jobs/alarm-evaluator/run)" class="stack"><input type="hidden" name="csrf_token" value="([^"]+)"`).FindStringSubmatch(sys)
	if form == nil {
		t.Fatal("Run now is not offered in fixtures mode")
	}
	res, _ := c.do("POST", form[1], url.Values{"csrf_token": {form[2]}})
	if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(res.Header.Get("Location"), "/system?flash=") {
		t.Fatalf("Run now: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	// the health rows: no row is OK on evidence the fixtures console does not have
	row := func(body, id string) string {
		m := regexp.MustCompile(`(?s)<tr id="comp-` + id + `" class="comp">.*?<i aria-hidden="true"></i>([A-Z ]+)</span>`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no health row %s", id)
		}
		return m[1]
	}
	for _, id := range []string{"release_manifest", "certificates"} {
		if got := row(sys, id); got == "OK" {
			t.Errorf("fixtures mode reads %s OK with no evidence", id)
		}
	}
	if got := row(sys, "storage_quota"); got != "NOT IN THIS BUILD" {
		t.Errorf("fixtures mode reads storage_quota %q, want NOT IN THIS BUILD", got)
	}
	// ADR 0041: fixtures mode has agent updates on with a fictional releases directory that holds one
	// rejected file (fixtures.ReleaseScan), so the release-check row reads as C16 judges it: a warning.
	if got := row(sys, "release_manifest"); got != "WARNING" {
		t.Errorf("fixtures mode reads release_manifest %q, want WARNING (one rejected release file)", got)
	}
	// P22-F: the self-backup is in this build; health.FixtureProbes supplies one
	// written two hours ago and verified two days ago.
	if got := row(sys, "self_backup"); got != "OK" {
		t.Errorf("fixtures mode reads self_backup %q, want OK", got)
	}
	// The daily digest is in this build (ADR 0020), and the fixtures' probe source
	// (health.FixtureProbes) has the day's digest sent an hour ago: the row is OK on
	// that evidence, and nothing raises C14 or C14b until every banner is asked for.
	if got := row(sys, "digest"); got != "OK" {
		t.Errorf("fixtures mode reads digest %q, want OK (the fixtures send the day's digest)", got)
	}
	// every banner, on request, on every page
	if strings.Contains(sys, "RELEASE MANIFEST NOT CHECKED") && !fixtures.AllBannersOn() {
		t.Log("a not-checked banner is raised by the fixtures fleet itself")
	}
	// the healthy console, on request: overall OK and a row that cannot apply
	if strings.Contains(sys, "NOT APPLICABLE") {
		t.Error("the fictional fleet has enough devices: not_applicable shows only through the switch")
	}
	c.page("/fixtures?health=ok")
	calm := c.page("/system")
	if !regexp.MustCompile(`id="sys-h" class="sys-title">Overall</h2><span class="st ok"><i aria-hidden="true"></i>OK<`).MatchString(calm) {
		t.Error("the fixtures switch does not show overall OK")
	}
	for _, s := range []string{"NOT APPLICABLE", "NOT IN THIS BUILD", "Fixtures view"} {
		if !strings.Contains(calm, s) {
			t.Errorf("the healthy view lacks %q", s)
		}
	}
	if strings.Contains(calm, "ALARM") || strings.Contains(calm, "EXPIRING") {
		t.Error("the banner strip contradicts the healthy view")
	}
	if strings.Contains(c.page("/fixtures?health=real"), "HEALTHY VIEW ON") || strings.Contains(c.page("/system"), "Fixtures view") {
		t.Error("the healthy view does not turn off")
	}
	c.page("/fixtures?banners=all")
	all := c.page("/system")
	for _, b := range fixtures.AllBanners(fixtures.Now()) {
		label := bannerLabel(b.ID)
		if label == "" {
			t.Errorf("banner %s has no label in this test: it would be found on any page", b.ID)
			continue
		}
		if !strings.Contains(all, label) {
			t.Errorf("banner %s (%s) is not shown with every banner on", b.ID, label)
		}
	}
	// A row is never OK while a banner mapped to it is raised: with C14 and C14b on, the
	// digest row that read OK above does not.
	if got := row(all, "digest"); got == "OK" {
		t.Error("with C14 and C14b raised the digest row still reads OK")
	}
	if !strings.Contains(c.page("/runs"), "GATEWAY NOT CHECKED") {
		t.Error("the banners are not on the runs page")
	}
}

// bannerLabel is the strip's label of a banner id (ui.BannerLabel, spelled out so this
// test does not import the UI). C14b reads DIGEST NOT SENDING since it also covers a
// digest that cannot go out because e-mail is not set up (ADR 0020).
func bannerLabel(id string) string {
	labels := map[string]string{"C00": "SELF-CHECKS NOT WIRED", "C01": "GATEWAY UNREACHABLE", "C02": "STORAGE PROBE FAILED", "C03": "EMAIL NOT DELIVERING", "C04": "AGENT API UNREACHABLE",
		"C05": "CERTIFICATE EXPIRING", "C06": "ALERTING STALLED", "C07": "MAINTENANCE WORKER DOWN", "C08": "NO ACTIVE DEVICES", "C09": "PARTIAL DATA", "C10": "LIVE UPDATES DISCONNECTED",
		"C11": "DATABASE NEEDS ATTENTION", "C12": "MASTER KEY UNAVAILABLE", "C13": "CLOCK SUSPECT", "C14": "DIGEST NOT SENT", "C15": "STORAGE QUOTA", "C16": "RELEASE MANIFEST REJECTED", "C17": "GATEWAY LOGIN NOT REMOVED", "C17b": "GATEWAY LOGIN NOT CHECKED",
		"C01b": "GATEWAY NOT CHECKED", "C02b": "STORAGE NOT CHECKED", "C03b": "EMAIL NOT CHECKED", "C04b": "AGENT API NOT CHECKED", "C05b": "CERTIFICATE NOT CHECKED", "C06b": "ALERTING NOT CHECKED",
		"C07b": "MAINTENANCE WORKER NOT CHECKED", "C12b": "MASTER KEY NOT CHECKED", "C14b": "DIGEST NOT SENDING", "C15b": "STORAGE QUOTA NOT CHECKED", "C16b": "RELEASE MANIFEST NOT CHECKED",
		// M4 (ADR 0020): the mail and heartbeat conditions (P20-W3B).
		"C18": "NO ALERT RECIPIENT", "C19": "HEARTBEAT PING FAILING", "C19b": "HEARTBEAT NOT CHECKED", "C20": "NO DIGEST RECIPIENT", "C21": "MAIL UNDELIVERED"}
	return labels[id]
}

// P20-W3B: serve's fixtures mode (FixtureMailWorld) shows the mail world on /settings/email, the
// pages and the admin API share one MailService and one TestMailer (its 10 s limit is the
// console's, whichever of the two asks), and every message lands in the FakeSender.
func TestTheRealFixturesAppShowsTheMailWorld(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.Resolve()
	cfg.Fixtures = true
	cfg.AdminListen = "127.0.0.1:0"
	app, err := cli.Build(ctx, cfg, cli.BuildOptions{FixturesPassword: "fixtures-pass-1", FixtureMailWorld: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	if app.UI.Mail == nil || app.UI.Mail != app.Admin.Mail || app.UI.Mail.Test != app.TestMail || app.UI.Mail.Digest == nil {
		t.Fatalf("the pages' MailService is not the console's: ui %+v, admin %+v", app.UI.Mail, app.Admin.Mail)
	}
	srv := httptest.NewServer(app.Server.AdminRouter)
	t.Cleanup(srv.Close)
	c := &client{t: t, base: srv.URL}
	c.login("fixtures-pass-1")
	page := c.page("/settings/email")
	for _, want := range []string{fixtures.RecipientNightDesk, fixtures.RecipientLongAddress, "FIXTURES", "RETRYING", "NOT SENT", "Alarm already resolved", "Older"} {
		if !strings.Contains(page, want) {
			t.Errorf("the e-mail page of fixtures mode lacks %q", want)
		}
	}
	if dev := c.page("/devices/" + deviceID(t, app, fixtures.AckedHost)); !strings.Contains(dev, fixtures.AckNote) {
		t.Error("the acknowledged alarm of the fixture world is not on its device page")
	}
	res, body := c.do("POST", "/ui/settings/email/test", url.Values{"to": {"desk@example.test"}, "csrf_token": {c.csrf}})
	if res.StatusCode != 200 || !strings.Contains(body, "The relay accepted the message.") {
		t.Fatalf("test mail from the page: %d", res.StatusCode)
	}
	// the API asks the same TestMailer at once: refused by the one limit
	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/settings/smtp/test", strings.NewReader(`{"to":"desk@example.test"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", srv.URL)
	req.Header.Set(auth.CSRFHeader, c.csrf)
	for _, ck := range c.cs {
		req.AddCookie(ck)
	}
	ar, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	ar.Body.Close()
	if ar.StatusCode != http.StatusTooManyRequests {
		t.Errorf("a test through the API right after one from the page: %d, want 429 (one limit per console)", ar.StatusCode)
	}
}

func deviceID(t *testing.T, app *cli.App, host string) string {
	t.Helper()
	l, err := app.Store.ListDevices(context.Background(), store.ScopeAll(), store.ListDevicesOptions{Page: store.Page{Limit: 500}})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range l.Items {
		if d.Hostname == host {
			return d.ID
		}
	}
	t.Fatalf("no device %s", host)
	return ""
}

// P20-W3B F2: every Acknowledge the fixtures app offers works. Walk every device and customer page,
// post every acknowledge form on it as it stands, and require the console to accept each one.
func TestEveryAcknowledgeTheFixturesAppOffersWorks(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.Resolve()
	cfg.Fixtures = true
	cfg.AdminListen = "127.0.0.1:0"
	app, err := cli.Build(ctx, cfg, cli.BuildOptions{FixturesPassword: "fixtures-pass-1", FixtureMailWorld: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	srv := httptest.NewServer(app.Server.AdminRouter)
	t.Cleanup(srv.Close)
	c := &client{t: t, base: srv.URL}
	c.login("fixtures-pass-1")
	var pages []string
	devs, err := app.Store.ListDevices(ctx, store.ScopeAll(), store.ListDevicesOptions{Page: store.Page{Limit: 500}})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devs.Items {
		pages = append(pages, "/devices/"+d.ID)
	}
	custs, err := app.Store.ListCustomers(ctx, store.ScopeAll())
	if err != nil {
		t.Fatal(err)
	}
	for _, cu := range custs {
		pages = append(pages, "/customers/"+cu.ID)
	}
	formRE := regexp.MustCompile(`(?s)<form method="post" action="/ui/acks" class="stack">(.*?)</form>`)
	hidden := regexp.MustCompile(`<input type="hidden" name="([a-z_]+)" value="([^"]*)">`)
	offered, notYet := 0, 0
	for _, path := range pages {
		body := c.page(path)
		notYet += strings.Count(body, "Not recorded yet")
		for _, f := range formRE.FindAllStringSubmatch(body, -1) {
			v := url.Values{"mode": {"ack"}, "note": {"fixtures walk"}}
			for _, h := range hidden.FindAllStringSubmatch(f[1], -1) {
				v.Set(h[1], h[2])
			}
			offered++
			res, _ := c.do("POST", "/ui/acks", v)
			if res.StatusCode != http.StatusSeeOther || !strings.Contains(res.Header.Get("Location"), "ack=acked") {
				t.Errorf("%s: the Acknowledge offered for %s answered %d %s", path, v.Get("alarm_type"), res.StatusCode, res.Header.Get("Location"))
			}
		}
	}
	if offered < 5 {
		t.Fatalf("only %d Acknowledge forms on %d pages: the walk measures nothing", offered, len(pages))
	}
	if notYet > 0 {
		t.Errorf("%d alarms in fixtures mode say they are not recorded yet: the fixture world must record every alarm it shows", notYet)
	}
	t.Logf("%d acknowledge forms on %d pages, every one accepted", offered, len(pages))
}
