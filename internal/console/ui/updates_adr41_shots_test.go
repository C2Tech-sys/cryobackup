package ui

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// ADR 0041: screenshots of the Releases page with a rollout open, the device page's Agent updates
// block and the policy editor's update window (also over a default window), in both themes, at phone and desktop width, from the
// fixture update world. Not a gate: it runs only when CRYO_SHOTS names a directory to write into.
//
//	CRYO_SHOTS=<dir> go test ./internal/console/ui/ -run TestADR41_Screenshots
func TestADR41_Screenshots(t *testing.T) {
	dir := os.Getenv("CRYO_SHOTS")
	if dir == "" {
		t.Skip("CRYO_SHOTS names no directory: the screenshots are for review, not a gate")
	}
	e, _ := updatesEnv(t, nil, nil)
	e.login()
	def, summit := e.policyIDs()
	shots := []struct{ name, path, js string }{
		{"releases_rollout", "/releases?rollout=1.5.0", ""},
		{"releases_withdraw_confirm", "/releases", `document.querySelectorAll('details.act-confirm')[1].open=true;`},
		{"device_agent_updates_rolled_back", "/devices/" + e.dev["TECH-BENCH-07"] + "/settings", `document.getElementById('agent-updates').scrollIntoView();`},
		{"device_agent_updates_failed", "/devices/" + e.dev["FRONTDESK-01"] + "/settings", `document.getElementById('agent-updates').scrollIntoView();`},
		{"device_agent_updates_held", "/devices/" + e.dev["KIOSK-WAIT-01"] + "/settings", `document.getElementById('agent-updates').scrollIntoView();`},
		{"policy_update_window", "/policies/" + def.ID, `document.getElementById('pf-schedule-update_window').scrollIntoView({block:'center'});`},
	}
	// Last: the default policy sets a window, so a customer policy's editor withholds Any time.
	floor := func() {
		f := e.editorForm(def.ID)
		f.Set("f.schedule.update_window.mode", "daily")
		f.Set("f.schedule.update_window.start", "01:00")
		f.Set("f.schedule.update_window.end", "03:00")
		res, review := e.post("/ui/policies/"+def.ID+"/impact", f, false)
		if res.StatusCode != 200 {
			t.Fatalf("default window preview: %d", res.StatusCode)
		}
		if res, _ = e.post("/ui/policies/"+def.ID, hiddenOfPage(review), false); res.StatusCode != 303 {
			t.Fatalf("default window save: %d", res.StatusCode)
		}
	}
	shots = append(shots, struct{ name, path, js string }{"policy_update_window_floor", "/policies/" + summit.ID, `document.getElementById('pf-schedule-update_window').scrollIntoView({block:'center'});`})
	for i, s := range shots {
		if i == len(shots)-1 {
			floor()
		}
		for _, theme := range []string{"light", "dark"} {
			for _, w := range []int{390, 1360} {
				h := 2400
				if w < 1000 {
					h = 3600
				}
				e.screenshot(t, s.path, theme, w, h, filepath.Join(dir, s.name+"_"+theme+"_"+strconv.Itoa(w)+".png"), s.js)
			}
		}
	}
}
