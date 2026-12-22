package policy

import "time"

// Contains reports whether local, a device-local time, is inside the window:
// at or after Start and before End, by wall-clock hour and minute (seconds
// are ignored, so the window opens at Start:00 and closes at End:00). A window
// with Start after End crosses midnight. A nil window is "any time" and
// contains every time. A window Validate would refuse contains no time, so a
// policy that somehow skipped validation never lets an update start.
func (w *UpdateWindow) Contains(local time.Time) bool {
	if w == nil {
		return true
	}
	start, ok1 := parseHM(w.Start)
	end, ok2 := parseHM(w.End)
	if !ok1 || !ok2 || start == end {
		return false
	}
	s, e := start.h*60+start.m, end.h*60+end.m
	m := local.Hour()*60 + local.Minute()
	if s < e {
		return m >= s && m < e
	}
	return m >= s || m < e
}

// InUpdateWindow reports whether the schedule's update window allows an
// update to start at local, a device-local time (UpdateWindow.Contains).
func (s Schedule) InUpdateWindow(local time.Time) bool {
	return s.UpdateWindow.Contains(local)
}
