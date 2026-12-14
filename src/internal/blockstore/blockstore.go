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

// Block is a block and its id.
type Block struct {
	ID   BlockID
	Data []byte
}

// Packer is a BlockStore that can store small blocks together, side by side
// in one stored object (ADR-0022). Each block stays a block of its own: Get,
// Stat and Delete address it by its own id, exactly as if it had been Put.
// Blocks already stored are skipped. The profile comes from the context, as
// for Put. The cache packs the small blocks it has journalled this way.
type Packer interface {
	BlockStore
	PutPacked(ctx context.Context, blocks []Block) error
}

// NeighbourReader is a BlockStore that can return, with a whole block, other
// blocks stored beside it that are likely to be read soon -- the other small
// blocks of its pack -- when fetching them costs no extra request
// (ADR-0023). data is verified as a whole-block Get is; so are the
// neighbours, which come from the same verified read. The cache keeps them.
type NeighbourReader interface {
	BlockStore
	GetWithNeighbours(ctx context.Context, id BlockID) (data []byte, neighbours []Block, err error)
	// Packed reports whether id is a piece of a pack: a small block, which
	// GetWithNeighbours fetches whole -- with its neighbours, when that is
	// worth it -- for about what a range of it costs.
	Packed(ctx context.Context, id BlockID) bool
}

// Prefetcher is a BlockStore that can fetch blocks ahead of their reads, in
// the background, so a later Get finds them local (ADR-0023). Prefetch
// returns at once and never fails: a block it cannot fetch is simply read
// when it is asked for. Cancelling ctx stops what it has not finished.
type Prefetcher interface {
	BlockStore
	Prefetch(ctx context.Context, ids []BlockID)
}

// Waiter is a BlockStore that can hold back the upload of blocks a writer
// may soon replace (ADR-0035). A Put whose context is marked WithWait is
// acknowledged once it is safe on local disk and goes up a little later --
// unless Cancel says, first, that nothing needs it any more.
type Waiter interface {
	BlockStore
	// Upload stores the blocks in the layer below now, if they are still
	// waiting, and returns once they are there.
	Upload(ctx context.Context, ids []BlockID) error
	// Cancel says nothing refers to the blocks any more: one still waiting
	// is never uploaded, but stays readable until it is deleted. A block
	// stored again by another Put since it was first stored goes up all the
	// same.
	Cancel(ids []BlockID)
	// HoldCancels makes Cancel take effect only once release is called. A
	// pool snapshot holds it from copying the namespace until every waiting
	// block is uploaded, so the copy never names a block that never went
	// up.
	HoldCancels() (release func())
}

// Saver is a BlockStore that can tell a writer when what it saved is safe
// off the node (ADR-0067): its blocks, and the records naming them.
type Saver interface {
	BlockStore
	// Saving begins a save. The writer calls it once the records naming
	// ids are written. wait returns once the blocks ids are stored in the
	// clouds, and so is every change to the pool's records made before
	// Saving was called; or once ctx is done, with its error. Saves begun
	// together share their wait.
	Saving(ids []BlockID) (wait func(ctx context.Context) error)
}

type waitKey struct{}

// WithWait marks the Puts of ctx as a writer's sync, not its last word: a
// Waiter may hold their upload back (ADR-0035).
func WithWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, waitKey{}, true)
}

// IsWait reports whether WithWait marked ctx.
func IsWait(ctx context.Context) bool {
	v, _ := ctx.Value(waitKey{}).(bool)
	return v
}
