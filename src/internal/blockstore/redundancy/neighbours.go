package redundancy

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Reading a pack's neighbours (ADR-0023). Small files written together are
// packed together, and mostly read together: a folder copied out, a project
// opened. The first piece of a pack the cache misses is read alone, costing
// nothing extra; a second within NeighbourWindow reads the whole pack in one
// verified request and returns its other live pieces, which the cache keeps,
// so the rest of the folder reads locally.
//
// Readers in parallel -- a client fetching ten files at once -- miss several
// pieces of one pack together. They share one read of it: a miss while the
// pack is being read whole waits for that read and takes its piece from it.
// After a whole read the pack's pieces are in the cache, so a miss within
// the window is a piece the cache let go, and is read alone.

var _ blockstore.NeighbourReader = (*Store)(nil)

// recentPacks remembers, per pack, when a piece was read alone and when the
// pack was read whole, and holds the whole reads in flight.
type recentPacks struct {
	mu    sync.Mutex
	packs map[blockstore.BlockID]*packState
}

type packState struct {
	alone  time.Time // a piece read alone; zero once the pack is read whole
	whole  time.Time // the pack last read whole
	flight *packRead // a whole read in flight, or nil
}

// packRead is one whole read of a pack, shared by the misses it serves.
type packRead struct {
	done chan struct{}
	all  []byte // the verified pack, once done without error
	err  error
}

// maxRecentPacks bounds the packs remembered; beyond it the oldest go.
const maxRecentPacks = 4096

// What a miss on a piece of a pack does.
type packTurn int

const (
	readAlone packTurn = iota // read the piece alone
	readWhole                 // read the pack whole, for the misses waiting on it
	waitWhole                 // take the piece from the whole read in flight
)

// turn decides what a miss on a piece of pack does. For readWhole and
// waitWhole it returns the shared read; whoever gets readWhole must finish
// it with finish.
func (s *Store) turn(pack blockstore.BlockID) (packTurn, *packRead) {
	if s.neighbourWindow < 0 {
		return readAlone, nil
	}
	now := s.now()
	r := &s.recent
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.packs == nil {
		r.packs = map[blockstore.BlockID]*packState{}
	}
	st := r.packs[pack]
	switch {
	case st != nil && st.flight != nil:
		return waitWhole, st.flight
	case st != nil && !st.whole.IsZero() && now.Sub(st.whole) <= s.neighbourWindow:
		return readAlone, nil // read whole just now: the cache let this piece go
	case st != nil && !st.alone.IsZero() && now.Sub(st.alone) <= s.neighbourWindow:
		st.alone, st.flight = time.Time{}, &packRead{done: make(chan struct{})}
		return readWhole, st.flight
	}
	if st == nil {
		r.makeRoom(now, s.neighbourWindow)
		st = &packState{}
		r.packs[pack] = st
	}
	st.alone, st.whole = now, time.Time{}
	return readAlone, nil
}

// finish publishes a whole read of pack to the misses waiting on it.
func (s *Store) finish(pack blockstore.BlockID, rd *packRead, all []byte, err error) {
	r := &s.recent
	r.mu.Lock()
	if st := r.packs[pack]; st != nil && st.flight == rd {
		st.flight = nil
		if err == nil {
			st.whole = s.now()
		}
	}
	r.mu.Unlock()
	rd.all, rd.err = all, err
	close(rd.done)
}

// makeRoom keeps the packs remembered under maxRecentPacks: packs last seen
// longer ago than the window go first, then any. A pack being read whole
// stays, so a miss on it still finds the read. Called with r.mu held.
func (r *recentPacks) makeRoom(now time.Time, window time.Duration) {
	if len(r.packs) < maxRecentPacks {
		return
	}
	for id, st := range r.packs {
		if st.flight == nil && now.Sub(st.alone) > window && now.Sub(st.whole) > window {
			delete(r.packs, id)
		}
	}
	for id, st := range r.packs { // still full: make room anyhow
		if len(r.packs) < maxRecentPacks {
			break
		}
		if st.flight == nil {
			delete(r.packs, id)
		}
	}
}

// GetWithNeighbours implements blockstore.NeighbourReader: a whole block,
// and for the second piece of a pack read within the window, the pack's
// other live pieces too, from one verified read of the whole pack. A miss
// on a pack being read whole takes its piece from that read, without
// neighbours: the read's own caller hands those up.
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
	turn, rd := s.turn(pc.Pack)
	switch turn {
	case readAlone:
		data, err := s.getPiece(ctx, p, *pc, 0, -1)
		return data, nil, err
	case waitWhole:
		select {
		case <-rd.done:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		if rd.err == nil {
			s.stats.gets.Add(1)
			s.stats.packReadsShared.Add(1)
			if data, err := pieceOf(rd.all, id, *pc); err == nil {
				return data, nil, nil
			}
		}
		// The shared read failed, or no longer holds the piece (moved by
		// compaction meanwhile): read it alone, which reports its own error.
		data, err := s.getPiece(ctx, p, *pc, 0, -1)
		return data, nil, err
	}

	all, err := s.readWhole(ctx, p)
	s.finish(pc.Pack, rd, all, err)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, fmt.Errorf("redundancy: get %s: %w", id, err)
		}
		// The pack would not read whole -- too many of its shards lost --
		// but this piece may lie in shards that still read: read it alone,
		// as the misses that waited on this read do.
		data, err := s.getPiece(ctx, p, *pc, 0, -1)
		return data, nil, err
	}
	s.stats.gets.Add(1)
	data, err := pieceOf(all, id, *pc)
	if err != nil {
		return nil, nil, err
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

// Packed implements blockstore.NeighbourReader.
func (s *Store) Packed(ctx context.Context, id blockstore.BlockID) bool {
	_, pc, err := s.placements.Locate(ctx, id)
	return err == nil && pc != nil
}

// pieceOf copies piece pc out of all, its verified pack, and checks it.
func pieceOf(all []byte, id blockstore.BlockID, pc Piece) ([]byte, error) {
	if pc.Offset < 0 || pc.Offset+pc.Size > int64(len(all)) {
		return nil, fmt.Errorf("redundancy: get %s: %w: the piece lies outside its pack", id, blockstore.ErrCorrupt)
	}
	data := append([]byte(nil), all[pc.Offset:pc.Offset+pc.Size]...)
	if blockstore.Sum(data) != id {
		return nil, fmt.Errorf("redundancy: get %s: %w: the piece does not match its id in a verified pack", id, blockstore.ErrCorrupt)
	}
	return data, nil
}
