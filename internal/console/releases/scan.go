// Package releases reads the console's releases directory (ADR 0041 decision 7): the signed
// agent releases the operator copied there with `cryo-release sign`. It touches no database and
// changes nothing on disk. The release-check job (internal/console/jobs) registers what Scan
// accepts; the Releases page shows what it rejects, with the same Scan.
//
// # The directory
//
// A release is three files side by side, named as cryo-release writes them:
//
//	<stem>.manifest.json   the manifest, the exact bytes that were signed
//	<stem>.manifest.sig    its signature, "ed25519:<key id>:<base64>" (a final newline is fine)
//	<artifact name>        the MSI the manifest names in artifacts[0].name
//
// Nothing else in the directory is read; subdirectories are not entered. Every file must be a
// regular file: a symbolic link (or anything but a plain file) is refused, so the directory
// cannot be made to serve a file from somewhere else.
package releases

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// File name suffixes of a release's manifest and signature.
const (
	ManifestSuffix  = ".manifest.json"
	SignatureSuffix = ".manifest.sig"
	// maxSignatureFile caps the signature file: the signature string is about 110 bytes.
	maxSignatureFile = 1 << 10
)

// Reasons a manifest is rejected. Each is a fixed code; Result.Detail says in a sentence what
// to do about it.
const (
	ReasonSignatureMissing = "signature_missing" // no <stem>.manifest.sig next to the manifest
	ReasonNotRegular       = "not_regular_file"  // the manifest or signature is a link, a directory or a device
	ReasonUnreadable       = "unreadable"        // the manifest, signature or MSI cannot be read
	ReasonUnknownKey       = "unknown_key"       // signed with a key release_public_keys does not list
	ReasonSignatureInvalid = "signature_invalid" // the signature is malformed or does not verify over the manifest
	ReasonManifestInvalid  = "manifest_invalid"  // the signed manifest is not a valid format-1 manifest (Detail names the field)
	ReasonMSIMissing       = "msi_missing"       // the MSI the manifest names is not in the directory
	ReasonMSINotRegular    = "msi_not_regular"   // the MSI is a link, a directory or a device
	ReasonSizeMismatch     = "size_mismatch"     // the MSI's size is not the manifest's
	ReasonHashMismatch     = "hash_mismatch"     // the MSI's SHA-256 is not the manifest's
)

// Release is an accepted release: its signature verified against the configured keys and its
// MSI is in the directory with the manifest's size and SHA-256.
type Release struct {
	// Manifest is the parsed, validated manifest.
	Manifest release.Manifest
	// Raw is the manifest file's bytes, exactly: what the signature covers and what the console
	// hands to the agent unchanged.
	Raw []byte
	// Signature is the signature string without surrounding whitespace.
	Signature string
	// ArtifactName is the MSI's file name in the directory (the manifest's artifacts[0].name).
	ArtifactName string
}

// Result is what Scan found for one manifest file.
type Result struct {
	// File is the manifest's file name (no directory).
	File string
	// Release is set when the manifest was accepted.
	Release *Release
	// Reason and Detail are set when it was rejected: a fixed code and a sentence a person can
	// act on. Neither carries file contents.
	Reason, Detail string
	// Fingerprint identifies the content that was judged (the manifest and signature bytes, or
	// what could be read of them), so a caller can tell a file it already reported from a new
	// version of it.
	Fingerprint string
}

// Accepted reports whether the manifest was accepted.
func (r Result) Accepted() bool { return r.Release != nil }

// Scan reads every <stem>.manifest.json in dir and judges it against the trusted keys. It
// returns one Result per manifest file, sorted by file name. The error is only for a directory
// that cannot be listed; a bad release is a rejected Result, never an error.
func Scan(dir string, keys []release.PublicKey) ([]Result, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("releases: listing the releases directory: %w", pathless(err))
	}
	var out []Result
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ManifestSuffix) || len(name) == len(ManifestSuffix) {
			continue
		}
		out = append(out, judge(dir, name, keys))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out, nil
}

// judge reads and checks one manifest and its companions.
func judge(dir, name string, keys []release.PublicKey) Result {
	res := Result{File: name}
	reject := func(reason, detail string) Result {
		res.Reason, res.Detail = reason, detail
		return res
	}
	raw, reason, err := readRegular(filepath.Join(dir, name), release.MaxManifestSize)
	switch {
	case errors.Is(err, errTooLarge):
		res.Fingerprint = fingerprint(raw, nil)
		return reject(ReasonManifestInvalid, "The manifest is larger than 64 KiB; sign the release again with cryo-release.")
	case err != nil:
		return reject(reason, "The manifest file "+describe(reason))
	}
	sigName := strings.TrimSuffix(name, ManifestSuffix) + SignatureSuffix
	sig, reason, err := readRegular(filepath.Join(dir, sigName), maxSignatureFile)
	res.Fingerprint = fingerprint(raw, sig)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return reject(ReasonSignatureMissing, "The signature file "+sigName+" is missing; copy it next to the manifest.")
	case errors.Is(err, errTooLarge):
		return reject(ReasonSignatureInvalid, "The signature file is not a release signature; copy the .manifest.sig cryo-release wrote.")
	case err != nil:
		return reject(reason, "The signature file "+describe(reason))
	}
	m, err := release.Verify(keys, raw, string(sig))
	var me *release.ManifestError
	switch {
	case errors.Is(err, release.ErrUnknownKey):
		return reject(ReasonUnknownKey, "It is signed with a key that release_public_keys does not list; add that public key or sign with a listed one.")
	case errors.Is(err, release.ErrSignatureInvalid):
		return reject(ReasonSignatureInvalid, "The signature does not verify over this manifest; the file was changed after signing, or the signature belongs to another manifest.")
	case errors.As(err, &me):
		return reject(ReasonManifestInvalid, "The signed manifest is not valid: "+me.Field+" "+me.Problem+".")
	case err != nil:
		return reject(ReasonManifestInvalid, "The signed manifest is not valid.")
	}
	art, ok := m.MSI()
	// The manifest's name rules already forbid separators; refuse one anyway, so this check
	// does not depend on another package's regular expression.
	if !ok || art.Name != filepath.Base(art.Name) || strings.ContainsAny(art.Name, `/\:`) {
		return reject(ReasonManifestInvalid, "The signed manifest does not name an MSI file in this directory.")
	}
	if reason, detail := checkArtifact(filepath.Join(dir, art.Name), art); reason != "" {
		return reject(reason, detail)
	}
	res.Release = &Release{Manifest: m, Raw: raw, Signature: strings.TrimSpace(string(sig)), ArtifactName: art.Name}
	return res
}

// checkArtifact checks the MSI: a regular file of the manifest's size and SHA-256.
func checkArtifact(path string, art release.Artifact) (reason, detail string) {
	f, info, err := openRegular(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ReasonMSIMissing, "The MSI " + art.Name + " the manifest names is not in the releases directory; copy it there."
	case errors.Is(err, errNotRegular):
		return ReasonMSINotRegular, "The MSI " + art.Name + " is not a regular file (a link or a folder); copy the file itself."
	case err != nil:
		return ReasonUnreadable, "The MSI " + art.Name + " cannot be read; check its permissions."
	}
	defer f.Close()
	if info.Size() != art.Size {
		return ReasonSizeMismatch, "The MSI " + art.Name + " is not the size the manifest states; copy it again, or sign the MSI that is there."
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, art.Size+1)); err != nil || n != art.Size {
		if err == nil {
			return ReasonSizeMismatch, "The MSI " + art.Name + " changed while it was read; try again once the copy has finished."
		}
		return ReasonUnreadable, "The MSI " + art.Name + " cannot be read; check its permissions."
	}
	if hex.EncodeToString(h.Sum(nil)) != art.SHA256 {
		return ReasonHashMismatch, "The MSI " + art.Name + " is not the file that was signed (its SHA-256 differs); copy it again, or sign the MSI that is there."
	}
	return "", ""
}

var (
	errNotRegular = errors.New("releases: not a regular file")
	errTooLarge   = errors.New("releases: file too large")
)

// openRegular opens path only if it is a regular file and not a symbolic link, and checks that
// the file opened is the one that was examined (no swap between the two steps).
func openRegular(path string) (*os.File, fs.FileInfo, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, nil, errNotRegular
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		f.Close()
		if err == nil {
			err = errNotRegular
		}
		return nil, nil, err
	}
	return f, fi, nil
}

// readRegular reads a regular file of at most limit bytes. On errTooLarge the bytes read so far
// (limit+1 of them) are returned, so the caller can fingerprint the content it refused.
func readRegular(path string, limit int64) ([]byte, string, error) {
	f, _, err := openRegular(path)
	switch {
	case errors.Is(err, errNotRegular):
		return nil, ReasonNotRegular, err
	case err != nil:
		return nil, ReasonUnreadable, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, ReasonUnreadable, err
	}
	if int64(len(b)) > limit {
		return b, ReasonManifestInvalid, errTooLarge
	}
	return b, "", nil
}

// describe finishes "The ... file " for a read failure.
func describe(reason string) string {
	if reason == ReasonNotRegular {
		return "is not a regular file (a link or a folder); copy the file itself."
	}
	return "cannot be read; check that it exists and its permissions."
}

// fingerprint is the SHA-256 of the manifest and signature bytes, each length-prefixed.
func fingerprint(manifest, sig []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d:", len(manifest))
	h.Write(manifest)
	fmt.Fprintf(h, "%d:", len(sig))
	h.Write(sig)
	return hex.EncodeToString(h.Sum(nil))
}

// pathless strips the path from an *fs.PathError: the directory is configuration, not a thing
// to repeat in a log line.
func pathless(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
