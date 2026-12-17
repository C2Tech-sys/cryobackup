package notify

import (
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// Critical conditions of the console itself (ADR 0037). A critical banner opens an alarm episode of
// the subject "console" and is mailed through the same batches as a device's alarm, once it has
// stood for ConsoleMailAfter; one recovery notice follows when it ends. The episode's alarm type is
// the banner id, except C05, which is one id for two certificates: "C05.gateway", "C05.agent_listener".
// An open episode ends only on evidence (keepOpen): the banner is gone and the view does not list
// the condition as in doubt.

const (
	// ConsoleMailAfter is how long a console episode must have been open before its alert is due
	// (the restart of an upgrade, or one failed probe, stays out of the mailbox). The heartbeat ping
	// is withheld by the same age of a C03 episode (jobs.HeartbeatPing).
	ConsoleMailAfter = 2 * time.Minute
	// maxAlarmType is the longest alarm type the store accepts (store.ValidConsoleAlarmType).
	maxAlarmType = 40
)

// consoleClass is what the notifier does with a critical banner.
type consoleClass int

const (
	// consoleNone: no episode (C10 and C00 are warnings by design).
	consoleNone consoleClass = iota + 1
	// consoleEpisodeOnly: an episode that is never mailed. C03 (alert e-mail cannot be delivered): the
	// message would go through the relay that fails, and each failed attempt would feed the same
	// banner. C06 (alerting is stalled): the job that would mail it is the one that stalled. The
	// outside monitor reports both (the heartbeat ping is withheld for them).
	consoleEpisodeOnly
	// consoleMails: every other critical banner, a banner this code does not know included. Silence
	// is the wrong default (ADR 0037 decision 7).
	consoleMails
)

// consoleClassOf is the class of the banner id base.
func consoleClassOf(base string) consoleClass {
	switch base {
	case "C10", "C00":
		return consoleNone
	case "C03", "C06":
		return consoleEpisodeOnly
	}
	return consoleMails
}

// ConsoleAlarmType is the alarm type of the episode a banner opens: its id, and for C05 the id and
// the certificate it is about. An id or subject outside the shape the store accepts (letters, digits and
// "_" , 40 at most) is made safe: any other character becomes "_" and the type is cut at 40, so a banner
// this code does not know is still mailed, with its own text.
func ConsoleAlarmType(b state.Banner) string { return alarmTypeOf(b.ID, b.Subject) }

// alarmTypeOf is ConsoleAlarmType of a banner or doubt with this id and subject.
func alarmTypeOf(id, subject string) string {
	alarm := safeAlarmToken(id)
	if id == "C05" && subject != "" {
		alarm += "." + safeAlarmToken(subject)
	}
	if len(alarm) > maxAlarmType {
		alarm = alarm[:maxAlarmType]
	}
	return alarm
}

// safeAlarmToken keeps the ASCII letters, digits and "_" of s and turns every other byte into "_".
func safeAlarmToken(s string) string {
	if s == "" {
		return "_"
	}
	out := []byte(s)
	for i, c := range out {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			out[i] = '_'
		}
	}
	return string(out)
}

// splitConsoleAlarm is the banner id and the subject of a console alarm type ("C05.gateway").
func splitConsoleAlarm(alarm string) (base, subject string) {
	base, subject, _ = strings.Cut(alarm, ".")
	return base, subject
}

// consoleKeys is the console part of the input of SyncEpisodes: every critical banner of v that
// opens an episode, and every open console episode the view cannot be taken to have resolved
// (keepOpen). Not knowing is no recovery (ADR 0037 decision 3).
func consoleKeys(v state.FleetView, open []store.Episode) []store.EpisodeKey {
	var keys []store.EpisodeKey
	seen := map[string]bool{}
	add := func(alarm string) {
		if !seen[alarm] {
			seen[alarm] = true
			keys = append(keys, store.EpisodeKey{SubjectType: store.EpisodeConsole, SubjectID: store.ConsoleSubjectID, AlarmType: alarm})
		}
	}
	for _, b := range v.Banners {
		if b.Severity >= state.SeverityCritical && consoleClassOf(b.ID) != consoleNone {
			add(ConsoleAlarmType(b))
		}
	}
	for _, e := range open {
		if e.SubjectType == store.EpisodeConsole && keepOpen(e.AlarmType, v) {
			add(e.AlarmType)
		}
	}
	return keys
}

// keepOpen reports whether the open console episode of alarm stays open although its critical
// banner may not be in v: the view still shows the condition, at any severity (a warning is the
// condition easing, not ending), or lists it in InDoubt. Anything else is evidence that it ended: the
// code that raises the banner would have raised it, or said it cannot rule it out. No time is
// involved, so the rule holds for every probe interval and for a console that has just started.
func keepOpen(alarm string, v state.FleetView) bool {
	for _, b := range v.Banners {
		if alarmTypeOf(b.ID, b.Subject) == alarm {
			return true
		}
	}
	for _, d := range v.InDoubt {
		if alarmTypeOf(d.ID, d.Subject) == alarm {
			return true
		}
	}
	return false
}

// consoleMailed reports whether the alert of a console episode is ever mailed.
func consoleMailed(alarm string) bool {
	base, _ := splitConsoleAlarm(alarm)
	return consoleClassOf(base) == consoleMails
}

// consoleDue reports whether the alert of the open episode e may go out in a pass at at: it has been
// open for ConsoleMailAfter, and v shows its banner as critical now. The second half matters because
// keepOpen holds an episode open without its critical banner (a warning, or a doubt): an alert says
// what is wrong now, so one for a condition that is only a warning, or only in doubt, waits.
func consoleDue(e store.Episode, v state.FleetView, at time.Time) bool {
	if e.OpenedAt.Add(ConsoleMailAfter).After(at) {
		return false
	}
	for _, b := range v.Banners {
		if b.Severity >= state.SeverityCritical && ConsoleAlarmType(b) == e.AlarmType {
			return true
		}
	}
	return false
}

// consoleText is the text of the banner of a console alarm in v: the one with its alarm type (its id
// and, for C05, its subject), at any severity. Empty when the view no longer has it.
func consoleText(v state.FleetView, alarm string) string {
	for _, b := range v.Banners {
		if ConsoleAlarmType(b) == alarm {
			return strings.Join(strings.Fields(b.Text), " ")
		}
	}
	return ""
}
