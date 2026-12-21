package state

import (
	"testing"
	"time"
)

// ADR 0040: DigestOf lists a device whose primary state is MISSED, after the alarm-level
// warnings and before the parked devices, and carries its last success for the line.
func TestDigestOfListsAMissedDevice(t *testing.T) {
	now := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)
	last := now.Add(-30 * time.Hour)
	v := FleetView{ComputedAt: now, Complete: true,
		Customers: []CustomerState{{ID: "C1", Name: "Print Shop"}},
		Devices: []DeviceState{
			{ID: "D1", CustomerID: "C1", Hostname: "OK-PC", Primary: StateOK, Flags: []State{StateOK}, CurrentBackup: true},
			{ID: "D2", CustomerID: "C1", Hostname: "MISSED-PC", Primary: StateMissed, Flags: []State{StateMissed},
				Since: now.Add(-6 * time.Hour), CurrentBackup: true, Detail: Detail{LastSuccess: last}},
			{ID: "D3", CustomerID: "C1", Hostname: "PARKED-PC", Primary: StatePaused, Flags: []State{StatePaused}},
			{ID: "D4", CustomerID: "C1", Hostname: "MAINT-PC", Primary: StateMaintFailed, Flags: []State{StateMaintFailed},
				Alarm: SeverityAlarm, AlarmFlags: []State{StateMaintFailed}},
			{ID: "D5", CustomerID: "C1", Hostname: "EXCLUDED-PC", Primary: StateMissed, Flags: []State{StateMissed}, DigestExcluded: true},
		}}
	d := DigestOf(v, now)
	var got []string
	for _, l := range d.Lines {
		got = append(got, l.Hostname+"/"+string(l.Kind))
	}
	want := []string{"MAINT-PC/maintenance", "MISSED-PC/missed", "PARKED-PC/parked"}
	if len(got) != len(want) {
		t.Fatalf("lines %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("lines %v, want %v", got, want)
		}
	}
	l := d.Lines[1]
	if l.State != StateMissed || !l.Since.Equal(now.Add(-6*time.Hour)) || !l.LastSuccess.Equal(last) || l.Alarm != SeverityNone {
		t.Fatalf("missed line %+v", l)
	}
	if d.ExcludedDevices != 1 {
		t.Fatalf("excluded devices %d, want 1: an excluded MISSED device is counted, not listed", d.ExcludedDevices)
	}
}
