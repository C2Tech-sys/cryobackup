package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// testPass is a throwaway test passphrase; it must never appear in any output.
const testPass = "throwaway-test-passphrase"

const resticHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type result struct {
	code           int
	stdout, stderr string
}

func runCLI(t *testing.T, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	r := result{code, out.String(), errb.String()}
	if strings.Contains(r.stdout+r.stderr, testPass) {
		t.Fatalf("%v printed the passphrase", args)
	}
	return r
}

func writeFile(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// fixture makes a key file and a dummy MSI in a temp directory.
type fixture struct {
	dir, key, pass, msi, pub string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	f := fixture{dir: dir, key: filepath.Join(dir, "release.key")}
	f.pass = writeFile(t, filepath.Join(dir, "pass.txt"), []byte(testPass+"\r\n"))
	r := runCLI(t, "keygen", "--out", f.key, "--passphrase-file", f.pass)
	if r.code != exitOK {
		t.Fatalf("keygen: %d %s", r.code, r.stderr)
	}
	f.pub = strings.TrimSpace(r.stdout)
	msi := make([]byte, 64<<10)
	if _, err := rand.Read(msi); err != nil {
		t.Fatal(err)
	}
	f.msi = writeFile(t, filepath.Join(dir, "CryoBackup-0.5.0.msi"), msi)
	return f
}

func (f fixture) sign(t *testing.T, extra ...string) result {
	t.Helper()
	args := append([]string{"sign", "--key", f.key, "--msi", f.msi, "--version", "0.5.0",
		"--restic-version", "0.19.1", "--restic-sha256", resticHash, "--passphrase-file", f.pass}, extra...)
	return runCLI(t, args...)
}

func TestKeygen(t *testing.T) {
	f := newFixture(t)
	pub, err := release.ParsePublicKey(f.pub)
	if err != nil {
		t.Fatalf("keygen printed %q: %v", f.pub, err)
	}
	data, err := os.ReadFile(f.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := release.OpenKeyFile(data, []byte(testPass)); err != nil {
		t.Errorf("the key file does not open with the passphrase (one line end removed): %v", err)
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(f.key)
		if st.Mode().Perm() != 0o600 {
			t.Errorf("key file mode %v, want 0600", st.Mode().Perm())
		}
	}
	if r := runCLI(t, "pubkey", "--key", f.key); r.code != exitOK || strings.TrimSpace(r.stdout) != pub.String() {
		t.Errorf("pubkey: %d %q %s", r.code, r.stdout, r.stderr)
	}

	// Never overwrites.
	before, _ := os.ReadFile(f.key)
	if r := runCLI(t, "keygen", "--out", f.key, "--passphrase-file", f.pass); r.code != exitFailure {
		t.Errorf("keygen over an existing file: %d", r.code)
	}
	if after, _ := os.ReadFile(f.key); !bytes.Equal(before, after) {
		t.Error("keygen changed an existing key file")
	}
	// A short passphrase is refused and leaves no file.
	short := writeFile(t, filepath.Join(f.dir, "short.txt"), []byte("elevenchars\n"))
	out := filepath.Join(f.dir, "short.key")
	if r := runCLI(t, "keygen", "--out", out, "--passphrase-file", short); r.code != exitFailure {
		t.Errorf("short passphrase: %d", r.code)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a refused keygen left a file")
	}
	empty := writeFile(t, filepath.Join(f.dir, "empty.txt"), []byte("\n"))
	if r := runCLI(t, "keygen", "--out", out, "--passphrase-file", empty); r.code != exitFailure {
		t.Errorf("empty passphrase: %d", r.code)
	}
	if r := runCLI(t, "keygen"); r.code != exitUsage {
		t.Errorf("keygen without --out: %d", r.code)
	}
	if r := runCLI(t, "pubkey", "--key", f.pass); r.code != exitFailure {
		t.Errorf("pubkey of a file that is not a key file: %d", r.code)
	}
}

func TestSignAndVerifyEndToEnd(t *testing.T) {
	f := newFixture(t)
	r := f.sign(t, "--notes", "Test release.")
	if r.code != exitOK {
		t.Fatalf("sign: %d %s", r.code, r.stderr)
	}
	manPath := filepath.Join(f.dir, "CryoBackup-0.5.0.manifest.json")
	sigPath := filepath.Join(f.dir, "CryoBackup-0.5.0.manifest.sig")
	manifest, err := os.ReadFile(manPath)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := release.ParseTrustedKeys(f.pub)
	m, err := release.Verify(keys, manifest, string(sig))
	if err != nil {
		t.Fatalf("the written release does not verify: %v", err)
	}
	msi, _ := os.ReadFile(f.msi)
	sum := sha256.Sum256(msi)
	a, _ := m.MSI()
	if a.Name != "CryoBackup-0.5.0.msi" || a.Size != int64(len(msi)) || a.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("artifact %+v does not describe the MSI", a)
	}
	if m.MinWindowsBuild != 10240 || m.Notes != "Test release." || m.ResticVersion != "0.19.1" || m.ReleasedAt.IsZero() {
		t.Errorf("manifest %+v", m)
	}

	// verify: with the key string, a file holding it, the key file itself, and the MSI.
	pubFile := writeFile(t, filepath.Join(f.dir, "release.pub"), []byte(f.pub+"\n"))
	for _, pub := range []string{f.pub, pubFile, f.key} {
		if r := runCLI(t, "verify", "--pub", pub, "--manifest", manPath, "--sig", sigPath); r.code != exitOK || !strings.HasPrefix(r.stdout, "ok: ") {
			t.Errorf("verify --pub %s: %d %s %s", pub, r.code, r.stdout, r.stderr)
		}
	}
	if r := runCLI(t, "verify", "--pub", f.pub, "--manifest", manPath, "--sig", sigPath, "--msi", f.msi); r.code != exitOK || !strings.Contains(r.stdout, "the MSI matches") {
		t.Errorf("verify --msi: %d %s %s", r.code, r.stdout, r.stderr)
	}

	t.Run("a tampered manifest is exit 2", func(t *testing.T) {
		tampered := writeFile(t, filepath.Join(f.dir, "tampered.json"), bytes.Replace(manifest, []byte(`"0.5.0"`), []byte(`"0.5.1"`), 1))
		r := runCLI(t, "verify", "--pub", f.pub, "--manifest", tampered, "--sig", sigPath)
		if r.code != exitFailure || !strings.Contains(r.stderr, "signature_invalid") {
			t.Errorf("tampered: %d %s", r.code, r.stderr)
		}
	})
	t.Run("another key is exit 2, unknown_key", func(t *testing.T) {
		_, other, _ := release.GenerateKey()
		r := runCLI(t, "verify", "--pub", other.String(), "--manifest", manPath, "--sig", sigPath)
		if r.code != exitFailure || !strings.Contains(r.stderr, "unknown_key") {
			t.Errorf("other key: %d %s", r.code, r.stderr)
		}
	})
	t.Run("a changed MSI is exit 2", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "CryoBackup-0.5.0.msi")
		changed := append([]byte(nil), msi...)
		changed[100] ^= 1
		writeFile(t, other, changed)
		r := runCLI(t, "verify", "--pub", f.pub, "--manifest", manPath, "--sig", sigPath, "--msi", other)
		if r.code != exitFailure || !strings.Contains(r.stderr, "hash_mismatch") {
			t.Errorf("changed MSI: %d %s", r.code, r.stderr)
		}
		writeFile(t, other, append(changed, 0))
		r = runCLI(t, "verify", "--pub", f.pub, "--manifest", manPath, "--sig", sigPath, "--msi", other)
		if r.code != exitFailure || !strings.Contains(r.stderr, "size_mismatch") {
			t.Errorf("longer MSI: %d %s", r.code, r.stderr)
		}
		renamed := writeFile(t, filepath.Join(t.TempDir(), "Other.msi"), msi)
		if r := runCLI(t, "verify", "--pub", f.pub, "--manifest", manPath, "--sig", sigPath, "--msi", renamed); r.code != exitFailure {
			t.Errorf("renamed MSI: %d", r.code)
		}
	})
	t.Run("sign never overwrites", func(t *testing.T) {
		if r := f.sign(t); r.code != exitFailure {
			t.Errorf("second sign: %d %s", r.code, r.stderr)
		}
		if after, _ := os.ReadFile(manPath); !bytes.Equal(after, manifest) {
			t.Error("a refused sign changed the manifest")
		}
	})
}

func TestSignRefusals(t *testing.T) {
	f := newFixture(t)
	out := t.TempDir()
	wrong := writeFile(t, filepath.Join(f.dir, "wrong.txt"), []byte("not-the-passphrase"))
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"wrong passphrase", []string{"sign", "--key", f.key, "--msi", f.msi, "--version", "0.5.0", "--restic-version", "0.19.1",
			"--restic-sha256", resticHash, "--passphrase-file", wrong, "--out-dir", out}, exitFailure},
		{"dev version", []string{"sign", "--key", f.key, "--msi", f.msi, "--version", "dev", "--restic-version", "0.19.1",
			"--restic-sha256", resticHash, "--passphrase-file", f.pass, "--out-dir", out}, exitFailure},
		{"bad restic hash", []string{"sign", "--key", f.key, "--msi", f.msi, "--version", "0.5.0", "--restic-version", "0.19.1",
			"--restic-sha256", "ABC", "--passphrase-file", f.pass, "--out-dir", out}, exitFailure},
		{"min build 0", []string{"sign", "--key", f.key, "--msi", f.msi, "--version", "0.5.0", "--restic-version", "0.19.1",
			"--restic-sha256", resticHash, "--min-windows-build", "0", "--passphrase-file", f.pass, "--out-dir", out}, exitFailure},
		{"missing MSI", []string{"sign", "--key", f.key, "--msi", filepath.Join(f.dir, "nope.msi"), "--version", "0.5.0",
			"--restic-version", "0.19.1", "--restic-sha256", resticHash, "--passphrase-file", f.pass, "--out-dir", out}, exitFailure},
		{"not an msi", []string{"sign", "--key", f.key, "--msi", f.pass, "--version", "0.5.0", "--restic-version", "0.19.1",
			"--restic-sha256", resticHash, "--passphrase-file", f.pass, "--out-dir", out}, exitFailure},
		{"bad released-at", []string{"sign", "--key", f.key, "--msi", f.msi, "--version", "0.5.0", "--restic-version", "0.19.1",
			"--restic-sha256", resticHash, "--released-at", "today", "--passphrase-file", f.pass, "--out-dir", out}, exitUsage},
		{"missing --version", []string{"sign", "--key", f.key, "--msi", f.msi, "--restic-version", "0.19.1",
			"--restic-sha256", resticHash, "--passphrase-file", f.pass}, exitUsage},
		{"stray argument", []string{"sign", "--key", f.key, "extra"}, exitUsage},
	}
	for _, c := range cases {
		if r := runCLI(t, c.args...); r.code != c.want {
			t.Errorf("%s: exit %d, want %d (%s)", c.name, r.code, c.want, r.stderr)
		}
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("refused signs left files: %v", entries)
	}
	// --released-at with an offset is stored in UTC; --out-dir is honoured.
	r := f.sign(t, "--released-at", "2026-12-22T12:30:00-06:00", "--out-dir", out)
	if r.code != exitOK {
		t.Fatalf("sign: %d %s", r.code, r.stderr)
	}
	b, err := os.ReadFile(filepath.Join(out, "CryoBackup-0.5.0.manifest.json"))
	if err != nil || !bytes.Contains(b, []byte(`"released_at": "2026-12-22T18:30:00Z"`)) {
		t.Errorf("manifest in --out-dir: %v\n%s", err, b)
	}
}

func TestUsageAndVersion(t *testing.T) {
	for _, args := range [][]string{nil, {"frobnicate"}, {"verify"}, {"verify", "--pub", "x"}, {"keygen", "--nope"}} {
		if r := runCLI(t, args...); r.code != exitUsage {
			t.Errorf("%v: exit %d, want 1", args, r.code)
		}
	}
	if r := runCLI(t, "help"); r.code != exitOK || !strings.Contains(r.stdout, "--passphrase-file") || !strings.Contains(r.stdout, "test keys") {
		t.Errorf("help: %d %s", r.code, r.stdout)
	}
	if r := runCLI(t, "version"); r.code != exitOK || !strings.HasPrefix(r.stdout, "cryo-release ") {
		t.Errorf("version: %d %s", r.code, r.stdout)
	}
	// verify with no usable --pub is an input failure, not a crash.
	dir := t.TempDir()
	m := writeFile(t, filepath.Join(dir, "m.json"), []byte("{}"))
	if r := runCLI(t, "verify", "--pub", filepath.Join(dir, "missing"), "--manifest", m, "--sig", m); r.code != exitFailure {
		t.Errorf("missing --pub file: %d", r.code)
	}
	if r := runCLI(t, "verify", "--pub", "cryo-release-ed25519:bad", "--manifest", m, "--sig", m); r.code != exitFailure {
		t.Errorf("malformed --pub: %d", r.code)
	}
}

func TestReadLine(t *testing.T) {
	cases := map[string]string{"secret\n": "secret", "secret\r\n": "secret", "secret": "secret", "a b c\nrest": "a b c"}
	for in, want := range cases {
		got, err := readLine(strings.NewReader(in))
		if err != nil || string(got) != want {
			t.Errorf("readLine(%q) = %q, %v", in, got, err)
		}
	}
	r := strings.NewReader("first\nsecond\n")
	a, _ := readLine(r)
	b, _ := readLine(r)
	if string(a) != "first" || string(b) != "second" {
		t.Errorf("two lines: %q %q", a, b)
	}
	if _, err := readLine(strings.NewReader("")); err == nil {
		t.Error("empty input accepted")
	}
	if _, err := readLine(strings.NewReader(strings.Repeat("x", maxPassphrase+1))); err == nil {
		t.Error("an over-long line accepted")
	}
}

// Without a console (go test's standard input is not one), the prompt refuses
// rather than reading a passphrase with echo on.
func TestPromptNeedsAConsole(t *testing.T) {
	if restore, err := echoOff(os.Stdin); err == nil {
		restore()
		t.Skip("standard input is a console here")
	}
	dir := t.TempDir()
	r := runCLI(t, "keygen", "--out", filepath.Join(dir, "k.key"))
	if r.code != exitFailure || !strings.Contains(r.stderr, "--passphrase-file") {
		t.Errorf("keygen without a console: %d %s", r.code, r.stderr)
	}
}

// A bad --out-dir is the caller's input (exit 2), found before the passphrase
// is asked for: without --passphrase-file the prompt would fail first if it
// came first, because go test's standard input is not a console.
func TestSignChecksTheOutputDirectoryFirst(t *testing.T) {
	f := newFixture(t)
	notDir := writeFile(t, filepath.Join(f.dir, "a-file"), []byte("x"))
	for name, dir := range map[string]string{"missing": filepath.Join(f.dir, "nonexistdir"), "a file": notDir} {
		r := runCLI(t, "sign", "--key", f.key, "--msi", f.msi, "--version", "0.5.0", "--restic-version", "0.19.1",
			"--restic-sha256", resticHash, "--out-dir", dir)
		if r.code != exitFailure || !strings.Contains(r.stderr, "output directory") || strings.Contains(r.stderr, "passphrase") {
			t.Errorf("%s --out-dir: exit %d, %s", name, r.code, r.stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(f.dir, "nonexistdir")); err == nil {
		t.Error("sign created the missing output directory")
	}
	// The existing-output refusal also comes before the prompt.
	if r := f.sign(t); r.code != exitOK {
		t.Fatalf("sign: %d %s", r.code, r.stderr)
	}
	r := runCLI(t, "sign", "--key", f.key, "--msi", f.msi, "--version", "0.5.0", "--restic-version", "0.19.1",
		"--restic-sha256", resticHash)
	if r.code != exitFailure || !strings.Contains(r.stderr, "refusing to overwrite") || strings.Contains(r.stderr, "passphrase") {
		t.Errorf("existing outputs: exit %d, %s", r.code, r.stderr)
	}
}

// A bad --out is the caller's input (exit 2), found before the passphrase is
// asked for twice: without --passphrase-file the prompt would fail first if it
// came first, because go test's standard input is not a console.
func TestKeygenChecksTheOutputFirst(t *testing.T) {
	dir := t.TempDir()
	aFile := writeFile(t, filepath.Join(dir, "a-file"), []byte("x"))
	cases := map[string]struct{ out, want string }{
		"missing directory":    {filepath.Join(dir, "nonexistdir", "release.key"), "does not exist"},
		"parent is a file":     {filepath.Join(aFile, "release.key"), "not a directory"},
		"key file exists":      {aFile, "refusing to overwrite"},
		"missing nested parts": {filepath.Join(dir, "a", "b", "release.key"), "does not exist"},
	}
	for name, c := range cases {
		r := runCLI(t, "keygen", "--out", c.out)
		if r.code != exitFailure || !strings.Contains(r.stderr, c.want) || strings.Contains(r.stderr, "passphrase") {
			t.Errorf("%s: exit %d, %s", name, r.code, r.stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "nonexistdir")); err == nil {
		t.Error("keygen created the missing directory")
	}
	// The write check leaves nothing behind, and a good --out still works.
	pass := writeFile(t, filepath.Join(dir, "pass.txt"), []byte(testPass+"\n"))
	if r := runCLI(t, "keygen", "--out", filepath.Join(dir, "release.key"), "--passphrase-file", pass); r.code != exitOK {
		t.Fatalf("keygen: %d %s", r.code, r.stderr)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".cryo-release-write-check-") {
			t.Errorf("the write check left %s", e.Name())
		}
	}
}

// A directory that takes no new file is refused before the prompt. Only where
// a mode bit can make it so for this user (not on Windows, not as root).
func TestKeygenRefusesAnUnwritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a read-only directory mode does not stop this user here")
	}
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	r := runCLI(t, "keygen", "--out", filepath.Join(dir, "release.key"))
	if r.code != exitFailure || !strings.Contains(r.stderr, "does not take a new file") || strings.Contains(r.stderr, "passphrase") {
		t.Errorf("read-only directory: exit %d, %s", r.code, r.stderr)
	}
}

// keys prints each well-formed key in canonical form and refuses a malformed
// list, a duplicate and an empty one: what build.ps1 relies on before it
// compiles an agent.
func TestKeys(t *testing.T) {
	a, b := newFixture(t), newFixture(t)
	r := runCLI(t, "keys", "--pub", " "+a.pub+" , "+b.pub)
	if r.code != exitOK || r.stdout != a.pub+"\n"+b.pub+"\n" {
		t.Errorf("two keys: %d %q %s", r.code, r.stdout, r.stderr)
	}
	for name, pub := range map[string]string{
		"malformed": a.pub + ",cryo-release-ed25519:bad",
		"duplicate": a.pub + "," + a.pub,
		"blank":     " ",
		"trailing":  a.pub + ",",
	} {
		if r := runCLI(t, "keys", "--pub", pub); r.code != exitFailure || r.stdout != "" {
			t.Errorf("%s: exit %d, stdout %q", name, r.code, r.stdout)
		}
	}
	if r := runCLI(t, "keys"); r.code != exitUsage {
		t.Errorf("keys without --pub: %d", r.code)
	}
}
