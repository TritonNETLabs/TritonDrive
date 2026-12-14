package redundancy

import (
	"context"
	"sort"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Status is the pool's state at a glance (R11), answered from the placement
// database and in-memory state without touching any provider.
type Status struct {
	PoolID         string
	Blocks         int64
	LogicalBytes   int64
	DegradedBlocks int64 // blocks with at least one missing shard
	// LostBlocks are blocks too few of whose shards are left to rebuild
	// them (ADR-0040): their files cannot be read.
	LostBlocks int64

	Backends []BackendStatus
	Profiles []ProfileStatus

	// Packs of small blocks (ADR-0022): how many, their bytes, and the
	// pieces live in them. PackBytes - PieceBytes is space held by deleted
	// pieces until compaction or purging gives it back.
	Packs, PackBytes, RetiredPacks int64
	Pieces, PieceBytes             int64

	// FormerShards and FormerBytes are shards kept from blocks' encodings
	// before a profile change, until the grace has passed (ADR-0052).
	FormerShards, FormerBytes int64

	RepairQueueDepth int
	// Balance is how data is spread and what rebalancing would gain;
	// Rebalance the current or last rebalancing run (ADR-0037).
	Balance        Balance
	Rebalance      RebalanceState
	LastLightScrub *ScrubRecord
	LastDeepScrub  *ScrubRecord
	Counters       Stats
}

// BackendStatus is one provider account in the pool.
type BackendStatus struct {
	Name, Domain string

	// Healthy is false for a backend that failed with a transient error
	// within the health cool-down, or whose credentials were refused;
	// Problem then says which, since when and why (ADR-0041).
	Healthy  bool
	Problem  *Problem
	Draining bool
	// Full means the provider refused a write for lack of space since the
	// last usage refresh.
	Full bool

	// Shards and Bytes are what the pool stores there.
	Shards int64
	Bytes  int64

	// Available is the room left for new shards; -1 when no limit is known.
	Available int64
	// ProviderTotal and ProviderUsed are the provider's own report (0 when
	// it does not report), ProviderBin the part of ProviderUsed in its
	// recycle bin; Quota is the operator's limit (0 when none); Reserve
	// what the pool leaves free for the account's owner.
	ProviderTotal, ProviderUsed, ProviderBin, Quota, Reserve int64
	// Limits are its daily transfer limits; Up and Down what it moved
	// today (UTC), UpkeepUp and UpkeepDown the part that was upkeep.
	Limits                         Limits
	Up, Down, UpkeepUp, UpkeepDown int64
	// Rest is set while it takes no new shards for its daily upload
	// limit or refusals; DownloadResting while it is read last for its
	// daily download limit.
	Rest            *Rest
	DownloadResting bool
	// AutoRebalance: automatic rebalancing may move data to and from it.
	AutoRebalance bool
	// UploadsAtOnce is how many uploads it takes at once now, a limit that
	// adjusts itself to its refusals (ADR-0069); 0 when it has none.
	UploadsAtOnce int
	// UploadsPerSecond is how many uploads a second it is held to, once it
	// has refused some for rate (ADR-0070); 0 while it is not.
	UploadsPerSecond float64
}

// ProfileStatus is one durability profile.
type ProfileStatus struct {
	Name         string
	Scheme       Scheme
	Data, Parity int
	Blocks       int64
	Bytes        int64
	// FreeData is how many more bytes of data the profile can store; -1
	// when no limit is known.
	FreeData int64
	// WriteQuorum is how many failure domains a write needs -- for its
	// shards, or for the pool's records if they need more (ADR-0066) --
	// Taking how many take new shards now. While Taking is less, writes
	// under the profile fail (ADR-0065).
	WriteQuorum, Taking int
}

// taking counts the failure domains, at p's granularity, with a backend
// that takes new shards now: not resting, refusing its credentials,
// failing, draining or full.
func (s *Store) taking(p Profile) int {
	keys := map[string]bool{}
	for _, b := range s.backends {
		name := b.Name()
		if _, r := s.uploadRest(name); r || s.health.problem(name) != nil || s.available(name) == 0 {
			continue
		}
		keys[p.domainKey(b.Domain())] = true
	}
	return len(keys)
}

// Status reports the pool's state.
func (s *Store) Status(ctx context.Context) (Status, error) {
	sum, err := s.placements.Summary(ctx)
	if err != nil {
		return Status{}, err
	}
	st := Status{
		PoolID: s.poolID, Blocks: sum.Blocks, LogicalBytes: sum.LogicalBytes,
		DegradedBlocks: sum.DegradedBlocks, LostBlocks: sum.LostBlocks, Counters: s.Stats(),
		Packs: sum.Packs, PackBytes: sum.PackBytes, RetiredPacks: sum.RetiredPacks,
		Pieces: sum.Pieces, PieceBytes: sum.PieceBytes,
		FormerShards: sum.FormerShards, FormerBytes: sum.FormerBytes,
	}
	st.RepairQueueDepth = st.Counters.RepairQueueDepth
	if st.LastLightScrub, err = s.LastScrub(ctx, ScrubLight); err != nil {
		return Status{}, err
	}
	if st.LastDeepScrub, err = s.LastScrub(ctx, ScrubDeep); err != nil {
		return Status{}, err
	}

	for _, b := range s.backends {
		name := b.Name()
		s.capMu.Lock()
		bs := BackendStatus{
			Name: name, Domain: b.Domain(),
			Draining:      s.cap.draining[name],
			Full:          s.cap.full[name],
			Available:     s.availableLocked(name),
			ProviderTotal: s.cap.usage[name].Total,
			ProviderUsed:  s.cap.usage[name].Used,
			ProviderBin:   s.cap.usage[name].Bin,
			Quota:         s.cap.quota[name],
			Reserve:       s.reserveOf(s.cap.usage[name].Total),
		}
		s.capMu.Unlock()
		bs.Limits, bs.AutoRebalance = s.limitsOf(name), s.autoRebalance(name)
		bs.Up, bs.Down, bs.UpkeepUp, bs.UpkeepDown = s.today(name)
		if r, resting := s.uploadRest(name); resting {
			bs.Rest = &r
		}
		bs.DownloadResting = s.downloadResting(name)
		bs.UploadsAtOnce, _ = backend.UploadsAtOnce(b)
		bs.UploadsPerSecond, _ = backend.UploadPace(b)
		if bs.Available == unlimited {
			bs.Available = -1
		}
		bs.Healthy, bs.Problem = s.health.healthy(name), s.health.problem(name)
		bs.Shards, bs.Bytes = sum.Backends[name].Shards, sum.Backends[name].Bytes+sum.Backends[name].FormerBytes
		st.Backends = append(st.Backends, bs)
	}

	for _, p := range s.profiles {
		st.Profiles = append(st.Profiles, ProfileStatus{
			Name: p.Name, Scheme: p.Scheme,
			Data: p.RequiredShards(), Parity: p.TotalShards() - p.RequiredShards(),
			Blocks: sum.Profiles[p.Name].Blocks, Bytes: sum.Profiles[p.Name].Bytes,
			FreeData: s.freeSpace(p), WriteQuorum: max(p.WriteQuorum(), s.recordNeed()), Taking: s.taking(p),
		})
	}
	sort.Slice(st.Profiles, func(i, j int) bool { return st.Profiles[i].Name < st.Profiles[j].Name })
	st.Balance, st.Rebalance = s.balance(sum), s.RebalanceState()
	return st, nil
}
