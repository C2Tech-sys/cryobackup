package ui

import (
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// PL-Q: the screenshot set of the device Policy tab (docs/screens/m2), at 1360 and 390 px, dark and light, from the
// real markup of fixtures mode with the real script running. Not a gate: it runs only when CRYO_SHOTS names a
// directory (docs/screens/m2). CRYO_SHOTS_ONLY=slug,slug re-shoots just those screens.

// editingJS leaves two rows open (the backup window with its grid, and the fixed times), a reason typed, and the
// window scrolled so the rows and the save bar are in view together.
const editingJS = `(function () {
  function tick(p) { document.querySelector('input.ovbox[name="o.' + p + '"]').click(); }
  tick('schedule.window'); tick('schedule.fixed_times');
  var ft = document.getElementById('pf-schedule-fixed_times'); ft.value = '21:00\n02:30'; ft.dispatchEvent(new Event('input', {bubbles: true}));
  var r = document.getElementById('ov-reason'); r.value = 'Branch office on a slow link'; r.dispatchEvent(new Event('input', {bubbles: true}));
  window.scrollTo(0, document.getElementById('row-pf-schedule-window').getBoundingClientRect().top + window.scrollY - 70);
})();`

func TestPLQ_Screenshots(t *testing.T) {
	dir := os.Getenv("CRYO_SHOTS")
	if dir == "" {
		t.Skip("CRYO_SHOTS names no directory: the screenshots are for review, not a gate")
	}
	chromeOrSkip(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	only := map[string]bool{}
	for _, s := range strings.Split(os.Getenv("CRYO_SHOTS_ONLY"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			only[s] = true
		}
	}
	e := newEnv(t)
	e.login()
	_, js := e.do("GET", "/static/js/policy.js", nil)
	if len(js) < 1000 || strings.Contains(js, "</script>") {
		t.Fatal("policy.js is not served, or cannot be inlined")
	}
	css := e.appCSS(t)
	// e.shot keeps only theme.js; the capture adds policy.js inline so the page is the one a person gets.
	withScript := func(page string) string { return strings.Replace(page, "</body>", "<script>"+js+"</script></body>", 1) }
	shots := []struct{ slug, dev, extra string }{
		{"device-policy", "FRONTDESK-01", ""},
		{"device-policy-override", "DR-OFFICE-PC", ""},
		{"device-policy-editing", "FRONTDESK-01", editingJS},
	}
	for _, s := range shots {
		if len(only) > 0 && !only[s.slug] {
			continue
		}
		path := "/devices/" + e.dev[s.dev] + "/policy"
		for _, w := range []int{1360, 390} {
			for _, theme := range []string{"dark", "light"} {
				height := 900
				if s.extra == "" { // the whole page, as tall as it is
					page := withScript(shotReady(e.page(path, 200)))
					h := e.layout(t, layoutOpts{HTML: page, CSS: css, W: w, H: 900, Scripts: []string{"policy.js"}, Probe: `var r = document.getElementById('device-policy').getBoundingClientRect(); return {h: r.bottom + window.scrollY + 90};`})["h"]
					height = min(max(int(h), 700), 4800)
				}
				img := e.shot(t, path, theme, w, height, s.extra, withScript)
				if s.extra == "" {
					img = trimBlankBottom(img)
				}
				name := fmt.Sprintf("%s.%d.%s.png", s.slug, w, theme)
				f, err := os.Create(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				if err := png.Encode(f, img); err != nil {
					t.Fatal(err)
				}
				f.Close()
			}
		}
	}
}

// trimBlankBottom cuts the empty page background under the content: the height measured in the layout browser
// (fallback fonts, so more wrapping) is an upper bound, not the real one. It keeps 40 px under the last row that
// holds anything clearly different from the background, and never cuts below 700 px.
func trimBlankBottom(img *image.RGBA) *image.RGBA {
	b := img.Bounds()
	bg := img.RGBAAt(b.Max.X-1, b.Max.Y-1)
	far := func(c, o uint8) bool {
		if c > o {
			return c-o > 40
		}
		return o-c > 40
	}
	last := 0
	for y := b.Max.Y - 1; y >= 0 && last == 0; y-- {
		for x := 24; x < b.Max.X; x++ { // not the phone drawer's edge shadow, which runs the full height
			c := img.RGBAAt(x, y)
			if far(c.R, bg.R) || far(c.G, bg.G) || far(c.B, bg.B) {
				last = y
				break
			}
		}
	}
	bottom := min(max(last+40, 700), b.Max.Y)
	return img.SubImage(image.Rect(0, 0, b.Max.X, bottom)).(*image.RGBA)
}
