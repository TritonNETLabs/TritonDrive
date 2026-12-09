package redundancy

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sort"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// domainGroup is the set of backends sharing one failure domain at a
// profile's spread granularity. At most one shard of a block may live in a
// group.
type domainGroup struct {
	key      string
	backends []backend.Backend // in preference order
}

// unitHash maps (block, name) to a pseudo-random number in (0, 1).
func unitHash(id blockstore.BlockID, name string) float64 {
	h := sha256.New()
	h.Write(id[:])
	h.Write([]byte(name))
	v := binary.BigEndian.Uint64(h.Sum(nil)) >> 11 // 53 bits
	return (float64(v) + 0.5) / (1 << 53)
}

// score is weighted rendezvous hashing: each (block, candidate) pair gets a
// pseudo-random score scaled by the candidate's weight, and the highest wins.
// A candidate with twice the free space wins about twice as often; the
// choice is stable for a given block. Existing blocks never move when
// backends change: placements are recorded, and this only decides where new
// shards go.
func score(id blockstore.BlockID, name string, weight float64) float64 {
	return -weight / math.Log(unitHash(id, name))
}

// candidateGroups returns the failure-domain groups that may take a new
// shard of size bytes for block id, best first: healthy groups before the
// rest, then by score weighted by free space. Within a group, healthy
// backends come first. Backends that are draining, lack room or rest for
// their daily limits (ADR-0037) are left out; noSpace reports whether lack
// of room emptied any group, and resting how many groups were emptied by
// rests alone. Groups whose key is in exclude are skipped.
func (s *Store) candidateGroups(p Profile, id blockstore.BlockID, size int64, exclude map[string]bool) (groups []domainGroup, noSpace bool, resting int) {
	type cand struct {
		b       backend.Backend
		avail   int64
		healthy bool
	}
	// Backends resting for their daily limits, and those whose credentials
	// were refused, take no new shards: a shard with only them to go to is
	// left for repair, once they take shards again.
	rests := map[string]bool{}
	for _, b := range s.backends {
		if _, r := s.uploadRest(b.Name()); r || s.health.refused(b.Name()) {
			rests[b.Name()] = true
		}
	}
	byKey := map[string][]cand{}
	rested := map[string]bool{}
	var order []string
	s.capMu.Lock()
	for _, b := range s.backends {
		key := p.domainKey(b.Domain())
		if exclude[key] {
			continue
		}
		if _, seen := byKey[key]; !seen {
			byKey[key] = nil
			order = append(order, key)
		}
		if rests[b.Name()] {
			rested[key] = true
			continue
		}
		avail := s.availableLocked(b.Name())
		if avail < size {
			continue
		}
		byKey[key] = append(byKey[key], cand{b: b, avail: avail})
	}
	s.capMu.Unlock()

	// Backends with no known limit weigh as much as the roomiest known one.
	maxKnown := int64(0)
	for _, cs := range byKey {
		for _, c := range cs {
			if c.avail != unlimited {
				maxKnown = max(maxKnown, c.avail)
			}
		}
	}
	weight := func(avail int64) float64 {
		if avail == unlimited {
			if maxKnown == 0 {
				return 1
			}
			return float64(maxKnown)
		}
		return float64(avail)
	}

	type ranked struct {
		g       domainGroup
		healthy bool
		score   float64
	}
	var rs []ranked
	for _, key := range order {
		cs := byKey[key]
		if len(cs) == 0 {
			if rested[key] {
				resting++
			} else {
				noSpace = true
			}
			continue
		}
		var w float64
		for i := range cs {
			cs[i].healthy = s.health.healthy(cs[i].b.Name())
			w += weight(cs[i].avail)
		}
		sort.SliceStable(cs, func(i, j int) bool {
			if cs[i].healthy != cs[j].healthy {
				return cs[i].healthy
			}
			return score(id, cs[i].b.Name(), weight(cs[i].avail)) > score(id, cs[j].b.Name(), weight(cs[j].avail))
		})
		r := ranked{g: domainGroup{key: key}, score: score(id, key, w)}
		for _, c := range cs {
			r.g.backends = append(r.g.backends, c.b)
			r.healthy = r.healthy || c.healthy
		}
		rs = append(rs, r)
	}
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].healthy != rs[j].healthy {
			return rs[i].healthy
		}
		return rs[i].score > rs[j].score
	})
	for _, r := range rs {
		groups = append(groups, r.g)
	}
	return groups, noSpace, resting
}

// countDomains reports how many distinct failure domains the backends form at
// p's spread granularity, and their keys.
func countDomains(p Profile, backends []backend.Backend) (int, []string) {
	seen := map[string]bool{}
	var keys []string
	for _, b := range backends {
		k := p.domainKey(b.Domain())
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return len(keys), keys
}

// usedDomains returns the failure-domain keys, at p's granularity, of the
// stored shards of pl other than skip.
func (s *Store) usedDomains(p Profile, pl Placement, skip int) map[string]bool {
	used := map[string]bool{}
	for i, l := range pl.Shards {
		if i == skip || l.Missing {
			continue
		}
		if b, ok := s.byName[l.BackendName]; ok {
			used[p.domainKey(b.Domain())] = true
		}
	}
	return used
}

// profileOf returns the profile a placement was written under, or, if that
// profile is no longer configured, one that keeps shards apart at the finest
// granularity -- always satisfiable for a block that was once placed.
func (s *Store) profileOf(pl Placement) Profile {
	if p, ok := s.profiles[pl.Profile]; ok {
		return p
	}
	return Profile{Name: pl.Profile, SpreadBy: SpreadAccount}
}
