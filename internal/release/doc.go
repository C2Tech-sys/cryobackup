// Package release is the signed release contract of agent self-update
// (ADR 0041): the release manifest, the Ed25519 release keys that sign it,
// the signature format, release version numbers and the passphrase-protected
// private key file the operator keeps offline. The console (registering a
// release, serving GET /release) and the agent updater (deciding whether to
// install) both compile against this package, so the two can never disagree
// on what a valid release is.
//
// The package is pure Go and does no I/O: callers hand it bytes and get bytes
// or values back. It never logs and never reads the clock; the only
// randomness (a new key, a salt, a nonce) comes from crypto/rand.
//
// # The manifest
//
// A Manifest (format 1) names exactly what is installed: the product, its
// X.Y.Z version, the minimum Windows build, the restic version and hash inside
// the MSI, and one artifact (the MSI's file name, size and SHA-256). It does
// not name a ring or channel: who receives a release is the console's rollout
// decision, so promoting a release needs no new signature (ADR 0041 decision 9).
// ParseManifest decodes strictly: at most MaxManifestSize bytes, exactly one
// JSON object, object keys matched exactly (case included), no unknown and no
// duplicate keys, no trailing data, every field validated.
//
// # Keys and signatures
//
//	public key  cryo-release-ed25519:<key_id>:<base64 of the 32-byte key>
//	signature   ed25519:<key_id>:<base64 of the 64-byte signature>
//
// key_id is the lowercase hex of the first 8 bytes of SHA-256(public key), so a
// key string whose id does not match its key is refused. The signed message is
// SignatureDomain followed by the manifest's exact bytes: nothing is
// re-encoded or canonicalised, so the verifier checks what the signer wrote.
// The domain prefix keeps a release key's signature from meaning anything in
// another protocol.
//
// Verify picks the trusted key by the signature's key id, checks the signature
// over the prefixed bytes before it decodes anything, then decodes and
// validates the manifest. Its errors map one to one onto the agent's update
// failure reasons (internal/api UpdateReason):
//
//	ErrUnknownKey        unknown_key        no trusted key has the signature's id
//	ErrSignatureInvalid  signature_invalid  malformed signature, or it does not verify
//	*ManifestError       manifest_invalid   the signed bytes are not a valid manifest (Field names it)
//
// An agent may trust more than one key (ParseTrustedKeys), so a key is replaced
// by shipping its successor in a release signed with the old one.
//
// # The private key file
//
// SealKeyFile and OpenKeyFile write and read a JSON key file: the Ed25519 seed
// encrypted with AES-256-GCM under a key derived from the passphrase with
// Argon2id (time 3, 64 MiB, 4 threads, 16-byte random salt), the public key
// string as additional data. The public key and its id are in the clear so
// `cryo-release pubkey` needs no passphrase. A wrong passphrase, a changed
// ciphertext and a changed public key all fail as ErrKeyFileOpen; nothing
// returns part of a key.
package release
