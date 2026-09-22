// Package secret encrypts the credentials that must stay recoverable:
// qBittorrent passwords and the Prowlarr API key. Both are replayed to
// their services on every connection, so hashing is not an option.
//
// The app's own login password is different — it is only ever verified,
// so it is hashed with argon2id by package auth and never decryptable.
package secret

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/crypto/chacha20poly1305"
)

// KeySize is the required key length in bytes.
const KeySize = chacha20poly1305.KeySize

// ErrUndecryptable is returned when a ciphertext does not open under the
// current key. Callers surface this per row rather than failing to start:
// losing the key means re-entering credentials, nothing worse.
var ErrUndecryptable = errors.New("secret: cannot decrypt (wrong or rotated key?)")

// Box seals and opens values with XChaCha20-Poly1305.
type Box struct {
	aead interface {
		Seal(dst, nonce, plaintext, additionalData []byte) []byte
		Open(dst, nonce, ciphertext, additionalData []byte) ([]byte, error)
		NonceSize() int
	}
}

// New returns a Box using the given 32-byte key.
func New(key []byte) (*Box, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("secret: key must be %d bytes, got %d", KeySize, len(key))
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("secret: %w", err)
	}
	return &Box{aead: aead}, nil
}

// Seal encrypts plaintext, binding it to ad so a ciphertext cannot be
// moved between rows. The nonce is prepended to the returned blob.
func (b *Box) Seal(plaintext string, ad string) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("secret: nonce: %w", err)
	}
	return b.aead.Seal(nonce, nonce, []byte(plaintext), []byte(ad)), nil
}

// Open reverses Seal. A failure is ErrUndecryptable, never a panic.
func (b *Box) Open(blob []byte, ad string) (string, error) {
	n := b.aead.NonceSize()
	if len(blob) < n {
		return "", ErrUndecryptable
	}
	out, err := b.aead.Open(nil, blob[:n], blob[n:], []byte(ad))
	if err != nil {
		return "", ErrUndecryptable
	}
	return string(out), nil
}

// AD builds the associated data for a row, e.g. AD("instance", 3).
func AD(kind string, id int64) string { return fmt.Sprintf("%s:%d", kind, id) }

// GenerateKey returns a new random key.
func GenerateKey() []byte {
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		panic("secret: system entropy unavailable: " + err.Error())
	}
	return k
}

// Encode renders a key for storage in a file or environment variable.
func Encode(key []byte) string { return base64.StdEncoding.EncodeToString(key) }

// Decode parses a base64 key and checks its length.
func Decode(s string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(trimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("secret: key is not valid base64: %w", err)
	}
	if len(raw) != KeySize {
		return nil, fmt.Errorf("secret: key must decode to %d bytes, got %d", KeySize, len(raw))
	}
	return raw, nil
}

// Resolve finds the encryption key, in the documented order: an inline
// value, a key file, or one generated next to the database on first run.
// It reports the source so startup can log where the key came from.
func Resolve(inline, keyFile, dbPath string) (key []byte, source string, err error) {
	if inline != "" {
		k, err := Decode(inline)
		return k, "config", err
	}
	if keyFile != "" {
		k, err := readKeyFile(keyFile)
		return k, "file:" + keyFile, err
	}

	generated := dbPath + ".key"
	if _, statErr := os.Stat(generated); statErr == nil {
		k, err := readKeyFile(generated)
		return k, "file:" + generated, err
	} else if !os.IsNotExist(statErr) {
		return nil, "", fmt.Errorf("secret: checking %s: %w", generated, statErr)
	}

	k := GenerateKey()
	if dir := filepath.Dir(generated); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, "", fmt.Errorf("secret: creating %s: %w", dir, err)
		}
	}
	if err := os.WriteFile(generated, []byte(Encode(k)+"\n"), 0o600); err != nil {
		return nil, "", fmt.Errorf("secret: writing %s: %w", generated, err)
	}
	return k, "generated:" + generated, nil
}

func readKeyFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("secret: reading key file: %w", err)
	}
	return Decode(string(raw))
}

// Redact replaces a value with a fixed marker, preserving only whether it
// was set. Used wherever a secret would otherwise reach a log or an API
// response.
func Redact(s string) string {
	if s == "" {
		return ""
	}
	return "<redacted>"
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && isSpace(s[start]) {
		start++
	}
	for end > start && isSpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}
