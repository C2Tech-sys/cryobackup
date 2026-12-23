package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/policy"
)

// policyJSONPaths walks a policy document type by reflection: every exported
// field with a json tag, recursively through structs and pointers to structs.
// Maps, slices and scalars are leaves. The result is every dotted path the
// document can carry.
func policyJSONPaths(t reflect.Type, prefix string, out *[]string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		p := joinPath(prefix, name)
		*out = append(*out, p)
		policyJSONPaths(f.Type, p, out)
	}
}

// TestADR41OverrideSchemaHasEveryPolicyField guards the shape check against a
// field that the default document omits (an omitempty pointer or string): such
// a field is missing from overrideSchema, so every policy or override that sets
// it is refused as "not a policy field". schedule.update_window was the first.
func TestADR41OverrideSchemaHasEveryPolicyField(t *testing.T) {
	schema, err := overrideSchema()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	policyJSONPaths(reflect.TypeOf(policy.Policy{}), "", &paths)
	if len(paths) < 50 {
		t.Fatalf("the walk found only %d paths; it is not reading the policy type", len(paths))
	}
	var missing []string
	for _, p := range paths {
		node := schema
		for _, k := range strings.Split(p, ".") {
			m, ok := node.(map[string]any)
			if !ok {
				node = nil
				break
			}
			v, ok := m[k]
			if !ok {
				node = nil
				break
			}
			if v == nil {
				v = struct{}{} // present, null (digest_include): not a missing key
			}
			node = v
		}
		if node == nil {
			missing = append(missing, p)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("overrideSchema lacks policy fields %v: give them a placeholder in overrideSchema", missing)
	}
}

func fieldErrors(t *testing.T, err error) []FieldError {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want a *ValidationError, got %v", err)
	}
	return ve.Fields
}

func TestADR41UpdateWindowPassesTheShapeCheck(t *testing.T) {
	w := seed(t)

	// A sparse customer-level policy carrying a window.
	tpl := w.template("Night updates", sect("schedule", `{"update_window":{"start":"22:00","end":"05:00"}}`))
	w.assign(w.custA.ID, tpl.ID)
	p, _, _, err := w.s.AgentEffectivePolicy(w.ctx, w.devA.ID)
	ok(t, err)
	if p.Schedule.UpdateWindow == nil || p.Schedule.UpdateWindow.Start != "22:00" || p.Schedule.UpdateWindow.End != "05:00" {
		t.Fatalf("customer window: %+v", p.Schedule.UpdateWindow)
	}

	// The default policy, complete form, carrying a window.
	def := must[PolicyRecord](t)(w.s.DefaultPolicy(w.ctx))
	secs := map[string]json.RawMessage{}
	for k, v := range def.Sections {
		secs[k] = v
	}
	var sch map[string]any
	ok(t, json.Unmarshal(secs["schedule"], &sch))
	sch["update_window"] = map[string]any{"start": "01:00", "end": "03:00"}
	secs["schedule"] = must[json.RawMessage](t)(json.Marshal(sch))
	if _, _, err := w.previewAndUpdate(ScopeAll(), def.ID, prop(secs)); err != nil {
		t.Fatalf("default with a window: %v", err)
	}
	p, _, _, err = w.s.AgentEffectivePolicy(w.ctx, w.devB.ID)
	ok(t, err)
	if p.Schedule.UpdateWindow == nil || p.Schedule.UpdateWindow.Start != "01:00" {
		t.Fatalf("default window on a device without a customer policy: %+v", p.Schedule.UpdateWindow)
	}

	// A device override carrying a window.
	if _, _, err := w.s.SetDeviceOverride(w.ctx, ScopeAll(), w.devA.ID, OverrideInput{
		Patch: json.RawMessage(`{"schedule":{"update_window":{"start":"12:00","end":"13:00"}}}`), Reason: "lunch updates"}, w.actor()); err != nil {
		t.Fatalf("override with a window: %v", err)
	}
	p, _, _, err = w.s.AgentEffectivePolicy(w.ctx, w.devA.ID)
	ok(t, err)
	if p.Schedule.UpdateWindow == nil || p.Schedule.UpdateWindow.Start != "12:00" {
		t.Fatalf("override window: %+v", p.Schedule.UpdateWindow)
	}
}

func TestADR41UnknownUpdateWindowKeyIsStillRefused(t *testing.T) {
	w := seed(t)
	_, _, err := w.s.SetDeviceOverride(w.ctx, ScopeAll(), w.devA.ID, OverrideInput{
		Patch: json.RawMessage(`{"schedule":{"update_window":{"start":"22:00","end":"05:00","days":"weekdays"}}}`), Reason: "typo"}, w.actor())
	fe := fieldErrors(t, err)
	if len(fe) != 1 || fe[0].Field != "patch" || !strings.Contains(fe[0].Message, "schedule.update_window.days is not a policy field") {
		t.Fatalf("override: %+v", fe)
	}

	_, err = w.s.CreatePolicyAudited(w.ctx, ScopeAll(), PolicyInput{Scope: "template", Name: "Typo",
		Sections: sect("schedule", `{"update_window":{"from":"22:00"}}`)}, w.actor())
	fe = fieldErrors(t, err)
	if len(fe) != 1 || fe[0].Field != "schedule.update_window.from" {
		t.Fatalf("policy: %+v", fe)
	}
}

// TestADR41AnyTimeAtEachLevel records what "any time" (a nil window) means at
// each level of the composition, as the store behaves today; the editor is
// written to match it:
//   - default policy (complete form): leaving update_window out is any time;
//   - customer policy (sparse form): a null is stripped on save and means
//     "follow the default", so a customer policy cannot say any time over a
//     default that sets a window;
//   - device override (RFC 7396 merge patch): a null deletes the key, so an
//     override can say any time over a window set above it.
func TestADR41AnyTimeAtEachLevel(t *testing.T) {
	w := seed(t)
	def := must[PolicyRecord](t)(w.s.DefaultPolicy(w.ctx))
	setDefault := func(window string) {
		t.Helper()
		cur := must[PolicyRecord](t)(w.s.DefaultPolicy(w.ctx))
		secs := map[string]json.RawMessage{}
		for k, v := range cur.Sections {
			secs[k] = v
		}
		var sch map[string]any
		ok(t, json.Unmarshal(secs["schedule"], &sch))
		if window == "" {
			delete(sch, "update_window")
		} else {
			var wv any
			ok(t, json.Unmarshal([]byte(window), &wv))
			sch["update_window"] = wv
		}
		secs["schedule"] = must[json.RawMessage](t)(json.Marshal(sch))
		if _, _, err := w.previewAndUpdate(ScopeAll(), def.ID, prop(secs)); err != nil {
			t.Fatalf("default: %v", err)
		}
	}
	window := func(dev Device) *policy.UpdateWindow {
		t.Helper()
		p, _, _, err := w.s.AgentEffectivePolicy(w.ctx, dev.ID)
		ok(t, err)
		return p.Schedule.UpdateWindow
	}

	// Default level: a window, then left out again, which is any time.
	setDefault(`{"start":"01:00","end":"03:00"}`)
	if got := window(w.devB); got == nil {
		t.Fatal("default window not applied")
	}
	setDefault("")
	if got := window(w.devB); got != nil {
		t.Fatalf("default without a window is any time: %+v", got)
	}

	// Customer level over a default window: a null is stripped and the
	// default's window shows through. Any time cannot be said here.
	setDefault(`{"start":"01:00","end":"03:00"}`)
	tpl := w.template("Any time please", sect("schedule", `{"update_window":null}`))
	if !isEmptyObject(tpl.Sections["schedule"]) {
		t.Fatalf("the null is stripped on save, nothing is stored: %s", tpl.Sections["schedule"])
	}
	w.assign(w.custA.ID, tpl.ID)
	if got := window(w.devA); got == nil || got.Start != "01:00" {
		t.Fatalf("a customer policy cannot say any time over a default window: %+v", got)
	}

	// Device level over a customer window: a null in the override deletes the
	// key and the device updates at any time.
	setDefault("")
	tpl2 := w.template("Night", sect("schedule", `{"update_window":{"start":"22:00","end":"05:00"}}`))
	w.assign(w.custA.ID, tpl2.ID)
	if got := window(w.devA); got == nil || got.Start != "22:00" {
		t.Fatalf("customer window: %+v", got)
	}
	if _, _, err := w.s.SetDeviceOverride(w.ctx, ScopeAll(), w.devA.ID, OverrideInput{
		Patch: json.RawMessage(`{"schedule":{"update_window":null}}`), Reason: "updates at any time"}, w.actor()); err != nil {
		t.Fatalf("override null: %v", err)
	}
	if got := window(w.devA); got != nil {
		t.Fatalf("an override null is any time: %+v", got)
	}
}
