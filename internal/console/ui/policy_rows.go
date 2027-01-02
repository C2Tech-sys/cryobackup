package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/policy"
)

// The rows of the device Policy tab (ticket PL-Q): every setting is one row holding its value in
// words, where the value comes from, and an Override button that opens the editor in place.
// This file says how a value is put into words; the rows themselves are built further down.

const notSet = "not set"

// sentinelWords name the numbers that are not quantities, each from the field's own help text.
var sentinelWords = map[string]map[float64]string{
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
	if f.Kind == pUW {
		return updateWindowWords(raw) // no key: any time, the default
	}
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

// ---- the rows ----

// PolDevRow is one setting (the plan calls it PolRow; that name is the policy list's line) of the device Policy tab.
type PolDevRow struct {
	Path, Label, Help string
	// Words is the policy's value in words (editable view) or the effective value (read-only view).
	Words string
	// RowID and OvID are the ids of the row and of its hidden "override" checkbox.
	RowID, OvID string
	// Search is what the toolbar's search looks in: label, help and path, lower case.
	Search string
	// On: the box is ticked now. Saved: the stored, unexpired override holds this setting. Changed: the
	// two differ, or both hold it with different values (only after a refused save).
	On, Saved, Changed bool
	// Source says where the value comes from ("From Summit Workstation"); PolicyText is "Policy: <words>",
	// what the setting goes back to when the override is removed.
	Source, PolicyText string
	// Unused dims the row: with fixed times the interval is not used, in interval mode the fixed times are not.
	Unused     bool
	UnusedText string
	// Wide rows (window, presets, exclusions, limits by time, retention) give their editor the full width.
	// Compact rows (numbers, text, on/off, choices) get the small control of pol_rowctl, the rest keep pol_control.
	Wide, Compact bool
	Err           string
	// Control is the editor; nil for a role that cannot edit and for a path the catalogue has no control for.
	Control *PolFieldView
}

// PolRowSection is one of the nine sections of the page.
type PolRowSection struct {
	Key, Title, Lead, ID string
	Rows, Adv            []PolDevRow
	Overrides, Errs      int
	Open, AdvOpen        bool
}

// overridden says the row counts as overridden: ticked, or a stored override of a path the page has no box for.
func (r PolDevRow) overridden() bool { return r.On || (r.Control == nil && r.Saved) }

// unitFor finds the catalogue unit a document path belongs to (a leaf of retention is the retention unit).
func unitFor(path string) (pfield, bool) {
	for _, s := range policySections {
		for _, f := range s.Fields {
			if path == f.Path || strings.HasPrefix(path, f.Path+".") {
				return f, true
			}
		}
	}
	return pfield{}, false
}

// pathFlagsKey is the one row that stands for every leaf under selection.path_flags: the page has no
// control for them (they are set through the API), but an override that holds them must not hide them.
const pathFlagsKey = "selection.path_flags"

// rowKey is the key of the row that owns a document path: its catalogue unit, or the path itself.
func rowKey(path string) string {
	if f, ok := unitFor(path); ok {
		return f.Path
	}
	if strings.HasPrefix(path, pathFlagsKey+".") {
		return pathFlagsKey
	}
	return path
}

// strongest merges the sources of the leaves of one row: the override wins over the policy, which wins over the default.
func strongest(a, b string) string {
	rank := map[string]int{store.SourceDefault: 0, store.SourcePolicy: 1, store.SourceOverride: 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// sourcesByRow reduces per-leaf sources to one per row.
func sourcesByRow(leaf map[string]string) map[string]string {
	out := map[string]string{}
	for p, s := range leaf {
		k := rowKey(p)
		out[k] = strongest(out[k], s)
	}
	return out
}

// sourceLine is the "where does it come from" text of a row.
func sourceLine(src, policyName string, fromToken bool) string {
	switch src {
	case store.SourceOverride:
		if fromToken {
			return "This device's override (from the enrollment token)"
		}
		return "This device's override"
	case store.SourcePolicy:
		return "From " + policyName
	}
	return "From the default policy"
}

// docTree decodes a policy document; a document that does not decode is an error, never an empty form.
func docTree(raw []byte) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, errors.New("the policy document is missing")
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("the policy document is empty")
	}
	return m, nil
}

// savedUnits maps the settings the stored override holds, once it applies: an expired override applies
// to nothing, so no row starts ticked.
func savedUnits(o *store.DeviceOverride) map[string]bool {
	if o == nil || o.Expired {
		return map[string]bool{}
	}
	return ovUnits(o)
}

// fieldKeys lists the posted names that belong to the control of f.
func fieldKeys(vals url.Values, f pfield) []string {
	name := f.name()
	var keys []string
	for k := range vals {
		if k == name || strings.HasPrefix(k, name+".") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// foldedValues normalises what a control holds for comparison: trimmed, CRLF folded, empty entries dropped.
func foldedValues(vals url.Values, f pfield) map[string]string {
	out := map[string]string{}
	for _, k := range fieldKeys(vals, f) {
		var parts []string
		for _, v := range vals[k] {
			parts = append(parts, strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n")))
		}
		if j := strings.Join(parts, "\x00"); strings.Trim(j, "\x00") != "" {
			out[k] = j
		}
	}
	return out
}

func sameFolded(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// longKind is a control that keeps its own labelled markup (pol_control) inside a row.
func longKind(k pkind) bool {
	switch k {
	case pWindow, pLines, pTW, pPresets, pExcl, pRet, pUW:
		return true
	}
	return false
}

func wideKind(k pkind) bool {
	switch k {
	case pWindow, pPresets, pExcl, pTW, pRet:
		return true
	}
	return false
}

// pathFlagsWords reads the per-folder flags the API can set: one entry per root, the flags that are on.
func pathFlagsWords(raw any) string {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return notSet
	}
	names := []struct{ key, word string }{{"required", "required"}, {"optional", "optional"}, {"require_snapshot", "needs a snapshot"}, {"follow_symlinks", "follows symlinks"}}
	roots := make([]string, 0, len(m))
	for r := range m {
		roots = append(roots, r)
	}
	sort.Strings(roots)
	var out []string
	for _, r := range roots {
		fl, _ := m[r].(map[string]any)
		var on []string
		for _, n := range names {
			if b, _ := fl[n.key].(bool); b {
				on = append(on, n.word)
			}
		}
		if len(on) == 0 {
			out = append(out, r)
		} else {
			out = append(out, r+" ("+strings.Join(on, ", ")+")")
		}
	}
	return strings.Join(out, "; ")
}

// buildRows joins the effective policy of a device with the catalogue: one row per setting, in the
// catalogue's sections. st is the refused form of a save (nil: the page as stored). A role that cannot
// edit gets the same rows with the effective value and no control. A document that does not decode is
// an error: the page must say so, not show an empty or half-filled list.
func buildRows(dev store.DeviceEffective, st *ovFormState, canEdit bool) ([]PolRowSection, error) {
	eff, err := treeOf(dev.Policy)
	if err != nil {
		return nil, fmt.Errorf("effective policy: %w", err)
	}
	below, err := docTree(dev.Beneath)
	if err != nil {
		return nil, fmt.Errorf("policy beneath the override: %w", err)
	}
	if !canEdit {
		st = nil
	}
	leafNow := map[string]string{}
	for _, f := range dev.Fields {
		leafNow[f.Path] = f.Source
	}
	srcNow, srcBelow := sourcesByRow(leafNow), sourcesByRow(dev.BeneathSource)
	token := overrideFromToken(dev.Override)
	saved := savedUnits(dev.Override)
	on, posted := saved, url.Values(nil)
	var errs map[string]string
	if st != nil {
		on, posted, errs = st.on, st.vals, st.errs
	}
	storedVals := formFromDoc(eff)
	// What each control holds: a ticked row keeps what was typed (after a refusal) or the override's value;
	// every other row shows the policy's own value, ready for the moment it is ticked.
	vals := url.Values{}
	for _, s := range policySections {
		for _, f := range s.Fields {
			switch {
			case canEdit && on[f.Path] && posted != nil:
				for _, k := range fieldKeys(posted, f) {
					vals[k] = append([]string(nil), posted[k]...)
				}
			case canEdit && on[f.Path]:
				fillField(vals, f, eff)
			default:
				fillField(vals, f, below)
			}
		}
	}
	mode := vals.Get("f.schedule.mode")

	rowOf := func(f pfield) PolDevRow {
		id := fieldID(f.Path)
		r := PolDevRow{Path: f.Path, Label: f.Label, Help: f.Help, RowID: "row-" + id, OvID: "ov-" + id, Wide: wideKind(f.Kind), Compact: !longKind(f.Kind), Err: errs[f.Path]}
		r.Search = strings.ToLower(f.Label + " " + f.Help + " " + f.Path)
		r.Saved = saved[f.Path]
		policyWords := valueWords(f, below)
		if !canEdit {
			r.Words = valueWords(f, eff)
			// Overridden is what the stored override holds, as the banner counts it: an override to null
			// (Inherit) leaves nothing in the effective document to attribute, so the source is not read from it.
			src := srcNow[f.Path]
			if r.Saved {
				src = store.SourceOverride
			}
			r.Source = sourceLine(src, dev.PolicyName, token)
			if r.Saved {
				r.PolicyText = "Policy: " + policyWords
			}
		} else {
			r.On = on[f.Path]
			r.Words = policyWords
			r.PolicyText = "Policy: " + policyWords
			r.Source = sourceLine(srcBelow[f.Path], dev.PolicyName, false)
			fv := buildField(f, vals, errs)
			if longKind(f.Kind) {
				fv.HideLabel, fv.NoHelp = true, true
			}
			r.Control = &fv
			if st != nil {
				r.Changed = r.On != r.Saved || (r.On && !sameFolded(foldedValues(posted, f), foldedValues(storedVals, f)))
			}
		}
		switch {
		case f.Path == "schedule.interval_minutes" && mode == policy.ModeFixed:
			r.Unused, r.UnusedText = true, "Not used with fixed times"
		case f.Path == "schedule.fixed_times" && mode == policy.ModeInterval:
			r.Unused, r.UnusedText = true, "Not used in interval mode"
		}
		return r
	}

	out := make([]PolRowSection, 0, len(policySections))
	at := map[string]int{}
	for _, s := range policySections {
		sec := PolRowSection{Key: s.Key, Title: s.Title, Lead: s.Lead, ID: "sec-" + s.Key}
		for _, f := range s.Fields {
			r := rowOf(f)
			if f.Adv {
				sec.Adv = append(sec.Adv, r)
			} else {
				sec.Rows = append(sec.Rows, r)
			}
		}
		at[s.Key] = len(out)
		out = append(out, sec)
	}

	// A path the catalogue has no control for (selection.path_flags, set through the API) is still a setting
	// of the device: a read-only row, so that nothing the policy holds is hidden.
	extra := map[string][]store.EffectiveField{}
	var keys []string
	for _, f := range dev.Fields {
		if _, ok := unitFor(f.Path); ok || (f.Path == pathFlagsKey && f.Value == "{}") {
			continue
		}
		if isCondition(f.Path) && f.Source != store.SourceOverride {
			continue // no agent acts on it: only an override, which someone must be able to see and clear, is shown
		}
		k := rowKey(f.Path)
		if _, seen := extra[k]; !seen {
			keys = append(keys, k)
		}
		extra[k] = append(extra[k], f)
	}
	sortByCatalogue(keys)
	for _, k := range keys {
		id := fieldID(k)
		r := PolDevRow{Path: k, Label: labelOf(k), RowID: "row-" + id, OvID: "ov-" + id}
		r.Search = strings.ToLower(r.Label + " " + k)
		r.Source = sourceLine(srcNow[k], dev.PolicyName, token)
		r.Saved = srcNow[k] == store.SourceOverride
		if k == pathFlagsKey {
			v, _ := getPath(eff, k)
			r.Words = pathFlagsWords(v)
		} else {
			r.Words = fmtValue(k, extra[k][0].Value)
		}
		secKey, _, _ := strings.Cut(k, ".")
		if secKey == conditionsKey {
			secKey = "schedule" // what they would delay
		}
		i, ok := at[secKey]
		if !ok {
			i = len(out) - 1
		}
		out[i].Rows = append(out[i].Rows, r)
	}

	for i := range out {
		sec := &out[i]
		for _, r := range sec.Rows {
			if r.overridden() {
				sec.Overrides++
			}
			if r.Err != "" {
				sec.Errs++
			}
		}
		for _, r := range sec.Adv {
			if r.overridden() {
				sec.Overrides++
				sec.AdvOpen = true
			}
			if r.Err != "" {
				sec.Errs++
				sec.AdvOpen = true
			}
		}
		sec.Open = sec.Key == "schedule" || sec.Overrides > 0 || sec.Errs > 0
	}
	return out, nil
}

// deviceSummary lists every error of the override form for the top of the page, each linked to the row,
// the reason or the expiry it is about; anything else points at the list.
func deviceSummary(errs map[string]string, extra []PolErr) []PolErr {
	var out []PolErr
	seen := map[string]bool{}
	for _, s := range policySections {
		for _, f := range s.Fields {
			if m := errs[f.Path]; m != "" {
				out = append(out, PolErr{Anchor: "row-" + fieldID(f.Path), Label: f.Label, Msg: m})
				seen[f.Path] = true
			}
		}
	}
	if m := errs["reason"]; m != "" {
		out = append(out, PolErr{Anchor: "ov-reason", Label: "Reason", Msg: m})
		seen["reason"] = true
	}
	if m := errs["expires_at"]; m != "" {
		out = append(out, PolErr{Anchor: "ov-exp", Label: "Expires", Msg: m})
		seen["expires_at"] = true
	}
	var rest []string
	for k, m := range errs {
		if !seen[k] && m != "" {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		label := "Override"
		if k != "patch" {
			label = labelOf(k)
		}
		out = append(out, PolErr{Anchor: "ov-form", Label: label, Msg: errs[k]})
	}
	return append(out, extra...)
}
