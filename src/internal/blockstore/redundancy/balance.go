package redundancy

import (
	"context"
	"math"
	"sort"
)

// Balance (ADR-0037).
//
// Free space varies from account to account and changes on its own: owners
// keep their files in the same accounts. Placement weighs new shards by
// free space, but data already placed stays where it went, and every stripe
// needs room in n failure domains at once. An account left with much more
// free space than the others is room no stripe can use.
//
// Rebalancing moves shards so that every backend is left with the same
// free space -- or none of the pool's data, if it is smaller than that --
// which is what lets the most new stripes find room. Each backend holds at
// most one shard of a stripe, so none can take more than one stripe's shard
// for every block (stripeCap).

// Balance is how the pool's data is spread over its backends, and what
// rebalancing would gain.
type Balance struct {
	// Profile is the profile holding the most data (the default profile
	// when none holds any): the one the estimate is told in.
	Profile  string
	Backends []BalanceBackend
	Profiles []BalanceProfile
	// ToMove is the shard bytes rebalancing would move; AutoToMove those
	// automatic rebalancing would, between AutoRebalance backends only.
	ToMove, AutoToMove int64
	// Days and AutoDays are how many UTC days the moves take within the
	// backends' daily limits; 0 when none applies.
	Days, AutoDays int
}

// BalanceBackend is one backend in a Balance.
type BalanceBackend struct {
	Name string
	// Capacity is the shard bytes the pool may keep here: what it stores
	// and its room for more; -1 when no limit is known.
	Capacity int64
	Stored   int64
	// Target is what rebalancing aims to leave here; AutoTarget what
	// automatic rebalancing does, which moves nothing to or from a backend
	// that is not Auto.
	Target, AutoTarget int64
	Auto               bool
	// Draining backends are left to Drain: rebalancing moves nothing to
	// or from them.
	Draining bool
}

// BalanceProfile is a profile's room for more data now and after
// rebalancing; -1 when no limit is known.
type BalanceProfile struct {
	Name                   string
	Room, After, AutoAfter int64
}

// Gain is how much room for p's data rebalancing would add, or automatic
// rebalancing when auto is set.
func (b Balance) Gain(auto bool) int64 {
	for _, p := range b.Profiles {
		if p.Name == b.Profile {
			after := p.After
			if auto {
				after = p.AutoAfter
			}
			if p.Room < 0 || after < 0 {
				return 0
			}
			return max(0, after-p.Room)
		}
	}
	return 0
}

// room is Profile's room now; -1 when unlimited.
func (b Balance) room() int64 {
	for _, p := range b.Profiles {
		if p.Name == b.Profile {
			return p.Room
		}
	}
	return 0
}

// Balance reports the pool's balance.
func (s *Store) Balance(ctx context.Context) (Balance, error) {
	sum, err := s.placements.Summary(ctx)
	if err != nil {
		return Balance{}, err
	}
	return s.balance(sum), nil
}

// stripeCap is the most shard bytes one backend can hold: one shard of
// every block, about each block's size divided by its data shards.
func (s *Store) stripeCap(sum Summary) int64 {
	var c int64
	for name, u := range sum.Profiles {
		k := int64(1)
		if p, ok := s.profiles[name]; ok {
			k = int64(p.RequiredShards())
		}
		c += (u.Bytes + k - 1) / k
	}
	for _, u := range sum.Backends {
		c = max(c, u.Bytes)
	}
	return c
}

// largestShard is the largest size of shard a backend holds on average.
func largestShard(sum Summary) int64 {
	var x int64
	for _, u := range sum.Backends {
		if u.Shards > 0 {
			x = max(x, u.Bytes/u.Shards)
		}
	}
	return x
}

// settled leaves every backend where it is when each is within a shard of
// its target already: as near as rebalancing gets (withinAShard), so there
// is nothing to move and no room to gain.
func settled(bs []BalanceBackend, targets []int64, shard int64) []int64 {
	for i, b := range bs {
		if d := b.Stored - targets[i]; d > shard || -d > shard {
			return targets
		}
	}
	out := make([]int64, len(bs))
	for i, b := range bs {
		out[i] = b.Stored
	}
	return out
}

// reach is the most a backend is set to hold: a shard of 99% of the blocks,
// or what it holds if more. To hold a shard of every block it would need
// one of each block it lacks, and near the end those may be held only by
// backends that should keep theirs: no move could get it there. Short of
// that, the moves can choose which blocks it takes.
func reach(b BalanceBackend, stripe int64) int64 {
	return min(stripe, max(b.Stored, stripe-stripe/100))
}

// mainProfile is the profile holding the most data, or the default one.
func (s *Store) mainProfile(sum Summary) string {
	best, bytes := s.defaultPr, int64(0)
	for name, u := range sum.Profiles {
		if _, ok := s.profiles[name]; ok && (u.Bytes > bytes || u.Bytes == bytes && name < best && bytes > 0) {
			best, bytes = name, u.Bytes
		}
	}
	return best
}

func (s *Store) balance(sum Summary) Balance {
	bal := Balance{Profile: s.mainProfile(sum)}
	stripe := s.stripeCap(sum)
	s.capMu.Lock()
	for _, b := range s.backends {
		name := b.Name()
		bb := BalanceBackend{Name: name, Stored: s.cap.used[name], Draining: s.cap.draining[name]}
		if avail := s.availableLocked(name); avail == unlimited {
			bb.Capacity = -1
		} else {
			bb.Capacity = bb.Stored + avail
		}
		bal.Backends = append(bal.Backends, bb)
	}
	s.capMu.Unlock()
	for i := range bal.Backends {
		bal.Backends[i].Auto = s.autoRebalance(bal.Backends[i].Name)
	}

	shard := largestShard(sum)
	all := settled(bal.Backends, level(bal.Backends, stripe, func(b BalanceBackend) bool { return !b.Draining }), shard)
	auto := settled(bal.Backends, level(bal.Backends, stripe, func(b BalanceBackend) bool { return !b.Draining && b.Auto }), shard)
	for i := range bal.Backends {
		bal.Backends[i].Target, bal.Backends[i].AutoTarget = all[i], auto[i]
	}
	bal.ToMove, bal.Days = s.moves(bal.Backends, all, manualShare)
	bal.AutoToMove, bal.AutoDays = s.moves(bal.Backends, auto, autoShare)

	now, after, autoAfter := map[string]int64{}, map[string]int64{}, map[string]int64{}
	s.capMu.Lock()
	for i, b := range bal.Backends {
		now[b.Name] = s.availableLocked(b.Name)
		after[b.Name], autoAfter[b.Name] = now[b.Name], now[b.Name]
		if b.Capacity >= 0 && !b.Draining {
			after[b.Name] = max(0, b.Capacity-all[i])
			autoAfter[b.Name] = max(0, b.Capacity-auto[i])
		}
	}
	s.capMu.Unlock()
	names := make([]string, 0, len(s.profiles))
	for name := range s.profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := s.profiles[name]
		bp := BalanceProfile{Name: name, Room: s.roomFor(p, now), After: s.roomFor(p, after), AutoAfter: s.roomFor(p, autoAfter)}
		// Rebalancing never leaves less room than there is: an estimate
		// that says otherwise is rounding, or data it cannot move.
		if bp.Room >= 0 {
			bp.After, bp.AutoAfter = max(bp.After, bp.Room), max(bp.AutoAfter, bp.Room)
		}
		bal.Profiles = append(bal.Profiles, bp)
	}
	return bal
}

// level returns the shard bytes each backend should hold for the backends
// in(b) to share what they store so that each is left with the same free
// space, holding at most a shard of 99% of the blocks (reach); the others
// keep what they hold. Backends with no known limit take up to that. When
// no backend in the set has a known limit there is nothing to even out.
func level(bs []BalanceBackend, stripe int64, in func(BalanceBackend) bool) []int64 {
	out := make([]int64, len(bs))
	var total, maxCap int64
	members, finite := 0, 0
	for i, b := range bs {
		out[i] = b.Stored
		if !in(b) {
			continue
		}
		members++
		total += b.Stored
		if b.Capacity >= 0 {
			finite++
			maxCap = max(maxCap, b.Capacity)
		}
	}
	if members < 2 || finite == 0 || total == 0 {
		return out
	}
	share := func(b BalanceBackend, l int64) int64 {
		if b.Capacity < 0 {
			return reach(b, stripe)
		}
		return min(reach(b, stripe), max(0, b.Capacity-l))
	}
	fill := func(l int64) int64 {
		var f int64
		for _, b := range bs {
			if in(b) {
				f += share(b, l)
			}
		}
		return f
	}
	if fill(0) < total {
		return out // it does not fit as computed; leave it be
	}
	// The largest free space l every backend can be left with.
	lo, hi := int64(0), maxCap
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if fill(mid) >= total {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	for i, b := range bs {
		if in(b) {
			out[i] = share(b, lo)
		}
	}
	// Integer steps leave the targets a little over what is stored; take
	// the excess off the fullest targets so they sum to it.
	over := fill(lo) - total
	for over > 0 {
		best := -1
		for i, b := range bs {
			if in(b) && out[i] > 0 && (best < 0 || out[i] > out[best]) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		cut := min(over, max(1, over/int64(members)), out[best])
		out[best] -= cut
		over -= cut
	}
	return out
}

// moves is the shard bytes moving every backend to its target takes, and
// how many UTC days that is within share of their daily limits.
func (s *Store) moves(bs []BalanceBackend, targets []int64, share float64) (bytes int64, days int) {
	for i, b := range bs {
		out, in := max(0, b.Stored-targets[i]), max(0, targets[i]-b.Stored)
		bytes += out
		lim := s.limitsOf(b.Name)
		for _, d := range []struct{ bytes, limit int64 }{{out, lim.Download}, {in, lim.Upload}} {
			if d.bytes > 0 && d.limit > 0 {
				days = max(days, int(math.Ceil(float64(d.bytes)/(float64(d.limit)*share))))
			}
		}
	}
	return bytes, days
}
