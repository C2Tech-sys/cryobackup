package ui

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// PL-Q task 3: policy.js in a real browser, on the console's own markup and stylesheet. The probes are
// synchronous JavaScript that drives the page the way a person would (clicks, typing, Enter) and
// reports numbers: 1 for true.

const policyProbeHead = `
var R = {}, root = document.querySelector('.polrows'), bar = root.querySelector('.savebar');
function $(id) { return document.getElementById(id); }
function shown(el) { return !!el && el.getClientRects().length > 0 && getComputedStyle(el).visibility !== 'hidden'; }
function n(b) { return b ? 1 : 0; }
function row(p) { return $('row-pf-' + p.replace(/\./g, '-')); }
function box(p) { return row(p).querySelector('.ovbox'); }
function typeInto(el, v) { el.value = v; el.dispatchEvent(new Event('input', {bubbles: true})); }
function open(sec) { $('sec-' + sec).querySelector('details').open = true; }
var submits = 0;
window.addEventListener('submit', function (e) { submits++; R.lastSubmitPrevented = n(e.defaultPrevented); e.preventDefault(); });
function visibleRows() { return [].filter.call(root.querySelectorAll('.prow'), shown).length; }
`

func TestPLQScriptTickEditUntick(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	got := e.layout(t, layoutOpts{Path: "/devices/" + e.dev["FRONTDESK-01"] + "/policy", CSS: e.appCSS(t), Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
	R.js = n(root.classList.contains('js'));
	R.toolsShown = n(shown(document.querySelector('.ptools')));
	R.barHidden = n(!shown(bar));
	open('sla');
	var b = box('sla.stale_after_hours'), c = $('pf-sla-stale_after_hours');
	R.editorHiddenBefore = n(!shown(c));
	R.wordsShownBefore = n(shown(row('sla.stale_after_hours').querySelector('.pv')));
	b.click();
	R.editorShown = n(shown(c));
	R.wordsHidden = n(!shown(row('sla.stale_after_hours').querySelector('.pv')));
	R.focusInEditor = n(document.activeElement === c);
	R.barShown = n(shown(bar));
	R.oneChange = n($('ov-what').textContent.indexOf('1 unsaved change') >= 0 && $('ov-what').textContent.indexOf('Stale after') >= 0);
	R.reasonRequired = n($('ov-reason').required);
	R.tagNotSaved = n(shown(row('sla.stale_after_hours').querySelector('.tag')) && row('sla.stale_after_hours').querySelector('.tag').textContent === 'not saved');
	R.buttonSaysUsePolicy = n(shown(row('sla.stale_after_hours').querySelector('.ac .if-on')) && !shown(row('sla.stale_after_hours').querySelector('.ac .if-off')));
	typeInto(c, '99');
	R.stillOne = n($('ov-what').textContent.indexOf('1 unsaved change') >= 0);
	// a second row: plural, labels listed
	open('agent_permissions');
	box('agent_permissions.allow_local_pause').click();
	R.twoChanges = n($('ov-what').textContent.indexOf('2 unsaved changes') >= 0 && $('ov-what').textContent.indexOf('Allow Pause') >= 0);
	R.onWord = n(row('agent_permissions.allow_local_pause').querySelector('.onoff').textContent === 'Off');
	var cb = $('pf-agent_permissions-allow_local_pause'); cb.click();
	R.onWordFollows = n(row('agent_permissions.allow_local_pause').querySelector('.onoff').textContent === 'On');
	// untick both: nothing differs from the page as served, the bar goes
	b.click(); box('agent_permissions.allow_local_pause').click();
	R.barHiddenAgain = n(!shown(bar));
	R.reasonNotRequired = n(!$('ov-reason').required);
	R.chipsFollow = n($('sec-sla').querySelector('.chip').hidden && !$('sec-sla').querySelector('.note').hidden);
	R.toolbarCount = n($('pol-ov').textContent.indexOf('(0)') >= 0);
	// ticking only to type a reason: the reason alone opens the bar
	typeInto($('ov-reason'), 'because');
	R.reasonOpensBar = n(shown(bar) && $('ov-what').textContent.indexOf('Reason or expiry') >= 0);
	return R;`})
	for k, v := range got {
		if v != 1 && k != "error" {
			t.Errorf("%s = %v", k, v)
		}
	}
	if got["error"] != 0 {
		t.Fatalf("probe error: %v", got)
	}
	if len(got) < 20 {
		t.Fatalf("the probe reported only %d facts: %v", len(got), got)
	}
}

// With the script blocked the page still works: the bar is there, the toolbar is not, and the box alone swaps the words for the editor.
func TestPLQPageWorksWithTheScriptBlocked(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	got := e.layout(t, layoutOpts{Path: "/devices/" + e.dev["FRONTDESK-01"] + "/policy", CSS: e.appCSS(t), Probe: policyProbeHead + `
	R.noJsClass = n(!root.classList.contains('js'));
	R.toolsHidden = n(!shown(document.querySelector('.ptools')));
	R.barShown = n(shown(bar));
	R.whatText = n($('ov-what').textContent.indexOf('Press Override on a setting') >= 0);
	open('sla');
	var b = box('sla.stale_after_hours'), c = $('pf-sla-stale_after_hours');
	R.editorHidden = n(!shown(c));
	b.click();
	R.editorShown = n(shown(c));
	R.helpShown = n(shown($('pf-sla-stale_after_hours-help')));
	R.policyText = n(shown(row('sla.stale_after_hours').querySelector('.sr .if-on')));
	b.click();
	R.backToWords = n(!shown(c) && shown(row('sla.stale_after_hours').querySelector('.pv')));
	return R;`})
	for k, v := range got {
		if v != 1 {
			t.Errorf("%s = %v", k, v)
		}
	}
}

// Clear all overrides marks the stored rows for removal and waits for Save; with nothing to untick it posts as it is.
func TestPLQScriptClearAllMarksRowsAndSearchAndFilterWork(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	got := e.layout(t, layoutOpts{Path: "/devices/" + e.dev["DR-OFFICE-PC"] + "/policy", CSS: e.appCSS(t), Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
	var maxRow = row('sla.max_run_hours');
	R.startsTicked = n(box('sla.max_run_hours').checked);
	R.startsClean = n(!shown(bar));
	// Overridden filter: only the ticked row, its section and Advanced open
	var openBefore = [].map.call(root.querySelectorAll('.polsec > details'), function (d) { return d.open; }).join();
	$('pol-ov').click();
	R.onlyOverridden = n(visibleRows() === 1 && shown(maxRow));
	R.pressed = n($('pol-ov').getAttribute('aria-pressed') === 'true' && $('pol-all').getAttribute('aria-pressed') === 'false');
	R.advOpenByFilter = n(maxRow.closest('details.adv2').open && $('sec-sla').querySelector('details').open);
	R.emptySectionsHidden = n(!shown($('sec-retention')));
	$('pol-all').click();
	R.allBack = n(visibleRows() === 58 && $('pol-all').getAttribute('aria-pressed') === 'true');
	R.restored = n([].map.call(root.querySelectorAll('.polsec > details'), function (d) { return d.open; }).join() === openBefore);
	// search: the shadow-copy rows only, Advanced open; empty again restores
	var q = $('pol-q'); typeInto(q, 'vss');
	var want = [].filter.call(root.querySelectorAll('.prow'), function (r) { return r.dataset.search.indexOf('vss') >= 0; }).length;
	R.searchRows = n(want >= 4 && visibleRows() === want);
	R.searchOpens = n(shown($('sec-selection')) && $('sec-selection').querySelector('details.adv2').open && !shown($('sec-sla')));
	typeInto(q, 'zzzz-no-such');
	R.noMatch = n(visibleRows() === 0 && shown($('pol-none')) && $('pol-none').textContent === 'No setting matches.');
	typeInto(q, '');
	R.searchRestored = n(visibleRows() === 58 && !$('sec-selection').querySelector('details').open && !shown($('pol-none')));
	// open all / close all
	$('pol-open').click();
	R.openAll = n([].every.call(root.querySelectorAll('.polsec > details'), function (d) { return d.open; }) && $('pol-open').textContent === 'Close all sections');
	$('pol-open').click();
	R.closeAll = n([].every.call(root.querySelectorAll('.polsec > details'), function (d) { return !d.open; }) && $('pol-open').textContent === 'Open all sections');
	// Clear all overrides: no post, the row is unticked and tagged, the bar shows, no reason is needed
	$('ov-clear').querySelector('button').click();
	R.clearPrevented = n(submits === 1 && R.lastSubmitPrevented === 1);
	R.unticked = n(!box('sla.max_run_hours').checked);
	R.willFollow = n(maxRow.querySelector('.tag').textContent === 'will follow the policy');
	R.barShown = n(shown(bar) && $('ov-what').textContent.indexOf('1 unsaved change') >= 0);
	R.reasonNotRequired = n(!$('ov-reason').required);
	R.chipsFollow = n($('pol-ov').textContent.indexOf('(0)') >= 0 && $('sec-sla').querySelector('.chip').hidden);
	// putting it back is not a change
	box('sla.max_run_hours').click();
	R.backToStored = n(!shown(bar));
	return R;`})
	for k, v := range got {
		if v != 1 && k != "lastSubmitPrevented" {
			t.Errorf("%s = %v", k, v)
		}
	}
	if len(got) < 20 {
		t.Fatalf("the probe reported only %d facts: %v", len(got), got)
	}
	// An override that has expired has nothing to untick: the form posts as it is.
	e2 := newEnv(t)
	e2.signInAs("ad", "admin", nil)
	dev := e2.dev["FRONTDESK-01"]
	e2.mustPost("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"36"}, "reason": {"x"}, "expires_at": {"2027-01-05T17:00"}}, 303)
	expire(t, e2, dev)
	got = e2.layout(t, layoutOpts{Path: "/devices/" + dev + "/policy", CSS: e2.appCSS(t), Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
	$('ov-clear').querySelector('button').click();
	R.posted = n(submits === 1 && R.lastSubmitPrevented === 0);
	R.barStillHidden = n(!shown(bar));
	return R;`})
	if got["posted"] != 1 || got["barStillHidden"] != 1 {
		t.Errorf("an expired override must post the clear form untouched: %v", got)
	}
}

// Enter on an Override box toggles it and never submits; the back button can bring back ticks the server did not render and the bar says so.
func TestPLQScriptEnterOnTheBoxAndBackForward(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	got := e.layout(t, layoutOpts{Path: "/devices/" + e.dev["FRONTDESK-01"] + "/policy", CSS: e.appCSS(t), Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
	open('sla');
	var b = box('sla.stale_after_hours');
	var ev = new KeyboardEvent('keydown', {key: 'Enter', bubbles: true, cancelable: true});
	b.dispatchEvent(ev);
	R.enterPrevented = n(ev.defaultPrevented);
	R.enterToggled = n(b.checked);
	R.noSubmit = n(submits === 0);
	R.barShown = n(shown(bar));
	b.dispatchEvent(new KeyboardEvent('keydown', {key: 'Enter', bubbles: true, cancelable: true}));
	R.enterToggledBack = n(!b.checked && !shown(bar));
	// Back/forward: the browser restores a tick without any event; pageshow must make the bar say so
	var b2 = box('agent_permissions.allow_local_pause');
	b2.checked = true;
	window.dispatchEvent(new Event('pageshow'));
	R.restoredTick = n(shown(bar) && $('ov-what').textContent.indexOf('1 unsaved change') >= 0 && $('ov-what').textContent.indexOf('Allow Pause') >= 0);
	R.restoredRequired = n($('ov-reason').required);
	b2.checked = false;
	window.dispatchEvent(new Event('pageshow'));
	R.restoredBack = n(!shown(bar));
	// the same for text the browser put back into a ticked row
	b2.click();
	var t = $('pf-notification_overrides-digest_include'), sel = t;
	box('notification_overrides.digest_include').click();
	sel.selectedIndex = 1;
	window.dispatchEvent(new Event('pageshow'));
	R.selectChange = n($('ov-what').textContent.indexOf('Include in the digest') >= 0);
	// schedule type: ticking and changing it dims Interval or Fixed times
	box('notification_overrides.digest_include').click(); b2.click();
	var mode = box('schedule.mode');
	R.startsDim = n(row('schedule.fixed_times').classList.contains('off') && !row('schedule.interval_minutes').classList.contains('off'));
	mode.click();
	var sm = $('pf-schedule-mode');
	sm.value = 'fixed'; sm.dispatchEvent(new Event('change', {bubbles: true}));
	R.fixedDims = n(row('schedule.interval_minutes').classList.contains('off') && !row('schedule.fixed_times').classList.contains('off') &&
		row('schedule.interval_minutes').querySelector('.unused').textContent === 'Not used with fixed times' && shown(row('schedule.interval_minutes').querySelector('.unused')));
	sm.value = 'interval'; sm.dispatchEvent(new Event('change', {bubbles: true}));
	R.intervalDims = n(!row('schedule.interval_minutes').classList.contains('off') && row('schedule.fixed_times').classList.contains('off') &&
		row('schedule.fixed_times').querySelector('.unused').textContent === 'Not used in interval mode');
	sm.value = 'fixed'; sm.dispatchEvent(new Event('change', {bubbles: true}));
	mode.click(); // untick: the policy's own mode (interval) is back in force
	R.untickRestores = n(row('schedule.fixed_times').classList.contains('off') && !row('schedule.interval_minutes').classList.contains('off'));
	return R;`})
	for k, v := range got {
		if v != 1 {
			t.Errorf("%s = %v", k, v)
		}
	}
	if len(got) < 13 {
		t.Fatalf("the probe reported only %d facts: %v", len(got), got)
	}
}

// After a refused save the page opens with the bar showing and the changed rows tagged; Discard is a plain link back to the page.
func TestPLQScriptAfterARefusedSaveTheBarIsOpen(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	dev := e.dev["FRONTDESK-01"]
	_, page := e.post("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"200"}, "reason": {"x"}}, false)
	got := e.layout(t, layoutOpts{HTML: page, CSS: e.appCSS(t), Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
	R.barShown = n(shown(bar));
	R.tag = n(shown(row('sla.stale_after_hours').querySelector('.tag')) && row('sla.stale_after_hours').querySelector('.tag').textContent === 'not saved');
	R.what = n($('ov-what').textContent.indexOf('1 unsaved change') >= 0);
	R.errorShown = n(shown(row('sla.unseen_after_hours').querySelector('.err')));
	R.discard = n(bar.querySelector('a.btn').getAttribute('href') === '/devices/` + dev + `/policy');
	return R;`})
	for k, v := range got {
		if v != 1 {
			t.Errorf("%s = %v", k, v)
		}
	}
}

func TestPLQScriptIsFirstPartyAndMakesNoRequests(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	_, js := e.do("GET", "/static/js/policy.js", nil)
	if len(js) < 1000 {
		t.Fatal("policy.js is not served")
	}
	for _, bad := range []string{"fetch(", "XMLHttpRequest", "sendBeacon", "eval(", "new Function", "localStorage", "sessionStorage", "document.cookie", "http://", "https://", "innerHTML", "document.write", "import("} {
		if strings.Contains(js, bad) {
			t.Errorf("policy.js contains %q", bad)
		}
	}
	// the window check is the one request the page makes (htmx, from the window control), and it must carry the window and nothing else
	page := e.page("/devices/"+e.dev["FRONTDESK-01"]+"/policy", 200)
	mustContain(t, "window row", rowHTML(t, page, "schedule.window"), `hx-params="f.schedule.window,optional,csrf_token"`)
}

func expire(t *testing.T, e *env, dev string) {
	t.Helper()
	if err := e.st.Write(ctx2a, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE device_policy_overrides SET expires_at = ? WHERE device_id = ? AND cleared_at IS NULL`, e.now.Add(-time.Hour).UnixMilli(), dev)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// ---- PL-Q fix round 1 ----

// searchWord counts how many catalogue rows a word matches in the label, the help text and the path, each on its own:
// the script's search must find a row by any of the three.
func searchWord(w string) (label, help, path int) {
	for _, s := range policySections {
		for _, f := range s.Fields {
			if strings.Contains(strings.ToLower(f.Label), w) {
				label++
			}
			if strings.Contains(strings.ToLower(f.Help), w) {
				help++
			}
			if strings.Contains(strings.ToLower(f.Path), w) {
				path++
			}
		}
	}
	return
}

// Items 2, 7, 10, 12 and 15 of fix round 1, on the device that has an override.
func TestPLQScriptFixRound1(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	const (
		wLabel = "wakes"   // only in the label of "Check when the device wakes or logs on"
		wHelp  = "spreads" // only in the help of "Start jitter"
		wPath  = "kibps"   // only in the paths of the two rate limits
	)
	for w, want := range map[string][3]bool{wLabel: {true, false, false}, wHelp: {false, true, false}, wPath: {false, false, true}} {
		l, h, p := searchWord(w)
		if got := [3]bool{l > 0, h > 0, p > 0}; got != want {
			t.Fatalf("%q must be found in exactly one of label, help, path: %d %d %d", w, l, h, p)
		}
	}
	got := e.layout(t, layoutOpts{Path: "/devices/" + e.dev["DR-OFFICE-PC"] + "/policy", CSS: e.appCSS(t), Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
	var q = $('pol-q');
	// 15: "Change reason or expiry" opens the bar and puts the caret in Reason
	R.barClosed = n(!shown(bar));
	document.querySelector('[data-act="openbar"]').click();
	R.openbarShowsBar = n(shown(bar) && document.activeElement === $('ov-reason'));
	// search finds a row by its label alone, its help alone, its path alone
	typeInto(q, '` + wLabel + `');
	R.byLabel = n(visibleRows() === 1 && shown(row('schedule.run_on_wake')));
	typeInto(q, '` + wHelp + `');
	R.byHelp = n(visibleRows() === 1 && shown(row('schedule.jitter_minutes')));
	typeInto(q, '` + wPath + `');
	R.byPath = n(visibleRows() === 2 && shown(row('throttle.upload_kibps')) && shown(row('throttle.download_kibps')));
	typeInto(q, '');
	// 12: Open all sections follows sections opened or closed by hand (the browser's toggle event)
	var tops = [].slice.call(root.querySelectorAll('.polsec > details'));
	R.labelStarts = n($('pol-open').textContent === 'Open all sections');
	tops.forEach(function (d) { d.open = true; d.dispatchEvent(new Event('toggle')); });
	R.labelClose = n($('pol-open').textContent === 'Close all sections');
	tops[2].open = false; tops[2].dispatchEvent(new Event('toggle'));
	R.labelOpen = n($('pol-open').textContent === 'Open all sections');
	// 2: the Overridden filter shows a row that is ticked or stored: unticked now, it is still listed; the count says ticked now
	box('sla.max_run_hours').click();
	$('pol-ov').click();
	R.storedStillListed = n(visibleRows() === 1 && shown(row('sla.max_run_hours')));
	R.countIsTickedNow = n($('pol-ov').textContent.indexOf('(0)') >= 0);
	$('pol-all').click();
	box('sla.max_run_hours').click();
	// 7: after Clear all focus is on the bar's text, never on Save
	$('ov-clear').querySelector('button').click();
	R.focusOnWhat = n(document.activeElement === $('ov-what') && document.activeElement.type !== 'submit');
	R.clearAllSet = n($('ov-clear-all').value === '1');
	box('sla.stale_after_hours').click();
	R.tickResetsClearAll = n($('ov-clear-all').value === '');
	return R;`})
	for k, v := range got {
		if v != 1 && k != "lastSubmitPrevented" {
			t.Errorf("%s = %v", k, v)
		}
	}
	if len(got) < 14 {
		t.Fatalf("the probe reported only %d facts: %v", len(got), got)
	}
}

// Item 10: after a refused save a row that was never stored is no change once unticked.
func TestPLQScriptUntickingARowThatWasNeverStoredIsNoChange(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	dev := e.dev["FRONTDESK-01"]
	_, page := e.post("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"200"}, "reason": {"x"}}, false)
	got := e.layout(t, layoutOpts{HTML: page, CSS: e.appCSS(t), Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
	R.listedWhileTicked = n($('ov-what').textContent.indexOf('Stale after') >= 0);
	box('sla.stale_after_hours').click();
	R.notListedAfter = n($('ov-what').textContent.indexOf('Stale after') < 0 && $('ov-what').textContent.indexOf('unsaved change') < 0);
	R.noTag = n(!shown(row('sla.stale_after_hours').querySelector('.tag')));
	box('sla.stale_after_hours').click();
	R.listedAgain = n($('ov-what').textContent.indexOf('1 unsaved change') >= 0);
	return R;`})
	for k, v := range got {
		if v != 1 {
			t.Errorf("%s = %v", k, v)
		}
	}
}

// Item 1, in the page: with flags stored the reason is required even with nothing ticked, Clear all sets clear_all and a tick resets it;
// with flags only there is no row to untick, so Clear all posts to /override/clear as it is.
func TestPLQScriptFlagsKeepTheReasonRequiredAndClearAllIsExplicit(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	dev, setFlags := e.flagsDevice(t)
	setFlags(true)
	got := e.layout(t, layoutOpts{Path: "/devices/" + dev + "/policy", CSS: e.appCSS(t), Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
	R.flagged = n(root.dataset.flags === '1');
	box('sla.max_run_hours').click();
	R.untickedFlagsKeepReason = n($('ov-reason').required && $('ov-clear-all').value === '');
	R.barOpen = n(shown(bar));
	box('sla.max_run_hours').click();
	$('ov-clear').querySelector('button').click();
	R.clearAllMarks = n(submits === 1 && R.lastSubmitPrevented === 1 && $('ov-clear-all').value === '1' && !$('ov-reason').required && !box('sla.max_run_hours').checked);
	box('sla.max_run_hours').click();
	R.tickReturnsReason = n($('ov-clear-all').value === '' && $('ov-reason').required);
	return R;`})
	for k, v := range got {
		if v != 1 {
			t.Errorf("%s = %v", k, v)
		}
	}
	e2 := newEnv(t)
	e2.signInAs("ad", "admin", nil)
	dev2, set2 := e2.flagsDevice(t)
	set2(false)
	got = e2.layout(t, layoutOpts{Path: "/devices/" + dev2 + "/policy", CSS: e2.appCSS(t), Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
	$('ov-clear').querySelector('button').click();
	R.postsAsItIs = n(submits === 1 && R.lastSubmitPrevented === 0 && $('ov-clear-all').value === '');
	return R;`})
	if got["postsAsItIs"] != 1 {
		t.Errorf("flags only: Clear all must post the clear form untouched: %v", got)
	}
}

// Fix 1, items 3 and 4: keyboard focus is never hidden behind the save bar or the top bar. Every tab stop of the page is focused in turn
// (what a Tab press does, scrolling included) and measured: nothing of it may lie under the bar or under the top bar. Both sizes,
// with the script (bar open because a row is ticked) and without (bar always there).
const focusProbe = `
var topbar = document.querySelector('.topbar');
var sels = 'a[href], button:not([disabled]), input:not([type=hidden]), select, textarea, summary, [tabindex="0"]';
[].forEach.call(root.querySelectorAll('.polsec > details'), function (d) { d.open = true; });
[].forEach.call(root.querySelectorAll('details.adv2'), function (d) { d.open = true; });
if (root.classList.contains('js')) { box('schedule.window').click(); }
var stops = [].filter.call(document.querySelectorAll('#device-policy ' + sels.split(', ').join(', #device-policy ')), function (el) {
  return !bar.contains(el) && !el.closest('[hidden]') && shown(el);
});
var barTop = bar.getBoundingClientRect().top, covered = 0, under = 0, topHidden = 0, tallest = 0;
R.barVisible = n(shown(bar));
R.barHeight = Math.round(bar.getBoundingClientRect().height);
R.topbarHeight = Math.round(topbar.getBoundingClientRect().height);
stops.forEach(function (el) {
  el.focus();
  var target = el.classList.contains('ovbox') ? el.closest('.prow').querySelector('.ac .btn') : el;
  var r = target.getBoundingClientRect(), b = bar.getBoundingClientRect(), t = topbar.getBoundingClientRect();
  if (r.bottom > b.top + 0.5 && r.top < b.bottom) { under++; }
  if (r.top >= b.top - 0.5 && r.bottom <= b.bottom + 0.5) { covered++; }
  if (r.top < t.bottom - 0.5) { topHidden++; }
  tallest = Math.max(tallest, Math.round(r.height));
});
R.stops = stops.length;
R.coveredByBar = covered;
R.overlapsBar = under;
R.underTopBar = topHidden;
return R;`

func TestPLQFocusIsNeverHiddenBehindTheBars(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	css := e.appCSS(t)
	path := "/devices/" + e.dev["FRONTDESK-01"] + "/policy"
	// After a refused save the bar also holds its own errors, and is taller, most of all in a window between phone and desktop.
	_, refused := e.post("/ui/devices/"+e.dev["FRONTDESK-01"]+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"80"}, "reason": {""}, "expires_at": {"yesterday"}}, false)
	js := []string{"policy.js"}
	for _, c := range []struct {
		name    string
		w, h    int
		scripts []string
		html    string
	}{{"1360 script", 1360, 900, js, ""}, {"1360 no script", 1360, 900, nil, ""}, {"760 script", 760, 900, js, ""}, {"390 script", 390, 844, js, ""}, {"390 no script", 390, 844, nil, ""},
		{"1280 refused", 1280, 800, js, refused}, {"1000 refused", 1000, 800, js, refused}, {"760 refused", 760, 900, js, refused}, {"760 refused, no script", 760, 900, nil, refused}, {"390 refused", 390, 844, js, refused}} {
		got := e.layout(t, layoutOpts{Path: path, HTML: c.html, CSS: css, W: c.w, H: c.h, Scripts: c.scripts, Probe: policyProbeHead + focusProbe})
		t.Logf("%s: %v tab stops, bar %vpx, top bar %vpx; covered by the bar %v, overlapping it %v, under the top bar %v", c.name, got["stops"], got["barHeight"], got["topbarHeight"], got["coveredByBar"], got["overlapsBar"], got["underTopBar"])
		if got["barVisible"] != 1 || got["stops"] < 70 {
			t.Fatalf("%s: bar visible %v, %v tab stops", c.name, got["barVisible"], got["stops"])
		}
		if got["overlapsBar"] != 0 || got["coveredByBar"] != 0 || got["underTopBar"] != 0 {
			t.Errorf("%s: of %v tab stops %v are covered by the save bar (%v overlap it) and %v lie under the top bar", c.name, got["stops"], got["coveredByBar"], got["overlapsBar"], got["underTopBar"])
		}
	}
}

// Item 4: the targets of the error summary's links (what a jump to #row-... does is scrollIntoView, which honours scroll-margin
// and scroll-padding) land clear of the top bar and of the save bar, and so does focus given to them.
func TestPLQErrorSummaryLinksLandBelowTheTopBar(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	dev := e.dev["FRONTDESK-01"]
	_, rowErr := e.post("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"200"}, "reason": {"x"}}, false)
	_, formErr := e.post("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"80"}, "reason": {""}, "expires_at": {"yesterday"}}, false)
	for _, c := range []struct {
		name, page string
		w, h       int
	}{{"row 1360", rowErr, 1360, 900}, {"row 390", rowErr, 390, 844}, {"reason and expiry 1360", formErr, 1360, 900}, {"reason and expiry 390", formErr, 390, 844}} {
		got := e.layout(t, layoutOpts{HTML: c.page, CSS: e.appCSS(t), W: c.w, H: c.h, Scripts: []string{"policy.js"}, Probe: policyProbeHead + `
		[].forEach.call(root.querySelectorAll('.polsec > details'), function (d) { d.open = true; }); // a long page, so the jump can really scroll
		var topbar = document.querySelector('.topbar'), links = document.querySelectorAll('.errlist a'), bad = 0, how = ['scroll', 'focus'];
		[].forEach.call(links, function (a) {
		  how.forEach(function (h) {
		    window.scrollTo(0, 0);
		    var el = document.getElementById(a.getAttribute('href').slice(1));
		    if (h === 'scroll') { el.scrollIntoView(); } else { el.focus(); }
		    var r = el.getBoundingClientRect(), b = bar.getBoundingClientRect();
		    if (r.top < topbar.getBoundingClientRect().bottom - 0.5) { bad++; }
		    if (!bar.contains(el) && r.bottom > b.top + 0.5 && r.top < b.bottom) { bad++; }
		  });
		});
		R.links = links.length; R.bad = bad;
		return R;`})
		t.Logf("%s: %v links, %v landings under a bar", c.name, got["links"], got["bad"])
		if got["links"] < 1 || got["bad"] != 0 {
			t.Errorf("%s: %v links, %v landings under the top bar or the save bar", c.name, got["links"], got["bad"])
		}
	}
}

// Fix 1, item 8: a checked choice in an open row (an exclusion preset) is text on the surface colour, not on the row's translucent tint
// twice over: at least 4.5:1 in both themes, measured from the computed colours in the browser.
func TestPLQCheckedChoiceHasAA(t *testing.T) {
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	chromeOrSkip(t)
	got := e.layout(t, layoutOpts{Path: "/devices/" + e.dev["FRONTDESK-01"] + "/policy", CSS: e.appCSS(t), Probe: policyProbeHead + `
	function rgba(s) { var m = s.match(/[\d.]+/g).map(Number); return {r: m[0], g: m[1], b: m[2], a: m.length > 3 ? m[3] : 1}; }
	function over(top, under) { var a = top.a; return {r: top.r * a + under.r * (1 - a), g: top.g * a + under.g * (1 - a), b: top.b * a + under.b * (1 - a), a: 1}; }
	function bgOf(el) { var chain = []; for (var e = el; e; e = e.parentElement) { chain.push(rgba(getComputedStyle(e).backgroundColor)); }
	  var c = {r: 255, g: 255, b: 255, a: 1}; for (var i = chain.length - 1; i >= 0; i--) { c = over(chain[i], c); } return c; }
	function lum(c) { function f(v) { v /= 255; return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4); } return 0.2126 * f(c.r) + 0.7152 * f(c.g) + 0.0722 * f(c.b); }
	function ratio(a, b) { var x = lum(a), y = lum(b); return (Math.max(x, y) + 0.05) / (Math.min(x, y) + 0.05); }
	open('selection');
	box('selection.excludes').click();
	var cb = row('selection.excludes').querySelector('.opt input[type=checkbox]'); cb.checked = true;
	var label = cb.closest('label'), texts = [label.querySelector('span')];
	['dark', 'light'].forEach(function (theme) {
	  document.documentElement.setAttribute('data-theme', theme);
	  var worst = 99, bg = bgOf(label);
	  texts.forEach(function (t) { worst = Math.min(worst, ratio(rgba(getComputedStyle(t).color), bg)); });
	  R[theme + 'x100'] = Math.round(worst * 100);
	});
	return R;`})
	t.Logf("checked choice contrast: dark %.2f:1, light %.2f:1", got["darkx100"]/100, got["lightx100"]/100)
	for _, th := range []string{"darkx100", "lightx100"} {
		if got[th] < 450 {
			t.Errorf("%s: %.2f:1, want at least 4.5:1", th, got[th]/100)
		}
	}
}
