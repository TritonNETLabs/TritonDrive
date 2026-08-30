package redundancy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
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
// the block, writes it as generation+1 under the new profile, switches the
// placement record, then deletes the old generation's shards. Layer 3 calls
// it for every block of a volume whose durability profile changes. Migrating
// to the profile a block already has does nothing.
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
	p, err := s.store(ctx, prof, id, data, old.Generation+1)
	if err != nil {
		return fmt.Errorf("redundancy: migrate %s: %w", id, err)
	}
	s.deleteShards(ctx, old)
	if p.MissingShards() > 0 {
		s.enqueueRepair(id)
	}
	return nil
}
