package crypto

import "fmt"

// recordKeyInfo derives the keys of write-log records (ADR-0054). Changing
// it, or the layout below, is a format change.
const recordKeyInfo = "TritonDrive L2 v1 write-log key"

// SealRecord seals bytes written to the file for the write log (ADR-0054):
// AES-256-GCM under a key of their own, derived from the file's data key
// and a random salt that leads the result, so the zero nonce is never
// reused. aad binds where the bytes go.
func (f *File) SealRecord(plain, aad []byte) ([]byte, error) {
	var salt [SaltSize]byte
	if err := f.e.random(salt[:]); err != nil {
		return nil, err
	}
	aead, err := deriveAEAD(f.dek, salt, recordKeyInfo, f.meta.Key.ID)
	if err != nil {
		return nil, err
	}
	out := make([]byte, SaltSize, SaltSize+len(plain)+aead.Overhead())
	copy(out, salt[:])
	return aead.Seal(out, make([]byte, aead.NonceSize()), plain, aad), nil
}

// OpenRecord opens what SealRecord sealed with the same aad. It fails with
// ErrAuth if the record was sealed for another file key, or changed.
func (f *File) OpenRecord(sealed, aad []byte) ([]byte, error) {
	if len(sealed) < SaltSize+TagOverhead {
		return nil, fmt.Errorf("%w: write-log record of %d bytes", ErrAuth, len(sealed))
	}
	var salt [SaltSize]byte
	copy(salt[:], sealed)
	aead, err := deriveAEAD(f.dek, salt, recordKeyInfo, f.meta.Key.ID)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, make([]byte, aead.NonceSize()), sealed[SaltSize:], aad)
	if err != nil {
		return nil, ErrAuth
	}
	return plain, nil
}
