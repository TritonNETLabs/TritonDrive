package redundancy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Pool management (R10): drain, rebalance (rebalance.go) and migrate. Drain
// and rebalance share one primitive -- get the shard (from its home, or
// rebuilt from the others), write it to its new home, switch the placement
// record, then delete the old copy -- so redundancy never drops while data
// moves.

// shardData returns shard idx of p, verified: from its current home if that
// works, otherwise -- when rebuild is set -- rebuilt from the other shards.
func (s *Store) shardData(ctx context.Context, p Placement, idx int, rebuild bool) ([]byte, error) {
	data, err := s.fetchShard(ctx, p, idx)
	if err == nil || !rebuild {
		return data, err
	}
	cd, err := codecFor(p.Scheme, p.DataShards, p.ParityShards)
	if err != nil {
		return nil, err
	}
	var others []int
	for i := range p.Shards {
		if i != idx {
			others = append(others, i)
		}
	}
	shards := make([][]byte, len(p.Shards))
	good := 0
	for _, f := range s.fetchShards(ctx, p, others) {
		if f.err == nil {
			shards[f.idx] = f.data
			good++
		}
	}
	if good < p.DataShards {
		return nil, fmt.Errorf("%w: shard %d of %s cannot be read or rebuilt", blockstore.ErrUnavailable, idx, p.ID)
	}
	if err := cd.reconstruct(shards); err != nil {
		return nil, err
	}
	if sha256.Sum256(shards[idx]) != p.Shards[idx].Checksum {
		return nil, fmt.Errorf("%w: rebuilt shard %d of %s does not match its checksum", blockstore.ErrCorrupt, idx, p.ID)
	}
	return shards[idx], nil
}

// moveShard moves block id's stored shard on backend from to the first of
// the backends pick names that accepts it; rebuild lets it rebuild the shard
// from the others when from cannot be read. It holds the block's lock,
// saves the new placement before deleting the old copy, and returns the
// backend it moved to. A block that no longer has a stored shard on from is
// left alone (moved == "").
func (s *Store) moveShard(ctx context.Context, id blockstore.BlockID, from string, rebuild bool, pick func(Placement, int) []backend.Backend) (moved string, size int64, err error) {
	unlock := s.locks.Lock(id)
	defer unlock()

	p, err := s.placements.Get(ctx, id)
	if err != nil {
		return "", 0, err
	}
	idx := p.shardOn(from)
	if idx < 0 {
		return "", 0, nil
	}
	targets := pick(p, idx)
	if len(targets) == 0 {
		return "", 0, fmt.Errorf("%w: no backend in an unused failure domain has room for shard %d of %s",
			blockstore.ErrNoSpace, idx, id)
	}
	data, err := s.shardData(ctx, p, idx, rebuild)
	if err != nil {
		return "", 0, err
	}
	old := p.Shards[idx]
	var errs []error
	for _, b := range targets {
		err := b.Put(ctx, old.ObjectID, data)
		s.uploaded(b.Name(), err)
		if err != nil {
			if errors.Is(err, backend.ErrCapacity) {
				s.markFull(b.Name())
			}
			errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
			if ctx.Err() != nil {
				return "", 0, ctx.Err()
			}
			continue
		}
		p.Shards[idx] = ShardLocation{Index: idx, BackendName: b.Name(), ObjectID: old.ObjectID, Checksum: old.Checksum}
		if err := s.placements.Put(ctx, p); err != nil {
			b.Delete(context.WithoutCancel(ctx), old.ObjectID)
			return "", 0, fmt.Errorf("save placement: %w", err)
		}
		s.accountMove(old, p.Shards[idx], p.ShardSize)
		s.stats.shardsMoved.Add(1)
		if src, ok := s.byName[old.BackendName]; ok {
			if err := src.Delete(ctx, old.ObjectID); err != nil {
				s.stats.orphanedShards.Add(1)
			}
		}
		return b.Name(), p.ShardSize, nil
	}
	return "", 0, fmt.Errorf("move shard %d of %s: %w", idx, id, errors.Join(errs...))
}

// ---- Drain -----------------------------------------------------------------

// DrainReport summarises one Drain.
type DrainReport struct {
	Moved      int
	BytesMoved int64
	Failed     map[blockstore.BlockID]error
	// Remaining is how many shards the backend still holds afterwards.
	Remaining int64
}

// Drain moves every shard on a draining backend to backends in failure
// domains the block does not already use, keeping full redundancy
// throughout. When Remaining reaches zero the backend can be removed from
// configuration. Blocks that cannot move -- the pool has nowhere else to put
// them -- are listed in Failed; run Drain again after adding space.
func (s *Store) Drain(ctx context.Context, name string) (DrainReport, error) {
	ctx = backend.WithUpkeep(ctx)
	rep := DrainReport{Failed: map[blockstore.BlockID]error{}}
	if _, ok := s.byName[name]; !ok {
		return rep, fmt.Errorf("redundancy: no backend %q", name)
	}
	if !s.Draining(name) {
		return rep, fmt.Errorf("redundancy: backend %q is not draining; call SetDraining first", name)
	}
	pick := func(p Placement, idx int) []backend.Backend {
		prof := s.profileOf(p)
		groups, _, _ := s.candidateGroups(prof, p.ID, p.ShardSize, s.usedDomains(prof, p, idx))
		var out []backend.Backend
		for _, g := range groups {
			out = append(out, g.backends...)
		}
		return out
	}
	var after blockstore.BlockID
	for {
		ids, err := s.placements.ListByBackend(ctx, name, after, 128)
		if err != nil {
			return rep, err
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			to, size, err := s.moveShard(ctx, id, name, true, pick)
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			switch {
			case err != nil:
				rep.Failed[id] = err
			case to != "":
				rep.Moved++
				rep.BytesMoved += size
			}
		}
		after = ids[len(ids)-1]
	}
	sum, err := s.placements.Summary(ctx)
	if err != nil {
		return rep, err
	}
	rep.Remaining = sum.Backends[name].Shards
	return rep, nil
}

// ---- Migrate ---------------------------------------------------------------

// Migrate re-encodes a block under another profile: it reads and verifies
// the block, writes it as generation+1 under the new profile, and switches
// the placement record. The old generation's shards are kept as former
// shards until PurgeFormer deletes them, after the grace (ADR-0052): the
// pool's newest metadata snapshot may still name them. Migrating to the
// profile a block already has does nothing. A block that is a piece of a
// pack is not found here: MigrateBlocks moves pieces.
func (s *Store) Migrate(ctx context.Context, id blockstore.BlockID, profile string) error {
	prof, ok := s.profiles[profile]
	if !ok {
		return fmt.Errorf("redundancy: unknown profile %q", profile)
	}
	unlock := s.locks.Lock(id)
	defer unlock()

	old, err := s.placements.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("redundancy: migrate %s: %w", id, err)
	}
	if old.Profile == profile {
		return nil
	}
	data, err := s.readWhole(ctx, old)
	if err != nil {
		return fmt.Errorf("redundancy: migrate %s: %w", id, err)
	}
	p, err := s.storeAs(ctx, prof, id, data, old.Generation+1, func(ctx context.Context, p Placement) error {
		p.Pack = old.Pack // a pack keeps its pieces
		return s.placements.Reencode(ctx, p, old, s.now().UTC())
	})
	if err != nil {
		return fmt.Errorf("redundancy: migrate %s: %w", id, err)
	}
	s.stats.blocksMigrated.Add(1)
	if p.MissingShards() > 0 {
		s.enqueueRepair(id)
	}
	return nil
}

// MigrateReport is what one MigrateBlocks did.
type MigrateReport struct {
	// Moved counts the blocks and pieces stored again under the profile,
	// and Bytes their sizes.
	Moved int
	Bytes int64
	// Stopped is StoppedLimits when it stopped for a backend's daily
	// limits before it had looked at every block; "" otherwise.
	Stopped string
}

// migratePack is the size MigrateBlocks fills new packs to, as compaction
// does by default.
const migratePack = 4 << 20

// MigrateBlocks stores blocks again under profile (ADR-0052): a block of
// its own is re-encoded (Migrate), and so is a pack all of whose pieces are
// among ids. Pieces of other packs move into new packs of the profile,
// which retires the packs they leave once empty. Blocks already under the
// profile, and blocks not found -- deleted, or not yet stored -- are left
// alone. It counts as upkeep, and stops with StoppedLimits once a backend
// has moved its share of a daily limit today, as manual rebalancing does
// (ADR-0037). moved, if not nil, is told the bytes each step moved.
func (s *Store) MigrateBlocks(ctx context.Context, ids []blockstore.BlockID, profile string, moved func(bytes int64)) (MigrateReport, error) {
	var rep MigrateReport
	prof, ok := s.profiles[profile]
	if !ok {
		return rep, fmt.Errorf("redundancy: unknown profile %q", profile)
	}
	ctx = backend.WithUpkeep(ctx)
	done := func(n int, bytes int64) {
		rep.Moved += n
		rep.Bytes += bytes
		if moved != nil && bytes > 0 {
			moved(bytes)
		}
	}
	wanted := make(map[blockstore.BlockID]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	whole := map[blockstore.BlockID]bool{} // packs re-encoded whole, or not
	var batch []move
	var size int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		var crep CompactReport
		err := s.writeMoves(ctx, prof, batch, &crep)
		if err == nil {
			done(crep.Moved, size)
		} else {
			rep.Moved += crep.Moved
		}
		batch, size = nil, 0
		return err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		p, pc, err := s.placements.Locate(ctx, id)
		if errors.Is(err, blockstore.ErrNotFound) || err == nil && p.Profile == profile {
			continue
		}
		if err != nil {
			return rep, err
		}
		// Moving it reads at most its size from a backend and writes at
		// most that to one; a piece's new pack goes up whole.
		need := p.Size
		if pc != nil {
			need = migratePack
		}
		if s.upkeepSpent(need) {
			rep.Stopped = StoppedLimits
			break
		}
		if pc != nil {
			all, seen := whole[pc.Pack]
			if !seen {
				if all, err = s.allWanted(ctx, pc.Pack, wanted); err != nil {
					return rep, err
				}
				whole[pc.Pack] = all
			}
			if all && seen {
				continue // re-encoded with the first of its pieces
			}
		}
		if pc == nil || whole[pc.Pack] {
			// A pack whose pieces all move is re-encoded whole: moving them
			// would write the same pack again, under the same id.
			target, n, bytes := id, 1, p.Size
			if pc != nil {
				target = pc.Pack
				left, err := s.placements.Pieces(ctx, pc.Pack)
				if err != nil {
					return rep, err
				}
				n, bytes = len(left), 0
				for _, l := range left {
					bytes += l.Size
				}
			}
			switch err := s.Migrate(ctx, target, profile); {
			case errors.Is(err, blockstore.ErrNotFound):
			case err != nil:
				return rep, err
			default:
				done(n, bytes)
			}
			continue
		}
		data, err := s.getPiece(ctx, p, *pc, 0, pc.Size)
		if err != nil {
			return rep, fmt.Errorf("redundancy: migrate %s: %w", id, err)
		}
		if size > 0 && size+pc.Size > migratePack {
			if err := flush(); err != nil {
				return rep, err
			}
		}
		batch = append(batch, move{id: pc.ID, from: pc.Pack, data: data})
		size += pc.Size
	}
	return rep, flush()
}

// ProfileShare is how much of a set of blocks is stored, and how much of
// that under one profile.
type ProfileShare struct {
	Blocks, Bytes           int64
	UnderBlocks, UnderBytes int64
}

// Share measures ids against profile, for a change of profile's progress
// (ADR-0052): blocks not found are left out, and a piece counts under the
// profile of its pack.
func (s *Store) Share(ctx context.Context, ids []blockstore.BlockID, profile string) (ProfileShare, error) {
	var sh ProfileShare
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return sh, err
		}
		p, pc, err := s.placements.Locate(ctx, id)
		if errors.Is(err, blockstore.ErrNotFound) {
			continue
		}
		if err != nil {
			return sh, err
		}
		size := p.Size
		if pc != nil {
			size = pc.Size
		}
		sh.Blocks++
		sh.Bytes += size
		if p.Profile == profile {
			sh.UnderBlocks++
			sh.UnderBytes += size
		}
	}
	return sh, nil
}

// allWanted reports whether every piece pack holds is in wanted.
func (s *Store) allWanted(ctx context.Context, pack blockstore.BlockID, wanted map[blockstore.BlockID]bool) (bool, error) {
	pieces, err := s.placements.Pieces(ctx, pack)
	if err != nil {
		return false, err
	}
	for _, pc := range pieces {
		if !wanted[pc.ID] {
			return false, nil
		}
	}
	return len(pieces) > 0, nil
}

// upkeepSpent reports whether a backend has less than need left of its
// share of a daily limit today: upkeep that moves data in bulk stops then.
func (s *Store) upkeepSpent(need int64) bool {
	for _, b := range s.backends {
		if s.budget(b.Name(), true, false) < need || s.budget(b.Name(), false, false) < need {
			return true
		}
	}
	return false
}

// PurgeFormer deletes the former shards retired more than grace ago
// (ADR-0052) and returns how many it deleted. The grace must exceed the
// pool's metadata snapshot interval several times over, as for released
// blocks (ADR-0013). A shard that fails to delete stays recorded for the
// next run; one on a backend no longer in the pool is forgotten.
func (s *Store) PurgeFormer(ctx context.Context, grace time.Duration) (int, error) {
	ctx = backend.WithUpkeep(ctx)
	n := 0
	cutoff := s.now().Add(-grace)
	for {
		fs, err := s.placements.Former(ctx, cutoff, 256)
		if err != nil || len(fs) == 0 {
			return n, err
		}
		page := 0
		var errs []error
		for _, f := range fs {
			if b, ok := s.byName[f.Backend]; ok {
				err := b.Delete(ctx, f.Object)
				s.health.observe(b.Name(), err)
				if err != nil && !errors.Is(err, backend.ErrNotFound) {
					errs = append(errs, fmt.Errorf("former shard %s on %s: %w", f.Object, f.Backend, err))
					continue
				}
				s.addUsed(f.Backend, -f.Size)
			}
			if err := s.placements.ForgetFormer(ctx, f.Backend, f.Object); err != nil {
				return n, err
			}
			page++
			s.stats.formerPurged.Add(1)
		}
		if n += page; page == 0 || len(errs) > 0 {
			return n, errors.Join(errs...) // what failed waits for the next run
		}
	}
}
