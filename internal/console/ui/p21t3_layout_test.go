package ui

import (
	"io/fs"
	"math"
	"regexp"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/web"
)

// P21-T3 (ADR 0023), measured with the house fonts (set D):
//   - the display roles' capitals sit centred in their boxes (Josefin Sans's capitals sit above the
//     middle of a line-height: 1 box; the roles trade line height for top padding);
//   - the big numbers do not jitter: the role is the body face with tabular figures, so "111" and
//     "000" are equally wide, which the display face's digits are not;
//   - no element draws contextual ligatures, and only code is monospace (ADR 0045).

const p21t3Probe = `
function vc(el) { // capitals' centre minus the box's centre, px (negative: the capitals sit high)
  var cs = getComputedStyle(el), ctx = document.createElement('canvas').getContext('2d');
  ctx.font = cs.fontWeight + ' ' + cs.fontSize + ' ' + cs.fontFamily;
  var capH = ctx.measureText('H').actualBoundingBoxAscent;
  var p = document.createElement('span'); p.style.cssText = 'display:inline-block;width:0;height:0;vertical-align:baseline';
  el.appendChild(p); var base = p.getBoundingClientRect().bottom; p.remove();
  var r = el.getBoundingClientRect();
  return (base - capH / 2) - (r.top + r.bottom) / 2;
}
function width(cls, text) { var s = document.createElement('span'); s.className = cls; s.textContent = text; s.style.position = 'absolute';
  document.body.appendChild(s); var w = s.getBoundingClientRect().width; s.remove(); return w; }
var out = {iw: innerWidth, display: document.fonts.check('15px "Josefin Sans"') ? 1 : 0, roles: 0, worst: 0, all: 0, lig: 0, num: 0, mono: 0, code: 0};
document.querySelectorAll('.t-hero-wordmark, .t-wordmark, .t-page-title').forEach(function (el) {
  if (!el.getClientRects().length) return; out.roles++; out.worst = Math.max(out.worst, Math.abs(vc(el))); });
out.num_diff = Math.abs(width('t-big-number', '111111') - width('t-big-number', '000000'));
out.disp_diff = Math.abs(width('t-wordmark', '111111') - width('t-wordmark', '000000'));
out.num_sans = getComputedStyle(document.body.appendChild(Object.assign(document.createElement('span'), {className: 't-big-number'}))).fontFamily.indexOf('Open Sans') === 1 ? 1 : 0;
document.querySelectorAll('body *').forEach(function (el) { var cs = getComputedStyle(el);
  out.all++; if (cs.fontVariantLigatures !== 'no-contextual') out.lig++; if (cs.fontVariantNumeric !== 'tabular-nums') out.num++;
  if (cs.fontFamily.indexOf('JetBrains Mono') === 1 && !el.closest('pre:not(.prose), ol.codes, .input.otp, .input.code')) out.mono++;
  ['::before', '::after'].forEach(function (p) { var q = getComputedStyle(el, p);
    if (q.content !== 'none' && q.content !== 'normal' && q.fontFamily.indexOf('JetBrains Mono') === 1 && !el.closest('pre:not(.prose), ol.codes')) out.mono++; }); });
var box = document.createElement('div'); document.body.appendChild(box);
box.innerHTML = '<pre class="code">x</pre><pre class="caretline">x</pre><ol class="codes"><li><code>x</code></li></ol><input class="input otp"><input class="input code">';
box.querySelectorAll('pre, code, input').forEach(function (el) { if (getComputedStyle(el).fontFamily.indexOf('JetBrains Mono') === 1) out.code++; });
box.innerHTML = '<pre class="code prose">x</pre>'; if (getComputedStyle(box.firstChild).fontFamily.indexOf('Open Sans') !== 1) out.mono++; box.remove();
return out;`

func TestP21T3_DisplayCapsCentredBigNumbersTabularNoLigatures(t *testing.T) {
	t.Parallel()
	chromeOrSkip(t)
	e := newEnv(t)
	e.login()
	out := newEnv(t) // signed out: the sign-in page and its hero wordmark
	base, fonts := e.appCSS(t), e.houseFontsCSS(t)
	for _, c := range []struct {
		name string
		e    *env
		path string
		w    int
	}{{"fleet", e, "/", 1280}, {"fleet", e, "/", 390}, {"design", e, "/design", 1280}, {"login", out, "/login", 1280},
		{"device", e, "/devices/" + e.dev["FRONTDESK-01"], 1280}, {"system", e, "/system", 1280}, {"releases", e, "/releases", 1280}, {"runs", e, "/runs", 1280},
		{"activity", e, "/activity", 1280}, {"audit", e, "/audit", 1280}, {"policies", e, "/policies", 1280}, {"enroll", e, "/enroll", 1280},
		{"downloads", e, "/downloads", 1280}, {"customers", e, "/customers", 1280}, {"settings", e, "/settings", 1280}, {"email", e, "/settings/email", 1280},
		{"accounts", e, "/settings/accounts", 1280}, {"account", e, "/account", 1280}, {"audit", e, "/audit", 390}, {"runs", e, "/runs", 390}, {"unseen", e, "/fleet/unseen", 1280}, {"overdue", e, "/fleet/overdue", 1280}} {
		got := c.e.layout(t, layoutOpts{Path: c.path, CSS: base + fonts, W: c.w, H: 900, Probe: p21t3Probe})
		if got["display"] != 1 {
			t.Fatalf("%s %d: the display face did not load: the check would measure a fallback", c.name, c.w)
		}
		if got["roles"] < 1 || got["worst"] > 1 {
			t.Errorf("%s %d px: a display role's capitals sit %.2f px off its box's centre (%v roles measured)", c.name, c.w, got["worst"], got["roles"])
		}
		if got["num_sans"] != 1 || got["num_diff"] > 0.1 {
			t.Errorf("%s %d px: big numbers in the body face %v, 111111 and 000000 differ by %.2f px: digits would jitter", c.name, c.w, got["num_sans"], got["num_diff"])
		}
		if got["disp_diff"] < 5 {
			t.Errorf("%s %d px: the display face's 111111 and 000000 differ by only %.2f px: the tabular check cannot tell", c.name, c.w, got["disp_diff"])
		}
		if got["code"] != 5 {
			t.Errorf("%s %d px: %v of the 5 kinds of code (commands, caret line, recovery codes, one-time code, code field) are monospace (ADR 0045)", c.name, c.w, got["code"])
		}
		if got["mono"] != 0 {
			t.Errorf("%s %d px: %v elements outside code blocks use the monospace face (ADR 0045)", c.name, c.w, got["mono"])
		}
		if got["all"] < 1 || got["lig"] != 0 || got["num"] != 0 {
			t.Errorf("%s %d px: of %v elements, %v allow contextual ligatures and %v have digits of unequal width", c.name, c.w, got["all"], got["lig"], got["num"])
		}
	}
	// Mutants: without the role padding the capitals sit high again; without the rule the shorthands
	// turn the ligatures back on.
	unpadded := base + fonts + ` .t-hero-wordmark, .t-wordmark, .t-page-title { padding-top: 0 !important; }`
	if got := e.layout(t, layoutOpts{Path: "/", CSS: unpadded, W: 1280, H: 900, Probe: p21t3Probe}); got["worst"] <= 1 {
		t.Errorf("without the padding the capitals still measure centred (%.2f px): the check cannot fail", got["worst"])
	}
	const rule = "*, *::before, *::after { font-variant-ligatures: no-contextual !important; font-variant-numeric: tabular-nums !important; }"
	if !strings.Contains(base, rule) {
		t.Fatal("the ligature and digit rule is not where the test expects it")
	}
	if got := e.layout(t, layoutOpts{Path: "/", CSS: strings.Replace(base, rule, "", 1) + fonts, W: 1280, H: 900, Probe: p21t3Probe}); got["lig"] == 0 || math.IsNaN(got["lig"]) || got["num"] == 0 || math.IsNaN(got["num"]) {
		t.Errorf("without the rule %v elements allow ligatures and %v have digits of unequal width: the check cannot fail", got["lig"], got["num"])
	}
	if got := e.layout(t, layoutOpts{Path: "/", CSS: base + fonts + ` table.fleet th { font-family: var(--font-mono); }`, W: 1280, H: 900, Probe: p21t3Probe}); got["mono"] == 0 || math.IsNaN(got["mono"]) {
		t.Errorf("monospace table headers are not noticed: the check cannot fail")
	}
}

// Every field that takes a one-time or recovery code is monospace, and nothing else is; the plain-text
// part of a mail is prose (ADR 0045). The browser test above covers the styles, this one who carries them.
func TestCodeFieldsAndOnlyTheyAreMonospace(t *testing.T) {
	t.Parallel()
	codes, prose := 0, 0
	err := fs.WalkDir(web.Templates, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(web.Templates, p)
		if err != nil {
			return err
		}
		prose += strings.Count(string(b), `<pre class="code prose" tabindex="0">{{.Text}}</pre>`)
		for _, in := range regexp.MustCompile(`<input[^>]*>`).FindAllString(string(b), -1) {
			takesCode := regexp.MustCompile(`name="(code|current_code)"`).MatchString(in) && !strings.Contains(in, `type="hidden"`)
			styled := regexp.MustCompile(`class="input( lg)? (otp|code)"`).MatchString(in)
			if takesCode != styled {
				t.Errorf("%s: a field that takes a code: %v, styled as one: %v: %s", p, takesCode, styled, in)
			}
			if takesCode {
				codes++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if codes < 8 || prose != 1 {
		t.Errorf("%d code fields (want at least 8), %d plain-text mail previews (want 1)", codes, prose)
	}
}
