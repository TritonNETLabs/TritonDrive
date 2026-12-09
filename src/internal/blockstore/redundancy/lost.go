package redundancy

import (
	"context"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Lost blocks (ADR-0040). A block is lost when too few of its shards are
// left anywhere -- gone, or failing verification -- to rebuild it. A repair
// that finds so records it in the placement store; a later read or repair
// that succeeds, as when an account's objects come back, records it found
// again; deleting the block forgets it. The store keeps the lost ids in
// memory too, so checking a block costs no read of the database.

// loadLost reads the lost blocks the placement store holds.
func (s *Store) loadLost(ctx context.Context) error {
	s.lost = map[blockstore.BlockID]bool{}
	var after blockstore.BlockID
	for {
		ids, err := s.placements.ListLost(ctx, after, 1024)
		if err != nil || len(ids) == 0 {
			return err
		}
		for _, id := range ids {
			s.lost[id] = true
		}
		after = ids[len(ids)-1]
	}
}

// isLost reports whether the block of placement id is recorded lost.
func (s *Store) isLost(id blockstore.BlockID) bool {
	s.lostMu.Lock()
	defer s.lostMu.Unlock()
	return s.lost[id]
}

// markLost records the block of placement id lost, from now.
func (s *Store) markLost(ctx context.Context, id blockstore.BlockID) error {
	s.lostMu.Lock()
	known := s.lost[id]
	s.lost[id] = true
	s.lostMu.Unlock()
	if known {
		return nil
	}
	err := s.placements.MarkLost(ctx, id, s.now().UTC())
	if err != nil {
		s.forgetLost(id)
	}
	return err
}

// found records that the block of placement id, if it was lost, could be
// read or rebuilt.
func (s *Store) found(ctx context.Context, id blockstore.BlockID) error {
	s.lostMu.Lock()
	was := s.lost[id]
	delete(s.lost, id)
	s.lostMu.Unlock()
	if !was {
		return nil
	}
	err := s.placements.MarkFound(ctx, id)
	if err != nil {
		s.lostMu.Lock()
		s.lost[id] = true
		s.lostMu.Unlock()
	}
	return err
}

// forgetLost drops a deleted placement from the lost ids; the placement
// store forgets it with the placement.
func (s *Store) forgetLost(id blockstore.BlockID) {
	s.lostMu.Lock()
	delete(s.lost, id)
	s.lostMu.Unlock()
}

// LostBlocks lists the blocks that are lost, as the layers above know
// them: a lost pack's pieces, each by its own id, and other blocks by
// theirs.
func (s *Store) LostBlocks(ctx context.Context) ([]blockstore.BlockID, error) {
	var out []blockstore.BlockID
	var after blockstore.BlockID
	for {
		ids, err := s.placements.ListLost(ctx, after, 1024)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return out, nil
		}
		for _, id := range ids {
			p, err := s.placements.Get(ctx, id)
			if err != nil {
				continue // deleted since
			}
			if !p.Pack {
				out = append(out, id)
				continue
			}
			pieces, err := s.placements.Pieces(ctx, id)
			if err != nil {
				return nil, err
			}
			for _, pc := range pieces {
				out = append(out, pc.ID)
			}
		}
		after = ids[len(ids)-1]
	}
}
