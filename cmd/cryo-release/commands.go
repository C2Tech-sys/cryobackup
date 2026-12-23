package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// defaultMinWindowsBuild is Windows 10 1507, the MSI's own launch condition
// (deploy/windows/CryoBackup.wxs).
const defaultMinWindowsBuild = 10240

// maxSigFile caps a signature file; a real one is 113 bytes and a line feed.
const maxSigFile = 1 << 10

func cmdKeygen(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("keygen", stderr)
	out := fs.String("out", "", "path of the new key file (must not exist)")
	passFile := fs.String("passphrase-file", "", "test keys in CI only: read the passphrase from this file")
	if !parse(fs, args, stderr) || !required(fs, stderr, map[string]string{"out": *out}, "out") {
		return exitUsage
	}
	// Everything about --out is checked before the passphrase is asked for
	// (twice), so a mistyped path costs no passphrase entry.
	if err := checkNewFile(*out); err != nil {
		return report(stderr, "keygen", err)
	}
	pass, err := newPassphrase(*passFile, stderr)
	if err != nil {
		return report(stderr, "keygen", err)
	}
	defer clear(pass)
	priv, pub, err := release.GenerateKey()
	if err != nil {
		return report(stderr, "keygen", internalErr(err))
	}
	defer clear(priv)
	data, err := release.SealKeyFile(priv, pass)
	if err != nil {
		return report(stderr, "keygen", internalErr(err))
	}
	if err := writeNew(*out, data, 0o600); err != nil {
		return report(stderr, "keygen", err)
	}
	fmt.Fprintf(stderr, "wrote the release key %s to %s; keep it offline, with its passphrase, like the master key\n", pub.ID, *out)
	fmt.Fprintln(stdout, pub.String())
	return exitOK
}

// checkNewFile checks that path can be created: it does not exist, and its
// directory exists, is a directory and takes a new file (probed with a
// temporary file that is removed again). writeNew still creates the file
// exclusively; this only moves the likely failures before the prompt.
func checkNewFile(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return inputErr(errors.New("the key file already exists; refusing to overwrite it"))
	} else if !errors.Is(err, os.ErrNotExist) {
		return inputErr(err)
	}
	dir := filepath.Dir(path)
	st, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return inputErr(fmt.Errorf("the directory %s does not exist; create it first", dir))
	case err != nil:
		return inputErr(fmt.Errorf("the directory %s cannot be used: %w", dir, err))
	case !st.IsDir():
		return inputErr(fmt.Errorf("%s is not a directory", dir))
	}
	probe, err := os.CreateTemp(dir, ".cryo-release-write-check-*")
	if err != nil {
		return inputErr(fmt.Errorf("the directory %s does not take a new file: %w", dir, err))
	}
	name := probe.Name()
	probe.Close()
	if err := os.Remove(name); err != nil {
		return internalErr(fmt.Errorf("the write check file %s could not be removed: %w", name, err))
	}
	return nil
}

// cmdKeys checks public key strings, the way an agent build and the console
// configuration parse them, and prints each in its canonical form, one per
// line. build.ps1 runs it on CRYO_RELEASE_PUBLIC_KEYS before it compiles
// anything, so a malformed key never reaches an agent.
func cmdKeys(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("keys", stderr)
	pubArg := fs.String("pub", "", "public key string(s), comma-separated")
	if !parse(fs, args, stderr) || !required(fs, stderr, map[string]string{"pub": *pubArg}, "pub") {
		return exitUsage
	}
	keys, err := release.ParseTrustedKeys(*pubArg)
	if err != nil {
		return report(stderr, "keys", inputErr(err))
	}
	if len(keys) == 0 {
		return report(stderr, "keys", inputErr(errors.New("--pub names no public key")))
	}
	for _, k := range keys {
		fmt.Fprintln(stdout, k.String())
	}
	fmt.Fprintf(stderr, "%d release public key(s), all well-formed\n", len(keys))
	return exitOK
}

func cmdPubkey(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("pubkey", stderr)
	key := fs.String("key", "", "the key file")
	if !parse(fs, args, stderr) || !required(fs, stderr, map[string]string{"key": *key}, "key") {
		return exitUsage
	}
	data, err := readCapped(*key, release.MaxKeyFileSize)
	if err != nil {
		return report(stderr, "pubkey", err)
	}
	pub, err := release.KeyFilePublicKey(data)
	if err != nil {
		return report(stderr, "pubkey", inputErr(err))
	}
	fmt.Fprintln(stdout, pub.String())
	return exitOK
}

func cmdSign(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("sign", stderr)
	key := fs.String("key", "", "the key file")
	msi := fs.String("msi", "", "the agent MSI to release")
	version := fs.String("version", "", "the release version X.Y.Z (the MSI's CRYO_MSI_VERSION)")
	resticVersion := fs.String("restic-version", "", "the version of the restic.exe inside the MSI")
	resticSHA := fs.String("restic-sha256", "", "the SHA-256 of the restic.exe inside the MSI")
	minBuild := fs.Int("min-windows-build", defaultMinWindowsBuild, "the lowest Windows build the MSI installs on")
	releasedAt := fs.String("released-at", "", "the release time, RFC 3339 (default: now, UTC)")
	notes := fs.String("notes", "", "an optional one-line summary for the console's Releases page")
	outDir := fs.String("out-dir", "", "where to write the manifest and signature (default: next to the MSI)")
	passFile := fs.String("passphrase-file", "", "test keys in CI only: read the passphrase from this file")
	if !parse(fs, args, stderr) || !required(fs, stderr, map[string]string{
		"key": *key, "msi": *msi, "version": *version, "restic-version": *resticVersion, "restic-sha256": *resticSHA,
	}, "key", "msi", "version", "restic-version", "restic-sha256") {
		return exitUsage
	}
	when := time.Now().UTC().Truncate(time.Second)
	if *releasedAt != "" {
		t, err := time.Parse(time.RFC3339, *releasedAt)
		if err != nil {
			fmt.Fprintln(stderr, "cryo-release sign: --released-at must be an RFC 3339 time such as 2026-12-22T18:30:00Z")
			return exitUsage
		}
		when = t.UTC()
	}
	err := sign(signInput{
		key: *key, msi: *msi, outDir: *outDir, passFile: *passFile,
		manifest: release.Manifest{
			Format: release.ManifestFormat, Product: release.Product, Version: *version, ReleasedAt: when,
			MinWindowsBuild: *minBuild, ResticVersion: *resticVersion, ResticSHA256: *resticSHA, Notes: *notes,
		},
	}, stdout, stderr)
	if err != nil {
		return report(stderr, "sign", err)
	}
	return exitOK
}

type signInput struct {
	key, msi, outDir, passFile string
	manifest                   release.Manifest // without its artifact
}

func sign(in signInput, stdout, stderr io.Writer) error {
	keyData, err := readCapped(in.key, release.MaxKeyFileSize)
	if err != nil {
		return err
	}
	if _, err := release.KeyFilePublicKey(keyData); err != nil {
		return inputErr(err)
	}
	art, err := hashArtifact(in.msi)
	if err != nil {
		return err
	}
	m := in.manifest
	m.Artifacts = []release.Artifact{art}
	manifest, err := m.Marshal()
	if err != nil {
		return inputErr(err)
	}
	dir := in.outDir
	if dir == "" {
		dir = filepath.Dir(in.msi)
	}
	// Everything that can be checked without the key is checked before the
	// passphrase is asked for, so a typo costs no passphrase entry.
	if st, err := os.Stat(dir); err != nil {
		return inputErr(fmt.Errorf("the output directory %s cannot be used: %w", dir, err))
	} else if !st.IsDir() {
		return inputErr(fmt.Errorf("the output directory %s is not a directory", dir))
	}
	stem := strings.TrimSuffix(art.Name, ".msi")
	manPath := filepath.Join(dir, stem+".manifest.json")
	sigPath := filepath.Join(dir, stem+".manifest.sig")
	for _, p := range []string{manPath, sigPath} {
		if _, err := os.Lstat(p); err == nil {
			return inputErr(fmt.Errorf("%s already exists; refusing to overwrite it", p))
		}
	}

	pass, err := existingPassphrase(in.passFile, stderr)
	if err != nil {
		return err
	}
	priv, pub, err := release.OpenKeyFile(keyData, pass)
	clear(pass)
	if err != nil {
		return inputErr(err)
	}
	sig, err := release.Sign(priv, manifest)
	clear(priv)
	if err != nil {
		return inputErr(err)
	}

	if err := writeNew(manPath, manifest, 0o644); err != nil {
		return err
	}
	if err := writeNew(sigPath, []byte(sig+"\n"), 0o644); err != nil {
		_ = os.Remove(manPath)
		return err
	}
	// Check what is on disk, with the key's own public key, the way an agent will.
	if err := verifyFiles([]release.PublicKey{pub}, manPath, sigPath, in.msi, io.Discard); err != nil {
		_ = os.Remove(manPath)
		_ = os.Remove(sigPath)
		return internalErr(fmt.Errorf("the written release does not verify, so it was removed: %w", err))
	}
	fmt.Fprintf(stdout, "signed %s %s with key %s\n  manifest  %s\n  signature %s\n  msi       %s  %d bytes  sha256 %s\n",
		release.Product, m.Version, pub.ID, manPath, sigPath, art.Name, art.Size, art.SHA256)
	return nil
}

func cmdVerify(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("verify", stderr)
	pubArg := fs.String("pub", "", "public key string(s), or a file holding one, or a key file")
	manPath := fs.String("manifest", "", "the manifest file")
	sigPath := fs.String("sig", "", "the signature file")
	msi := fs.String("msi", "", "optional: the MSI, whose name, size and SHA-256 must match the manifest")
	if !parse(fs, args, stderr) || !required(fs, stderr, map[string]string{
		"pub": *pubArg, "manifest": *manPath, "sig": *sigPath,
	}, "pub", "manifest", "sig") {
		return exitUsage
	}
	keys, err := trustedKeys(*pubArg)
	if err != nil {
		return report(stderr, "verify", err)
	}
	if err := verifyFiles(keys, *manPath, *sigPath, *msi, stdout); err != nil {
		return report(stderr, "verify", err)
	}
	return exitOK
}

// trustedKeys reads --pub: key strings, a file holding key strings, or a key file.
func trustedKeys(arg string) ([]release.PublicKey, error) {
	text := arg
	if !strings.HasPrefix(arg, release.PublicKeyPrefix+":") {
		data, err := readCapped(arg, release.MaxKeyFileSize)
		if err != nil {
			return nil, err
		}
		if t := bytes.TrimSpace(data); len(t) > 0 && t[0] == '{' {
			pub, err := release.KeyFilePublicKey(data)
			if err != nil {
				return nil, inputErr(err)
			}
			return []release.PublicKey{pub}, nil
		}
		text = strings.TrimSpace(string(data))
	}
	keys, err := release.ParseTrustedKeys(text)
	if err != nil {
		return nil, inputErr(err)
	}
	if len(keys) == 0 {
		return nil, inputErr(errors.New("--pub names no public key"))
	}
	return keys, nil
}

// verifyFiles verifies a manifest and its signature and, when msi is set,
// that the MSI is the manifest's artifact. Failures carry the agent's
// reason code, so a CI log reads like an agent's would.
func verifyFiles(keys []release.PublicKey, manPath, sigPath, msi string, stdout io.Writer) error {
	manifest, err := readCapped(manPath, release.MaxManifestSize)
	if err != nil {
		return err
	}
	sig, err := readCapped(sigPath, maxSigFile)
	if err != nil {
		return err
	}
	m, err := release.Verify(keys, manifest, string(sig))
	if err != nil {
		return inputErr(fmt.Errorf("%w (reason %s)", err, api.ReleaseFailureReason(err)))
	}
	keyID, _, _ := release.ParseSignature(strings.TrimSpace(string(sig)))
	want, _ := m.MSI()
	if msi != "" {
		got, err := hashArtifact(msi)
		if err != nil {
			return err
		}
		switch {
		case got.Name != want.Name:
			return inputErr(errors.New("the MSI's file name is not the manifest's artifact name"))
		case got.Size != want.Size:
			return inputErr(fmt.Errorf("the MSI is %d bytes, the manifest says %d (reason %s)", got.Size, want.Size, api.UpdateReasonSizeMismatch))
		case got.SHA256 != want.SHA256:
			return inputErr(fmt.Errorf("the MSI's SHA-256 is not the manifest's (reason %s)", api.UpdateReasonHashMismatch))
		}
	}
	fmt.Fprintf(stdout, "ok: %s %s, released %s, signed by key %s\n  msi %s  %d bytes  sha256 %s",
		m.Product, m.Version, m.ReleasedAt.Format(time.RFC3339), keyID, want.Name, want.Size, want.SHA256)
	if msi != "" {
		fmt.Fprint(stdout, "  (the MSI matches)")
	}
	fmt.Fprintln(stdout)
	return nil
}

// hashArtifact computes the MSI's artifact entry: its base name, size and
// SHA-256. A file larger than release.MaxArtifactSize is refused before it
// is read whole.
func hashArtifact(path string) (release.Artifact, error) {
	f, err := os.Open(path)
	if err != nil {
		return release.Artifact{}, inputErr(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return release.Artifact{}, inputErr(err)
	}
	if !st.Mode().IsRegular() {
		return release.Artifact{}, inputErr(fmt.Errorf("%s is not a regular file", path))
	}
	if st.Size() > release.MaxArtifactSize {
		return release.Artifact{}, inputErr(fmt.Errorf("%s is larger than 256 MiB", path))
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, release.MaxArtifactSize+1))
	if err != nil {
		return release.Artifact{}, inputErr(err)
	}
	return release.Artifact{
		Name: filepath.Base(path), Kind: release.ArtifactKindMSI, Size: n, SHA256: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// readCapped reads a whole file of at most max bytes; a larger one is an
// input failure, not a truncated read.
func readCapped(path string, max int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, inputErr(err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		return nil, inputErr(err)
	}
	if len(data) > max {
		return nil, inputErr(fmt.Errorf("%s is larger than %d bytes", path, max))
	}
	return data, nil
}

// writeNew creates path, which must not exist, with data. A partial file is
// removed.
func writeNew(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return inputErr(fmt.Errorf("%s already exists; refusing to overwrite it", path))
		}
		if errors.Is(err, os.ErrNotExist) { // its directory is missing: the caller's input
			return inputErr(err)
		}
		return internalErr(err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		f.Close()
		_ = os.Remove(path)
		return internalErr(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return internalErr(err)
	}
	return nil
}
