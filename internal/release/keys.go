package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

// Key and signature string prefixes.
const (
	// PublicKeyPrefix starts a public key string:
	// "cryo-release-ed25519:<key_id>:<base64 std of the 32-byte key>".
	PublicKeyPrefix = "cryo-release-ed25519"
	// SignaturePrefix starts a signature string:
	// "ed25519:<key_id>:<base64 std of the 64-byte signature>".
	SignaturePrefix = "ed25519"
	// KeyIDLen is the length of a key id: 16 lowercase hex characters, the
	// first 8 bytes of SHA-256(public key).
	KeyIDLen = 16
)

// PublicKey is a release public key with its id.
type PublicKey struct {
	// ID is KeyID(Key).
	ID string
	// Key is the 32-byte Ed25519 public key.
	Key ed25519.PublicKey
}

// errPublicKey is the one error a malformed public key string gives. It never
// repeats the input.
var errPublicKey = errors.New("not a release public key (want cryo-release-ed25519:<16 hex key id>:<base64 of 32 bytes>, id matching the key)")

// KeyID returns the id of a public key: the lowercase hex of the first 8
// bytes of SHA-256(pub).
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:KeyIDLen/2])
}

// NewPublicKey wraps a 32-byte Ed25519 public key with its id.
func NewPublicKey(pub ed25519.PublicKey) (PublicKey, error) {
	if len(pub) != ed25519.PublicKeySize {
		return PublicKey{}, errPublicKey
	}
	k := make(ed25519.PublicKey, ed25519.PublicKeySize)
	copy(k, pub)
	return PublicKey{ID: KeyID(k), Key: k}, nil
}

// String renders the public key string.
func (k PublicKey) String() string {
	return PublicKeyPrefix + ":" + k.ID + ":" + base64.StdEncoding.EncodeToString(k.Key)
}

// ParsePublicKey parses a public key string. It refuses anything but the
// exact form: the prefix, a 16-character lowercase hex id, standard padded
// base64 of exactly 32 bytes, and an id that matches the key.
func ParsePublicKey(s string) (PublicKey, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 || parts[0] != PublicKeyPrefix || !isLowerHexN(parts[1], KeyIDLen) {
		return PublicKey{}, errPublicKey
	}
	raw, ok := decodeBase64(parts[2])
	if !ok || len(raw) != ed25519.PublicKeySize {
		return PublicKey{}, errPublicKey
	}
	k := PublicKey{ID: parts[1], Key: ed25519.PublicKey(raw)}
	if KeyID(k.Key) != k.ID {
		return PublicKey{}, errPublicKey
	}
	return k, nil
}

// ParseTrustedKeys parses a comma-separated list of public key strings, the
// form of buildinfo.ReleaseKeys and of the console's configuration. Spaces
// and tabs around an entry are ignored. The empty string (or only
// whitespace) is no keys and not an error: an agent built without a release
// key never updates itself (ADR 0041 decision 2). Any malformed or empty entry
// is an error, and so is the same key listed twice.
func ParseTrustedKeys(s string) ([]PublicKey, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []PublicKey
	seen := map[string]bool{}
	for i, entry := range strings.Split(s, ",") {
		k, err := ParsePublicKey(strings.Trim(entry, " \t"))
		if err != nil {
			return nil, errors.New("release keys: entry " + strconv.Itoa(i+1) + ": " + err.Error())
		}
		if seen[k.ID] {
			return nil, errors.New("release keys: entry " + strconv.Itoa(i+1) + ": key " + k.ID + " is listed twice")
		}
		seen[k.ID] = true
		out = append(out, k)
	}
	return out, nil
}

func isLowerHexN(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// decodeBase64 decodes standard padded base64 and accepts only the canonical
// encoding: Go's decoder skips CR and LF even in strict mode, so the result
// is re-encoded and compared. A key or signature has exactly one spelling.
func decodeBase64(s string) ([]byte, bool) {
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || base64.StdEncoding.EncodeToString(b) != s {
		return nil, false
	}
	return b, true
}
