package redundancy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Why a shard could not be used. Missing, gone and corrupt shards need
// repair; transient failures (an offline or throttling backend) do not.
var (
	errShardMissing = errors.New("shard recorded as missing")
	errBackendGone  = errors.New("shard's backend is no longer configured")
	errShardCorrupt = errors.New("shard failed checksum verification")
)

// A whole-block read that falls short only because accounts refused shards
// for rate -- the shards it read and the ones refused would rebuild the
// block -- waits and asks those accounts again rather than fail its reader
// (ADR-0041): throttleWaitFirst, doubling up to throttleWaitMax, or longer
// if a provider asked. It starts no wait that would end more than
// throttleBudget after the read began, so a client waits at most about that
// long, plus one round of the retry wrapper's tries.
const (
	throttleWaitFirst = time.Second
	throttleWaitMax   = 8 * time.Second
	throttleBudget    = 30 * time.Second
)

// throttleWait is the wait before a throttled read's round n+1, drawn from
// [d/2, d] so reads refused together do not all ask again together; a
// provider's longer retry-after hint wins.
func throttleWait(n int, hint time.Duration) time.Duration {
	d := min(throttleWaitFirst<<min(n-1, 8), throttleWaitMax)
	d = d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
	return max(d, hint)
}

// sleepCtx waits for d, or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// retryAfter is the wait a provider asked for in err, if any.
func retryAfter(err error) time.Duration {
	var h backend.RetryAfterError
	if errors.As(err, &h) {
		return h.RetryAfter()
	}
	return 0
}

// needsRepair reports whether a failed shard fetch means the shard itself is
// damaged or lost, rather than temporarily out of reach.
func needsRepair(err error) bool {
	return errors.Is(err, errShardMissing) || errors.Is(err, errBackendGone) ||
		errors.Is(err, errShardCorrupt) || errors.Is(err, backend.ErrNotFound) ||
		errors.Is(err, backend.ErrInvalidRange)
}

// Get implements blockstore.BlockStore.
//
// A whole-block read fetches just enough shards to rebuild the block --
// data shards or the healthiest replica first -- verifies every shard against
// its checksum, falls back to parity or other replicas for any that fail,
// waits out accounts refusing for rate when only they stand in its way, and
// checks the result against the block id. A range read fetches only the bytes
// it needs from the data shards that hold them, falling back to a whole-block
// read if any of those fetches fail.
func (s *Store) Get(ctx context.Context, id blockstore.BlockID, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, pc, err := s.placements.Locate(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("redundancy: get %s: %w", id, err)
	}
	if pc != nil {
		return s.getPiece(ctx, p, *pc, offset, length)
	}
	start, end, err := blockstore.ResolveRange(p.Size, offset, length)
	if err != nil {
		return nil, fmt.Errorf("redundancy: get %s: %w", id, err)
	}
	s.stats.gets.Add(1)
	if start == end {
		return []byte{}, nil
	}
	if s.verifyAll || blockstore.IsWhole(p.Size, start, end) {
		data, err := s.readWhole(ctx, p)
		if err != nil {
			return nil, err
		}
		if blockstore.IsWhole(p.Size, start, end) {
			return data, nil
		}
		return append([]byte(nil), data[start:end]...), nil
	}
	return s.readRange(ctx, p, start, end)
}

// readOrder lists the shards worth trying, best first: shards on healthy
// backends before the rest, then those on backends that have not moved their
// daily download limit (ADR-0037), then data shards before parity so the
// common case needs no reconstruction.
func (s *Store) readOrder(p Placement) []int {
	var order []int
	for i, l := range p.Shards {
		if l.Missing {
			continue
		}
		if _, ok := s.byName[l.BackendName]; !ok {
			continue
		}
		order = append(order, i)
	}
	sort.SliceStable(order, func(a, b int) bool {
		ha := s.health.healthy(p.Shards[order[a]].BackendName)
		hb := s.health.healthy(p.Shards[order[b]].BackendName)
		if ha != hb {
			return ha
		}
		ra := s.downloadResting(p.Shards[order[a]].BackendName)
		rb := s.downloadResting(p.Shards[order[b]].BackendName)
		if ra != rb {
			return rb
		}
		return order[a] < order[b]
	})
	return order
}

// fetchShard reads and verifies one whole shard.
func (s *Store) fetchShard(ctx context.Context, p Placement, idx int) ([]byte, error) {
	loc := p.Shards[idx]
	if loc.Missing {
		return nil, errShardMissing
	}
	b, ok := s.byName[loc.BackendName]
	if !ok {
		return nil, fmt.Errorf("%w: %q", errBackendGone, loc.BackendName)
	}
	data, err := b.Get(ctx, loc.ObjectID, 0, -1)
	s.health.observe(b.Name(), err)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != p.ShardSize || sha256.Sum256(data) != loc.Checksum {
		s.stats.corruptShards.Add(1)
		return nil, fmt.Errorf("shard %d on %s: %w", idx, b.Name(), errShardCorrupt)
	}
	return data, nil
}

type fetched struct {
	idx  int
	data []byte
	err  error
}

func (s *Store) fetchShards(ctx context.Context, p Placement, idxs []int) []fetched {
	out := make([]fetched, len(idxs))
	var wg sync.WaitGroup
	for i, idx := range idxs {
		wg.Add(1)
		go func(i, idx int) {
			defer wg.Done()
			data, err := s.fetchShard(ctx, p, idx)
			out[i] = fetched{idx: idx, data: data, err: err}
		}(i, idx)
	}
	wg.Wait()
	return out
}

// readWhole returns the verified contents of the block p describes.
func (s *Store) readWhole(ctx context.Context, p Placement) ([]byte, error) {
	cd, err := codecFor(p.Scheme, p.DataShards, p.ParityShards)
	if err != nil {
		return nil, fmt.Errorf("redundancy: get %s: %w", p.ID, err)
	}
	required := p.DataShards
	shards := make([][]byte, len(p.Shards))
	failed := make([]error, len(p.Shards)) // why each shard tried last could not be used
	order := s.readOrder(p)

	repair := p.MissingShards() > 0 || len(order) < len(p.Shards)
	good, attempts := 0, 0
	began, waited := time.Now(), time.Duration(0)
	for round := 1; ; round++ {
		var throttled []int
		var hint time.Duration
		for next := 0; good < required && next < len(order); {
			batch := order[next:min(next+required-good, len(order))]
			next += len(batch)
			for _, f := range s.fetchShards(ctx, p, batch) {
				attempts++
				failed[f.idx] = f.err
				if f.err == nil {
					shards[f.idx] = f.data
					good++
					continue
				}
				if needsRepair(f.err) {
					repair = true
				} else if errors.Is(f.err, backend.ErrThrottled) {
					throttled = append(throttled, f.idx)
					hint = max(hint, retryAfter(f.err))
				}
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if good >= required || good+len(throttled) < required {
			break
		}
		// Only accounts refusing for rate stand between the read and the
		// block: wait, and ask them again. waited counts too, for tests
		// whose sleep returns at once.
		d := throttleWait(round, hint)
		if max(time.Since(began), waited)+d > throttleBudget {
			break
		}
		if round == 1 {
			s.stats.throttledReads.Add(1)
		}
		if err := s.sleep(ctx, d); err != nil {
			return nil, err
		}
		waited += d
		order = throttled
	}
	if repair {
		s.enqueueRepair(p.ID)
	}
	if good < required {
		// Nothing left to wait for: lost. The repair queued records it so.
		kind := blockstore.ErrLost
		var errs []error
		for _, err := range failed {
			if err == nil {
				continue
			}
			errs = append(errs, err)
			if !needsRepair(err) {
				kind = blockstore.ErrUnavailable
			}
		}
		return nil, fmt.Errorf("redundancy: get %s: %w: %d of %d needed shards readable: %w",
			p.ID, kind, good, required, errors.Join(errs...))
	}

	// Anything other than reading exactly the data shards (or the first
	// replica) on the first try is a degraded read.
	usedDataShards := true
	for i := 0; i < required; i++ {
		if shards[i] == nil {
			usedDataShards = false
		}
	}
	if !usedDataShards || attempts > required {
		s.stats.reconstructedReads.Add(1)
	}
	if !usedDataShards {
		if err := cd.reconstruct(shards); err != nil {
			return nil, fmt.Errorf("redundancy: get %s: %w: reconstruct: %v", p.ID, blockstore.ErrCorrupt, err)
		}
	}
	data, err := cd.join(shards, p.Size)
	if err != nil {
		return nil, fmt.Errorf("redundancy: get %s: %w: join: %v", p.ID, blockstore.ErrCorrupt, err)
	}
	if blockstore.Sum(data) != p.ID {
		s.enqueueRepair(p.ID)
		return nil, fmt.Errorf("redundancy: get %s: %w: rebuilt block does not match its id", p.ID, blockstore.ErrCorrupt)
	}
	if s.isLost(p.ID) {
		s.found(ctx, p.ID) // its shards came back; best effort, a repair records it too
	}
	return data, nil
}

// readRange returns block bytes [start, end), fetching only those bytes from
// the shards that hold them. Range reads are not checksum-verified here;
// Layer 2 authenticates every frame. Any failure falls back to readWhole,
// which verifies, reconstructs, and queues repair.
func (s *Store) readRange(ctx context.Context, p Placement, start, end int64) ([]byte, error) {
	if p.Scheme == SchemeReplica {
		for _, idx := range s.readOrder(p) {
			loc := p.Shards[idx]
			b := s.byName[loc.BackendName]
			data, err := b.Get(ctx, loc.ObjectID, start, end-start)
			s.health.observe(b.Name(), err)
			if err == nil && int64(len(data)) == end-start {
				return data, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil || needsRepair(err) {
				s.enqueueRepair(p.ID)
			}
		}
		return s.wholeThenSlice(ctx, p, start, end)
	}

	// Reed-Solomon: data shard i holds block bytes [i*S, (i+1)*S).
	S := p.ShardSize
	first, last := start/S, (end-1)/S
	out := make([]byte, end-start)
	var wg sync.WaitGroup
	var failed atomic.Bool
	for i := first; i <= last; i++ {
		lo, hi := max(start, i*S), min(end, (i+1)*S)
		loc := p.Shards[i]
		b, ok := s.byName[loc.BackendName]
		if loc.Missing || !ok {
			failed.Store(true)
			break
		}
		wg.Add(1)
		go func(b backend.Backend, loc ShardLocation, lo, hi, shardStart int64) {
			defer wg.Done()
			data, err := b.Get(ctx, loc.ObjectID, lo-shardStart, hi-lo)
			s.health.observe(b.Name(), err)
			if err != nil || int64(len(data)) != hi-lo {
				failed.Store(true)
				return
			}
			copy(out[lo-start:], data)
		}(b, loc, lo, hi, i*S)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if failed.Load() {
		return s.wholeThenSlice(ctx, p, start, end)
	}
	return out, nil
}

func (s *Store) wholeThenSlice(ctx context.Context, p Placement, start, end int64) ([]byte, error) {
	data, err := s.readWhole(ctx, p)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), data[start:end]...), nil
}
