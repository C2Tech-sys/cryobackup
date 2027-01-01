package ui

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// No agent acts on the start conditions yet (scheduler.Plan), so no page may offer one; what is stored is kept.
func TestConditionsAreNotOfferedButKept(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	tpl := e.newTemplate("Laptops", map[string]string{"conditions": `{"battery_floor_pct":55}`})

	for name, page := range map[string]string{"editor": e.page("/policies/"+tpl.ID, 200), "device": e.devPolicyPage("FRONTDESK-01")} {
		for _, gone := range []string{"Start conditions", "conditions.", "Battery floor", "Metered connections"} {
			if strings.Contains(page, gone) {
				t.Errorf("%s: the page still has %q", name, gone)
			}
		}
	}

	// a save of another setting keeps the stored value
	form := e.editorForm(tpl.ID)
	form.Set("f.sla.stale_after_hours", "49")
	res, review := e.post("/ui/policies/"+tpl.ID+"/impact", form, false)
	if res.StatusCode != 200 {
		t.Fatalf("impact: %d", res.StatusCode)
	}
	if strings.Contains(review, "Battery floor") {
		t.Error("the review reports a change of a condition nobody changed")
	}
	conf := hiddenOfPage(review)
	e.mustPost("/ui/policies/"+tpl.ID, conf, 303)
	rec, err := e.st.GetPolicy(ctx2a, store.ScopeAll(), tpl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rec.Sections["conditions"]), "55") || !strings.Contains(string(rec.Sections["sla"]), "49") {
		t.Fatalf("stored after the save: conditions %s, sla %s", rec.Sections["conditions"], rec.Sections["sla"])
	}
}

// An override made before the controls went is shown without a button, survives a save and goes with Clear all.
func TestStoredConditionOverrideIsShownKeptAndCleared(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.signInAs("ad", "admin", nil)
	dev := e.dev["FRONTDESK-01"]
	admin, err := e.st.GetAdminByUsername(ctx2a, "ad")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.SetDeviceOverride(ctx2a, store.ScopeAll(), dev, store.OverrideInput{Patch: json.RawMessage(`{"conditions":{"battery_floor_pct":55}}`), Reason: "api"},
		store.AuditActor{AdminID: admin.ID, Username: "ad", Method: "api"}); err != nil {
		t.Fatal(err)
	}
	page := e.devPolicyPage("FRONTDESK-01")
	row := rowHTML(t, page, "conditions.battery_floor_pct")
	if strings.Contains(row, "ovbox") || !strings.Contains(row, "Battery floor (not used yet)") || !strings.Contains(row, "55") {
		t.Errorf("the stored condition: %s", row)
	}
	if strings.Contains(page, "conditions.metered") {
		t.Error("a condition the override does not hold is shown")
	}
	post := "/ui/devices/" + dev + "/override"
	e.mustPost(post, url.Values{"o.sla.max_run_hours": {"1"}, "f.sla.max_run_hours": {"40"}, "reason": {"keep"}}, 303)
	if o := e.overrideOf(dev); o == nil || !strings.Contains(string(o.Patch), `"battery_floor_pct":55`) || !strings.Contains(string(o.Patch), `"max_run_hours":40`) {
		t.Fatalf("the save dropped the condition: %+v", o)
	}
	e.mustPost(post, url.Values{"clear_all": {"1"}}, 303)
	if o := e.overrideOf(dev); o != nil {
		t.Fatalf("Clear all left %s", o.Patch)
	}
}
