// Package secrets encrypts credentials at rest. Stored secrets are sealed
// with a 256-bit master key using XChaCha20-Poly1305. Bundles use a key
// derived from the bundle password with Argon2id.
package secrets

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

const prefix = "v1:"

type Box struct {
	key []byte
}

// LoadOrCreate reads the master key, creating it (0400) if missing.
func LoadOrCreate(path string) (*Box, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		key, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if derr != nil || len(key) != chacha20poly1305.KeySize {
			return nil, fmt.Errorf("master key at %s is malformed", path)
		}

		return &Box{key: key}, nil
	}

	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	key := make([]byte, chacha20poly1305.KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}

	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(key)+"\n"), 0o400); err != nil {
		return nil, err
	}

	return &Box{key: key}, nil
}

// NewBox wraps a raw 32-byte key.
func NewBox(key []byte) (*Box, error) {
	if len(key) != chacha20poly1305.KeySize {
		return nil, errors.New("key must be 32 bytes")
	}

	return &Box{key: key}, nil
}

// Seal encrypts plaintext. Empty input stays empty so "not set" is visible.
func (b *Box) Seal(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}

	ct, err := b.SealBytes([]byte(plain))
	if err != nil {
		return "", err
	}

	return prefix + base64.StdEncoding.EncodeToString(ct), nil
}

// Open decrypts a value produced by Seal.
func (b *Box) Open(sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}

	if !strings.HasPrefix(sealed, prefix) {
		return "", errors.New("unknown secret format")
	}

	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, prefix))
	if err != nil {
		return "", err
	}

	pt, err := b.OpenBytes(raw)
	if err != nil {
		return "", err
	}

	return string(pt), nil
}

func (b *Box) SealBytes(plain []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(b.key)
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}

	return aead.Seal(nonce, nonce, plain, nil), nil
}

func (b *Box) OpenBytes(ct []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(b.key)
	if err != nil {
		return nil, err
	}

	if len(ct) < aead.NonceSize() {
		return nil, errors.New("ciphertext too short")
	}

	pt, err := aead.Open(nil, ct[:aead.NonceSize()], ct[aead.NonceSize():], nil)
	if err != nil {
		return nil, errors.New("decryption failed (wrong key or password, or damaged data)")
	}

	return pt, nil
}

// KDFParams are stored in a bundle header so the key can be re-derived.
type KDFParams struct {
	Algo    string `json:"algo"`
	Salt    []byte `json:"salt"`
	Time    uint32 `json:"time"`
	Memory  uint32 `json:"memoryKiB"`
	Threads uint8  `json:"threads"`
}

func NewKDFParams() (KDFParams, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return KDFParams{}, err
	}

	return KDFParams{Algo: "argon2id", Salt: salt, Time: 3, Memory: 64 * 1024, Threads: 2}, nil
}

// FromPassword derives a Box from a password.
func FromPassword(password string, p KDFParams) (*Box, error) {
	if p.Algo != "argon2id" {
		return nil, fmt.Errorf("unsupported kdf %q", p.Algo)
	}

	key := argon2.IDKey([]byte(password), p.Salt, p.Time, p.Memory, p.Threads, chacha20poly1305.KeySize)

	return NewBox(key)
}

// RandomToken returns a URL-safe random string with n bytes of entropy.
func RandomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)

	return base64.RawURLEncoding.EncodeToString(b)
}

// Hint returns the last 4 characters of a secret, for display.
func Hint(s string) string {
	if len(s) <= 4 {
		return strings.Repeat("•", len(s))
	}

	return "…" + s[len(s)-4:]
}
