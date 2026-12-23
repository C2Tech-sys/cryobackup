package releases

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// Fixture is a releases directory with one signing key. Keys are generated per test and never
// leave the test's temporary directory.
type Fixture struct {
	Dir  string
	Priv ed25519.PrivateKey
	Key  release.PublicKey
}

func newFixture(t *testing.T) *Fixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := release.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return &Fixture{Dir: t.TempDir(), Priv: priv, Key: k}
}

// add writes <stem>.manifest.json, its .sig and the MSI, and returns the manifest bytes.
func (f *Fixture) add(t *testing.T, stem, version string, msi []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(msi)
	m := release.Manifest{Format: release.ManifestFormat, Product: release.Product, Version: version,
		ReleasedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), MinWindowsBuild: 17763,
		ResticVersion: "0.18.1", ResticSHA256: strings.Repeat("c", 64),
		Artifacts: []release.Artifact{{Name: stem + ".msi", Kind: release.ArtifactKindMSI, Size: int64(len(msi)), SHA256: hex.EncodeToString(sum[:])}}}
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := release.Sign(f.Priv, raw)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, stem+ManifestSuffix, raw)
	f.write(t, stem+SignatureSuffix, []byte(sig+"\n"))
	f.write(t, stem+".msi", msi)
	return raw
}

func (f *Fixture) write(t *testing.T, name string, b []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.Dir, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *Fixture) scan(t *testing.T) map[string]Result {
	t.Helper()
	res, err := Scan(f.Dir, []release.PublicKey{f.Key})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Result{}
	for _, r := range res {
		out[r.File] = r
	}
	return out
}

func TestScanAcceptsASignedRelease(t *testing.T) {
	f := newFixture(t)
	msi := bytes.Repeat([]byte("MSI"), 1000)
	raw := f.add(t, "CryoBackup-0.5.0", "0.5.0", msi)
	f.write(t, "README.txt", []byte("not a manifest"))
	if err := os.Mkdir(filepath.Join(f.Dir, "old"), 0o700); err != nil {
		t.Fatal(err)
	}
	got := f.scan(t)
	if len(got) != 1 {
		t.Fatalf("results = %+v, want exactly the one manifest", got)
	}
	r := got["CryoBackup-0.5.0.manifest.json"]
	if !r.Accepted() || r.Reason != "" || r.Fingerprint == "" {
		t.Fatalf("result = %+v", r)
	}
	if !bytes.Equal(r.Release.Raw, raw) || r.Release.Manifest.Version != "0.5.0" || r.Release.ArtifactName != "CryoBackup-0.5.0.msi" ||
		strings.ContainsAny(r.Release.Signature, " \n") || !strings.HasPrefix(r.Release.Signature, "ed25519:"+f.Key.ID+":") {
		t.Fatalf("release = %+v", r.Release)
	}
	// Scan is a plain read: a second call gives the same answer and nothing on disk changed.
	again := f.scan(t)
	if again["CryoBackup-0.5.0.manifest.json"].Fingerprint != r.Fingerprint {
		t.Fatal("a second scan judged different content")
	}
}

func TestScanRejectsEachProblemWithItsReason(t *testing.T) {
	f := newFixture(t)
	msi := []byte("the real msi bytes")
	f.add(t, "nosig", "0.5.1", msi)
	os.Remove(filepath.Join(f.Dir, "nosig"+SignatureSuffix))

	other := newFixture(t)
	foreign := other.add(t, "foreign", "0.5.2", msi)
	f.write(t, "foreign"+ManifestSuffix, foreign)
	sig, _ := os.ReadFile(filepath.Join(other.Dir, "foreign"+SignatureSuffix))
	f.write(t, "foreign"+SignatureSuffix, sig)
	f.write(t, "foreign.msi", msi)

	raw := f.add(t, "tampered", "0.5.3", msi)
	f.write(t, "tampered"+ManifestSuffix, append(raw[:len(raw)-1:len(raw)-1], ' ', '\n')) // one byte added after signing

	f.add(t, "nomsi", "0.5.4", msi)
	os.Remove(filepath.Join(f.Dir, "nomsi.msi"))

	f.add(t, "short", "0.5.5", msi)
	f.write(t, "short.msi", msi[:len(msi)-1])

	f.add(t, "swapped", "0.5.6", msi)
	evil := append([]byte(nil), msi...)
	evil[0] ^= 1
	f.write(t, "swapped.msi", evil)

	f.write(t, "badsig"+ManifestSuffix, raw)
	f.write(t, "badsig"+SignatureSuffix, []byte("ed25519:not-a-signature\n"))

	// Larger than release.MaxManifestSize: refused before anything is verified.
	f.write(t, "huge"+ManifestSuffix, bytes.Repeat([]byte(" "), release.MaxManifestSize+1))
	f.write(t, "huge"+SignatureSuffix, sig)

	f.write(t, "emptysig"+ManifestSuffix, raw)
	f.write(t, "emptysig"+SignatureSuffix, bytes.Repeat([]byte("x"), 2000))

	got := f.scan(t)
	want := map[string]string{
		"nosig.manifest.json":    ReasonSignatureMissing,
		"foreign.manifest.json":  ReasonUnknownKey,
		"tampered.manifest.json": ReasonSignatureInvalid,
		"nomsi.manifest.json":    ReasonMSIMissing,
		"short.manifest.json":    ReasonSizeMismatch,
		"swapped.manifest.json":  ReasonHashMismatch,
		"badsig.manifest.json":   ReasonSignatureInvalid,
		"huge.manifest.json":     ReasonManifestInvalid,
		"emptysig.manifest.json": ReasonSignatureInvalid,
	}
	for file, reason := range want {
		r, ok := got[file]
		if !ok {
			t.Errorf("%s: no result", file)
			continue
		}
		if r.Accepted() || r.Reason != reason || r.Detail == "" {
			t.Errorf("%s: accepted %v reason %q detail %q, want %s", file, r.Accepted(), r.Reason, r.Detail, reason)
		}
		if r.Fingerprint == "" {
			t.Errorf("%s: no fingerprint", file)
		}
		// The detail never carries file contents.
		if strings.Contains(r.Detail, "ed25519:") || strings.Contains(r.Detail, "{") {
			t.Errorf("%s: detail repeats content: %q", file, r.Detail)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d results, want %d", len(got), len(want))
	}
}

// A manifest whose signature verifies but which names an MSI elsewhere: the artifact name rules
// (manifest validation) refuse a separator, so such a manifest is manifest_invalid with its
// field, and nothing outside the directory is opened.
func TestScanRefusesAnArtifactOutsideTheDirectory(t *testing.T) {
	f := newFixture(t)
	outside := filepath.Join(t.TempDir(), "elsewhere.msi")
	msi := []byte("outside")
	if err := os.WriteFile(outside, msi, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(msi)
	for _, name := range []string{"../elsewhere.msi", `..\elsewhere.msi`, outside, "sub/elsewhere.msi"} {
		raw := []byte(`{
  "format": 1,
  "product": "cryobackup-agent",
  "version": "0.6.0",
  "released_at": "2026-12-01T12:00:00Z",
  "min_windows_build": 17763,
  "restic_version": "0.18.1",
  "restic_sha256": "` + strings.Repeat("c", 64) + `",
  "artifacts": [
    {
      "name": ` + quote(name) + `,
      "kind": "msi",
      "size": ` + itoa(len(msi)) + `,
      "sha256": "` + hex.EncodeToString(sum[:]) + `"
    }
  ]
}
`)
		// Sign refuses an invalid manifest, so the signature is made the way a compromised build
		// machine would make it: over the raw bytes with the trusted key.
		sig := "ed25519:" + f.Key.ID + ":" + b64(ed25519.Sign(f.Priv, append([]byte(release.SignatureDomain), raw...)))
		f.write(t, "evil"+ManifestSuffix, raw)
		f.write(t, "evil"+SignatureSuffix, []byte(sig))
		r := f.scan(t)["evil.manifest.json"]
		if r.Accepted() || r.Reason != ReasonManifestInvalid || !strings.Contains(r.Detail, "artifacts[0].name") {
			t.Errorf("artifact %q: %+v, want manifest_invalid naming artifacts[0].name", name, r)
		}
	}
}

func TestScanRefusesLinks(t *testing.T) {
	f := newFixture(t)
	msi := []byte("linked msi")
	f.add(t, "linked", "0.7.0", msi)
	real := filepath.Join(t.TempDir(), "real.msi")
	if err := os.WriteFile(real, msi, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(f.Dir, "linked.msi"))
	if err := os.Symlink(real, filepath.Join(f.Dir, "linked.msi")); err != nil {
		t.Skipf("symbolic links are not available here (Windows without developer mode): %v", err)
	}
	if r := f.scan(t)["linked.manifest.json"]; r.Accepted() || r.Reason != ReasonMSINotRegular {
		t.Errorf("an MSI that is a link: %+v, want msi_not_regular", r)
	}
	// A manifest that is a link is refused too.
	raw := f.add(t, "plain", "0.7.1", msi)
	elsewhere := filepath.Join(t.TempDir(), "m.json")
	if err := os.WriteFile(elsewhere, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(f.Dir, "plain"+ManifestSuffix))
	if err := os.Symlink(elsewhere, filepath.Join(f.Dir, "plain"+ManifestSuffix)); err != nil {
		t.Fatal(err)
	}
	if r := f.scan(t)["plain.manifest.json"]; r.Accepted() || r.Reason != ReasonNotRegular {
		t.Errorf("a manifest that is a link: %+v, want not_regular_file", r)
	}
}

func TestScanOfAMissingDirectoryIsAnErrorWithoutItsPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "no-such-releases")
	_, err := Scan(dir, nil)
	if err == nil {
		t.Fatal("a missing directory scanned clean")
	}
	if strings.Contains(err.Error(), "no-such-releases") {
		t.Fatalf("the error repeats the path: %v", err)
	}
}

// The fingerprint changes with the content, so a re-signed file is a new thing to report.
func TestFingerprintFollowsTheContent(t *testing.T) {
	f := newFixture(t)
	f.add(t, "r", "0.8.0", []byte("a"))
	os.Remove(filepath.Join(f.Dir, "r.msi"))
	first := f.scan(t)["r.manifest.json"].Fingerprint
	f.add(t, "r", "0.8.0", []byte("b"))
	os.Remove(filepath.Join(f.Dir, "r.msi"))
	if second := f.scan(t)["r.manifest.json"].Fingerprint; second == first {
		t.Fatal("different content, same fingerprint")
	}
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func itoa(n int) string { return strconv.Itoa(n) }

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// Anything but a regular file is refused, on every platform (a folder stands in where links need
// privileges): an MSI that is a folder, a signature that is a folder.
func TestScanRefusesFolders(t *testing.T) {
	f := newFixture(t)
	f.add(t, "dirmsi", "0.9.0", []byte("x"))
	os.Remove(filepath.Join(f.Dir, "dirmsi.msi"))
	if err := os.Mkdir(filepath.Join(f.Dir, "dirmsi.msi"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.add(t, "dirsig", "0.9.1", []byte("y"))
	os.Remove(filepath.Join(f.Dir, "dirsig"+SignatureSuffix))
	if err := os.Mkdir(filepath.Join(f.Dir, "dirsig"+SignatureSuffix), 0o700); err != nil {
		t.Fatal(err)
	}
	got := f.scan(t)
	if r := got["dirmsi.manifest.json"]; r.Accepted() || r.Reason != ReasonMSINotRegular {
		t.Errorf("an MSI that is a folder: %+v", r)
	}
	if r := got["dirsig.manifest.json"]; r.Accepted() || r.Reason != ReasonNotRegular {
		t.Errorf("a signature that is a folder: %+v", r)
	}
}
