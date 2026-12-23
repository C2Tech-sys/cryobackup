package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const (
	hexA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hexB = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// testKey is a fixed key from a fixed seed, so failures are reproducible.
func testKey(t testing.TB, seedByte byte) (ed25519.PrivateKey, PublicKey) {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seedByte}, ed25519.SeedSize))
	pub, err := NewPublicKey(priv.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

func okManifest() Manifest {
	return Manifest{
		Format: ManifestFormat, Product: Product, Version: "0.5.0",
		ReleasedAt:      time.Date(2026, 12, 22, 18, 30, 0, 0, time.UTC),
		MinWindowsBuild: 10240, ResticVersion: "0.19.1", ResticSHA256: hexA,
		Artifacts: []Artifact{{Name: "CryoBackup-0.5.0.msi", Kind: ArtifactKindMSI, Size: 31457280, SHA256: hexB}},
		Notes:     "First release with the updater.",
	}
}

func okManifestBytes(t testing.TB) []byte {
	t.Helper()
	b, err := okManifest().Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// okDoc is the manifest as a generic JSON object, for tests that change one key.
func okDoc(t testing.TB) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(okManifestBytes(t), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func encode(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func wantField(t *testing.T, err error, field string) {
	t.Helper()
	var me *ManifestError
	if !errors.As(err, &me) {
		t.Fatalf("err = %v, want a *ManifestError on %q", err, field)
	}
	if !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("errors.Is(%v, ErrManifestInvalid) = false", err)
	}
	if me.Field != field {
		t.Errorf("field = %q (%s), want %q", me.Field, me.Problem, field)
	}
}

func TestParseVersion(t *testing.T) {
	good := map[string]Version{
		"0.0.0": {0, 0, 0}, "0.5.0": {0, 5, 0}, "1.2.3": {1, 2, 3}, "10.20.30": {10, 20, 30},
		"99999.99999.99999": {99999, 99999, 99999},
	}
	for s, want := range good {
		got, err := ParseVersion(s)
		if err != nil || got != want {
			t.Errorf("ParseVersion(%q) = %v, %v; want %v", s, got, err, want)
		}
		if got.String() != s || !IsRelease(s) {
			t.Errorf("%q: String() = %q, IsRelease = %v", s, got.String(), IsRelease(s))
		}
	}
	bad := []string{
		"", "dev", "v0.3.0-12-gabc", "0.0.0.217", "v1.2.3", "1.2", "1.2.3.4", "1.2.3-rc1", "1.2.3+build",
		"01.2.3", "1.02.3", "1.2.03", "00.0.0", "100000.0.0", "1.2.-3", "1.2.+3", " 1.2.3", "1.2.3 ", "1..3",
		"1.2.3\n", "a.b.c", "1.2.3.", ".1.2.3", "１.2.3", "999999.0.0",
	}
	for _, s := range bad {
		if _, err := ParseVersion(s); err == nil {
			t.Errorf("ParseVersion(%q) accepted a non-release", s)
		} else if s != "" && strings.Contains(err.Error(), s) {
			t.Errorf("the error repeats the input: %v", err)
		}
		if IsRelease(s) {
			t.Errorf("IsRelease(%q) = true", s)
		}
	}
}

func TestCompare(t *testing.T) {
	v := func(s string) Version {
		x, err := ParseVersion(s)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	cases := []struct {
		a, b string
		want int
	}{
		{"1.2.3", "1.2.3", 0}, {"1.2.3", "1.2.4", -1}, {"1.2.10", "1.2.9", 1}, {"1.10.0", "1.9.99", 1},
		{"2.0.0", "1.99999.99999", 1}, {"0.4.2", "0.5.0", -1}, {"0.0.0", "0.0.1", -1},
	}
	for _, c := range cases {
		if got := Compare(v(c.a), v(c.b)); got != c.want {
			t.Errorf("Compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := Compare(v(c.b), v(c.a)); got != -c.want {
			t.Errorf("Compare(%s, %s) = %d, want %d", c.b, c.a, got, -c.want)
		}
	}
}

func TestParseManifestAcceptsTheMarshalledForm(t *testing.T) {
	b := okManifestBytes(t)
	m, err := ParseManifest(b)
	if err != nil {
		t.Fatalf("ParseManifest: %v\n%s", err, b)
	}
	want := okManifest()
	if m.Version != want.Version || !m.ReleasedAt.Equal(want.ReleasedAt) || m.ReleasedAt.Location() != time.UTC ||
		len(m.Artifacts) != 1 || m.Artifacts[0] != want.Artifacts[0] || m.Notes != want.Notes {
		t.Errorf("decoded %+v, want %+v", m, want)
	}
	if a, ok := m.MSI(); !ok || a.Name != "CryoBackup-0.5.0.msi" {
		t.Errorf("MSI() = %+v, %v", a, ok)
	}
	// The ring is not part of the manifest (ADR 0041 decision 9).
	for _, k := range []string{"channel", "ring"} {
		if bytes.Contains(b, []byte(`"`+k+`"`)) {
			t.Errorf("the manifest names a %s: %s", k, b)
		}
	}
	// notes is optional; a fraction of a second is allowed.
	d := okDoc(t)
	delete(d, "notes")
	d["released_at"] = "2026-12-22T18:30:00.25Z"
	if _, err := ParseManifest(encode(t, d)); err != nil {
		t.Errorf("without notes, fractional time: %v", err)
	}
}

func TestParseManifestRefusesEveryBadField(t *testing.T) {
	type edit func(d map[string]any)
	art := func(f func(a map[string]any)) edit {
		return func(d map[string]any) { f(d["artifacts"].([]any)[0].(map[string]any)) }
	}
	set := func(k string, v any) edit { return func(d map[string]any) { d[k] = v } }
	del := func(k string) edit { return func(d map[string]any) { delete(d, k) } }
	cases := []struct {
		name  string
		edit  edit
		field string
	}{
		{"format 2", set("format", 2), "format"},
		{"format 0", set("format", 0), "format"},
		{"format string", set("format", "1"), "format"},
		{"format fraction", set("format", 1.5), "format"},
		{"format missing", del("format"), "format"},
		{"format null", set("format", nil), "format"},
		{"product other", set("product", "cryobackup-console"), "product"},
		{"product case", set("product", "CryoBackup-Agent"), "product"},
		{"product missing", del("product"), "product"},
		{"version dev", set("version", "dev"), "version"},
		{"version describe", set("version", "v0.3.0-12-gabc"), "version"},
		{"version four parts", set("version", "0.0.0.217"), "version"},
		{"version leading zero", set("version", "0.05.0"), "version"},
		{"version missing", del("version"), "version"},
		{"version number", set("version", 5), "version"},
		{"released_at offset", set("released_at", "2026-12-22T12:30:00-06:00"), "released_at"},
		{"released_at no zone", set("released_at", "2026-12-22T18:30:00"), "released_at"},
		{"released_at date only", set("released_at", "2026-12-22"), "released_at"},
		{"released_at garbage", set("released_at", "yesterday"), "released_at"},
		{"released_at before 2000", set("released_at", "1999-12-31T23:59:59Z"), "released_at"},
		{"released_at missing", del("released_at"), "released_at"},
		{"min_windows_build 0", set("min_windows_build", 0), "min_windows_build"},
		{"min_windows_build negative", set("min_windows_build", -1), "min_windows_build"},
		{"min_windows_build missing", del("min_windows_build"), "min_windows_build"},
		{"restic_version dev", set("restic_version", "0.19.1-dev"), "restic_version"},
		{"restic_version empty", set("restic_version", ""), "restic_version"},
		{"restic_version missing", del("restic_version"), "restic_version"},
		{"restic_sha256 upper", set("restic_sha256", strings.ToUpper(hexA)), "restic_sha256"},
		{"restic_sha256 short", set("restic_sha256", hexA[:63]), "restic_sha256"},
		{"restic_sha256 long", set("restic_sha256", hexA+"a"), "restic_sha256"},
		{"restic_sha256 missing", del("restic_sha256"), "restic_sha256"},
		{"artifacts empty", set("artifacts", []any{}), "artifacts"},
		{"artifacts two", func(d map[string]any) {
			a := d["artifacts"].([]any)
			d["artifacts"] = append(a, a[0])
		}, "artifacts"},
		{"artifacts object", set("artifacts", map[string]any{}), "artifacts"},
		{"artifacts null", set("artifacts", nil), "artifacts"},
		{"artifacts missing", del("artifacts"), "artifacts"},
		{"artifact not an object", set("artifacts", []any{"x.msi"}), "artifacts[0]"},
		{"artifact unknown key", art(func(a map[string]any) { a["url"] = "https://example.invalid/x.msi" }), "artifacts[0]"},
		{"name path", art(func(a map[string]any) { a["name"] = `..\evil.msi` }), "artifacts[0].name"},
		{"name slash", art(func(a map[string]any) { a["name"] = "dir/x.msi" }), "artifacts[0].name"},
		{"name space", art(func(a map[string]any) { a["name"] = "Cryo Backup.msi" }), "artifacts[0].name"},
		{"name exe", art(func(a map[string]any) { a["name"] = "CryoBackup.exe" }), "artifacts[0].name"},
		{"name upper ext", art(func(a map[string]any) { a["name"] = "CryoBackup.MSI" }), "artifacts[0].name"},
		{"name only ext", art(func(a map[string]any) { a["name"] = ".msi" }), "artifacts[0].name"},
		{"name dot", art(func(a map[string]any) { a["name"] = "." }), "artifacts[0].name"},
		{"name dotdot", art(func(a map[string]any) { a["name"] = ".." }), "artifacts[0].name"},
		{"name empty", art(func(a map[string]any) { a["name"] = "" }), "artifacts[0].name"},
		{"name too long", art(func(a map[string]any) { a["name"] = strings.Repeat("a", 125) + ".msi" }), "artifacts[0].name"},
		{"name missing", art(func(a map[string]any) { delete(a, "name") }), "artifacts[0].name"},
		{"kind exe", art(func(a map[string]any) { a["kind"] = "exe" }), "artifacts[0].kind"},
		{"kind missing", art(func(a map[string]any) { delete(a, "kind") }), "artifacts[0].kind"},
		{"size 0", art(func(a map[string]any) { a["size"] = 0 }), "artifacts[0].size"},
		{"size negative", art(func(a map[string]any) { a["size"] = -5 }), "artifacts[0].size"},
		{"size over 256 MiB", art(func(a map[string]any) { a["size"] = MaxArtifactSize + 1 }), "artifacts[0].size"},
		{"size missing", art(func(a map[string]any) { delete(a, "size") }), "artifacts[0].size"},
		{"size null", art(func(a map[string]any) { a["size"] = nil }), "artifacts[0].size"},
		{"sha256 upper", art(func(a map[string]any) { a["sha256"] = strings.ToUpper(hexB) }), "artifacts[0].sha256"},
		{"sha256 short", art(func(a map[string]any) { a["sha256"] = hexB[:10] }), "artifacts[0].sha256"},
		{"sha256 missing", art(func(a map[string]any) { delete(a, "sha256") }), "artifacts[0].sha256"},
		{"notes too long", set("notes", strings.Repeat("n", MaxNotesLen+1)), "notes"},
		{"notes newline", set("notes", "two\nlines"), "notes"},
		{"notes null", set("notes", nil), "notes"},
		{"notes object", set("notes", map[string]any{}), "notes"},
		{"unknown top-level key", set("channel", "pilot"), "manifest"},
		{"key case", func(d map[string]any) { d["Version"] = d["version"]; delete(d, "version") }, "manifest"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := okDoc(t)
			c.edit(d)
			_, err := ParseManifest(encode(t, d))
			wantField(t, err, c.field)
		})
	}
	// The longest allowed name and notes pass.
	d := okDoc(t)
	d["artifacts"].([]any)[0].(map[string]any)["name"] = strings.Repeat("a", 124) + ".msi"
	d["notes"] = strings.Repeat("n", MaxNotesLen)
	d["artifacts"].([]any)[0].(map[string]any)["size"] = MaxArtifactSize
	if _, err := ParseManifest(encode(t, d)); err != nil {
		t.Errorf("limits: %v", err)
	}
}

// A JSON type error names the field in the documented form, indices in
// brackets, not encoding/json's "artifacts.0.size".
func TestTypeErrorsUseTheDocumentedPath(t *testing.T) {
	for _, c := range []struct {
		field string
		value any
		want  string
	}{
		{"size", "big", "artifacts[0].size"},
		{"size", 1.5, "artifacts[0].size"},
		{"size", true, "artifacts[0].size"},
		{"name", 5, "artifacts[0].name"},
	} {
		d := okDoc(t)
		d["artifacts"].([]any)[0].(map[string]any)[c.field] = c.value
		_, err := ParseManifest(encode(t, d))
		wantField(t, err, c.want)
	}
	d := okDoc(t)
	d["min_windows_build"] = "10240"
	_, err := ParseManifest(encode(t, d))
	wantField(t, err, "min_windows_build")

	// The index is the walker's own, not the Go release's: a type error in
	// the second artifact names artifacts[1], before the one-artifact rule.
	d = okDoc(t)
	second := map[string]any{"name": "B.msi", "kind": "msi", "size": "big", "sha256": hexB}
	d["artifacts"] = append(d["artifacts"].([]any), second)
	_, err = ParseManifest(encode(t, d))
	wantField(t, err, "artifacts[1].size")

	// Numbers encoding/json would not put into an int: written as raw text.
	good := string(okManifestBytes(t))
	for _, c := range []struct{ from, to, field string }{
		{`"size": 31457280`, `"size": 3.1e7`, "artifacts[0].size"},
		{`"size": 31457280`, `"size": 31457280.0`, "artifacts[0].size"},
		{`"size": 31457280`, `"size": 99999999999999999999`, "artifacts[0].size"},
		{`"format": 1`, `"format": 1e0`, "format"},
		{`"format": 1`, `"format": true`, "format"},
		{`"min_windows_build": 10240`, `"min_windows_build": 1.024e4`, "min_windows_build"},
		{`"version": "0.5.0"`, `"version": 5`, "version"},
		{`"product": "cryobackup-agent"`, `"product": false`, "product"},
		{`"notes": "First release with the updater."`, `"notes": 7`, "notes"},
		{`"kind": "msi"`, `"kind": 1`, "artifacts[0].kind"},
		{`"sha256": "` + hexB + `"`, `"sha256": 0`, "artifacts[0].sha256"},
	} {
		if !strings.Contains(good, c.from) {
			t.Fatalf("fixture has no %q", c.from)
		}
		_, err := ParseManifest([]byte(strings.Replace(good, c.from, c.to, 1)))
		wantField(t, err, c.field)
	}
	// A negative integer is the right type; its range is Validate's to refuse.
	_, err = ParseManifest([]byte(strings.Replace(good, `"size": 31457280`, `"size": -1`, 1)))
	wantField(t, err, "artifacts[0].size")
	if me := (*ManifestError)(nil); errors.As(err, &me) && me.Problem == "has the wrong JSON type" {
		t.Errorf("a negative size was reported as a type error")
	}
}

func TestParseManifestRefusesBadDocuments(t *testing.T) {
	good := okManifestBytes(t)
	inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(string(good)), "}"))
	cases := []struct {
		name string
		doc  string
	}{
		{"empty", ""},
		{"array", "[]"},
		{"string", `"x"`},
		{"null", "null"},
		{"trailing object", string(good) + "{}"},
		{"trailing garbage", string(good) + "x"},
		{"two documents", string(good) + string(good)},
		{"duplicate key", inner + `, "version": "9.9.9"}`},
		{"duplicate artifact key", strings.Replace(string(good), `"kind": "msi",`, `"kind": "msi", "kind": "msi",`, 1)},
		{"truncated", string(good[:len(good)/2])},
		{"BOM", "\xef\xbb\xbf" + string(good)},
		{"invalid UTF-8", strings.Replace(string(good), "First", "Fi\xffrst", 1)},
		{"oversize", string(good) + strings.Repeat(" ", MaxManifestSize)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseManifest([]byte(c.doc))
			if !errors.Is(err, ErrManifestInvalid) {
				t.Fatalf("err = %v, want manifest invalid", err)
			}
		})
	}
	// Whitespace around the object is not trailing data.
	if _, err := ParseManifest([]byte("\n  " + string(good) + "\n\n")); err != nil {
		t.Errorf("surrounding whitespace: %v", err)
	}
	// A duplicate key is refused even with the same value.
	if _, err := ParseManifest([]byte(inner + `, "format": 1}`)); err == nil {
		t.Error("duplicate format accepted")
	}
}

func TestManifestErrorsNeverRepeatTheValue(t *testing.T) {
	d := okDoc(t)
	d["version"] = "SECRET-VALUE-1"
	_, err := ParseManifest(encode(t, d))
	if err == nil || strings.Contains(err.Error(), "SECRET-VALUE") {
		t.Errorf("err = %v", err)
	}
	d = okDoc(t)
	d["SECRET-KEY"] = 1
	_, err = ParseManifest(encode(t, d))
	if err == nil || strings.Contains(err.Error(), "SECRET-KEY") {
		t.Errorf("err = %v", err)
	}
}

func TestMarshalRefusesAnInvalidManifest(t *testing.T) {
	m := okManifest()
	m.ReleasedAt = m.ReleasedAt.In(time.FixedZone("CST", -6*3600))
	if _, err := m.Marshal(); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("non-UTC released_at: %v", err)
	}
	m = okManifest()
	m.Artifacts = nil
	if _, err := m.Marshal(); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("no artifacts: %v", err)
	}
}

func TestPublicKeyStrings(t *testing.T) {
	_, pub := testKey(t, 1)
	s := pub.String()
	if !strings.HasPrefix(s, "cryo-release-ed25519:"+pub.ID+":") || len(pub.ID) != 16 {
		t.Fatalf("String() = %q", s)
	}
	sum := sha256.Sum256(pub.Key)
	if want := hex.EncodeToString(sum[:8]); pub.ID != want {
		t.Errorf("ID = %s, want %s", pub.ID, want)
	}
	back, err := ParsePublicKey(s)
	if err != nil || back.ID != pub.ID || !back.Key.Equal(pub.Key) {
		t.Fatalf("ParsePublicKey round trip: %v, %v", back, err)
	}
	_, other := testKey(t, 2)
	b64 := base64.StdEncoding.EncodeToString(pub.Key)
	bad := []string{
		"",
		"cryo-release-ed25519:" + other.ID + ":" + b64, // id of another key
		"cryo-release-ed25519:" + strings.ToUpper(pub.ID) + ":" + b64,
		"cryo-release-ed25519:" + pub.ID[:15] + ":" + b64,
		"cryo-release-ed25519:" + pub.ID + ":" + strings.TrimRight(b64, "="), // unpadded
		"cryo-release-ed25519:" + pub.ID + ":" + base64.StdEncoding.EncodeToString(append(pub.Key, 0)),
		"cryo-release-ed25519:" + pub.ID + ":" + base64.StdEncoding.EncodeToString(pub.Key[:31]),
		"ed25519:" + pub.ID + ":" + b64,
		"cryo-release-ed25519:" + pub.ID + ":" + b64 + ":",
		" " + s,
		s + "\n",
	}
	for _, b := range bad {
		if _, err := ParsePublicKey(b); err == nil {
			t.Errorf("ParsePublicKey(%q) accepted", b)
		}
	}
}

func TestParseTrustedKeys(t *testing.T) {
	_, a := testKey(t, 1)
	_, b := testKey(t, 2)
	for _, empty := range []string{"", " ", "\t"} {
		keys, err := ParseTrustedKeys(empty)
		if err != nil || len(keys) != 0 {
			t.Errorf("ParseTrustedKeys(%q) = %v, %v; want no keys, no error", empty, keys, err)
		}
	}
	keys, err := ParseTrustedKeys(a.String() + ", " + b.String())
	if err != nil || len(keys) != 2 || keys[0].ID != a.ID || keys[1].ID != b.ID {
		t.Fatalf("two keys: %v, %v", keys, err)
	}
	for name, s := range map[string]string{
		"duplicate":       a.String() + "," + a.String(),
		"empty entry":     a.String() + ",," + b.String(),
		"trailing comma":  a.String() + ",",
		"leading comma":   "," + a.String(),
		"malformed entry": a.String() + ",cryo-release-ed25519:nope",
	} {
		if _, err := ParseTrustedKeys(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSignAndVerify(t *testing.T) {
	priv, pub := testKey(t, 1)
	_, other := testKey(t, 2)
	b := okManifestBytes(t)
	sig, err := Sign(priv, b)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sig, "ed25519:"+pub.ID+":") {
		t.Fatalf("signature string %q", sig)
	}
	// The signature covers the domain prefix and the exact bytes.
	_, raw, err := ParseSignature(sig)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(pub.Key, append([]byte("cryobackup release manifest v1\n"), b...), raw) {
		t.Error("the signature is not over the domain prefix and the manifest bytes")
	}
	if ed25519.Verify(pub.Key, b, raw) {
		t.Error("the signature verifies over the bare manifest: the domain prefix is missing")
	}

	m, err := Verify([]PublicKey{other, pub}, b, sig)
	if err != nil || m.Version != "0.5.0" {
		t.Fatalf("Verify: %+v, %v", m, err)
	}
	if _, err := Verify([]PublicKey{pub}, b, sig+"\n"); err != nil {
		t.Errorf("a trailing newline on the signature: %v", err)
	}

	t.Run("tampered byte", func(t *testing.T) {
		for _, i := range []int{0, len(b) / 2, len(b) - 2} {
			c := append([]byte(nil), b...)
			c[i] ^= 0x01
			if _, err := Verify([]PublicKey{pub}, c, sig); !errors.Is(err, ErrSignatureInvalid) {
				t.Errorf("byte %d flipped: %v", i, err)
			}
		}
	})
	t.Run("re-encoded manifest", func(t *testing.T) {
		var v any
		_ = json.Unmarshal(b, &v)
		compact := encode(t, v) // same content, different bytes
		if _, err := Verify([]PublicKey{pub}, compact, sig); !errors.Is(err, ErrSignatureInvalid) {
			t.Errorf("re-encoded: %v", err)
		}
	})
	t.Run("unknown key id", func(t *testing.T) {
		if _, err := Verify([]PublicKey{other}, b, sig); !errors.Is(err, ErrUnknownKey) {
			t.Errorf("err = %v, want ErrUnknownKey", err)
		}
		if _, err := Verify(nil, b, sig); !errors.Is(err, ErrUnknownKey) {
			t.Errorf("no trusted keys: %v", err)
		}
	})
	t.Run("a PublicKey whose ID lies selects nothing", func(t *testing.T) {
		liar := PublicKey{ID: pub.ID, Key: other.Key}
		if _, err := Verify([]PublicKey{liar}, b, sig); !errors.Is(err, ErrUnknownKey) {
			t.Errorf("err = %v, want ErrUnknownKey", err)
		}
	})
	t.Run("known key, bad signature", func(t *testing.T) {
		otherPriv, _ := testKey(t, 2)
		forged := signRaw(otherPriv, b)
		_, fraw, _ := ParseSignature(forged)
		relabelled := "ed25519:" + pub.ID + ":" + base64.StdEncoding.EncodeToString(fraw)
		if _, err := Verify([]PublicKey{pub}, b, relabelled); !errors.Is(err, ErrSignatureInvalid) {
			t.Errorf("err = %v, want ErrSignatureInvalid", err)
		}
		zero := "ed25519:" + pub.ID + ":" + base64.StdEncoding.EncodeToString(make([]byte, 64))
		if _, err := Verify([]PublicKey{pub}, b, zero); !errors.Is(err, ErrSignatureInvalid) {
			t.Errorf("zero signature: %v", err)
		}
	})
	t.Run("malformed signature strings", func(t *testing.T) {
		b64 := base64.StdEncoding.EncodeToString(raw)
		for _, s := range []string{
			"", "ed25519", "ed25519:" + pub.ID, "ed448:" + pub.ID + ":" + b64,
			"ed25519:" + strings.ToUpper(pub.ID) + ":" + b64, "ed25519:" + pub.ID + ":" + b64[:20],
			"ed25519:" + pub.ID + ":" + strings.TrimRight(b64, "="), "ed25519:" + pub.ID + ":" + b64 + ":x",
			"ed25519:" + pub.ID + ":!!!!",
		} {
			if _, err := Verify([]PublicKey{pub}, b, s); !errors.Is(err, ErrSignatureInvalid) {
				t.Errorf("Verify with %q: %v, want ErrSignatureInvalid", s, err)
			}
		}
	})
	t.Run("signed but invalid manifest", func(t *testing.T) {
		d := okDoc(t)
		d["version"] = "dev"
		bad := encode(t, d)
		if _, err := Sign(priv, bad); !errors.Is(err, ErrManifestInvalid) {
			t.Errorf("Sign of an invalid manifest: %v", err)
		}
		_, err := Verify([]PublicKey{pub}, bad, signRaw(priv, bad))
		wantField(t, err, "version")
		trailing := append(append([]byte(nil), b...), []byte("{}")...)
		_, err = Verify([]PublicKey{pub}, trailing, signRaw(priv, trailing))
		wantField(t, err, "manifest")
	})
	t.Run("oversize", func(t *testing.T) {
		big := append(append([]byte(nil), b...), bytes.Repeat([]byte(" "), MaxManifestSize)...)
		_, err := Verify([]PublicKey{pub}, big, signRaw(priv, big))
		wantField(t, err, "manifest")
	})
	t.Run("the signature is checked before the manifest is decoded", func(t *testing.T) {
		// Unsigned garbage must be a signature failure, not a parse failure.
		if _, err := Verify([]PublicKey{pub}, []byte("not json"), sig); !errors.Is(err, ErrSignatureInvalid) {
			t.Errorf("err = %v, want ErrSignatureInvalid", err)
		}
	})
	t.Run("Sign refuses a bad key", func(t *testing.T) {
		if _, err := Sign(priv[:10], b); err == nil {
			t.Error("short key accepted")
		}
	})
}

// The three verification errors are distinct, so the agent's reason codes
// map one to one.
func TestVerificationErrorsAreDistinct(t *testing.T) {
	var me error = &ManifestError{Field: "x", Problem: "y"}
	if errors.Is(ErrUnknownKey, ErrSignatureInvalid) || errors.Is(ErrSignatureInvalid, ErrUnknownKey) ||
		errors.Is(me, ErrUnknownKey) || errors.Is(me, ErrSignatureInvalid) ||
		errors.Is(ErrUnknownKey, ErrManifestInvalid) || errors.Is(ErrSignatureInvalid, ErrManifestInvalid) {
		t.Error("verification errors overlap")
	}
}
