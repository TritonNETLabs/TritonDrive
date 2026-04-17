package redundancy

import (
	"context"
	"fmt"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
)

// Placement records how one block is stored: how it was encoded and which
// backend actually holds each shard.
//
// This is stored rather than recomputed. A deterministic hash (the approach
// Ceph takes with CRUSH) would silently relocate existing data whenever the
// backend set changes; with a heterogeneous and small set of cloud accounts,
// an explicit record is both simpler and safer.
//
// Everything needed to read the block back is in the record, not in the
// profile, so changing or removing a profile never strands existing blocks.
type Placement struct {
	ID   blockstore.BlockID
	Size int64

	// Profile is the name of the profile the block was written under.
	Profile string

	// Scheme, DataShards and ParityShards describe the encoding. Replicas are
	// recorded as one data shard plus Copies-1 parity shards: any one of them
	// is enough to read the block.
	Scheme       Scheme
	DataShards   int
	ParityShards int

	// ShardSize is the length of every shard. For Reed-Solomon the last data
	// shard is zero-padded up to it.
	ShardSize int64

	// Generation increases each time the block is re-encoded (Migrate). It is
	// part of every shard's object name, so shards of different encodings of
	// the same block never collide.
	Generation int

	// Shards is indexed by shard number. For Reed-Solomon, indices
	// [0, DataShards) are data and the remainder are parity.
	Shards []ShardLocation

	CreatedAt time.Time
}

// ShardLocation names one shard's home.
type ShardLocation struct {
	Index       int
	BackendName string
	ObjectID    backend.ObjectID

	// Checksum is the SHA-256 of the shard. Reed-Solomon can rebuild an
	// erasure but cannot tell a corrupt shard from a good one; checking every
	// shard against its checksum turns silent corruption into an erasure.
	Checksum [32]byte

	// Missing means the shard is not stored anywhere: the write that created
	// the block was acknowledged without it, or repair found it lost and
	// could not yet rebuild it. Repair fills it in.
	Missing bool
}

// Clone returns a deep copy.
func (p Placement) Clone() Placement {
	p.Shards = append([]ShardLocation(nil), p.Shards...)
	return p
}

// TotalShards is len(Shards).
func (p Placement) TotalShards() int { return len(p.Shards) }

// MissingShards counts shards recorded as missing.
func (p Placement) MissingShards() int {
	n := 0
	for _, s := range p.Shards {
		if s.Missing {
			n++
		}
	}
	return n
}

// shardOn returns the index of the stored shard of p on backend name, or -1.
func (p Placement) shardOn(name string) int {
	for i, s := range p.Shards {
		if !s.Missing && s.BackendName == name {
			return i
		}
	}
	return -1
}

// PlacementStore persists placement records and the pool's small key-value
// metadata. It is Layer 1's own database: losing it loses the map from blocks
// to shards, so it must be durable and is snapshotted into the pool.
//
// Implementations must be safe for concurrent use.
type PlacementStore interface {
	// Get returns the placement of id, or an error wrapping
	// blockstore.ErrNotFound.
	Get(ctx context.Context, id blockstore.BlockID) (Placement, error)

	// Put creates or replaces the placement of p.ID atomically.
	Put(ctx context.Context, p Placement) error

	// Delete removes the placement of id. Deleting a missing one succeeds.
	Delete(ctx context.Context, id blockstore.BlockID) error

	// List returns up to limit block ids greater than after, in ascending
	// byte order. Pass the zero BlockID to start, then the last id returned.
	List(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error)

	// ListByBackend is List restricted to blocks with a stored shard on the
	// named backend.
	ListByBackend(ctx context.Context, backendName string, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error)

	// ListDegraded is List restricted to blocks with a missing shard.
	ListDegraded(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error)

	// Summary aggregates the whole store.
	Summary(ctx context.Context) (Summary, error)

	// GetMeta and SetMeta read and write pool metadata: the pool id, scrub
	// cursors and the like. Setting the empty string deletes the key.
	GetMeta(ctx context.Context, key string) (string, bool, error)
	SetMeta(ctx context.Context, key, value string) error

	// Close releases the store.
	Close() error
}

// Summary aggregates a PlacementStore.
type Summary struct {
	Blocks         int64
	LogicalBytes   int64 // sum of block sizes
	DegradedBlocks int64 // blocks with at least one missing shard

	// Backends maps backend name to the shards stored there.
	Backends map[string]BackendUsage
	// Profiles maps profile name to the blocks stored under it.
	Profiles map[string]ProfileUsage
}

// BackendUsage counts the stored shards on one backend.
type BackendUsage struct {
	Shards int64
	Bytes  int64
}

// ProfileUsage counts the blocks stored under one profile.
type ProfileUsage struct {
	Blocks int64
	Bytes  int64
}

func validatePlacement(p Placement) error {
	if p.ID.IsZero() {
		return fmt.Errorf("placement has a zero block id")
	}
	if len(p.Shards) == 0 || len(p.Shards) != p.DataShards+p.ParityShards {
		return fmt.Errorf("placement %s: %d shards recorded for %d+%d", p.ID, len(p.Shards), p.DataShards, p.ParityShards)
	}
	if p.Generation < 0 {
		return fmt.Errorf("placement %s: negative generation", p.ID)
	}
	for i, s := range p.Shards {
		if s.Index != i {
			return fmt.Errorf("placement %s: shard %d recorded at position %d", p.ID, s.Index, i)
		}
	}
	return nil
}
