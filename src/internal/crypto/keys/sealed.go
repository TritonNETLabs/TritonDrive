package keys

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
)

// Sealing for one holder (ADR-0045). A private volume's key is kept sealed
// once for each holder who may open it: a person, by the key pair their
// password makes; this node's recovery keys and passphrases, by their
// slots' key pairs. Sealing needs only the holder's public key, so a
// volume's key is sealed for someone without their password, and for a
// recovery key that stays offline.

// sealedFormat versions SealFor's output.
const sealedFormat = 1

// ErrNotSealedFor means sealed data does not open with the key given: it
// was sealed for another key, bound to something else, or changed.
var ErrNotSealedFor = errors.New("keys: not sealed for this key, or changed")

// SealFor seals secret for the holder of the X25519 public key pub, bound
// to aad: one byte of format, an ephemeral public key, a nonce, then the
// secret under AES-256-GCM with a key agreed between the two.
func SealFor(pub, secret, aad []byte) ([]byte, error) {
	to, err := ecdh.X25519().NewPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("keys: seal for %x: %w", pub, err)
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	shared, err := eph.ECDH(to)
	if err != nil {
		return nil, fmt.Errorf("keys: seal for %x: %w", pub, err)
	}
	defer clear(shared)
	epub := eph.PublicKey().Bytes()
	aead, err := sealedAEAD(shared, epub, pub)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+len(epub)+aead.NonceSize()+len(secret)+aead.Overhead())
	out = append(out, sealedFormat)
	out = append(out, epub...)
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	out = append(out, nonce...)
	return aead.Seal(out, nonce, secret, aad), nil
}

// OpenSealed opens what SealFor sealed for the public key of priv, with
// the same aad.
func OpenSealed(priv, sealed, aad []byte) ([]byte, error) {
	key, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotSealedFor, err)
	}
	const epubSize = 32
	if len(sealed) < 1+epubSize || sealed[0] != sealedFormat {
		return nil, fmt.Errorf("%w: not sealed data", ErrNotSealedFor)
	}
	epub := sealed[1 : 1+epubSize]
	eph, err := ecdh.X25519().NewPublicKey(epub)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotSealedFor, err)
	}
	shared, err := key.ECDH(eph)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotSealedFor, err)
	}
	defer clear(shared)
	aead, err := sealedAEAD(shared, epub, key.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	rest := sealed[1+epubSize:]
	ns := aead.NonceSize()
	if len(rest) < ns+aead.Overhead() {
		return nil, fmt.Errorf("%w: too short", ErrNotSealedFor)
	}
	pt, err := aead.Open(nil, rest[:ns], rest[ns:], aad)
	if err != nil {
		return nil, ErrNotSealedFor
	}
	return pt, nil
}

// sealedAEAD derives a sealing's key from the agreed secret, bound to both
// public keys.
func sealedAEAD(shared, epub, pub []byte) (cipher.AEAD, error) {
	salt := append(slices.Clone(epub), pub...)
	key, err := hkdf.Key(sha256.New, shared, salt, "TD-SEALED-v1", 32)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// PasswordKey is a person's key pair, made from their password by Argon2id
// as a passphrase slot's is (ADR-0045): the private key comes from the
// password and the KDF's salt, so it is never stored.
type PasswordKey struct {
	KDF    KDF
	Public []byte
}

// NewPasswordKey makes a key pair from password, with a fresh salt.
func NewPasswordKey(password string) PasswordKey {
	k := NewPassphraseKDF()
	priv := PassphraseKey(password, *k)
	defer clear(priv)
	pub, _ := PublicKey(priv) // any 32 bytes are an X25519 private key
	return PasswordKey{KDF: *k, Public: pub}
}

// Private returns the private key password makes, or ErrNotSealedFor if
// it is not this key pair's password.
//
// A key pair with no KDF -- a service account's (ADR-0046) -- has no
// password.
func (k PasswordKey) Private(password string) ([]byte, error) {
	if k.KDF.Time == 0 {
		return nil, fmt.Errorf("%w: no password makes this key pair", ErrNotSealedFor)
	}
	priv := PassphraseKey(password, k.KDF)
	pub, err := PublicKey(priv)
	if err != nil || !slices.Equal(pub, k.Public) {
		clear(priv)
		return nil, fmt.Errorf("%w: another password", ErrNotSealedFor)
	}
	return priv, nil
}
