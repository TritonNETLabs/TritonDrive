package redundancy

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Pool format 1 object namespace -- see docs/architecture/layer1.md:
//
//	td/<pool>/sb                                              superblock
//	td/<pool>/b/<block>_<gen>_<scheme>_<k>_<m>_<size>_<idx>   shard
//	td/<pool>/m/<snapshot-gen>/<part>/<chunk>                 metadata snapshot
//	td/<pool>/keys                                            key slots (ADR-0044)
//
// Layer 1 never reads, writes or deletes anything outside td/<pool>/.

// ValidatePoolID checks a pool id: 1-64 characters of [a-z0-9-].
func ValidatePoolID(id string) error {
	if id == "" || len(id) > 64 {
		return fmt.Errorf("pool id %q: want 1-64 characters", id)
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return fmt.Errorf("pool id %q: only a-z, 0-9 and - are allowed", id)
		}
	}
	return nil
}

// PoolPrefix is the prefix every object of pool lives under.
func PoolPrefix(pool string) string { return "td/" + pool + "/" }

// ShardPrefix is the prefix every shard of pool lives under.
func ShardPrefix(pool string) string { return PoolPrefix(pool) + "b/" }

// shardName is everything a shard's object name records. Because names are
// self-describing, the placement of every block can be rebuilt from a
// listing of the backends (RecoverPlacements).
type shardName struct {
	Block  blockstore.BlockID
	Gen    int
	Scheme Scheme
	K, M   int
	Size   int64 // block size, needed to strip Reed-Solomon padding
	Index  int
}

func (s *Store) objectName(n shardName) backend.ObjectID { return shardObject(s.poolID, n) }

// shardObject is the object name of shard n in pool.
func shardObject(pool string, n shardName) backend.ObjectID {
	return backend.ObjectID(fmt.Sprintf("%s%s_%d_%s_%d_%d_%d_%d",
		ShardPrefix(pool), n.Block, n.Gen, n.Scheme, n.K, n.M, n.Size, n.Index))
}

// nameOf is the name of shard idx of the block p describes.
func nameOf(p Placement, idx int) shardName {
	return shardName{Block: p.ID, Gen: p.Generation, Scheme: p.Scheme,
		K: p.DataShards, M: p.ParityShards, Size: p.Size, Index: idx}
}

// parseShardName reverses objectName. ok is false for anything Layer 1 of
// this pool did not name, which must never be touched.
func parseShardName(pool string, obj backend.ObjectID) (n shardName, ok bool) {
	rest, found := strings.CutPrefix(string(obj), ShardPrefix(pool))
	if !found {
		return n, false
	}
	parts := strings.Split(rest, "_")
	if len(parts) != 7 {
		return n, false
	}
	id, err := blockstore.ParseID(parts[0])
	if err != nil {
		return n, false
	}
	ints := make([]int64, 0, 5)
	for _, i := range []int{1, 3, 4, 5, 6} {
		v, err := strconv.ParseInt(parts[i], 10, 64)
		if err != nil || v < 0 || strconv.FormatInt(v, 10) != parts[i] {
			return n, false
		}
		ints = append(ints, v)
	}
	n = shardName{Block: id, Gen: int(ints[0]), Scheme: Scheme(parts[2]),
		K: int(ints[1]), M: int(ints[2]), Size: ints[3], Index: int(ints[4])}
	switch {
	case n.Scheme != SchemeReplica && n.Scheme != SchemeReedSolomon:
		return n, false
	case n.Scheme == SchemeReplica && n.K != 1:
		return n, false
	case n.Scheme == SchemeReedSolomon && (n.K < 1 || n.M < 1):
		return n, false
	case n.K+n.M > MaxShards || n.Index >= n.K+n.M:
		return n, false
	case n.Size < 1 || n.Size > blockstore.MaxBlockSize:
		return n, false
	}
	return n, true
}
