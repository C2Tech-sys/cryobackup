package ui

import (
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/policy"
)

// PL-Q task 1: the words a row shows for a setting's value. The rows of the device policy page say
// "Off", "1440 minutes (once a day)" or "500 KiB/s", never the raw document value.

// docOf decodes a JSON document the way the page does (numbers are float64).
func docOf(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("bad test document %q: %v", s, err)
	}
	return m
}

func TestPLQValueWords(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, path, doc, want string }{
		{"bool true", "schedule.catchup", `{"schedule":{"catchup":true}}`, "On"},
		{"bool false", "conditions.vpn_required", `{"conditions":{"vpn_required":false}}`, "Off"},
		{"select", "schedule.mode", `{"schedule":{"mode":"fixed"}}`, "At fixed times"},
		{"select other", "conditions.metered", `{"conditions":{"metered":"defer"}}`, "Wait for an unmetered connection"},
		{"tri null", "notification_overrides.digest_include", `{"notification_overrides":{"digest_include":null}}`, "Inherit"},
		{"tri absent", "notification_overrides.digest_include", `{"notification_overrides":{}}`, "Inherit"},
		{"tri true", "notification_overrides.digest_include", `{"notification_overrides":{"digest_include":true}}`, "Yes"},
		{"tri false", "notification_overrides.digest_include", `{"notification_overrides":{"digest_include":false}}`, "No"},
		{"interval once a day", "schedule.interval_minutes", `{"schedule":{"interval_minutes":1440}}`, "1440 minutes (once a day)"},
		{"interval other", "schedule.interval_minutes", `{"schedule":{"interval_minutes":360}}`, "360 minutes"},
		{"int with a long unit", "sla.stale_after_hours", `{"sla":{"stale_after_hours":72}}`, "72 hours without a success"},
		{"int without a unit", "schedule.retries.max", `{"schedule":{"retries":{"max":3}}}`, "3"},
		{"float with a unit", "sla.partial_tolerance.max_failed_pct", `{"sla":{"partial_tolerance":{"max_failed_pct":0.5}}}`, "0.5 percent"},
		{"float without a unit", "sla.missed_factor", `{"sla":{"missed_factor":2}}`, "2"},
		{"window always", "schedule.window", `{"schedule":{"window":"*/0-24"}}`, "Any time"},
		{"window text", "schedule.window", `{"schedule":{"window":"Mon-Fri/8-18"}}`, "Mon-Fri/8-18"},
		{"window empty", "maintenance.window_hint", `{"maintenance":{"window_hint":""}}`, "Not set"},
		{"list", "schedule.fixed_times", `{"schedule":{"fixed_times":["21:00","09:00"]}}`, "21:00, 09:00"},
		{"list empty", "schedule.fixed_times", `{"schedule":{"fixed_times":[]}}`, "None"},
		{"presets", "selection.presets", `{"selection":{"presets":["` + policy.PresetAllUserProfiles + `"]}}`, "All user profiles and Public"},
		{"two presets", "selection.presets", `{"selection":{"presets":["` + policy.PresetDocumentsDesktop + `","` + policy.PresetFixedDrives + `"]}}`, "Documents and Desktop (with Public), Fixed drives"},
		{"presets none", "selection.presets", `{"selection":{"presets":[]}}`, "None"},
		{"excludes", "selection.excludes", `{"selection":{"excludes":["@installers","*.tmp"]}}`, "Installers in Downloads (.msi, .exe), *.tmp"},
		{"excludes none", "selection.excludes", `{"selection":{"excludes":[]}}`, "None"},
		{"rate unlimited", "throttle.upload_kibps", `{"throttle":{"upload_kibps":0}}`, "Unlimited"},
		{"rate kib", "throttle.upload_kibps", `{"throttle":{"upload_kibps":500}}`, "500 KiB/s"},
		{"rate mib", "throttle.download_kibps", `{"throttle":{"download_kibps":2048}}`, "2 MiB/s"},
		{"throttle window", "throttle.windows", `{"throttle":{"windows":[{"when":"Mon-Fri/8-18","up":10,"down":10}]}}`, "10 KiB/s during Mon-Fri/8-18"},
		{"throttle window split", "throttle.windows", `{"throttle":{"windows":[{"when":"Mon-Fri/8-18","up":10,"down":0}]}}`, "10 KiB/s up, unlimited down during Mon-Fri/8-18"},
		{"throttle windows two", "throttle.windows", `{"throttle":{"windows":[{"when":"Mon-Fri/8-18","up":10,"down":10},{"when":"Sat/0-24","up":2048,"down":2048}]}}`, "10 KiB/s during Mon-Fri/8-18; 2 MiB/s during Sat/0-24"},
		{"throttle windows none", "throttle.windows", `{"throttle":{"windows":[]}}`, "None"},
		{"size empty", "selection.exclude_larger_than", `{"selection":{"exclude_larger_than":""}}`, "No limit"},
		{"size", "selection.exclude_larger_than", `{"selection":{"exclude_larger_than":"500m"}}`, "500m"},
		{"text", "maintenance.max_unused", `{"maintenance":{"max_unused":"5%"}}`, "5%"},
		{"retention preset", "retention", `{"retention":{"preset":"30_days","keep_within":"14d","keep_tag":[]}}`, "30 days preset, keep within 14d"},
		{"retention rules", "retention", `{"retention":{"rules":{"keep_last":0,"keep_hourly":0,"keep_daily":7,"keep_weekly":4,"keep_monthly":0,"keep_yearly":0},"keep_within":"14d","keep_tag":["legal"]}}`,
			"7 daily, 4 weekly, keep within 14d, always keep tagged legal"},
		{"retention every", "retention", `{"retention":{"rules":{"keep_hourly":-1},"keep_within":"2d"}}`, "every hourly, keep within 2d"},
		{"retention preset with tags", "retention", `{"retention":{"preset":"90_days","keep_within":"14d","keep_tag":["legal","hr"]}}`, "90 days preset, keep within 14d, always keep tagged legal, hr"},
		// sentinel numbers: what the field's own help text says they mean
		{"battery floor 0", "conditions.battery_floor_pct", `{"conditions":{"battery_floor_pct":0}}`, "No floor"},
		{"battery floor 30", "conditions.battery_floor_pct", `{"conditions":{"battery_floor_pct":30}}`, "30 percent"},
		{"run anyway 0", "conditions.run_anyway_after_minutes", `{"conditions":{"run_anyway_after_minutes":0}}`, "Never: conditions may delay a run forever"},
		{"memory 0", "throttle.memory_limit_mib", `{"throttle":{"memory_limit_mib":0}}`, "Automatic, from the machine's memory"},
		{"memory -1", "throttle.memory_limit_mib", `{"throttle":{"memory_limit_mib":-1}}`, "No cap"},
		{"memory 1024", "throttle.memory_limit_mib", `{"throttle":{"memory_limit_mib":1024}}`, "1024 MiB"},
		{"gateway grace 0", "throttle.gateway_down_grace_minutes", `{"throttle":{"gateway_down_grace_minutes":0}}`, "Default (15 minutes)"},
		{"seed extension 0", "sla.seed_extension_hours", `{"sla":{"seed_extension_hours":0}}`, "Off"},
		{"failure threshold 0", "notification_overrides.failure_threshold", `{"notification_overrides":{"failure_threshold":0}}`, "Inherit"},
		// a value that is missing or of the wrong type is "not set": never a zero or an empty cell
		{"missing section", "sla.stale_after_hours", `{}`, "not set"},
		{"missing leaf", "sla.stale_after_hours", `{"sla":{}}`, "not set"},
		{"wrong type int", "sla.stale_after_hours", `{"sla":{"stale_after_hours":"soon"}}`, "not set"},
		{"wrong type bool", "schedule.catchup", `{"schedule":{"catchup":"yes"}}`, "not set"},
		{"wrong type list", "schedule.fixed_times", `{"schedule":{"fixed_times":"21:00"}}`, "not set"},
		{"wrong type window", "schedule.window", `{"schedule":{"window":5}}`, "not set"},
		{"wrong type rate", "throttle.upload_kibps", `{"throttle":{"upload_kibps":"fast"}}`, "not set"},
		{"wrong type throttle windows", "throttle.windows", `{"throttle":{"windows":"always"}}`, "not set"},
		{"retention missing", "retention", `{}`, "not set"},
		{"retention empty", "retention", `{"retention":{}}`, "not set"},
		{"retention wrong type", "retention", `{"retention":"30d"}`, "not set"},
	}
	for _, c := range cases {
		f, ok := fieldByPath[c.path]
		if !ok {
			t.Fatalf("%s: %s is not a catalogue field", c.name, c.path)
		}
		if got := valueWords(f, docOf(t, c.doc)); got != c.want {
			t.Errorf("%s (%s): got %q, want %q", c.name, c.path, got, c.want)
		}
	}
}

// Every catalogue field has words for the default document: nothing reads as an empty cell.
func TestPLQValueWordsCoverTheDefaultDocument(t *testing.T) {
	t.Parallel()
	tree, err := treeOf(policy.Default(policy.ClassUnknown))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, s := range policySections {
		for _, f := range s.Fields {
			n++
			if w := valueWords(f, tree); w == "" || w == "not set" {
				t.Errorf("%s reads %q in the default document", f.Path, w)
			}
		}
	}
	if n != 64 {
		t.Errorf("the catalogue has %d units, the plan counts 64 (63 + schedule.update_window, ADR 0041)", n)
	}
}

// ---- PL-Q task 2: the rows, the page and the posts ----

var (
	rowOpenAll = regexp.MustCompile(`<div class="prow[ "]`)
	rowOpen    = regexp.MustCompile(`^<div class="prow[ "]`)
	rowTick    = regexp.MustCompile(`<input class="ovbox[^>]*\schecked[\s>]`)
	styleAtt   = regexp.MustCompile(`(?i)<[a-z][^>]*\sstyle=`)
	inlineJS   = regexp.MustCompile(`(?is)<script(?:\s[^>]*)?>`)
)

// rowHTML is the markup of the row of one setting, from its opening tag to the next row or the end of its list.
func rowHTML(t *testing.T, page, path string) string {
	t.Helper()
	at := strings.Index(page, `id="row-`+fieldID(path)+`"`)
	if at < 0 {
		t.Fatalf("the page has no row for %s", path)
	}
	start := strings.LastIndex(page[:at], `<div class="prow`)
	for !rowOpen.MatchString(page[start:min(start+20, len(page))]) { // <div class="prow-in"> is not a row
		start = strings.LastIndex(page[:start], `<div class="prow`)
	}
	rest := page[start+1:]
	end := len(rest)
	if m := regexp.MustCompile(`\n<div class="prow[ "]`).FindStringIndex(rest); m != nil {
		end = m[0]
	}
	for _, m := range []string{"</details>", "</section>"} {
		if j := strings.Index(rest, m); j >= 0 && j < end {
			end = j
		}
	}
	return page[start : start+1+end]
}

func rowTicked(row string) bool { return rowTick.MatchString(row) }

// rowValue is the value of a text control of a row.
func rowValue(t *testing.T, row, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `"[^>]*\svalue="([^"]*)"`).FindStringSubmatch(row)
	if m == nil {
		t.Fatalf("the row has no text control %s: %.300s", name, row)
	}
	return html.UnescapeString(m[1])
}

// sectionOpen says the section's details element is open.
func sectionOpen(page, key string) bool {
	return strings.Contains(page, `<details open><summary><h3 id="sec-`+key+`-h">`)
}

// advOpen says the Advanced disclosure of the section is open.
func advOpen(t *testing.T, page, key string) bool {
	t.Helper()
	at := strings.Index(page, `id="sec-`+key+`-h"`)
	if at < 0 {
		t.Fatalf("no section %s", key)
	}
	rest := page[at:]
	end := strings.Index(rest, "</section>")
	i := strings.Index(rest[:end], `<details class="adv2"`)
	if i < 0 {
		t.Fatalf("section %s has no Advanced disclosure", key)
	}
	return strings.HasPrefix(rest[i:], `<details class="adv2" open>`)
}

func (e *env) devPolicyPage(name string) string {
	e.t.Helper()
	return e.page("/devices/"+e.dev[name]+"/policy", 200)
}

func catalogueAdvCount() (adv int) {
	for _, s := range policySections {
		for _, f := range s.Fields {
			if f.Adv {
				adv++
			}
		}
	}
	return adv
}

// One list: every catalogue setting is a row with its own override box, the nine sections say what they hold, the page
// loads one first-party script and carries no inline script or style.
func TestPLQPageIsOneListOfRows(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	page := e.devPolicyPage("FRONTDESK-01")
	units := 0
	for _, s := range policySections {
		for _, f := range s.Fields {
			units++
			row := rowHTML(t, page, f.Path)
			if !strings.Contains(row, `name="o.`+f.Path+`" value="1"`) || !strings.Contains(row, `aria-label="Override `+f.Label+`"`) {
				t.Errorf("%s: no override box named for it", f.Path)
			}
			if rowTicked(row) {
				t.Errorf("%s: ticked on a device with no override", f.Path)
			}
			if !strings.Contains(row, `<label class="btn sm" for="ov-`+fieldID(f.Path)+`" aria-hidden="true">`) {
				t.Errorf("%s: the Override button is not the label of its box", f.Path)
			}
			if !strings.Contains(row, "From the default policy") && !strings.Contains(row, "From Summit Workstation") {
				t.Errorf("%s: no source line", f.Path)
			}
		}
	}
	if units != 64 || len(rowOpenAll.FindAllString(page, -1)) != 64 || strings.Count(page, `name="o.`) != 64 {
		t.Errorf("rows %d, boxes %d: want 64 each", len(rowOpenAll.FindAllString(page, -1)), strings.Count(page, `name="o.`))
	}
	if n := catalogueAdvCount(); n != 28 {
		t.Errorf("the catalogue has %d advanced settings, the design counts 28", n)
	}
	if strings.Count(page, `<section class="polsec"`) != 9 || strings.Count(page, "All from the policy") != 9 {
		t.Error("nine sections, each saying it is all from the policy")
	}
	if !sectionOpen(page, "schedule") || strings.Count(page, "<details open>") != 1 {
		t.Error("only the schedule section starts open on a device with no override")
	}
	for _, s := range policySections {
		n := 0
		for _, f := range s.Fields {
			if f.Adv {
				n++
			}
		}
		if n > 0 && !strings.Contains(page, fmt.Sprintf("<summary>Advanced (%d)</summary>", n)) {
			t.Errorf("%s: no Advanced (%d)", s.Key, n)
		}
	}
	mustContain(t, "page", page, `<form class="polrows" id="ov-form" method="post"`, `class="savebar"`, `id="ov-reason"`, `id="ov-exp"`, `>Discard</a>`, "No overrides: every value comes from the policy.",
		`<div class="ptools" hidden>`, `<script src="/static/js/policy.js`)
	for _, gone := range []string{"Override settings for this device", `id="override-form"`, "Override this setting", "ovbar", "eff_groups", `class="effgrp"`} {
		if strings.Contains(page, gone) {
			t.Errorf("the old page is still there: %q", gone)
		}
	}
	// CSP (script-src and style-src 'self'): the page's own part has no inline script or style attribute.
	part := page[strings.Index(page, `id="device-policy"`):]
	if styleAtt.MatchString(part) {
		t.Error("an inline style attribute in the policy tab")
	}
	for _, m := range inlineJS.FindAllString(part, -1) {
		if !strings.Contains(m, ` src="`) {
			t.Errorf("an inline script in the policy tab: %s", m)
		}
	}
}

// Without script the page is complete: the form's only submit button is Save, and it comes first, so pressing Enter in any text box
// saves. Clearing is a separate small form outside the list, so Enter never clears.
func TestPLQEnterSavesAndNeverClears(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	page := e.devPolicyPage("DR-OFFICE-PC")
	start := strings.Index(page, `<form class="polrows"`)
	end := start + strings.Index(page[start:], "</form>")
	form := page[start:end]
	btn := regexp.MustCompile(`<button\b[^>]*>|<input\b[^>]*type="(?:submit|image)"[^>]*>`).FindAllString(form, -1)
	if len(btn) != 1 || !strings.Contains(btn[0], `type="submit"`) || !strings.HasPrefix(form[strings.Index(form, btn[0]):], btn[0]+"Save</button>") {
		t.Errorf("the override form's buttons: %v (want only Save)", btn)
	}
	if strings.Contains(form, "/override/clear") || strings.Contains(form, `id="ov-clear"`) {
		t.Error("the clear button is inside the form Enter submits")
	}
	if i := strings.Index(page, `id="ov-clear"`); i < 0 || (i > start && i < end) {
		t.Errorf("the Clear all overrides form must exist, outside the override form (at %d, form %d-%d)", i, start, end)
	}
	mustContain(t, "banner", page, `data-act="openbar"`, `href="#ov-reason"`, "Change reason or expiry", "Clear all overrides", "1 setting is overridden on this device.", "large initial dataset")
	// The row that is overridden starts ticked with its editor and the policy's value kept in view.
	row := rowHTML(t, page, "sla.max_run_hours")
	if !rowTicked(row) || rowValue(t, row, "f.sla.max_run_hours") != "24" || !strings.Contains(row, "Policy: 12 hours") || !strings.Contains(row, `data-saved="1"`) {
		t.Errorf("the overridden row: %s", row)
	}
	mustContain(t, "overridden row", row, `<span class="pv">12 hours</span>`)
	if !sectionOpen(page, "sla") || !advOpen(t, page, "sla") || !strings.Contains(page, `<span class="n">1</span> OVERRIDDEN`) {
		t.Error("the section and the Advanced list holding an override start open and say so")
	}
}

// A refused save puts the typed values back with their boxes ticked, the reason and the expiry, and marks the rows that differ from what is stored.
func TestPLQRefusedSaveKeepsWhatWasTypedAndMarksChangedRows(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev := e.dev["FRONTDESK-01"]
	e.mustPost("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"36"}, "o.schedule.interval_minutes": {"1"}, "f.schedule.interval_minutes": {"360"},
		"o.conditions.vpn_required": {"1"}, "reason": {"first"}}, 303)
	before := e.auditTotal()
	// stale_after 200 over the policy's unseen_after 168 is refused; the interval box is unticked; the VPN row is as stored.
	res, page := e.post("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {" 200 "}, "o.conditions.vpn_required": {"1"},
		"f.schedule.interval_minutes": {"999"}, "reason": {"  relax the alarm "}, "expires_at": {"2027-02-03T08:30"}}, false)
	if res.StatusCode != 400 || e.auditTotal() != before {
		t.Fatalf("refused save: %d, audit rows %d -> %d", res.StatusCode, before, e.auditTotal())
	}
	stale := rowHTML(t, page, "sla.stale_after_hours")
	if !rowTicked(stale) || rowValue(t, stale, "f.sla.stale_after_hours") != " 200 " || !strings.Contains(stale, ` data-changed="1"`) || !strings.Contains(stale, `<span class="tag">not saved</span>`) {
		t.Errorf("typed row: %s", stale)
	}
	iv := rowHTML(t, page, "schedule.interval_minutes")
	if rowTicked(iv) || !strings.Contains(iv, ` data-changed="1"`) || !strings.Contains(iv, `<span class="tag">will follow the policy</span>`) || !strings.Contains(iv, ` data-saved="1"`) {
		t.Errorf("unticked saved row: %s", iv)
	}
	if rowValue(t, iv, "f.schedule.interval_minutes") != "1440" {
		t.Errorf("an unticked row shows the policy's value again, not what was typed under it: %s", iv)
	}
	vpn := rowHTML(t, page, "conditions.vpn_required")
	if !rowTicked(vpn) || strings.Contains(vpn, "data-changed") {
		t.Errorf("a row posted as stored is not changed: %s", vpn)
	}
	if got := strings.Count(page, ` data-changed="1"`); got != 2 {
		t.Errorf("%d rows marked changed, want 2", got)
	}
	mustContain(t, "form", page, `<form class="polrows" id="ov-form" method="post"`, ` data-dirty="1"`, `name="reason" type="text" maxlength="200" autocomplete="off" value="relax the alarm"`, `value="2027-02-03T08:30"`)
	if !sectionOpen(page, "schedule") || !sectionOpen(page, "sla") || !sectionOpen(page, "conditions") {
		t.Error("the sections of changed and overridden rows are open")
	}
}

// The page of every role lists every setting.
func TestPLQRolesWithoutEditSeeTheSameListWithNoControls(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"read_only", "operator"} {
		e := newEnv(t)
		e.signInAs("u", role, nil)
		page := e.devPolicyPage("DR-OFFICE-PC")
		for _, gone := range []string{"ovbox", "ov-form", "savebar", `id="ov-clear"`, "override/clear", `<form class="polrows"`, "Change reason or expiry", `name="o.`, `name="f.`, "Discard", "Override</span>"} {
			if strings.Contains(page, gone) {
				t.Errorf("%s: the page has %q", role, gone)
			}
		}
		for _, s := range policySections {
			for _, f := range s.Fields {
				if !strings.Contains(rowHTML(t, page, f.Path), ">"+f.Label+" ") {
					t.Errorf("%s: no row for %s", role, f.Label)
				}
			}
		}
		if n := len(rowOpenAll.FindAllString(page, -1)); n != 64 {
			t.Errorf("%s: %d rows, want 64", role, n)
		}
		mustContain(t, role, page, "Setting or clearing an override needs the admin role.", "1 setting is overridden on this device.", `<div class="polrows">`, `class="ptools" hidden`)
		max := rowHTML(t, page, "sla.max_run_hours")
		mustContain(t, role+" overridden row", max, `<span class="pv">24 hours</span>`, "This device&#39;s override", "Policy: 12 hours", ` data-saved="1"`)
		win := rowHTML(t, page, "schedule.window")
		mustContain(t, role+" policy row", win, "From Summit Workstation", `<span class="pv">Mon-Fri/7-19;Sat/8-14</span>`)
		if strings.Contains(win, "Policy:") {
			t.Errorf("%s: a row that is not overridden repeats its value as the policy's", role)
		}
	}
}

// The default policy, the customer's policy and the override each show where a value comes from; the overridden row also says what the policy has.
func TestPLQEverySettingNamesWhereItComesFrom(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	page := e.devPolicyPage("DR-OFFICE-PC")
	fromPolicy, ticked := 0, 0
	for _, s := range policySections {
		for _, f := range s.Fields {
			row := rowHTML(t, page, f.Path)
			switch {
			case strings.Contains(row, `<span class="if-off">From Summit Workstation</span>`):
				fromPolicy++
			case strings.Contains(row, `<span class="if-off">From the default policy</span>`):
			default:
				t.Errorf("%s: no source in %s", f.Path, row)
			}
			if rowTicked(row) {
				ticked++
			}
		}
	}
	// the window comes from Summit's policy; the override sits over a value the default gives
	if fromPolicy != 1 || ticked != 1 {
		t.Errorf("rows from the customer policy %d, ticked %d: want 1 and 1", fromPolicy, ticked)
	}
	if r := rowHTML(t, page, "schedule.window"); !strings.Contains(r, `<span class="if-off">From Summit Workstation</span>`) || !strings.Contains(r, "Policy: Mon-Fri/7-19;Sat/8-14") {
		t.Errorf("window row: %s", r)
	}
	if r := rowHTML(t, page, "sla.stale_after_hours"); !strings.Contains(r, "From the default policy") || !strings.Contains(r, `<span class="pv">72 hours without a success</span>`) {
		t.Errorf("stale row: %s", r)
	}
	if r := rowHTML(t, page, "sla.max_run_hours"); !strings.Contains(r, "From the default policy") || !strings.Contains(r, "Policy: 12 hours") {
		t.Errorf("an overridden row names the layer beneath it: %s", r)
	}
}

func (e *env) overrideOf(dev string) *store.DeviceOverride {
	e.t.Helper()
	o, err := e.st.GetDeviceOverride(ctx2a, store.ScopeAll(), dev)
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

// One form is set, change, remove and clear: the ticked rows are the override. Each outcome writes exactly one audit row, or none.
func TestPLQPostsSetChangeRemoveAndClear(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev := e.dev["FRONTDESK-01"]
	url0 := "/ui/devices/" + dev + "/override"
	tab := "/devices/" + dev + "/policy"
	two := func(stale, interval string) url.Values {
		return url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {stale}, "o.schedule.interval_minutes": {"1"}, "f.schedule.interval_minutes": {interval}, "reason": {"two changes"}}
	}
	// nothing stored, nothing ticked: refused with the sentence, no audit row, nothing written
	before := e.auditTotal()
	res, body := e.post(url0, url.Values{"reason": {"x"}, "f.sla.stale_after_hours": {"36"}}, false)
	if res.StatusCode != 400 || !strings.Contains(body, "Nothing to save: press Override on a setting first.") || e.auditTotal() != before || e.overrideOf(dev) != nil {
		t.Fatalf("nothing stored, nothing ticked: %d, audit %d -> %d", res.StatusCode, before, e.auditTotal())
	}
	// set two
	res, _ = e.post(url0, two("36", "360"), false)
	if res.StatusCode != 303 || res.Header.Get("Location") != tab+"?saved=override" || e.auditTotal() != before+1 || len(e.auditRows("device.override_set", dev)) != 1 {
		t.Fatalf("set: %d %s, audit %d -> %d", res.StatusCode, res.Header.Get("Location"), before, e.auditTotal())
	}
	if o := e.overrideOf(dev); o == nil || !strings.Contains(string(o.Patch), `"stale_after_hours":36`) || !strings.Contains(string(o.Patch), `"interval_minutes":360`) {
		t.Fatalf("stored: %+v", o)
	}
	page := e.page(tab+"?saved=override", 200)
	if !rowTicked(rowHTML(t, page, "sla.stale_after_hours")) || !rowTicked(rowHTML(t, page, "schedule.interval_minutes")) || strings.Contains(page, ` data-changed`) || !strings.Contains(page, "2 settings are overridden on this device.") {
		t.Error("after the set, both rows start ticked and nothing is marked changed")
	}
	// change one of the two
	res, _ = e.post(url0, two("48", "360"), false)
	if res.StatusCode != 303 || e.auditTotal() != before+2 || len(e.auditRows("device.override_set", dev)) != 2 {
		t.Fatalf("change one: %d, audit %d", res.StatusCode, e.auditTotal())
	}
	if o := e.overrideOf(dev); !strings.Contains(string(o.Patch), `"stale_after_hours":48`) || !strings.Contains(string(o.Patch), `"interval_minutes":360`) {
		t.Fatalf("after the change: %s", o.Patch)
	}
	// the same again changes nothing: no audit row
	if res, _ = e.post(url0, two("48", "360"), false); res.StatusCode != 303 || e.auditTotal() != before+2 {
		t.Fatalf("the unchanged form: %d, audit %d", res.StatusCode, e.auditTotal())
	}
	// remove one of the two: the other stays, the box that is left out is gone from the override
	res, _ = e.post(url0, url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"48"}, "reason": {"just one"}}, false)
	if res.StatusCode != 303 || e.auditTotal() != before+3 {
		t.Fatalf("remove one: %d, audit %d", res.StatusCode, e.auditTotal())
	}
	if o := e.overrideOf(dev); strings.Contains(string(o.Patch), "interval_minutes") || !strings.Contains(string(o.Patch), `"stale_after_hours":48`) {
		t.Fatalf("after the removal: %s", o.Patch)
	}
	if page = e.page(tab, 200); rowTicked(rowHTML(t, page, "schedule.interval_minutes")) || !strings.Contains(page, "1 setting is overridden on this device.") {
		t.Error("the removed row is no longer ticked")
	}
	// clear by posting none: reason and expiry are not read, not even a malformed expiry
	res, _ = e.post(url0, url.Values{"reason": {""}, "expires_at": {"not a date"}, "f.sla.stale_after_hours": {"48"}}, false)
	if res.StatusCode != 303 || res.Header.Get("Location") != tab+"?saved=cleared" || e.overrideOf(dev) != nil {
		t.Fatalf("clear by posting none: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if e.auditTotal() != before+4 || len(e.auditRows("device.override_clear", dev)) != 1 {
		t.Fatalf("clearing writes exactly one audit row: %d -> %d", before, e.auditTotal())
	}
	mustContain(t, "after clear", e.page(tab+"?saved=cleared", 200), "Override cleared.", "No overrides: every value comes from the policy.")
	// and nothing is left to clear
	before = e.auditTotal()
	if res, body = e.post(url0, url.Values{"reason": {"x"}}, false); res.StatusCode != 400 || !strings.Contains(body, "Nothing to save") || e.auditTotal() != before {
		t.Fatalf("nothing stored again: %d", res.StatusCode)
	}
	// the small clear form stays what it was
	e.mustPost(url0, two("36", "360"), 303)
	before = e.auditTotal()
	if res, _ = e.post("/ui/devices/"+dev+"/override/clear", url.Values{}, false); res.StatusCode != 303 || e.auditTotal() != before+1 || e.overrideOf(dev) != nil {
		t.Fatalf("/override/clear: %d", res.StatusCode)
	}
}

// Review focus 1: a cross-field error from the store lands on a row that is not overridden. The row shows it, its section and
// its Advanced list are open, and the summary links to it.
func TestPLQCrossFieldErrorLandsOnARowThatIsNotOverridden(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev := e.dev["FRONTDESK-01"]
	// stale_after 200 hours over the policy's unseen_after 168
	res, page := e.post("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"200"}, "reason": {"x"}}, false)
	if res.StatusCode != 400 {
		t.Fatalf("stale_after 200 over unseen_after 168: %d", res.StatusCode)
	}
	row := rowHTML(t, page, "sla.unseen_after_hours")
	if rowTicked(row) || !strings.Contains(row, `<div class="err" id="pf-sla-unseen_after_hours-err">`) || !strings.Contains(row, "prow invalid") {
		t.Errorf("the row that is not overridden shows the error: %s", row)
	}
	mustContain(t, "summary", page, `<a href="#row-pf-sla-unseen_after_hours">Unseen after</a>`, "Fix 1 problem")
	if !sectionOpen(page, "sla") || !strings.Contains(page, `1 ERROR</span>`) {
		t.Error("the section of the row is open and counts the error")
	}
	// the same on an advanced row: the longest first run may not be below the longest normal run
	res, page = e.post("/ui/devices/"+dev+"/override", url.Values{"o.sla.max_run_hours": {"1"}, "f.sla.max_run_hours": {"500"}, "reason": {"x"}}, false)
	if res.StatusCode != 400 {
		t.Fatalf("max_run 500 over initial_max_run 168: %d", res.StatusCode)
	}
	row = rowHTML(t, page, "sla.initial_max_run_hours")
	if rowTicked(row) || !strings.Contains(row, `class="err"`) || !advOpen(t, page, "sla") || !sectionOpen(page, "sla") {
		t.Errorf("an error on an advanced row opens the Advanced list: %s", row)
	}
	mustContain(t, "summary", page, `<a href="#row-pf-sla-initial_max_run_hours">Longest first run</a>`)
	// the reason and the expiry are linked too
	_, page = e.post("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"80"}, "reason": {""}, "expires_at": {"yesterday"}}, false)
	mustContain(t, "summary", page, `<a href="#ov-reason">Reason</a>`, `<a href="#ov-exp">Expires</a>`, `id="ov-reason-err"`, `id="ov-exp-err"`)
}

// Review focus 3: an override that holds selection.path_flags (set through the API; the page has no control for it) is a row without a
// button, and saving another change keeps it.
func TestPLQPathFlagsHaveARowWithNoButtonAndSurviveASave(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev := e.dev["FRONTDESK-01"]
	admin, err := e.st.GetAdminByUsername(ctx2a, "ad")
	if err != nil {
		t.Fatal(err)
	}
	patch := `{"selection":{"roots":["C:\\Data"],"path_flags":{"C:\\Data":{"optional":true,"follow_symlinks":true}}},"sla":{"max_run_hours":30}}`
	if _, _, err := e.st.SetDeviceOverride(ctx2a, store.ScopeAll(), dev, store.OverrideInput{Patch: json.RawMessage(patch), Reason: "api"}, store.AuditActor{AdminID: admin.ID, Username: "ad", Method: "api"}); err != nil {
		t.Fatal(err)
	}
	page := e.devPolicyPage("FRONTDESK-01")
	row := rowHTML(t, page, pathFlagsKey)
	if strings.Contains(row, "ovbox") || strings.Contains(row, "<label") || strings.Contains(row, "Override") || !strings.Contains(row, ` data-saved="1"`) ||
		!strings.Contains(row, "Per-folder flags") || !strings.Contains(row, "This device&#39;s override") || !strings.Contains(row, "optional, follows symlinks") {
		t.Errorf("the path_flags row: %s", row)
	}
	// every leaf of the effective document belongs to exactly one row
	dev2, err := e.st.GetDeviceEffective(ctx2a, store.ScopeAll(), dev)
	if err != nil {
		t.Fatal(err)
	}
	secs, err := buildRows(dev2, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	owner := map[string]int{}
	for _, s := range secs {
		for _, r := range append(append([]PolDevRow{}, s.Rows...), s.Adv...) {
			owner[r.Path]++
		}
	}
	if len(owner) != 65 {
		t.Errorf("%d distinct rows, want the 64 catalogue settings and the per-folder flags", len(owner))
	}
	for _, f := range dev2.Fields {
		if f.Path == pathFlagsKey && f.Value == "{}" {
			continue
		}
		if owner[rowKey(f.Path)] != 1 {
			t.Errorf("%s is covered by %d rows", f.Path, owner[rowKey(f.Path)])
		}
	}
	// the banner counts the setting it holds, the flags included
	mustContain(t, "banner", page, "3 settings are overridden on this device.")
	// saving another change keeps the flags; the roots are ticked, so the flags still name a listed root
	e.mustPost("/ui/devices/"+dev+"/override", url.Values{"o.sla.max_run_hours": {"1"}, "f.sla.max_run_hours": {"40"}, "o.selection.roots": {"1"}, "f.selection.roots": {`C:\Data`}, "reason": {"keep"}}, 303)
	o := e.overrideOf(dev)
	if !strings.Contains(string(o.Patch), `"path_flags"`) || !strings.Contains(string(o.Patch), `"follow_symlinks":true`) || !strings.Contains(string(o.Patch), `"optional":true`) {
		t.Fatalf("the saved override lost the per-folder flags: %s", o.Patch)
	}
	if !strings.Contains(string(o.Patch), `"max_run_hours":40`) {
		t.Fatalf("the saved override: %s", o.Patch)
	}
	// without the roots the flags name a root that is no longer listed: the store refuses, the Explicit folders row says so
	res, page := e.post("/ui/devices/"+dev+"/override", url.Values{"o.sla.max_run_hours": {"1"}, "f.sla.max_run_hours": {"41"}, "reason": {"keep"}}, false)
	if res.StatusCode != 400 || !strings.Contains(rowHTML(t, page, "selection.roots"), `class="err"`) {
		t.Errorf("flags without their root: %d", res.StatusCode)
	}
	// clearing everything removes the flags with the rest
	e.mustPost("/ui/devices/"+dev+"/override/clear", url.Values{}, 303)
	if e.overrideOf(dev) != nil {
		t.Error("clear left an override")
	}
}

// Review focus 4: an expired override. The rows show the policy's values and are not ticked, the reason and the expiry start empty, and one button removes it.
func TestPLQExpiredOverrideShowsThePolicyAndOffersOneButton(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev := e.dev["FRONTDESK-01"]
	e.mustPost("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"36"}, "reason": {"was temporary"}, "expires_at": {"2027-01-05T17:00"}}, 303)
	if err := e.st.Write(ctx2a, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE device_policy_overrides SET expires_at = ? WHERE device_id = ? AND cleared_at IS NULL`, e.now.Add(-time.Hour).UnixMilli(), dev)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	page := e.devPolicyPage("FRONTDESK-01")
	mustContain(t, "expired", page, "This override has expired and no longer applies.", "It held: Stale after.", "Remove the expired override", `id="ov-clear"`)
	for _, bad := range []string{`data-act="openbar"`, "Change reason or expiry", "Clear all overrides", `data-saved="1"`, `data-dirty`} {
		if strings.Contains(page, bad) {
			t.Errorf("an expired override page has %q", bad)
		}
	}
	if len(rowTick.FindAllString(page, -1)) != 0 {
		t.Error("a row is ticked for an override that no longer applies")
	}
	row := rowHTML(t, page, "sla.stale_after_hours")
	if rowValue(t, row, "f.sla.stale_after_hours") != "72" || !strings.Contains(row, "From the default policy") {
		t.Errorf("an expired override's row shows the policy's value: %s", row)
	}
	mustContain(t, "form", page, `name="reason" type="text" maxlength="200" autocomplete="off" value=""`, `name="expires_at" type="datetime-local" value=""`)
	// the button posts to the clear route and removes it, with one audit row naming it expired
	before := e.auditTotal()
	if res, _ := e.post("/ui/devices/"+dev+"/override/clear", url.Values{}, false); res.StatusCode != 303 || e.overrideOf(dev) != nil || e.auditTotal() != before+1 {
		t.Fatalf("removing the expired override: %d", res.StatusCode)
	}
	if rows := e.auditRows("device.override_clear", dev); len(rows) != 1 || !strings.Contains(string(rows[0].Details), `"expired":true`) {
		t.Errorf("audit: %+v", rows)
	}
	// the same through the one form with nothing ticked
	e.mustPost("/ui/devices/"+dev+"/override", url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"36"}, "reason": {"again"}, "expires_at": {"2027-01-05T17:00"}}, 303)
	_ = e.st.Write(ctx2a, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE device_policy_overrides SET expires_at = ? WHERE device_id = ? AND cleared_at IS NULL`, e.now.Add(-time.Hour).UnixMilli(), dev)
		return err
	})
	if res, _ := e.post("/ui/devices/"+dev+"/override", url.Values{"reason": {""}}, false); res.StatusCode != 303 || e.overrideOf(dev) != nil {
		t.Fatalf("posting none over an expired override: %d", res.StatusCode)
	}
}

// The schedule type decides which of Interval and Fixed times is dimmed, from the mode in force: the policy's, or the override's when it is ticked.
func TestPLQUnusedIntervalAndFixedTimes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev := e.dev["FRONTDESK-01"]
	dim := func(page, path string) (bool, string) {
		row := rowHTML(t, page, path)
		return strings.HasPrefix(row, `<div class="prow off`) || strings.Contains(row[:strings.Index(row, ">")], " off"), row
	}
	check := func(name, page string, intervalOff, fixedOff bool) {
		t.Helper()
		if off, row := dim(page, "schedule.interval_minutes"); off != intervalOff || (off && !strings.Contains(row, `<span class="unused">Not used with fixed times</span>`)) || (!off && !strings.Contains(row, `<span class="unused" hidden></span>`)) {
			t.Errorf("%s: interval row dimmed=%v: %s", name, off, row)
		}
		if off, row := dim(page, "schedule.fixed_times"); off != fixedOff || (off && !strings.Contains(row, `<span class="unused">Not used in interval mode</span>`)) || (!off && !strings.Contains(row, `<span class="unused" hidden></span>`)) {
			t.Errorf("%s: fixed times row dimmed=%v: %s", name, off, row)
		}
	}
	// the default policy is interval mode
	check("interval policy", e.devPolicyPage("FRONTDESK-01"), false, true)
	// the policy says fixed times: the interval is dimmed
	fixed := e.newTemplate("Fixed times", map[string]string{"schedule": `{"mode":"fixed","fixed_times":["21:00"]}`})
	e.assignThroughUI(e.customerID("Summit Eye Care"), fixed.ID)
	check("fixed policy", e.devPolicyPage("DR-OFFICE-PC"), true, false)
	// the override changes the mode in force, ticked, both ways
	e.mustPost("/ui/devices/"+dev+"/override", url.Values{"o.schedule.mode": {"1"}, "f.schedule.mode": {"fixed"}, "o.schedule.fixed_times": {"1"}, "f.schedule.fixed_times": {"07:30"}, "reason": {"fixed"}}, 303)
	check("overridden to fixed", e.devPolicyPage("FRONTDESK-01"), true, false)
	// a refused save keeps the mode that was typed
	_, page := e.post("/ui/devices/"+dev+"/override", url.Values{"o.schedule.mode": {"1"}, "f.schedule.mode": {"interval"}, "o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"200"}, "reason": {"x"}}, false)
	check("typed interval", page, false, true)
	if strings.Contains(page, `id="pf-schedule-mode"`) && !strings.Contains(page, `<option value="interval" selected>`) {
		t.Error("the typed schedule type is not selected after the refused save")
	}
}

// Enrollment token wording: the read-only row of an override the token wrote says so.
func TestPLQTokenOverrideWordingOnTheRow(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ro", "read_only", nil)
	dev := e.dev["FRONTDESK-01"]
	if err := e.st.Write(ctx2a, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO device_policy_overrides (id, device_id, patch, reason, created_at, updated_at)
			VALUES ('01J9Y4K3A0B1C2D3E4F5G6H7B1', ?, '{"sla":{"stale_after_hours":36}}', 'Enrollment token policy: Slow first backup', 1700000000000, 1700000000000)`, dev)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	row := rowHTML(t, e.devPolicyPage("FRONTDESK-01"), "sla.stale_after_hours")
	mustContain(t, "token row", row, "This device&#39;s override (from the enrollment token)", "Policy: 72 hours without a success", `<span class="pv">36 hours without a success</span>`)
}

// A document that does not decode is an alarm, not an empty list.
func TestPLQUndecodableDocumentIsAnErrorNotAnEmptyList(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev, err := e.st.GetDeviceEffective(ctx2a, store.ScopeAll(), e.dev["FRONTDESK-01"])
	if err != nil {
		t.Fatal(err)
	}
	for _, canEdit := range []bool{true, false} {
		good := dev
		if _, err := buildRows(good, nil, canEdit); err != nil {
			t.Fatalf("the unbroken document: %v", err)
		}
		for name, beneath := range map[string]string{"garbage": "not json", "empty": "", "null": "null", "array": "[1]"} {
			bad := dev
			bad.Beneath = json.RawMessage(beneath)
			if rows, err := buildRows(bad, nil, canEdit); err == nil || rows != nil {
				t.Errorf("canEdit=%v, beneath %s: %v, %d sections (want an error and none)", canEdit, name, err, len(rows))
			}
		}
	}
}

// The customer's Policy tab and the policy editor do not show the device rows.
func TestPLQCustomerTabAndEditorAreNotTheDeviceRows(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	tab := e.page("/customers/"+e.customerID("Summit Eye Care")+"/policy", 200)
	mustContain(t, "customer tab", tab, `class="effgrp"`, "not from the default")
	_, summit := e.policyIDs()
	for name, page := range map[string]string{"customer tab": tab, "editor": e.page("/policies/"+summit.ID, 200)} {
		for _, bad := range []string{"ovbox", `class="prow`, "savebar", "policy.js"} {
			if strings.Contains(page, bad) {
				t.Errorf("%s has %q", name, bad)
			}
		}
	}
}

// ---- PL-Q fix round 1 ----

// flagsPatch is an override holding per-folder flags (set through the API) and, optionally, a row's setting.
func flagsPatch(withRow bool) string {
	if withRow {
		return `{"selection":{"path_flags":{"C:\\Data":{"optional":true}}},"sla":{"max_run_hours":30}}`
	}
	return `{"selection":{"path_flags":{"C:\\Data":{"optional":true}}}}`
}

// flagsDevice gives FRONTDESK-01 a customer policy that lists the root, so the flags stay valid with no roots row ticked.
func (e *env) flagsDevice(t *testing.T) (dev string, setFlags func(withRow bool)) {
	t.Helper()
	pol := e.newTemplate("Roots", map[string]string{"selection": `{"roots":["C:\\Data"]}`})
	e.assignThroughUI(e.customerID("Summit Eye Care"), pol.ID)
	dev = e.dev["FRONTDESK-01"]
	admin, err := e.st.GetAdminByUsername(ctx2a, "ad")
	if err != nil {
		t.Fatal(err)
	}
	return dev, func(withRow bool) {
		t.Helper()
		if _, _, err := e.st.SetDeviceOverride(ctx2a, store.ScopeAll(), dev, store.OverrideInput{Patch: json.RawMessage(flagsPatch(withRow)), Reason: "api"}, store.AuditActor{AdminID: admin.ID, Username: "ad", Method: "api"}); err != nil {
			t.Fatal(err)
		}
	}
}

// Fix 1, item 1: per-folder flags are part of the override the page keeps. Nothing ticked saves a flags-only override
// (with a reason, like any save); only clear_all=1 with nothing ticked, or the Clear all form, removes the flags.
func TestPLQFlagsOnlyOverrideIsSavedNotClearedWhenNothingIsTicked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev, setFlags := e.flagsDevice(t)
	post := "/ui/devices/" + dev + "/override"
	setFlags(false)
	page := e.devPolicyPage("FRONTDESK-01")
	mustContain(t, "form", page, `<input type="hidden" name="clear_all" id="ov-clear-all" value="">`, ` data-flags="1"`, `id="ov-what"`, `tabindex="-1"`)
	if strings.Index(page, `name="clear_all"`) < strings.Index(page, `<form class="polrows"`) || strings.Index(page, `name="clear_all"`) > strings.Index(page, `class="savebar"`) {
		t.Error("clear_all is not inside the override form")
	}
	// a) the reason and the expiry change; nothing is ticked: the flags stay
	before := e.auditTotal()
	res, _ := e.post(post, url.Values{"reason": {"new reason"}, "expires_at": {"2027-03-01T09:00"}}, false)
	o := e.overrideOf(dev)
	if res.StatusCode != 303 || res.Header.Get("Location") != "/devices/"+dev+"/policy?saved=override" || o == nil || o.Reason != "new reason" || o.ExpiresAt == nil || !strings.Contains(string(o.Patch), "path_flags") {
		t.Fatalf("flags-only save: %d %+v", res.StatusCode, o)
	}
	if len(e.auditRows("device.override_clear", dev)) != 0 || e.auditTotal() != before+1 {
		t.Fatalf("a flags-only save writes one set row and no clear row: %d -> %d", before, e.auditTotal())
	}
	// b) a flags-only save needs its reason
	res, body := e.post(post, url.Values{"reason": {""}}, false)
	if res.StatusCode != 400 || !strings.Contains(body, "Say why this device differs") || e.overrideOf(dev) == nil {
		t.Fatalf("flags-only without a reason: %d", res.StatusCode)
	}
	// c) flags + a row that is unticked: the row goes, the flags stay
	setFlags(true)
	if res, _ = e.post(post, url.Values{"reason": {"just flags"}}, false); res.StatusCode != 303 {
		t.Fatalf("flags + unticked row: %d", res.StatusCode)
	}
	if o = e.overrideOf(dev); o == nil || strings.Contains(string(o.Patch), "max_run_hours") || !strings.Contains(string(o.Patch), "path_flags") {
		t.Fatalf("unticking the row next to the flags: %+v", o)
	}
	// d) flags + Clear all + Save: everything goes, with one clear row
	setFlags(true)
	before = e.auditTotal()
	if res, _ = e.post(post, url.Values{"clear_all": {"1"}, "reason": {""}}, false); res.StatusCode != 303 || res.Header.Get("Location") != "/devices/"+dev+"/policy?saved=cleared" || e.overrideOf(dev) != nil {
		t.Fatalf("clear_all=1 with nothing ticked: %d", res.StatusCode)
	}
	if len(e.auditRows("device.override_clear", dev)) != 1 || e.auditTotal() != before+1 {
		t.Fatalf("one clear row: %d -> %d", before, e.auditTotal())
	}
	// e) clear_all=1 beside a ticked row is ignored: the save goes ahead, flags kept
	setFlags(true)
	if res, _ = e.post(post, url.Values{"clear_all": {"1"}, "o.sla.max_run_hours": {"1"}, "f.sla.max_run_hours": {"40"}, "reason": {"keep"}}, false); res.StatusCode != 303 {
		t.Fatalf("clear_all with a ticked row: %d", res.StatusCode)
	}
	if o = e.overrideOf(dev); o == nil || !strings.Contains(string(o.Patch), `"max_run_hours":40`) || !strings.Contains(string(o.Patch), "path_flags") {
		t.Fatalf("clear_all beside a ticked row must be ignored: %+v", o)
	}
	// f) flags only, the Clear all form: posts to /override/clear as before
	setFlags(false)
	before = e.auditTotal()
	if res, _ = e.post("/ui/devices/"+dev+"/override/clear", url.Values{}, false); res.StatusCode != 303 || e.overrideOf(dev) != nil || e.auditTotal() != before+1 {
		t.Fatalf("/override/clear on a flags-only override: %d", res.StatusCode)
	}
	// no flags stored: nothing ticked still clears, and the page says no data-flags
	e.mustPost(post, url.Values{"o.sla.stale_after_hours": {"1"}, "f.sla.stale_after_hours": {"36"}, "reason": {"x"}}, 303)
	if strings.Contains(e.devPolicyPage("FRONTDESK-01"), "data-flags") {
		t.Error("data-flags on an override without flags")
	}
	if res, _ = e.post(post, url.Values{"reason": {""}}, false); res.StatusCode != 303 || e.overrideOf(dev) != nil {
		t.Fatalf("nothing ticked, no flags: %d", res.StatusCode)
	}
}

// Fix 1, item 9: a read-only row of a setting overridden to null (Include in the digest = Inherit) is counted in the banner and is marked on its row.
func TestPLQReadOnlyRowOfAnOverrideToNullIsMarked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev := e.dev["FRONTDESK-01"]
	e.mustPost("/ui/devices/"+dev+"/override", url.Values{"o.notification_overrides.digest_include": {"1"}, "f.notification_overrides.digest_include": {"inherit"}, "reason": {"null"}}, 303)
	e.signInAs("ro", "read_only", nil)
	page := e.devPolicyPage("FRONTDESK-01")
	row := rowHTML(t, page, "notification_overrides.digest_include")
	mustContain(t, "row", row, ` data-saved="1"`, "This device&#39;s override", "Policy: Inherit")
	mustContain(t, "banner and chip", page, "1 setting is overridden on this device.", `<span class="n">1</span> OVERRIDDEN`)
}

// Fix 1, item 13: the retention control names an error only when there is one; item 8's markup is in the CSS test.
func TestPLQRetentionDescribedByOnlyWithAnError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	page := e.devPolicyPage("FRONTDESK-01")
	if strings.Contains(rowHTML(t, page, "retention"), "aria-describedby") {
		t.Error("retention names an error element that does not exist")
	}
	_, bad := e.post("/ui/devices/"+e.dev["FRONTDESK-01"]+"/override", url.Values{"o.retention": {"1"}, "f.retention.mode": {"preset"}, "f.retention.preset": {"30_days"}, "f.retention.keep_within": {""}, "reason": {"x"}}, false)
	row := rowHTML(t, bad, "retention")
	if !strings.Contains(row, `aria-invalid="true" aria-describedby="pf-retention-err"`) || !strings.Contains(row, `id="pf-retention-err"`) {
		t.Errorf("retention with an error: %s", row)
	}
}

// Fix 1, item 5, on the page: the policy has custom retention rules, the override swaps them for a preset; the row says what it goes back to.
func TestPLQRetentionRowNamesThePolicyBeneathAPresetOverride(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	pol := e.newTemplate("Custom keep", map[string]string{"retention": `{"rules":{"keep_daily":10},"keep_within":"7d"}`})
	e.assignThroughUI(e.customerID("Summit Eye Care"), pol.ID)
	admin, err := e.st.GetAdminByUsername(ctx2a, "ad")
	if err != nil {
		t.Fatal(err)
	}
	dev := e.dev["FRONTDESK-01"]
	if _, _, err := e.st.SetDeviceOverride(ctx2a, store.ScopeAll(), dev, store.OverrideInput{Patch: json.RawMessage(`{"retention":{"preset":"30_days","rules":null,"keep_within":"14d"}}`), Reason: "preset"}, store.AuditActor{AdminID: admin.ID, Username: "ad", Method: "api"}); err != nil {
		t.Fatal(err)
	}
	row := rowHTML(t, e.devPolicyPage("FRONTDESK-01"), "retention")
	mustContain(t, "row", row, `<span class="if-off">From Custom keep</span>`, "Policy: 10 daily, keep within 7d", `<span class="pv">10 daily, keep within 7d</span>`)
}
