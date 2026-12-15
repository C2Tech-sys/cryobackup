package ui

import (
	"encoding/json"
	"testing"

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
		{"presets", "selection.presets", `{"selection":{"presets":["` + policy.PresetAllUserProfiles + `"]}}`, "All user profiles"},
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
	if n != 63 {
		t.Errorf("the catalogue has %d units, the plan counts 63", n)
	}
}
