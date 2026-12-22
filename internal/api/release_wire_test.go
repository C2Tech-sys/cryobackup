package api

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// signedRelease returns a manifest exactly as cryo-release writes it
// (release.Manifest.Marshal: indented, final newline), whose notes hold the
// three characters encoding/json escapes by default, with its signature and
// the key that verifies it.
func signedRelease(t *testing.T) (manifest []byte, sig string, trusted []release.PublicKey) {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, ed25519.SeedSize))
	pub, err := release.NewPublicKey(priv.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	m := release.Manifest{
		Format: release.ManifestFormat, Product: release.Product, Version: "0.5.0",
		ReleasedAt: time.Date(2026, 12, 22, 18, 30, 0, 0, time.UTC), MinWindowsBuild: 10240,
		ResticVersion: "0.19.1", ResticSHA256: strings.Repeat("ab", 32),
		Artifacts: []release.Artifact{{Name: "CryoBackup-0.5.0.msi", Kind: release.ArtifactKindMSI, Size: 1 << 20, SHA256: strings.Repeat("ab", 32)}},
		Notes:     "Restores <faster> & retries > 3",
	}
	manifest, err = m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(manifest, []byte("\n  ")) || !bytes.HasSuffix(manifest, []byte("}\n")) || !bytes.Contains(manifest, []byte("<faster> &")) {
		t.Fatalf("the fixture is not the indented, unescaped form the test needs:\n%s", manifest)
	}
	sig, err = release.Sign(priv, manifest)
	if err != nil {
		t.Fatal(err)
	}
	return manifest, sig, []release.PublicKey{pub}
}

// wireEncoders are the ways a console handler may encode a response body.
var wireEncoders = map[string]func(v any) ([]byte, error){
	"json.Marshal": json.Marshal,
	"Encoder (HTML escaping on)": func(v any) ([]byte, error) {
		var b bytes.Buffer
		err := json.NewEncoder(&b).Encode(v)
		return b.Bytes(), err
	},
	"Encoder (HTML escaping off, indented)": func(v any) ([]byte, error) {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		err := enc.Encode(v)
		return b.Bytes(), err
	},
}

// The signed bytes reach the agent unchanged, whatever encoder the console
// uses, and verify there.
func TestReleaseResponseCarriesTheSignedBytesUnchanged(t *testing.T) {
	manifest, sig, trusted := signedRelease(t)
	resp := ReleaseResponse{Version: "0.5.0", Channel: ChannelPilot, ResticVersion: "0.19.1", Manifest: manifest, Signature: sig}
	for name, encode := range wireEncoders {
		t.Run(name, func(t *testing.T) {
			body, err := encode(resp)
			if err != nil {
				t.Fatal(err)
			}
			var generic map[string]any
			if err := json.Unmarshal(body, &generic); err != nil {
				t.Fatal(err)
			}
			if generic["manifest"] != base64.StdEncoding.EncodeToString(manifest) {
				t.Errorf("manifest is not standard base64 of the signed bytes on the wire: %v", generic["manifest"])
			}
			var got ReleaseResponse
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Manifest, manifest) {
				t.Fatalf("the agent received other bytes than were signed:\n%q\n%q", got.Manifest, manifest)
			}
			m, err := release.Verify(trusted, got.Manifest, got.Signature)
			if err != nil {
				t.Fatalf("Verify after the round trip: %v", err)
			}
			if m.Notes != "Restores <faster> & retries > 3" {
				t.Errorf("notes = %q", m.Notes)
			}
		})
	}
}

// The hazard this type exists to avoid: carried as json.RawMessage, the
// manifest is re-encoded (compacted, and HTML-escaped by default), so the
// agent receives other bytes and refuses a genuine release.
func TestReleaseManifestAsRawMessageWouldFailVerification(t *testing.T) {
	manifest, sig, trusted := signedRelease(t)
	type oldReleaseResponse struct {
		Manifest  json.RawMessage `json:"manifest"`
		Signature string          `json:"signature"`
	}
	for name, encode := range wireEncoders {
		t.Run(name, func(t *testing.T) {
			body, err := encode(oldReleaseResponse{Manifest: manifest, Signature: sig})
			if err != nil {
				t.Fatal(err)
			}
			var got oldReleaseResponse
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(got.Manifest, manifest) {
				t.Fatal("the RawMessage form kept the bytes; the hazard this test documents is gone")
			}
			if _, err := release.Verify(trusted, got.Manifest, got.Signature); !errors.Is(err, release.ErrSignatureInvalid) {
				t.Errorf("Verify of the re-encoded manifest: %v, want ErrSignatureInvalid", err)
			}
		})
	}
	// Compacting alone is enough to break it: same JSON, different message.
	var compact bytes.Buffer
	if err := json.Compact(&compact, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := release.Verify(trusted, compact.Bytes(), sig); !errors.Is(err, release.ErrSignatureInvalid) {
		t.Errorf("Verify of the compacted manifest: %v, want ErrSignatureInvalid", err)
	}
}
