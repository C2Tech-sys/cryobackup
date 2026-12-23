package jobs

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

type releaseCheckEnv struct {
	st   *store.Store
	dir  string
	priv ed25519.PrivateKey
	job  *ReleaseCheck
	logs *bytes.Buffer
}

func newReleaseCheckEnv(t *testing.T) *releaseCheckEnv {
	t.Helper()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	st, err := store.OpenMemory(context.Background(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := release.NewPublicKey(pub)
	e := &releaseCheckEnv{st: st, dir: t.TempDir(), priv: priv, logs: &bytes.Buffer{}}
	e.job = &ReleaseCheck{Store: st, Dir: e.dir, Keys: []release.PublicKey{k}, Log: logx.New(e.logs, logx.LevelDebug)}
	return e
}

// publish writes <stem>.manifest.json, .sig and the MSI, signed with the env's key.
func (e *releaseCheckEnv) publish(t *testing.T, version, notes string) {
	t.Helper()
	stem := "CryoBackup-" + version
	msi := []byte("msi " + version)
	sum := sha256.Sum256(msi)
	m := release.Manifest{Format: release.ManifestFormat, Product: release.Product, Version: version,
		ReleasedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), MinWindowsBuild: 17763, ResticVersion: "0.18.1",
		ResticSHA256: strings.Repeat("c", 64), Notes: notes,
		Artifacts: []release.Artifact{{Name: stem + ".msi", Kind: release.ArtifactKindMSI, Size: int64(len(msi)), SHA256: hex.EncodeToString(sum[:])}}}
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := release.Sign(e.priv, raw)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{stem + ".manifest.json": raw, stem + ".manifest.sig": []byte(sig + "\n"), stem + ".msi": msi} {
		if err := os.WriteFile(filepath.Join(e.dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *releaseCheckEnv) run(t *testing.T) {
	t.Helper()
	if err := e.job.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
}

func (e *releaseCheckEnv) countAudit(t *testing.T, action string) int {
	t.Helper()
	l, err := e.st.ListAudit(context.Background(), store.ScopeAll(), store.AuditFilter{Action: action}, store.Page{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return len(l.Items)
}

func TestReleaseCheckRegistersOnceAndKeepsTheRegisteredRow(t *testing.T) {
	e := newReleaseCheckEnv(t)
	e.publish(t, "0.5.0", "first")
	e.run(t)
	r, err := e.st.GetRelease(context.Background(), "0.5.0")
	if err != nil || r.Channel != store.ReleaseChannelPilot || r.ArtifactRef != "CryoBackup-0.5.0.msi" {
		t.Fatalf("registered = %+v, %v", r, err)
	}
	raw, _ := os.ReadFile(filepath.Join(e.dir, "CryoBackup-0.5.0.manifest.json"))
	if !bytes.Equal(r.Manifest, raw) {
		t.Fatal("the stored manifest is not the file's bytes")
	}
	if n := e.countAudit(t, "release.register"); n != 1 {
		t.Fatalf("register audits = %d", n)
	}
	// Idempotent: more passes write nothing.
	e.run(t)
	e.run(t)
	if n := e.countAudit(t, "release.register"); n != 1 {
		t.Fatalf("register audits after three passes = %d", n)
	}
	// Re-signed with other bytes, same version: one WARN, the row untouched, no WARN on the next pass.
	e.publish(t, "0.5.0", "second")
	e.logs.Reset()
	e.run(t)
	if c := strings.Count(e.logs.String(), "registered_differs"); c != 1 {
		t.Fatalf("re-signed: %d warnings, logs %s", c, e.logs)
	}
	e.logs.Reset()
	e.run(t)
	if strings.Contains(e.logs.String(), "registered_differs") {
		t.Fatalf("the same re-signed file was reported twice: %s", e.logs)
	}
	after, _ := e.st.GetRelease(context.Background(), "0.5.0")
	if !bytes.Equal(after.Manifest, raw) || after.Signature != r.Signature || after.Notes != "first" {
		t.Fatalf("the registered row changed: %+v", after)
	}
}

func TestReleaseCheckReportsARejectedFileOncePerContent(t *testing.T) {
	e := newReleaseCheckEnv(t)
	e.publish(t, "0.6.0", "")
	if err := os.Remove(filepath.Join(e.dir, "CryoBackup-0.6.0.msi")); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	e.run(t)
	if c := strings.Count(e.logs.String(), "msi_missing"); c != 1 {
		t.Fatalf("missing MSI reported %d times: %s", c, e.logs)
	}
	if strings.Contains(e.logs.String(), e.dir) || strings.Contains(e.logs.String(), "ed25519:") {
		t.Fatalf("the log carries the path or the file's content: %s", e.logs)
	}
	if _, err := e.st.GetRelease(context.Background(), "0.6.0"); err == nil {
		t.Fatal("a rejected release was registered")
	}
	// Signed again (new content): reported again; then fixed: registered.
	e.publish(t, "0.6.0", "again")
	os.Remove(filepath.Join(e.dir, "CryoBackup-0.6.0.msi"))
	e.run(t)
	if c := strings.Count(e.logs.String(), "msi_missing"); c != 2 {
		t.Fatalf("new content not reported: %d", c)
	}
	e.publish(t, "0.6.0", "again")
	e.run(t)
	if _, err := e.st.GetRelease(context.Background(), "0.6.0"); err != nil {
		t.Fatalf("fixed release not registered: %v", err)
	}
}

func TestReleaseCheckWithUpdatesOffAndAnUnreadableDirectory(t *testing.T) {
	e := newReleaseCheckEnv(t)
	off := &ReleaseCheck{Store: e.st}
	if err := off.Run(context.Background()); err != nil {
		t.Fatalf("updates off: %v", err)
	}
	gone := &ReleaseCheck{Store: e.st, Dir: filepath.Join(e.dir, "missing"), Log: logx.New(e.logs, logx.LevelDebug)}
	err := gone.Run(context.Background())
	if err == nil || classOf(err) != ClassIO {
		t.Fatalf("missing directory: %v (class %s)", err, classOf(err))
	}
	if strings.Contains(e.logs.String(), "missing") && strings.Contains(e.logs.String(), e.dir) {
		t.Fatalf("the log carries the path: %s", e.logs)
	}
	sig := &Signal{}
	j := (&ReleaseCheck{Store: e.st, Dir: e.dir, Sig: sig}).Job()
	if j.Name != NameReleaseCheck || j.Every != DefaultReleaseCheckEvery || j.Signal == nil {
		t.Fatalf("job = %+v", j)
	}
}

// Files that cannot be read have no fingerprint: they are still reported, once, and a change of
// reason is reported again (security review of UP-B: a missing map key read as "" suppressed them).
func TestReleaseCheckReportsUnreadableFilesOnce(t *testing.T) {
	e := newReleaseCheckEnv(t)
	// A directory named like a manifest.
	if err := os.Mkdir(filepath.Join(e.dir, "folder.manifest.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	e.run(t)
	if c := strings.Count(e.logs.String(), `"file_id":"`+ReleaseFileID("folder.manifest.json")+`"`); c != 1 {
		t.Fatalf("a folder named like a manifest reported %d times: %s", c, e.logs)
	}
	if !strings.Contains(e.logs.String(), "not_regular_file") {
		t.Fatalf("reason missing: %s", e.logs)
	}
	// The folder becomes a manifest without a signature: a new reason, reported again.
	os.Remove(filepath.Join(e.dir, "folder.manifest.json"))
	if err := os.WriteFile(filepath.Join(e.dir, "folder.manifest.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	if !strings.Contains(e.logs.String(), "signature_missing") {
		t.Fatalf("a changed reason was not reported: %s", e.logs)
	}
	// A manifest that is a symbolic link (where the platform allows one).
	e.publish(t, "0.7.0", "")
	real := filepath.Join(t.TempDir(), "m.json")
	raw, _ := os.ReadFile(filepath.Join(e.dir, "CryoBackup-0.7.0.manifest.json"))
	if err := os.WriteFile(real, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(e.dir, "CryoBackup-0.7.0.manifest.json"))
	if err := os.Symlink(real, filepath.Join(e.dir, "CryoBackup-0.7.0.manifest.json")); err != nil {
		t.Skipf("symbolic links are not available here (Windows without developer mode): %v", err)
	}
	e.logs.Reset()
	e.run(t)
	e.run(t)
	if c := strings.Count(e.logs.String(), `"file_id":"`+ReleaseFileID("CryoBackup-0.7.0.manifest.json")+`"`); c != 1 || !strings.Contains(e.logs.String(), "not_regular_file") {
		t.Fatalf("a symlinked manifest reported %d times: %s", c, e.logs)
	}
	if _, err := e.st.GetRelease(context.Background(), "0.7.0"); err == nil {
		t.Fatal("a symlinked manifest was registered")
	}
}
