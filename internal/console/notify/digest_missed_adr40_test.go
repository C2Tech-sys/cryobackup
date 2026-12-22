package notify

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0040: a device whose primary state is MISSED is named in the digest, under Warnings, with
// the time of its last backup, and counted in the Warnings number and the Attention tile. MISSED
// does not alarm (§4.2), so the headline and the subject stay as they were: the day is still "2 of
// 3 devices backed up, 1 missed a scheduled run", not "Not all clear".

const devMissed = "01DEVMISSED000000000000001"

// missedView is the digest of Sun 20 Dec 2026 in small: two devices backed up, one MISSED.
func missedView() state.FleetView {
	v := greenView(2)
	d := dev(devMissed, custSummit, "SUMMIT-LAB-03", state.StateMissed, state.SeverityNone, 3*time.Hour)
	d.Detail.LastSuccess = renderNow.Add(-29 * time.Hour)
	v.Devices = append(v.Devices, d)
	return v
}

func TestDigestNamesAMissedDeviceUnderWarnings(t *testing.T) {
	c, err := RenderDigest(missedView(), nil, Options{Loc: cst, ConsoleURL: "https://console.example.com/"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "[CryoBackup] Backup digest Tue 17 Nov: 2 of 3 devices backed up, 1 missed a scheduled run"; c.Subject != want {
		t.Fatalf("subject %q, want %q (a MISSED device does not alarm: the subject keeps its words)", c.Subject, want)
	}
	if first := strings.SplitN(c.Text, "\n", 3)[1]; first != "2 of 3 devices backed up. 1 missed a scheduled run." {
		t.Fatalf("first line %q", first)
	}
	text := folded(c.Text)
	iw, ip := strings.Index(c.Text, "\nWarnings\n"), strings.Index(c.Text, "\nParked and long-deferred devices\n")
	if iw < 0 || ip < iw {
		t.Fatalf("sections: warnings %d, parked %d:\n%s", iw, ip, c.Text)
	}
	warnings := c.Text[iw:ip]
	since := when(renderNow.Add(-3*time.Hour), cst)
	last := when(renderNow.Add(-29*time.Hour), cst)
	if !strings.Contains(warnings, "[MISSED] SUMMIT-LAB-03 since "+since) {
		t.Fatalf("the MISSED device is not named under Warnings:\n%s", warnings)
	}
	if !strings.Contains(warnings, "last backup "+last) {
		t.Fatalf("the MISSED line does not say when the device last backed up (%s):\n%s", last, warnings)
	}
	if strings.Contains(warnings, "None.") {
		t.Fatalf("Warnings reads None beside a missed run:\n%s", warnings)
	}
	if strings.Contains(c.Text[ip:], "SUMMIT-LAB-03") {
		t.Fatalf("the MISSED device is also listed with the parked devices:\n%s", c.Text[ip:])
	}
	if !strings.Contains(text, "Exceptions: 0 critical, 1 warning, 0 parked or deferred.") {
		t.Fatalf("totals do not count the MISSED line as a warning:\n%s", text)
	}
	for _, s := range []string{"SUMMIT-LAB-03", "since " + since, "last backup " + last} {
		if !strings.Contains(c.HTML, s) {
			t.Fatalf("HTML part lacks %q", s)
		}
	}
	tileRE := regexp.MustCompile(`font-size:22px;[^"]*">(\d+)</div>\s*<div[^>]*>([A-Za-z ]+)</div>`)
	var got []string
	for _, m := range tileRE.FindAllStringSubmatch(c.HTML, -1) {
		got = append(got, m[1]+" "+m[2])
	}
	if want := "2 Backed up|1 Attention|0 Paused|3 Devices"; strings.Join(got, "|") != want {
		t.Fatalf("tiles %v, want %s: the tiles must add up to Devices", got, want)
	}
	m := regexp.MustCompile(`color:(#[0-9A-F]{6});">1</div>\s*<div[^>]*>Attention</div>`).FindStringSubmatch(c.HTML)
	if m == nil || m[1] != tokens["warning"] {
		t.Fatalf("Attention tile colour %v, want the warning token %s", m, tokens["warning"])
	}
}

// A regression guard (it passes on the code before ADR 0040 too): a MISSED device left out by policy
// is counted, never named, and one with an alarm-level flag is listed once and keeps the day not all
// clear.
func TestDigestMissedLineKeepsTheRestOfTheDay(t *testing.T) {
	v := missedView()
	v.Devices[2].DigestExcluded = true
	c, err := RenderDigest(v, nil, Options{Loc: cst})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.Text, "SUMMIT-LAB-03") || strings.Contains(c.HTML, "SUMMIT-LAB-03") {
		t.Fatalf("an excluded MISSED device is named:\n%s", c.Text)
	}
	if !strings.Contains(folded(c.Text), "1 device not included by policy") {
		t.Fatalf("the excluded MISSED device is not counted:\n%s", c.Text)
	}

	// A MISSED device that also carries an alarm-level flag is listed once, in the band of that alarm.
	v = missedView()
	v.Devices[2].Alarm, v.Devices[2].AlarmFlags = state.SeverityAlarm, []state.State{state.StateEscrowUnverified}
	c, err = RenderDigest(v, nil, Options{Loc: cst})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(c.Text, "SUMMIT-LAB-03"); n != 1 {
		t.Fatalf("listed %d times:\n%s", n, c.Text)
	}
	iw := strings.Index(c.Text, "\nWarnings\n")
	if line := c.Text[iw:]; !strings.Contains(line, "[MISSED] SUMMIT-LAB-03") || !strings.Contains(line, "also ESCROW_UNVERIFIED") {
		t.Fatalf("MISSED with an alarm flag:\n%s", c.Text)
	}
	if !strings.HasPrefix(strings.SplitN(c.Text, "\n", 3)[1], "Not all clear: 0 critical, 1 warning") {
		t.Fatalf("an alarm-level flag must still make the day not all clear: %q", strings.SplitN(c.Text, "\n", 3)[1])
	}
}

// On a day that is not all clear for another reason, the headline's warning count includes the
// MISSED line, as the Warnings section does, so the two never disagree (ADR 0040, decision 4). Only
// the MISSED line says "last backup".
func TestDigestMissedLineCountsAsAWarningOnAnAlarmDay(t *testing.T) {
	v := missedView()
	v.Devices[0] = dev(devFront, custSummit, "FRONTDESK-01", state.StateFailed, state.SeverityCritical, 19*time.Hour)
	v.Devices[0].Detail.LastSuccess = renderNow.Add(-40 * time.Hour)
	c, err := RenderDigest(v, nil, Options{Loc: cst})
	if err != nil {
		t.Fatal(err)
	}
	if want := "[CryoBackup] Backup digest Tue 17 Nov: 1 critical, 1 warning"; c.Subject != want {
		t.Fatalf("subject %q, want %q", c.Subject, want)
	}
	if first := strings.SplitN(c.Text, "\n", 3)[1]; first != "Not all clear: 1 critical, 1 warning." {
		t.Fatalf("first line %q", first)
	}
	if n := strings.Count(c.Text, "last backup "); n != 1 {
		t.Fatalf("%d lines say last backup, want only the MISSED one:\n%s", n, c.Text)
	}

	// A MISSING customer's day counts it the same way.
	v = missedView()
	v.Customers = append(v.Customers, state.CustomerState{ID: custNorth, Name: "Northwind Dental", Status: state.CustomerMissing, Alarm: state.SeverityCritical})
	c, err = RenderDigest(v, nil, Options{Loc: cst})
	if err != nil {
		t.Fatal(err)
	}
	if want := "[CryoBackup] Backup digest Tue 17 Nov: 0 critical, 1 warning, 1 customer missing"; c.Subject != want {
		t.Fatalf("subject %q, want %q", c.Subject, want)
	}
}

// A MISSED device whose last success the engine does not know is still said, never left out
// quietly (the engine does not make one today: MISSED needs a success).
func TestDigestMissedLineSaysAnUnknownLastBackup(t *testing.T) {
	v := missedView()
	v.Devices[2].Detail.LastSuccess = time.Time{}
	c, err := RenderDigest(v, nil, Options{Loc: cst})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.Text, "last backup an unknown time") || !strings.Contains(c.HTML, "last backup an unknown time") {
		t.Fatalf("an unknown last backup is not said:\n%s", c.Text)
	}
}
