package redundancy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/internal/ratelimit"
)

// RepairResult describes what one repair did.
type RepairResult struct {
	// Checked is how many shards the block has; every one was examined.
	Checked int

	// Rebuilt is how many missing or corrupt shards were written back.
	Rebuilt int

	// Unreachable is how many shards sit on a backend that failed with a
	// transient error. They are left where they are: moving data because a
	// provider blipped would cost more than it saves. The next scrub checks
	// them again.
	Unreachable int

	// StillMissing is how many damaged shards could not be rebuilt because
	// no backend in an unused failure domain accepted them.
	StillMissing int

	// Rescued is how many pieces of a lost pack, intact in its data shards
	// that are left, were moved into a new pack.
	Rescued int
}

// ScrubMode selects how thoroughly shards are checked.
type ScrubMode string

const (
	// ScrubLight checks that every shard exists with the right size, using
	// metadata requests only. Nothing is downloaded unless damage is found.
	ScrubLight ScrubMode = "light"

	// ScrubDeep downloads every shard and verifies it against its checksum.
	ScrubDeep ScrubMode = "deep"
)

// Repair verifies every shard of one block -- fetching it and checking its
// checksum -- and rebuilds any that are missing, corrupt, or on a backend that
// is no longer configured. A rebuilt shard goes back to its original backend
// when that backend is still usable, and otherwise to a backend in a failure
// domain the block does not already use.
//
// If too few intact shards remain, Repair returns an error wrapping
// blockstore.ErrLost (data is lost: the block is recorded so, ADR-0040) or
// blockstore.ErrUnavailable (enough shards may exist but are out of reach
// right now). A lost block that can be read again is recorded found.
func (s *Store) Repair(ctx context.Context, id blockstore.BlockID) (RepairResult, error) {
	ctx = backend.WithUpkeep(ctx)
	return s.repairBlock(ctx, id, ScrubDeep, nil)
}

// repairBlock checks one block in the given mode and rebuilds what is
// damaged. throttle, if set, is called with the placement before any
// backend is contacted.
func (s *Store) repairBlock(ctx context.Context, id blockstore.BlockID, mode ScrubMode, throttle func(Placement) error) (RepairResult, error) {
	unlock := s.locks.Lock(id)
	defer unlock()

	p, err := s.placements.Get(ctx, id)
	if err != nil {
		return RepairResult{}, fmt.Errorf("redundancy: repair %s: %w", id, err)
	}
	res := RepairResult{Checked: len(p.Shards)}
	if throttle != nil {
		if err := throttle(p); err != nil {
			return res, err
		}
	}
	// A lost block gets a full check: its shards being there is not enough
	// to call it found, they may fail verification.
	if mode == ScrubLight && !s.isLost(id) {
		damaged, unreachable := s.lightCheck(ctx, p)
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if !damaged {
			res.Unreachable = unreachable
			return res, nil
		}
		// Damage found: fall through to a full check, which downloads the
		// shards needed to rebuild.
	}
	return s.rebuild(ctx, p, res)
}

// lightCheck stats every shard. damaged is true if any is missing, gone or
// the wrong size.
func (s *Store) lightCheck(ctx context.Context, p Placement) (damaged bool, unreachable int) {
	for _, l := range p.Shards {
		if l.Missing {
			damaged = true
			continue
		}
		b, ok := s.byName[l.BackendName]
		if !ok {
			damaged = true
			continue
		}
		info, err := b.Stat(ctx, l.ObjectID)
		s.health.observe(b.Name(), err)
		switch {
		case err == nil && info.Size == p.ShardSize:
		case err == nil, errors.Is(err, backend.ErrNotFound):
			damaged = true
		default:
			unreachable++
		}
	}
	return damaged, unreachable
}

// rebuild fetches every shard of p, verifies them, and rewrites any that are
// damaged. The caller holds the block's lock.
func (s *Store) rebuild(ctx context.Context, p Placement, res RepairResult) (RepairResult, error) {
	id := p.ID
	cd, err := codecFor(p.Scheme, p.DataShards, p.ParityShards)
	if err != nil {
		return res, fmt.Errorf("redundancy: repair %s: %w", id, err)
	}

	all := make([]int, len(p.Shards))
	for i := range all {
		all[i] = i
	}
	shards := make([][]byte, len(p.Shards))
	var bad []int
	unreachable := map[int]bool{}
	var errs []error
	for _, f := range s.fetchShards(ctx, p, all) {
		switch {
		case f.err == nil:
			shards[f.idx] = f.data
		case needsRepair(f.err):
			bad = append(bad, f.idx)
		default:
			unreachable[f.idx] = true
			errs = append(errs, f.err)
		}
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	res.Unreachable = len(unreachable)
	good := len(p.Shards) - len(bad) - len(unreachable)
	if len(bad) == 0 {
		if good >= p.DataShards {
			if err := s.found(ctx, id); err != nil {
				return res, fmt.Errorf("redundancy: repair %s: %w", id, err)
			}
		}
		return res, nil
	}

	if good < p.DataShards {
		kind := blockstore.ErrLost
		if good+len(unreachable) >= p.DataShards {
			kind = blockstore.ErrUnavailable
		} else {
			s.stats.unrecoverable.Add(1)
			if err := s.markLost(ctx, id); err != nil {
				errs = append(errs, err)
			}
			n, err := s.rescuePieces(ctx, p, shards)
			if err != nil {
				errs = append(errs, err)
			}
			res.Rescued = n
		}
		res.StillMissing = len(bad)
		return res, fmt.Errorf("redundancy: repair %s: %w: %d intact shards, %d needed: %w",
			id, kind, good, p.DataShards, errors.Join(errs...))
	}

	if err := cd.reconstruct(shards); err != nil {
		return res, fmt.Errorf("redundancy: repair %s: reconstruct: %w", id, err)
	}
	if err := s.found(ctx, id); err != nil {
		return res, fmt.Errorf("redundancy: repair %s: %w", id, err)
	}

	prof := s.profileOf(p)
	for _, i := range bad {
		if sha256.Sum256(shards[i]) != p.Shards[i].Checksum {
			return res, fmt.Errorf("redundancy: repair %s: rebuilt shard %d does not match its recorded checksum", id, i)
		}
		old := p.Shards[i]
		used := s.usedDomains(prof, p, i)
		placed := false
		for _, b := range s.repairCandidates(prof, p, i, used) {
			err := b.Put(ctx, old.ObjectID, shards[i])
			s.uploaded(b.Name(), err)
			if err != nil {
				if errors.Is(err, backend.ErrCapacity) {
					s.markFull(b.Name())
				}
				errs = append(errs, fmt.Errorf("rebuild shard %d on %s: %w", i, b.Name(), err))
				if ctx.Err() != nil {
					return res, ctx.Err()
				}
				continue
			}
			p.Shards[i] = ShardLocation{Index: i, BackendName: b.Name(), ObjectID: old.ObjectID, Checksum: old.Checksum}
			s.accountMove(old, p.Shards[i], p.ShardSize)
			res.Rebuilt++
			placed = true
			break
		}
		if !placed {
			p.Shards[i] = ShardLocation{Index: i, ObjectID: old.ObjectID, Checksum: old.Checksum, Missing: true}
			s.accountMove(old, p.Shards[i], p.ShardSize)
			res.StillMissing++
		}
	}
	if err := s.placements.Put(ctx, p); err != nil {
		return res, fmt.Errorf("redundancy: repair %s: save placement: %w", id, err)
	}
	s.stats.shardsRebuilt.Add(uint64(res.Rebuilt))
	if res.StillMissing > 0 {
		return res, fmt.Errorf("redundancy: repair %s: %w: %d shards could not be placed: %w",
			id, blockstore.ErrUnavailable, res.StillMissing, errors.Join(errs...))
	}
	return res, nil
}

// repairCandidates lists where a rebuilt shard idx of p may go, best first:
// its original backend if that is still configured, not draining, and its
// domain is not taken by another shard; then backends with room in unused
// failure domains.
func (s *Store) repairCandidates(prof Profile, p Placement, idx int, used map[string]bool) []backend.Backend {
	var out []backend.Backend
	original := p.Shards[idx].BackendName
	if b, ok := s.byName[original]; ok && !used[prof.domainKey(b.Domain())] && !s.Draining(original) && !s.health.refused(original) {
		if _, resting := s.uploadRest(original); !resting {
			out = append(out, b)
		}
	}
	groups, _, _ := s.candidateGroups(prof, p.ID, p.ShardSize, used)
	for _, g := range groups {
		for _, b := range g.backends {
			if b.Name() != original {
				out = append(out, b)
			}
		}
	}
	return out
}

// ---- Repair queue and worker -----------------------------------------------

// enqueueRepair queues id for repair unless it is already queued. It never
// blocks: when the queue is full the request is dropped and counted, and the
// next scrub finds the block again.
func (s *Store) enqueueRepair(id blockstore.BlockID) {
	s.repairMu.Lock()
	defer s.repairMu.Unlock()
	if s.repairPending[id] {
		return
	}
	select {
	case s.repairQueue <- id:
		s.repairPending[id] = true
	default:
		s.stats.repairsDropped.Add(1)
	}
}

func (s *Store) dequeued(id blockstore.BlockID) {
	s.repairMu.Lock()
	delete(s.repairPending, id)
	s.repairMu.Unlock()
}

// RunRepairWorker repairs queued blocks until ctx is done, and returns
// ctx.Err(). The daemon runs exactly one; scheduling scrubs is the
// maintenance runner's job (stack.RunMaintenance).
//
// A repair that fails because shards are out of reach is not retried at once
// -- that would spin while a provider is down -- but the next scrub finds the
// block again.
func (s *Store) RunRepairWorker(ctx context.Context) error {
	ctx = backend.WithUpkeep(ctx)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case id := <-s.repairQueue:
			s.dequeued(id)
			s.Repair(ctx, id)
		}
	}
}

// DrainRepairs runs queued repairs until the queue is empty, and returns the
// errors of those that failed. Tools and tests use it instead of the worker.
func (s *Store) DrainRepairs(ctx context.Context) error {
	var errs []error
	for {
		select {
		case id := <-s.repairQueue:
			s.dequeued(id)
			if _, err := s.Repair(ctx, id); err != nil && !errors.Is(err, blockstore.ErrNotFound) {
				errs = append(errs, err)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		default:
			return errors.Join(errs...)
		}
	}
}

// ---- Scrub -----------------------------------------------------------------

// ScrubOptions controls a scrub.
type ScrubOptions struct {
	// Mode defaults to ScrubLight.
	Mode ScrubMode

	// Parallelism is how many blocks are checked at once. Default 4.
	Parallelism int

	// BytesPerSecond caps download in deep mode; RequestsPerSecond caps
	// metadata requests in light mode. Zero means no cap.
	BytesPerSecond    int64
	RequestsPerSecond float64

	// Resume continues from where the last interrupted scrub of this mode
	// stopped, instead of starting over.
	Resume bool
}

// ScrubReport summarises one pass over every block.
type ScrubReport struct {
	Mode     ScrubMode
	Resumed  bool
	Started  time.Time
	Finished time.Time

	Blocks        int
	Healthy       int // every shard present and intact
	Repaired      int // at least one shard rebuilt, now fully redundant
	ShardsRebuilt int

	// Degraded blocks are readable but still short of full redundancy:
	// shards unreachable right now, or rebuilt shards with nowhere to go.
	Degraded []blockstore.BlockID

	// Lost blocks have too few intact shards left to be read.
	Lost []blockstore.BlockID
}

// ScrubRecord is the stored summary of the last completed scrub of a mode.
type ScrubRecord struct {
	Mode          ScrubMode `json:"mode"`
	Started       time.Time `json:"started"`
	Finished      time.Time `json:"finished"`
	Blocks        int       `json:"blocks"`
	Healthy       int       `json:"healthy"`
	Repaired      int       `json:"repaired"`
	ShardsRebuilt int       `json:"shards_rebuilt"`
	Degraded      int       `json:"degraded"`
	Lost          int       `json:"lost"`
}

func scrubCursorKey(m ScrubMode) string { return "scrub." + string(m) + ".cursor" }
func scrubLastKey(m ScrubMode) string   { return "scrub." + string(m) + ".last" }

// Scrub checks and repairs every block, in pages, several blocks at a time.
// After each page it saves a cursor, so an interrupted scrub can resume with
// Resume. Per-block failures are recorded in the report, not returned; the
// error is only for a failure to enumerate blocks or a done context.
func (s *Store) Scrub(ctx context.Context, opts ScrubOptions) (ScrubReport, error) {
	ctx = backend.WithUpkeep(ctx)
	if opts.Mode == "" {
		opts.Mode = ScrubLight
	}
	if opts.Mode != ScrubLight && opts.Mode != ScrubDeep {
		return ScrubReport{}, fmt.Errorf("redundancy: unknown scrub mode %q", opts.Mode)
	}
	if opts.Parallelism <= 0 {
		opts.Parallelism = 4
	}
	rep := ScrubReport{Mode: opts.Mode, Started: s.now().UTC()}

	var after blockstore.BlockID
	if opts.Resume {
		if v, ok, err := s.placements.GetMeta(ctx, scrubCursorKey(opts.Mode)); err != nil {
			return rep, err
		} else if ok {
			if after, err = blockstore.ParseID(v); err != nil {
				return rep, fmt.Errorf("redundancy: scrub cursor: %w", err)
			}
			rep.Resumed = true
		}
	}

	var lim *ratelimit.Limiter
	var throttle func(Placement) error
	if opts.Mode == ScrubDeep && opts.BytesPerSecond > 0 {
		lim = ratelimit.New(float64(opts.BytesPerSecond), 0)
		throttle = func(p Placement) error { return lim.Wait(ctx, float64(p.ShardSize)*float64(len(p.Shards))) }
	}
	if opts.Mode == ScrubLight && opts.RequestsPerSecond > 0 {
		lim = ratelimit.New(opts.RequestsPerSecond, 0)
		throttle = func(p Placement) error { return lim.Wait(ctx, float64(len(p.Shards))) }
	}

	var mu sync.Mutex
	for {
		ids, err := s.placements.List(ctx, after, 256)
		if err != nil {
			return rep, fmt.Errorf("redundancy: scrub: %w", err)
		}
		if len(ids) == 0 {
			break
		}
		sem := make(chan struct{}, opts.Parallelism)
		var wg sync.WaitGroup
		for _, id := range ids {
			sem <- struct{}{}
			wg.Add(1)
			go func(id blockstore.BlockID) {
				defer func() { <-sem; wg.Done() }()
				res, err := s.repairBlock(ctx, id, opts.Mode, throttle)
				if errors.Is(err, blockstore.ErrNotFound) || ctx.Err() != nil {
					return // deleted during the scrub, or stopping
				}
				mu.Lock()
				defer mu.Unlock()
				rep.Blocks++
				rep.ShardsRebuilt += res.Rebuilt
				switch {
				case errors.Is(err, blockstore.ErrCorrupt):
					rep.Lost = append(rep.Lost, id)
				case err != nil || res.Unreachable > 0:
					rep.Degraded = append(rep.Degraded, id)
				case res.Rebuilt > 0:
					rep.Repaired++
				default:
					rep.Healthy++
				}
			}(id)
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		after = ids[len(ids)-1]
		if err := s.placements.SetMeta(ctx, scrubCursorKey(opts.Mode), after.String()); err != nil {
			return rep, err
		}
	}

	rep.Finished = s.now().UTC()
	rec, _ := json.Marshal(ScrubRecord{
		Mode: rep.Mode, Started: rep.Started, Finished: rep.Finished, Blocks: rep.Blocks,
		Healthy: rep.Healthy, Repaired: rep.Repaired, ShardsRebuilt: rep.ShardsRebuilt,
		Degraded: len(rep.Degraded), Lost: len(rep.Lost),
	})
	if err := s.placements.SetMeta(ctx, scrubCursorKey(opts.Mode), ""); err != nil {
		return rep, err
	}
	return rep, s.placements.SetMeta(ctx, scrubLastKey(opts.Mode), string(rec))
}

// LastScrub returns the record of the last completed scrub of a mode.
func (s *Store) LastScrub(ctx context.Context, mode ScrubMode) (*ScrubRecord, error) {
	v, ok, err := s.placements.GetMeta(ctx, scrubLastKey(mode))
	if err != nil || !ok {
		return nil, err
	}
	var rec ScrubRecord
	if err := json.Unmarshal([]byte(v), &rec); err != nil {
		return nil, fmt.Errorf("redundancy: last %s scrub record: %w", mode, err)
	}
	return &rec, nil
}

// ---- Sweep -----------------------------------------------------------------

// SweepReport summarises one sweep.
type SweepReport struct {
	Examined   int   // shard objects listed across all backends
	Foreign    int   // objects under the shard prefix with unparseable names, left alone
	Deleted    int   // unreferenced shards removed
	BytesFreed int64 // their total size
}

// Sweep deletes shards that no placement refers to: leftovers of writes that
// were not acknowledged, of ambiguous provider failures, of failed deletes,
// and of shards repair moved elsewhere. A migration's old generation is a
// former shard, kept for PurgeFormer (ADR-0052).
//
// It lists only this pool's shard prefix and deletes only names it can parse,
// so other pools sharing a bucket or account are never touched. Only objects
// older than grace are considered, so a Put in flight -- whose shards exist
// before its placement record does -- is never swept. Each candidate is
// re-checked under the block's lock immediately before deletion.
func (s *Store) Sweep(ctx context.Context, grace time.Duration) (SweepReport, error) {
	ctx = backend.WithUpkeep(ctx)
	var rep SweepReport
	var errs []error
	cutoff := s.now().Add(-grace)
	for _, b := range s.backends {
		var candidates []backend.ObjectInfo
		err := b.List(ctx, ShardPrefix(s.poolID), func(info backend.ObjectInfo) error {
			rep.Examined++
			if _, ok := parseShardName(s.poolID, info.ID); !ok {
				rep.Foreign++
				return nil
			}
			if !info.ModTime.After(cutoff) {
				candidates = append(candidates, info)
			}
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("list %s: %w", b.Name(), err))
			continue
		}
		for _, info := range candidates {
			deleted, size, err := s.sweepOne(ctx, b, info.ID, cutoff)
			if err != nil {
				errs = append(errs, err)
			}
			if deleted {
				rep.Deleted++
				rep.BytesFreed += size
			}
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
		}
	}
	return rep, errors.Join(errs...)
}

func (s *Store) sweepOne(ctx context.Context, b backend.Backend, obj backend.ObjectID, cutoff time.Time) (bool, int64, error) {
	n, _ := parseShardName(s.poolID, obj)
	unlock := s.locks.Lock(n.Block)
	defer unlock()

	p, err := s.placements.Get(ctx, n.Block)
	switch {
	case err == nil:
		if n.Index < len(p.Shards) {
			l := p.Shards[n.Index]
			if !l.Missing && l.BackendName == b.Name() && l.ObjectID == obj {
				return false, 0, nil // referenced
			}
		}
	case errors.Is(err, blockstore.ErrNotFound):
	default:
		return false, 0, fmt.Errorf("sweep %s on %s: %w", obj, b.Name(), err)
	}
	// A former shard waits for PurgeFormer (ADR-0052).
	if kept, err := s.placements.IsFormer(ctx, b.Name(), obj); err != nil || kept {
		return false, 0, err
	}

	info, err := b.Stat(ctx, obj)
	if errors.Is(err, backend.ErrNotFound) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("sweep %s on %s: %w", obj, b.Name(), err)
	}
	if info.ModTime.After(cutoff) {
		return false, 0, nil // rewritten since it was listed
	}
	if err := b.Delete(ctx, obj); err != nil {
		return false, 0, fmt.Errorf("sweep %s on %s: %w", obj, b.Name(), err)
	}
	s.stats.sweptShards.Add(1)
	return true, info.Size, nil
}
