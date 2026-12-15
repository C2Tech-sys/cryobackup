package ui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/c2tech-sys/cryobackup/internal/policy"
)

// The rows of the device Policy tab (ticket PL-Q): every setting is one row holding its value in
// words, where the value comes from, and an Override button that opens the editor in place.
// This file says how a value is put into words; the rows themselves are built further down.

const notSet = "not set"

// sentinelWords name the numbers that are not quantities, each from the field's own help text.
var sentinelWords = map[string]map[float64]string{
	"conditions.battery_floor_pct":             {0: "No floor"},
	"conditions.run_anyway_after_minutes":      {0: "Never: conditions may delay a run forever"},
	"throttle.memory_limit_mib":                {0: "Automatic, from the machine's memory", -1: "No cap"},
	"throttle.gateway_down_grace_minutes":      {0: "Default (15 minutes)"},
	"sla.seed_extension_hours":                 {0: "Off"},
	"notification_overrides.failure_threshold": {0: "Inherit"},
}

// numOf reads a JSON number of a decoded document.
func numOf(v any) (float64, bool) {
	n, ok := v.(float64)
	return n, ok
}

// rateWords says a rate in KiB/s the way an operator reads it: Unlimited, 500 KiB/s, 2 MiB/s.
func rateWords(kibps int) string {
	switch {
	case kibps <= 0:
		return "Unlimited"
	case kibps%1024 == 0:
		return strconv.Itoa(kibps/1024) + " MiB/s"
	}
	return strconv.Itoa(kibps) + " KiB/s"
}

// lowerFirst turns "Unlimited" into "unlimited" for the middle of a sentence; a rate that starts
// with a digit is left as it is.
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// keepPhrase is one retention count: "7 daily", "every hourly"; 0 keeps nothing and says nothing.
// The preset cards use the same words.
func keepPhrase(n int, what string) string {
	switch {
	case n == -1:
		return "every " + what
	case n > 0:
		return fmt.Sprintf("%d %s", n, what)
	}
	return ""
}

// retentionWords says a retention block: the preset or the custom rules, keep within, kept tags.
func retentionWords(ret map[string]any) string {
	keep, _ := ret["keep_within"].(string)
	var parts []string
	if p, ok := ret["preset"].(string); ok && p != "" {
		parts = append(parts, presetTitle(p)+" preset")
	} else if rules, ok := ret["rules"].(map[string]any); ok {
		for _, k := range []struct{ key, what string }{{"keep_last", "latest"}, {"keep_hourly", "hourly"}, {"keep_daily", "daily"},
			{"keep_weekly", "weekly"}, {"keep_monthly", "monthly"}, {"keep_yearly", "yearly"}} {
			n, _ := numOf(rules[k.key])
			if s := keepPhrase(int(n), k.what); s != "" {
				parts = append(parts, s)
			}
		}
	} else {
		return notSet
	}
	if keep != "" {
		parts = append(parts, "keep within "+keep)
	}
	if tags := stringList(ret["keep_tag"]); len(tags) > 0 {
		parts = append(parts, "always keep tagged "+strings.Join(tags, ", "))
	}
	return strings.Join(parts, ", ")
}

// labelFor finds the label of an option by its value; an unknown value is shown as it is.
func labelFor(opts []pOpt, v string) string {
	for _, o := range opts {
		if o.Value == v {
			return o.Label
		}
	}
	return v
}

// valueWords is the value of setting f in doc (a decoded policy document) in words, with its unit.
// A value that is missing or of the wrong type reads "not set": never a zero or an empty cell,
// so a document the page cannot read is visible rather than quietly shown as a default.
func valueWords(f pfield, doc map[string]any) string {
	if f.Kind == pRet {
		ret, ok := doc["retention"].(map[string]any)
		if !ok {
			return notSet
		}
		return retentionWords(ret)
	}
	raw, found := getPath(doc, f.Path)
	if f.Kind == pTri {
		switch b := raw.(type) {
		case nil:
			return "Inherit" // null, or a key the document leaves out
		case bool:
			if b {
				return "Yes"
			}
			return "No"
		}
		return notSet
	}
	if !found {
		return notSet
	}
	switch f.Kind {
	case pBool:
		b, ok := raw.(bool)
		if !ok {
			return notSet
		}
		if b {
			return "On"
		}
		return "Off"
	case pSelect:
		s, ok := raw.(string)
		if !ok {
			return notSet
		}
		return labelFor(f.Opts, s)
	case pInt, pFloat:
		n, ok := numOf(raw)
		if !ok {
			return notSet
		}
		if w, ok := sentinelWords[f.Path][n]; ok {
			return w
		}
		out := strconv.FormatFloat(n, 'f', -1, 64)
		if f.Path == "schedule.interval_minutes" && n == 1440 {
			return out + " minutes (once a day)"
		}
		if f.Unit != "" {
			out += " " + f.Unit
		}
		return out
	case pRate:
		n, ok := numOf(raw)
		if !ok {
			return notSet
		}
		return rateWords(int(n))
	case pText:
		s, ok := raw.(string)
		if !ok {
			return notSet
		}
		if s == "" {
			if f.Path == "selection.exclude_larger_than" {
				return "No limit"
			}
			return notSet
		}
		return s
	case pWindow:
		s, ok := raw.(string)
		switch {
		case !ok:
			return notSet
		case s == "":
			return "Not set"
		case s == "*/0-24":
			return "Any time"
		}
		return s
	case pLines:
		return listWords(raw, func(s string) string { return s })
	case pPresets:
		return listWords(raw, func(s string) string { return labelFor(presetLabels, s) })
	case pExcl:
		return listWords(raw, func(s string) string {
			if n, ok := policy.ExclusionPresetRef(s); ok {
				return labelFor(exclusionLabels, n)
			}
			return s
		})
	case pTW:
		return throttleWindowWords(raw)
	}
	return notSet
}

// listWords joins the strings of a JSON list; an empty list reads "None", anything else "not set".
func listWords(raw any, word func(string) string) string {
	list, ok := raw.([]any)
	if !ok {
		return notSet
	}
	var out []string
	for _, e := range list {
		s, ok := e.(string)
		if !ok {
			return notSet
		}
		out = append(out, word(s))
	}
	if len(out) == 0 {
		return "None"
	}
	return strings.Join(out, ", ")
}

// throttleWindowWords says the limits by time: "10 KiB/s during Mon-Fri/8-18", or with different
// rates "10 KiB/s up, unlimited down during Mon-Fri/8-18".
func throttleWindowWords(raw any) string {
	list, ok := raw.([]any)
	if !ok {
		return notSet
	}
	var out []string
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return notSet
		}
		up, ok1 := numOf(m["up"])
		down, ok2 := numOf(m["down"])
		when, ok3 := m["when"].(string)
		if !ok1 || !ok2 || !ok3 {
			return notSet
		}
		rate := rateWords(int(up))
		if int(up) != int(down) {
			rate += " up, " + lowerFirst(rateWords(int(down))) + " down"
		}
		out = append(out, rate+" during "+when)
	}
	if len(out) == 0 {
		return "None"
	}
	return strings.Join(out, "; ")
}
