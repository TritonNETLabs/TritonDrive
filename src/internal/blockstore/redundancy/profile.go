// Package redundancy implements Layer 1b: turning one block into several
// shards spread across backends, and putting it back together again.
//
// It implements blockstore.BlockStore over a set of backend.Backend values, so
// it composes with the cache above it and is transparent to everything higher.
//
// Four things live here, and only here:
//
//   - encoding: replication or Reed-Solomon, selected per Profile
//   - placement: which backend holds which shard, subject to failure domains,
//     recorded in a PlacementStore
//   - repair: detecting missing or corrupt shards and rebuilding them
//   - sweeping: reclaiming shards no placement refers to
//
// Repair is not optional. Without a worker that continuously verifies and
// rebuilds shards, redundancy is decoration: the first failure silently drops
// you to zero margin and nothing reports it. Run RunRepairWorker.
package redundancy

import (
	"fmt"
	"strings"
)

// Scheme selects how a block is made durable.
type Scheme string

const (
	// SchemeReplica stores Copies identical copies of the block. Cheap in CPU,
	// expensive in space. Implemented as its own path rather than as
	// Reed-Solomon with one data shard, so the fast case stays fast.
	SchemeReplica Scheme = "replica"

	// SchemeReedSolomon stores DataShards data shards plus ParityShards parity
	// shards, surviving the loss of any ParityShards of them.
	SchemeReedSolomon Scheme = "rs"
)

// SpreadBy is the failure-domain granularity placement must respect.
//
// A backend's domain is a slash-separated path from coarse to fine, such as
// "google/acct-personal". SpreadAccount treats every distinct domain as its
// own failure domain; SpreadProvider treats only the first segment as the
// domain, so two Google accounts count as one.
type SpreadBy string

const (
	SpreadAccount  SpreadBy = "account"
	SpreadProvider SpreadBy = "provider"
)

// MaxShards is the most shards one block can have; it is the limit of
// Reed-Solomon over GF(2^8).
const MaxShards = 256

// Profile is a named durability policy. Profiles are assigned per directory or
// per bucket and inherited downward, so a photo archive can sit on 8+2 while a
// working set sits on a three-way mirror, in one system.
//
// Making this a named policy rather than a global setting is what allows a
// file to be migrated between durability levels later by rewriting only its
// own blocks.
type Profile struct {
	// Name is how the profile is referenced from configuration and from
	// blockstore.WithProfile.
	Name string

	Scheme Scheme

	// Copies is used when Scheme is SchemeReplica.
	Copies int

	// DataShards and ParityShards are used when Scheme is SchemeReedSolomon.
	DataShards   int
	ParityShards int

	// MinWrite is how many shards must be durably stored before a write is
	// acknowledged. Setting it below the full shard count permits degraded
	// writes that repair later; setting it to the full count refuses to
	// acknowledge anything that is not fully redundant. Zero means the full
	// count. It can never be below the number of shards needed to read the
	// block back, or a write could be acknowledged and still be unreadable.
	MinWrite int

	// SpreadBy is the failure-domain granularity placement must respect.
	// Empty means SpreadAccount. A profile that cannot be satisfied at the
	// configured spread is rejected when the store is built, not when the
	// first write arrives.
	SpreadBy SpreadBy
}

// TotalShards is how many shards each block is stored as.
func (p Profile) TotalShards() int {
	if p.Scheme == SchemeReplica {
		return p.Copies
	}
	return p.DataShards + p.ParityShards
}

// RequiredShards is how many intact shards are needed to read a block back.
func (p Profile) RequiredShards() int {
	if p.Scheme == SchemeReplica {
		return 1
	}
	return p.DataShards
}

// WriteQuorum is MinWrite with the zero default resolved.
func (p Profile) WriteQuorum() int {
	if p.MinWrite == 0 {
		return p.TotalShards()
	}
	return p.MinWrite
}

func (p Profile) spread() SpreadBy {
	if p.SpreadBy == "" {
		return SpreadAccount
	}
	return p.SpreadBy
}

// domainKey maps a backend's domain to the failure domain this profile
// spreads across.
func (p Profile) domainKey(domain string) string {
	if p.spread() == SpreadProvider {
		first, _, _ := strings.Cut(domain, "/")
		return first
	}
	return domain
}

// Validate checks the profile on its own, without reference to backends.
func (p Profile) Validate() error {
	if p.Name == "" {
		return fmt.Errorf("profile has no name")
	}
	switch p.Scheme {
	case SchemeReplica:
		if p.Copies < 1 {
			return fmt.Errorf("profile %q: replica needs copies >= 1, got %d", p.Name, p.Copies)
		}
		if p.DataShards != 0 || p.ParityShards != 0 {
			return fmt.Errorf("profile %q: data/parity shards are for scheme %q, not %q", p.Name, SchemeReedSolomon, SchemeReplica)
		}
	case SchemeReedSolomon:
		if p.DataShards < 1 || p.ParityShards < 1 {
			return fmt.Errorf("profile %q: rs needs data >= 1 and parity >= 1, got %d+%d (use replica for no parity)", p.Name, p.DataShards, p.ParityShards)
		}
		if p.Copies != 0 {
			return fmt.Errorf("profile %q: copies is for scheme %q, not %q", p.Name, SchemeReplica, SchemeReedSolomon)
		}
	default:
		return fmt.Errorf("profile %q: unknown scheme %q (want %q or %q)", p.Name, p.Scheme, SchemeReplica, SchemeReedSolomon)
	}
	if p.TotalShards() > MaxShards {
		return fmt.Errorf("profile %q: %d shards exceeds the limit of %d", p.Name, p.TotalShards(), MaxShards)
	}
	if p.MinWrite != 0 && (p.MinWrite < p.RequiredShards() || p.MinWrite > p.TotalShards()) {
		return fmt.Errorf("profile %q: min_write %d must be between %d (shards needed to read) and %d (total shards)",
			p.Name, p.MinWrite, p.RequiredShards(), p.TotalShards())
	}
	switch p.SpreadBy {
	case "", SpreadAccount, SpreadProvider:
	case "region":
		return fmt.Errorf("profile %q: spread_by %q is not supported yet; use %q or %q", p.Name, p.SpreadBy, SpreadAccount, SpreadProvider)
	default:
		return fmt.Errorf("profile %q: unknown spread_by %q (want %q or %q)", p.Name, p.SpreadBy, SpreadAccount, SpreadProvider)
	}
	return nil
}
