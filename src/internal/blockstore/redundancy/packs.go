package redundancy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Packs of small blocks (ADR-0022). A pack is an ordinary block to
// everything here -- encoded under its profile, scrubbed, repaired, drained
// -- whose bytes are small blocks side by side: its pieces. Each piece keeps
// its own id; the placement database maps it to (pack, offset, size), so the
// layers above, and the files and snapshots they keep, never learn it moved.
// The pieces are Layer 2's ciphertext, so packing, and compaction moving
// them between packs, never needs a key.

var _ blockstore.Packer = (*Store)(nil)

// PutPacked implements blockstore.Packer: it stores the blocks not stored
// yet as one pack under the context's profile, and records each as a piece
// of it in the same transaction that saves the pack's placement. A single
// block left to store is stored on its own.
func (s *Store) PutPacked(ctx context.Context, blocks []blockstore.Block) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	prof, err := s.profileFor(ctx)
	if err != nil {
		return err
	}
	for _, b := range blocks {
		if err := blockstore.Verify(b.ID, b.Data); err != nil {
			return fmt.Errorf("redundancy: put packed %s: %w", b.ID, err)
		}
	}
	// Hold every block's lock, in one order so two packers cannot deadlock,
	// so a Put or Delete of one of them waits for the pack.
	ids := make([]blockstore.BlockID, 0, len(blocks))
	for _, b := range blocks {
		ids = append(ids, b.ID)
	}
	slices.SortFunc(ids, func(a, b blockstore.BlockID) int { return bytes.Compare(a[:], b[:]) })
	ids = slices.Compact(ids)
	for _, id := range ids {
		defer s.locks.Lock(id)()
	}

	var todo []blockstore.Block
	seen := map[blockstore.BlockID]bool{}
	for _, b := range blocks {
		if seen[b.ID] {
			continue
		}
		seen[b.ID] = true
		if _, _, err := s.placements.Locate(ctx, b.ID); err == nil {
			continue // content-addressed: already stored
		} else if !errors.Is(err, blockstore.ErrNotFound) {
			return fmt.Errorf("redundancy: put packed %s: %w", b.ID, err)
		}
		todo = append(todo, b)
	}
	switch len(todo) {
	case 0:
		return nil
	case 1:
		p, err := s.store(ctx, prof, todo[0].ID, todo[0].Data, 0)
		if err != nil {
			return fmt.Errorf("redundancy: put %s: %w", todo[0].ID, err)
		}
		s.wrote(p)
		return nil
	}

	var size int
	for _, b := range todo {
		size += len(b.Data)
	}
	if size > blockstore.MaxBlockSize {
		return fmt.Errorf("redundancy: put packed: %d bytes: %w", size, blockstore.ErrTooLarge)
	}
	data := make([]byte, 0, size)
	pieces := make([]Piece, len(todo))
	for i, b := range todo {
		pieces[i] = Piece{ID: b.ID, Offset: int64(len(data)), Size: int64(len(b.Data))}
		data = append(data, b.Data...)
	}
	id := blockstore.Sum(data)
	for i := range pieces {
		pieces[i].Pack = id
	}
	defer s.locks.Lock(id)()
	if existing, err := s.placements.Get(ctx, id); err == nil {
		// The same pack, byte for byte, is already stored: record the
		// pieces in it.
		return s.placements.PutPack(ctx, existing, pieces)
	}
	p, err := s.storeAs(ctx, prof, id, data, 0, func(ctx context.Context, p Placement) error {
		p.Pack = true
		return s.placements.PutPack(ctx, p, pieces)
	})
	if err != nil {
		return fmt.Errorf("redundancy: put pack of %d blocks: %w", len(pieces), err)
	}
	s.stats.packsWritten.Add(1)
	s.stats.piecesPacked.Add(uint64(len(pieces)))
	s.wrote(p)
	return nil
}

// wrote counts a stored block, and queues it for repair if a shard is
// missing.
func (s *Store) wrote(p Placement) {
	s.stats.puts.Add(1)
	if p.MissingShards() > 0 {
		s.stats.degradedWrites.Add(1)
		s.enqueueRepair(p.ID)
	}
}

// getPiece reads bytes [offset, offset+length) of a piece of pack. A whole
// piece is verified against its id, as every whole-block read is; a part of
// one is not, like any range read (ADR-0007). A piece that fails is read
// again from the whole pack, which is verified -- and repaired if needed.
func (s *Store) getPiece(ctx context.Context, pack Placement, pc Piece, offset, length int64) ([]byte, error) {
	start, end, err := blockstore.ResolveRange(pc.Size, offset, length)
	if err != nil {
		return nil, fmt.Errorf("redundancy: get %s: %w", pc.ID, err)
	}
	s.stats.gets.Add(1)
	if start == end {
		return []byte{}, nil
	}
	whole := blockstore.IsWhole(pc.Size, start, end)
	if !whole && !s.verifyAll {
		return s.readRange(ctx, pack, pc.Offset+start, pc.Offset+end)
	}
	var data []byte
	if !s.verifyAll {
		data, err = s.readRange(ctx, pack, pc.Offset, pc.Offset+pc.Size)
		if err != nil {
			return nil, fmt.Errorf("redundancy: get %s: %w", pc.ID, err)
		}
	}
	if data == nil || blockstore.Sum(data) != pc.ID {
		all, err := s.readWhole(ctx, pack)
		if err != nil {
			return nil, fmt.Errorf("redundancy: get %s: %w", pc.ID, err)
		}
		data = append([]byte(nil), all[pc.Offset:pc.Offset+pc.Size]...)
		if blockstore.Sum(data) != pc.ID {
			return nil, fmt.Errorf("redundancy: get %s: %w: the piece does not match its id in a verified pack", pc.ID, blockstore.ErrCorrupt)
		}
	}
	if whole {
		return data, nil
	}
	return append([]byte(nil), data[start:end]...), nil
}

// ---- Compaction -------------------------------------------------------------------

// CompactOptions tunes Compact.
type CompactOptions struct {
	// Below: a pack whose live pieces fill less than this fraction of it is
	// rewritten. Default 0.5.
	Below float64
	// Target is the size new packs are filled to. Default 4 MiB.
	Target int64
	// Limit bounds how many packs one run reads. Default 256.
	Limit int
}

// CompactReport is what one Compact did.
type CompactReport struct {
	Read    int   // sparse packs read
	Written int   // new packs written
	Moved   int   // pieces moved into them
	Freed   int64 // bytes of packs retired, emptied by the moves
}

// Compact rewrites sparse packs: it reads each, verified, copies its live
// pieces -- ciphertext, byte for byte -- into new packs of the same profile,
// and moves the pieces there in one transaction per new pack. A piece
// deleted meanwhile stays deleted. The emptied packs are retired: readers
// already reading them finish, and PurgeRetired deletes them after the
// grace.
func (s *Store) Compact(ctx context.Context, opts CompactOptions) (CompactReport, error) {
	ctx = backend.WithUpkeep(ctx)
	if opts.Below <= 0 {
		opts.Below = 0.5
	}
	if opts.Target <= 0 {
		opts.Target = 4 << 20
	}
	if opts.Limit <= 0 {
		opts.Limit = 256
	}
	var rep CompactReport
	sparse, err := s.placements.SparsePacks(ctx, opts.Below, opts.Limit)
	if err != nil {
		return rep, err
	}
	byProfile := map[string][]PackUsage{}
	var order []string
	for _, u := range sparse {
		if _, ok := byProfile[u.Profile]; !ok {
			order = append(order, u.Profile)
		}
		byProfile[u.Profile] = append(byProfile[u.Profile], u)
	}
	for _, name := range order {
		prof, ok := s.profiles[name]
		if !ok {
			continue // a profile no longer configured: nowhere to put a new pack
		}
		var batch []move
		var size int64
		for _, u := range byProfile[name] {
			pieces, err := s.placements.Pieces(ctx, u.ID)
			if err != nil {
				return rep, err
			}
			if len(pieces) == 0 {
				continue
			}
			p, err := s.placements.Get(ctx, u.ID)
			if err != nil {
				return rep, err
			}
			data, err := s.readWhole(ctx, p)
			if err != nil {
				return rep, fmt.Errorf("redundancy: compact %s: %w", u.ID, err)
			}
			rep.Read++
			for _, pc := range pieces {
				if size > 0 && size+pc.Size > opts.Target {
					if err := s.writeMoves(ctx, prof, batch, &rep); err != nil {
						return rep, err
					}
					batch, size = nil, 0
				}
				batch = append(batch, move{id: pc.ID, from: u.ID, data: data[pc.Offset : pc.Offset+pc.Size]})
				size += pc.Size
			}
		}
		if len(batch) > 0 {
			if err := s.writeMoves(ctx, prof, batch, &rep); err != nil {
				return rep, err
			}
		}
	}
	return rep, nil
}

type move struct {
	id, from blockstore.BlockID
	data     []byte
}

// writeMoves writes one new pack of the batch's pieces and moves them into it.
func (s *Store) writeMoves(ctx context.Context, prof Profile, batch []move, rep *CompactReport) error {
	var data []byte
	moves := make([]Move, len(batch))
	from := map[blockstore.BlockID]bool{}
	for i, m := range batch {
		moves[i] = Move{Piece: Piece{ID: m.id, Offset: int64(len(data)), Size: int64(len(m.data))}, From: m.from}
		data = append(data, m.data...)
		from[m.from] = true
	}
	id := blockstore.Sum(data)
	for i := range moves {
		moves[i].Pack = id
	}
	defer s.locks.Lock(id)()
	moved := 0
	p, err := s.storeAs(ctx, prof, id, data, 0, func(ctx context.Context, p Placement) error {
		p.Pack = true
		n, err := s.placements.MovePieces(ctx, p, moves, s.now().UTC())
		moved = n
		return err
	})
	if err != nil {
		return fmt.Errorf("redundancy: compact into %s: %w", id, err)
	}
	s.stats.packsWritten.Add(1)
	s.stats.piecesMoved.Add(uint64(moved))
	s.wrote(p)
	rep.Written++
	rep.Moved += moved
	for old := range from {
		if q, err := s.placements.Get(ctx, old); err == nil {
			if left, _ := s.placements.Pieces(ctx, old); len(left) == 0 {
				rep.Freed += q.Size
			}
		}
	}
	return nil
}

// PurgeRetired deletes the packs retired more than grace ago -- emptied by
// deletes or by compaction -- with their shards, and returns how many it
// deleted. The grace must exceed the pool's metadata snapshot interval
// several times over (ADR-0013), so the newest snapshot never names a
// deleted pack.
func (s *Store) PurgeRetired(ctx context.Context, grace time.Duration) (int, error) {
	ctx = backend.WithUpkeep(ctx)
	n := 0
	cutoff := s.now().Add(-grace)
	for {
		ids, err := s.placements.Retired(ctx, cutoff, 256)
		if err != nil || len(ids) == 0 {
			return n, err
		}
		page := 0
		for _, id := range ids {
			done, err := s.purgePack(ctx, id)
			if err != nil {
				return n, err
			}
			if done {
				page++
			}
		}
		if n += page; page == 0 {
			return n, nil // nothing on this page could go: stop rather than spin
		}
	}
}

func (s *Store) purgePack(ctx context.Context, id blockstore.BlockID) (bool, error) {
	unlock := s.locks.Lock(id)
	defer unlock()
	p, err := s.placements.Get(ctx, id)
	if errors.Is(err, blockstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if left, err := s.placements.Pieces(ctx, id); err != nil || len(left) > 0 {
		return false, err // never a pack with pieces
	}
	if err := s.placements.Delete(ctx, id); err != nil {
		return false, err
	}
	s.forgetLost(id)
	s.deleteShards(ctx, p)
	s.stats.packsPurged.Add(1)
	return true, nil
}
