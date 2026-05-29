// Package cache implements Layer 1c: a local disk cache of whole blocks.
//
// It implements blockstore.BlockStore by wrapping the redundancy layer, so it
// is invisible to everything above.
//
// # What it stores
//
// The cache holds blocks exactly as Layer 1 stores them: encrypted. Local disk
// therefore sits at the same trust level as Google Drive -- a stolen laptop or
// a backed-up cache directory leaks nothing. Caching plaintext would save only
// an AES-NI decrypt, which is far cheaper than the disk read it would avoid,
// while quietly discarding the entire threat model the system exists for.
//
// Because blocks are immutable and content-addressed, there is no invalidation
// logic, no coherence protocol and no staleness. A hit for a whole block is
// verified against the block id, which detects local bit rot; a corrupt copy
// is dropped and fetched again from below. A hit for part of a block reads
// only that part and is not verified, like every range read (ADR-0007, ADR-0018):
// Layer 2 authenticates each frame and asks for the whole block when one
// fails, so a damaged copy is still caught by the read that meets it, and
// replaced.
//
// A miss always fetches the whole block, even for a range request: the cache
// holds whole blocks, and fetching the whole block is what lets it verify one.
//
// # Write policy
//
// Write-through is the default: the block reaches the backends before the
// write is acknowledged. Write-back acknowledges once the block is fsync'd to
// local disk and journalled as dirty in the index, then uploads it in the
// background, retrying with backoff; dirty blocks survive a restart and are
// uploaded when the cache reopens.
//
// # Eviction
//
// Only clean blocks may be evicted. Dirty blocks are pinned, so the dirty set
// has its own cap, and a writer that would exceed it waits for uploads to
// drain -- otherwise a fast local writer behind a slow uplink fills the disk
// and wedges.
//
// Eviction is segmented LRU, which is scan-resistant: a new block enters a
// probationary segment and is promoted to the protected segment only when it
// is read again. A large sequential read churns the probationary segment and
// leaves the working set in the protected segment alone.
//
// # Layout
//
// Plain files named by block id, sharded into subdirectories by the first
// byte of the id, plus a SQLite index (index.db) recording size, dirty state,
// the profile to upload a dirty block under, and recency order. Multi-megabyte
// blocks do not belong in an LSM store.
package cache
