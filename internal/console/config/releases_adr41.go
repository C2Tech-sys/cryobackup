package config

import (
	"errors"
	"io"
	"os"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// Agent self-update (ADR 0041 decision 7). The console registers a release only from
// releases_dir, and only if its signature verifies against one of release_public_keys. The
// private key never touches the console.
//
// Both keys empty means updates are off: the release-check job registers nothing and the agent
// API offers nothing. One without the other is refused, because each half alone looks like a
// working setup and is not: a directory without keys verifies nothing, keys without a directory
// have nothing to read.

// UpdatesOn reports whether agent self-update is configured (releases_dir is set). Validate has
// made sure the keys come with it.
func (c Config) UpdatesOn() bool { return c.ReleasesDir != "" }

// ReleaseKeys parses release_public_keys. Empty is no keys and no error.
func (c Config) ReleaseKeys() ([]release.PublicKey, error) {
	return release.ParseTrustedKeys(c.ReleasePublicKeys)
}

// releaseProblems is Validate's part for the two keys. It does not touch the filesystem
// (CheckReleasesDir does, at start). A malformed key is named by its position, never repeated.
func (c Config) releaseProblems() []string {
	var out []string
	keys, err := c.ReleaseKeys()
	if err != nil {
		out = append(out, "release_public_keys: "+err.Error())
	}
	switch {
	case c.ReleasesDir != "" && err == nil && len(keys) == 0:
		out = append(out, "releases_dir is set but release_public_keys is empty: list the release public key(s) the releases are signed with, or clear releases_dir to switch agent updates off")
	case c.ReleasesDir == "" && len(keys) > 0:
		out = append(out, "release_public_keys is set but releases_dir is empty: name the directory the signed releases are copied into, or clear release_public_keys to switch agent updates off")
	}
	return out
}

// ErrReleasesDir is CheckReleasesDir's error: releases_dir is set and is not a readable directory.
var ErrReleasesDir = errors.New("config: releases_dir is not a directory the console can read")

// CheckReleasesDir checks, at start, that a configured releases_dir exists and is a directory
// the console can list. Unset is fine (updates are off). The error does not repeat the path.
func (c Config) CheckReleasesDir() error {
	if c.ReleasesDir == "" {
		return nil
	}
	info, err := os.Stat(c.ReleasesDir)
	if err != nil || !info.IsDir() {
		return ErrReleasesDir
	}
	f, err := os.Open(c.ReleasesDir)
	if err != nil {
		return ErrReleasesDir
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return ErrReleasesDir
	}
	return nil
}
