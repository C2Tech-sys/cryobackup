package release

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const testPassphrase = "correct horse battery staple"

// sealed returns a sealed key file for a fixed key (each call has a new salt
// and nonce).
func sealed(t *testing.T) ([]byte, PublicKey) {
	t.Helper()
	priv, pub := testKey(t, 7)
	b, err := SealKeyFile(priv, []byte(testPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	return b, pub
}

// editKeyFile decodes a key file, applies f to its generic form and encodes it.
func editKeyFile(t *testing.T, b []byte, f func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	f(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestKeyFileRoundTrip(t *testing.T) {
	priv, pub := testKey(t, 7)
	b, pub2 := sealed(t)
	if pub2.ID != pub.ID {
		t.Fatal("fixture")
	}
	// Nothing secret is in the clear.
	for _, secret := range [][]byte{priv.Seed(), []byte(base64.StdEncoding.EncodeToString(priv.Seed())), []byte(testPassphrase)} {
		if bytes.Contains(b, secret) {
			t.Fatal("the key file holds the seed or the passphrase in the clear")
		}
	}
	var f map[string]any
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if f["format"] != float64(1) || f["kind"] != "cryobackup-release-key" || f["key_id"] != pub.ID || f["public_key"] != pub.String() {
		t.Errorf("key file header: %v", f)
	}
	kdf := f["kdf"].(map[string]any)
	if kdf["name"] != "argon2id" || kdf["time"] != float64(3) || kdf["memory_kib"] != float64(65536) || kdf["threads"] != float64(4) {
		t.Errorf("kdf: %v", kdf)
	}
	if f["cipher"].(map[string]any)["name"] != "aes-256-gcm" {
		t.Errorf("cipher: %v", f["cipher"])
	}

	got, gotPub, err := OpenKeyFile(b, []byte(testPassphrase))
	if err != nil {
		t.Fatalf("OpenKeyFile: %v", err)
	}
	if !got.Equal(priv) || gotPub.ID != pub.ID || !gotPub.Key.Equal(pub.Key) {
		t.Error("OpenKeyFile returned another key")
	}
	kp, err := KeyFilePublicKey(b)
	if err != nil || kp.String() != pub.String() {
		t.Errorf("KeyFilePublicKey = %v, %v", kp, err)
	}
	// A fresh salt and nonce every time.
	b2, err := SealKeyFile(priv, []byte(testPassphrase))
	if err != nil || bytes.Equal(b, b2) {
		t.Errorf("two seals are identical (salt or nonce reused): %v", err)
	}
}

func TestKeyFileRefusals(t *testing.T) {
	b, _ := sealed(t)
	open := func(data []byte, pass string) error {
		priv, pub, err := OpenKeyFile(data, []byte(pass))
		if err != nil && (priv != nil || pub.Key != nil || pub.ID != "") {
			t.Errorf("a failed open returned part of a key")
		}
		return err
	}
	t.Run("wrong passphrase", func(t *testing.T) {
		for _, p := range []string{"correct horse battery stapl", "Correct horse battery staple", "", testPassphrase + " "} {
			if err := open(b, p); !errors.Is(err, ErrKeyFileOpen) {
				t.Errorf("passphrase %q: %v, want ErrKeyFileOpen", p, err)
			}
		}
	})
	t.Run("tampered ciphertext", func(t *testing.T) {
		tampered := editKeyFile(t, b, func(m map[string]any) {
			c := m["cipher"].(map[string]any)
			raw, _ := base64.StdEncoding.DecodeString(c["ciphertext"].(string))
			raw[3] ^= 0x40
			c["ciphertext"] = base64.StdEncoding.EncodeToString(raw)
		})
		if err := open(tampered, testPassphrase); !errors.Is(err, ErrKeyFileOpen) {
			t.Errorf("err = %v, want ErrKeyFileOpen", err)
		}
	})
	t.Run("tampered salt and nonce", func(t *testing.T) {
		for _, field := range []string{"kdf.salt", "cipher.nonce"} {
			sec, key, _ := strings.Cut(field, ".")
			tampered := editKeyFile(t, b, func(m map[string]any) {
				s := m[sec].(map[string]any)
				raw, _ := base64.StdEncoding.DecodeString(s[key].(string))
				raw[0] ^= 1
				s[key] = base64.StdEncoding.EncodeToString(raw)
			})
			if err := open(tampered, testPassphrase); !errors.Is(err, ErrKeyFileOpen) {
				t.Errorf("%s: %v, want ErrKeyFileOpen", field, err)
			}
		}
	})
	t.Run("tampered public key", func(t *testing.T) {
		// Another valid key with its own matching id: the form checks pass, the
		// additional data does not.
		_, other := testKey(t, 8)
		tampered := editKeyFile(t, b, func(m map[string]any) {
			m["public_key"], m["key_id"] = other.String(), other.ID
		})
		if _, err := KeyFilePublicKey(tampered); err != nil {
			t.Fatalf("the swapped file should still be well formed: %v", err)
		}
		if err := open(tampered, testPassphrase); !errors.Is(err, ErrKeyFileOpen) {
			t.Errorf("err = %v, want ErrKeyFileOpen", err)
		}
		// key_id that does not match public_key is malformed.
		mismatch := editKeyFile(t, b, func(m map[string]any) { m["key_id"] = other.ID })
		if err := open(mismatch, testPassphrase); !errors.Is(err, ErrKeyFileInvalid) {
			t.Errorf("mismatched key_id: %v, want ErrKeyFileInvalid", err)
		}
	})
	t.Run("malformed files", func(t *testing.T) {
		cases := map[string][]byte{
			"empty":          nil,
			"not json":       []byte("hello"),
			"trailing data":  append(append([]byte(nil), b...), []byte("{}")...),
			"unknown field":  editKeyFile(t, b, func(m map[string]any) { m["seed"] = "x" }),
			"format 2":       editKeyFile(t, b, func(m map[string]any) { m["format"] = 2 }),
			"other kind":     editKeyFile(t, b, func(m map[string]any) { m["kind"] = "ssh-key" }),
			"weaker kdf":     editKeyFile(t, b, func(m map[string]any) { m["kdf"].(map[string]any)["time"] = 1 }),
			"huge memory":    editKeyFile(t, b, func(m map[string]any) { m["kdf"].(map[string]any)["memory_kib"] = 1 << 30 }),
			"other kdf":      editKeyFile(t, b, func(m map[string]any) { m["kdf"].(map[string]any)["name"] = "scrypt" }),
			"short salt":     editKeyFile(t, b, func(m map[string]any) { m["kdf"].(map[string]any)["salt"] = "AAAA" }),
			"other cipher":   editKeyFile(t, b, func(m map[string]any) { m["cipher"].(map[string]any)["name"] = "aes-128-gcm" }),
			"short cipher":   editKeyFile(t, b, func(m map[string]any) { m["cipher"].(map[string]any)["ciphertext"] = "AAAA" }),
			"bad public key": editKeyFile(t, b, func(m map[string]any) { m["public_key"] = "cryo-release-ed25519:x:y" }),
			"oversize":       append(append([]byte(nil), b...), bytes.Repeat([]byte(" "), MaxKeyFileSize)...),
		}
		for name, data := range cases {
			if err := open(data, testPassphrase); !errors.Is(err, ErrKeyFileInvalid) {
				t.Errorf("%s: %v, want ErrKeyFileInvalid", name, err)
			}
			if _, err := KeyFilePublicKey(data); !errors.Is(err, ErrKeyFileInvalid) {
				t.Errorf("%s: KeyFilePublicKey: %v, want ErrKeyFileInvalid", name, err)
			}
		}
	})
	t.Run("short passphrase", func(t *testing.T) {
		priv, _ := testKey(t, 7)
		for _, p := range []string{"", "elevenchars", "ünïcödé-11c", "short\xff\xfe\xfd\xfc\xfb\xfa\xf9"} {
			if _, err := SealKeyFile(priv, []byte(p)); !errors.Is(err, ErrPassphraseTooShort) {
				t.Errorf("passphrase %q: %v, want ErrPassphraseTooShort", p, err)
			}
		}
		if _, err := SealKeyFile(priv, []byte("ünïcödé-12ch")); err != nil {
			t.Errorf("12 characters: %v", err)
		}
	})
}

func TestGenerateKey(t *testing.T) {
	priv, pub, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	b := okManifestBytes(t)
	sig, err := Sign(priv, b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify([]PublicKey{pub}, b, sig); err != nil {
		t.Errorf("a generated key does not verify its own signature: %v", err)
	}
	_, pub2, _ := GenerateKey()
	if pub2.ID == pub.ID {
		t.Error("two generated keys are the same")
	}
}
