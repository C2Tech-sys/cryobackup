package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

func testReleaseKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := release.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return k.String()
}

// ADR 0041: both release keys empty is updates off; both set is on; one without the other and
// a malformed key are configuration errors that never repeat the key.
func TestReleaseConfig(t *testing.T) {
	base, err := Load("config.example.json", noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if base.UpdatesOn() || base.ReleasesDir != "" || base.ReleasePublicKeys != "" {
		t.Fatalf("the example switches updates on: %+v", base)
	}
	if keys, err := base.ReleaseKeys(); err != nil || len(keys) != 0 {
		t.Fatalf("no keys = %v, %v", keys, err)
	}
	k1, k2 := testReleaseKey(t), testReleaseKey(t)
	dir := t.TempDir()
	for _, c := range []struct {
		name, dir, keys, problem string
	}{
		{"both set", dir, k1, ""},
		{"two keys, spaces around", dir, k1 + " , " + k2, ""},
		{"a directory without keys", dir, "", "release_public_keys is empty"},
		{"keys without a directory", "", k1, "releases_dir is empty"},
		{"a malformed key", dir, "cryo-release-ed25519:0123456789abcdef:AAAA", "release_public_keys: release keys: entry 1"},
		{"the same key twice", dir, k1 + "," + k1, "listed twice"},
	} {
		cfg := base
		cfg.ReleasesDir, cfg.ReleasePublicKeys = c.dir, c.keys
		err := cfg.Validate()
		switch {
		case c.problem == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.problem != "" && (err == nil || !strings.Contains(err.Error(), c.problem)):
			t.Errorf("%s: err = %v, want %q", c.name, err, c.problem)
		case err != nil && strings.Contains(err.Error(), "AAAA"):
			t.Errorf("%s: the error repeats the key: %v", c.name, err)
		}
		if c.problem == "" && !cfg.UpdatesOn() {
			t.Errorf("%s: updates off", c.name)
		}
	}
	// The environment sets both, like every other key.
	env := map[string]string{"CRYO_RELEASES_DIR": dir, "CRYO_RELEASE_PUBLIC_KEYS": k1}
	cfg, err := Load("config.example.json", func(k string) string { return env[k] })
	if err != nil || cfg.ReleasesDir != dir || cfg.ReleasePublicKeys != k1 {
		t.Fatalf("env = %+v, %v", cfg, err)
	}
	if keys, err := cfg.ReleaseKeys(); err != nil || len(keys) != 1 || keys[0].String() != k1 {
		t.Fatalf("keys = %v, %v", keys, err)
	}
}

func TestCheckReleasesDir(t *testing.T) {
	var c Config
	if err := c.CheckReleasesDir(); err != nil {
		t.Fatalf("unset: %v", err)
	}
	c.ReleasesDir = t.TempDir()
	if err := c.CheckReleasesDir(); err != nil {
		t.Fatalf("an empty directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(c.ReleasesDir, "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckReleasesDir(); err != nil {
		t.Fatalf("a directory with a file: %v", err)
	}
	missing := filepath.Join(c.ReleasesDir, "nope")
	for _, p := range []string{missing, filepath.Join(c.ReleasesDir, "x")} {
		c.ReleasesDir = p
		err := c.CheckReleasesDir()
		if !errors.Is(err, ErrReleasesDir) || strings.Contains(err.Error(), p) {
			t.Errorf("%s: %v, want ErrReleasesDir without the path", filepath.Base(p), err)
		}
	}
}
