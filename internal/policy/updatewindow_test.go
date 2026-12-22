package policy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpdateWindowContains(t *testing.T) {
	day := func(h, m, s int) time.Time { return time.Date(2026, 12, 22, h, m, s, 0, time.UTC) }
	office := &UpdateWindow{Start: "09:00", End: "17:00"}
	night := &UpdateWindow{Start: "22:00", End: "05:00"}
	cases := []struct {
		name string
		w    *UpdateWindow
		at   time.Time
		want bool
	}{
		{"nil is any time: midnight", nil, day(0, 0, 0), true},
		{"nil is any time: noon", nil, day(12, 0, 0), true},
		{"nil is any time: 23:59:59", nil, day(23, 59, 59), true},

		{"normal: before", office, day(8, 59, 59), false},
		{"normal: start is inside", office, day(9, 0, 0), true},
		{"normal: middle", office, day(12, 30, 0), true},
		{"normal: last minute, seconds ignored", office, day(16, 59, 59), true},
		{"normal: end is outside", office, day(17, 0, 0), false},
		{"normal: night", office, day(23, 0, 0), false},

		{"overnight: before start", night, day(21, 59, 0), false},
		{"overnight: start", night, day(22, 0, 0), true},
		{"overnight: before midnight", night, day(23, 59, 59), true},
		{"overnight: midnight", night, day(0, 0, 0), true},
		{"overnight: early morning", night, day(4, 59, 0), true},
		{"overnight: end is outside", night, day(5, 0, 0), false},
		{"overnight: noon", night, day(12, 0, 0), false},

		{"whole day but a minute: 00:00", &UpdateWindow{Start: "00:00", End: "23:59"}, day(0, 0, 0), true},
		{"whole day but a minute: 23:59", &UpdateWindow{Start: "00:00", End: "23:59"}, day(23, 59, 0), false},
		{"one minute across midnight: 23:59", &UpdateWindow{Start: "23:59", End: "00:00"}, day(23, 59, 30), true},
		{"one minute across midnight: 00:00", &UpdateWindow{Start: "23:59", End: "00:00"}, day(0, 0, 0), false},
		{"one minute across midnight: 23:58", &UpdateWindow{Start: "23:59", End: "00:00"}, day(23, 58, 0), false},

		{"invalid start contains nothing", &UpdateWindow{Start: "9:00", End: "17:00"}, day(12, 0, 0), false},
		{"invalid end contains nothing", &UpdateWindow{Start: "09:00", End: "24:00"}, day(12, 0, 0), false},
		{"equal start and end contain nothing", &UpdateWindow{Start: "09:00", End: "09:00"}, day(9, 0, 0), false},
	}
	for _, c := range cases {
		if got := c.w.Contains(c.at); got != c.want {
			t.Errorf("%s: Contains(%s) = %v, want %v", c.name, c.at.Format("15:04:05"), got, c.want)
		}
		if got := (Schedule{UpdateWindow: c.w}).InUpdateWindow(c.at); got != c.want {
			t.Errorf("%s: InUpdateWindow = %v, want %v", c.name, got, c.want)
		}
	}
}

// The window reads the wall clock of the time it is given, so the caller
// passes device-local time: 23:00 in Chicago is inside 22:00-05:00 although
// it is 05:00 UTC.
func TestUpdateWindowUsesTheGivenZone(t *testing.T) {
	loc := chicago(t)
	night := &UpdateWindow{Start: "22:00", End: "05:00"}
	local := at(loc, 2026, time.December, 22, 23, 0)
	if !night.Contains(local) {
		t.Error("23:00 Chicago is outside 22:00-05:00")
	}
	if night.Contains(local.UTC()) {
		t.Error("05:00 UTC is inside 22:00-05:00")
	}
	// Across the fall-back hour (01:00-02:00 happens twice) both are inside.
	first := time.Date(2026, time.November, 1, 1, 30, 0, 0, loc)
	if !night.Contains(first) || !night.Contains(first.Add(time.Hour)) {
		t.Error("the repeated hour of the fall-back night is not inside the window")
	}
}

func TestUpdateWindowValidation(t *testing.T) {
	with := func(w *UpdateWindow) Policy {
		p := Default(ClassDesktop)
		p.Schedule.UpdateWindow = w
		return p
	}
	for _, w := range []*UpdateWindow{nil, {Start: "22:00", End: "05:00"}, {Start: "00:00", End: "23:59"}, {Start: "09:30", End: "10:00"}} {
		if err := with(w).Validate(); err != nil {
			t.Errorf("%+v: %v", w, err)
		}
	}
	cases := []struct {
		w          UpdateWindow
		path, want string
	}{
		{UpdateWindow{Start: "", End: "05:00"}, "schedule.update_window.start", "HH:MM"},
		{UpdateWindow{Start: "22:00", End: ""}, "schedule.update_window.end", "HH:MM"},
		{UpdateWindow{Start: "9:00", End: "17:00"}, "schedule.update_window.start", "HH:MM"},
		{UpdateWindow{Start: "24:00", End: "05:00"}, "schedule.update_window.start", "HH:MM"},
		{UpdateWindow{Start: "22:00", End: "05:60"}, "schedule.update_window.end", "HH:MM"},
		{UpdateWindow{Start: "22:00:00", End: "05:00"}, "schedule.update_window.start", "HH:MM"},
		{UpdateWindow{Start: "10:00", End: "10:00"}, "schedule.update_window.end", "differ from start"},
	}
	for _, c := range cases {
		w := c.w
		err := with(&w).Validate()
		if !hasProblem(err, c.path, c.want) {
			t.Errorf("%+v: %v; want a problem at %s containing %q", c.w, err, c.path, c.want)
		}
		if err := with(&w).ValidateWrite(); !hasProblem(err, c.path, c.want) {
			t.Errorf("%+v: ValidateWrite: %v", c.w, err)
		}
	}
}

// A policy without the window encodes byte for byte as it did before the
// field existed, so no stored policy, column or ETag changes. The literals
// were produced by Encode and ETag at commit c5b1ec6 (before the field), and
// the canonical form is the golden file committed before it.
func TestNoUpdateWindowEncodesAsBefore(t *testing.T) {
	const scheduleBefore = `{"mode":"interval","interval_minutes":1440,"window":"*/0-24","fixed_times":[],"jitter_minutes":30,"catchup":true,"run_on_wake":true,"startup_delay_s":120,"retries":{"max":3,"base_s":300,"cap_s":3600},"lock_wait_s":120,"max_runtime_hours":12,"skip_if_running":true}`
	etagsBefore := map[DeviceClass]string{
		ClassLaptop:  `"9e206707e3d98795bde2d71789255b483178af98d89d294dddec5b4af56bd852"`,
		ClassDesktop: `"980060cda228a0cd6de99d9a87bc3423783274483ab78cb6eadb06f17abd34cf"`,
	}
	for class, want := range etagsBefore {
		p := Default(class)
		if p.Schedule.UpdateWindow != nil {
			t.Fatal("the default policy has an update window; the default is any time")
		}
		sections, err := Encode(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(sections["schedule"]); got != scheduleBefore {
			t.Errorf("%s: schedule section changed:\n got %s\nwant %s", class, got, scheduleBefore)
		}
		if etag, _ := ETag(p); etag != want {
			t.Errorf("%s: ETag %s, before %s", class, etag, want)
		}
	}
	golden, err := os.ReadFile(filepath.Join("testdata", "canonical_default_laptop.json"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := Canonical(Default(ClassLaptop))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimRight(strings.ReplaceAll(string(golden), "\r\n", "\n"), "\n") != string(c) {
		t.Error("Canonical(Default(laptop)) differs from the committed golden document")
	}
	// A stored schedule section decodes and re-encodes to the same bytes.
	p, err := Decode(map[string]json.RawMessage{"schedule": json.RawMessage(scheduleBefore)})
	if err != nil {
		t.Fatal(err)
	}
	sections, _ := Encode(p)
	if string(sections["schedule"]) != scheduleBefore || p.Schedule.UpdateWindow != nil {
		t.Errorf("a stored schedule without the window round-trips as %s", sections["schedule"])
	}
}

func TestUpdateWindowEncodingAndOverrides(t *testing.T) {
	p := Default(ClassDesktop)
	p.Schedule.UpdateWindow = &UpdateWindow{Start: "22:00", End: "05:00"}
	sections, err := Encode(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(sections["schedule"]), `,"skip_if_running":true,"update_window":{"start":"22:00","end":"05:00"}}`) {
		t.Errorf("schedule with a window: %s", sections["schedule"])
	}
	back, err := DecodeStrict(sections)
	if err != nil {
		t.Fatal(err)
	}
	if back.Schedule.UpdateWindow == nil || *back.Schedule.UpdateWindow != *p.Schedule.UpdateWindow {
		t.Fatalf("strict round trip: %+v", back.Schedule.UpdateWindow)
	}
	e1, _ := ETag(p)
	e0, _ := ETag(Default(ClassDesktop))
	if e1 == e0 {
		t.Error("setting the window does not change the ETag")
	}
	// Unknown keys inside the window are refused on the write side.
	if _, err := Patch(p, json.RawMessage(`{"schedule":{"update_window":{"start":"22:00","end":"05:00","days":"mon"}}}`)); err == nil {
		t.Error("an unknown key in update_window was accepted")
	}

	// A device override merges field by field, like every other object.
	got, err := Patch(p, json.RawMessage(`{"schedule":{"update_window":{"start":"01:00"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if w := got.Schedule.UpdateWindow; w == nil || w.Start != "01:00" || w.End != "05:00" {
		t.Errorf("override of start only: %+v", w)
	}
	// null removes the window: any time again, and the bytes of no window.
	got, err = Patch(p, json.RawMessage(`{"schedule":{"update_window":null}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Schedule.UpdateWindow != nil {
		t.Errorf("null did not remove the window: %+v", got.Schedule.UpdateWindow)
	}
	if e, _ := ETag(got); e != e0 {
		t.Error("removing the window does not restore the ETag of no window")
	}
	// A half window on a policy without one is refused, never half applied.
	if _, err := Patch(Default(ClassDesktop), json.RawMessage(`{"schedule":{"update_window":{"start":"01:00"}}}`)); !hasProblem(err, "schedule.update_window.end", "HH:MM") {
		t.Errorf("half window: %v", err)
	}
	// Adding a whole window through an override works.
	got, err = Patch(Default(ClassDesktop), json.RawMessage(`{"schedule":{"update_window":{"start":"02:00","end":"04:00"}}}`))
	if err != nil || got.Schedule.UpdateWindow == nil || got.Schedule.UpdateWindow.End != "04:00" {
		t.Errorf("whole window: %+v, %v", got.Schedule.UpdateWindow, err)
	}
}
