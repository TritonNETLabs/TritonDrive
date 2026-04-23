package keys

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// KeySize is the size of a local KEK: 256 bits.
const KeySize = 32

// localFormat versions the wrapped-key encoding: 1 byte version, 12-byte
// nonce, then the sealed data key and tag.
const localFormat = 1

// Local is a KEK held in process memory. It suits a single machine whose key
// is stored on an encrypted volume or in a secret manager that injects an
// environment variable; a KMS keeps the KEK out of the process entirely.
type Local struct {
	id   string
	aead cipher.AEAD
}

// GenerateKey returns a fresh random 256-bit KEK.
func GenerateKey() []byte {
	k := make([]byte, KeySize)
	rand.Read(k)
	return k
}

// Fingerprint is a stable, non-secret id for a key: "local-" and the first
// 16 hex digits of its SHA-256.
func Fingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return "local-" + hex.EncodeToString(sum[:8])
}

// NewLocal returns a KEK over key, which must be KeySize bytes. An empty id
// means Fingerprint(key).
func NewLocal(id string, key []byte) (*Local, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("keys: local KEK must be %d bytes, got %d", KeySize, len(key))
	}
	if id == "" {
		id = Fingerprint(key)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Local{id: id, aead: aead}, nil
}

// ID implements Wrapper.
func (l *Local) ID() string { return l.id }

// boundAAD binds the KEK's own id into the additional data, so a wrapped key
// copied under another KEK's id cannot be opened even if the keys matched.
func (l *Local) boundAAD(aad []byte) []byte {
	out := make([]byte, 0, len(l.id)+1+len(aad))
	out = append(out, l.id...)
	out = append(out, 0)
	return append(out, aad...)
}

// Wrap implements Wrapper.
func (l *Local) Wrap(ctx context.Context, plaintext, aad []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]byte, 1+l.aead.NonceSize(), 1+l.aead.NonceSize()+len(plaintext)+l.aead.Overhead())
	out[0] = localFormat
	rand.Read(out[1:])
	return l.aead.Seal(out, out[1:], plaintext, l.boundAAD(aad)), nil
}

// Unwrap implements Wrapper.
func (l *Local) Unwrap(ctx context.Context, wrapped, aad []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ns := l.aead.NonceSize()
	if len(wrapped) < 1+ns+l.aead.Overhead() {
		return nil, fmt.Errorf("%w: %d bytes is too short", ErrUnwrap, len(wrapped))
	}
	if wrapped[0] != localFormat {
		return nil, fmt.Errorf("%w: unknown format %d", ErrUnwrap, wrapped[0])
	}
	pt, err := l.aead.Open(nil, wrapped[1:1+ns], wrapped[1+ns:], l.boundAAD(aad))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnwrap, err)
	}
	return pt, nil
}

var _ Wrapper = (*Local)(nil)
