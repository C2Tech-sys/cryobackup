package ui

import (
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// The policy editor's update window: Any time or Daily from HH:MM to HH:MM, judged by
// internal/policy, saved through the preview and confirm, shown back, and removed by Any time,
// at each level: the default policy, a customer policy and a device override.
func TestPolicyEditorUpdateWindowRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("uw-ad", "admin", nil)
	def, summit := e.policyIDs()
	editor := e.page("/policies/"+summit.ID, 200)
	mustContain(t, "editor", editor, "Update window", `name="f.schedule.update_window.mode" value="any" checked>`, "Daily", "(24-hour HH:MM)")

	post := func(id string, form url.Values) (int, string) {
		t.Helper()
		res, review := e.post("/ui/policies/"+id+"/impact", form, false)
		return res.StatusCode, review
	}
	save := func(id string, form url.Values) string {
		t.Helper()
		code, review := post(id, form)
		if code != 200 {
			t.Fatalf("preview: %d %v", code, regexp.MustCompile(`(?s)<ul class="errlist">.*?</ul>`).FindAllString(review, -1))
		}
		res, _ := e.post("/ui/policies/"+id, hiddenOfPage(review), false)
		if res.StatusCode != 303 {
			t.Fatalf("confirm: %d", res.StatusCode)
		}
		cur, err := e.st.GetPolicy(ctx2a, store.ScopeAll(), id)
		if err != nil {
			t.Fatal(err)
		}
		return string(cur.Sections["schedule"])
	}
	daily := func(id, start, end string) url.Values {
		f := e.editorForm(id)
		f.Set("f.schedule.update_window.mode", "daily")
		f.Set("f.schedule.update_window.start", start)
		f.Set("f.schedule.update_window.end", end)
		return f
	}
	anyTime := func(id string) url.Values {
		f := e.editorForm(id)
		f.Set("f.schedule.update_window.mode", "any")
		return f
	}

	// A customer policy (sparse) takes a window and shows it back.
	_, review := post(summit.ID, daily(summit.ID, "22:00", "05:00"))
	mustContain(t, "review", review, "Update window")
	if sched := save(summit.ID, daily(summit.ID, "22:00", "05:00")); !strings.Contains(sched, `"update_window":{"end":"05:00","start":"22:00"}`) {
		t.Fatalf("saved schedule %s", sched)
	}
	editor = e.page("/policies/"+summit.ID, 200)
	mustContain(t, "saved editor", editor, `value="daily" checked`, `value="22:00"`, `value="05:00"`)

	// Invalid times are internal/policy's own words, on the control, and nothing is saved.
	for _, bad := range []struct{ start, end, want string }{{"25:00", "05:00", "HH:MM"}, {"9:00", "17:00", "HH:MM"}, {"10:00", "10:00", "differ from start"}, {"", "05:00", "HH:MM"}} {
		code, body := post(summit.ID, daily(summit.ID, bad.start, bad.end))
		if code != 400 || !strings.Contains(body, bad.want) || !strings.Contains(body, `id="pf-schedule-update_window-err"`) {
			t.Errorf("%s-%s: %d, want 400 naming %q on the control", bad.start, bad.end, code, bad.want)
		}
	}

	// A device override can say Any time over the customer's window: a null in the patch
	// removes the key, so the device's effective policy has no window.
	dev := e.dev["DR-OFFICE-PC"]
	res, _ := e.post("/ui/devices/"+dev+"/override", url.Values{"o.schedule.update_window": {"1"}, "f.schedule.update_window.mode": {"any"}, "reason": {"updates at any time"}}, false)
	if res.StatusCode != 303 {
		t.Fatalf("override: %d", res.StatusCode)
	}
	ov, err := e.st.GetDeviceOverride(ctx2a, store.ScopeAll(), dev)
	if err != nil || ov == nil || !strings.Contains(string(ov.Patch), `"update_window":null`) {
		t.Fatalf("override patch: %v %+v", err, ov)
	}
	eff, _, _, err := e.st.EffectivePolicyFor(ctx2a, store.ScopeAll(), dev)
	if err != nil || eff.Schedule.UpdateWindow != nil {
		t.Fatalf("an override to Any time leaves no window: %v %+v", err, eff.Schedule.UpdateWindow)
	}
	row := rowHTML(t, e.page("/devices/"+dev+"/policy", 200), "schedule.update_window")
	mustContain(t, "override row", row, ` data-saved="1"`, `name="o.schedule.update_window" value="1" checked`, `value="any" checked`,
		"From Summit Workstation", "Policy: Daily from 22:00 to 05:00 (device local time)")
	e.signInAs("uw-ro", "read_only", nil)
	row = rowHTML(t, e.page("/devices/"+dev+"/policy", 200), "schedule.update_window")
	mustContain(t, "read-only override row", row, `<span class="pv">Any time</span>`, "This device&#39;s override", "Policy: Daily from 22:00 to 05:00 (device local time)")
	e.signInAs("uw-ad2", "admin", nil)

	// The default policy (complete) takes a window too. Over it, a customer policy cannot say
	// Any time: a null there is stripped and means "follow the default". The editor does not
	// offer it, says why, and refuses a posted Any time on the control.
	if sched := save(def.ID, daily(def.ID, "01:00", "03:00")); !strings.Contains(sched, `"update_window":{"end":"03:00","start":"01:00"}`) {
		t.Fatalf("default schedule %s", sched)
	}
	floor := "The default policy sets Daily from 01:00 to 03:00 (device local time). A template or customer policy can change that window but not remove it."
	editor = e.page("/policies/"+summit.ID, 200)
	mustContain(t, "customer editor over a default window", editor, `value="any" disabled aria-describedby="pf-schedule-update_window-floor"`, "not available here", floor)
	mustContain(t, "new policy over a default window", e.page("/policies/new", 200), "not available here", floor)
	if strings.Contains(e.page("/policies/"+def.ID, 200), "not available here") {
		t.Error("the default policy itself always offers Any time")
	}
	code, body := post(summit.ID, anyTime(summit.ID))
	if code != 400 || !strings.Contains(body, "Choose Daily: "+floor) || !strings.Contains(body, `id="pf-schedule-update_window-err"`) {
		t.Fatalf("Any time over a default window: %d, want 400 on the control", code)
	}
	if cur, _ := e.st.GetPolicy(ctx2a, store.ScopeAll(), summit.ID); !strings.Contains(string(cur.Sections["schedule"]), "22:00") {
		t.Fatalf("a refused save changed the policy: %s", cur.Sections["schedule"])
	}

	// Any time on the default removes its window; then the customer policy can say it too.
	if sched := save(def.ID, anyTime(def.ID)); strings.Contains(sched, "update_window") {
		t.Fatalf("Any time kept a window on the default: %s", sched)
	}
	if strings.Contains(e.page("/policies/"+summit.ID, 200), "not available here") {
		t.Error("Any time is withheld with no window on the default")
	}
	if sched := save(summit.ID, anyTime(summit.ID)); strings.Contains(sched, "update_window") {
		t.Fatalf("Any time kept a window: %s", sched)
	}
}

// The words of an update window, in the device rows and the change lists.
func TestUpdateWindowWords(t *testing.T) {
	t.Parallel()
	if got := updateWindowWords(nil); got != "Any time" {
		t.Errorf("nil: %q", got)
	}
	if got := updateWindowWords(map[string]any{"start": "22:00", "end": "05:00"}); got != "Daily from 22:00 to 05:00 (device local time)" {
		t.Errorf("window: %q", got)
	}
	if got := fmtValue("schedule.update_window", `null`); got != "Any time" {
		t.Errorf("null override: %q", got)
	}
	if got := labelOf("schedule.update_window.start"); got != "Update window start" {
		t.Errorf("label %q", got)
	}
	v := url.Values{}
	fillField(v, fieldByPath["schedule.update_window"], map[string]any{"schedule": map[string]any{"update_window": map[string]any{"start": "01:00", "end": "03:00"}}})
	if v.Get("f.schedule.update_window.mode") != "daily" || v.Get("f.schedule.update_window.start") != "01:00" {
		t.Errorf("fill %v", v)
	}
	if val, msg := parseField(fieldByPath["schedule.update_window"], url.Values{"f.schedule.update_window.mode": {"weekly"}}, false); val != nil || msg == "" {
		t.Errorf("unknown mode: %v %q", val, msg)
	}
}
