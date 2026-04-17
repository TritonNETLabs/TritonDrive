package blockstore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// BlockID is the content address of a block: the SHA-256 of the bytes handed
// to Put. Those bytes are ciphertext, because Layer 2 sits above.
//
// Content addressing is load-bearing, not decoration. Because a block's
// identity is derived from its contents, blocks are immutable: a cached copy
// can never go stale, Put is idempotent, and any reconstruction from parity
// can be verified against the ID it claims to be.
type BlockID [32]byte

// Sum returns the BlockID for data.
func Sum(data []byte) BlockID {
	return sha256.Sum256(data)
}

// String returns the lowercase hex form of the id.
func (id BlockID) String() string {
	return hex.EncodeToString(id[:])
}

// IsZero reports whether id is the zero value, which is never a valid block.
func (id BlockID) IsZero() bool {
	return id == BlockID{}
}

// ParseID parses the hex form produced by String.
func ParseID(s string) (BlockID, error) {
	var id BlockID
	if len(s) != hex.EncodedLen(len(id)) {
		return BlockID{}, fmt.Errorf("blockstore: block id %q: want %d hex characters", s, hex.EncodedLen(len(id)))
	}
	if _, err := hex.Decode(id[:], []byte(s)); err != nil {
		return BlockID{}, fmt.Errorf("blockstore: block id %q: %w", s, err)
	}
	return id, nil
}

// Verify checks data against id before a Put: non-empty, within MaxBlockSize
// and hashing to id. Every BlockStore implementation calls it first, so a
// caller bug is reported at the layer it happened in.
func Verify(id BlockID, data []byte) error {
	switch {
	case len(data) == 0:
		return ErrEmptyBlock
	case len(data) > MaxBlockSize:
		return fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, len(data), MaxBlockSize)
	case Sum(data) != id:
		return fmt.Errorf("%w: put as %s", ErrIDMismatch, id)
	}
	return nil
}
