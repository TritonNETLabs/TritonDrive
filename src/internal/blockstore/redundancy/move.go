package redundancy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
)

// Pool management (R10): drain, rebalance and migrate. Drain and rebalance
// share one primitive -- get the shard (from its home, or rebuilt from the
// others), write it to its new home, switch the placement record, then delete
// the old copy -- so redundancy never drops while data moves.

// shardData returns shard idx of p, verified: from its current home if that
// works, otherwise rebuilt from the other shards.
func (s *Store) shardData(ctx context.Context, p Placement, idx int) ([]byte, error) {
	if data, err := s.fetchShard(ctx, p, idx); err == nil {
		return data, nil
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

// moveShard moves stored shard idx of block id to the first of targets that
// accepts it. It holds the block's lock, saves the new placement before
// deleting the old copy, and returns the backend it moved to. A block that
// no longer has a stored shard at idx on from is left alone (moved == "").
func (s *Store) moveShard(ctx context.Context, id blockstore.BlockID, from string, pick func(Placement, int) []backend.Backend) (moved string, size int64, err error) {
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
	data, err := s.shardData(ctx, p, idx)
	if err != nil {
		return "", 0, err
	}
	old := p.Shards[idx]
	var errs []error
	for _, b := range targets {
		err := b.Put(ctx, old.ObjectID, data)
		s.health.observe(b.Name(), err)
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
	rep := DrainReport{Failed: map[blockstore.BlockID]error{}}
	if _, ok := s.byName[name]; !ok {
		return rep, fmt.Errorf("redundancy: no backend %q", name)
	}
	if !s.Draining(name) {
		return rep, fmt.Errorf("redundancy: backend %q is not draining; call SetDraining first", name)
	}
	pick := func(p Placement, idx int) []backend.Backend {
		prof := s.profileOf(p)
		groups, _ := s.candidateGroups(prof, p.ID, p.ShardSize, s.usedDomains(prof, p, idx))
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
			to, size, err := s.moveShard(ctx, id, name, pick)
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

// ---- Rebalance -------------------------------------------------------------

// RebalanceOptions controls Rebalance.
type RebalanceOptions struct {
	// Tolerance is the largest difference in fill ratio (0..1) between the
	// fullest and emptiest backend that is left alone. Default 0.10.
	Tolerance float64

	// MaxBytes caps the shard bytes moved in one run; 0 means no cap.
	MaxBytes int64
}

// RebalanceReport summarises one Rebalance.
type RebalanceReport struct {
	Moved      int
	BytesMoved int64
	// Before and After are each participating backend's fill ratio.
	Before, After map[string]float64
	// Stopped says why the run ended.
	Stopped string
}

type fill struct {
	name     string
	used     int64
	capacity int64
}

func (f fill) ratio() float64 { return float64(f.used) / float64(f.capacity) }

// fills returns the fill of every backend that has a known capacity and is
// not draining. Backends with no known limit cannot be compared and are left
// out: give them a quota to include them.
func (s *Store) fills() []fill {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	var out []fill
	for _, b := range s.backends {
		if s.cap.draining[b.Name()] {
			continue
		}
		avail := s.availableLocked(b.Name())
		if avail == unlimited {
			continue
		}
		used := s.cap.used[b.Name()]
		if used+avail > 0 {
			out = append(out, fill{name: b.Name(), used: used, capacity: used + avail})
		}
	}
	return out
}

// Rebalance evens out how full backends are after one is added or resized,
// by moving shards from the fullest backend to the emptiest one whose
// failure domain the block does not already use. It stops when the spread of
// fill ratios is within Tolerance, when MaxBytes is reached, or when no move
// would improve things.
func (s *Store) Rebalance(ctx context.Context, opts RebalanceOptions) (RebalanceReport, error) {
	if opts.Tolerance <= 0 {
		opts.Tolerance = 0.10
	}
	rep := RebalanceReport{Before: map[string]float64{}, After: map[string]float64{}}
	for _, f := range s.fills() {
		rep.Before[f.name] = f.ratio()
	}
	cursors := map[string]blockstore.BlockID{}
	exhausted := map[string]bool{}
	defer func() {
		for _, f := range s.fills() {
			rep.After[f.name] = f.ratio()
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		fs := s.fills()
		var cands []fill
		for _, f := range fs {
			if !exhausted[f.name] {
				cands = append(cands, f)
			}
		}
		if len(fs) < 2 {
			rep.Stopped = "fewer than two backends with a known capacity"
			return rep, nil
		}
		if len(cands) == 0 {
			rep.Stopped = "no shard can move without breaking failure-domain spread"
			return rep, nil
		}
		sort.Slice(fs, func(i, j int) bool { return fs[i].ratio() < fs[j].ratio() })
		sort.Slice(cands, func(i, j int) bool { return cands[i].ratio() > cands[j].ratio() })
		src, dst := cands[0], fs[0]
		if src.ratio()-dst.ratio() <= opts.Tolerance || src.name == dst.name {
			rep.Stopped = "balanced within tolerance"
			return rep, nil
		}
		if opts.MaxBytes > 0 && rep.BytesMoved >= opts.MaxBytes {
			rep.Stopped = "byte budget reached"
			return rep, nil
		}

		ids, err := s.placements.ListByBackend(ctx, src.name, cursors[src.name], 64)
		if err != nil {
			return rep, err
		}
		if len(ids) == 0 {
			exhausted[src.name] = true
			continue
		}
		cursors[src.name] = ids[len(ids)-1]
		dstB := s.byName[dst.name]
		for _, id := range ids {
			cursors[src.name] = id
			pick := func(p Placement, idx int) []backend.Backend {
				prof := s.profileOf(p)
				if s.usedDomains(prof, p, idx)[prof.domainKey(dstB.Domain())] || s.available(dst.name) < p.ShardSize {
					return nil
				}
				// Only move if it narrows the spread rather than swapping
				// which backend is fullest.
				newSrc := float64(src.used-p.ShardSize) / float64(src.capacity)
				newDst := float64(dst.used+p.ShardSize) / float64(dst.capacity)
				if max(newSrc, newDst) >= src.ratio() {
					return nil
				}
				return []backend.Backend{dstB}
			}
			to, size, err := s.moveShard(ctx, id, src.name, pick)
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			if err == nil && to != "" {
				rep.Moved++
				rep.BytesMoved += size
				break // re-evaluate fullest and emptiest
			}
		}
	}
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
