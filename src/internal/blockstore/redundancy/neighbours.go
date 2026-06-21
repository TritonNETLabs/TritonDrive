package redundancy

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
)

// Reading a pack's neighbours (ADR-0023). Small files written together are
// packed together, and mostly read together: a folder copied out, a project
// opened. The first piece of a pack the cache misses is read alone, costing
// nothing extra; a second within NeighbourWindow reads the whole pack in one
// verified request and returns its other live pieces, which the cache keeps,
// so the rest of the folder reads locally.

var _ blockstore.NeighbourReader = (*Store)(nil)

// recentPacks remembers which packs had a piece read alone, and when.
type recentPacks struct {
	mu   sync.Mutex
	seen map[blockstore.BlockID]time.Time
}

// maxRecentPacks bounds the packs remembered; beyond it the oldest go.
const maxRecentPacks = 4096

// secondMiss records a piece of pack read alone, and reports whether it is
// the second within the window -- the time to read the whole pack.
func (s *Store) secondMiss(pack blockstore.BlockID) bool {
	if s.neighbourWindow < 0 {
		return false
	}
	now := s.now()
	r := &s.recent
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[blockstore.BlockID]time.Time{}
	}
	if t, ok := r.seen[pack]; ok && now.Sub(t) <= s.neighbourWindow {
		delete(r.seen, pack)
		return true
	}
	if len(r.seen) >= maxRecentPacks {
		for id, t := range r.seen {
			if now.Sub(t) > s.neighbourWindow {
				delete(r.seen, id)
			}
		}
		for id := range r.seen { // still full: make room anyhow
			if len(r.seen) < maxRecentPacks {
				break
			}
			delete(r.seen, id)
		}
	}
	r.seen[pack] = now
	return false
}

// GetWithNeighbours implements blockstore.NeighbourReader: a whole block,
// and for the second piece of a pack read within the window, the pack's
// other live pieces too, from one verified read of the whole pack.
func (s *Store) GetWithNeighbours(ctx context.Context, id blockstore.BlockID) ([]byte, []blockstore.Block, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	p, pc, err := s.placements.Locate(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("redundancy: get %s: %w", id, err)
	}
	if pc == nil {
		data, err := s.Get(ctx, id, 0, -1)
		return data, nil, err
	}
	if !s.secondMiss(pc.Pack) {
		data, err := s.getPiece(ctx, p, *pc, 0, -1)
		return data, nil, err
	}
	s.stats.gets.Add(1)
	all, err := s.readWhole(ctx, p)
	if err != nil {
		return nil, nil, fmt.Errorf("redundancy: get %s: %w", id, err)
	}
	data := append([]byte(nil), all[pc.Offset:pc.Offset+pc.Size]...)
	if blockstore.Sum(data) != id {
		return nil, nil, fmt.Errorf("redundancy: get %s: %w: the piece does not match its id in a verified pack", id, blockstore.ErrCorrupt)
	}
	s.stats.packsReadWhole.Add(1)
	pieces, err := s.placements.Pieces(ctx, pc.Pack)
	if err != nil {
		return data, nil, nil // the neighbours are a bonus
	}
	var out []blockstore.Block
	for _, q := range pieces {
		if q.ID != id && q.Offset+q.Size <= int64(len(all)) {
			out = append(out, blockstore.Block{ID: q.ID, Data: all[q.Offset : q.Offset+q.Size]})
		}
	}
	return data, out, nil
}
