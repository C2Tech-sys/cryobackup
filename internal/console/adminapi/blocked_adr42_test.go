package adminapi

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0042: the device row, detail, state and alarm answers carry the reason agent_blocked and the
// value, and the explain line says why.
func TestAdminAPIShowsBlockedBackups(t *testing.T) {
	e := newEnv(t)
	s := e.login("admin", "pw-for-tests-1")
	get := func(path string, into any) {
		t.Helper()
		res, b := e.req("GET", path, s, nil)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, res.StatusCode, b)
		}
		if err := json.Unmarshal(b, into); err != nil {
			t.Fatal(err)
		}
	}
	beat := func(v string) {
		t.Helper()
		if err := e.st.AgentUpsertPresence(context.Background(), e.held.ID, store.Presence{ReceivedAt: e.clk.Now(), ServiceState: "idle", BackupsBlocked: v}); err != nil {
			t.Fatal(err)
		}
	}
	type row struct {
		State          string `json:"state"`
		Reason         string `json:"reason"`
		BackupsBlocked string `json:"backups_blocked"`
	}
	beat("state_dir")

	var d row
	get("/api/v1/devices/"+e.held.ID, &d)
	if d.State != "FAILED" || d.Reason != "agent_blocked" || d.BackupsBlocked != "state_dir" {
		t.Errorf("detail: %+v", d)
	}
	var st struct {
		row
		Explain []ExplainJSON `json:"explain"`
		Inputs  struct {
			BackupsBlocked string `json:"backups_blocked"`
		} `json:"inputs"`
	}
	get("/api/v1/devices/"+e.held.ID+"/state", &st)
	if st.State != "FAILED" || st.Reason != "agent_blocked" || st.Inputs.BackupsBlocked != "state_dir" {
		t.Errorf("state: %+v", st)
	}
	found := false
	for _, x := range st.Explain {
		found = found || x.State == "FAILED" && x.Text == state.BackupsBlockedWords("state_dir")
	}
	if !found {
		t.Errorf("explain does not say why: %+v", st.Explain)
	}
	var list struct {
		Devices []struct {
			ID string `json:"id"`
			row
		} `json:"devices"`
	}
	get("/api/v1/devices?limit=200", &list)
	found = false
	for _, x := range list.Devices {
		if x.ID == e.held.ID {
			found = x.BackupsBlocked == "state_dir" && x.Reason == "agent_blocked"
		} else if x.BackupsBlocked != "" {
			t.Errorf("another device carries a value: %+v", x)
		}
	}
	if !found {
		t.Error("the device list does not carry the value")
	}
	var alarms struct {
		Groups []struct {
			Alarms []struct {
				DeviceID string `json:"device_id"`
				row
			} `json:"alarms"`
		} `json:"groups"`
	}
	get("/api/v1/alarms", &alarms)
	found = false
	for _, g := range alarms.Groups {
		for _, a := range g.Alarms {
			found = found || a.DeviceID == e.held.ID && a.State == "FAILED" && a.Reason == "agent_blocked" && a.BackupsBlocked == "state_dir"
		}
	}
	if !found {
		t.Error("the alarms answer does not carry the reason and the value")
	}

	beat("")
	var after row
	get("/api/v1/devices/"+e.held.ID, &after)
	if after.Reason == "agent_blocked" || after.BackupsBlocked != "" {
		t.Errorf("cleared: %+v", after)
	}
}

// The state answer of a blocked device that never backed up does not say the grace is over: it may
// still be running.
func TestAdminAPIExplainsABlockedDeviceThatNeverBackedUp(t *testing.T) {
	e := newEnv(t)
	s := e.login("admin", "pw-for-tests-1")
	l, err := e.st.ListDevices(context.Background(), store.ScopeAll(), store.ListDevicesOptions{Search: "SCAN-STATION-1"})
	if err != nil || len(l.Items) != 1 {
		t.Fatal("fixture SCAN-STATION-1", err)
	}
	id := l.Items[0].ID
	if err := e.st.AgentUpsertPresence(context.Background(), id, store.Presence{ReceivedAt: e.clk.Now(), ServiceState: "idle", BackupsBlocked: "repo_key"}); err != nil {
		t.Fatal(err)
	}
	res, b := e.req("GET", "/api/v1/devices/"+id+"/state", s, nil)
	var st struct {
		State   string        `json:"state"`
		Reason  string        `json:"reason"`
		Explain []ExplainJSON `json:"explain"`
	}
	if res.StatusCode != 200 || json.Unmarshal(b, &st) != nil || st.State != "BLANK" || st.Reason != "agent_blocked" {
		t.Fatalf("%d %s", res.StatusCode, b)
	}
	const want = "No successful backup since enrollment, and every scheduled backup is held on the device."
	found := false
	for _, x := range st.Explain {
		found = found || x.State == "BLANK" && x.Text == want
	}
	if !found {
		t.Errorf("the BLANK line: %+v", st.Explain)
	}
}
