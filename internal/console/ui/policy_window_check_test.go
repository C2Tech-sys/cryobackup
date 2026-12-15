package ui

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The live check of a backup window: typing in a window box posts to /ui/policy/window/validate and the
// answer, the hour grid, lands under the box. htmx adds every field of the surrounding form to a post,
// so what the browser really sends is tested here, not only what the handler answers.

const winCheckDriver = `<script>
(function () {
  var sent = [];
  function Fake() { this.headers = {}; this.readyState = 0; this.status = 0; this.upload = {addEventListener: function () {}}; this.timeout = 0; }
  Fake.prototype.open = function (m, u) { this.url = u; };
  Fake.prototype.setRequestHeader = function () {};
  Fake.prototype.overrideMimeType = function () {};
  Fake.prototype.addEventListener = function () {};
  Fake.prototype.abort = function () {};
  Fake.prototype.getResponseHeader = function () { return null; };
  Fake.prototype.getAllResponseHeaders = function () { return ''; };
  Fake.prototype.send = function (body) { sent.push({url: this.url, body: String(body)}); };
  window.XMLHttpRequest = Fake;
  window.addEventListener('load', function () {
    var el = document.querySelector('[name="f.schedule.window"]');
    el.value = %q;
    el.dispatchEvent(new Event('input', {bubbles: true}));
    var tries = 0;
    (function look() {
      if (sent.length || ++tries > 60) { parent.postMessage(JSON.stringify(sent), '*'); return; }
      setTimeout(look, 50);
    })();
  });
})();
</script>`

type winSent struct {
	URL  string `json:"url"`
	Body string `json:"body"`
}

// windowCheckSent types text into the backup-window box of the page at path, in the browser with the
// real htmx, and returns the request it sends.
func (e *env) windowCheckSent(t *testing.T, path, text string) winSent {
	t.Helper()
	chrome := chromeOrSkip(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "static", "js"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, js := e.do("GET", "/static/js/htmx.min.js", nil)
	if err := os.WriteFile(filepath.Join(dir, "static", "js", "htmx.min.js"), []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}
	page := scriptTagRE.ReplaceAllStringFunc(e.page(path, 200), func(tag string) string {
		if strings.Contains(tag, "htmx.min.js") {
			return `<script src="static/js/htmx.min.js" defer></script>`
		}
		return ""
	})
	page = regexp.MustCompile(`<link [^>]*>`).ReplaceAllString(page, "")
	page = strings.Replace(page, "</body>", fmt.Sprintf(winCheckDriver, text)+"</body>", 1)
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
	var sent []winSent
	if err := json.Unmarshal([]byte(out), &sent); err != nil || len(sent) != 1 {
		t.Fatalf("%s: typing in the window box sent %q", path, out)
	}
	return sent[0]
}

// TestWindowCheckReadsTheBoxThatWasTyped: on every page with a window box the check is about that box, every time.
func TestWindowCheckReadsTheBoxThatWasTyped(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	for _, path := range []string{"/policies/new", "/devices/" + e.dev["FRONTDESK-01"] + "/policy"} {
		sent := e.windowCheckSent(t, path, "Tue/3-5")
		form, err := url.ParseQuery(sent.Body)
		if err != nil {
			t.Fatal(err)
		}
		fields := 0
		for k := range form {
			if strings.HasPrefix(k, "f.") {
				fields++
			}
		}
		right, wrong := 0, ""
		for i := 0; i < 10; i++ {
			res, body := e.post(sent.URL, form, true)
			if res.StatusCode == 200 && strings.Contains(body, "Tue/3-5") && strings.Contains(body, "2 hours per week") {
				right++
			} else {
				wrong = fmt.Sprintf("%d %.200q", res.StatusCode, strings.TrimSpace(body))
			}
		}
		if fields != 1 || right != 10 {
			t.Errorf("%s: the check posted %d fields (%d bytes) and was right %d of 10 times; last wrong answer: %s", path, fields, len(sent.Body), right, wrong)
		}
	}
}

// The handler no longer guesses: a post with more than one f.* field is refused, so a form that sends
// everything can never get the answer for the wrong box.
func TestWindowCheckRefusesMoreThanOneField(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	res, body := e.post("/ui/policy/window/validate", url.Values{"f.schedule.window": {"Tue/3-5"}, "f.maintenance.window_hint": {"Mon/1-2"}, "optional": {"1"}}, true)
	if res.StatusCode != 400 || !strings.Contains(body, "Check one field at a time.") {
		t.Fatalf("two fields: %d %q", res.StatusCode, body)
	}
	res, body = e.post("/ui/policy/window/validate", url.Values{"f.schedule.window": {"Tue/3-5"}}, true)
	if res.StatusCode != 200 || !strings.Contains(body, "2 hours per week") {
		t.Fatalf("one field: %d %q", res.StatusCode, body)
	}
}
