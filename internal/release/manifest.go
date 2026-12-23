package release

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Manifest constants (format 1).
const (
	// ManifestFormat is the only manifest format this package reads and writes.
	ManifestFormat = 1
	// Product is the only product a manifest may name.
	Product = "cryobackup-agent"
	// ArtifactKindMSI is the only artifact kind of format 1: the agent's MSI,
	// installed by Windows Installer (ADR 0041 decision 1).
	ArtifactKindMSI = "msi"
	// MaxManifestSize caps the manifest's encoded size. A real manifest is
	// well under 1 KiB; the cap keeps a hostile one from costing memory.
	MaxManifestSize = 64 << 10
	// MaxArtifactSize caps an artifact's size. The agent MSI with restic
	// inside is about 30 MiB; the cap bounds what an agent will download.
	MaxArtifactSize = 256 << 20
	// MaxNotesLen caps Manifest.Notes, in bytes.
	MaxNotesLen = 512
	// MaxArtifactNameLen caps Artifact.Name, in bytes.
	MaxArtifactNameLen = 128
)

// Manifest is a signed release manifest, format 1 (ADR 0041 decision 2). It
// names what is installed, never who receives it: the ring is not in it.
type Manifest struct {
	// Format is ManifestFormat.
	Format int `json:"format"`
	// Product is Product.
	Product string `json:"product"`
	// Version is the release version, strict X.Y.Z (ParseVersion).
	Version string `json:"version"`
	// ReleasedAt is when the release was signed, UTC, RFC 3339 on the wire
	// ("Z" offset; a fraction of a second is allowed).
	ReleasedAt time.Time `json:"released_at"`
	// MinWindowsBuild is the lowest Windows build number the MSI installs on
	// (the MSI's own launch condition; 10240 is Windows 10 1507).
	MinWindowsBuild int `json:"min_windows_build"`
	// ResticVersion is the version of the restic.exe inside the MSI, X.Y.Z.
	ResticVersion string `json:"restic_version"`
	// ResticSHA256 is that restic.exe's SHA-256, 64 lowercase hex characters.
	ResticSHA256 string `json:"restic_sha256"`
	// Artifacts lists the files of the release: exactly one in format 1, the MSI.
	Artifacts []Artifact `json:"artifacts"`
	// Notes is an optional one-line summary for the console's Releases page:
	// at most MaxNotesLen bytes, valid UTF-8, no control characters.
	Notes string `json:"notes,omitempty"`
}

// Artifact is one file of a release.
type Artifact struct {
	// Name is the file name the console serves it under and the agent saves
	// it as: 1 to 128 of A-Z a-z 0-9 . _ -, ending in ".msi" with at least
	// one character before it.
	Name string `json:"name"`
	// Kind is ArtifactKindMSI.
	Kind string `json:"kind"`
	// Size is the exact size in bytes, 1 to MaxArtifactSize.
	Size int64 `json:"size"`
	// SHA256 is the file's SHA-256, 64 lowercase hex characters.
	SHA256 string `json:"sha256"`
}

// MSI returns the manifest's MSI artifact. A manifest that validated has
// exactly one, so ok is false only for a Manifest that was never validated.
func (m Manifest) MSI() (Artifact, bool) {
	if len(m.Artifacts) != 1 || m.Artifacts[0].Kind != ArtifactKindMSI {
		return Artifact{}, false
	}
	return m.Artifacts[0], true
}

// ErrManifestInvalid is matched (errors.Is) by every *ManifestError.
var ErrManifestInvalid = errors.New("release manifest invalid")

// ManifestError says which field of a manifest is wrong and why. Field is
// the JSON path ("version", "artifacts[0].sha256"), or "manifest" for the
// document as a whole. Problem is a fixed phrase: it never repeats the
// offending value. It maps onto the update failure reason manifest_invalid.
type ManifestError struct {
	Field   string
	Problem string
}

// Error renders the problem as "release manifest: <field>: <problem>".
func (e *ManifestError) Error() string {
	return "release manifest: " + e.Field + ": " + e.Problem
}

// Is makes errors.Is(err, ErrManifestInvalid) true for every ManifestError.
func (e *ManifestError) Is(target error) bool { return target == ErrManifestInvalid }

func manifestErr(field, problem string) error { return &ManifestError{Field: field, Problem: problem} }

var (
	artifactNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	// manifestKeys and artifactKeys are the exact JSON keys of format 1, and
	// whether each is required.
	manifestKeys = map[string]bool{
		"format": true, "product": true, "version": true, "released_at": true, "min_windows_build": true,
		"restic_version": true, "restic_sha256": true, "artifacts": true, "notes": false,
	}
	artifactKeys = map[string]bool{"name": true, "kind": true, "size": true, "sha256": true}
	// manifestTypes and artifactTypes are the JSON type of each key's value.
	// checkShape enforces them while it knows the path, so a type error is
	// reported as "artifacts[0].size" on every Go release: what
	// json.UnmarshalTypeError.Field holds differs between releases (Go 1.27
	// adds array indices, Go 1.26 does not).
	manifestTypes = map[string]valueType{
		"format": typeInt, "product": typeString, "version": typeString, "released_at": typeString,
		"min_windows_build": typeInt, "restic_version": typeString, "restic_sha256": typeString, "notes": typeString,
	}
	artifactTypes = map[string]valueType{"name": typeString, "kind": typeString, "size": typeInt64, "sha256": typeString}
	// manifestKeyOrder is the order in which missing keys are reported.
	manifestKeyOrder = []string{"format", "product", "version", "released_at", "min_windows_build", "restic_version", "restic_sha256", "artifacts"}
	artifactKeyOrder = []string{"name", "kind", "size", "sha256"}
)

// manifestWire is the decoding form: released_at stays a string so its UTC
// "Z" form can be checked (time.Time would accept any offset).
type manifestWire struct {
	Format          int        `json:"format"`
	Product         string     `json:"product"`
	Version         string     `json:"version"`
	ReleasedAt      string     `json:"released_at"`
	MinWindowsBuild int        `json:"min_windows_build"`
	ResticVersion   string     `json:"restic_version"`
	ResticSHA256    string     `json:"restic_sha256"`
	Artifacts       []Artifact `json:"artifacts"`
	Notes           string     `json:"notes"`
}

// ParseManifest decodes and validates a manifest strictly: at most
// MaxManifestSize bytes of valid UTF-8 holding exactly one JSON object whose
// keys are exactly those of format 1 (case included; no unknown key, no
// duplicate, no null), with nothing after it, and every field valid. Any
// failure is a *ManifestError.
//
// ParseManifest does not check a signature: use Verify for bytes that came
// from anywhere but the operator's own signing step.
func ParseManifest(b []byte) (Manifest, error) {
	if len(b) > MaxManifestSize {
		return Manifest{}, manifestErr("manifest", "is larger than 64 KiB")
	}
	if !utf8.Valid(b) {
		return Manifest{}, manifestErr("manifest", "is not valid UTF-8")
	}
	if err := checkShape(b); err != nil {
		return Manifest{}, err
	}
	// checkShape has checked every value's type, so Unmarshal cannot fail
	// on a type; any error left is reported for the document as a whole.
	var w manifestWire
	if err := json.Unmarshal(b, &w); err != nil {
		return Manifest{}, manifestErr("manifest", "is not a valid JSON object")
	}
	m := Manifest{
		Format: w.Format, Product: w.Product, Version: w.Version, MinWindowsBuild: w.MinWindowsBuild,
		ResticVersion: w.ResticVersion, ResticSHA256: w.ResticSHA256, Artifacts: w.Artifacts, Notes: w.Notes,
	}
	// A time that does not parse, or has an offset other than Z, stays zero
	// and Validate reports it in field order.
	if t, err := time.Parse(time.RFC3339, w.ReleasedAt); err == nil && strings.HasSuffix(w.ReleasedAt, "Z") {
		m.ReleasedAt = t.UTC()
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// checkShape walks the JSON tokens of b and enforces the structural rules
// encoding/json does not: exact (case-sensitive) keys, no duplicates, every
// required key present, no null, each value of its key's JSON type (an
// integer that fits where a number belongs), one value and nothing after it.
func checkShape(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	invalid := manifestErr("manifest", "is not a valid JSON object")
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return manifestErr("manifest", "must be a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		key, err := objectKey(dec, manifestKeys, seen, "")
		if err != nil {
			return err
		}
		if key == "artifacts" {
			if err := checkArtifacts(dec); err != nil {
				return err
			}
			continue
		}
		if err := scalar(dec, key, manifestTypes[key]); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return invalid
	}
	for _, k := range manifestKeyOrder {
		if !seen[k] {
			return manifestErr(k, "is required")
		}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return manifestErr("manifest", "has data after the JSON object")
	}
	return nil
}

// checkArtifacts checks the artifacts array: objects with exactly the
// artifact keys.
func checkArtifacts(dec *json.Decoder) error {
	tok, err := dec.Token()
	switch {
	case err != nil:
		return manifestErr("manifest", "is not a valid JSON object")
	case tok == nil:
		return manifestErr("artifacts", "must not be null")
	case tok != json.Delim('['):
		return manifestErr("artifacts", "must be an array")
	}
	for i := 0; dec.More(); i++ {
		path := fmt.Sprintf("artifacts[%d]", i)
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			return manifestErr(path, "must be an object")
		}
		seen := map[string]bool{}
		for dec.More() {
			key, err := objectKey(dec, artifactKeys, seen, path+".")
			if err != nil {
				return err
			}
			if err := scalar(dec, path+"."+key, artifactTypes[key]); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return manifestErr("manifest", "is not a valid JSON object")
		}
		for _, k := range artifactKeyOrder {
			if !seen[k] {
				return manifestErr(path+"."+k, "is required")
			}
		}
	}
	if _, err := dec.Token(); err != nil { // the closing bracket
		return manifestErr("manifest", "is not a valid JSON object")
	}
	return nil
}

// objectKey reads one object key and checks it against allowed and seen.
// An unknown key is reported without its text (a fixed phrase only).
func objectKey(dec *json.Decoder, allowed, seen map[string]bool, prefix string) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", manifestErr("manifest", "is not a valid JSON object")
	}
	key, _ := tok.(string)
	if _, ok := allowed[key]; !ok {
		where := strings.TrimSuffix(prefix, ".")
		if where == "" {
			where = "manifest"
		}
		return "", manifestErr(where, "has an unknown field")
	}
	if seen[key] {
		return "", manifestErr(prefix+key, "appears more than once")
	}
	seen[key] = true
	return key, nil
}

// valueType is the JSON type a manifest key takes.
type valueType int

const (
	typeString valueType = iota
	typeInt              // a JSON integer that fits in an int
	typeInt64            // a JSON integer that fits in an int64
)

// scalar reads one value and checks that it is of type want. Integers are
// parsed the way encoding/json parses them into an int or int64 (base 10,
// no fraction, no exponent, within range), so Unmarshal accepts every value
// this lets through.
func scalar(dec *json.Decoder, path string, want valueType) error {
	tok, err := dec.Token()
	switch {
	case err != nil:
		return manifestErr("manifest", "is not a valid JSON object")
	case tok == nil:
		return manifestErr(path, "must not be null")
	}
	if _, ok := tok.(json.Delim); ok {
		return manifestErr(path, "must not be an object or an array")
	}
	wrong := manifestErr(path, "has the wrong JSON type")
	switch want {
	case typeString:
		if _, ok := tok.(string); !ok {
			return wrong
		}
	case typeInt, typeInt64:
		n, ok := tok.(json.Number) // dec.UseNumber is set
		if !ok {
			return wrong
		}
		bits := 64
		if want == typeInt {
			bits = strconv.IntSize
		}
		if _, err := strconv.ParseInt(string(n), 10, bits); err != nil {
			return wrong
		}
	}
	return nil
}

// Validate checks every field of m and returns the first problem as a
// *ManifestError, in field order. ParseManifest and Marshal call it.
func (m Manifest) Validate() error {
	switch {
	case m.Format != ManifestFormat:
		return manifestErr("format", "must be 1")
	case m.Product != Product:
		return manifestErr("product", "must be cryobackup-agent")
	case !IsRelease(m.Version):
		return manifestErr("version", "must be a release version X.Y.Z")
	case m.ReleasedAt.IsZero() || m.ReleasedAt.Location() != time.UTC || m.ReleasedAt.Year() < 2000 || m.ReleasedAt.Year() > 9999:
		return manifestErr("released_at", "must be a UTC RFC 3339 time (ending in Z) between the years 2000 and 9999")
	case m.MinWindowsBuild <= 0:
		return manifestErr("min_windows_build", "must be greater than 0")
	case !IsRelease(m.ResticVersion):
		return manifestErr("restic_version", "must be a version X.Y.Z")
	case !isLowerHex64(m.ResticSHA256):
		return manifestErr("restic_sha256", "must be 64 lowercase hex characters")
	case len(m.Artifacts) != 1:
		return manifestErr("artifacts", "must list exactly one artifact")
	}
	if err := m.Artifacts[0].validate("artifacts[0]"); err != nil {
		return err
	}
	switch {
	case len(m.Notes) > MaxNotesLen:
		return manifestErr("notes", "is longer than 512 bytes")
	case !utf8.ValidString(m.Notes) || hasControl(m.Notes):
		return manifestErr("notes", "must be one line of text without control characters")
	}
	return nil
}

func (a Artifact) validate(path string) error {
	switch {
	case !artifactNameRE.MatchString(a.Name) || a.Name == "." || a.Name == "..":
		return manifestErr(path+".name", "must be 1 to 128 of A-Z a-z 0-9 . _ -")
	case !strings.HasSuffix(a.Name, ".msi") || len(a.Name) == len(".msi"):
		return manifestErr(path+".name", "must be a file name ending in .msi")
	case a.Kind != ArtifactKindMSI:
		return manifestErr(path+".kind", "must be msi")
	case a.Size <= 0 || a.Size > MaxArtifactSize:
		return manifestErr(path+".size", "must be between 1 byte and 256 MiB")
	case !isLowerHex64(a.SHA256):
		return manifestErr(path+".sha256", "must be 64 lowercase hex characters")
	}
	return nil
}

// Marshal validates m and encodes it as indented JSON with a final newline,
// the form `cryo-release sign` writes. The bytes are what gets signed; any
// other valid encoding would verify just as well, because the signature
// covers bytes, not a canonical form.
func (m Manifest) Marshal() ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	if buf.Len() > MaxManifestSize {
		return nil, manifestErr("manifest", "is larger than 64 KiB")
	}
	return buf.Bytes(), nil
}

func isLowerHex64(s string) bool { return isLowerHexN(s, 64) }

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}
