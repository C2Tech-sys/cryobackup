package release

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Private key file constants (format 1).
const (
	// KeyFileFormat is the only key file format.
	KeyFileFormat = 1
	// KeyFileKind is the key file's "kind", so a file of another sort is
	// never taken for a release key.
	KeyFileKind = "cryobackup-release-key"
	// MinPassphraseLen is the shortest passphrase SealKeyFile accepts, in
	// characters (Unicode code points).
	MinPassphraseLen = 12
	// MaxKeyFileSize caps the key file's size; a real one is about 500 bytes.
	MaxKeyFileSize = 4 << 10

	// The KDF and cipher of format 1. The parameters are fixed, not read
	// from the file: a changed file cannot make OpenKeyFile weaker or ask
	// it for gigabytes of memory.
	kdfName      = "argon2id"
	kdfTime      = 3
	kdfMemoryKiB = 64 << 10 // 64 MiB
	kdfThreads   = 4
	kdfSaltLen   = 16
	cipherName   = "aes-256-gcm"
	gcmNonceLen  = 12
	gcmTagLen    = 16
)

var (
	// ErrKeyFileOpen: the key file could not be decrypted. It is the one
	// error for a wrong passphrase, a changed ciphertext, salt or nonce, and
	// a changed public key (which is the additional data), because AES-GCM
	// cannot tell these apart, and nothing is returned in any of them.
	ErrKeyFileOpen = errors.New("release key file: wrong passphrase, or the file was changed")
	// ErrKeyFileInvalid: the file is not a format-1 release key file.
	ErrKeyFileInvalid = errors.New("release key file: not a valid CryoBackup release key file")
	// ErrPassphraseTooShort: SealKeyFile was given fewer than
	// MinPassphraseLen characters.
	ErrPassphraseTooShort = errors.New("release key file: the passphrase must be at least 12 characters")
)

// keyFile is the JSON form of the private key file.
type keyFile struct {
	Format    int           `json:"format"`
	Kind      string        `json:"kind"`
	KeyID     string        `json:"key_id"`
	PublicKey string        `json:"public_key"`
	KDF       keyFileKDF    `json:"kdf"`
	Cipher    keyFileCipher `json:"cipher"`
}

type keyFileKDF struct {
	Name      string `json:"name"`
	Time      uint32 `json:"time"`
	MemoryKiB uint32 `json:"memory_kib"`
	Threads   uint8  `json:"threads"`
	Salt      string `json:"salt"` // base64 std
}

type keyFileCipher struct {
	Name       string `json:"name"`
	Nonce      string `json:"nonce"`      // base64 std
	Ciphertext string `json:"ciphertext"` // base64 std: the 32-byte seed sealed, with its 16-byte tag
}

// GenerateKey makes a new release key pair from crypto/rand.
func GenerateKey() (ed25519.PrivateKey, PublicKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, PublicKey{}, err
	}
	k, err := NewPublicKey(pub)
	return priv, k, err
}

// SealKeyFile encrypts priv under passphrase and returns the key file's
// bytes (indented JSON with a final newline). The passphrase must be at least
// MinPassphraseLen characters of valid UTF-8.
func SealKeyFile(priv ed25519.PrivateKey, passphrase []byte) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("release key file: the private key is not an Ed25519 key")
	}
	if !utf8.Valid(passphrase) || utf8.RuneCount(passphrase) < MinPassphraseLen {
		return nil, ErrPassphraseTooShort
	}
	pub, err := NewPublicKey(priv.Public().(ed25519.PublicKey))
	if err != nil {
		return nil, err
	}
	salt := make([]byte, kdfSaltLen)
	nonce := make([]byte, gcmNonceLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	aead, err := newAEAD(passphrase, salt)
	if err != nil {
		return nil, err
	}
	pubStr := pub.String()
	ct := aead.Seal(nil, nonce, priv.Seed(), []byte(pubStr))
	f := keyFile{
		Format: KeyFileFormat, Kind: KeyFileKind, KeyID: pub.ID, PublicKey: pubStr,
		KDF: keyFileKDF{Name: kdfName, Time: kdfTime, MemoryKiB: kdfMemoryKiB, Threads: kdfThreads,
			Salt: base64.StdEncoding.EncodeToString(salt)},
		Cipher: keyFileCipher{Name: cipherName, Nonce: base64.StdEncoding.EncodeToString(nonce),
			Ciphertext: base64.StdEncoding.EncodeToString(ct)},
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// KeyFilePublicKey reads the public key of a key file without the
// passphrase. It checks the file's form and that key_id matches the public
// key; that the public key belongs to the encrypted seed is proven only by
// OpenKeyFile.
func KeyFilePublicKey(data []byte) (PublicKey, error) {
	_, pub, err := parseKeyFile(data)
	return pub, err
}

// OpenKeyFile decrypts a key file with passphrase and returns the private key
// and its public key. Any failure to decrypt is ErrKeyFileOpen; a file that
// is not a format-1 key file is ErrKeyFileInvalid. It never returns a partial
// key.
func OpenKeyFile(data, passphrase []byte) (ed25519.PrivateKey, PublicKey, error) {
	f, pub, err := parseKeyFile(data)
	if err != nil {
		return nil, PublicKey{}, err
	}
	salt, _ := decodeBase64(f.KDF.Salt)
	nonce, _ := decodeBase64(f.Cipher.Nonce)
	ct, _ := decodeBase64(f.Cipher.Ciphertext)
	aead, err := newAEAD(passphrase, salt)
	if err != nil {
		return nil, PublicKey{}, err
	}
	seed, err := aead.Open(nil, nonce, ct, []byte(f.PublicKey))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, PublicKey{}, ErrKeyFileOpen
	}
	priv := ed25519.NewKeyFromSeed(seed)
	clear(seed)
	if !priv.Public().(ed25519.PublicKey).Equal(pub.Key) {
		clear(priv)
		return nil, PublicKey{}, ErrKeyFileOpen
	}
	return priv, pub, nil
}

// parseKeyFile decodes the file strictly and checks every field but the
// ciphertext's contents.
func parseKeyFile(data []byte) (keyFile, PublicKey, error) {
	var f keyFile
	if len(data) > MaxKeyFileSize {
		return f, PublicKey{}, ErrKeyFileInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return f, PublicKey{}, ErrKeyFileInvalid
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return f, PublicKey{}, ErrKeyFileInvalid
	}
	pub, err := ParsePublicKey(f.PublicKey)
	if err != nil || f.Format != KeyFileFormat || f.Kind != KeyFileKind || f.KeyID != pub.ID {
		return f, PublicKey{}, ErrKeyFileInvalid
	}
	k := f.KDF
	if k.Name != kdfName || k.Time != kdfTime || k.MemoryKiB != kdfMemoryKiB || k.Threads != kdfThreads ||
		decodedLen(k.Salt) != kdfSaltLen || f.Cipher.Name != cipherName ||
		decodedLen(f.Cipher.Nonce) != gcmNonceLen || decodedLen(f.Cipher.Ciphertext) != ed25519.SeedSize+gcmTagLen {
		return f, PublicKey{}, ErrKeyFileInvalid
	}
	return f, pub, nil
}

// decodedLen is the length of the canonical standard base64 s decodes to, or -1.
func decodedLen(s string) int {
	b, ok := decodeBase64(s)
	if !ok {
		return -1
	}
	return len(b)
}

// newAEAD derives the AES-256 key from the passphrase with Argon2id and
// returns the GCM. The derived key is cleared once the cipher holds it.
func newAEAD(passphrase, salt []byte) (cipher.AEAD, error) {
	key := argon2.IDKey(passphrase, salt, kdfTime, kdfMemoryKiB, kdfThreads, 32)
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
