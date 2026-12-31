package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/auth"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// The header of the device page (state chips, "online, seen ..." line, action menu) used to be drawn once,
// at page load: a backup that ended still read RUNNING 29% with a Cancel run button until a reload.

var (
	chipsKey = regexp.MustCompile(`id="dev-chips" data-actions="([^"]+)"`)
	barKey   = regexp.MustCompile(`id="dev-actions"[^>]* data-key="([^"]+)"`)
)

// liveDevice is what the stream of one device page sends as fleet.state.
func (e *env) liveDevice(host string) string {
	e.t.Helper()
	evs, err := e.svc.renderEvents(context.Background(), &Sub{Scope: store.ScopeAll(), Role: auth.RoleOwner, Viewer: e.adminID("admin"), DeviceID: e.dev[host]})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Name == "fleet.state" {
			return ev.Data
		}
	}
	e.t.Fatal("no fleet.state event for a device page")
	return ""
}

func keyIn(t *testing.T, re *regexp.Regexp, what, html string) string {
	t.Helper()
	m := re.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("%s: no action key", what)
	}
	return m[1]
}

func TestTheStreamOfADevicePageCarriesItsHeader(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	live := e.liveDevice("DR-OFFICE-PC")
	mustContain(t, "stream", live, `id="dev-chips"`, "RUNNING", `id="dev-sub"`, "seen ", `id="device-live"`)
	page := e.page("/devices/"+e.dev["DR-OFFICE-PC"], 200)
	for _, id := range []string{`id="dev-chips"`, `id="dev-sub"`, `id="dev-actions"`, `id="device-live"`} {
		if n := strings.Count(page, id); n != 1 {
			t.Errorf("the page has %s %d times, want once: the stream replaces it by id", id, n)
		}
	}
	// One render goes to every session with the same scope: it must carry no form, token or role-dependent menu.
	for _, no := range []string{"csrf_token", "<form", `id="dev-actions"`} {
		if strings.Contains(live, no) {
			t.Errorf("the shared stream carries %s", no)
		}
	}
}

func TestTheActionMenuKnowsWhenItIsOutOfDate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	id := e.dev["FRONTDESK-01"]
	page := e.page("/devices/"+id, 200)
	before := keyIn(t, barKey, "page", page)
	if got := keyIn(t, chipsKey, "stream", e.liveDevice("FRONTDESK-01")); got != before {
		t.Fatalf("nothing changed, but the stream says %q and the menu %q: the page would refetch for ever", got, before)
	}
	mustContain(t, "page", page, `hx-get="/ui/devices/`+id+`/actions"`, `hx-trigger="cryo:actions"`, `hx-disinherit="*"`, "data-background")

	e.postForm("/ui/devices/"+id+"/backup-now", url.Values{})
	after := keyIn(t, chipsKey, "stream after a command", e.liveDevice("FRONTDESK-01"))
	if after == before {
		t.Fatal("a queued command did not change the key: the menu would stay as it was")
	}
	if got := keyIn(t, barKey, "fragment", e.page("/ui/devices/"+id+"/actions", 200)); got != after {
		t.Fatalf("the refetched menu has key %q, the stream %q", got, after)
	}
}

func TestTheActionKeyFollowsTheRun(t *testing.T) {
	t.Parallel()
	now := time.Now()
	idle, running := state.DeviceState{}, state.DeviceState{}
	running.Detail.OpenRunAge = time.Minute
	if actionKey(idle, store.Device{}, nil, now) == actionKey(running, store.Device{}, nil, now) {
		t.Fatal("the end of a run must change the key: Cancel run becomes Back up now")
	}
}

// The fragment route needs the operator role, so a read-only page must not ask for it.
func TestAReadOnlyAccountsActionMenuDoesNotRefetch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("header-viewer", "read_only", nil)
	page := e.page("/devices/"+e.dev["FRONTDESK-01"], 200)
	mustContain(t, "viewer", page, `id="dev-actions"`)
	if strings.Contains(page, `hx-trigger="cryo:actions"`) {
		t.Fatal("a read-only menu refetches from a route that refuses it")
	}
}

// liveHeaderDriver runs before the page's scripts: a stream the test speaks on, and an XMLHttpRequest that
// answers with the console's real action fragment. After load it sends the real live update twice: once with
// the More menu open, once with it closed.
const liveHeaderDriver = `<script>
(function () {
  var data = %s, calls = [], stream = null;
  window.EventSource = function () { stream = this; this.l = {}; this.addEventListener = function (n, f) { (this.l[n] = this.l[n] || []).push(f); }; this.close = function () {}; };
  function Fake() { this.headers = {}; this.upload = { addEventListener: function () {} }; this.readyState = 0; this.status = 0; }
  Fake.prototype.open = function (m, u) { this.url = u; };
  Fake.prototype.overrideMimeType = function () {};
  Fake.prototype.addEventListener = function () {};
  Fake.prototype.abort = function () {};
  Fake.prototype.getAllResponseHeaders = function () { return ''; };
  Fake.prototype.getResponseHeader = function () { return null; };
  Fake.prototype.setRequestHeader = function (k, v) { this.headers[k] = v; };
  Fake.prototype.send = function () {
    var x = this; calls.push({url: x.url, bg: x.headers['X-Cryo-Background'] || ''});
    setTimeout(function () { x.readyState = 4; x.status = 200; x.response = x.responseText = data.fragment; x.responseURL = x.url; if (x.onload) { x.onload(); } }, 10);
  };
  window.XMLHttpRequest = Fake;
  function emit() { (stream.l['fleet.state'] || []).forEach(function (f) { f({ data: data.live }); }); }
  function key() { return document.getElementById('dev-actions').getAttribute('data-key'); }
  function actions() { return calls.filter(function (c) { return c.url.indexOf('/actions') > 0; }); }
  window.addEventListener('load', function () { setTimeout(function () {
    var out = { before: key() }, more = document.querySelector('#dev-actions details.act-more');
    more.open = true; emit();
    setTimeout(function () {
      out.openCalls = actions().length; out.stillOpen = document.querySelector('#dev-actions details.act-more').open;
      more.open = false; emit();
      setTimeout(function () {
        emit(); /* the menu is current now: no further request */
        setTimeout(function () {
          out.after = key(); out.chips = document.getElementById('dev-chips').getAttribute('data-actions');
          out.calls = actions(); out.bars = document.querySelectorAll('#dev-actions').length;
          out.nested = !!document.querySelector('#dev-actions #dev-actions'); out.text = document.getElementById('dev-actions').textContent;
          parent.postMessage(JSON.stringify(out), '*');
        }, 300);
      }, 300);
    }, 300);
  }, 100); });
})();
</script>`

// The bug as the operator saw it, in a real browser with the real page, scripts, live update and menu.
func TestTheHeaderFollowsTheDeviceInARealBrowser(t *testing.T) {
	e := newEnv(t)
	e.login()
	chrome := chromeOrSkip(t)
	id := e.dev["FRONTDESK-01"]
	page := e.page("/devices/"+id, 200)
	e.postForm("/ui/devices/"+id+"/backup-now", url.Values{})
	data, _ := json.Marshal(map[string]string{"live": e.liveDevice("FRONTDESK-01"), "fragment": e.page("/ui/devices/"+id+"/actions", 200)})

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "static", "js"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := []string{"htmx.min.js", "theme.js", "fresh.js"}
	files := map[string]string{"app.css": "/static/app.css", "tokens.css": "/static/tokens.css"}
	for _, js := range want {
		files["js/"+js] = "/static/js/" + js
	}
	for name, from := range files {
		_, b := e.do("GET", from, nil)
		if len(b) == 0 {
			t.Fatalf("%s is not served", from)
		}
		if err := os.WriteFile(filepath.Join(dir, "static", filepath.FromSlash(name)), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	page = scriptTagRE.ReplaceAllStringFunc(page, func(tag string) string {
		if m := scriptSrcRE.FindStringSubmatch(tag); m != nil && containsStr(want, m[1]) {
			return `<script src="static/js/` + m[1] + `" defer></script>`
		}
		return ""
	})
	page = g1StaticRE.ReplaceAllString(page, `$1="static/$2"`)
	page = strings.Replace(page, "</body>", fmt.Sprintf(liveHeaderDriver, data)+"</body>", 1)
	if err := os.WriteFile(filepath.Join(dir, "page.html"), []byte(page), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := sharedLayoutBrowser(chrome)
	var out string
	if err == nil {
		out, err = b.run(dir, 1100, 900, 2*time.Minute)
	}
	if err != nil || out == "" {
		browserWouldNotRun(t, fmt.Errorf("%v (answer %q)", err, out))
	}
	var s struct {
		Before, After, Chips, Text string
		OpenCalls, Bars            int
		StillOpen, Nested          bool
		Calls                      []struct{ URL, BG string }
	}
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		t.Fatalf("the page answered %q", out)
	}
	if s.OpenCalls != 0 || !s.StillOpen {
		t.Errorf("an open menu was replaced: %+v", s)
	}
	if s.Before == s.After || s.After != s.Chips || s.Bars != 1 || s.Nested || !strings.Contains(s.Text, "Undo") {
		t.Errorf("the menu did not follow the live header: %+v", s)
	}
	if len(s.Calls) != 1 || s.Calls[0].URL != "/ui/devices/"+id+"/actions" || s.Calls[0].BG != "1" {
		t.Errorf("want one background fetch of the menu, got %+v", s.Calls)
	}
}
