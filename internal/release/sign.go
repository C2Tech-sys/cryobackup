package release

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
)

// SignatureDomain precedes the manifest bytes in the signed message, so a
// release signature cannot be replayed as a signature of anything else.
const SignatureDomain = "cryobackup release manifest v1\n"

// Verification errors. Together with *ManifestError (ErrManifestInvalid) they
// map one to one onto the update failure reasons unknown_key,
// signature_invalid and manifest_invalid (internal/api).
var (
	// ErrUnknownKey: the signature names a key id that no trusted key has.
	ErrUnknownKey = errors.New("release signature: signed by a key this build does not trust")
	// ErrSignatureInvalid: the signature string is malformed, or it does not
	// verify over the manifest bytes with the key it names.
	ErrSignatureInvalid = errors.New("release signature: invalid")
)

// signedMessage is SignatureDomain followed by the manifest bytes, exactly.
func signedMessage(manifest []byte) []byte {
	msg := make([]byte, 0, len(SignatureDomain)+len(manifest))
	msg = append(msg, SignatureDomain...)
	return append(msg, manifest...)
}

// Sign signs the manifest bytes with priv and returns the signature string
// "ed25519:<key_id>:<base64>". It refuses bytes that are not a valid manifest
// (the *ManifestError), so the operator can never sign something every agent
// would refuse.
func Sign(priv ed25519.PrivateKey, manifest []byte) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("release signature: the private key is not an Ed25519 key")
	}
	if _, err := ParseManifest(manifest); err != nil {
		return "", err
	}
	return signRaw(priv, manifest), nil
}

// signRaw signs any bytes; Sign is the public form and validates first.
func signRaw(priv ed25519.PrivateKey, manifest []byte) string {
	pub := priv.Public().(ed25519.PublicKey)
	sig := ed25519.Sign(priv, signedMessage(manifest))
	return SignaturePrefix + ":" + KeyID(pub) + ":" + base64.StdEncoding.EncodeToString(sig)
}

// ParseSignature splits a signature string into its key id and the 64-byte
// signature. A malformed string is ErrSignatureInvalid.
func ParseSignature(s string) (keyID string, sig []byte, err error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 || parts[0] != SignaturePrefix || !isLowerHexN(parts[1], KeyIDLen) {
		return "", nil, ErrSignatureInvalid
	}
	raw, ok := decodeBase64(parts[2])
	if !ok || len(raw) != ed25519.SignatureSize {
		return "", nil, ErrSignatureInvalid
	}
	return parts[1], raw, nil
}

// Verify checks sig over the manifest bytes against the trusted keys and
// returns the decoded, validated manifest. In order: the signature string
// must be well formed (else ErrSignatureInvalid); a trusted key must have its
// id (else ErrUnknownKey); the bytes must not exceed MaxManifestSize (else a
// *ManifestError); the signature must verify over SignatureDomain + manifest
// (else ErrSignatureInvalid); only then are the bytes decoded, and a manifest
// that does not parse or validate is a *ManifestError. Nothing is decoded
// before the signature verifies, so a parser bug cannot be reached with
// unsigned input.
//
// A signature string with surrounding whitespace (a .sig file ends in a
// newline) is accepted: the whitespace is not part of the signature.
func Verify(trusted []PublicKey, manifest []byte, sig string) (Manifest, error) {
	id, raw, err := ParseSignature(strings.TrimSpace(sig))
	if err != nil {
		return Manifest{}, err
	}
	// The id is recomputed from each key rather than read from PublicKey.ID,
	// so a hand-built PublicKey with a wrong id cannot select a key.
	var key ed25519.PublicKey
	for _, k := range trusted {
		if len(k.Key) == ed25519.PublicKeySize && KeyID(k.Key) == id {
			key = k.Key
			break
		}
	}
	if key == nil {
		return Manifest{}, ErrUnknownKey
	}
	if len(manifest) > MaxManifestSize {
		return Manifest{}, manifestErr("manifest", "is larger than 64 KiB")
	}
	if !ed25519.Verify(key, signedMessage(manifest), raw) {
		return Manifest{}, ErrSignatureInvalid
	}
	return ParseManifest(manifest)
}
