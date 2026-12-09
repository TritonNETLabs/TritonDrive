package redundancy

import (
	"context"
	"fmt"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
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

	// Pack marks a block that holds small blocks -- pieces -- side by side
	// (ADR-0022). Layers above never see a pack's id: they address its
	// pieces.
	Pack bool
}

// Piece is a small block stored inside a pack: bytes [Offset, Offset+Size)
// of the pack are the block with id ID.
type Piece struct {
	ID     blockstore.BlockID
	Pack   blockstore.BlockID
	Offset int64
	Size   int64
}

// Move is a piece's new home, and the pack it is moving from.
type Move struct {
	Piece
	From blockstore.BlockID
}

// FormerShard is a shard of a block's encoding before it was re-encoded
// under another profile (ADR-0052). No placement names it, but it is kept
// until a grace period has passed: the pool's newest metadata snapshot may
// still name it.
type FormerShard struct {
	Block   blockstore.BlockID
	Backend string
	Object  backend.ObjectID
	Size    int64
	Retired time.Time
}

// PackUsage is how much of a pack its live pieces use.
type PackUsage struct {
	ID         blockstore.BlockID
	Size       int64
	Profile    string
	LiveBytes  int64
	LivePieces int64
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

	// Packs (ADR-0022). A pack is a placement with Pack set; the small
	// blocks inside it are pieces. A pack left with no pieces is retired:
	// it stays, readable, until a grace period has passed, so reads already
	// under way and the pool's newest metadata snapshot never meet a deleted
	// pack.

	// PutPack saves a pack's placement and the pieces it holds in one
	// transaction. A piece already recorded keeps its place.
	PutPack(ctx context.Context, pack Placement, pieces []Piece) error

	// Locate finds a block: its own placement, or for a piece, the piece
	// and its pack's placement. An error wrapping blockstore.ErrNotFound if
	// it is neither.
	Locate(ctx context.Context, id blockstore.BlockID) (Placement, *Piece, error)

	// DeletePiece removes a piece; its pack is retired at now if that was
	// its last. Deleting a missing piece succeeds.
	DeletePiece(ctx context.Context, id blockstore.BlockID, now time.Time) error

	// Pieces lists the pieces a pack holds, by offset.
	Pieces(ctx context.Context, pack blockstore.BlockID) ([]Piece, error)

	// MovePieces saves a new pack's placement and moves pieces into it in
	// one transaction. A piece moves only if it is still in the pack it was
	// read from; the rest stay where they are. Packs left with no pieces,
	// the new one included, are retired at now. It returns how many moved.
	MovePieces(ctx context.Context, pack Placement, moves []Move, now time.Time) (int, error)

	// SparsePacks lists packs, not retired, whose live pieces fill less
	// than fraction of them, oldest first.
	SparsePacks(ctx context.Context, fraction float64, limit int) ([]PackUsage, error)

	// Retired lists packs retired before cutoff.
	Retired(ctx context.Context, cutoff time.Time, limit int) ([]blockstore.BlockID, error)

	// ListVisible is List as the layers above see it: blocks that are not
	// packs, and pieces, in ascending order.
	ListVisible(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error)

	// Lost blocks (ADR-0040): too few of their shards are left anywhere to
	// rebuild them. A block stays lost until it is marked found again or
	// deleted.

	// MarkLost records the placement id as lost since at. Marking a lost
	// block again keeps its time; marking one with no placement does
	// nothing.
	MarkLost(ctx context.Context, id blockstore.BlockID, at time.Time) error

	// MarkFound records id as not lost.
	MarkFound(ctx context.Context, id blockstore.BlockID) error

	// ListLost is List restricted to lost blocks.
	ListLost(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error)

	// Former shards (ADR-0052). A block re-encoded under another profile
	// keeps the shards of its old encoding until a grace period has
	// passed: the pool's newest metadata snapshot may still name them.

	// Reencode replaces old, a block's placement, with p, a new generation
	// of it, and records old's stored shards as former, retired at now, in
	// one transaction. It fails, changing nothing, with an error wrapping
	// blockstore.ErrNotFound if the block has no placement, or if its
	// placement is no longer old's generation.
	Reencode(ctx context.Context, p, old Placement, now time.Time) error

	// Former lists former shards retired before cutoff, oldest first.
	Former(ctx context.Context, cutoff time.Time, limit int) ([]FormerShard, error)

	// IsFormer reports whether obj on the named backend is a former shard.
	IsFormer(ctx context.Context, backendName string, obj backend.ObjectID) (bool, error)

	// ForgetFormer removes a former shard's record. Forgetting one not
	// recorded succeeds.
	ForgetFormer(ctx context.Context, backendName string, obj backend.ObjectID) error

	// Close releases the store.
	Close() error
}

// Summary aggregates a PlacementStore.
type Summary struct {
	Blocks         int64 // placements, packs included
	LogicalBytes   int64 // sum of their sizes
	DegradedBlocks int64 // blocks with at least one missing shard
	LostBlocks     int64 // blocks marked lost: too few shards left to rebuild

	// Packs and the pieces in them (ADR-0022). PackBytes includes the space
	// of deleted pieces not yet compacted away.
	Packs, PackBytes, RetiredPacks int64

	// FormerShards and FormerBytes are the shards kept from blocks'
	// encodings before a migration (ADR-0052), and their size.
	FormerShards, FormerBytes int64
	Pieces, PieceBytes        int64

	// Backends maps backend name to the shards stored there.
	Backends map[string]BackendUsage
	// Profiles maps profile name to the blocks stored under it.
	Profiles map[string]ProfileUsage
}

// BackendUsage counts the stored shards on one backend, and the former
// shards it still holds (ADR-0052).
type BackendUsage struct {
	Shards      int64
	Bytes       int64
	FormerBytes int64
}

// ProfileUsage counts the blocks stored under one profile.
type ProfileUsage struct {
	Blocks int64
	Bytes  int64
}

// validatePack checks a pack and the pieces to record in it.
func validatePack(p Placement, pieces []Piece) error {
	if err := validatePlacement(p); err != nil {
		return err
	}
	for _, pc := range pieces {
		if pc.ID.IsZero() || pc.Pack != p.ID || pc.Offset < 0 || pc.Size <= 0 || pc.Offset+pc.Size > p.Size {
			return fmt.Errorf("pack %s: piece %s at %d+%d does not fit in %d bytes", p.ID, pc.ID, pc.Offset, pc.Size, p.Size)
		}
	}
	return nil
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
