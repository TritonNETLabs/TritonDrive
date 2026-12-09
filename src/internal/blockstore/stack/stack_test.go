package stack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

var ctx = context.Background()

var deepScrub = redundancy.ScrubOptions{Mode: redundancy.ScrubDeep}

// standard is the default durability profile used throughout: Reed-Solomon
// 2+1, any one shard can be lost, each shard in its own account.
var standard = redundancy.Profile{
	Name: "standard", Scheme: redundancy.SchemeReedSolomon,
	DataShards: 2, ParityShards: 1, SpreadBy: redundancy.SpreadAccount,
}

var mirror = redundancy.Profile{
	Name: "mirror", Scheme: redundancy.SchemeReplica, Copies: 3, SpreadBy: redundancy.SpreadAccount,
}

// env is one Layer 1 deployment on disk: a placement database, a cache
// directory and a set of mock providers that outlive any one Stack, the way
// real cloud accounts outlive the daemon.
type env struct {
	t         *testing.T
	dir       string
	providers []*memory.Backend
	cfg       Config
	stack     *Stack
}

func newEnv(t *testing.T, nProviders int, cacheOpts *cache.Options) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{t: t, dir: dir}
	for i := 0; i < nProviders; i++ {
		e.providers = append(e.providers, memory.New(
			[]string{"drive-a", "drive-b", "r2", "b2", "s3", "wasabi"}[i],
			[]string{"google/acct-a", "google/acct-b", "cloudflare", "backblaze", "aws", "wasabi"}[i]))
	}
	e.cfg = Config{
		PoolName:       "test-nas",
		Profiles:       []redundancy.Profile{standard, mirror},
		DefaultProfile: "standard",
		PlacementDB:    filepath.Join(dir, "placements.db"),
	}
	for _, p := range e.providers {
		e.cfg.Backends = append(e.cfg.Backends, backend.Config{Name: p.Name(), Provider: memory.Provider, Domain: p.Domain()})
	}
	if cacheOpts != nil {
		o := *cacheOpts
		o.Dir = filepath.Join(dir, "cache")
		e.cfg.Cache = &o
	}
	e.start()
	t.Cleanup(func() {
		if e.stack != nil {
			e.stack.Close()
		}
	})
	return e
}

// start creates the pool the first time and opens it afterwards.
func (e *env) start() {
	e.t.Helper()
	open := Open
	if _, err := os.Stat(e.cfg.PlacementDB); err != nil {
		open = Create
	}
	s, err := open(ctx, e.cfg, e.backends())
	if err != nil {
		e.t.Fatalf("start: %v", err)
	}
	e.stack = s
}

func (e *env) backends() []backend.Backend {
	bs := make([]backend.Backend, len(e.providers))
	for i, p := range e.providers {
		bs[i] = p
	}
	return bs
}

// stop closes the stack, if running.
func (e *env) stop() {
	if e.stack != nil {
		e.stack.Close()
		e.stack = nil
	}
}

// restart stops the daemon and starts it again over the same state.
func (e *env) restart() {
	e.t.Helper()
	if err := e.stack.Close(); err != nil {
		e.t.Fatalf("Close: %v", err)
	}
	e.stack = nil
	e.start()
}

// dropCache restarts with the cache directory deleted, so every read must be
// served by the providers.
func (e *env) dropCache() {
	e.t.Helper()
	e.stack.Close()
	e.stack = nil
	if e.cfg.Cache != nil {
		if err := os.RemoveAll(e.cfg.Cache.Dir); err != nil {
			e.t.Fatal(err)
		}
	}
	e.start()
}

func (e *env) provider(name string) *memory.Backend {
	for _, p := range e.providers {
		if p.Name() == name {
			return p
		}
	}
	e.t.Fatalf("no provider %q", name)
	return nil
}

type written struct {
	id   blockstore.BlockID
	data []byte
}

func (e *env) write(n, size int, seed uint64) []written {
	e.t.Helper()
	var out []written
	for i := 0; i < n; i++ {
		id, data := blockstoretest.NewBlock(seed+uint64(i), size)
		if err := e.stack.Put(ctx, id, data); err != nil {
			e.t.Fatalf("Put %d: %v", i, err)
		}
		out = append(out, written{id, data})
	}
	return out
}

func (e *env) verify(blocks []written) {
	e.t.Helper()
	for i, b := range blocks {
		got, err := e.stack.Get(ctx, b.id, 0, -1)
		if err != nil {
			e.t.Fatalf("block %d: Get: %v", i, err)
		}
		if !bytes.Equal(got, b.data) {
			e.t.Fatalf("block %d: not byte-identical", i)
		}
		mid := int64(len(b.data) / 3)
		part, err := e.stack.Get(ctx, b.id, mid, mid)
		if err != nil || !bytes.Equal(part, b.data[mid:2*mid]) {
			e.t.Fatalf("block %d: range read: %v", i, err)
		}
	}
}

// ---- Assembly ----------------------------------------------------------------

func TestOpenThroughProviderRegistry(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		Backends: []backend.Config{
			{Name: "a", Provider: memory.Provider, Domain: "google/acct-a"},
			{Name: "b", Provider: memory.Provider, Domain: "cloudflare"},
			{Name: "c", Provider: memory.Provider, Domain: "backblaze", Settings: map[string]string{"latency": "1ms"}},
		},
		Profiles:    []redundancy.Profile{standard},
		PlacementDB: filepath.Join(dir, "placements.db"),
		Cache:       &cache.Options{Dir: filepath.Join(dir, "cache"), MaxBytes: 1 << 20},
	}
	s, err := openNew(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.Backends) != 3 || s.Cache == nil || s.Redundancy == nil || s.PoolID == "" {
		t.Fatalf("stack = %+v", s)
	}
	id, data := blockstoretest.NewBlock(1, 5000)
	if err := s.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, id, 0, -1)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get: %v", err)
	}
}

// openNew opens cfg's backends through the registry and creates a pool.
func openNew(cfg Config) (*Stack, error) {
	bs, err := OpenBackends(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return Create(ctx, cfg, bs)
}

func TestOpenRejectsBadConfig(t *testing.T) {
	dir := t.TempDir()
	base := func() Config {
		return Config{
			Backends: []backend.Config{
				{Name: "a", Provider: memory.Provider, Domain: "p1"},
				{Name: "b", Provider: memory.Provider, Domain: "p2"},
				{Name: "c", Provider: memory.Provider, Domain: "p3"},
			},
			Profiles:    []redundancy.Profile{standard},
			PlacementDB: filepath.Join(dir, "p.db"),
		}
	}
	cases := map[string]struct {
		mod  func(*Config)
		want string
	}{
		"unknown provider": {func(c *Config) { c.Backends[0].Provider = "dropbox" }, `unknown provider "dropbox"`},
		"bad setting":      {func(c *Config) { c.Backends[0].Settings = map[string]string{"latency": "x"} }, "latency"},
		"no placement db":  {func(c *Config) { c.PlacementDB = "" }, "placement database"},
		"unsatisfiable":    {func(c *Config) { c.Backends = c.Backends[:2] }, "needs 3 failure domains"},
		"bad cache":        {func(c *Config) { c.Cache = &cache.Options{Dir: filepath.Join(dir, "c")} }, "max_bytes"},
	}
	for name, tt := range cases {
		cfg := base()
		tt.mod(&cfg)
		s, err := openNew(cfg)
		if err == nil {
			s.Close()
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tt.want)
		}
	}
}

// ---- Contract ------------------------------------------------------------------

func TestContractNoCache(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return newEnv(t, 4, nil).stack
	})
}

func TestContractWriteThroughCache(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return newEnv(t, 4, &cache.Options{MaxBytes: 8 << 20}).stack
	})
}

func TestContractWriteBackCache(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return newEnv(t, 4, &cache.Options{MaxBytes: 8 << 20, WritePolicy: cache.WriteBack}).stack
	})
}

// ---- The milestone -------------------------------------------------------------

// TestMilestoneDestroyABackend is the test the project's build order names as
// proof of the foundation: write data, destroy a backend, read it back
// byte-identical. It goes on to show the redundancy is restored, not just
// survived: with the dead backend removed from configuration, a scrub
// rebuilds its shards elsewhere, and the data then survives losing a second
// backend.
func TestMilestoneDestroyABackend(t *testing.T) {
	e := newEnv(t, 4, &cache.Options{MaxBytes: 64 << 20})
	blocks := e.write(40, 64<<10, 1)
	blocks = append(blocks, e.write(2, 4<<20, 1000)...) // two full-size 4 MiB blocks

	// Destroy one provider account: everything on it is gone and it no
	// longer answers.
	dead := e.provider("r2")
	if dead.Len() == 0 {
		t.Fatal("test setup: r2 held no shards")
	}
	dead.Wipe()
	dead.SetOffline(true)

	// Read everything back with an empty cache, so the providers serve it.
	e.dropCache()
	e.verify(blocks)

	// The account is not coming back: remove it from configuration and scrub.
	e.stack.Close()
	e.stack = nil
	var survivors []*memory.Backend
	for _, p := range e.providers {
		if p != dead {
			survivors = append(survivors, p)
		}
	}
	e.providers = survivors
	e.start()
	rep, err := e.stack.Redundancy.Scrub(ctx, deepScrub)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Lost) != 0 || len(rep.Degraded) != 0 || rep.Blocks != len(blocks) {
		t.Fatalf("scrub after losing r2: %+v", rep)
	}
	if rep.ShardsRebuilt == 0 {
		t.Fatal("scrub rebuilt nothing although r2's shards were lost")
	}

	// Full redundancy is back: losing a second account is survivable too.
	second := e.provider("drive-a")
	second.Wipe()
	second.SetOffline(true)
	e.dropCache()
	e.verify(blocks)
}

func TestMilestoneEveryProviderInTurn(t *testing.T) {
	// Lose each provider in turn, repairing in between: data must never be
	// lost, and every round must end fully redundant.
	e := newEnv(t, 4, nil)
	blocks := e.write(30, 20_000, 1)
	for round, p := range e.providers {
		p.Wipe()
		e.verify(blocks)
		rep, err := e.stack.Redundancy.Scrub(ctx, deepScrub)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Lost) != 0 || len(rep.Degraded) != 0 {
			t.Fatalf("round %d (%s): %+v", round, p.Name(), rep)
		}
		if again, _ := e.stack.Redundancy.Scrub(ctx, deepScrub); again.Healthy != len(blocks) {
			t.Fatalf("round %d: not fully redundant after repair: %+v", round, again)
		}
	}
	e.verify(blocks)
}

func TestMirrorProfileSurvivesTwoLosses(t *testing.T) {
	e := newEnv(t, 4, nil)
	var blocks []written
	for i := 0; i < 10; i++ {
		id, data := blockstoretest.NewBlock(uint64(i), 30_000)
		if err := e.stack.Put(blockstore.WithProfile(ctx, "mirror"), id, data); err != nil {
			t.Fatal(err)
		}
		blocks = append(blocks, written{id, data})
	}
	e.provider("drive-a").Wipe()
	e.provider("b2").SetOffline(true)
	e.verify(blocks) // every block had 3 copies on 4 accounts: at least one survives
}

func TestDataSurvivesRestart(t *testing.T) {
	e := newEnv(t, 4, &cache.Options{MaxBytes: 16 << 20})
	blocks := e.write(20, 50_000, 1)
	e.restart()
	e.verify(blocks)
	e.dropCache()
	e.verify(blocks)
}

// ---- Write-back through an outage ----------------------------------------------

func TestWriteBackRidesOutAnOutage(t *testing.T) {
	e := newEnv(t, 4, &cache.Options{
		MaxBytes: 32 << 20, WritePolicy: cache.WriteBack,
		FlushRetryBase: 5 * time.Millisecond, FlushRetryMax: 20 * time.Millisecond,
	})
	for _, p := range e.providers {
		p.SetOffline(true)
	}
	// Writes are acknowledged from local disk while every provider is down.
	blocks := e.write(15, 40_000, 1)
	e.verify(blocks)
	if st := e.stack.Cache.Stats(); st.DirtyBlocks != 15 {
		t.Fatalf("dirty blocks = %d, want 15", st.DirtyBlocks)
	}

	// The daemon restarts mid-outage; the journal carries the dirty blocks.
	e.restart()
	if st := e.stack.Cache.Stats(); st.DirtyBlocks != 15 || st.LostDirty != 0 {
		t.Fatalf("after restart: %+v", st)
	}

	// Providers return; the cache drains to them.
	for _, p := range e.providers {
		p.SetOffline(false)
	}
	flushCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := e.stack.Cache.Flush(flushCtx); err != nil {
		t.Fatal(err)
	}

	// Without the cache, every block comes from the providers.
	e.dropCache()
	e.verify(blocks)
}

// ---- Faults at every level -----------------------------------------------------

func TestCorruptionInCacheAndProviderTogether(t *testing.T) {
	e := newEnv(t, 4, &cache.Options{MaxBytes: 16 << 20})
	blocks := e.write(1, 60_000, 1)
	b := blocks[0]

	// Bit rot on local disk...
	path := filepath.Join(e.cfg.Cache.Dir, "blocks", b.id.String()[:2], b.id.String())
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[100] ^= 0xff
	os.WriteFile(path, raw, 0o600)
	// ...and at a provider.
	p, _ := e.stack.Redundancy.Placement(ctx, b.id)
	e.provider(p.Shards[0].BackendName).Corrupt(p.Shards[0].ObjectID)

	e.verify(blocks)
	if e.stack.Cache.Stats().CorruptDropped != 1 {
		t.Fatal("cache corruption not detected")
	}
	rs := e.stack.Redundancy.Stats()
	if rs.CorruptShards != 1 || rs.RepairQueueDepth != 1 {
		t.Fatalf("redundancy stats = %+v", rs)
	}
	if err := e.stack.Redundancy.DrainRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if rep, _ := e.stack.Redundancy.Scrub(ctx, deepScrub); rep.Healthy != 1 {
		t.Fatalf("not healthy after repair: %+v", rep)
	}
}

func TestRepairWorkerHealsDegradedWrites(t *testing.T) {
	e := newEnv(t, 3, nil)
	e.stack.Close()
	e.stack = nil
	tolerant := standard
	tolerant.MinWrite = 2
	e.cfg.Profiles = []redundancy.Profile{tolerant}
	e.cfg.DefaultProfile = ""
	e.start()

	down := e.providers[2]
	down.SetOffline(true)
	blocks := e.write(10, 10_000, 1)
	if st := e.stack.Redundancy.Stats(); st.DegradedWrites != 10 {
		t.Fatalf("DegradedWrites = %d, want 10", st.DegradedWrites)
	}

	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go e.stack.RunMaintenance(wctx, MaintenanceOptions{
		LightScrub:   20 * time.Millisecond,
		UsageRefresh: -1, Snapshot: -1, Drain: -1, DeepScrub: -1, Sweep: -1,
	})

	down.SetOffline(false)
	deadline := time.Now().Add(10 * time.Second)
	for {
		missing := 0
		for _, b := range blocks {
			p, _ := e.stack.Redundancy.Placement(ctx, b.id)
			missing += p.MissingShards()
		}
		if missing == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d shards still missing", missing)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Fully redundant: the other two providers can each be lost.
	e.providers[0].SetOffline(true)
	e.verify(blocks)
}

func TestSweepReclaimsAfterDeletesDuringOutage(t *testing.T) {
	e := newEnv(t, 4, &cache.Options{MaxBytes: 16 << 20})
	blocks := e.write(10, 8_000, 1)
	flaky := e.provider("b2")
	flaky.SetOffline(true)
	for _, b := range blocks {
		if err := e.stack.Delete(ctx, b.id); err != nil {
			t.Fatal(err)
		}
	}
	flaky.SetOffline(false)
	left := shardCount(flaky, e.stack.PoolID)
	rep, err := e.stack.Redundancy.Sweep(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Deleted != left {
		t.Fatalf("sweep deleted %d of %d orphans", rep.Deleted, left)
	}
	for _, p := range e.providers {
		if n := shardCount(p, e.stack.PoolID); n != 0 {
			t.Fatalf("%s still holds %d shards", p.Name(), n)
		}
	}
	for _, b := range blocks {
		if _, err := e.stack.Get(ctx, b.id, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("deleted block readable: %v", err)
		}
	}
}

// ---- Soak ----------------------------------------------------------------------

// TestSoakRandomOperationsAndFaults runs random writes, reads and deletes
// against a model, damaging one provider per round -- corrupting, removing or
// taking objects offline -- and scrubbing between rounds. At no point may a
// read return wrong bytes or fail for a block that should exist.
func TestSoakRandomOperationsAndFaults(t *testing.T) {
	rounds := 12
	if testing.Short() {
		rounds = 4
	}
	e := newEnv(t, 5, &cache.Options{MaxBytes: 400_000}) // small: constant eviction
	rng := rand.New(rand.NewPCG(42, 7))
	model := map[blockstore.BlockID][]byte{}
	var ids []blockstore.BlockID
	var deleted []blockstore.BlockID
	seed := uint64(0)

	check := func(when string) {
		t.Helper()
		for id, want := range model {
			got, err := e.stack.Get(ctx, id, 0, -1)
			if err != nil {
				t.Fatalf("%s: live block %s: %v", when, id, err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s: live block %s: wrong bytes", when, id)
			}
		}
		for _, id := range deleted {
			if _, ok := model[id]; ok {
				continue
			}
			if _, err := e.stack.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
				t.Fatalf("%s: deleted block %s: %v", when, id, err)
			}
		}
	}

	for round := 0; round < rounds; round++ {
		for op := 0; op < 40; op++ {
			switch r := rng.IntN(10); {
			case r < 5 || len(ids) == 0: // write a new block
				seed++
				id, data := blockstoretest.NewBlock(seed, 1+rng.IntN(30_000))
				if err := e.stack.Put(ctx, id, data); err != nil {
					t.Fatalf("round %d: Put: %v", round, err)
				}
				model[id] = data
				ids = append(ids, id)
			case r < 8: // read a live block, maybe a range
				id := ids[rng.IntN(len(ids))]
				want, live := model[id]
				if !live {
					continue
				}
				off := int64(rng.IntN(len(want)))
				n := int64(rng.IntN(len(want) - int(off) + 1))
				got, err := e.stack.Get(ctx, id, off, n)
				if err != nil || !bytes.Equal(got, want[off:off+n]) {
					t.Fatalf("round %d: Get(%d,%d): %v", round, off, n, err)
				}
			default: // delete
				id := ids[rng.IntN(len(ids))]
				if err := e.stack.Delete(ctx, id); err != nil {
					t.Fatalf("round %d: Delete: %v", round, err)
				}
				delete(model, id)
				deleted = append(deleted, id)
			}
		}

		// Damage one provider. Each block has at most one shard there, so
		// no block loses more than its one shard of parity.
		victim := e.providers[rng.IntN(len(e.providers))]
		switch rng.IntN(3) {
		case 0:
			for _, obj := range victim.Objects() {
				if rng.IntN(2) == 0 {
					victim.Corrupt(obj)
				}
			}
		case 1:
			for _, obj := range victim.Objects() {
				if rng.IntN(2) == 0 {
					victim.Remove(obj)
				}
			}
		case 2:
			victim.SetOffline(true)
		}
		e.dropCache() // force reads through the damaged providers
		check(fmt.Sprintf("after damaging %s in round %d", victim.Name(), round))

		victim.SetOffline(false)
		rep, err := e.stack.Redundancy.Scrub(ctx, deepScrub)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Lost) != 0 || len(rep.Degraded) != 0 {
			t.Fatalf("round %d scrub: %+v", round, rep)
		}
	}
	check("final")
	if _, err := e.stack.Redundancy.Sweep(ctx, 0); err != nil {
		t.Fatal(err)
	}
	check("after sweep")
}
