package redundancy

import (
	"context"
	"fmt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Rescuing the pieces of a lost pack (ADR-0063). A pack is lost when too few
// of its shards are left to rebuild it whole. But a piece of it -- a small
// block -- is a range of it, and one whose bytes lie in data shards that are
// still intact reads as well as ever. The repair that finds a pack lost
// copies those pieces, each checked against its id, into a new pack of the
// same profile, with all its redundancy, and moves them there as compaction
// does. The pieces left in the lost pack are the ones really lost, so only
// the files using them are listed as lost. A lost pack emptied so is
// retired and purged like any other; until then it keeps its lost record,
// which names no piece.

// rescuePieces moves the pieces of lost pack p that lie wholly in intact data
// shards into a new pack, and returns how many moved. shards are p's shards
// as the repair fetched them: verified, or nil. The caller holds p's lock.
func (s *Store) rescuePieces(ctx context.Context, p Placement, shards [][]byte) (int, error) {
	if !p.Pack || p.Scheme != SchemeReedSolomon || p.ShardSize <= 0 {
		return 0, nil // a lost replica has no copy left to take a piece from
	}
	prof, ok := s.profiles[p.Profile]
	if !ok {
		return 0, nil // a profile no longer configured: nowhere to put a new pack
	}
	pieces, err := s.placements.Pieces(ctx, p.ID)
	if err != nil || len(pieces) == 0 {
		return 0, err
	}
	var batch []move
	var size int64
	for _, pc := range pieces {
		if data, ok := intactPiece(p, shards, pc); ok {
			batch = append(batch, move{id: pc.ID, from: p.ID, data: data})
			size += pc.Size
		}
	}
	if len(batch) == 0 || size == p.Size {
		// Nothing to rescue; or every byte of the pack is an intact piece,
		// so the new pack would be this one again.
		return 0, nil
	}
	var rep CompactReport
	if err := s.writeMoves(ctx, prof, batch, &rep); err != nil {
		return 0, fmt.Errorf("redundancy: rescue the pieces of lost pack %s: %w", p.ID, err)
	}
	s.stats.piecesRescued.Add(uint64(rep.Moved))
	return rep.Moved, nil
}

// intactPiece copies piece pc out of the data shards of p that hold it, if
// all of them are intact, and checks it against its id. Data shard i holds
// pack bytes [i*ShardSize, (i+1)*ShardSize).
func intactPiece(p Placement, shards [][]byte, pc Piece) ([]byte, bool) {
	S := p.ShardSize
	if pc.Offset < 0 || pc.Size < 0 || pc.Offset+pc.Size > p.Size {
		return nil, false
	}
	data := make([]byte, 0, pc.Size)
	for at, end := pc.Offset, pc.Offset+pc.Size; at < end; {
		i := at / S
		if i >= int64(p.DataShards) || i >= int64(len(shards)) || int64(len(shards[i])) != S {
			return nil, false
		}
		hi := min(end, (i+1)*S)
		data = append(data, shards[i][at-i*S:hi-i*S]...)
		at = hi
	}
	return data, blockstore.Sum(data) == pc.ID
}
