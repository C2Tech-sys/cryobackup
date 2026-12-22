// Package buildinfo carries the version stamp that the build injects with
// -ldflags "-X github.com/c2tech-sys/cryobackup/internal/buildinfo.Version=...".
// Every binary prints it, every heartbeat reports it, and the console compares
// it against the release manifest to flag OUTDATED agents. ReleaseKeys and
// Publisher are the agent's self-update trust anchors (ADR 0041), also set
// with -X; both are empty in a plain build, which never updates itself.
package buildinfo

import "fmt"

var (
	// Version is the semantic version of this build, "dev" when built from a tree.
	Version = "dev"
	// Commit is the short git commit the build came from.
	Commit = "unknown"
	// Date is the UTC build date in RFC 3339.
	Date = "unknown"

	// ReleaseKeys is the comma-separated list of release public keys the agent
	// trusts for self-update, each "cryo-release-ed25519:<key_id>:<base64>"
	// (internal/release ParseTrustedKeys; `cryo-release pubkey` prints one).
	// Set with -X github.com/c2tech-sys/cryobackup/internal/buildinfo.ReleaseKeys=...
	//
	// Empty by default, and empty means the agent never updates itself: a
	// build from source without a release key keeps upgrading through its RMM,
	// as before (ADR 0041 decision 2). More than one key lets a release signed
	// with the old key ship its successor (decision 9).
	ReleaseKeys = ""

	// Publisher is the Authenticode publisher name the agent requires on a
	// downloaded MSI before it installs it, the second of the two independent
	// checks of ADR 0041 decision 2 (the manifest signature is the first).
	// Set with -X github.com/c2tech-sys/cryobackup/internal/buildinfo.Publisher=...
	//
	// Empty by default, and empty means the agent never updates itself: with
	// no publisher to match, no MSI can pass the check.
	Publisher = ""
)

// String renders the stamp the way every binary's "version" subcommand prints it.
func String(binary string) string {
	return fmt.Sprintf("%s %s (%s, %s)", binary, Version, Commit, Date)
}
