package redundancy

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

// ---- Contract --------------------------------------------------------------

func TestContractReplica(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return newFixture(t, mems(3), []Profile{replica3}).store
	})
}

func TestContractReedSolomon21(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return newFixture(t, mems(3), []Profile{rs21}).store
	})
}

func TestContractReedSolomon42SQLite(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return newFixture(t, mems(6), []Profile{rs42}, withPlacements(sqlitePlacements(t))).store
	})
}

func TestContractVerifyRangeReads(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return newFixture(t, mems(5), []Profile{rs42.withName("v", 3, 2)}, withVerifyRanges()).store
	})
}

func (p Profile) withName(name string, data, parity int) Profile {
	p.Name, p.DataShards, p.ParityShards = name, data, parity
	return p
}

// ---- Configuration ---------------------------------------------------------

func TestNewRejectsBadConfiguration(t *testing.T) {
	three := asBackends(mems(3))
	dupName := []backend.Backend{memory.New("x", "p0"), memory.New("x", "p1")}
	badDomain := []backend.Backend{memory.New("x", "a//b")}
	sameAccount := []backend.Backend{
		memory.New("g1", "google/a"), memory.New("g2", "google/b"), memory.New("cf", "cloudflare"),
	}
	cases := map[string]struct {
		opts Options
		want string
	}{
		"no placements":   {Options{Backends: three, Profiles: []Profile{rs21}}, "no placement store"},
		"no backends":     {Options{Profiles: []Profile{rs21}, Placements: NewMemoryPlacements()}, "no backends"},
		"duplicate name":  {Options{Backends: dupName, Profiles: []Profile{replica3.withCopies(1)}, Placements: NewMemoryPlacements()}, "used twice"},
		"bad domain":      {Options{Backends: badDomain, Profiles: []Profile{replica3.withCopies(1)}, Placements: NewMemoryPlacements()}, "empty segment"},
		"no profiles":     {Options{Backends: three, Placements: NewMemoryPlacements()}, "no profiles"},
		"invalid profile": {Options{Backends: three, Profiles: []Profile{{Name: "x", Scheme: "raid"}}, Placements: NewMemoryPlacements()}, "unknown scheme"},
		"duplicate prof":  {Options{Backends: three, Profiles: []Profile{rs21, rs21}, Placements: NewMemoryPlacements()}, "defined twice"},
		"no default":      {Options{Backends: three, Profiles: []Profile{rs21, replica3}, Placements: NewMemoryPlacements()}, "no default_profile"},
		"unknown default": {Options{Backends: three, Profiles: []Profile{rs21}, DefaultProfile: "nope", Placements: NewMemoryPlacements()}, "not defined"},
		"too few domains": {Options{Backends: three, Profiles: []Profile{rs42}, Placements: NewMemoryPlacements()}, `profile "archive" needs 6 failure domains`},
		"spread provider": {Options{Backends: sameAccount, Profiles: []Profile{{Name: "p", Scheme: SchemeReplica, Copies: 3, SpreadBy: SpreadProvider}}, Placements: NewMemoryPlacements()}, "form 2 (cloudflare, google)"},
	}
	cases["bad pool id"] = struct {
		opts Options
		want string
	}{Options{PoolID: "Pool!", Backends: three, Profiles: []Profile{rs21}, Placements: NewMemoryPlacements()}, "pool id"}
	cases["quota for unknown"] = struct {
		opts Options
		want string
	}{Options{Backends: three, Profiles: []Profile{rs21}, Placements: NewMemoryPlacements(), Quotas: map[string]int64{"nope": 1}}, "quota for unknown backend"}
	cases["negative quota"] = struct {
		opts Options
		want string
	}{Options{Backends: three, Profiles: []Profile{rs21}, Placements: NewMemoryPlacements(), Quotas: map[string]int64{"b0": -1}}, "negative quota"}
	cases["draining unknown"] = struct {
		opts Options
		want string
	}{Options{Backends: three, Profiles: []Profile{rs21}, Placements: NewMemoryPlacements(), Draining: []string{"nope"}}, "draining unknown"}
	for name, tt := range cases {
		if tt.opts.PoolID == "" {
			tt.opts.PoolID = testPool
		}
		_, err := New(ctx, tt.opts)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tt.want)
		}
	}

	// The same three backends satisfy the profile at account granularity.
	if _, err := New(ctx, Options{PoolID: testPool, Backends: sameAccount, Placements: NewMemoryPlacements(),
		Profiles: []Profile{{Name: "p", Scheme: SchemeReplica, Copies: 3, SpreadBy: SpreadAccount}}}); err != nil {
		t.Fatalf("account spread over 3 accounts: %v", err)
	}
}

func (p Profile) withCopies(n int) Profile {
	p.Copies = n
	return p
}

// ---- Write path ------------------------------------------------------------

func TestPutSpreadsShardsAcrossDomains(t *testing.T) {
	f := newFixture(t, mems(6), []Profile{rs42})
	for i := 0; i < 20; i++ {
		id, _ := f.put(uint64(i), 5000+i)
		p := f.placement(id)
		if p.TotalShards() != 6 || p.MissingShards() != 0 || p.DataShards != 4 || p.ParityShards != 2 {
			t.Fatalf("placement %+v", p)
		}
		f.assertSpread(id, rs42)
	}
}

func TestPutSpreadByProvider(t *testing.T) {
	// Three Google accounts and two other providers: a provider-spread
	// mirror must never put two copies on Google.
	ms := []*memory.Backend{
		memory.New("g1", "google/a"), memory.New("g2", "google/b"), memory.New("g3", "google/c"),
		memory.New("cf", "cloudflare"), memory.New("bb", "backblaze"),
	}
	prof := Profile{Name: "mirror", Scheme: SchemeReplica, Copies: 3, SpreadBy: SpreadProvider}
	f := newFixture(t, ms, []Profile{prof})
	for i := 0; i < 30; i++ {
		id, _ := f.put(uint64(i), 100)
		f.assertSpread(id, prof)
	}
}

func TestPutBalancesLoad(t *testing.T) {
	f := newFixture(t, mems(6), []Profile{rs21})
	for i := 0; i < 300; i++ {
		f.put(uint64(i), 64)
	}
	// 900 shards over 6 backends: rendezvous hashing should keep each near 150.
	for _, m := range f.mems {
		if n := m.Len(); n < 100 || n > 200 {
			t.Errorf("%s holds %d shards; expected roughly 150", m.Name(), n)
		}
	}
}

func TestPutProfileFromContext(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21, replica3}, withDefault("standard"))

	id1, data1 := blockstoretest.NewBlock(1, 1000)
	if err := f.store.Put(blockstore.WithProfile(ctx, "mirror"), id1, data1); err != nil {
		t.Fatal(err)
	}
	if p := f.placement(id1); p.Scheme != SchemeReplica || p.Profile != "mirror" || p.ShardSize != 1000 {
		t.Fatalf("mirror placement = %+v", p)
	}

	id2, _ := f.put(2, 1000)
	if p := f.placement(id2); p.Scheme != SchemeReedSolomon || p.Profile != "standard" || p.ShardSize != 500 {
		t.Fatalf("default placement = %+v", p)
	}

	id3, data3 := blockstoretest.NewBlock(3, 10)
	if err := f.store.Put(blockstore.WithProfile(ctx, "nope"), id3, data3); err == nil || !strings.Contains(err.Error(), "unknown profile") {
		t.Fatalf("unknown profile: %v", err)
	}

	// An existing block keeps the profile it was first written with.
	if err := f.store.Put(blockstore.WithProfile(ctx, "mirror"), id2, mustGet(t, f.store, id2)); err != nil {
		t.Fatal(err)
	}
	if f.placement(id2).Profile != "standard" {
		t.Fatal("re-Put changed an existing block's profile")
	}
}

func mustGet(t *testing.T, s blockstore.BlockStore, id blockstore.BlockID) []byte {
	t.Helper()
	data, err := s.Get(ctx, id, 0, -1)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return data
}

func TestPutIsDeduplicated(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, data := f.put(1, 4000)
	f.resetStats()
	if err := f.store.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	for _, m := range f.mems {
		if m.Calls(memory.OpPut) != 0 {
			t.Fatalf("re-Put of an existing block wrote to %s", m.Name())
		}
	}
}

func TestPutRetriesOnSpareDomain(t *testing.T) {
	f := newFixture(t, mems(5), []Profile{rs21})
	f.mems[0].SetOffline(true)
	f.mems[3].SetOffline(true)
	for i := 0; i < 10; i++ {
		id, data := f.put(uint64(i), 3000)
		p := f.placement(id)
		if p.MissingShards() != 0 {
			t.Fatalf("block %d: %d shards missing with spare domains available", i, p.MissingShards())
		}
		for _, l := range p.Shards {
			if l.BackendName == "b0" || l.BackendName == "b3" {
				t.Fatalf("shard recorded on offline backend %s", l.BackendName)
			}
		}
		f.assertSpread(id, rs21)
		if !bytes.Equal(mustGet(t, f.store, id), data) {
			t.Fatal("wrong bytes")
		}
	}
	if s := f.store.Stats(); s.DegradedWrites != 0 {
		t.Fatalf("DegradedWrites = %d", s.DegradedWrites)
	}
}

func TestPutTriesAnotherAccountInTheSameDomain(t *testing.T) {
	// With provider spread, two Google accounts are one domain. If one is
	// down the shard can still go to the other without breaking the spread.
	ms := []*memory.Backend{
		memory.New("g1", "google/a"), memory.New("g2", "google/b"),
		memory.New("cf", "cloudflare"), memory.New("bb", "backblaze"),
	}
	prof := Profile{Name: "std", Scheme: SchemeReedSolomon, DataShards: 2, ParityShards: 1, SpreadBy: SpreadProvider}
	f := newFixture(t, ms, []Profile{prof})
	ms[0].SetOffline(true)
	ms[3].SetOffline(true)
	// Only google (via g2) and cloudflare are usable: 2 domains for 3 shards.
	// With MinWrite = 3 nothing can be acknowledged...
	id, data := blockstoretest.NewBlock(1, 900)
	if err := f.store.Put(ctx, id, data); !errors.Is(err, blockstore.ErrUnavailable) {
		t.Fatalf("Put with 2 usable domains for 3 shards: %v", err)
	}
	// ...but bring backblaze back and the google shard must land on g2.
	ms[3].SetOffline(false)
	if err := f.store.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	f.assertSpread(id, prof)
	for _, l := range f.placement(id).Shards {
		if l.BackendName == "g1" {
			t.Fatal("shard recorded on offline account g1")
		}
	}
}

func TestDegradedWrite(t *testing.T) {
	prof := Profile{Name: "std", Scheme: SchemeReedSolomon, DataShards: 2, ParityShards: 1, MinWrite: 2}
	f := newFixture(t, mems(3), []Profile{prof})
	f.mems[1].SetOffline(true)

	id, data := f.put(1, 5000)
	p := f.placement(id)
	if p.MissingShards() != 1 {
		t.Fatalf("missing shards = %d, want 1", p.MissingShards())
	}
	st := f.store.Stats()
	if st.DegradedWrites != 1 || st.RepairQueueDepth != 1 {
		t.Fatalf("stats after degraded write: %+v", st)
	}
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("degraded block not readable")
	}

	f.mems[1].SetOffline(false)
	if err := f.store.DrainRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if p := f.placement(id); p.MissingShards() != 0 {
		t.Fatalf("repair left %d shards missing", p.MissingShards())
	}
	f.assertSpread(id, prof)
}

func TestWriteQuorumNotMet(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21}) // MinWrite defaults to all 3
	f.mems[2].SetOffline(true)
	id, data := blockstoretest.NewBlock(1, 5000)
	err := f.store.Put(ctx, id, data)
	if !errors.Is(err, blockstore.ErrUnavailable) || !strings.Contains(err.Error(), "stored 2 of 3") {
		t.Fatalf("Put: %v", err)
	}
	if _, err := f.store.Stat(ctx, id); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("failed Put left a placement: %v", err)
	}
	for _, m := range f.mems[:2] {
		if m.Len() != 0 {
			t.Fatalf("failed Put left %d shards on %s", m.Len(), m.Name())
		}
	}
}

func TestPutCancelledMidWriteLeavesNothing(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	f.mems[2].SetLatency(time.Hour)
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	id, data := blockstoretest.NewBlock(1, 5000)
	if err := f.store.Put(cctx, id, data); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Put: %v", err)
	}
	f.mems[2].SetLatency(0)
	if _, err := f.store.Stat(ctx, id); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatal("cancelled Put left a placement")
	}
	if f.mems[0].Len()+f.mems[1].Len() != 0 {
		t.Fatal("cancelled Put left shards behind")
	}
}

func TestDeleteRemovesShards(t *testing.T) {
	f := newFixture(t, mems(4), []Profile{rs21})
	id, _ := f.put(1, 4000)
	keep, keepData := f.put(2, 4000)
	if err := f.store.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	for _, m := range f.mems {
		for _, obj := range m.Objects() {
			if n, _ := parseShardName(testPool, obj); n.Block == id {
				t.Fatalf("shard %s left on %s", obj, m.Name())
			}
		}
	}
	if !bytes.Equal(mustGet(t, f.store, keep), keepData) {
		t.Fatal("Delete damaged another block")
	}
	if f.store.Stats().Deletes != 1 {
		t.Fatal("Deletes not counted")
	}
}

func TestDeleteWithBackendDownLeavesOrphansForSweep(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, _ := f.put(1, 4000)
	f.mems[0].SetOffline(true)
	if err := f.store.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := f.store.Stat(ctx, id); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatal("block still visible after Delete")
	}
	if st := f.store.Stats(); st.OrphanedShards != 1 {
		t.Fatalf("OrphanedShards = %d, want 1", st.OrphanedShards)
	}
	f.mems[0].SetOffline(false)
	rep, err := f.store.Sweep(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Deleted != 1 || f.mems[0].Len() != 0 {
		t.Fatalf("sweep: %+v, %d objects left", rep, f.mems[0].Len())
	}
}

func TestHealthSteersWritesAwayFromFailingBackend(t *testing.T) {
	f := newFixture(t, mems(5), []Profile{rs21})
	f.store.health.cooldown = time.Hour
	f.mems[4].SetOffline(true)
	// Write until the offline backend has been tried once.
	seed := uint64(0)
	for f.mems[4].Calls(memory.OpPut) == 0 {
		seed++
		if seed > 200 {
			t.Fatal("offline backend never chosen")
		}
		f.put(seed, 100)
	}
	tried := f.mems[4].Calls(memory.OpPut)
	for i := 0; i < 50; i++ {
		seed++
		f.put(seed, 100)
	}
	if got := f.mems[4].Calls(memory.OpPut); got != tried {
		t.Fatalf("unhealthy backend tried %d more times", got-tried)
	}
}

func TestConcurrentPutDeleteSameBlocks(t *testing.T) {
	// Racing Put and Delete on a small set of ids must never leave a
	// placement that points at shards which are not there.
	f := newFixture(t, mems(4), []Profile{rs21})
	ids := make([]blockstore.BlockID, 6)
	datas := make([][]byte, 6)
	for i := range ids {
		ids[i], datas[i] = blockstoretest.NewBlock(uint64(i), 2000+i)
	}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(w), 1))
			for i := 0; i < 60; i++ {
				k := rng.IntN(len(ids))
				if rng.IntN(3) == 0 {
					f.store.Delete(ctx, ids[k])
				} else {
					f.store.Put(ctx, ids[k], datas[k])
				}
			}
		}(w)
	}
	wg.Wait()
	for i, id := range ids {
		if _, err := f.store.Stat(ctx, id); err != nil {
			continue
		}
		got, err := f.store.Get(ctx, id, 0, -1)
		if err != nil || !bytes.Equal(got, datas[i]) {
			t.Fatalf("block %d exists but is not readable: %v", i, err)
		}
		if f.placement(id).MissingShards() != 0 {
			t.Fatalf("block %d has missing shards", i)
		}
	}
	if f.store.locks.Len() != 0 {
		t.Fatalf("%d block locks still held", f.store.locks.Len())
	}
}

func TestStatDoesNotTouchBackends(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, data := f.put(1, 777)
	for _, m := range f.mems {
		m.SetOffline(true)
	}
	info, err := f.store.Stat(ctx, id)
	if err != nil || info.Size != int64(len(data)) {
		t.Fatalf("Stat = %+v, %v", info, err)
	}
}

func TestPlacementSurvivesRestart(t *testing.T) {
	path := t.TempDir() + "/placements.db"
	ms := mems(3)
	pl, err := OpenSQLitePlacements(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl))
	var ids []blockstore.BlockID
	var datas [][]byte
	for i := 0; i < 10; i++ {
		id, data := f.put(uint64(i), 3000+i)
		ids, datas = append(ids, id), append(datas, data)
	}
	pl.Close()

	// A new process: same providers, placements reopened from disk.
	pl2, err := OpenSQLitePlacements(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer pl2.Close()
	f2 := newFixture(t, ms, []Profile{rs21}, withPlacements(pl2))
	for i, id := range ids {
		if !bytes.Equal(mustGet(t, f2.store, id), datas[i]) {
			t.Fatalf("block %d wrong after restart", i)
		}
	}
}

func TestStatsCountOperations(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, _ := f.put(1, 100)
	mustGet(t, f.store, id)
	mustGet(t, f.store, id)
	f.store.Delete(ctx, id)
	st := f.store.Stats()
	if st.Puts != 1 || st.Gets != 2 || st.Deletes != 1 {
		t.Fatalf("stats = %+v", st)
	}
}
