// Package blockstore defines Layer 1: durable storage of opaque, immutable
// blocks.
//
// Layer 1 knows nothing about files, directories, users or encryption. It
// stores byte blobs and gives them back. Everything it receives is already
// ciphertext, because Layer 2 sits above it.
//
// The layer is built as a stack of decorators, each implementing BlockStore:
//
//	cache.New(cacheOpts,                 // L1c -- local disk
//	    redundancy.New(redundancyOpts))  // L1b -- replication / erasure coding
//	                                     //        over []backend.Backend (L1a)
//
// Callers see a single BlockStore and never learn whether a read was served
// from local disk, from one provider, or reconstructed from parity shards.
package blockstore

import "context"

// MaxBlockSize bounds a single block. Blocks are designed to be 4-8 MiB (see
// ADR-0003); the limit exists so a caller bug cannot make Layer 1 buffer an
// arbitrarily large allocation several times over while encoding it.
const MaxBlockSize = 64 << 20

// Info describes one stored block.
type Info struct {
	ID   BlockID
	Size int64
}

// BlockStore is the contract Layer 1 presents upward to Layer 2.
//
// Implementations must be safe for concurrent use.
//
// Put stores data under id. The id must be Sum(data): a mismatch is rejected
// with ErrIDMismatch, and so is an empty block (ErrEmptyBlock) or one larger
// than MaxBlockSize (ErrTooLarge). Because blocks are content-addressed, Put
// of an id that already exists succeeds without rewriting anything. The
// durability profile used for a new block is taken from the context, see
// WithProfile. Put does not retain data after it returns.
//
// Get takes an offset and length so that a small read does not have to pull a
// whole block across the network; backends that support HTTP range requests
// push this all the way down to the provider. A length of -1 means "to the end
// of the block". Ranges are strict: one that extends past the end of the block
// is rejected with ErrInvalidRange rather than truncated. The returned slice
// belongs to the caller.
//
// A whole-block Get is always verified against the block id and repaired
// from redundancy if a copy is bad. A partial range may be served without
// that check, to avoid fetching the whole block (see ADR-0007): a caller
// that finds a range corrupt -- Layer 2's frame authentication will -- must
// re-read the whole block, which is verified.
//
// Delete is idempotent: deleting a block that does not exist succeeds.
//
// Get and Stat report a missing block with ErrNotFound.
type BlockStore interface {
	Put(ctx context.Context, id BlockID, data []byte) error
	Get(ctx context.Context, id BlockID, offset, length int64) ([]byte, error)
	Delete(ctx context.Context, id BlockID) error
	Stat(ctx context.Context, id BlockID) (Info, error)
}
