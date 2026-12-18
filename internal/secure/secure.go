// Package secure holds the small set of cryptographic helpers the platform
// uses: random tokens with stored hashes, field encryption and keyed
// lookup hashes. Everything is built on the Go standard library.
package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
)

// Keys are derived once from the master data key.
type Keys struct {
	enc    cipher.AEAD
	lookup []byte
}

// keyVersion is the first byte of every ciphertext, so the key can be
// rotated later without guessing which key sealed a value.
const keyVersion byte = 1

// NewKeys derives the encryption and lookup keys from a 32-byte master key.
func NewKeys(master []byte) (*Keys, error) {
	if len(master) != 32 {
		return nil, fmt.Errorf("data key must be 32 bytes, got %d", len(master))
	}
	encKey, err := hkdf.Key(sha256.New, master, nil, "lastmile field encryption v1", 32)
	if err != nil {
		return nil, err
	}
	lookupKey, err := hkdf.Key(sha256.New, master, nil, "lastmile lookup hash v1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Keys{enc: aead, lookup: lookupKey}, nil
}

// Encrypt seals plaintext with AES-256-GCM. The associated data binds the
// ciphertext to its purpose (for example "sim.msisdn"), so a value copied
// into another column will not decrypt.
func (k *Keys) Encrypt(plaintext []byte, purpose string) ([]byte, error) {
	nonce := make([]byte, k.enc.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+len(nonce)+len(plaintext)+k.enc.Overhead())
	out = append(out, keyVersion)
	out = append(out, nonce...)
	return k.enc.Seal(out, nonce, plaintext, []byte(purpose)), nil
}

// ErrDecrypt hides the reason a ciphertext failed to open.
var ErrDecrypt = errors.New("decryption failed")

// Decrypt opens a value produced by Encrypt with the same purpose.
func (k *Keys) Decrypt(ciphertext []byte, purpose string) ([]byte, error) {
	ns := k.enc.NonceSize()
	if len(ciphertext) < 1+ns+k.enc.Overhead() || ciphertext[0] != keyVersion {
		return nil, ErrDecrypt
	}
	nonce := ciphertext[1 : 1+ns]
	plain, err := k.enc.Open(nil, nonce, ciphertext[1+ns:], []byte(purpose))
	if err != nil {
		return nil, ErrDecrypt
	}
	return plain, nil
}

// LookupHash is a keyed hash for finding a row by a sensitive value (such as
// a phone number) without storing the value in clear.
func (k *Keys) LookupHash(value string) []byte {
	m := hmac.New(sha256.New, k.lookup)
	m.Write([]byte(value))
	return m.Sum(nil)
}

// Tokens -------------------------------------------------------------------

// Token kinds appear at the start of every credential, which makes leaked
// keys easy to spot (and to add to secret scanners).
const (
	KindAPIKey     = "lmk"
	KindProbeToken = "lmp"
)

const (
	prefixBytes = 5  // 8 base32 characters, stored in clear for lookup
	secretBytes = 32 // 256 bits of entropy, 52 base32 characters
)

// tokenEncoding is lowercase base32 without padding. Its alphabet (a-z, 2-7)
// never contains the "_" separator, so tokens always split cleanly.
var tokenEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// NewToken returns a credential of the form kind_prefix_secret, along with
// the prefix and the SHA-256 hash of the secret to store. The secret itself
// is never stored. A plain hash is enough because the secret is random and
// long; slow password hashes are for low-entropy human passwords.
func NewToken(kind string) (token, prefix string, hash []byte, err error) {
	p := make([]byte, prefixBytes)
	s := make([]byte, secretBytes)
	if _, err = rand.Read(p); err != nil {
		return "", "", nil, err
	}
	if _, err = rand.Read(s); err != nil {
		return "", "", nil, err
	}
	prefix = tokenEncoding.EncodeToString(p)
	secret := tokenEncoding.EncodeToString(s)
	sum := sha256.Sum256([]byte(secret))
	return kind + "_" + prefix + "_" + secret, prefix, sum[:], nil
}

// ErrMalformedToken is returned for anything that is not a well-formed token.
var ErrMalformedToken = errors.New("malformed token")

// ParseToken splits a token and returns its prefix and the hash of its secret.
func ParseToken(kind, token string) (prefix string, hash []byte, err error) {
	parts := strings.Split(token, "_")
	if len(parts) != 3 || parts[0] != kind {
		return "", nil, ErrMalformedToken
	}
	if len(parts[1]) != tokenEncoding.EncodedLen(prefixBytes) ||
		len(parts[2]) != tokenEncoding.EncodedLen(secretBytes) {
		return "", nil, ErrMalformedToken
	}
	if _, err := tokenEncoding.DecodeString(parts[1]); err != nil {
		return "", nil, ErrMalformedToken
	}
	if _, err := tokenEncoding.DecodeString(parts[2]); err != nil {
		return "", nil, ErrMalformedToken
	}
	sum := sha256.Sum256([]byte(parts[2]))
	return parts[1], sum[:], nil
}

// HashesEqual compares two hashes in constant time.
func HashesEqual(a, b []byte) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare(a, b) == 1
}

// RandomSecret returns a random secret, used for webhook signing.
func RandomSecret() (string, error) {
	b := make([]byte, secretBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return tokenEncoding.EncodeToString(b), nil
}
