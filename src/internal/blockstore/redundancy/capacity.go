package redundancy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Capacity accounting (R8).
//
// For each backend Layer 1 knows the bytes of its own stored shards (from the
// placement database at start-up, then kept live) and, when available, the
// provider's own usage report and the operator's quota. Available space is the
// tightest of what is known; nothing known means unlimited.

// unlimited stands for "no known limit" in available-space arithmetic.
const unlimited = int64(math.MaxInt64)

type capacityState struct {
	used          map[string]int64 // bytes of our stored shards
	quota         map[string]int64 // operator limit, 0 = none
	usage         map[string]backend.Usage
	usedAtRefresh map[string]int64 // our usage when usage[name] was taken
	full          map[string]bool  // provider said ErrCapacity since the last refresh
	draining      map[string]bool
}

func newCapacityState() capacityState {
	return capacityState{
		used: map[string]int64{}, quota: map[string]int64{}, usage: map[string]backend.Usage{},
		usedAtRefresh: map[string]int64{}, full: map[string]bool{}, draining: map[string]bool{},
	}
}

// availableLocked is the bytes backend name can still take for new shards,
// or unlimited. The caller holds capMu.
func (s *Store) availableLocked(name string) int64 {
	c := &s.cap
	if c.draining[name] || c.full[name] {
		return 0
	}
	avail := unlimited
	if u, ok := c.usage[name]; ok && u.Total > 0 {
		avail = min(avail, u.Total-u.Used-(c.used[name]-c.usedAtRefresh[name])-s.reserveOf(u.Total))
	}
	if q := c.quota[name]; q > 0 {
		avail = min(avail, q-c.used[name])
	}
	return max(avail, 0)
}

// reserveOf is what an account of total bytes keeps free for its owner.
func (s *Store) reserveOf(total int64) int64 {
	if s.reserve == nil || total <= 0 {
		return 0
	}
	return max(s.reserve(total), 0)
}

func (s *Store) available(name string) int64 {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	return s.availableLocked(name)
}

func (s *Store) addUsed(name string, delta int64) {
	if name == "" || delta == 0 {
		return
	}
	s.capMu.Lock()
	s.cap.used[name] += delta
	s.capMu.Unlock()
}

// accountMove adjusts usage when a shard's home changes from old to new.
func (s *Store) accountMove(old, new ShardLocation, size int64) {
	if !old.Missing {
		s.addUsed(old.BackendName, -size)
	}
	if !new.Missing {
		s.addUsed(new.BackendName, size)
	}
}

// markFull records that a backend refused a write for lack of space. It is
// skipped for new shards until the next usage refresh.
func (s *Store) markFull(name string) {
	s.capMu.Lock()
	s.cap.full[name] = true
	s.capMu.Unlock()
}

// RefreshUsage asks every backend that can report usage for it, and clears
// "full" marks. Backends that fail keep their previous figures; the errors
// are returned joined. An unhealthy backend that reports no usage, such as
// S3, is asked for the pool's superblock instead: whatever it answers, found
// or not, ends a refusal or a run of failures (ADR-0041). Nothing else would
// ask an account whose credentials were refused: placement leaves it out,
// and reads ask it last.
func (s *Store) RefreshUsage(ctx context.Context) error {
	var errs []error
	for _, b := range s.backends {
		u, ok, err := backend.UsageOf(ctx, b)
		switch {
		case ok || err != nil:
			s.health.observe(b.Name(), err) // a refused account found, or found well again
		case !s.health.healthy(b.Name()):
			_, serr := b.Stat(ctx, backend.ObjectID(PoolPrefix(s.poolID)+"sb"))
			if errors.Is(serr, backend.ErrNotFound) {
				serr = nil
			}
			s.health.observe(b.Name(), serr)
		}
		s.capMu.Lock()
		if err == nil {
			delete(s.cap.full, b.Name())
		}
		if ok {
			s.cap.usage[b.Name()] = u
			s.cap.usedAtRefresh[b.Name()] = s.cap.used[b.Name()]
		}
		s.capMu.Unlock()
		if err != nil {
			errs = append(errs, fmt.Errorf("usage of %s: %w", b.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// SetDraining starts or stops draining a backend: a draining backend takes
// no new shards, and Drain moves the ones it holds elsewhere.
func (s *Store) SetDraining(name string, draining bool) error {
	if _, ok := s.byName[name]; !ok {
		return fmt.Errorf("redundancy: no backend %q", name)
	}
	s.capMu.Lock()
	defer s.capMu.Unlock()
	if draining {
		s.cap.draining[name] = true
	} else {
		delete(s.cap.draining, name)
	}
	return nil
}

// Draining reports whether a backend is draining.
func (s *Store) Draining(name string) bool {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	return s.cap.draining[name]
}

// FreeSpace is how many more bytes of block data profile can store, or -1
// when no limit is known. It is what a volume using that profile should
// report as free.
//
// Every stripe puts at most one shard in each failure domain, so with domain
// capacities c_1..c_d and n shards per stripe, the shard bytes any domain can
// receive is bounded by the largest T with sum(min(c_i, T)) >= n*T. Each
// stripe of shard size x carries k*x bytes of data, so the profile can take
// k*T more bytes.
func (s *Store) FreeSpace(profile string) (int64, error) {
	p, ok := s.profiles[profile]
	if !ok {
		return 0, fmt.Errorf("redundancy: unknown profile %q", profile)
	}
	return s.freeSpace(p), nil
}

func (s *Store) freeSpace(p Profile) int64 {
	avail := map[string]int64{}
	s.capMu.Lock()
	for _, b := range s.backends {
		avail[b.Name()] = s.availableLocked(b.Name())
	}
	s.capMu.Unlock()
	return s.roomFor(p, avail)
}

// roomFor is FreeSpace for profile p were each backend's room for new
// shards avail[name], unlimited for none known.
func (s *Store) roomFor(p Profile, avail map[string]int64) int64 {
	caps := map[string]int64{}
	for _, b := range s.backends {
		key := p.domainKey(b.Domain())
		a := avail[b.Name()]
		if caps[key] == unlimited || a == unlimited {
			caps[key] = unlimited
		} else {
			caps[key] += a
		}
	}

	n, k := int64(p.TotalShards()), int64(p.RequiredShards())
	var finite []int64
	infinite := int64(0)
	for _, c := range caps {
		if c == unlimited {
			infinite++
		} else {
			finite = append(finite, c)
		}
	}
	if int64(len(caps)) < n {
		return 0
	}
	if infinite >= n {
		return -1
	}
	sort.Slice(finite, func(i, j int) bool { return finite[i] < finite[j] })
	fits := func(T int64) bool {
		total := infinite * T
		for _, c := range finite {
			total += min(c, T)
		}
		return total >= n*T
	}
	var sum int64
	for _, c := range finite {
		sum += c
	}
	lo, hi := int64(0), sum/(n-infinite)
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if fits(mid) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo * k
}
