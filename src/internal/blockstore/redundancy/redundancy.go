package redundancy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/keylock"
)

// Options configures a Store.
type Options struct {
	// PoolID names the pool. Every object the store writes lives under
	// td/<PoolID>/, and it never touches anything outside that prefix.
	// Required; see ValidatePoolID.
	PoolID string

	// Backends are the provider accounts shards may be placed on. Names must
	// be unique; they are what placement records refer to.
	Backends []backend.Backend

	// Quotas caps the bytes the pool may store on a backend, by name. Use it
	// to bound spend on pay-per-byte providers, or to make an unlimited
	// account take part in rebalancing.
	Quotas map[string]int64

	// Draining names backends that take no new shards; Drain empties them.
	Draining []string

	// Profiles are the durability policies available to writers.
	Profiles []Profile

	// DefaultProfile is used for a Put whose context names no profile. It may
	// be empty when there is exactly one profile.
	DefaultProfile string

	// Placements persists placement records. Required.
	Placements PlacementStore

	// VerifyRangeReads makes every range read fetch and verify the whole
	// block. Off by default: a range read then fetches only the bytes it
	// needs and leaves integrity to Layer 2 (ADR-0007).
	VerifyRangeReads bool

	// RepairQueueSize bounds the queue of blocks waiting for repair. When it
	// is full new entries are dropped and counted; a scrub finds them again.
	// Default 4096.
	RepairQueueSize int

	// HealthCooldown is how long a backend that failed with a transient error
	// -- one that stopped answering among them (backend.ErrNoAnswer) -- is
	// tried after healthy ones; it doubles with each failure in a row, up to
	// 16 times (health, ADR-0041). Default 30s.
	HealthCooldown time.Duration

	// NeighbourWindow: a second piece of one pack read within this long
	// reads the whole pack, and GetWithNeighbours returns its other pieces
	// (ADR-0023). Default 30s; negative reads pieces alone, always.
	NeighbourWindow time.Duration

	// Limits are backends' daily transfer limits, by name (ADR-0037).
	Limits map[string]Limits

	// Traffic tells how much each backend moved today. Nil counts nothing:
	// no backend reaches a daily limit.
	Traffic Traffic

	// AutoRebalance names the backends automatic rebalancing may move
	// data to and from.
	AutoRebalance []string

	// Reserve is how much of an account the pool leaves free for its
	// owner, given the account's size as the provider reports it. Nil
	// leaves nothing; the daemon uses DefaultReserve.
	Reserve func(total int64) int64

	// RebalanceMinGain is the least room for data automatic rebalancing
	// must add to start, or 1% of the room the pool has if that is more.
	// Default 1 GiB.
	RebalanceMinGain int64

	// Now replaces time.Now, for tests.
	Now func() time.Time
}

// Store is Layer 1b. It implements blockstore.BlockStore.
type Store struct {
	poolID     string
	backends   []backend.Backend
	byName     map[string]backend.Backend
	profiles   map[string]Profile
	defaultPr  string
	placements PlacementStore
	records    recordState // the journal's records (ADR-0066)
	verifyAll  bool
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error // waits for d or ctx; tests replace it

	health *health
	locks  keylock.Map[blockstore.BlockID]

	neighbourWindow time.Duration
	recent          recentPacks

	capMu   sync.Mutex
	cap     capacityState
	reserve func(total int64) int64

	traffic Traffic
	restMu  sync.Mutex
	rest    restState

	minGain int64
	rebal   rebalancer

	repairMu      sync.Mutex
	repairPending map[blockstore.BlockID]bool
	repairQueue   chan blockstore.BlockID

	// lost are the placements recorded lost (lost.go).
	lostMu sync.Mutex
	lost   map[blockstore.BlockID]bool

	stats counters
}

var _ blockstore.BlockStore = (*Store)(nil)

// New validates the configuration and returns a Store. Every profile must be
// satisfiable by the backends at its spread granularity; one that is not is
// rejected here, with a message naming what it would need.
//
// It reads per-backend usage from the placement store, asks providers for
// their usage, and queues every degraded block for repair.
func New(ctx context.Context, opts Options) (*Store, error) {
	if err := ValidatePoolID(opts.PoolID); err != nil {
		return nil, fmt.Errorf("redundancy: %w", err)
	}
	if opts.Placements == nil {
		return nil, fmt.Errorf("redundancy: no placement store")
	}
	if len(opts.Backends) == 0 {
		return nil, fmt.Errorf("redundancy: no backends")
	}
	s := &Store{
		poolID:          opts.PoolID,
		backends:        opts.Backends,
		byName:          map[string]backend.Backend{},
		profiles:        map[string]Profile{},
		placements:      opts.Placements,
		verifyAll:       opts.VerifyRangeReads,
		now:             opts.Now,
		neighbourWindow: opts.NeighbourWindow,
		cap:             newCapacityState(),
		reserve:         opts.Reserve,
		traffic:         opts.Traffic,
		rest:            newRestState(),
		minGain:         opts.RebalanceMinGain,
		repairPending:   map[blockstore.BlockID]bool{},
	}
	s.rebal.check = make(chan struct{}, 1)
	if s.now == nil {
		s.now = time.Now
	}
	s.sleep = sleepCtx
	if s.minGain <= 0 {
		s.minGain = 1 << 30
	}
	if s.neighbourWindow == 0 {
		s.neighbourWindow = 30 * time.Second
	}
	for _, b := range opts.Backends {
		if b.Name() == "" {
			return nil, fmt.Errorf("redundancy: backend with empty name")
		}
		if _, dup := s.byName[b.Name()]; dup {
			return nil, fmt.Errorf("redundancy: backend name %q used twice", b.Name())
		}
		if err := backend.ValidateDomain(b.Domain()); err != nil {
			return nil, fmt.Errorf("redundancy: backend %q: %w", b.Name(), err)
		}
		s.byName[b.Name()] = b
	}
	for name, q := range opts.Quotas {
		if _, ok := s.byName[name]; !ok {
			return nil, fmt.Errorf("redundancy: quota for unknown backend %q", name)
		}
		if q < 0 {
			return nil, fmt.Errorf("redundancy: negative quota for backend %q", name)
		}
		s.cap.quota[name] = q
	}
	for _, name := range opts.Draining {
		if _, ok := s.byName[name]; !ok {
			return nil, fmt.Errorf("redundancy: draining unknown backend %q", name)
		}
		s.cap.draining[name] = true
	}
	for name, l := range opts.Limits {
		if err := s.SetLimits(name, l); err != nil {
			return nil, err
		}
	}
	for _, name := range opts.AutoRebalance {
		if err := s.SetAutoRebalance(name, true); err != nil {
			return nil, err
		}
	}

	if len(opts.Profiles) == 0 {
		return nil, fmt.Errorf("redundancy: no profiles")
	}
	for _, p := range opts.Profiles {
		if err := p.Validate(); err != nil {
			return nil, fmt.Errorf("redundancy: %w", err)
		}
		if _, dup := s.profiles[p.Name]; dup {
			return nil, fmt.Errorf("redundancy: profile %q defined twice", p.Name)
		}
		if n, keys := countDomains(p, opts.Backends); n < p.TotalShards() {
			return nil, fmt.Errorf("redundancy: profile %q needs %d failure domains at spread_by=%s, but the backends form %d (%s)",
				p.Name, p.TotalShards(), p.spread(), n, strings.Join(keys, ", "))
		}
		s.profiles[p.Name] = p
	}
	s.defaultPr = opts.DefaultProfile
	if s.defaultPr == "" {
		if len(opts.Profiles) != 1 {
			return nil, fmt.Errorf("redundancy: %d profiles and no default_profile", len(opts.Profiles))
		}
		s.defaultPr = opts.Profiles[0].Name
	}
	if _, ok := s.profiles[s.defaultPr]; !ok {
		return nil, fmt.Errorf("redundancy: default profile %q is not defined", s.defaultPr)
	}

	cooldown := opts.HealthCooldown
	if cooldown == 0 {
		cooldown = 30 * time.Second
	}
	s.health = newHealth(cooldown, s.now)

	qsize := opts.RepairQueueSize
	if qsize == 0 {
		qsize = 4096
	}
	s.repairQueue = make(chan blockstore.BlockID, qsize)

	sum, err := s.placements.Summary(ctx)
	if err != nil {
		return nil, fmt.Errorf("redundancy: read usage: %w", err)
	}
	for name, u := range sum.Backends {
		s.cap.used[name] = u.Bytes + u.FormerBytes
	}
	if err := s.loadLost(ctx); err != nil {
		return nil, fmt.Errorf("redundancy: read lost blocks: %w", err)
	}
	s.RefreshUsage(ctx) // best effort: unknown usage means unlimited until the next refresh
	if err := s.queueDegraded(ctx); err != nil {
		return nil, fmt.Errorf("redundancy: queue degraded blocks: %w", err)
	}
	return s, nil
}

// PoolID returns the pool's id.
func (s *Store) PoolID() string { return s.poolID }

// Backends returns the configured backends.
func (s *Store) Backends() []backend.Backend { return s.backends }

func (s *Store) queueDegraded(ctx context.Context) error {
	var after blockstore.BlockID
	for {
		ids, err := s.placements.ListDegraded(ctx, after, 256)
		if err != nil || len(ids) == 0 {
			return err
		}
		for _, id := range ids {
			s.enqueueRepair(id)
		}
		after = ids[len(ids)-1]
	}
}

func (s *Store) profileFor(ctx context.Context) (Profile, error) {
	name, ok := blockstore.ProfileFrom(ctx)
	if !ok {
		name = s.defaultPr
	}
	p, ok := s.profiles[name]
	if !ok {
		return Profile{}, fmt.Errorf("redundancy: unknown profile %q", name)
	}
	return p, nil
}

// Put implements blockstore.BlockStore.
//
// Shards are written in parallel, each to a different failure domain chosen
// by free space. A shard whose backend fails is retried on the next unused
// domain. The write is acknowledged once the profile's MinWrite shards are
// stored -- every shard, unless the profile says otherwise: a block is never
// stored with less protection because an account rests (ADR-0065). Shards
// that could not be stored are recorded as missing and the block is queued
// for repair. The placement record is written last, after the shards it
// points to, so a crash leaves at worst unreferenced shards for the sweeper
// -- never a record pointing at data that was not written.
//
// When too few failure domains have room, Put fails with ErrNoSpace; when
// too few take shards for another reason, with ErrUnavailable.
func (s *Store) Put(ctx context.Context, id blockstore.BlockID, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := blockstore.Verify(id, data); err != nil {
		return err
	}
	prof, err := s.profileFor(ctx)
	if err != nil {
		return err
	}

	unlock := s.locks.Lock(id)
	defer unlock()

	if _, _, err := s.placements.Locate(ctx, id); err == nil {
		return nil // content-addressed: already stored, maybe in a pack
	} else if !errors.Is(err, blockstore.ErrNotFound) {
		return fmt.Errorf("redundancy: put %s: %w", id, err)
	}
	p, err := s.store(ctx, prof, id, data, 0)
	if err != nil {
		return fmt.Errorf("redundancy: put %s: %w", id, err)
	}
	s.stats.puts.Add(1)
	if p.MissingShards() > 0 {
		s.stats.degradedWrites.Add(1)
		s.enqueueRepair(id)
	}
	return nil
}

// store encodes data under prof as generation gen, writes the shards, and
// saves the placement. On failure nothing it wrote is left referenced.
func (s *Store) store(ctx context.Context, prof Profile, id blockstore.BlockID, data []byte, gen int) (Placement, error) {
	return s.storeAs(ctx, prof, id, data, gen, s.placements.Put)
}

// storeAs is store with the placement saved by save: a pack's is saved
// together with its pieces.
func (s *Store) storeAs(ctx context.Context, prof Profile, id blockstore.BlockID, data []byte, gen int, save func(context.Context, Placement) error) (Placement, error) {
	k := prof.RequiredShards()
	cd, err := codecFor(prof.Scheme, k, prof.TotalShards()-k)
	if err != nil {
		return Placement{}, err
	}
	shards, err := cd.encode(data)
	if err != nil {
		return Placement{}, fmt.Errorf("encode: %w", err)
	}
	p := Placement{
		ID:           id,
		Size:         int64(len(data)),
		Profile:      prof.Name,
		Scheme:       prof.Scheme,
		DataShards:   k,
		ParityShards: prof.TotalShards() - k,
		ShardSize:    int64(len(shards[0])),
		Generation:   gen,
		CreatedAt:    s.now().UTC(),
	}
	// The profile's quorum, or the write fails: a block is never stored
	// with less protection than its profile's because an account rests,
	// refuses its credentials or does not answer (ADR-0065). A shard that an
	// account refused for rate, with no other to go to, waits for that rest
	// to end, within writeRateBudget of the write's start.
	quorum := prof.WriteQuorum()
	// And no change saved that its record cannot follow to the accounts
	// (ADR-0066): with too few taking uploads, the write fails here.
	if need := s.recordNeed(); need > quorum {
		if n := s.taking(prof); n < need {
			return Placement{}, fmt.Errorf("%w: the pool's records go to %d accounts, %d take uploads%s",
				blockstore.ErrUnavailable, need, n, s.restNote())
		}
	}
	began := s.now()
	var errs []error
	var noSpace bool
	for {
		errs, noSpace = s.writeShards(ctx, prof, &p, shards, quorum)
		if storedShards(p) >= quorum || ctx.Err() != nil {
			break
		}
		until, ok := s.refusingEnds(prof, p)
		if !ok || until.Sub(began) > writeRateBudget {
			break
		}
		if s.sleep(ctx, until.Sub(s.now())) != nil {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		s.discard(ctx, p)
		return Placement{}, err
	}
	if n := storedShards(p); n < quorum {
		s.discard(ctx, p)
		kind := blockstore.ErrUnavailable
		if noSpace {
			kind = blockstore.ErrNoSpace
		}
		return Placement{}, fmt.Errorf("%w: stored %d of %d shards, profile %q needs %d: %w",
			kind, n, len(shards), prof.Name, quorum, errors.Join(errs...))
	}
	if err := save(ctx, p); err != nil {
		s.discard(ctx, p)
		return Placement{}, fmt.Errorf("save placement: %w", err)
	}
	return p, nil
}

// storedShards is how many of p's shards are stored.
func storedShards(p Placement) int { return len(p.Shards) - p.MissingShards() }

// writeShards stores the shards of the block p describes that p does not
// hold yet -- every one, the first time -- each in a failure domain none of
// its other shards uses, and records where in p.Shards: Missing where every
// attempt failed. It returns why each missing shard is, and whether lack of
// room kept one from being placed. A shard refused for rate by the last
// domain it tried, with no spare left, stays missing: its account rests
// from the refusal on (ADR-0041). When too few failure domains take shards
// for p to reach quorum, it uploads nothing: a write bound to fail spends
// no account's daily limit (ADR-0065).
func (s *Store) writeShards(ctx context.Context, prof Profile, p *Placement, shards [][]byte, quorum int) ([]error, bool) {
	if p.Shards == nil {
		p.Shards = make([]ShardLocation, len(shards))
		for i := range shards {
			p.Shards[i] = ShardLocation{Index: i, ObjectID: s.objectName(nameOf(*p, i)), Checksum: sha256.Sum256(shards[i]), Missing: true}
		}
	}
	var todo []int
	for i, l := range p.Shards {
		if l.Missing {
			todo = append(todo, i)
		}
	}
	errs := make([]error, len(shards))
	groups, noSpace, rests := s.candidateGroups(prof, p.ID, p.ShardSize, s.usedDomains(prof, *p, -1))
	assigned, spares := groups, []domainGroup(nil)
	if len(groups) >= len(todo) {
		assigned, spares = groups[:len(todo)], groups[len(todo):]
	} else {
		// The shards left over have no failure domain: for lack of room,
		// unless rests and refused credentials explain them.
		short := len(todo) - len(groups)
		noSpace = noSpace || short > rests
		kind := blockstore.ErrUnavailable
		if noSpace {
			kind = blockstore.ErrNoSpace
		}
		note := s.restNote()
		for _, i := range todo[len(groups):] {
			errs[i] = fmt.Errorf("shard %d: %w: no account can take it%s", i, kind, note)
		}
		if storedShards(*p)+len(groups) < quorum {
			return errs, noSpace
		}
	}
	var spareMu sync.Mutex
	nextSpare := func() (domainGroup, bool) {
		spareMu.Lock()
		defer spareMu.Unlock()
		if len(spares) == 0 {
			return domainGroup{}, false
		}
		g := spares[0]
		spares = spares[1:]
		return g, true
	}

	locs := p.Shards
	var wg sync.WaitGroup
	for j, i := range todo[:len(assigned)] {
		wg.Add(1)
		go func(i int, g domainGroup) {
			defer wg.Done()
			for {
				for _, b := range g.backends {
					err := b.Put(ctx, locs[i].ObjectID, shards[i])
					s.uploaded(b.Name(), err)
					if err == nil {
						locs[i].BackendName = b.Name()
						locs[i].Missing = false
						errs[i] = nil
						s.addUsed(b.Name(), p.ShardSize)
						return
					}
					if errors.Is(err, backend.ErrCapacity) {
						s.markFull(b.Name())
					}
					errs[i] = fmt.Errorf("shard %d on %s: %w", i, b.Name(), err)
					if ctx.Err() != nil {
						return
					}
				}
				var ok bool
				if g, ok = nextSpare(); !ok {
					return
				}
			}
		}(i, assigned[j])
	}
	wg.Wait()
	return errs, noSpace
}

// refusingEnds is when the first backend resting for refusing uploads for
// rate (ADR-0041), in a failure domain p's stored shards leave free and with
// room for a shard, takes shards again.
func (s *Store) refusingEnds(prof Profile, p Placement) (time.Time, bool) {
	used := s.usedDomains(prof, p, -1)
	var first time.Time
	for _, b := range s.backends {
		name := b.Name()
		if used[prof.domainKey(b.Domain())] || s.health.refused(name) || s.available(name) < p.ShardSize {
			continue
		}
		if r, ok := s.uploadRest(name); ok && r.Reason == RestRefusing && (first.IsZero() || r.Until.Before(first)) {
			first = r.Until
		}
	}
	return first, !first.IsZero()
}

// restNote says, for an error, which backends take no shards for now and
// why: "; drive-2 rests until 2026-12-15T00:00:00Z (daily-limit)".
func (s *Store) restNote() string {
	var b strings.Builder
	for _, be := range s.backends {
		name := be.Name()
		if r, ok := s.uploadRest(name); ok {
			fmt.Fprintf(&b, "; %s rests until %s (%s)", name, r.Until.UTC().Format(time.RFC3339), r.Reason)
		} else if s.health.refused(name) {
			fmt.Fprintf(&b, "; %s refuses its credentials", name)
		}
	}
	return b.String()
}

// discard removes shards written for a placement that is not going to be
// saved. Failures are left for the sweeper.
func (s *Store) discard(ctx context.Context, p Placement) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for _, l := range p.Shards {
		if l.Missing {
			continue
		}
		s.addUsed(l.BackendName, -p.ShardSize)
		if b, ok := s.byName[l.BackendName]; ok {
			if err := b.Delete(ctx, l.ObjectID); err != nil {
				s.stats.orphanedShards.Add(1)
			}
		}
	}
}

// deleteShards deletes the stored shards of a placement that is no longer
// referenced. Failures are left for the sweeper.
func (s *Store) deleteShards(ctx context.Context, p Placement) {
	for _, l := range p.Shards {
		if l.Missing {
			continue
		}
		s.addUsed(l.BackendName, -p.ShardSize)
		b, ok := s.byName[l.BackendName]
		if !ok {
			s.stats.orphanedShards.Add(1)
			continue
		}
		err := b.Delete(ctx, l.ObjectID)
		s.health.observe(b.Name(), err)
		if err != nil {
			s.stats.orphanedShards.Add(1)
		}
	}
}

// Delete implements blockstore.BlockStore.
//
// The placement record goes first: from that moment the block is gone. Shard
// deletions that then fail leave unreferenced objects, which the sweeper
// reclaims; they are ciphertext, so leaving them briefly costs space, not
// confidentiality.
//
// Delete is unconditional. Deciding that no one references a block any more
// is Layer 3's job (ADR-0009).
//
// Deleting a piece of a pack removes its record; its bytes stay in the pack
// until compaction rewrites the pack, or the pack, emptied, is retired and
// deleted after its grace (ADR-0022). A pack itself is never deleted this
// way.
func (s *Store) Delete(ctx context.Context, id blockstore.BlockID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock := s.locks.Lock(id)
	defer unlock()

	p, pc, err := s.placements.Locate(ctx, id)
	if errors.Is(err, blockstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("redundancy: delete %s: %w", id, err)
	}
	if pc != nil {
		if err := s.placements.DeletePiece(ctx, id, s.now().UTC()); err != nil {
			return fmt.Errorf("redundancy: delete %s: %w", id, err)
		}
		s.stats.deletes.Add(1)
		return nil
	}
	if p.Pack {
		return fmt.Errorf("redundancy: delete %s: it is a pack; its pieces are deleted one by one", id)
	}
	if err := s.placements.Delete(ctx, id); err != nil {
		return fmt.Errorf("redundancy: delete %s: %w", id, err)
	}
	s.forgetLost(id)
	s.stats.deletes.Add(1)
	s.deleteShards(ctx, p)
	return nil
}

// Stat implements blockstore.BlockStore. It answers from the placement record
// without touching any backend.
func (s *Store) Stat(ctx context.Context, id blockstore.BlockID) (blockstore.Info, error) {
	if err := ctx.Err(); err != nil {
		return blockstore.Info{}, err
	}
	p, pc, err := s.placements.Locate(ctx, id)
	if err != nil {
		return blockstore.Info{}, fmt.Errorf("redundancy: stat %s: %w", id, err)
	}
	if pc != nil {
		return blockstore.Info{ID: id, Size: pc.Size}, nil
	}
	return blockstore.Info{ID: id, Size: p.Size}, nil
}

// Placement returns the placement record of id, for tools and tests.
func (s *Store) Placement(ctx context.Context, id blockstore.BlockID) (Placement, error) {
	return s.placements.Get(ctx, id)
}

// ListBlocks returns up to limit block ids greater than after, in ascending
// order: the blocks stored for the layers above, pieces of packs included,
// packs themselves not. Layer 3 uses it to reconcile after an import
// (ADR-0009).
func (s *Store) ListBlocks(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.placements.ListVisible(ctx, after, limit)
}

// ---- Stats -----------------------------------------------------------------

type counters struct {
	puts, gets, deletes atomic.Uint64
	degradedWrites      atomic.Uint64
	reconstructedReads  atomic.Uint64
	throttledReads      atomic.Uint64
	corruptShards       atomic.Uint64
	shardsRebuilt       atomic.Uint64
	shardsMoved         atomic.Uint64
	repairsDropped      atomic.Uint64
	unrecoverable       atomic.Uint64
	orphanedShards      atomic.Uint64
	sweptShards         atomic.Uint64
	packsWritten        atomic.Uint64
	piecesPacked        atomic.Uint64
	piecesMoved         atomic.Uint64
	packsPurged         atomic.Uint64
	blocksMigrated      atomic.Uint64
	formerPurged        atomic.Uint64
	packsReadWhole      atomic.Uint64
	packReadsShared     atomic.Uint64
	piecesRescued       atomic.Uint64
}

// Stats is a snapshot of the counters that reveal silent degradation. They
// are what observability exports: a system that has quietly lost its
// redundancy margin looks completely healthy from the outside.
type Stats struct {
	Puts, Gets, Deletes uint64

	// DegradedWrites counts writes acknowledged with fewer than all shards.
	DegradedWrites uint64

	// ReconstructedReads counts whole-block reads that could not use the
	// first shards they tried and fell back to other replicas or parity.
	ReconstructedReads uint64

	// ThrottledReads counts whole-block reads that waited for accounts
	// refusing their shards for rate (ADR-0041).
	ThrottledReads uint64

	// CorruptShards counts shards that failed checksum verification.
	CorruptShards uint64

	// ShardsRebuilt counts shards repair wrote back.
	ShardsRebuilt uint64

	// ShardsMoved counts shards moved by drain and rebalance.
	ShardsMoved uint64

	// RepairQueueDepth is how many blocks are waiting for repair.
	RepairQueueDepth int

	// RepairsDropped counts repairs not queued because the queue was full.
	RepairsDropped uint64

	// Unrecoverable counts repair attempts that found too few intact shards
	// left to rebuild a block.
	Unrecoverable uint64

	// OrphanedShards counts shards left on a backend after a failed delete.
	// The sweeper reclaims them.
	OrphanedShards uint64

	// SweptShards counts unreferenced shards the sweeper deleted.
	SweptShards uint64

	// Packs of small blocks (ADR-0022): packs written by PutPacked, by
	// compaction and by rescues, pieces packed, pieces moved by compaction
	// and rescues, and retired packs deleted.
	PacksWritten, PiecesPacked, PiecesMoved, PacksPurged uint64

	// BlocksMigrated counts blocks re-encoded under another profile, and
	// FormerPurged the former shards deleted after the grace (ADR-0052).
	BlocksMigrated, FormerPurged uint64

	// PacksReadWhole counts packs read whole to hand their pieces to the
	// cache (ADR-0023).
	PacksReadWhole uint64

	// PackReadsShared counts misses that took their piece from a whole read
	// of its pack another miss had started.
	PackReadsShared uint64

	// PiecesRescued counts pieces of lost packs, intact in the data shards
	// left, moved into new packs (ADR-0063).
	PiecesRescued uint64
}

// Stats returns a snapshot of the counters.
func (s *Store) Stats() Stats {
	s.repairMu.Lock()
	depth := len(s.repairPending)
	s.repairMu.Unlock()
	return Stats{
		Puts:               s.stats.puts.Load(),
		Gets:               s.stats.gets.Load(),
		Deletes:            s.stats.deletes.Load(),
		DegradedWrites:     s.stats.degradedWrites.Load(),
		ReconstructedReads: s.stats.reconstructedReads.Load(),
		ThrottledReads:     s.stats.throttledReads.Load(),
		CorruptShards:      s.stats.corruptShards.Load(),
		ShardsRebuilt:      s.stats.shardsRebuilt.Load(),
		ShardsMoved:        s.stats.shardsMoved.Load(),
		RepairQueueDepth:   depth,
		RepairsDropped:     s.stats.repairsDropped.Load(),
		Unrecoverable:      s.stats.unrecoverable.Load(),
		OrphanedShards:     s.stats.orphanedShards.Load(),
		SweptShards:        s.stats.sweptShards.Load(),
		PacksWritten:       s.stats.packsWritten.Load(),
		PiecesPacked:       s.stats.piecesPacked.Load(),
		PiecesMoved:        s.stats.piecesMoved.Load(),
		PacksPurged:        s.stats.packsPurged.Load(),
		BlocksMigrated:     s.stats.blocksMigrated.Load(),
		FormerPurged:       s.stats.formerPurged.Load(),
		PacksReadWhole:     s.stats.packsReadWhole.Load(),
		PackReadsShared:    s.stats.packReadsShared.Load(),
		PiecesRescued:      s.stats.piecesRescued.Load(),
	}
}
